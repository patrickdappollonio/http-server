package server

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const outsideContent = "outside content"

// startSite runs the startup steps of a real server and returns its address.
func startSite(t *testing.T, s *Server) string {
	t.Helper()

	s.Port = 5000
	s.ETagMaxSize = "5M"
	if s.LogOutput == nil {
		s.LogOutput = io.Discard
	}

	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() returned unexpected error: %v", err)
	}
	if err := s.LoadRedirectionsIfEnabled(); err != nil {
		t.Fatalf("LoadRedirectionsIfEnabled() returned unexpected error: %v", err)
	}

	templates, err := s.generateTemplates()
	if err != nil {
		t.Fatalf("generateTemplates() returned unexpected error: %v", err)
	}
	s.templates = templates

	ts := httptest.NewServer(s.router())
	t.Cleanup(ts.Close)
	return ts.Listener.Addr().String()
}

type visit struct {
	status int
	header http.Header
	body   string
}

// get sends target exactly as written: http.Client would clean it first.
func get(t *testing.T, addr, target string, headers ...string) visit {
	t.Helper()

	return request(t, addr, http.MethodGet, target, headers...)
}

// request is get for any method.
func request(t *testing.T, addr, method, target string, headers ...string) visit {
	t.Helper()

	got, err := send(addr, method, target, headers...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// send is request for goroutines, which can't stop the test. The body it
// returns is everything that comes after the headers, also where the method
// allows none.
func send(addr, method, target string, headers ...string) (visit, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return visit{}, fmt.Errorf("unable to connect to %q: %w", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	lines := method + " " + target + " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n"
	for _, h := range headers {
		lines += h + "\r\n"
	}
	fmt.Fprint(conn, lines+"\r\n")

	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: method})
	if err != nil {
		return visit{}, fmt.Errorf("%s %s got no answer: %w", method, target, err)
	}
	defer resp.Body.Close()

	content := io.Reader(resp.Body)
	if method == http.MethodHead {
		content = reader
	}
	body, err := io.ReadAll(content)
	if err != nil {
		return visit{}, fmt.Errorf("unable to read the answer to %s %s: %w", method, target, err)
	}
	return visit{status: resp.StatusCode, header: resp.Header, body: string(body)}, nil
}

// writeFiles creates files under dir, given as slash-separated name and content pairs.
func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()

	for name, content := range files {
		location := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
			t.Fatalf("unable to create folder for %q: %v", name, err)
		}
		if err := os.WriteFile(location, []byte(content), 0o644); err != nil {
			t.Fatalf("unable to write %q: %v", name, err)
		}
	}
}

// newSite creates a served folder next to a file visitors have no business reading.
func newSite(t *testing.T, files map[string]string) string {
	t.Helper()

	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{"outside.txt": outsideContent})
	served := filepath.Join(parent, "served")
	writeFiles(t, served, files)
	return served
}

func wantNotFound(t *testing.T, addr, target string) {
	t.Helper()

	got := get(t, addr, target)
	if got.status != http.StatusNotFound {
		t.Errorf("GET %s status = %d, want 404", target, got.status)
	}
	for _, leak := range []string{outsideContent, "outside.txt"} {
		if strings.Contains(got.body, leak) {
			t.Errorf("GET %s exposed %q", target, leak)
		}
	}
}

func wantBody(t *testing.T, addr, target, want string) {
	t.Helper()

	got := get(t, addr, target)
	if got.status != http.StatusOK || got.body != want {
		t.Errorf("GET %s = %d %q, want 200 %q", target, got.status, got.body, want)
	}
}

func TestDotSegmentsAreNotFound(t *testing.T) {
	for _, prefix := range []string{"/", "/files/"} {
		served := newSite(t, map[string]string{"page.txt": "page", "sub/inner.txt": "inner"})
		addr := startSite(t, &Server{Path: served, PathPrefix: prefix})

		for _, target := range []string{
			"..",
			"../",
			"../outside.txt",
			"../index.html",
			"..%2foutside.txt",
			"%2e%2e/outside.txt",
			"%2e%2e%2foutside.txt",
			"%2E%2E/",
			".%2e/outside.txt",
			"sub/../../outside.txt",
			"sub/../page.txt",
			"sub/..",
			"./page.txt",
			"%2e/page.txt",
			"page.txt/.",
			"page.txt/x/..",
			"/../outside.txt",
		} {
			t.Run(prefix+target, func(t *testing.T) {
				wantNotFound(t, addr, prefix+target)
			})
		}
	}
}

func TestWindowsPathSyntaxCannotEscape(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "sub/inner.txt": "inner"})
	addr := startSite(t, &Server{Path: served})

	drive := filepath.ToSlash(filepath.Join(filepath.Dir(served), "outside.txt"))
	for _, target := range []string{
		`/..\outside.txt`,
		"/..%5coutside.txt",
		"/sub/..%5c..%5coutside.txt",
		"/..%5c",
		"/..%20/",
		"/..%20.",
		"/" + drive,
		"//" + drive,
		"/sub%5cinner.txt",
		"/page.txt::$DATA",
		"/NUL",
	} {
		t.Run(target, func(t *testing.T) {
			wantNotFound(t, addr, target)
		})
	}
}

func TestRepeatedSlashesReachTheSameFile(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "sub/inner.txt": "inner"})

	for _, prefix := range []string{"/", "/files/"} {
		addr := startSite(t, &Server{Path: served, PathPrefix: prefix})

		wantBody(t, addr, prefix+"page.txt", "page")
		wantBody(t, addr, prefix+"/page.txt", "page")
		wantBody(t, addr, prefix+"sub//inner.txt", "inner")
		wantBody(t, addr, prefix+"/sub///inner.txt", "inner")
	}
}

func TestSettingsAndRulesNamesAreHiddenInAnySpelling(t *testing.T) {
	const secret = "# keep private"

	served := newSite(t, map[string]string{
		"page.txt":                      "page",
		".http-server.yaml":             secret,
		".HTTP-Server.json":             secret,
		"_redirects":                    secret,
		"_Redirects":                    secret,
		"_redirections":                 secret,
		"_REDIRECTIONS":                 secret,
		"_redirectſ":                    secret,
		"sub/_redirections":             secret,
		"sub/inner.txt":                 "inner",
		".http-server.d/note.txt":       secret,
		".http-server.d/deep/note.txt":  secret,
		".http-server.d/web/index.html": secret,
		"_redirects.d/note.txt":         "a different name",
	})

	hidden := []string{
		".http-server.yaml",
		".http-server.yaml/",
		".http-server.yaml/.",
		".http-server.yaml/x/..",
		".http-server.yaml//",
		".http-server.yaml/x",
		"%2ehttp-server%2eyaml",
		".HTTP-Server.json",
		".HTTP-SERVER.YAML",
		"_redirects",
		"_Redirects",
		"_redirections",
		"_redirections/",
		"_REDIRECTIONS",
		"_redirect%C5%BF",
		"sub/_redirections",
		".http-server.d",
		".http-server.d/",
		".http-server.d/note.txt",
		".http-server.d//note.txt",
		".http-server.d/deep/",
		".http-server.d/deep/note.txt",
		".http-server.d/web/",
		".HTTP-SERVER.D/note.txt",
	}

	for _, prefix := range []string{"/", "/files/"} {
		addr := startSite(t, &Server{Path: served, PathPrefix: prefix, ConfigFilePrefix: ".http-server"})

		for _, target := range hidden {
			t.Run(prefix+target, func(t *testing.T) {
				got := get(t, addr, prefix+target)
				if got.status != http.StatusNotFound || strings.Contains(got.body, secret) {
					t.Errorf("GET %s = %d %q, want 404", prefix+target, got.status, got.body)
				}
			})
		}

		listing := get(t, addr, prefix+"?output=plain-list")
		if want := "_redirects.d/\nsub/\npage.txt\n"; listing.body != want {
			t.Errorf("GET %s listing = %q, want %q", prefix, listing.body, want)
		}
		if got := get(t, addr, prefix+"sub/?output=plain-list"); got.body != "inner.txt\n" {
			t.Errorf("GET %ssub/ listing = %q, want only inner.txt", prefix, got.body)
		}

		wantBody(t, addr, prefix+"_redirects.d/note.txt", "a different name")
	}
}

func TestPathPrefixMaySpellAHiddenName(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	addr := startSite(t, &Server{Path: served, PathPrefix: "/_redirects/"})

	wantBody(t, addr, "/_redirects/page.txt", "page")
}

// link creates a symbolic link, as slash-separated paths, at name inside dir.
func link(t *testing.T, target, dir, name string) {
	t.Helper()

	location := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatalf("unable to create folder for %q: %v", name, err)
	}
	if err := os.Symlink(filepath.FromSlash(target), location); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	t.Cleanup(func() { os.Remove(location) })
}

// relink points an existing link somewhere else, in one step where the system
// can rename over a link to a folder, which Windows can't.
func relink(t *testing.T, target, dir, name string) {
	t.Helper()

	link(t, target, dir, name+".new")
	if runtime.GOOS == "windows" {
		os.Remove(filepath.Join(dir, name))
	}
	if err := os.Rename(filepath.Join(dir, name+".new"), filepath.Join(dir, name)); err != nil {
		t.Fatalf("unable to re-point %q: %v", name, err)
	}
}

func TestLinksLeadingOutsideAreNotFound(t *testing.T) {
	served := newSite(t, map[string]string{
		"page.txt":                "page",
		".http-server.old.yaml":   outsideContent,
		".http-server.d/note.txt": outsideContent,
	})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{
		"private/note.txt":      outsideContent,
		"private/doc.md":        outsideContent,
		"served-too/note.txt":   outsideContent,
		"private/deep/note.txt": outsideContent,
	})

	link(t, "../../outside.txt", served, "links/relative.txt")
	link(t, parent+"/outside.txt", served, "links/absolute.txt")
	link(t, "absolute.txt", served, "links/chain.txt")
	link(t, parent+"/private", served, "links/folder")
	link(t, parent+"/served-too/note.txt", served, "links/sibling.txt")
	link(t, parent+"/private/doc.md", served, "links/doc.md")
	link(t, parent, served, "links/parent")
	link(t, "../.http-server.old.yaml", served, "links/settings.txt")
	link(t, "../.http-server.d", served, "links/hidden")
	link(t, "../page.txt", served, "links/inside.txt")
	link(t, parent+"/outside.txt", served, "index/index.html")
	link(t, parent+"/outside.txt", served, "index-htm/index.htm")
	link(t, parent+"/private/doc.md", served, "readme/README.md")
	writeFiles(t, served, map[string]string{"readme/page.txt": "page"})

	for _, renderAll := range []bool{false, true} {
		addr := startSite(t, &Server{Path: served, ConfigFilePrefix: ".http-server", FullMarkdownRender: renderAll})

		for _, target := range []string{
			"/links/relative.txt",
			"/links/absolute.txt",
			"/links/absolute.txt/x",
			"/links/chain.txt",
			"/links/folder",
			"/links/folder/",
			"/links/folder/note.txt",
			"/links/folder/deep/",
			"/links/folder/missing.txt",
			"/links/folder/note.txt/x",
			"/links/sibling.txt",
			"/links/doc.md",
			"/links/parent/",
			"/links/parent/outside.txt",
			"/links/settings.txt",
			"/links/hidden/",
			"/links/hidden/note.txt",
			"/index/",
			"/index-htm/",
			"/readme/README.md",
		} {
			t.Run(fmt.Sprintf("%s renderAll=%v", target, renderAll), func(t *testing.T) {
				wantNotFound(t, addr, target)
			})
		}

		if got := get(t, addr, "/links/?output=plain-list"); got.body != "inside.txt\n" {
			t.Errorf("GET /links/ listing = %q, want only inside.txt", got.body)
		}

		got := get(t, addr, "/readme/")
		if got.status != http.StatusOK || !strings.Contains(got.body, "page.txt") {
			t.Errorf("GET /readme/ = %d, want a listing with page.txt", got.status)
		}
		if strings.Contains(got.body, outsideContent) || strings.Contains(got.body, "README.md") {
			t.Error("GET /readme/ exposed a Markdown file from outside the served folder")
		}
	}
}

