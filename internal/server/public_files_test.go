package server

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const outsideContent = "outside content"

// startSite runs the startup steps of a real server and returns its address.
func startSite(t *testing.T, s *Server) string {
	t.Helper()

	s.Port = 5000
	s.ETagMaxSize = "5M"
	s.LogOutput = io.Discard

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

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("unable to connect to %q: %v", addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	request := "GET " + target + " HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n"
	for _, h := range headers {
		request += h + "\r\n"
	}
	fmt.Fprint(conn, request+"\r\n")

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("GET %s got no answer: %v", target, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("unable to read the answer to GET %s: %v", target, err)
	}
	return visit{status: resp.StatusCode, header: resp.Header, body: string(body)}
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
