package server

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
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

func TestUnchangedFileIsNotSentAgain(t *testing.T) {
	addr := startSite(t, &Server{Path: newSite(t, map[string]string{
		"small.txt": "hello",
		"large.txt": strings.Repeat("a", 1<<20),
	})})

	for _, target := range []string{"/small.txt", "/large.txt", "/_/assets/style.css"} {
		wantRevalidation(t, addr, target)
	}
}

func TestPartsOfFileCarryItsETag(t *testing.T) {
	small, large := strings.Repeat("0123456789", 1<<10), strings.Repeat("0123456789", 100<<10)
	addr := startSite(t, &Server{Path: newSite(t, map[string]string{"small.txt": small, "large.txt": large})})

	for target, content := range map[string]string{"/small.txt": small, "/large.txt": large} {
		etag := etagOf(content)
		for _, tt := range []struct {
			ifRange string
			status  int
			body    string
		}{
			{"", http.StatusPartialContent, content[5000:5010]},
			{etag, http.StatusPartialContent, content[5000:5010]},
			{etagOf("other"), http.StatusOK, content},
			{"W/" + etag, http.StatusOK, content},
		} {
			headers := []string{"Range: bytes=5000-5009"}
			if tt.ifRange != "" {
				headers = append(headers, "If-Range: "+tt.ifRange)
			}

			got := get(t, addr, target, headers...)

			if got.status != tt.status || got.body != tt.body {
				t.Errorf("GET %s with %q = %d with %d bytes, want %d with %d bytes of its content", target, headers, got.status, len(got.body), tt.status, len(tt.body))
			}
			if got.header.Get("ETag") != etag {
				t.Errorf("GET %s with %q has ETag %q, want %q", target, headers, got.header.Get("ETag"), etag)
			}
		}

		several := get(t, addr, target, "Range: bytes=0-9,5000-5009")
		if several.status != http.StatusPartialContent || several.header.Get("ETag") != etag || strings.Count(several.body, "\r\n0123456789\r\n") != 2 {
			t.Errorf("GET %s for two parts = %d with ETag %q and body %q, want 206 with ETag %q and both parts", target, several.status, several.header.Get("ETag"), several.body, etag)
		}
	}
}

func TestHeadHasTheHeadersOfGet(t *testing.T) {
	served := newSite(t, map[string]string{
		"small.txt": strings.Repeat("hello ", 2000),
		"large.txt": strings.Repeat("hello ", 200_000),
		"above.txt": strings.Repeat("hello ", 1_000_000),
		"empty.txt": "",
		"image.png": strings.Repeat("\x89PNG", 2000),
	})
	notFoundPage := filepath.Join(filepath.Dir(served), "404.html")
	writeFiles(t, filepath.Dir(served), map[string]string{"404.html": strings.Repeat("gone ", 1000)})
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: notFoundPage})

	for _, target := range []string{"/small.txt", "/large.txt", "/above.txt", "/empty.txt", "/image.png", "/", "/_/assets/style.css", "/missing"} {
		wantHeadLikeGet(t, addr, target)
	}
	wantHeadLikeGet(t, addr, "/small.txt", "Range: bytes=5-9")
}

// wantHeadLikeGet checks that asking for only the headers of target gives the
// ones that come with its content.
func wantHeadLikeGet(t *testing.T, addr, target string, headers ...string) {
	t.Helper()

	full := get(t, addr, target, headers...)
	head := request(t, addr, http.MethodHead, target, headers...)

	full.header.Del("Date")
	head.header.Del("Date")
	if full.header.Get("Content-Encoding") != "" {
		// Only compressing the content tells its length.
		full.header.Del("Content-Length")
	}
	if head.status != full.status || !maps.EqualFunc(head.header, full.header, slices.Equal) {
		t.Errorf("HEAD %s with %q = %d %v, want what GET gives: %d %v", target, headers, head.status, head.header, full.status, full.header)
	}
	if head.body != "" {
		t.Errorf("HEAD %s with %q has a body of %d bytes, want none", target, headers, len(head.body))
	}
}