func TestLinksStayingInsideKeepWorking(t *testing.T) {
	served := newSite(t, map[string]string{
		"page.txt":          "page",
		"sub/inner.txt":     "inner",
		"data/home":         "<html>home</html>",
		"data/doc":          "# Welcome",
		"data/deep/far.txt": "far",
	})
	parent := filepath.Dir(served)

	link(t, served, parent, "current")
	link(t, "../page.txt", served, "links/relative.txt")
	link(t, served+"/page.txt", served, "links/absolute.txt")
	link(t, parent+"/current/page.txt", served, "links/roundabout.txt")
	link(t, "relative.txt", served, "links/chain.txt")
	link(t, "../sub", served, "links/folder")
	link(t, served+"/sub", served, "links/absolute-folder")
	link(t, "../data/deep", served, "links/deep")
	link(t, "deep/../home", served, "links/after-folder.html")
	link(t, "..", served, "links/top")
	link(t, "../data/home", served, "index/index.html")
	link(t, "../data/doc", served, "readme/README.md")

	addr := startSite(t, &Server{Path: served})

	wantBody(t, addr, "/links/relative.txt", "page")
	wantBody(t, addr, "/links/absolute.txt", "page")
	wantBody(t, addr, "/links/roundabout.txt", "page")
	wantBody(t, addr, "/links/chain.txt", "page")
	wantBody(t, addr, "/links/folder/inner.txt", "inner")
	wantBody(t, addr, "/links/absolute-folder/inner.txt", "inner")
	wantBody(t, addr, "/links/top/page.txt", "page")
	wantBody(t, addr, "/index/", "<html>home</html>")

	// "deep/.." is the parent of the folder "deep" leads to, not of the link.
	wantBody(t, addr, "/links/after-folder.html", "<html>home</html>")
	if got := get(t, addr, "/links/after-folder.html").header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type of a linked .html file = %q, want it chosen from the requested name", got)
	}

	if got := get(t, addr, "/readme/"); !strings.Contains(got.body, "Welcome") {
		t.Errorf("GET /readme/ = %d, want the linked README rendered", got.status)
	}
	if got := get(t, addr, "/links/folder"); got.status != http.StatusMovedPermanently || got.header.Get("Location") != "/links/folder/" {
		t.Errorf("GET /links/folder = %d to %q, want 301 to /links/folder/", got.status, got.header.Get("Location"))
	}

	want := "absolute-folder\nabsolute.txt\nafter-folder.html\nchain.txt\ndeep\nfolder\nrelative.txt\nroundabout.txt\ntop\n"
	if got := get(t, addr, "/links/?output=plain-list"); got.body != want {
		t.Errorf("GET /links/ listing = %q, want %q", got.body, want)
	}
}

func TestRepointingTheServedFolderTakesEffect(t *testing.T) {
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		"v1/page.txt":  "one",
		"v2/page.txt":  "two",
		"v2/fresh.txt": "fresh",
	})
	link(t, parent+"/current/page.txt", parent, "v1/same.txt")
	link(t, parent+"/current/page.txt", parent, "v2/same.txt")
	link(t, "v1", parent, "current")

	addr := startSite(t, &Server{Path: filepath.Join(parent, "current")})
	wantBody(t, addr, "/page.txt", "one")
	wantBody(t, addr, "/same.txt", "one")
	wantBody(t, addr, "/?output=plain-list", "page.txt\nsame.txt\n")

	relink(t, "v2", parent, "current")
	wantBody(t, addr, "/page.txt", "two")
	wantBody(t, addr, "/same.txt", "two")
	wantBody(t, addr, "/?output=plain-list", "fresh.txt\npage.txt\nsame.txt\n")
}

func TestKubernetesStyleMountSwapTakesEffect(t *testing.T) {
	served := newSite(t, map[string]string{
		"..2026_01/page.txt": "one",
		"..2026_02/page.txt": "two",
	})
	link(t, "..2026_01", served, "..data")
	link(t, "..data/page.txt", served, "page.txt")

	addr := startSite(t, &Server{Path: served})
	wantBody(t, addr, "/page.txt", "one")

	relink(t, "..2026_02", served, "..data")
	if err := os.RemoveAll(filepath.Join(served, "..2026_01")); err != nil {
		t.Fatal(err)
	}
	wantBody(t, addr, "/page.txt", "two")
}

func TestOrdinaryFilesKeepTheirAnswers(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "0123456789"})
	addr := startSite(t, &Server{Path: served, ETagDisabled: true})

	full := get(t, addr, "/page.txt")
	if full.header.Get("Accept-Ranges") != "bytes" || full.header.Get("Last-Modified") == "" || full.header.Get("Content-Length") != "10" {
		t.Errorf("GET /page.txt headers = %v, want ranges, modification time and length", full.header)
	}

	part := get(t, addr, "/page.txt", "Range: bytes=2-4")
	if part.status != http.StatusPartialContent || part.body != "234" {
		t.Errorf("GET /page.txt bytes 2-4 = %d %q, want 206 \"234\"", part.status, part.body)
	}

	// A name that is not valid UTF-8 is legal on Linux.
	if err := os.WriteFile(filepath.Join(served, "caf\xe9.txt"), []byte("latin"), 0o644); err == nil {
		wantBody(t, addr, "/caf%E9.txt", "latin")
	}
}

// serverLog collects what a running server logs.
type serverLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *serverLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *serverLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

// The server opens every folder on the way to a file, so that the file can't
// be swapped for one outside the served folder. A folder it may enter but not
// read, such as one with mode 0711 owned by someone else, is the price.
func TestFoldersTheServerCannotReadAreNotServed(t *testing.T) {
	served := newSite(t, map[string]string{"locked/page.txt": "page", "locked/sub/inner.txt": "inner"})

	locked := filepath.Join(served, "locked")
	if err := os.Chmod(locked, 0o311); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("this user can read a folder whatever its mode")
	}

	var logged serverLog
	addr := startSite(t, &Server{Path: served, LogOutput: &logged})

	for _, target := range []string{"/locked/page.txt", "/locked/sub/inner.txt", "/locked/sub/", "/locked/"} {
		t.Run(target, func(t *testing.T) {
			earlier := len(logged.String())

			got := get(t, addr, target)
			if got.status != http.StatusInternalServerError && got.status != http.StatusNotFound {
				t.Errorf("GET %s = %d %q, want an error or 404", target, got.status, got.body)
			}
			if strings.Contains(got.body, served) || strings.Contains(got.body, "denied") {
				t.Errorf("GET %s = %q, want no details", target, got.body)
			}
			if entry := logged.String()[earlier:]; !strings.Contains(entry, "permission denied") {
				t.Errorf("GET %s logged %q, want it to name the missing permission", target, entry)
			}
		})
	}
}

// Kubernetes deletes the old version of a mount right after switching to the
// new one. A visitor who asks at that moment gets one of the two, never a 404.
func TestRequestsDuringAMountSwapAreAnswered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows can't switch a folder link in one step")
	}

	served := newSite(t, map[string]string{"..v0/page.txt": "page"})
	link(t, "..v0", served, "..data")
	link(t, "..data/page.txt", served, "page.txt")
	addr := startSite(t, &Server{Path: served})

	for i := 1; i <= 300; i++ {
		writeFiles(t, served, map[string]string{fmt.Sprintf("..v%d/page.txt", i): "page"})

		var visitors sync.WaitGroup
		for range 8 {
			visitors.Go(func() {
				resp, err := http.Get("http://" + addr + "/page.txt")
				if err != nil {
					t.Errorf("GET /page.txt during swap %d: %v", i, err)
					return
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("GET /page.txt during swap %d = %d, want 200", i, resp.StatusCode)
				}
			})
		}

		relink(t, fmt.Sprintf("..v%d", i), served, "..data")
		if err := os.RemoveAll(filepath.Join(served, fmt.Sprintf("..v%d", i-1))); err != nil {
			t.Fatal(err)
		}
		visitors.Wait()
	}
}

func hardLink(t *testing.T, dir, target, name string) {
	t.Helper()

	location := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, filepath.FromSlash(target)), location); err != nil {
		t.Skipf("hard links are not available: %v", err)
	}
}

func TestActiveSettingsAndRulesAreHiddenUnderPublicNames(t *testing.T) {
	const secret = "# keep private"

	served := newSite(t, map[string]string{
		"page.txt":          "page",
		"config/app.yaml":   secret,
		"config/next.yaml":  secret,
		"config/other.yaml": "public",
		"config/rules.txt":  secret,
	})
	link(t, "config/app.yaml", served, ".http-server.yaml")
	link(t, "config/rules.txt", served, "_redirections")
	hardLink(t, served, "config/app.yaml", "copies/settings.txt")
	hardLink(t, served, "config/rules.txt", "copies/rules.txt")
	hardLink(t, served, "config/app.yaml", "index/index.html")
	hardLink(t, served, "config/app.yaml", "readme/README.md")

	addr := startSite(t, &Server{
		Path:             served,
		ConfigFilePrefix: ".http-server",
		SettingsFile:     filepath.Join(served, ".http-server.yaml"),
	})

	for _, target := range []string{
		"/config/app.yaml",
		"/config/rules.txt",
		"/copies/settings.txt",
		"/copies/rules.txt",
		"/index/",
		"/readme/README.md",
	} {
		t.Run(target, func(t *testing.T) {
			got := get(t, addr, target)
			if got.status != http.StatusNotFound || strings.Contains(got.body, "keep private") {
				t.Errorf("GET %s = %d %q, want 404", target, got.status, got.body)
			}
		})
	}

	wantBody(t, addr, "/config/other.yaml", "public")
	wantBody(t, addr, "/config/?output=plain-list", "next.yaml\nother.yaml\n")
	wantBody(t, addr, "/copies/?output=plain-list", "")
	if got := get(t, addr, "/readme/"); got.status != http.StatusOK || strings.Contains(got.body, "keep private") {
		t.Errorf("GET /readme/ = %d, want a listing without the settings", got.status)
	}

	relink(t, "config/next.yaml", served, ".http-server.yaml")
	wantNotFound(t, addr, "/config/next.yaml")
	relink(t, "config/other.yaml", served, "_redirections")
	wantNotFound(t, addr, "/config/other.yaml")

	// The server still runs on what it read at startup.
	for _, target := range []string{
		"/config/app.yaml",
		"/config/rules.txt",
		"/copies/settings.txt",
		"/copies/rules.txt",
	} {
		t.Run(target+" after its path leads elsewhere", func(t *testing.T) {
			got := get(t, addr, target)
			if got.status != http.StatusNotFound || strings.Contains(got.body, "keep private") {
				t.Errorf("GET %s = %d %q, want 404", target, got.status, got.body)
			}
		})
	}
	wantBody(t, addr, "/config/?output=plain-list", "")
}

