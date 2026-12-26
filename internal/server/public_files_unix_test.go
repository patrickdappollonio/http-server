//go:build unix

package server

import (
	"net/http"
	"os"
	"path/filepath"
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
	addr := startSite(t, &Server{Path: served})

	pipe(t, served, "pipe.txt")
	pipe(t, served, "doc/README.md")
	pipe(t, served, "index/index.html")
	pipe(t, served, "readme/README.md")
	link(t, "pipe.txt", served, "linked.txt")

	for _, target := range []string{"/pipe.txt", "/linked.txt", "/doc/README.md", "/index/"} {
		t.Run(target, func(t *testing.T) {
			wantNotFound(t, addr, target)
		})
	}

	t.Run("listing next to a README pipe", func(t *testing.T) {
		if got := get(t, addr, "/readme/"); got.status != http.StatusOK || !strings.Contains(got.body, "page.txt") {
			t.Errorf("GET /readme/ = %d, want a listing with page.txt", got.status)
		}
	})

	wantBody(t, addr, "/?output=plain-list", "doc/\nindex/\nreadme/\npage.txt\n")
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