func TestHeadIsLoggedWithoutBytes(t *testing.T) {
	var logged serverLog
	addr := startSite(t, &Server{GzipEnabled: true, LogOutput: &logged, Path: newSite(t, map[string]string{
		"tiny.txt":  "hello",
		"large.txt": strings.Repeat("hello ", 200_000),
	})})

	for _, tt := range []struct {
		name, target string
		headers      []string
	}{
		{name: "file too small to compress", target: "/tiny.txt"},
		{name: "part of a file", target: "/large.txt", headers: []string{"Range: bytes=6-10"}},
		{name: "compressed file", target: "/large.txt"},
	} {
		for _, coding := range []string{"gzip", "zstd"} {
			t.Run(tt.name+" "+coding, func(t *testing.T) {
				earlier := len(logged.String())

				request(t, addr, http.MethodHead, tt.target, append([]string{"Accept-Encoding: " + coding}, tt.headers...)...)

				line := strings.TrimSpace(logged.String()[earlier:])
				if !strings.HasPrefix(line, `HEAD "`+tt.target+`"`) || !strings.HasSuffix(line, "; 0 bytes)") {
					t.Errorf("HEAD %s with %q is logged as %q, want one line of the request with 0 bytes", tt.target, tt.headers, line)
				}
			})
		}
	}
}

func TestCompressedAnswersHaveTheirOwnETag(t *testing.T) {
	text := strings.Repeat("hello ", 200_000)
	addr := startSite(t, &Server{GzipEnabled: true, Path: newSite(t, map[string]string{
		"small.txt": text[:12_000],
		"large.txt": text,
		"tiny.txt":  "hello",
		"image.png": strings.Repeat("\x89PNG", 2000),
		"icon.svg":  "<svg>" + strings.Repeat(" ", 2000) + "</svg>",
	})})

	for _, coding := range []string{"gzip", "zstd"} {
		accept := "Accept-Encoding: " + coding

		for _, target := range []string{"/small.txt", "/large.txt", "/icon.svg", "/", "/_/assets/style.css"} {
			plain, compressed := get(t, addr, target), get(t, addr, target, accept)
			if got := compressed.header.Get("Content-Encoding"); got != coding {
				t.Errorf("GET %s with %q has Content-Encoding %q, want %q", target, accept, got, coding)
			}
			if plain.header.Get("ETag") == compressed.header.Get("ETag") {
				t.Errorf("GET %s has ETag %s both plain and with %q, want two", target, plain.header.Get("ETag"), accept)
			}

			wantRevalidation(t, addr, target, accept)

			// A cache shared by visitors would hand its compressed copy to one
			// who can't read it.
			known := "If-None-Match: " + compressed.header.Get("ETag")
			if got := get(t, addr, target, known); got.status != http.StatusOK || got.body != plain.body {
				t.Errorf("GET %s with %q and no compression = %d with %d bytes, want 200 with the plain content", target, known, got.status, len(got.body))
			}
		}

		plainPNG, askedPNG := get(t, addr, "/image.png"), get(t, addr, "/image.png", accept)
		if got := askedPNG.header.Get("Content-Encoding"); got != "" {
			t.Errorf("GET /image.png with %q has Content-Encoding %q, want none", accept, got)
		}
		if got, want := askedPNG.header.Get("ETag"), plainPNG.header.Get("ETag"); got != want {
			t.Errorf("GET /image.png with %q has ETag %q, want %q", accept, got, want)
		}

		for _, target := range []string{"/tiny.txt", "/image.png"} {
			wantRevalidation(t, addr, target, accept)
		}

		for _, target := range []string{"/small.txt", "/large.txt", "/tiny.txt", "/image.png", "/icon.svg", "/", "/_/assets/style.css", "/missing"} {
			wantHeadLikeGet(t, addr, target, accept)
		}

		compressed := get(t, addr, "/large.txt", accept).header.Get("ETag")
		if got := get(t, addr, "/large.txt", accept, "Range: bytes=6-10", "If-Range: "+compressed); got.status != http.StatusOK {
			t.Errorf("the rest of a compressed download = %d, want 200: parts are only sent plain", got.status)
		}
		if got := get(t, addr, "/large.txt", accept, "Range: bytes=6-10", "If-Range: "+etagOf(text)); got.status != http.StatusPartialContent || got.body != "hello" {
			t.Errorf("a part of a plain download = %d %q, want 206 %q", got.status, got.body, "hello")
		}
	}
}