func TestCustomNotFoundPage(t *testing.T) {
	const secret = "# keep private"

	newFiles := func(t *testing.T) (string, *Server) {
		served := newSite(t, map[string]string{
			"page.txt":              "page",
			"app.yaml":              secret,
			"rules.txt":             secret,
			"_redirects":            secret,
			".http-server.old.yaml": secret,
			"folder/page.txt":       "page",
		})
		writeFiles(t, filepath.Dir(served), map[string]string{"pages/404.html": "custom page"})
		return served, &Server{
			Path:             served,
			ConfigFilePrefix: ".http-server",
			SettingsFile:     filepath.Join(served, "app.yaml"),
			Port:             5000,
			ETagMaxSize:      "5M",
			LogOutput:        io.Discard,
		}
	}

	useRulesFile := func(t *testing.T, served string) {
		link(t, "rules.txt", served, "_redirections")
	}

	wrong := map[string]func(t *testing.T, served string) string{
		"a folder":           func(_ *testing.T, served string) string { return filepath.Join(served, "folder") },
		"the settings file":  func(_ *testing.T, served string) string { return filepath.Join(served, "app.yaml") },
		"a settings name":    func(_ *testing.T, served string) string { return filepath.Join(served, ".http-server.old.yaml") },
		"another rules name": func(_ *testing.T, served string) string { return filepath.Join(served, "_redirects") },
		"the rules file": func(t *testing.T, served string) string {
			useRulesFile(t, served)
			return filepath.Join(served, "rules.txt")
		},
		"the rules name": func(t *testing.T, served string) string {
			useRulesFile(t, served)
			return filepath.Join(served, "_redirections")
		},
		"a link to a settings name": func(t *testing.T, served string) string {
			link(t, ".http-server.old.yaml", served, "404.html")
			return filepath.Join(served, "404.html")
		},
		"a copy of the settings file": func(t *testing.T, served string) string {
			hardLink(t, served, "app.yaml", "404.html")
			return filepath.Join(served, "404.html")
		},
		"a settings-named link with trailing dot": func(t *testing.T, served string) string {
			link(t, "page.txt", served, ".http-server-link")
			return filepath.Join(served, ".http-server-link") + string(filepath.Separator) + "."
		},
		"a settings-named link with trailing slashes and dots": func(t *testing.T, served string) string {
			link(t, "page.txt", served, ".http-server-link")
			sep := string(filepath.Separator)
			return filepath.Join(served, ".http-server-link") + sep + "." + sep + "." + sep
		},
		"a _redirects link with trailing dot": func(t *testing.T, served string) string {
			parent := filepath.Dir(served)
			link(t, "pages/404.html", parent, "_redirects")
			return filepath.Join(parent, "_redirects") + string(filepath.Separator) + "."
		},
		"a _redirections link with trailing dot": func(t *testing.T, served string) string {
			parent := filepath.Dir(served)
			link(t, "pages/404.html", parent, "_redirections")
			return filepath.Join(parent, "_redirections") + string(filepath.Separator) + "."
		},
	}

	const (
		folder = "it is a folder"
		own    = "it is the settings file or the redirections file of this server"
		hidden = "is hidden from visitors: use another name"
	)

	reasons := map[string]string{
		"a folder":                                folder,
		"the settings file":                       own,
		"a settings name":                         hidden,
		"another rules name":                      hidden,
		"the rules file":                          own,
		"the rules name":                          own,
		"a link to a settings name":               hidden,
		"a copy of the settings file":             own,
		"a settings-named link with trailing dot": hidden,
		"a settings-named link with trailing slashes and dots": hidden,
		"a _redirects link with trailing dot":                  hidden,
		"a _redirections link with trailing dot":               hidden,
	}

	for name, choose := range wrong {
		t.Run(name+" stops startup with the reason that applies", func(t *testing.T) {
			served, s := newFiles(t)
			s.CustomNotFoundPage = choose(t, served)

			err := s.Validate()
			if err == nil {
				t.Fatalf("Validate() accepted a custom 404 page that is %s", name)
			}

			for _, reason := range []string{folder, own, hidden} {
				if got, want := strings.Contains(err.Error(), reason), reason == reasons[name]; got != want {
					t.Errorf("Validate() with a custom 404 page that is %s = %q, says %q = %v, want %v", name, err, reason, got, want)
				}
			}
		})

		t.Run(name+" swapped in later is not served", func(t *testing.T) {
			served, s := newFiles(t)
			current := filepath.Join(filepath.Dir(served), "404.html")
			link(t, "pages/404.html", filepath.Dir(served), "404.html")
			s.CustomNotFoundPage = current
			addr := startSite(t, s)

			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Fatalf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
			}

			relink(t, filepath.ToSlash(choose(t, served)), filepath.Dir(served), "404.html")
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET /missing = %d %q, want 404 with the startup custom page", got.status, got.body)
			}
		})
	}

	t.Run("reload refuses hidden-named links with trailing dots", func(t *testing.T) {
		served, first := newFiles(t)
		parent := filepath.Dir(served)
		first.CustomNotFoundPage = filepath.Join(parent, "pages", "404.html")
		var logged serverLog
		first.LogOutput = &logged
		if err := first.Validate(); err != nil {
			t.Fatalf("startup Validate() = %v, want nil", err)
		}
		site := &reloadable{}
		if err := site.use(first); err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(site)
		t.Cleanup(ts.Close)
		addr := ts.Listener.Addr().String()

		writeFiles(t, parent, map[string]string{"pages/other-404.html": "other custom page"})
		link(t, "page.txt", served, ".http-server-link")
		link(t, "pages/other-404.html", parent, "_redirects")
		link(t, "pages/other-404.html", parent, "_redirections")
		sep := string(filepath.Separator)

		for _, page := range []string{
			filepath.Join(served, ".http-server-link") + sep + ".",
			filepath.Join(served, ".http-server-link") + sep + "." + sep + "." + sep,
			filepath.Join(parent, "_redirects") + sep + ".",
			filepath.Join(parent, "_redirections") + sep + ".",
		} {
			earlier := len(logged.String())
			site.reload(func(next *Server) error {
				next.Path = served
				next.ConfigFilePrefix = ".http-server"
				next.SettingsFile = filepath.Join(served, "app.yaml")
				next.CustomNotFoundPage = page
				next.Port = 5000
				next.ETagMaxSize = "5M"
				next.LogOutput = &logged
				return next.Validate()
			}, nil)
			text := logged.String()[earlier:]
			if !strings.Contains(text, "Reload not applied") || !strings.Contains(text, hidden) {
				t.Errorf("reload with %q logged %q, want rejection with %q", page, text, hidden)
			}
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET /missing after rejected reload with %q = %d %q, want 404 with %q", page, got.status, got.body, "custom page")
			}
		}
	})
}

// Someone who can write to the served folder keeps exchanging a folder in it
// with a link to a folder outside. A request for a file that arrives in between
// gets the file or a 404, never an error or anything from outside.
func TestSwappingAFolderForALinkServesNothingFromOutside(t *testing.T) {
	served := newSite(t, map[string]string{"d/f.txt": "inside"})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{
		"private/f.txt":      outsideContent,
		"private/secret.txt": outsideContent,
	})
	link(t, "../private", served, "l")
	addr := startSite(t, &Server{Path: served})

	stop := make(chan struct{})
	var swapper sync.WaitGroup
	swapper.Go(func() {
		at := func(name string) string { return filepath.Join(served, name) }
		for {
			select {
			case <-stop:
				return
			default:
			}

			// Each state lasts long enough for requests to start in it.
			time.Sleep(100 * time.Microsecond)
			os.Rename(at("d"), at("kept"))
			os.Rename(at("l"), at("d"))
			time.Sleep(100 * time.Microsecond)
			os.Rename(at("d"), at("l"))
			os.Rename(at("kept"), at("d"))
		}
	})
	t.Cleanup(func() {
		close(stop)
		swapper.Wait()
	})

	visit := func(target string) (int, string) {
		resp, err := http.Get("http://" + addr + target)
		if err != nil {
			t.Errorf("GET %s: %v", target, err)
			return 0, ""
		}
		defer resp.Body.Close()

		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Errorf("unable to read the answer to GET %s: %v", target, err)
		}
		return resp.StatusCode, string(body)
	}

	outsideSize := fmt.Sprintf(`"size":%d,`, len(outsideContent))
	deadline := time.Now().Add(2 * time.Second)

	var served200 atomic.Int64
	var visitors sync.WaitGroup
	for range 8 {
		visitors.Go(func() {
			for time.Now().Before(deadline) && !t.Failed() {
				status, body := visit("/d/f.txt")
				if strings.Contains(body, outsideContent) || status == http.StatusOK && body != "inside" {
					t.Errorf("GET /d/f.txt = %d %q, want nothing but the file in the served folder", status, body)
				}
				if status >= http.StatusInternalServerError {
					t.Errorf("GET /d/f.txt = %d %q, want the file or a 404, no error of the server", status, body)
				}
				if status == http.StatusOK {
					served200.Add(1)
				}

				if _, body := visit("/d/?output=json"); strings.Contains(body, "secret.txt") || strings.Contains(body, outsideSize) {
					t.Errorf("GET /d/?output=json = %q, which describes the folder outside", body)
				}
			}
		})
	}
	visitors.Wait()

	// A site that only fails serves nothing from outside either. Not checked
	// on Windows: with Wine, a rename that fails while the folder is open can
	// leave the link in its place until the test ends.
	if served200.Load() == 0 && runtime.GOOS != "windows" {
		t.Error("GET /d/f.txt never got the file in the served folder")
	}
}

// The os package has no exported error for a path that leads out of a root, so
// the server compares with what the root answers for a path that surely does.
func TestLeavesRootRecognizesOnlyPathsLeadingOut(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	link(t, "../outside.txt", served, "relative.txt")
	link(t, filepath.Join(served, "page.txt"), served, "absolute.txt")
	link(t, "page.txt", served, "inside.txt")

	root, err := os.OpenRoot(served)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	for name, want := range map[string]bool{
		"relative.txt": true,
		"absolute.txt": true,
		"inside.txt":   false,
		"page.txt":     false,
		"missing.txt":  false,
		"page.txt/x":   false,
	} {
		_, err := root.Stat(name)
		if got := leavesRoot(root, err); got != want {
			t.Errorf("leavesRoot(root, %v) = %v, want %v", err, got, want)
		}
	}
}

