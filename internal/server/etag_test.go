package server

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// etagOf is the ETag that released versions give to content.
func etagOf(content string) string {
	return fmt.Sprintf(`"%x"`, sha1.Sum([]byte(content)))
}

func TestETagIdentifiesTheContent(t *testing.T) {
	files := map[string]string{
		"hello.txt":     "hello",
		"128K.txt":      strings.Repeat("a", 128<<10),
		"over-128K.txt": strings.Repeat("b", 128<<10+1),
		"limit.txt":     strings.Repeat("c", 5<<20),
		"above.txt":     strings.Repeat("d", 5<<20+1),
		"empty.txt":     "",
	}
	served := newSite(t, files)
	notFoundPage := filepath.Join(filepath.Dir(served), "404.html")
	writeFiles(t, filepath.Dir(served), map[string]string{"404.html": "gone"})
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: notFoundPage, CustomNotFoundStatusCode: http.StatusOK})
	listing := get(t, addr, "/?output=json").body

	for _, tt := range []struct {
		target, body, etag string
	}{
		{"/hello.txt", "hello", `"aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"`},
		{"/128K.txt", files["128K.txt"], etagOf(files["128K.txt"])},
		{"/over-128K.txt", files["over-128K.txt"], etagOf(files["over-128K.txt"])},
		{"/limit.txt", files["limit.txt"], etagOf(files["limit.txt"])},
		{"/above.txt", files["above.txt"], ""},
		{"/empty.txt", "", ""},
		{"/?output=json", listing, etagOf(listing)},
		{"/missing", "gone", etagOf("gone")},
	} {
		got := get(t, addr, tt.target)
		if got.status != http.StatusOK || got.body != tt.body {
			t.Errorf("GET %s = %d with %d bytes, want 200 with the %d bytes of its content", tt.target, got.status, len(got.body), len(tt.body))
		}
		if etag := got.header.Get("ETag"); etag != tt.etag {
			t.Errorf("GET %s has ETag %q, want %q", tt.target, etag, tt.etag)
		}
	}

	const asset = "/_/assets/style.css"
	if got := get(t, addr, asset); got.header.Get("ETag") != etagOf(got.body) {
		t.Errorf("GET %s has ETag %q, want %q", asset, got.header.Get("ETag"), etagOf(got.body))
	}
}

func TestNoETagWhenDisabled(t *testing.T) {
	served := newSite(t, map[string]string{"hello.txt": "hello"})
	addr := startSite(t, &Server{Path: served, ETagDisabled: true})

	for _, target := range []string{"/hello.txt", "/", "/_/assets/style.css"} {
		got := get(t, addr, target)
		if got.status != http.StatusOK || got.header.Get("ETag") != "" {
			t.Errorf("GET %s = %d with ETag %q, want 200 without one", target, got.status, got.header.Get("ETag"))
		}
	}
}

// A file that is rewritten while its ETag is calculated: the first bytes are
// read long before the last ones, so the write lands between the two.
func TestETagOfOldContentIsNotSentWithNewContent(t *testing.T) {
	const size = 256 << 20
	served := newSite(t, map[string]string{"big.bin": ""})
	location := filepath.Join(served, "big.bin")
	if err := os.Truncate(location, size); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(location, old, old); err != nil {
		t.Fatal(err)
	}

	s := &Server{Path: served}
	addr := startSite(t, s)
	s.etagMaxSizeBytes = size

	rewritten := make(chan error, 1)
	time.AfterFunc(30*time.Millisecond, func() {
		f, err := os.OpenFile(location, os.O_WRONLY, 0)
		if err != nil {
			rewritten <- err
			return
		}
		_, err = f.WriteString("new content")
		rewritten <- err
		f.Close()
	})

	res, err := http.Get("http://" + addr + "/big.bin")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	sum := sha1.New()
	if _, err := io.Copy(sum, res.Body); err != nil {
		t.Fatal(err)
	}
	if err := <-rewritten; err != nil {
		t.Fatal(err)
	}

	if got, want := res.Header.Get("ETag"), fmt.Sprintf(`"%x"`, sum.Sum(nil)); got != "" && got != want {
		t.Errorf("the answer has ETag %s, want none or the one of its content, %s", got, want)
	}
}

func TestSmallFileIsReadOnce(t *testing.T) {
	bytesRead := func() (total int) {
		counters, err := os.ReadFile("/proc/self/io")
		if err != nil {
			t.Skipf("this system does not count the bytes a program reads: %v", err)
		}
		if _, err := fmt.Fscanf(bytes.NewReader(counters), "rchar: %d", &total); err != nil {
			t.Fatal(err)
		}
		return total
	}

	const size, visits = 100 << 10, 20
	addr := startSite(t, &Server{Path: newSite(t, map[string]string{"small.txt": strings.Repeat("a", size)})})

	before := bytesRead()
	for range visits {
		get(t, addr, "/small.txt")
	}
	perVisit := (bytesRead() - before) / visits

	// The visitor is part of this program and reads the answer as well.
	if limit := 2*size + size/2; perVisit > limit {
		t.Errorf("a visit read %d bytes, want at most %d: the file once and the answer once", perVisit, limit)
	}
}

func TestUnchangedPageIsNotSentAgain(t *testing.T) {
	addr := startSite(t, &Server{Path: newSite(t, map[string]string{"hello.txt": "hello"})})

	for _, target := range []string{"/", "/?output=json"} {
		wantRevalidation(t, addr, target)
	}
}

// wantRevalidation checks that target is sent again only to visitors who have
// another version of it, whatever way they name the versions they have.
func wantRevalidation(t *testing.T, addr, target string, headers ...string) {
	t.Helper()

	first := get(t, addr, target, headers...)
	etag := first.header.Get("ETag")
	if first.status != http.StatusOK || etag == "" {
		t.Errorf("GET %s with %q = %d with ETag %q, want 200 with an ETag", target, headers, first.status, etag)
		return
	}

	const other = `"0000000000000000000000000000000000000000"`
	for _, tt := range []struct {
		known  string
		status int
	}{
		{etag, http.StatusNotModified},
		{"W/" + etag, http.StatusNotModified},
		{other + ", " + etag, http.StatusNotModified},
		{other + ",W/" + etag + "," + other, http.StatusNotModified},
		{"*", http.StatusNotModified},
		{other, http.StatusOK},
		{other + ", W/" + other, http.StatusOK},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			got := request(t, addr, method, target, append([]string{"If-None-Match: " + tt.known}, headers...)...)
			if got.status != tt.status {
				t.Errorf("%s %s with If-None-Match %s and %q = %d, want %d", method, target, tt.known, headers, got.status, tt.status)
			}
			if tt.known != "*" && got.header.Get("ETag") != etag {
				t.Errorf("%s %s with If-None-Match %s and %q has ETag %q, want %q", method, target, tt.known, headers, got.header.Get("ETag"), etag)
			}
			if tt.status == http.StatusNotModified && got.body != "" {
				t.Errorf("%s %s with If-None-Match %s and %q has a body of %d bytes, want none", method, target, tt.known, headers, len(got.body))
			}
		}
	}
}