func TestUnreadDownloadsNeedLittleMemory(t *testing.T) {
	// A visitor who accepts compression occupies a compressor, which alone
	// needs close to 1 MB.
	const visitors, limitMB, compressedLimitMB = 100, 40, 100

	random := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(random)
	text := hex.EncodeToString(random)
	served := newSite(t, map[string]string{"5M.txt": text[:5_000_000], "6M.txt": text})
	notFoundPage := filepath.Join(filepath.Dir(served), "404.html")
	writeFiles(t, filepath.Dir(served), map[string]string{"404.html": text[:5_000_000]})

	for _, tt := range []struct {
		name, target string
		headers      []string
		server       Server
	}{
		{name: "file", target: "/5M.txt"},
		{name: "file above the ETag limit", target: "/6M.txt"},
		{name: "part of a file", target: "/5M.txt", headers: []string{"Range: bytes=1-4999999"}},
		{name: "several parts of a file", target: "/5M.txt", headers: []string{"Range: bytes=1-2400000,2500000-4999999"}},
		{name: "file compressed with gzip", target: "/5M.txt", headers: []string{"Accept-Encoding: gzip"}, server: Server{GzipEnabled: true}},
		{name: "file compressed with zstd", target: "/5M.txt", headers: []string{"Accept-Encoding: zstd"}, server: Server{GzipEnabled: true}},
		{name: "file that comes with the program", target: "/_/assets/mermaid-11.17.2.min.js"},
		{name: "custom 404 page", target: "/missing", server: Server{CustomNotFoundPage: notFoundPage}},
		{name: "custom 404 page sent as found", target: "/missing", server: Server{CustomNotFoundPage: notFoundPage, CustomNotFoundStatusCode: http.StatusOK}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.server
			s.Path = served
			addr := startSite(t, &s)
			get(t, addr, tt.target, tt.headers...)

			before := memoryInUse()
			for range visitors {
				askWithoutReading(t, addr, tt.target, tt.headers...)
			}
			used := (memoryInUse() - before) >> 20

			limit := int64(limitMB)
			if s.GzipEnabled {
				limit = compressedLimitMB
			}
			if used > limit {
				t.Errorf("%d visitors who don't read their answer use %d MB of memory, want at most %d MB", visitors, used, limit)
			}
		})
	}
}

// A buffer that a request keeps while a slow visitor reads is one that the
// other requests have to do without, 128 KB for every such visitor. The parts
// of a multipart answer are also read after the request ended, when a buffer
// given back would already serve another request.
func TestSharedBuffersAreFreeWhileAnAnswerIsSent(t *testing.T) {
	text := strings.Repeat("0123456789abcdef", 64<<10)

	for _, tt := range []struct {
		name, target string
		headers      []string
		status       int
	}{
		{name: "large file", target: "/large.txt", status: http.StatusOK},
		{name: "several parts of a small file", target: "/small.txt", headers: []string{"Range: bytes=0-65535,65536-131071"}, status: http.StatusPartialContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.target == "/small.txt" && runtime.GOOS == "windows" {
				t.Skip("the whole answer fits in the buffers of the system here, so it is sent in one go")
			}

			inUse := countSharedBuffers(t)
			var logged serverLog
			addr := startSlowSite(t, &Server{LogOutput: &logged, Path: newSite(t, map[string]string{"large.txt": text, "small.txt": text[:128<<10]})})

			rest := startDownload(t, addr, tt.target, tt.headers...)

			if n := inUse(); n != 0 {
				t.Errorf("GET %s with %q keeps %d shared buffers while its answer is sent, want none", tt.target, tt.headers, n)
			}
			if strings.Contains(logged.String(), `GET "`+tt.target+`"`) {
				t.Fatalf("GET %s with %q was answered in one go, so nothing was checked while its answer was sent", tt.target, tt.headers)
			}
			if got, err := rest(); err != nil || got.status != tt.status {
				t.Errorf("GET %s with %q = %d with error %v, want %d", tt.target, tt.headers, got.status, err, tt.status)
			}
		})
	}
}

// countSharedBuffers returns a function that reports how many of the buffers
// that requests share are in use, out of those made after this call.
func countSharedBuffers(t *testing.T) func() int64 {
	t.Helper()

	// The buffers made earlier, which are not counted, go with the second
	// collection.
	runtime.GC()
	runtime.GC()

	var made atomic.Int64
	create := fileBuffers.New
	t.Cleanup(func() { fileBuffers.New = create })
	fileBuffers.New = func() any {
		buf := new([smallFile]byte)
		made.Add(1)
		runtime.AddCleanup(buf, func(made *atomic.Int64) { made.Add(-1) }, &made)
		return buf
	}

	return func() int64 {
		// A buffer that was given back is let go of in the second collection,
		// and counted out a moment later.
		for patience := time.Now().Add(3 * time.Second); time.Now().Before(patience); time.Sleep(10 * time.Millisecond) {
			runtime.GC()
			if made.Load() == 0 {
				break
			}
		}
		return made.Load()
	}
}

// memoryInUse leaves out what earlier downloads gave back: a sync.Pool lets go
// of it in the second collection.
func memoryInUse() int64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return int64(stats.HeapAlloc + stats.StackInuse)
}