// A deploy re-points the link that is the served folder to the next version.
// A visitor who asks at that moment for a file that an absolute link in the
// site leads to gets one of the two versions, never a 404.
func TestRequestsWhileTheServedFolderIsRepointedAreAnswered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows can't switch a folder link in one step")
	}

	parent := t.TempDir()
	current := filepath.Join(parent, "current")
	addVersion := func(i int) string {
		version := fmt.Sprintf("v%d", i)
		writeFiles(t, parent, map[string]string{version + "/page.txt": "page"})
		link(t, current+"/page.txt", parent, version+"/same.txt")
		return version
	}
	link(t, addVersion(0), parent, "current")
	addr := startSite(t, &Server{Path: current})

	for i := 1; i <= 300 && !t.Failed(); i++ {
		version := addVersion(i)
		underway := make(chan struct{}, 8)
		repointed := make(chan struct{})

		// Every visitor keeps asking until the link is re-pointed, so each
		// request meets one change at most.
		var visitors sync.WaitGroup
		for range cap(underway) {
			visitors.Go(func() {
				for asked := 0; ; asked++ {
					resp, err := http.Get("http://" + addr + "/same.txt")
					if err != nil {
						t.Errorf("GET /same.txt during deploy %d: %v", i, err)
					} else {
						resp.Body.Close()
						if resp.StatusCode != http.StatusOK {
							t.Errorf("GET /same.txt during deploy %d = %d, want 200", i, resp.StatusCode)
						}
					}

					if asked == 0 {
						underway <- struct{}{}
					}
					select {
					case <-repointed:
						return
					default:
					}
				}
			})
		}

		for range cap(underway) {
			<-underway
		}
		relink(t, version, parent, "current")
		close(repointed)
		visitors.Wait()
	}
}

func TestFolderNamedLikeAnIndexFileIsNotFound(t *testing.T) {
	served := newSite(t, map[string]string{
		"html/index.html/page.txt": "page",
		"htm/index.htm/page.txt":   "page",
	})
	addr := startSite(t, &Server{Path: served})

	for _, target := range []string{"/html/", "/htm/", "/html/?output=plain-list"} {
		t.Run(target, func(t *testing.T) {
			got := get(t, addr, target)
			if got.status != http.StatusNotFound || strings.Contains(got.body, served) {
				t.Errorf("GET %s = %d %q, want 404 without details", target, got.status, got.body)
			}
		})
	}
}

func TestUnreadableFileAnswersWithoutDetails(t *testing.T) {
	// This process's memory opens like any file, but reading its start fails.
	const folder = "/proc/self"
	if f, err := os.Open(folder + "/mem"); err != nil {
		t.Skipf("no file here opens and then fails to read: %v", err)
	} else {
		f.Close()
	}

	served := newSite(t, map[string]string{"page.txt": "page"})
	t.Run("a requested file", func(t *testing.T) {
		var logged serverLog
		addr := startSite(t, &Server{Path: folder, LogOutput: &logged})

		got := get(t, addr, "/mem")
		if got.status != http.StatusInternalServerError {
			t.Errorf("GET /mem status = %d, want 500", got.status)
		}
		for _, detail := range []string{"/proc", "input/output error"} {
			if strings.Contains(got.body, detail) {
				t.Errorf("GET /mem = %q, want no mention of %q", got.body, detail)
			}
			if !strings.Contains(logged.String(), detail) {
				t.Errorf("GET /mem logged %q, want it to mention %q", logged.String(), detail)
			}
		}
	})

	t.Run("the custom 404 page", func(t *testing.T) {
		s := &Server{
			Path:               served,
			CustomNotFoundPage: folder + "/mem",
			Port:               5000,
			ETagMaxSize:        "5M",
			LogOutput:          io.Discard,
		}
		err := s.Validate()
		if err == nil || !strings.Contains(err.Error(), `"custom-404"`) || !strings.Contains(err.Error(), "input/output error") {
			t.Errorf("Validate() with unreadable custom 404 page = %v, want a custom-404 error mentioning input/output error", err)
		}
	})
}

func TestListingWithAFolderNamedLikeAReadme(t *testing.T) {
	served := newSite(t, map[string]string{
		"folder/README.md/page.txt": "page",
		"folder/notes.txt":          "notes",
		"both/README.md/page.txt":   "page",
		"both/index.md":             "Welcome *visitor*",
	})
	addr := startSite(t, &Server{Path: served})

	wantListing := func(t *testing.T, target string, wants ...string) {
		t.Helper()

		got := get(t, addr, target)
		if got.status != http.StatusOK {
			t.Fatalf("GET %s = %d %q, want 200", target, got.status, got.body)
		}
		for _, want := range wants {
			if !strings.Contains(got.body, want) {
				t.Errorf("GET %s does not show %q", target, want)
			}
		}
	}

	t.Run("a folder", func(t *testing.T) {
		wantListing(t, "/folder/", "README.md", "notes.txt")
	})
	t.Run("a folder beside a page to render", func(t *testing.T) {
		wantListing(t, "/both/", "README.md", "Welcome <em>visitor</em>")
	})
	t.Run("a link to a folder", func(t *testing.T) {
		link(t, "../folder", served, "linked/README.md")
		wantListing(t, "/linked/", "README.md")
	})
	t.Run("a link to a folder beside a page to render", func(t *testing.T) {
		writeFiles(t, served, map[string]string{"mixed/index.md": "Welcome *visitor*"})
		link(t, "../folder", served, "mixed/README.md")
		wantListing(t, "/mixed/", "README.md", "Welcome <em>visitor</em>")
	})
}

func TestFileExchangedWhileItOpensIsNotServed(t *testing.T) {
	for name, exchanged := range map[string]string{
		"for the settings file": "app.yaml",
		"for a folder":          "folder",
	} {
		t.Run(name, func(t *testing.T) {
			served := newSite(t, map[string]string{"page.txt": "page", "app.yaml": "# keep private", "folder/page.txt": "page"})
			link(t, "page.txt", served, "current")
			s := &Server{Path: served, SettingsFile: filepath.Join(served, "app.yaml")}

			f, err := s.openChecked(os.Stat, func(location string) (*os.File, error) {
				relink(t, exchanged, served, "current")
				return os.Open(location)
			}, filepath.Join(served, "current"))
			if err == nil {
				f.Close()
			}
			if !errors.Is(err, errNotPublic) {
				t.Errorf("openChecked() of a file exchanged %s returned error %v, want %v", name, err, errNotPublic)
			}
		})
	}
}

// The file is exchanged after the server found out where it is and before it
// opens it, each time the server looks.
func TestFileExchangedForALinkLeadingOutsideIsLoggedAsSuch(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	page := filepath.Join(served, "page.txt")
	var logged serverLog
	s := &Server{Path: served, LogOutput: &logged}

	f, err := usePublic(s, "page.txt", func(root *os.Root, inside string) (*os.File, error) {
		relink(t, "../outside.txt", served, "page.txt")
		f, err := root.Open(inside)

		if err := os.Remove(page); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, served, map[string]string{"page.txt": "page"})
		return f, err
	})
	if err == nil {
		f.Close()
		t.Fatal("a file exchanged for a link leading outside was opened")
	}
	answer := httptest.NewRecorder()
	s.serveOpenError(err, page, answer, httptest.NewRequest(http.MethodGet, "/page.txt", nil))

	if answer.Code != http.StatusNotFound {
		t.Errorf("GET /page.txt = %d, want 404", answer.Code)
	}
	if warnings := logged.warningsSince(0); len(warnings) != 1 || !strings.Contains(warnings[0], "refused to serve") || !strings.Contains(warnings[0], "outside the served folder") {
		t.Errorf("GET /page.txt logged the warnings %q, want one that it was refused for leading outside the served folder", warnings)
	}
}

func TestLinksLeadingToThemselvesAreNotFound(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	addr := startSite(t, &Server{Path: served})

	// Made after the server starts, so they are removed before it stops: a
	// request stuck on one would otherwise hold the test back.
	link(t, "self", served, "self")
	link(t, "there", served, "back")
	link(t, "back", served, "there")

	// get gives up on a request after a few seconds.
	for _, target := range []string{"/self", "/self/", "/self/page.txt", "/back", "/there/page.txt"} {
		t.Run(target, func(t *testing.T) {
			wantNotFound(t, addr, target)
		})
	}
	wantBody(t, addr, "/?output=plain-list", "page.txt\n")
}

func TestLongPathsAndLinkChainsAnswerInTime(t *testing.T) {
	// get gives up on a request after a few seconds, which is far more than
	// any of these takes when the work is bounded.
	t.Run("a long address below a file", func(t *testing.T) {
		served := newSite(t, map[string]string{"page.txt": "page"})
		addr := startSite(t, &Server{Path: served})

		short := get(t, addr, "/page.txt/x")
		if long := get(t, addr, "/page.txt"+strings.Repeat("/x", 100_000)); long.status != short.status {
			t.Errorf("GET of a long address below a file = %d, want %d as for a short one", long.status, short.status)
		}
	})

	t.Run("a listing of links that each take a detour to the next", func(t *testing.T) {
		served := newSite(t, map[string]string{"page.txt": "page", "a/page.txt": "page"})
		addr := startSite(t, &Server{Path: served})
		link(t, "page.txt", served, "link0")
		for i := 1; i < 250; i++ {
			link(t, strings.Repeat("a/../", 800)+fmt.Sprintf("link%d", i-1), served, fmt.Sprintf("link%d", i))
		}

		got := get(t, addr, "/?output=plain-list")
		if got.status != http.StatusOK || !strings.Contains(got.body, "link0\n") {
			t.Errorf("GET / = %d %q, want a listing with link0", got.status, got.body)
		}
	})
}

func TestLinksAndStepsOfAPathHaveALimit(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "a/page.txt": "page"})
	addr := startSite(t, &Server{Path: served})

	t.Run("links leading to links", func(t *testing.T) {
		link(t, "page.txt", served, "chain1")
		for i := 2; i <= 41; i++ {
			link(t, fmt.Sprintf("chain%d", i-1), served, fmt.Sprintf("chain%d", i))
		}
		wantBody(t, addr, "/chain40", "page")
		wantNotFound(t, addr, "/chain41")
	})

	t.Run("a link with a detour", func(t *testing.T) {
		link(t, strings.Repeat("a/../", 400)+"page.txt", served, "detour")
		link(t, strings.Repeat("a/../", 550)+"page.txt", served, "long-detour")
		wantBody(t, addr, "/detour", "page")
		wantNotFound(t, addr, "/long-detour")
	})

	t.Run("folders inside folders", func(t *testing.T) {
		deep, tooDeep := strings.Repeat("d/", 900), strings.Repeat("d/", 1100)
		if err := os.MkdirAll(filepath.Join(served, tooDeep), 0o755); err != nil {
			t.Skipf("paths this long are not available: %v", err)
		}
		writeFiles(t, served, map[string]string{deep + "page.txt": "page", tooDeep + "page.txt": "page"})
		wantBody(t, addr, "/"+deep+"page.txt", "page")
		wantNotFound(t, addr, "/"+tooDeep+"page.txt")
	})
}

