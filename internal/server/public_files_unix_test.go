//go:build unix

package server

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// pipe creates a named pipe at name inside dir. Reading one waits for a writer,
// so its cleanup acts as one and frees any request still stuck on it.
func pipe(t *testing.T, dir, name string) {
	t.Helper()

	location := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(location, 0o644); err != nil {
		t.Skipf("named pipes are not available: %v", err)
	}
	t.Cleanup(func() {
		if w, err := os.OpenFile(location, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
	})
}

func TestNamedPipesAnswerPromptly(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "readme/page.txt": "page"})
	var logged serverLog
	addr := startSite(t, &Server{Path: served, LogOutput: &logged})

	pipe(t, served, "pipe.txt")
	pipe(t, served, "doc/README.md")
	pipe(t, served, "index/index.html")
	pipe(t, served, "readme/README.md")
	link(t, "pipe.txt", served, "linked.txt")

	for _, target := range []string{"/pipe.txt", "/linked.txt", "/doc/README.md", "/index/"} {
		t.Run(target, func(t *testing.T) {
			earlier := len(logged.String())

			wantNotFound(t, addr, target)

			if warnings := logged.warningsSince(earlier); len(warnings) != 1 || !strings.Contains(warnings[0], "refused to serve") || !strings.Contains(warnings[0], "not a regular file") {
				t.Errorf("GET %s logged the warnings %q, want one that it was refused for not being a regular file", target, warnings)
			}
		})
	}

	t.Run("listing next to a README pipe", func(t *testing.T) {
		if got := get(t, addr, "/readme/"); got.status != http.StatusOK || !strings.Contains(got.body, "page.txt") {
			t.Errorf("GET /readme/ = %d, want a listing with page.txt", got.status)
		}
	})

	earlier := len(logged.String())
	wantBody(t, addr, "/?output=plain-list", "doc/\nindex/\nreadme/\npage.txt\n")
	if warnings := logged.warningsSince(earlier); len(warnings) > 0 {
		t.Errorf("GET / logged the warnings %q, want none about the pipes it leaves out", warnings)
	}
}

func TestRulesPipeStopsStartup(t *testing.T) {
	served := t.TempDir()
	pipe(t, served, "_redirections")

	done := make(chan error, 1)
	go func() { done <- (&Server{Path: served}).LoadRedirectionsIfEnabled() }()

	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "_redirections") {
			t.Errorf("LoadRedirectionsIfEnabled() = %v, want an error naming the rules file", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("LoadRedirectionsIfEnabled() is stuck reading a named pipe")
	}
}

func TestCustomNotFoundPageIsNotAPipe(t *testing.T) {
	served := newSite(t, map[string]string{"404.html": "custom page"})
	parent := filepath.Dir(served)
	link(t, "served/404.html", parent, "404.html")
	addr := startSite(t, &Server{Path: served, CustomNotFoundPage: filepath.Join(parent, "404.html")})
	pipe(t, parent, "pipe.html")

	s := &Server{Path: served, CustomNotFoundPage: filepath.Join(parent, "pipe.html"), ETagMaxSize: "5M", Port: 5000}
	if err := s.Validate(); err == nil || !strings.Contains(err.Error(), "it is not a regular file") {
		t.Errorf("Validate() with a named pipe as the custom 404 page = %v, want an error saying it is not a regular file", err)
	}

	relink(t, "pipe.html", parent, "404.html")
	if got := get(t, addr, "/missing"); got.status != http.StatusNotFound || got.body != "custom page" {
		t.Errorf("GET /missing = %d %q, want 404 with the startup custom page", got.status, got.body)
	}
}

func TestFolderWithoutItsSlashRedirectsOnThisSite(t *testing.T) {
	// A browser reads a backslash as a slash and skips tabs and new lines, so
	// "/\evil.example/", "/\t/evil.example/" and "//evil.example/" all name the
	// site evil.example.
	served := newSite(t, map[string]string{
		"docs/page.txt":            "page",
		"evil.example/page.txt":    "page",
		`\evil.example/page.txt`:   "page",
		"\t/evil.example/page.txt": "page",
		"\n/evil.example/page.txt": "page",
	})
	addr := startSite(t, &Server{Path: served})

	tests := []struct {
		name         string
		target       string
		wantLocation string
	}{
		{name: "ordinary folder", target: "/docs", wantLocation: "/docs/"},
		{name: "folder behind two slashes", target: "//evil.example", wantLocation: "/evil.example/"},
		{name: "folder whose name starts with a backslash", target: "/%5Cevil.example", wantLocation: "/%5Cevil.example/"},
		{name: "folder inside one named with a tab", target: "/%09/evil.example", wantLocation: "/%09/evil.example/"},
		{name: "folder inside one named with a new line", target: "/%0A/evil.example", wantLocation: "/%0A/evil.example/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := get(t, addr, tt.target)

			if location := got.header.Get("Location"); got.status != http.StatusMovedPermanently || location != tt.wantLocation {
				t.Errorf("GET %s = %d with Location %q, want 301 with Location %q", tt.target, got.status, location, tt.wantLocation)
			}

			if listing := get(t, addr, tt.wantLocation); listing.status != http.StatusOK || !strings.Contains(listing.body, "page.txt") {
				t.Errorf("GET %s = %d, want a listing with page.txt", tt.wantLocation, listing.status)
			}
		})
	}
}