// askWithoutReading asks for target, waits until the server starts to answer,
// and leaves the rest of the answer unread until the test ends.
func askWithoutReading(t *testing.T, addr, target string, headers ...string) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	lines := append([]string{"GET " + target + " HTTP/1.1", "Host: example.com"}, headers...)
	fmt.Fprint(conn, strings.Join(lines, "\r\n")+"\r\n\r\n")
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		t.Fatalf("GET %s got no answer: %v", target, err)
	}
}

func TestFileChangedWhileSentFailsTheDownload(t *testing.T) {
	random := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(random)
	text := hex.EncodeToString(random)

	shorten := func(location string) error { return os.Truncate(location, 1000) }
	write := func(location string, flag int, content string) error {
		f, err := os.OpenFile(location, flag, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(content); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	rewrite := func(location string) error { return write(location, os.O_WRONLY, text[1<<20:2<<20]) }
	extend := func(location string) error { return write(location, os.O_WRONLY|os.O_APPEND, "more") }
	// Data that is added to a file moves its time a moment before its size.
	extendSlowly := func(location string) error {
		now := time.Now()
		if err := os.Chtimes(location, now, now); err != nil {
			return err
		}
		time.AfterFunc(20*time.Millisecond, func() { extend(location) })
		return nil
	}
	replace := func(location string) error {
		if err := write(location+".new", os.O_WRONLY|os.O_CREATE, "another"); err != nil {
			return err
		}
		return os.Rename(location+".new", location)
	}

	// The server hides in its log what looks like the signed token of a visitor.
	const token = "eyJhbGciOiJIUzI1NiJ9.e30.c2ln"

	for _, tt := range []struct {
		name     string
		target   string // "/missing" makes the file the custom 404 page
		file     string // within the site, "file.txt" if empty
		logged   string // how the log writes target, if not as it is
		named    string // how the log writes file, if not as it is
		size     int
		status   int // of the custom 404 page
		known    string
		change   func(location string) error
		complete bool // the visitor gets the whole file as it was
		replaced bool // change gives the name of the file to another one
	}{
		{name: "file made shorter", target: "/file.txt", size: 1 << 20, change: shorten},
		{name: "file made shorter for a visitor with an older compressed copy", target: "/file.txt", size: 1 << 20, known: `"0-gzip"`, change: shorten},
		{name: "file above the ETag limit made shorter", target: "/file.txt", size: 6 << 20, change: shorten},
		{name: "custom 404 page made shorter", target: "/missing", size: 1 << 20, change: shorten, complete: true},
		{name: "custom 404 page sent as found made shorter", target: "/missing", size: 1 << 20, status: http.StatusOK, change: shorten, complete: true},
		{name: "file rewritten in place", target: "/file.txt", size: 1 << 20, change: rewrite},
		{name: "custom 404 page sent as found rewritten in place", target: "/missing", size: 1 << 20, status: http.StatusOK, change: rewrite, complete: true},
		{
			name: "file with a token and a line break in its path made shorter", target: "/docs/" + token + "/new%0Aline.txt?token=" + token, file: "docs/" + token + "/new\nline.txt",
			logged: `/docs/REDACTED/new\nline.txt?token=REDACTED`, named: "docs/REDACTED/new\nline.txt", size: 1 << 20, change: shorten,
		},
		{name: "file with data added at its end", target: "/file.txt", size: 1 << 20, change: extend, complete: true},
		{name: "file with data added at its end a moment after its time moved", target: "/file.txt", size: 1 << 20, change: extendSlowly, complete: true},
		{name: "file replaced by another of its name", target: "/file.txt", size: 1 << 20, change: replace, complete: true, replaced: true},
	} {
		// With "identity", the server compresses and the visitor asks it not to.
		for _, coding := range []string{"", "identity", "gzip", "zstd"} {
			// An answer to HTTP/1.0 ends where the connection closes when it has no
			// Content-Length, as compressed answers do: reverse proxies often ask so.
			for _, proto := range []string{"HTTP/1.1", "HTTP/1.0"} {
				t.Run(strings.TrimSpace(tt.name+" "+coding)+" over "+proto, func(t *testing.T) {
					if tt.file != "" && runtime.GOOS == "windows" {
						t.Skip("a file name can't have a line break here")
					}
					if tt.replaced && runtime.GOOS == "windows" {
						t.Skip("a file can't take the name of one that is open here")
					}

					var logged serverLog
					s := &Server{GzipEnabled: coding != "", LogOutput: &logged}
					var headers []string
					if coding != "" {
						headers = append(headers, "Accept-Encoding: "+coding)
					}
					if tt.known != "" {
						headers = append(headers, "If-None-Match: "+tt.known)
					}

					// net/http reports what it makes of a connection to the standard
					// logger, which the program prints with the rest of its log.
					var alsoLogged serverLog
					log.SetOutput(&alsoLogged)
					defer log.SetOutput(os.Stderr)

					file := cmp.Or(tt.file, "file.txt")
					s.Path = newSite(t, map[string]string{file: ""})
					location, named := filepath.Join(s.Path, file), filepath.Join(s.Path, cmp.Or(tt.named, file))
					if tt.target == "/missing" {
						location = filepath.Join(filepath.Dir(s.Path), "404.html")
						named = location
						s.CustomNotFoundPage, s.CustomNotFoundStatusCode = location, tt.status
					}
					content := text[:tt.size]
					if err := os.WriteFile(location, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					// A rewrite right after would leave the time of the file as it is.
					earlier := time.Now().Add(-time.Hour)
					if err := os.Chtimes(location, earlier, earlier); err != nil {
						t.Fatal(err)
					}

					rest := startDownloadOver(t, proto, startSlowSite(t, s), tt.target, headers...)
					if err := tt.change(location); err != nil {
						t.Fatal(err)
					}
					got, err := rest()

					// The server can end the answer a moment before it logs.
					line := `GET "` + cmp.Or(tt.logged, tt.target) + `" -- ` + proto + " "
					for patience := time.Now().Add(5 * time.Second); !strings.Contains(logged.String(), line) && time.Now().Before(patience); {
						time.Sleep(time.Millisecond)
					}
					if log := logged.String(); !strings.Contains(log, line) || strings.Contains(log, "panic") || strings.Contains(log, token) {
						t.Errorf("the server logged %q, want the line of the request, no panic and no token", log)
					}

					var warnings, wantWarnings []string
					for line := range strings.Lines(logged.String()) {
						if strings.HasPrefix(line, "[WARNING]") && !strings.Contains(line, "non-existent path") {
							warnings = append(warnings, line)
						}
					}
					if !tt.complete {
						wantWarnings = []string{"[WARNING] >>> stopped sending " + strconv.Quote(named) + ": the file changed while it was sent\n"}
					}
					if !slices.Equal(warnings, wantWarnings) {
						t.Errorf("the server warned %q about the download, want %q", warnings, wantWarnings)
					}

					if tt.complete {
						wantStatus := http.StatusOK
						if tt.target == "/missing" && tt.status == 0 {
							wantStatus = http.StatusNotFound
						}
						var etag string
						if wantStatus == http.StatusOK {
							etag = etagOf(content)
							if coding == "gzip" || coding == "zstd" {
								etag = strings.TrimSuffix(etag, `"`) + "-" + coding + `"`
							}
						}
						if err != nil || got.status != wantStatus || got.header.Get("ETag") != etag || decoded(t, coding, got.body) != content {
							t.Errorf("the download = %d with ETag %q, %d bytes and error %v, want %d with ETag %q and the %d bytes the file had", got.status, got.header.Get("ETag"), len(got.body), err, wantStatus, etag, len(content))
						}
						return
					}

					if err == nil {
						t.Errorf("the download ended as a complete answer, %d with %d bytes, want it to fail", got.status, len(got.body))
					}
					if log := alsoLogged.String(); log != "" {
						t.Errorf("the server also logged %q, want nothing else about the download", log)
					}
				})
			}
		}
	}
}

// The server looks at a file after each read, so what it sends is what the file
// had when it looked. Here the file is rewritten where the server has just
// read, while the server waits for the size of a file whose time moved, and
// then grows. A look before the read would be followed by a read of the new
// content, sent as if it were the old one.
func TestDownloadHasNoContentWrittenAfterItsFileWasChecked(t *testing.T) {
	random := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(random)
	text := hex.EncodeToString(random)

	// The server reads this much at a time.
	const size, step = 1 << 20, 32 << 10
	content := text[:size]
	s := &Server{Path: newSite(t, map[string]string{"file.txt": content})}
	location := filepath.Join(s.Path, "file.txt")
	earlier := time.Now().Add(-time.Hour)
	if err := os.Chtimes(location, earlier, earlier); err != nil {
		t.Fatal(err)
	}

	conn, err := net.Dial("tcp", startSlowSite(t, s))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "GET /file.txt HTTP/1.1\r\nHost: example.com\r\n\r\n")
	answer := make([]byte, 1)
	if _, err := conn.Read(answer); err != nil {
		t.Fatalf("GET /file.txt got no answer: %v", err)
	}

	now := time.Now()
	if err := os.Chtimes(location, now, now); err != nil {
		t.Fatal(err)
	}

	// The answer comes to a halt where the server waits for the file.
	if err := conn.(*net.TCPConn).SetReadBuffer(1 << 20); err != nil {
		t.Fatal(err)
	}
	for buf := make([]byte, 64<<10); ; {
		if err := conn.SetReadDeadline(time.Now().Add(25 * time.Millisecond)); err != nil {
			t.Fatal(err)
		}
		n, err := conn.Read(buf)
		answer = append(answer, buf[:n]...)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil {
			t.Fatalf("the download ended after %d bytes with error %v, want it to wait for the file", len(answer), err)
		}
	}
	headers := bytes.Index(answer, []byte("\r\n\r\n")) + len("\r\n\r\n")
	read := len(answer) - headers
	if headers < 4 || read%step != 0 || read+step > size {
		t.Fatalf("the download waits after %d bytes of the file, want it to wait between two reads of %d bytes", read, step)
	}

	f, err := os.OpenFile(location, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte(text[2<<20:2<<20+step]), int64(read)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("more"), size); err != nil {
		t.Fatal(err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.MultiReader(bytes.NewReader(answer), conn)), &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)

	if err != nil || resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") != etagOf(content) {
		t.Fatalf("the download = %d with ETag %q, %d bytes and error %v, want 200 with ETag %q and the %d bytes the file had", resp.StatusCode, resp.Header.Get("ETag"), len(body), err, etagOf(content), size)
	}
	if string(body) != content {
		t.Errorf("the download has the ETag of the content the file had, and other content from byte %d on", len(commonPrefix(string(body), content)))
	}
}

// commonPrefix returns the start that a and b share.
func commonPrefix(a, b string) string {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return a[:n]
}

// A visitor who goes away ends a download early too, and no file changed.
func TestDownloadThatItsVisitorLeavesIsLoggedWithoutWarning(t *testing.T) {
	random := make([]byte, 3<<20)
	rand.NewChaCha8([32]byte{}).Read(random)
	text := hex.EncodeToString(random)

	for _, tt := range []struct {
		name    string
		size    int
		proto   string
		headers []string
	}{
		{name: "file", size: 1 << 20, proto: "HTTP/1.1"},
		{name: "file compressed", size: 1 << 20, proto: "HTTP/1.1", headers: []string{"Accept-Encoding: gzip"}},
		{name: "file compressed over HTTP/1.0", size: 1 << 20, proto: "HTTP/1.0", headers: []string{"Accept-Encoding: gzip"}},
		{name: "file above the ETag limit", size: 6 << 20, proto: "HTTP/1.1"},
		{name: "file above the ETag limit compressed", size: 6 << 20, proto: "HTTP/1.1", headers: []string{"Accept-Encoding: gzip"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logged serverLog
			s := &Server{GzipEnabled: len(tt.headers) > 0, LogOutput: &logged, Path: newSite(t, map[string]string{"file.txt": text[:tt.size]})}
			addr := startSlowSite(t, s)

			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
				t.Fatal(err)
			}
			lines := append([]string{"GET /file.txt " + tt.proto, "Host: example.com"}, tt.headers...)
			fmt.Fprint(conn, strings.Join(lines, "\r\n")+"\r\n\r\n")
			if _, err := conn.Read(make([]byte, 1)); err != nil {
				t.Fatalf("GET /file.txt got no answer: %v", err)
			}
			conn.Close()

			line := `GET "/file.txt" -- ` + tt.proto + " 200 OK"
			for patience := time.Now().Add(5 * time.Second); !strings.Contains(logged.String(), line) && time.Now().Before(patience); {
				time.Sleep(time.Millisecond)
			}
			if log := logged.String(); !strings.Contains(log, line) || strings.Contains(log, "[WARNING]") {
				t.Errorf("the server logged %q, want the line of the request and no warning", log)
			}
		})
	}
}