// warningsSince returns the warnings that l holds after its first skip bytes.
func (l *serverLog) warningsSince(skip int) []string {
	var warnings []string
	for line := range strings.Lines(l.String()[skip:]) {
		if strings.HasPrefix(line, "[WARNING] >>> ") {
			warnings = append(warnings, strings.TrimSpace(line))
		}
	}
	return warnings
}

// lockFolder keeps the server out of a folder until the test ends.
func lockFolder(t *testing.T, location string) {
	t.Helper()

	if err := os.Chmod(location, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(location, 0o755) })
	if _, err := os.ReadDir(location); err == nil {
		t.Skip("this user can read a folder whatever its mode")
	}
}

func TestRefusedFilesAreLoggedWithTheReason(t *testing.T) {
	served := newSite(t, map[string]string{
		"app.yaml":                 "# keep private",
		".http-server.d/note.txt":  "# keep private",
		"index/index.html/doc.txt": "page",
		"locked/page.txt":          "page",
		"page.txt":                 "page",
		"folder/page.txt":          "page",
	})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"vault/note.txt": outsideContent})
	link(t, parent+"/outside.txt", served, "links/outside.txt")
	link(t, parent+"/vault/note.txt", served, "links/vault.txt")
	link(t, "../.http-server.d", served, "links/hidden")
	link(t, "../locked/page.txt", served, "links/locked.txt")
	link(t, "loop.txt", served, "links/loop.txt")
	link(t, "nowhere.txt", served, "links/broken.txt")
	link(t, "../page.txt", served, "links/page.txt")
	link(t, "../folder", served, "links/folder")
	longName := strings.Repeat("a", 300)
	link(t, longName, served, "long/index.html")

	var logged serverLog
	addr := startSite(t, &Server{
		Path:             served,
		ConfigFilePrefix: ".http-server",
		SettingsFile:     filepath.Join(served, "app.yaml"),
		LogOutput:        &logged,
	})

	tests := []struct {
		name   string
		target string
		file   string
		locked string
		wants  []string
	}{
		{name: "a link leading outside", target: "/links/outside.txt", file: "outside.txt", wants: []string{"refused to serve", "outside the served folder"}},
		{name: "a link leading into a locked folder outside", target: "/links/vault.txt", file: "vault.txt", locked: filepath.Join(parent, "vault"), wants: []string{"refused to serve", "outside the served folder", "permission denied"}},
		{name: "the settings file", target: "/app.yaml", file: "app.yaml", wants: []string{"refused to serve", "private file"}},
		{name: "a link to a hidden folder", target: "/links/hidden/note.txt", file: "note.txt", wants: []string{"refused to serve", "private file"}},
		{name: "a link into a locked folder", target: "/links/locked.txt", file: "locked.txt", locked: filepath.Join(served, "locked"), wants: []string{"refused to serve", "permission denied"}},
		{name: "a link leading to itself", target: "/links/loop.txt", file: "loop.txt", wants: []string{"refused to serve", "too many links"}},
		{name: "a folder named like an index file", target: "/index/", file: "index.html", wants: []string{"refused to serve", "is a folder"}},
		{name: "a missing file", target: "/missing.txt", file: "missing.txt", wants: []string{"attempted to access non-existent path: "}},
		{name: "a broken link", target: "/links/broken.txt", file: "broken.txt", wants: []string{"attempted to access non-existent path: "}},
		{name: "a path below a file", target: "/page.txt/foo", file: "foo", wants: []string{"attempted to access non-existent path: "}},
		{name: "a path below a file behind a link", target: "/links/page.txt/foo", file: "foo", wants: []string{"attempted to access non-existent path: "}},
		{name: "a path below a file outside behind a link", target: "/links/outside.txt/foo", file: "foo", wants: []string{"attempted to access non-existent path: "}},
		{name: "a name that is too long", target: "/folder/" + longName, file: longName, wants: []string{"attempted to access non-existent path: "}},
		{name: "a name that is too long behind a link", target: "/links/folder/" + longName, file: longName, wants: []string{"attempted to access non-existent path: "}},
		{name: "a name with a zero byte", target: "/folder/zero%00byte", file: "zero", wants: []string{"attempted to access non-existent path: "}},
		{name: "a name with a zero byte behind a link", target: "/links/folder/zero%00byte", file: "zero", wants: []string{"attempted to access non-existent path: "}},
		{name: "a name with a question mark", target: "/folder/what%3F.txt", file: "what?.txt", wants: []string{"attempted to access non-existent path: "}},
		{name: "a name with a question mark behind a link", target: "/links/folder/what%3F.txt", file: "what?.txt", wants: []string{"attempted to access non-existent path: "}},
		{name: "an index file that links to a name that is too long", target: "/long/", file: "index.html", wants: []string{"attempted to access non-existent path: "}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.locked != "" {
				lockFolder(t, tt.locked)
			}
			earlier := len(logged.String())

			got := get(t, addr, tt.target)

			if got.status != http.StatusNotFound || got.body != "404 not found" {
				t.Errorf("GET %s = %d %q, want the plain 404", tt.target, got.status, got.body)
			}
			warnings := logged.warningsSince(earlier)
			if len(warnings) != 1 {
				t.Fatalf("GET %s logged the warnings %q, want one", tt.target, warnings)
			}
			for _, want := range append(tt.wants, tt.file) {
				if !strings.Contains(warnings[0], want) {
					t.Errorf("GET %s logged %q, want it to have %q", tt.target, warnings[0], want)
				}
			}
			if tt.wants[0] == "refused to serve" && strings.Contains(warnings[0], "non-existent") {
				t.Errorf("GET %s logged %q, which says the file does not exist", tt.target, warnings[0])
			}
		})
	}
}

func TestListingLogsOnlyTheEntriesItFailsToLookUp(t *testing.T) {
	served := newSite(t, map[string]string{
		"page.txt":        "page",
		"app.yaml":        "# keep private",
		"locked/note.txt": "note",
	})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"vault/note.txt": outsideContent})
	link(t, "../locked/note.txt", served, "links/unreachable.txt")
	link(t, "../page.txt", served, "links/page.txt")
	link(t, parent+"/outside.txt", served, "links/outside.txt")
	link(t, parent+"/vault/note.txt", served, "links/vault.txt")
	link(t, "../app.yaml", served, "links/settings.txt")
	link(t, "loop.txt", served, "links/loop.txt")
	link(t, "nowhere.txt", served, "links/broken.txt")
	link(t, "../page.txt/foo", served, "links/below.txt")
	link(t, strings.Repeat("a", 300), served, "links/long.txt")

	var logged serverLog
	addr := startSite(t, &Server{Path: served, SettingsFile: filepath.Join(served, "app.yaml"), LogOutput: &logged})
	lockFolder(t, filepath.Join(served, "locked"))
	lockFolder(t, filepath.Join(parent, "vault"))

	wantBody(t, addr, "/links/?output=plain-list", "page.txt\n")

	warnings := logged.warningsSince(0)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "unreachable.txt") || !strings.Contains(warnings[0], "permission denied") {
		t.Errorf("GET /links/ logged the warnings %q, want one that unreachable.txt was left out because of its permissions", warnings)
	}
}

// A request can carry many tokens, and every warning about it hides them all.
func TestListingOfManyEntriesItFailsToLookUpIsQuickAndLogsOneWarning(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "locked/note.txt": "note"})
	for i := range 200 {
		link(t, "../page.txt", served, fmt.Sprintf("open/entry%03d.txt", i))
		link(t, "../locked/note.txt", served, fmt.Sprintf("shut/entry%03d.txt", i))
	}
	var logged serverLog
	addr := startSite(t, &Server{Path: served, LogOutput: &logged})
	lockFolder(t, filepath.Join(served, "locked"))

	token := logEscapeToken(t, jwt.MapClaims{"sub": "visitor"})
	var query strings.Builder
	for i := 0; query.Len() < 900_000; i++ {
		fmt.Fprintf(&query, "&token=%s%05d", token, i)
	}

	// quickest returns the shortest of a few tries, which other work on the
	// machine delays the least.
	quickest := func(folder string, entries int) time.Duration {
		shortest := time.Hour
		for range 3 {
			start := time.Now()
			got := get(t, addr, "/"+folder+"/?output=plain-list"+query.String())
			shortest = min(shortest, time.Since(start))

			if listed := strings.Count(got.body, "\n"); got.status != http.StatusOK || listed != entries {
				t.Fatalf("GET /%s/ = %d with %d entries, want 200 with %d", folder, got.status, listed, entries)
			}
		}
		return shortest
	}
	found := quickest("open", 200)
	earlier := len(logged.String())
	failed := quickest("shut", 0)

	if limit := 5*found + 200*time.Millisecond; failed > limit {
		t.Errorf("GET /shut/ took %v, want %v at most: GET /open/ took %v", failed, limit, found)
	}
	warnings := logged.warningsSince(earlier)
	if len(warnings) != 3 {
		t.Fatalf("GET /shut/ logged %d warnings in 3 requests, want one for each", len(warnings))
	}
	for _, want := range []string{"entry000.txt", "permission denied", "199 more"} {
		if !strings.Contains(warnings[0], want) {
			t.Errorf("GET /shut/ logged %q, want it to have %q", warnings[0], want)
		}
	}
	if signature := token[strings.LastIndex(token, ".")+1:]; strings.Contains(logged.String(), signature) {
		t.Error("the log holds a token of the request")
	}
}

// The link that --path names is switched to another folder, and the page stays
// in the one that was served, where no link leads to it.
func TestCustomNotFoundPageInAFolderThatWasServedIsSent(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFiles(t, parent, map[string]string{"v1/errors/404.html": "custom page", "v2/page.txt": "page"})
	link(t, "v1", parent, "current")
	addr := startSite(t, &Server{
		Path:               filepath.Join(parent, "current"),
		CustomNotFoundPage: filepath.Join(parent, "v1", "errors", "404.html"),
	})

	for _, served := range []string{"v1", "v2"} {
		relink(t, served, parent, "current")
		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
			t.Errorf("GET /missing with %s served = %d %q, want 404 with the custom page", served, got.status, got.body)
		}
	}
}

