package fetch

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestParseSource(t *testing.T) {
	got, err := ParseSource("github://raci-sh/raci-spec@v1.0.5/rules")
	if err != nil {
		t.Fatal(err)
	}
	want := Source{Owner: "raci-sh", Repo: "raci-spec", Ref: "v1.0.5", Path: "rules"}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseSourceNestedPath(t *testing.T) {
	got, err := ParseSource("github://SteerSpec/strspc-rules@v1.32.0/rules/core")
	if err != nil {
		t.Fatal(err)
	}
	if got.Path != "rules/core" {
		t.Errorf("path = %q, want rules/core", got.Path)
	}
}

func TestParseSourceRejects(t *testing.T) {
	for _, s := range []string{
		"",
		"https://raci-sh/raci-spec@v1.0.5/rules",
		"github://raci-sh@v1.0.5/rules",
		"github://raci-sh/raci-spec/rules",
		"github://raci-sh/raci-spec@/rules",
		"github://raci-sh/raci-spec@v1.0.5",
		"github://raci-sh/raci-spec@v1.0.5/",
		"github://raci-sh/raci-spec@v1.0.5/rules/",
		"github://raci-sh/raci-spec@v1.0.5/rules//core",
		"github://raci-sh/raci-spec@v1.0.5/../etc",
		"github://raci-sh/raci-spec@v1.0.5/rules/./core",
		"github://raci-sh/raci-spec@v1.0.5/rules\\core",
		"github://raci-sh/raci spec@v1.0.5/rules",
		"github://raci-sh/raci-spec/x@v1.0.5/rules",
		"github://raci-sh/raci-spec@v1.0.5?x/rules",
		"github://raci-sh/raci-spec@v1.0.5/rules?x",
		"github://raci-sh/raci-spec@v1.0.5/rules#x",
	} {
		if _, err := ParseSource(s); err == nil {
			t.Errorf("ParseSource(%q) = nil error, want an error", s)
		}
	}
}

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

func tarball(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.typeflag, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.linkname}
		if e.typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// serve starts a server that answers the tarball request for raci-sh/raci-spec
// at v1.0.5 with body, and records the last request it saw.
func serve(t *testing.T, status int, body []byte) (*GitHub, *http.Request) {
	t.Helper()
	seen := new(http.Request)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = *r.Clone(context.Background())
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return &GitHub{BaseURL: srv.URL, Client: srv.Client()}, seen
}

const specSource = "github://raci-sh/raci-spec@v1.0.5/rules"

func TestFetchReturnsEntriesUnderPath(t *testing.T) {
	body := tarball(t,
		tarEntry{name: "raci-sh-raci-spec-8333ab8/", typeflag: tar.TypeDir},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/SPEC.md", typeflag: tar.TypeReg, body: "spec"},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rules/", typeflag: tar.TypeDir},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rules/realm.json", typeflag: tar.TypeReg, body: `{"a":1}`},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rules/_schema/", typeflag: tar.TypeDir},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rules/_schema/realm.v1.schema.json", typeflag: tar.TypeReg, body: `{}`},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rules/README.md", typeflag: tar.TypeReg, body: "readme"},
		tarEntry{name: "raci-sh-raci-spec-8333ab8/rulesextra/x.json", typeflag: tar.TypeReg, body: `{}`},
	)
	g, _ := serve(t, http.StatusOK, body)
	got, err := g.Fetch(context.Background(), specSource)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Path: "README.md", Kind: Regular, Data: []byte("readme")},
		{Path: "_schema/realm.v1.schema.json", Kind: Regular, Data: []byte(`{}`)},
		{Path: "realm.json", Kind: Regular, Data: []byte(`{"a":1}`)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestFetchReportsSymlinks(t *testing.T) {
	body := tarball(t,
		tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`},
		tarEntry{name: "top/rules/link.json", typeflag: tar.TypeSymlink, linkname: "realm.json"},
	)
	g, _ := serve(t, http.StatusOK, body)
	got, err := g.Fetch(context.Background(), specSource)
	if err != nil {
		t.Fatal(err)
	}
	want := []Entry{
		{Path: "link.json", Kind: Symlink},
		{Path: "realm.json", Kind: Regular, Data: []byte(`{}`)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func TestFetchRequestsTarballAtRef(t *testing.T) {
	g, seen := serve(t, http.StatusOK, tarball(t, tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`}))
	if _, err := g.Fetch(context.Background(), specSource); err != nil {
		t.Fatal(err)
	}
	if seen.URL.Path != "/repos/raci-sh/raci-spec/tarball/refs/tags/v1.0.5" {
		t.Errorf("path = %q", seen.URL.Path)
	}
	if h := seen.Header.Get("Authorization"); h != "" {
		t.Errorf("Authorization = %q without a token, want none", h)
	}
}