// decoded returns body without its coding, "gzip", "zstd", or any other for
// none.
func decoded(t *testing.T, coding, body string) string {
	t.Helper()

	var plain io.Reader = strings.NewReader(body)
	switch coding {
	case "gzip":
		gz, err := gzip.NewReader(plain)
		if err != nil {
			t.Fatal(err)
		}
		plain = gz
	case "zstd":
		zs, err := zstd.NewReader(plain)
		if err != nil {
			t.Fatal(err)
		}
		defer zs.Close()
		plain = zs
	}

	content, err := io.ReadAll(plain)
	if err != nil {
		t.Fatalf("unable to decode a body of %d bytes as %q: %v", len(body), coding, err)
	}
	return string(content)
}

// startSlowSite is startSite for visitors on a slow line: the system takes
// only a few kilobytes of an answer off the server before the visitor reads.
func startSlowSite(t *testing.T, s *Server) string {
	t.Helper()

	startSite(t, s)
	ts := httptest.NewUnstartedServer(s.router())
	ts.Listener = smallWriteBuffers{ts.Listener}
	ts.Start()
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String()
}

type smallWriteBuffers struct{ net.Listener }

func (l smallWriteBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return conn, conn.(*net.TCPConn).SetWriteBuffer(32 << 10)
}

// startDownload asks for target and waits until the server starts to answer.
// The function it returns reads the answer, which is not complete if that
// returns an error.
func startDownload(t *testing.T, addr, target string, headers ...string) func() (visit, error) {
	t.Helper()

	return startDownloadOver(t, "HTTP/1.1", addr, target, headers...)
}