// The page can come from a mount that Kubernetes switches to a new version,
// deleting the old one right after.
func TestCustomNotFoundPageDuringAMountSwapIsSent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows can't switch a folder link in one step")
	}

	served := newSite(t, map[string]string{"page.txt": "page"})
	mount := filepath.Join(filepath.Dir(served), "mount")
	writeFiles(t, mount, map[string]string{"..v0/404.html": "custom page"})
	link(t, "..v0", mount, "..data")
	link(t, "..data/404.html", mount, "404.html")
	s := &Server{Path: served, CustomNotFoundPage: filepath.Join(mount, "404.html"), ETagMaxSize: "5M", LogOutput: io.Discard}

	for i := 1; i <= 100 && !t.Failed(); i++ {
		writeFiles(t, mount, map[string]string{fmt.Sprintf("..v%d/404.html", i): "custom page"})
		underway := make(chan struct{}, 8)
		swapped := make(chan struct{})

		// Every visitor keeps asking until the swap is over, so each call
		// meets one change at most.
		var visitors sync.WaitGroup
		for range cap(underway) {
			visitors.Go(func() {
				for asked := 0; ; asked++ {
					got, err := s.loadNotFoundPage()
					if err != nil {
						t.Errorf("loadNotFoundPage during swap %d: %v", i, err)
					} else if string(got.body) != "custom page" {
						t.Errorf("loadNotFoundPage during swap %d = %q, want %q", i, got.body, "custom page")
					}

					if asked == 0 {
						underway <- struct{}{}
					}
					select {
					case <-swapped:
						return
					default:
					}
				}
			})
		}

		for range cap(underway) {
			<-underway
		}
		relink(t, fmt.Sprintf("..v%d", i), mount, "..data")
		if err := os.RemoveAll(filepath.Join(mount, fmt.Sprintf("..v%d", i-1))); err != nil {
			t.Error(err)
		}
		close(swapped)
		visitors.Wait()
	}
}

func TestCustomNotFoundPageTheServerCannotReadIsNamedInTheLog(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"404.html": "custom page"})
	page := filepath.Join(parent, "404.html")
	s := &Server{Path: served, CustomNotFoundPage: page}
	addr := startSite(t, s)

	if err := os.Chmod(page, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(page, 0o644) })
	if _, err := os.ReadFile(page); err == nil {
		t.Skip("this user can read a file whatever its mode")
	}

	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing = %d %q, want 404 with the startup custom page", got.status, got.body)
	}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), string(filepath.Separator)+"404.html: permission denied") {
		t.Errorf("Validate() = %v, want an error naming the page and permission denied", err)
	}
}

// Someone who can write to the served folder replaces the custom 404 page, or a
// folder on the way to it, with a link to something that is not for visitors.
func TestCustomNotFoundPageBehindALinkInTheServedFolderStaysPublic(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		page     string
		own      string
		replaced string
		linkTo   string
	}{
		{name: "the page, by a file outside", path: "served", page: "served/404.html", own: "/404.html", replaced: "404.html", linkTo: "../private/404.html"},
		{name: "its folder, by one outside", path: "served", page: "served/errors/404.html", own: "/errors/404.html", replaced: "errors", linkTo: "../private"},
		{name: "its folder, by a hidden one", path: "served", page: "served/errors/404.html", own: "/errors/404.html", replaced: "errors", linkTo: ".http-server.d"},
		{name: "the page, with --path a link", path: "site", page: "served/404.html", own: "/404.html", replaced: "404.html", linkTo: "../private/404.html"},
		{name: "the page, given through a link to the served folder", path: "served", page: "site/404.html", own: "/404.html", replaced: "404.html", linkTo: "../private/404.html"},
		{name: "the page a link outside leads to", path: "served", page: "pages/404.html", own: "/404.html", replaced: "404.html", linkTo: "../private/404.html"},
		{name: "the page, by a link to a link outside", path: "served", page: "served/404.html", own: "/404.html", replaced: "404.html", linkTo: "../detour.html"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			served := newSite(t, map[string]string{
				"404.html":                "custom page",
				"errors/404.html":         "custom page",
				".http-server.d/404.html": outsideContent,
			})
			parent := filepath.Dir(served)
			if name := filepath.Base(served); name != "served" {
				t.Fatalf("the served folder is called %q, want served", name)
			}
			writeFiles(t, parent, map[string]string{"private/404.html": outsideContent})
			link(t, "served", parent, "site")
			link(t, "../served/404.html", parent, "pages/404.html")
			link(t, "private/404.html", parent, "detour.html")

			var logged serverLog
			s := &Server{
				Path:               filepath.Join(parent, tt.path),
				CustomNotFoundPage: filepath.Join(parent, filepath.FromSlash(tt.page)),
				ConfigFilePrefix:   ".http-server",
				LogOutput:          &logged,
			}
			addr := startSite(t, s)
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Fatalf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
			}

			if err := os.RemoveAll(filepath.Join(served, tt.replaced)); err != nil {
				t.Fatal(err)
			}
			link(t, tt.linkTo, served, tt.replaced)

			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET /missing = %d %q, want 404 with the startup custom page", got.status, got.body)
			}
			if got := get(t, addr, tt.own); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET %s = %d %q, want 404 with the startup custom page", tt.own, got.status, got.body)
			}

			if err := s.Validate(); err == nil || !strings.Contains(err.Error(), `"custom-404" setting cannot be used`) {
				t.Errorf("Validate() = %v, want an error about the custom 404 page", err)
			} else if tt.linkTo != ".http-server.d" && !strings.Contains(err.Error(), "outside the served folder") {
				t.Errorf("Validate() = %q, want it to say that a link leads outside the served folder", err)
			} else if tt.linkTo == ".http-server.d" && !strings.Contains(err.Error(), "hidden from visitors") {
				t.Errorf("Validate() = %q, want it to say that the file is hidden from visitors", err)
			}
		})
	}
}

// The page is next to the served folder, and one link leads to both.
func TestCustomNotFoundPageOutsideTheServedFolderFollowsLinks(t *testing.T) {
	parent := t.TempDir()
	writeFiles(t, parent, map[string]string{
		"v1/site/page.txt":    "page",
		"v2/site/page.txt":    "page",
		"shared/one/404.html": "first page",
		"shared/two/404.html": "second page",
	})
	link(t, "../../shared/one/404.html", parent, "v1/errors/404.html")
	link(t, "../shared/two", parent, "v2/errors")
	link(t, "v1", parent, "current")
	addr := startSite(t, &Server{
		Path:               filepath.Join(parent, "current", "site"),
		CustomNotFoundPage: filepath.Join(parent, "current", "errors", "404.html"),
	})

	wantPage := func(addr, want string) {
		t.Helper()
		if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != want {
			t.Errorf("GET /missing = %d %q, want 404 with %q", got.status, got.body, want)
		}
	}
	wantPage(addr, "first page")
	relink(t, "v2", parent, "current")
	wantPage(addr, "first page")
	writeFiles(t, parent, map[string]string{"shared/two/404.html": "changed page"})
	wantPage(addr, "first page")

	reloaded := startSite(t, &Server{
		Path:               filepath.Join(parent, "current", "site"),
		CustomNotFoundPage: filepath.Join(parent, "current", "errors", "404.html"),
	})
	wantPage(reloaded, "changed page")
}

// The link that --path names lies in the folder it leads to, and the page is
// not behind it.
func TestCustomNotFoundPageOutsideAServedFolderGivenByALinkInIt(t *testing.T) {
	for _, target := range []string{".", "../served"} {
		t.Run("a link to "+target, func(t *testing.T) {
			// Not tried on Windows itself: Wine takes no such link for a folder.
			if target == "." && runtime.GOOS == "windows" {
				t.Skip("a link to the folder it is in may not work here")
			}

			served := newSite(t, map[string]string{"page.txt": "page"})
			parent := filepath.Dir(served)
			writeFiles(t, parent, map[string]string{"404.html": "custom page"})
			link(t, target, served, "html")
			addr := startSite(t, &Server{Path: filepath.Join(served, "html"), CustomNotFoundPage: filepath.Join(parent, "404.html")})

			wantBody(t, addr, "/page.txt", "page")
			if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
				t.Errorf("GET /missing = %d %q, want 404 with the custom page", got.status, got.body)
			}
		})
	}
}

// The page is a file of the served folder, which Kubernetes switches to a new
// version by re-pointing a link in it. Without a reload, 404 responses stay at
// the copy read at startup even after the link changes or the old file is gone.
func TestCustomNotFoundPageInAServedMountShowsItsNewVersion(t *testing.T) {
	served := newSite(t, map[string]string{"..v1/404.html": "first page", "..v2/404.html": "second page"})
	link(t, "..v1", served, "..data")
	link(t, "..data/404.html", served, "404.html")
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(served, "404.html")})

	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "first page" {
		t.Fatalf("GET /missing = %d %q, want 404 with %q", got.status, got.body, "first page")
	}

	relink(t, "..v2", served, "..data")
	if err := os.RemoveAll(filepath.Join(served, "..v1")); err != nil {
		t.Fatal(err)
	}
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "first page" {
		t.Errorf("GET /missing after swap = %d %q, want 404 with %q", got.status, got.body, "first page")
	}

	if err := os.Remove(filepath.Join(served, "404.html")); err != nil {
		t.Fatal(err)
	}
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "first page" {
		t.Errorf("GET /missing after deleting page = %d %q, want 404 with %q", got.status, got.body, "first page")
	}
}

