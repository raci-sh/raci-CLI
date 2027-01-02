// Package fetch downloads the source of a dependency realm, as declared in a
// realm.json (SPEC.md section 6.2). It only resolves and downloads: which
// files count, the symlink and I-JSON checks and the digest are raci-manager's.
package fetch

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Kind is the type of a fetched entry.
type Kind int

// The entry kinds a fetch returns. Any other entry type under the source path
// fails the fetch; entries elsewhere in the repository are not inspected.
const (
	Regular Kind = iota
	Symlink
)

// Entry is one file of a fetched source directory. Path is relative to the
// source directory, with '/' separators. Data is nil for a symlink.
type Entry struct {
	Path string
	Kind Kind
	Data []byte
}

// Source is a parsed github://owner/repo@ref/path declaration.
type Source struct{ Owner, Repo, Ref, Path string }

const scheme = "github://"

var (
	namePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	errLimit    = errors.New("fetch: source exceeds the size limit")
)

// validName reports whether s is a safe owner, repo, ref or path segment.
func validName(s string) bool {
	return namePattern.MatchString(s) && s != "." && s != ".."
}

// ParseSource parses github://owner/repo@ref/path. The ref holds no '/', the
// path is one or more segments, and every part is limited to letters, digits,
// '.', '_' and '-', so nothing can escape the named directory.
func ParseSource(s string) (Source, error) {
	bad := func(why string) (Source, error) {
		return Source{}, fmt.Errorf("fetch: source %q: %s", s, why)
	}
	rest, ok := strings.CutPrefix(s, scheme)
	if !ok {
		return bad("want " + scheme + "owner/repo@ref/path")
	}
	repo, refPath, ok := strings.Cut(rest, "@")
	if !ok {
		return bad("missing @ref")
	}
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || !validName(owner) || !validName(name) {
		return bad("want owner/repo before @")
	}
	ref, path, ok := strings.Cut(refPath, "/")
	if !ok || !validName(ref) {
		return bad("want @ref/path")
	}
	for _, seg := range strings.Split(path, "/") {
		if !validName(seg) {
			return bad("invalid path")
		}
	}
	return Source{Owner: owner, Repo: name, Ref: ref, Path: path}, nil
}

// DefaultMaxBytes bounds both the download and the unpacked size of the whole
// repository tarball, not only the source directory within it.
const DefaultMaxBytes = 64 << 20

// GitHub fetches github:// sources through the GitHub REST API tarball
// endpoint, resolving @ref as a tag (refs/tags/<ref>). The zero value fetches
// from api.github.com without a token. The package reads no environment: a
// caller that wants authentication sets Token.
type GitHub struct {
	BaseURL  string       // default https://api.github.com
	Client   *http.Client // default: a client with a 60s timeout
	Token    string       // sent as a bearer token when set; never read from the environment here
	MaxBytes int64        // bounds the whole tarball; default DefaultMaxBytes
}

// Fetch downloads source and returns every entry under its path, sorted by
// path. Directories are not returned.
func (g *GitHub) Fetch(ctx context.Context, source string) ([]Entry, error) {
	src, err := ParseSource(source)
	if err != nil {
		return nil, err
	}
	body, err := g.download(ctx, src)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()
	limit := g.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxBytes
	}
	entries, err := untar(&limitReader{r: body, n: limit}, src.Path, limit)
	if err != nil {
		return nil, fmt.Errorf("fetch: %s: %w", source, err)
	}
	return entries, nil
}

func (g *GitHub) download(ctx context.Context, src Source) (io.ReadCloser, error) {
	base := g.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	// Resolve the ref as a tag only: a branch or a SHA of that name must not
	// stand in for a released version (SPEC.md section 6.2).
	u := fmt.Sprintf("%s/repos/%s/%s/tarball/refs/tags/%s", strings.TrimSuffix(base, "/"),
		url.PathEscape(src.Owner), url.PathEscape(src.Repo), url.PathEscape(src.Ref))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "raci-cli")
	if g.Token != "" {
		req.Header.Set("Authorization", "Bearer "+g.Token)
	}
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		err := fmt.Errorf("fetch: %s/%s@%s: HTTP %d", src.Owner, src.Repo, src.Ref, resp.StatusCode)
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			err = fmt.Errorf("%w (rate-limited or private: a GitHub token is needed)", err)
		}
		return nil, err
	}
	return resp.Body, nil
}

// untar reads a GitHub tarball, whose entries all sit under one top-level
// directory, and returns the entries under dir relative to it. limit bounds the
// total unpacked size.
func untar(r io.Reader, dir string, limit int64) ([]Entry, error) {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	stream := &limitReader{r: gz, n: limit}
	tr := tar.NewReader(stream)
	prefix := dir + "/"
	var entries []Entry
	seen := map[string]bool{}
	found := false   // the source directory or something under it was seen
	dirSeen := false // the source directory's own header was seen
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// Read the rest of the stream through the same limit, so the gzip
			// checksum is verified and trailing data still counts toward it.
			if _, err := io.Copy(io.Discard, stream); err != nil {
				return nil, err
			}
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if !safeName(h.Name, h.Typeflag == tar.TypeDir) {
			return nil, fmt.Errorf("unsafe entry name %q", h.Name)
		}
		_, name, _ := strings.Cut(strings.TrimSuffix(h.Name, "/"), "/") // drop the top-level directory
		if name == dir {
			if h.Typeflag != tar.TypeDir {
				return nil, fmt.Errorf("%s is not a directory", dir)
			}
			if dirSeen {
				return nil, fmt.Errorf("duplicate entry %q", h.Name)
			}
			dirSeen, found = true, true
			continue
		}
		if strings.HasPrefix(prefix, name+"/") && h.Typeflag != tar.TypeDir {
			// An ancestor of a nested source path, such as rules for rules/core.
			return nil, fmt.Errorf("%s is not a directory", name)
		}
		rel, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		found = true
		if seen[rel] {
			return nil, fmt.Errorf("duplicate entry %q", h.Name)
		}
		seen[rel] = true
		switch h.Typeflag {
		case tar.TypeDir:
		case tar.TypeReg:
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			entries = append(entries, Entry{Path: rel, Kind: Regular, Data: data})
		case tar.TypeSymlink:
			entries = append(entries, Entry{Path: rel, Kind: Symlink})
		default:
			return nil, fmt.Errorf("entry %q has unsupported type %q", h.Name, h.Typeflag)
		}
	}
	if !found {
		return nil, fmt.Errorf("no %s directory in the source", dir)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	return entries, nil
}

// safeName reports whether a tar entry name is a plain relative path: not
// absolute, no empty, "." or ".." segment and no backslash. A directory entry
// may end in one '/'; any other entry may not, or its name would be altered.
func safeName(name string, isDir bool) bool {
	if isDir {
		name = strings.TrimSuffix(name, "/")
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "\\") {
			return false
		}
	}
	return true
}

// limitReader fails with errLimit once more than n bytes have been read,
// where io.LimitReader would silently truncate.
type limitReader struct {
	r io.Reader
	n int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if l.n < 0 {
		return 0, errLimit
	}
	// Allow one byte past the limit, so going over it is detected rather than
	// mistaken for EOF; at math.MaxInt64 there is no room for it, nor any need.
	if l.n < math.MaxInt64 && int64(len(p)) > l.n+1 {
		p = p[:l.n+1]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	if l.n < 0 {
		return n, errLimit
	}
	return n, err
}