// startDownloadOver is startDownload for a visitor who speaks proto.
func startDownloadOver(t *testing.T, proto, addr, target string, headers ...string) func() (visit, error) {
	t.Helper()

	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.(*net.TCPConn).SetReadBuffer(4096); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}

	lines := append([]string{"GET " + target + " " + proto, "Host: example.com"}, headers...)
	fmt.Fprint(conn, strings.Join(lines, "\r\n")+"\r\n\r\n")
	reader := bufio.NewReader(conn)
	if _, err := reader.Peek(1); err != nil {
		t.Fatalf("GET %s got no answer: %v", target, err)
	}

	return func() (visit, error) {
		if err := conn.(*net.TCPConn).SetReadBuffer(1 << 20); err != nil {
			return visit{}, fmt.Errorf("unable to read the answer to GET %s faster: %w", target, err)
		}
		resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
		if err != nil {
			return visit{}, fmt.Errorf("GET %s got no answer: %w", target, err)
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			err = fmt.Errorf("unable to read the answer to GET %s: %w", target, err)
		}
		return visit{status: resp.StatusCode, header: resp.Header, body: string(body)}, err
	}
}

type closeOnFirstWriteResponse struct {
	header http.Header
	status int
	file   *os.File
	closed bool
}

func (w *closeOnFirstWriteResponse) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *closeOnFirstWriteResponse) WriteHeader(code int) {
	w.status = code
}