func TestCustomNotFoundPageIsSentWhole(t *testing.T) {
	page := strings.Repeat("custom page\n", 1000)

	pages := []struct {
		name       string
		file       string
		content    string
		wantType   string
		wantLength string
	}{
		{name: "a page", file: "404.html", content: page, wantType: "text/html; charset=utf-8", wantLength: "12000"},
		{name: "a sniffed HTML page", file: "404-sniffed", content: "<h1>custom page</h1>\n", wantType: "text/html; charset=utf-8", wantLength: "21"},
		{name: "a page of an unknown type", file: "404", content: strings.Repeat("\x00\x01", 3000), wantType: "application/octet-stream", wantLength: "6000"},
		{name: "an empty page", file: "404", wantType: "application/octet-stream", wantLength: "0"},
	}
	statuses := []struct{ configured, want int }{
		{configured: 0, want: 404},
		{configured: 410, want: 410},
		{configured: 200, want: 200},
	}
	asks := []struct{ name, header string }{
		{name: "no condition", header: "Accept: */*"},
		{name: "a range", header: "Range: bytes=2-4"},
		{name: "a range past the end", header: "Range: bytes=999999-"},
		{name: "any version known", header: "If-None-Match: *"},
		{name: "no change since", header: "If-Modified-Since: Fri, 31 Dec 2100 23:59:59 GMT"},
		{name: "only if unchanged since", header: "If-Unmodified-Since: Sat, 01 Jan 2000 00:00:00 GMT"},
		{name: "only another version", header: `If-Match: "other"`},
	}

	check := func(t *testing.T, addr, method, header string, status int, wantType, wantLength, wantBody string) {
		t.Helper()

		got := request(t, addr, method, "/missing", header)

		if got.status != status {
			t.Errorf("%s /missing with %q = %d, want %d", method, header, got.status, status)
		}
		if got.body != wantBody {
			t.Errorf("%s /missing with %q has a body of %d bytes, want %d", method, header, len(got.body), len(wantBody))
		}
		for name, want := range map[string]string{
			"Content-Type":           wantType,
			"Content-Length":         wantLength,
			"Content-Range":          "",
			"Last-Modified":          "Wed, 01 Jan 2025 10:00:00 GMT",
			"X-Content-Type-Options": "nosniff",
		} {
			if value := got.header.Get(name); value != want {
				t.Errorf("%s /missing with %q has %s %q, want %q", method, header, name, value, want)
			}
		}
	}

	for _, p := range pages {
		for _, status := range statuses {
			for _, etagDisabled := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s with status %d and etagDisabled=%v", p.name, status.configured, etagDisabled), func(t *testing.T) {
					served := newSite(t, map[string]string{"page.txt": "page"})
					writeFiles(t, filepath.Dir(served), map[string]string{p.file: p.content})
					modified := time.Date(2025, time.January, 1, 10, 0, 0, 0, time.UTC)
					if err := os.Chtimes(filepath.Join(filepath.Dir(served), p.file), modified, modified); err != nil {
						t.Fatal(err)
					}
					addr := startSite(t, &Server{
						Path:                     served,
						CustomNotFoundPage:       filepath.Join(filepath.Dir(served), p.file),
						CustomNotFoundStatusCode: status.configured,
						ETagDisabled:             etagDisabled,
					})

					for _, ask := range asks {
						t.Run(ask.name, func(t *testing.T) {
							check(t, addr, http.MethodGet, ask.header, status.want, p.wantType, p.wantLength, p.content)
							check(t, addr, http.MethodHead, ask.header, status.want, p.wantType, p.wantLength, "")
						})
					}

					t.Run("the version it was given", func(t *testing.T) {
						first := get(t, addr, "/missing").header
						for header, value := range map[string]string{
							"If-None-Match":     first.Get("ETag"),
							"If-Modified-Since": first.Get("Last-Modified"),
						} {
							if value != "" {
								check(t, addr, http.MethodGet, header+": "+value, status.want, p.wantType, p.wantLength, p.content)
							}
						}
					})
				})
			}
		}
	}

	t.Run("force-download-extensions sets Content-Disposition", func(t *testing.T) {
		served := newSite(t, map[string]string{"page.txt": "page"})
		writeFiles(t, filepath.Dir(served), map[string]string{"404.html": "custom page"})
		addr := startSite(t, &Server{
			Path:                    served,
			CustomNotFoundPage:      filepath.Join(filepath.Dir(served), "404.html"),
			ForceDownloadExtensions: []string{"html"},
		})

		got := get(t, addr, "/missing")
		if got.status != http.StatusNotFound || got.body != "custom page" {
			t.Fatalf("GET /missing = %d %q, want 404 with %q", got.status, got.body, "custom page")
		}
		if want := `attachment; filename="404.html"`; got.header.Get("Content-Disposition") != want {
			t.Errorf("GET /missing Content-Disposition = %q, want %q", got.header.Get("Content-Disposition"), want)
		}
	})
}

func TestListingSkipsVanishedEntries(t *testing.T) {
	files := map[string]string{"keep.txt": "keep"}
	for i := range 500 {
		files[fmt.Sprintf("000-%03d.txt", i)] = "filler"
	}
	served := newSite(t, files)

	var logged serverLog
	addr := startSite(t, &Server{Path: served, LogOutput: &logged})

	done := make(chan struct{})
	var workers sync.WaitGroup
	stop := sync.OnceFunc(func() {
		close(done)
		workers.Wait()
	})
	t.Cleanup(stop)

	workers.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}

			for i := range 50 {
				// Errors are ignored because this goroutine only churns temporary files during the race window.
				_ = os.WriteFile(filepath.Join(served, fmt.Sprintf("z-%02d.txt", i)), []byte("gone"), 0o600)
			}
			for i := range 50 {
				_ = os.Remove(filepath.Join(served, fmt.Sprintf("z-%02d.txt", i)))
			}
		}
	})

	for range 50 {
		got := get(t, addr, "/?output=plain-list")
		if got.status != http.StatusOK {
			t.Fatalf("GET /?output=plain-list = %d %q, want 200 (log: %s)", got.status, got.body, logged.String())
		}
		if !strings.Contains(got.body, "keep.txt\n") {
			t.Fatalf("GET /?output=plain-list = %q, want it to keep %q", got.body, "keep.txt")
		}
	}

	stop()
	if warnings := logged.warningsSince(0); len(warnings) != 0 {
		t.Errorf("GET /?output=plain-list logged unexpected warnings: %q", warnings)
	}
}

func TestLeavesRootHandlesNilAndClosedRoot(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page"})
	link(t, "../outside.txt", served, "escape.txt")

	openRoot, err := os.OpenRoot(served)
	if err != nil {
		t.Fatal(err)
	}
	defer openRoot.Close()

	_, escapeErr := openRoot.Open("escape.txt")
	if escapeErr == nil {
		t.Fatal("openRoot.Open(escape.txt) succeeded, want escape error")
	}

	closedRoot, err := os.OpenRoot(served)
	if err != nil {
		t.Fatal(err)
	}
	if err := closedRoot.Close(); err != nil {
		t.Fatal(err)
	}

	resetCache := func(t *testing.T) {
		t.Helper()
		prev := rootEscapeErr.Swap(nil)
		t.Cleanup(func() { rootEscapeErr.Store(prev) })
	}
	resetCache(t)

	t.Run("nil root does not panic or poison cache", func(t *testing.T) {
		resetCache(t)
		if leavesRoot(nil, fs.ErrNotExist) {
			t.Errorf("leavesRoot(nil, ErrNotExist) = true, want false")
		}
	})

	t.Run("closed root does not poison cache", func(t *testing.T) {
		resetCache(t)
		if leavesRoot(closedRoot, fs.ErrNotExist) {
			t.Errorf("leavesRoot(closedRoot, ErrNotExist) = true, want false")
		}
		if !leavesRoot(openRoot, escapeErr) {
			t.Errorf("leavesRoot(openRoot, %v) = false, want true", escapeErr)
		}
		if leavesRoot(openRoot, fs.ErrClosed) {
			t.Errorf("leavesRoot(openRoot, ErrClosed) = true, want false")
		}
	})

	t.Run("cached sentinel handles nil root without probing", func(t *testing.T) {
		resetCache(t)
		if !leavesRoot(openRoot, escapeErr) {
			t.Fatalf("leavesRoot(openRoot, %v) = false, want true", escapeErr)
		}
		if !leavesRoot(nil, escapeErr) {
			t.Errorf("leavesRoot(nil, %v) = false, want true", escapeErr)
		}
		if leavesRoot(nil, fs.ErrNotExist) {
			t.Errorf("leavesRoot(nil, ErrNotExist) = true, want false")
		}
	})
}

func TestUseInRootAndOpenFolderRejectEscapingSymlinks(t *testing.T) {
	t.Parallel()

	served := newSite(t, map[string]string{
		"page.txt":      "page",
		"sub/inner.txt": "inner",
	})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"private/note.txt": outsideContent})
	link(t, "../outside.txt", served, "escape.txt")
	link(t, "../../outside.txt", served, "sub/escape.txt")
	link(t, "../private", served, "escape-dir")
	link(t, "sub", served, "inside-dir")

	t.Run("useInRoot", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name     string
			inside   string
			wantBody string
			wantErr  error
		}{
			{name: "top-level escaping symlink returns errOutside", inside: "escape.txt", wantErr: errOutside},
			{name: "nested escaping symlink returns errReplaced", inside: filepath.Join("sub", "escape.txt"), wantErr: errReplaced},
			{name: "escaping intermediate folder returns errReplaced", inside: filepath.Join("escape-dir", "note.txt"), wantErr: errReplaced},
			{name: "regular file inside subfolder succeeds", inside: filepath.Join("sub", "inner.txt"), wantBody: "inner"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				root, err := os.OpenRoot(served)
				if err != nil {
					t.Fatal(err)
				}

				got, err := useInRoot(root, tt.inside, func(folder *os.Root, base string) (string, error) {
					f, openErr := folder.Open(base)
					if openErr != nil {
						return "", openErr
					}
					defer f.Close()
					data, readErr := io.ReadAll(f)
					return string(data), readErr
				})
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("useInRoot(%q) error = %v, want %v", tt.inside, err, tt.wantErr)
				}
				if tt.wantErr == nil && got != tt.wantBody {
					t.Errorf("useInRoot(%q) = %q, want %q", tt.inside, got, tt.wantBody)
				}
			})
		}
	})

	t.Run("openFolder", func(t *testing.T) {
		t.Parallel()

		root, err := os.OpenRoot(served)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { root.Close() })

		tests := []struct {
			name    string
			dir     string
			wantErr error
		}{
			{name: "escaping folder symlink returns errReplaced", dir: "escape-dir", wantErr: errReplaced},
			{name: "in-root folder symlink returns errReplaced", dir: "inside-dir", wantErr: errReplaced},
			{name: "real subfolder opens", dir: "sub"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				opened, err := openFolder(root, tt.dir)
				if opened != nil {
					defer opened.Close()
				}
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("openFolder(%q) error = %v, want %v", tt.dir, err, tt.wantErr)
				}
				if tt.wantErr == nil && opened == nil {
					t.Errorf("openFolder(%q) = nil, want non-nil *os.Root", tt.dir)
				}
			})
		}
	})
}

func TestStatPublicWithUsesProvidedPrivateFiles(t *testing.T) {
	t.Parallel()

	served := newSite(t, map[string]string{"page.txt": "page", "secret.yaml": "# keep private", "other.txt": "other"})
	link(t, "page.txt", served, "link-public.txt")
	link(t, "secret.yaml", served, "link-secret.txt")
	link(t, "other.txt", served, "link-other.txt")
	link(t, "../outside.txt", served, "link-outside.txt")

	s := &Server{Path: served, SettingsFile: filepath.Join(served, "secret.yaml")}
	otherInfo, err := os.Stat(filepath.Join(served, "other.txt"))
	if err != nil {
		t.Fatalf("os.Stat(other.txt) error = %v", err)
	}
	snapshot := []os.FileInfo{otherInfo}

	tests := []struct {
		name, target string
		privateFiles []os.FileInfo
		wantErr      error
	}{
		{name: "public symlink allowed", target: "link-public.txt", privateFiles: snapshot},
		{name: "snapshot private file rejected", target: "link-other.txt", privateFiles: snapshot, wantErr: errPrivate},
		{name: "omitted settings file not re-queried", target: "link-secret.txt", privateFiles: snapshot},
		{name: "outside symlink rejected", target: "link-outside.txt", privateFiles: snapshot, wantErr: errOutside},
		{name: "server snapshot rejects settings", target: "link-secret.txt", privateFiles: s.privateFiles(), wantErr: errPrivate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			info, err := s.statPublicWith(tt.target, tt.privateFiles)
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("statPublicWith(%q) error = %v, want %v", tt.target, err, tt.wantErr)
			}
			if tt.wantErr == nil && info == nil {
				t.Errorf("statPublicWith(%q) info = nil, want non-nil", tt.target)
			}
		})
	}
}