func TestFetchSendsToken(t *testing.T) {
	g, seen := serve(t, http.StatusOK, tarball(t, tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`}))
	g.Token = "secret"
	if _, err := g.Fetch(context.Background(), specSource); err != nil {
		t.Fatal(err)
	}
	if h := seen.Header.Get("Authorization"); h != "Bearer secret" {
		t.Errorf("Authorization = %q, want Bearer secret", h)
	}
}

func TestFetchFailsOnHTTPError(t *testing.T) {
	g, _ := serve(t, http.StatusNotFound, []byte("Not Found"))
	if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("err = %v, want a 404 error", err)
	}
}

func TestFetchFailsWhenPathMissing(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t, tarEntry{name: "top/other/realm.json", typeflag: tar.TypeReg, body: `{}`}))
	if _, err := g.Fetch(context.Background(), specSource); err == nil {
		t.Error("want an error when the source path holds nothing")
	}
}

func TestFetchFailsOnBadSource(t *testing.T) {
	g := &GitHub{BaseURL: "http://127.0.0.1:0"}
	if _, err := g.Fetch(context.Background(), "github://raci-sh/raci-spec"); err == nil {
		t.Error("want an error for a malformed source")
	}
}

func TestFetchFailsOnUnsafeEntryName(t *testing.T) {
	for _, e := range []tarEntry{
		{name: "top/rules/../../x.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "top/rules/./x.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "top/rules//x.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "/top/rules/x.json", typeflag: tar.TypeReg, body: `{}`},
		{name: "top//rules/x.json", typeflag: tar.TypeReg, body: `{}`},
		{name: `top/rules/a\x.json`, typeflag: tar.TypeReg, body: `{}`},
		{name: "top/rules/d//", typeflag: tar.TypeDir}, // only one trailing slash is allowed
	} {
		g, _ := serve(t, http.StatusOK, tarball(t, e))
		if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "unsafe entry name") {
			t.Errorf("entry %q: err = %v, want an unsafe entry name error", e.name, err)
		}
	}
}

func TestFetchFailsOnDuplicateSourceDirectory(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t,
		tarEntry{name: "top/rules/", typeflag: tar.TypeDir},
		tarEntry{name: "top/rules/", typeflag: tar.TypeDir},
		tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`},
	))
	if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("err = %v, want a duplicate entry error", err)
	}
}

func TestFetchFailsOnOtherEntryTypes(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t,
		tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`},
		tarEntry{name: "top/rules/hard.json", typeflag: tar.TypeLink, linkname: "top/rules/realm.json"},
	))
	if _, err := g.Fetch(context.Background(), specSource); err == nil {
		t.Error("want an error for a hard link entry")
	}
}

func TestFetchEnforcesSizeLimit(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t, tarEntry{name: "top/rules/big.json", typeflag: tar.TypeReg, body: strings.Repeat("x", 2048)}))
	g.MaxBytes = 1024
	if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("err = %v, want a size limit error", err)
	}
}

func TestFetchFailsOnGarbage(t *testing.T) {
	g, _ := serve(t, http.StatusOK, []byte("not a tarball"))
	if _, err := g.Fetch(context.Background(), specSource); err == nil {
		t.Error("want an error for a body that is not a gzip tarball")
	}
}

func TestFetchFailsWhenPathIsNotADirectory(t *testing.T) {
	for _, e := range []tarEntry{
		{name: "top/rules", typeflag: tar.TypeSymlink, linkname: "other"},
		{name: "top/rules", typeflag: tar.TypeReg, body: "x"},
	} {
		g, _ := serve(t, http.StatusOK, tarball(t, e, tarEntry{name: "top/other/realm.json", typeflag: tar.TypeReg, body: `{}`}))
		if _, err := g.Fetch(context.Background(), specSource); err == nil {
			t.Errorf("source path as type %q: want an error", e.typeflag)
		}
	}
}

func TestFetchRateLimitMentionsToken(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		g, _ := serve(t, status, nil)
		_, err := g.Fetch(context.Background(), specSource)
		if err == nil || !strings.Contains(err.Error(), "a GitHub token is needed") {
			t.Errorf("HTTP %d: err = %v, want a hint that a token is needed", status, err)
		}
		// The package reads no environment, so it must not tell the user to set one.
		if err != nil && strings.Contains(err.Error(), "GITHUB_TOKEN") {
			t.Errorf("HTTP %d: err = %v names GITHUB_TOKEN, which this package never reads", status, err)
		}
	}
}

func TestFetchAcceptsSourceDirectoryHeaderAfterItsFiles(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t,
		tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`},
		tarEntry{name: "top/rules/", typeflag: tar.TypeDir},
	))
	got, err := g.Fetch(context.Background(), specSource)
	if err != nil || len(got) != 1 || got[0].Path != "realm.json" {
		t.Errorf("got %v, %v; want realm.json only", got, err)
	}
}