func (w *closeOnFirstWriteResponse) Write(p []byte) (int, error) {
	if !w.closed {
		w.closed = true
		_ = w.file.Close()
	}
	return len(p), nil
}

// isClosedFileStatErr reports whether err is the error (*os.File).Stat returns
// for a closed file on this OS. On Windows, os/stat_windows.go passes
// InvalidHandle to GetFileType, returning Win32 ERROR_INVALID_HANDLE (6).
func isClosedFileStatErr(err error) bool {
	if errors.Is(err, os.ErrClosed) {
		return true
	}
	return runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(6))
}

func TestServeFileLogsNonChangeReadError(t *testing.T) {
	t.Parallel()

	content := strings.Repeat("a", smallFile+1)
	wantETag := etagOf(content)

	tests := []struct {
		name         string
		etagDisabled bool
		wantETag     string
		wantSubstrs  []string
	}{
		{
			name:         "ETag disabled",
			etagDisabled: true,
			wantETag:     "",
			wantSubstrs:  []string{os.ErrClosed.Error()},
		},
		{
			name:         "ETag enabled",
			etagDisabled: false,
			wantETag:     wantETag,
			wantSubstrs:  []string{"failed to stat file: "},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var logged serverLog
			s := &Server{
				Path:             newSite(t, map[string]string{"large.txt": content}),
				ETagDisabled:     tt.etagDisabled,
				etagMaxSizeBytes: 5 << 20,
				LogOutput:        &logged,
			}
			location := filepath.Join(s.Path, "large.txt")
			f, err := os.Open(location)
			if err != nil {
				t.Fatalf("Open(%q) error = %v", location, err)
			}
			t.Cleanup(func() { _ = f.Close() })

			w := &closeOnFirstWriteResponse{file: f}
			s.serveFile(f, location, w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/large.txt", nil))

			if w.status != http.StatusOK {
				t.Errorf("serveFile status = %d, want %d", w.status, http.StatusOK)
			}
			if gotETag := w.Header().Get("ETag"); gotETag != tt.wantETag {
				t.Errorf("serveFile ETag = %q, want %q", gotETag, tt.wantETag)
			}

			got := logged.String()
			wantQuoted := strconv.Quote(location)
			if !strings.Contains(got, "[WARNING]") || !strings.Contains(got, "stopped sending "+wantQuoted) {
				t.Errorf("serveFile logged %q, want warning with %q", got, "stopped sending "+wantQuoted)
			}
			for _, sub := range tt.wantSubstrs {
				if !strings.Contains(got, sub) {
					t.Errorf("serveFile logged %q, want %q", got, sub)
				}
			}
			if !tt.etagDisabled {
				wantClosedErr := strings.Contains(got, os.ErrClosed.Error()) ||
					(runtime.GOOS == "windows" && strings.Contains(got, syscall.Errno(6).Error()))
				if !wantClosedErr {
					t.Errorf("serveFile logged %q, want closed-file stat error", got)
				}
			}
		})
	}
}