func TestListingSymlinksSkipsPrivateAndOutsideTargets(t *testing.T) {
	t.Parallel()

	served := newSite(t, map[string]string{
		"page.txt": "page", "second.txt": "second",
		"config/app.yaml": "# keep private", "config/rules.txt": "# keep private", ".http-server.yaml": "# hidden config",
	})
	link(t, "config/rules.txt", served, "_redirections")
	link(t, "../page.txt", served, "links/public-one.txt")
	link(t, "../second.txt", served, "links/public-two.txt")
	link(t, "../config/app.yaml", served, "links/to-settings.txt")
	link(t, "../config/rules.txt", served, "links/to-rules.txt")
	link(t, "../_redirections", served, "links/to-redirections.txt")
	link(t, "../.http-server.yaml", served, "links/to-hidden.txt")
	link(t, "../../outside.txt", served, "links/to-outside.txt")

	addr := startSite(t, &Server{Path: served, ConfigFilePrefix: ".http-server", SettingsFile: filepath.Join(served, "config", "app.yaml")})
	wantBody(t, addr, "/links/?output=plain-list", "public-one.txt\npublic-two.txt\n")
}

func (p *procPins) clear() {
	p.slots.Range(func(_, raw any) bool {
		slot := raw.(*procSlot)
		slot.mu.Lock()
		old := slot.current
		slot.current = nil
		slot.mu.Unlock()
		old.release()
		return true
	})
}

func TestPinLookupBorrowedDisablesPersistAndKeptLinks(t *testing.T) {
	t.Cleanup(keptLinks.clear)

	newTestPinnedLink := func(t *testing.T, through string) *pinnedLink {
		t.Helper()
		f, err := os.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		pin := &pinnedLink{folder: f, through: through}
		pin.refs.Store(1)
		t.Cleanup(pin.release)
		return pin
	}

	t.Run("evalSettingWith with borrowed pins does not read or overwrite keptLinks", func(t *testing.T) {
		target := t.TempDir()
		keptPin := newTestPinnedLink(t, "/kept")
		t.Cleanup(keptLinks.clear)
		keptLinks.slot(target).replace(nil, map[string]*pinnedLink{target: keptPin})

		_, _, _, release, err := evalSettingWith(nil, target, nil, pinOptions{
			pinLocal: true,
			persist:  true,
			borrowed: map[string]*pinnedLink{},
		})
		if err != nil {
			t.Fatalf("evalSettingWith(%q) error = %v, want nil", target, err)
		}
		defer release()

		snap := keptLinks.borrow(target)
		if snap == nil {
			t.Fatalf("keptLinks.borrow(%q) = nil, want existing pin preserved", target)
		}
		defer snap.release()
		if snap.links[target] != keptPin {
			t.Errorf("keptLinks[%q] = %v, want %v", target, snap.links[target], keptPin)
		}
	})

	t.Run("pinLookup finish with borrowed pins does not write to keptLinks", func(t *testing.T) {
		key := filepath.Join(t.TempDir(), "setting")
		borrowedPin := newTestPinnedLink(t, "/borrowed")
		ownedPin := newTestPinnedLink(t, "/owned")
		t.Cleanup(keptLinks.clear)

		lookup := &pinLookup{
			key:      key,
			pinLocal: true,
			persist:  true,
			borrowed: map[string]*pinnedLink{"/b": borrowedPin},
		}
		lookup.record("/b", borrowedPin)
		lookup.addOwned("/o", ownedPin.retain())
		defer lookup.release()

		lookup.finish(nil)

		if snap := keptLinks.borrow(key); snap != nil {
			snap.release()
			t.Errorf("keptLinks.borrow(%q) = non-nil after finish with borrowed pins, want nil", key)
		}
	})
}

type stubFileInfo struct {
	name string
	mode fs.FileMode
}

func (s stubFileInfo) Name() string       { return s.name }
func (s stubFileInfo) Size() int64        { return 0 }
func (s stubFileInfo) Mode() fs.FileMode  { return s.mode }
func (s stubFileInfo) ModTime() time.Time { return time.Time{} }
func (s stubFileInfo) IsDir() bool        { return s.mode.IsDir() }
func (s stubFileInfo) Sys() any           { return nil }

type mockDirHandle struct {
	lstatFn    func(name string) (os.FileInfo, error)
	openFileFn func(name string, flag int, perm os.FileMode) (*os.File, error)
}

func (m *mockDirHandle) Lstat(name string) (os.FileInfo, error) {
	if m.lstatFn == nil {
		return nil, errors.New("mockDirHandle.Lstat: lstatFn not implemented")
	}
	return m.lstatFn(name)
}

func (m *mockDirHandle) OpenFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	if m.openFileFn == nil {
		return nil, errors.New("mockDirHandle.OpenFile: openFileFn not implemented")
	}
	return m.openFileFn(name, flag, perm)
}

type mockReadlinkDirHandle struct {
	mockDirHandle
	readlinkFn func(name string) (string, error)
}

func (m *mockReadlinkDirHandle) Readlink(name string) (string, error) {
	if m.readlinkFn == nil {
		return "", errors.New("mockReadlinkDirHandle.Readlink: readlinkFn not implemented")
	}
	return m.readlinkFn(name)
}

func TestLstatNoJunction(t *testing.T) {
	t.Parallel()

	notALinkErr := errors.New("not a reparse link")

	t.Run("lstatNoJunction", func(t *testing.T) {
		t.Parallel()

		tests := []struct {
			name        string
			info        os.FileInfo
			lstatErr    error
			nilReadlink bool
			readlinkErr error
			wantErr     error
		}{
			{
				name:    "rejects irregular directory junction when readlink succeeds",
				info:    stubFileInfo{name: "junction", mode: fs.ModeIrregular},
				wantErr: errReplaced,
			},
			{
				name:        "preserves irregular cloud file when readlink fails",
				info:        stubFileInfo{name: "cloud.txt", mode: fs.ModeIrregular},
				readlinkErr: notALinkErr,
			},
			{
				name:        "preserves irregular file when readlink is nil",
				info:        stubFileInfo{name: "cloud.txt", mode: fs.ModeIrregular},
				nilReadlink: true,
			},
			{
				name: "returns regular file without calling readlink",
				info: stubFileInfo{name: "page.txt", mode: 0o644},
			},
			{
				name:     "propagates lstat error without calling readlink",
				lstatErr: fs.ErrNotExist,
				wantErr:  fs.ErrNotExist,
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()

				var readlink func(string) (string, error)
				if !tt.nilReadlink {
					readlink = func(name string) (string, error) {
						if tt.lstatErr != nil || (tt.info != nil && tt.info.Mode()&fs.ModeIrregular == 0) {
							t.Errorf("readlink(%q) called unexpectedly", name)
						}
						if tt.readlinkErr != nil {
							return "", tt.readlinkErr
						}
						return "target", nil
					}
				}

				got, err := lstatNoJunction(func(string) (os.FileInfo, error) {
					return tt.info, tt.lstatErr
				}, readlink, "entry")

				if !errors.Is(err, tt.wantErr) {
					t.Errorf("lstatNoJunction() error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantErr == nil && got != tt.info {
					t.Errorf("lstatNoJunction() info = %v, want %v", got, tt.info)
				}
				if tt.wantErr != nil && got != nil {
					t.Errorf("lstatNoJunction() info = %v, want nil on error", got)
				}
			})
		}
	})

	t.Run("lstatDirHandle", func(t *testing.T) {
		t.Parallel()

		irregular := stubFileInfo{name: "entry", mode: fs.ModeIrregular}

		t.Run("dirHandle with Readlink rejects junction", func(t *testing.T) {
			t.Parallel()
			h := &mockReadlinkDirHandle{
				mockDirHandle: mockDirHandle{
					lstatFn: func(string) (os.FileInfo, error) { return irregular, nil },
				},
				readlinkFn: func(string) (string, error) { return "target", nil },
			}
			got, err := lstatDirHandle(h, "entry")
			if !errors.Is(err, errReplaced) {
				t.Errorf("lstatDirHandle() error = %v, want %v", err, errReplaced)
			}
			if got != nil {
				t.Errorf("lstatDirHandle() info = %v, want nil", got)
			}
		})

		t.Run("dirHandle with Readlink preserves cloud file", func(t *testing.T) {
			t.Parallel()
			h := &mockReadlinkDirHandle{
				mockDirHandle: mockDirHandle{
					lstatFn: func(string) (os.FileInfo, error) { return irregular, nil },
				},
				readlinkFn: func(string) (string, error) { return "", notALinkErr },
			}
			got, err := lstatDirHandle(h, "entry")
			if err != nil {
				t.Fatalf("lstatDirHandle() error = %v, want nil", err)
			}
			if got != irregular {
				t.Errorf("lstatDirHandle() info = %v, want %v", got, irregular)
			}
		})

		t.Run("dirHandle without Readlink preserves irregular file", func(t *testing.T) {
			t.Parallel()
			h := &mockDirHandle{
				lstatFn: func(string) (os.FileInfo, error) { return irregular, nil },
			}
			got, err := lstatDirHandle(h, "entry")
			if err != nil {
				t.Fatalf("lstatDirHandle() error = %v, want nil", err)
			}
			if got != irregular {
				t.Errorf("lstatDirHandle() info = %v, want %v", got, irregular)
			}
		})
	})

	t.Run("dirHandle callers reject irregular junctions before opening", func(t *testing.T) {
		t.Parallel()

		newJunctionHandle := func() *mockReadlinkDirHandle {
			return &mockReadlinkDirHandle{
				mockDirHandle: mockDirHandle{
					lstatFn: func(string) (os.FileInfo, error) {
						return stubFileInfo{name: "junction", mode: fs.ModeIrregular}, nil
					},
				},
				readlinkFn: func(string) (string, error) { return "target", nil },
			}
		}

		s := &Server{}
		if f, err := s.openFileAt(newJunctionHandle(), "junction"); !errors.Is(err, errReplaced) {
			if f != nil {
				f.Close()
			}
			t.Errorf("openFileAt(junction) error = %v, want %v", err, errReplaced)
		}

		if res, err := readLoadedRegularFile(newJunctionHandle(), "junction"); !errors.Is(err, errReplaced) {
			if res.loaded != nil && res.loaded.file != nil {
				res.loaded.file.Close()
			}
			t.Errorf("readLoadedRegularFile(junction) error = %v, want %v", err, errReplaced)
		}

		if info, err := statPrivateFileAt(newJunctionHandle(), "junction"); !errors.Is(err, errReplaced) || info != nil {
			t.Errorf("statPrivateFileAt(junction) = (%v, %v), want (nil, %v)", info, err, errReplaced)
		}

		if loaded, err := openPrivateFileAt(newJunctionHandle(), "junction", func(os.FileInfo) bool { return false }); !errors.Is(err, errReplaced) || loaded != nil {
			if loaded != nil && loaded.file != nil {
				loaded.file.Close()
			}
			t.Errorf("openPrivateFileAt(junction) = (%v, %v), want (nil, %v)", loaded, err, errReplaced)
		}
	})
}