func TestFetchIgnoresOtherEntryTypesOutsideThePath(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t,
		tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`},
		tarEntry{name: "top/other/hard.json", typeflag: tar.TypeLink, linkname: "top/rules/realm.json"},
	))
	if _, err := g.Fetch(context.Background(), specSource); err != nil {
		t.Errorf("err = %v, want entries outside the source path to be ignored", err)
	}
}

func TestFetchFailsOnCorruptGzipTrailer(t *testing.T) {
	body := tarball(t, tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`})
	body[len(body)-8] ^= 0xff // the CRC-32 of the gzip trailer
	g, _ := serve(t, http.StatusOK, body)
	if _, err := g.Fetch(context.Background(), specSource); err == nil {
		t.Error("want an error for a gzip stream whose checksum does not match")
	}
}

func TestFetchEnforcesSizeLimitAfterTarEnd(t *testing.T) {
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	if err := tw.WriteHeader(&tar.Header{Name: "top/rules/realm.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(tarBuf.Bytes())
	_, _ = gz.Write(make([]byte, 1<<16)) // trailing data after the end-of-archive blocks
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	g, _ := serve(t, http.StatusOK, buf.Bytes())
	g.MaxBytes = 8 << 10
	if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "limit") {
		t.Errorf("err = %v, want a size limit error", err)
	}
}

func TestFetchAcceptsMaximumSizeLimit(t *testing.T) {
	g, _ := serve(t, http.StatusOK, tarball(t, tarEntry{name: "top/rules/realm.json", typeflag: tar.TypeReg, body: `{}`}))
	g.MaxBytes = math.MaxInt64
	if _, err := g.Fetch(context.Background(), specSource); err != nil {
		t.Errorf("err = %v, want the fetch to succeed", err)
	}
}

// rawTarball builds a one-entry tarball by hand, so the header can hold what
// archive/tar's writer refuses, such as a regular file whose name ends in '/'.
func rawTarball(t *testing.T, name string, typeflag byte) []byte {
	t.Helper()
	h := make([]byte, 512)
	copy(h[0:100], name)
	copy(h[100:108], "0000644\x00")
	copy(h[108:116], "0000000\x00")
	copy(h[116:124], "0000000\x00")
	copy(h[124:136], "00000000000\x00")
	copy(h[136:148], "00000000000\x00")
	h[156] = typeflag
	copy(h[257:265], "ustar\x0000")
	copy(h[148:156], "        ")
	sum := 0
	for _, b := range h {
		sum += int(b)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write(h)
	_, _ = gz.Write(make([]byte, 1024))
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestFetchFailsOnTrailingSlashOnANonDirectory(t *testing.T) {
	for _, typeflag := range []byte{tar.TypeReg, tar.TypeSymlink} {
		g, _ := serve(t, http.StatusOK, rawTarball(t, "top/rules/x.json/", typeflag))
		if _, err := g.Fetch(context.Background(), specSource); err == nil || !strings.Contains(err.Error(), "unsafe entry name") {
			t.Errorf("type %q: err = %v, want an unsafe entry name error", typeflag, err)
		}
	}
}

func TestFetchFailsWhenAnAncestorOfANestedPathIsNotADirectory(t *testing.T) {
	for _, e := range []tarEntry{
		{name: "top/rules", typeflag: tar.TypeSymlink, linkname: "elsewhere"},
		{name: "top/rules", typeflag: tar.TypeReg, body: "x"},
	} {
		g, _ := serve(t, http.StatusOK, tarball(t, e, tarEntry{name: "top/rules/core/x.json", typeflag: tar.TypeReg, body: `{}`}))
		if _, err := g.Fetch(context.Background(), "github://raci-sh/raci-spec@v1.0.5/rules/core"); err == nil || !strings.Contains(err.Error(), "not a directory") {
			t.Errorf("ancestor as type %q: err = %v, want a not a directory error", e.typeflag, err)
		}
	}
}