func TestTextListingsEscapeControlCharacters(t *testing.T) {
	served := newSite(t, map[string]string{
		"new\nline.txt":            "page",
		"\x1b[2Jcolor.txt":         "page",
		"tab\tdelete\x7f.txt":      "page",
		"next\u0085line\u009b.txt": "page",
		"party 🎉.txt":              "page",
		`back\slash.txt`:           "page",
		"fol\nder/sub/page.txt":    "page",
	})
	names := []string{`new\nline.txt`, `\x1b[2Jcolor.txt`, `tab\tdelete\x7f.txt`, `next\u0085line\u009b.txt`, "party 🎉.txt", `back\slash.txt`}

	// Not every file system takes names that are not valid UTF-8.
	if err := os.WriteFile(filepath.Join(served, "caf\xe9\x9b.txt"), []byte("latin"), 0o644); err == nil {
		names = append(names, "caf\xe9\x9b.txt")
	}
	addr := startSite(t, &Server{Path: served})

	t.Run("plain list", func(t *testing.T) {
		lines := strings.Split(get(t, addr, "/?output=plain-list").body, "\n")
		for _, name := range append(names, `fol\nder/`) {
			if !slices.Contains(lines, name) {
				t.Errorf("GET / lists %q, want a line with %q", lines, name)
			}
		}
	})

	t.Run("terminal", func(t *testing.T) {
		body := get(t, addr, "/?output=terminal").body
		for _, name := range append(names, `fol\nder`) {
			if !strings.Contains(body, "  "+name+"  ") {
				t.Errorf("GET / lists %q, want %q in it", body, name)
			}
		}
	})

	t.Run("folder lines of the terminal", func(t *testing.T) {
		body := get(t, addr, "/fol%0Ader/sub/?output=terminal").body
		for _, line := range []string{"Current directory: /fol\\nder/sub/\n", "Parent directory: /fol\\nder/\n"} {
			if !strings.Contains(body, line) {
				t.Errorf("GET /fol%%0Ader/sub/ lists %q, want the line %q", body, line)
			}
		}
	})
}

// openInBrowser returns the page at address as a browser holds it after running
// its scripts, and skips the test where no browser it knows is installed.
func openInBrowser(t *testing.T, address string) string {
	t.Helper()

	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome-headless-shell"} {
		browser, err := exec.LookPath(name)
		if err != nil {
			continue
		}

		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()

		page, err := exec.CommandContext(ctx, browser, "--headless", "--disable-gpu", "--user-data-dir="+t.TempDir(), "--dump-dom", address).Output()
		if err != nil {
			t.Fatalf("%s can't open %q: %v", name, address, err)
		}
		return string(page)
	}

	t.Skip("no Chrome or Chromium is installed")
	return ""
}

func TestAddressHighlightsTheFilesItNames(t *testing.T) {
	served := newSite(t, map[string]string{
		"page.txt":       "page",
		"other.txt":      "other",
		`back\slash.txt`: "page",
		`end\`:           "page",
	})
	addr := startSite(t, &Server{Path: served})
	highlighted := regexp.MustCompile(`data-name="([^"]*)" class="file-selected"`)

	tests := []struct {
		name  string
		hash  string
		wants []string
	}{
		{name: "one file", hash: "f:page.txt", wants: []string{"page.txt"}},
		{name: "no file", hash: "f:missing.txt"},
		{name: "a backslash in a name", hash: `f:back\slash.txt`, wants: []string{`back\slash.txt`}},
		{name: "a backslash at the end of a name", hash: `f:end\/f:page.txt`, wants: []string{`end\`, "page.txt"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			page := openInBrowser(t, "http://"+addr+"/#"+tt.hash)

			var got []string
			for _, match := range highlighted.FindAllStringSubmatch(page, -1) {
				got = append(got, match[1])
			}
			if !slices.Equal(got, tt.wants) {
				t.Errorf("/#%s highlights %q, want %q", tt.hash, got, tt.wants)
			}
		})
	}
}