func TestSteadyContentCheckOmitsFileName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret-file-name.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		t.Fatalf("Stat(%q) error = %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(%q) error = %v", path, err)
	}

	c := &steadyContent{
		SectionReader: io.NewSectionReader(f, 0, info.Size()),
		f:             f,
		info:          info,
	}
	err = c.check()
	if !isClosedFileStatErr(err) {
		t.Errorf("steadyContent.check() error = %v, want closed-file stat error", err)
	}
	wantPrefix := "failed to stat file: "
	if err == nil || !strings.HasPrefix(err.Error(), wantPrefix) || strings.Contains(err.Error(), f.Name()) || strings.Contains(err.Error(), strconv.Quote(f.Name())) {
		t.Errorf("steadyContent.check() error = %q, want prefix %q without file name %q", err, wantPrefix, f.Name())
	}
}

type mockReadSeeker struct {
	readFn func(p []byte) (int, error)
	seekFn func(offset int64, whence int) (int64, error)
}

func (m *mockReadSeeker) Read(p []byte) (int, error) {
	if m.readFn == nil {
		return 0, errors.New("mockReadSeeker.Read: readFn not implemented")
	}
	return m.readFn(p)
}

func (m *mockReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if m.seekFn == nil {
		return 0, errors.New("mockReadSeeker.Seek: seekFn not implemented")
	}
	return m.seekFn(offset, whence)
}

func TestFingerprintReturnsNonChangeErrors(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		checkErr func(error) bool
		wantDesc string
		wantMsg  string
	}{
		{
			name:     "read failure",
			content:  "hello world",
			checkErr: func(err error) bool { return errors.Is(err, os.ErrClosed) },
			wantDesc: os.ErrClosed.Error(),
			wantMsg:  "read file",
		},
		{
			name:     "stat failure",
			content:  "",
			checkErr: isClosedFileStatErr,
			wantDesc: "closed-file stat error",
			wantMsg:  "stat file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "file.txt")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatalf("WriteFile(%q) error = %v", path, err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatalf("Open(%q) error = %v", path, err)
			}
			info, err := f.Stat()
			if err != nil {
				f.Close()
				t.Fatalf("Stat(%q) error = %v", path, err)
			}
			if err := f.Close(); err != nil {
				t.Fatalf("Close(%q) error = %v", path, err)
			}

			gotReader, gotETag, gotErr := fingerprint(f, info)
			if gotReader != f || gotETag != "" {
				t.Errorf("fingerprint() = (%v, %q), want original file and empty ETag", gotReader, gotETag)
			}
			if !tt.checkErr(gotErr) || !strings.Contains(gotErr.Error(), tt.wantMsg) {
				t.Errorf("fingerprint() error = %v, want %s containing %q", gotErr, tt.wantDesc, tt.wantMsg)
			}
		})
	}
}

func TestWatchedContentRecordsFirstNonChangeError(t *testing.T) {
	firstErr := errors.New("disk read failed")
	secondErr := errors.New("later failure")
	seekErr := errors.New("seek failed")

	tests := []struct {
		name        string
		reads       []error
		seekErr     error
		wantChanged bool
		wantErr     error
	}{
		{name: "seek error after EOF", reads: []error{io.EOF}, seekErr: seekErr, wantErr: seekErr},
		{name: "keeps first non-change error", reads: []error{firstErr, secondErr}, wantErr: firstErr},
		{name: "records errFileChanged separately", reads: []error{errFileChanged}, wantChanged: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			i := 0
			mock := &mockReadSeeker{
				readFn: func([]byte) (int, error) {
					err := tt.reads[i]
					i++
					return 0, err
				},
				seekFn: func(int64, int) (int64, error) {
					return 0, tt.seekErr
				},
			}
			c := &watchedContent{ReadSeeker: mock, size: 10}
			for range tt.reads {
				_, _ = c.Read(make([]byte, 4))
			}

			if got := c.changed.Load(); got != tt.wantChanged {
				t.Errorf("watchedContent.changed = %v, want %v", got, tt.wantChanged)
			}
			var gotErr error
			if p := c.readErr.Load(); p != nil {
				gotErr = *p
			}
			if !errors.Is(gotErr, tt.wantErr) {
				t.Errorf("watchedContent.readErr = %v, want %v", gotErr, tt.wantErr)
			}
		})
	}
}
