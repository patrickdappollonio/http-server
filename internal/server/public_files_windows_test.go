package server

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// junction creates a directory junction, the kind of folder link Windows lets
// any user make.
func junction(t *testing.T, target, dir, name string) {
	t.Helper()

	location := filepath.Join(dir, name)
	out, err := exec.Command("cmd", "/c", "mklink", "/J", location, target).CombinedOutput()
	if err != nil {
		t.Fatalf("unable to create junction %q: %v: %s", name, err, out)
	}
	t.Cleanup(func() { os.Remove(location) })
}

func TestJunctionsFollowTheSameRulesAsLinks(t *testing.T) {
	served := newSite(t, map[string]string{"page.txt": "page", "sub/inner.txt": "inner"})
	parent := filepath.Dir(served)
	writeFiles(t, parent, map[string]string{"private/note.txt": outsideContent})

	junction(t, served, parent, "current")
	junction(t, filepath.Join(served, "sub"), served, "inside")
	junction(t, filepath.Join(parent, "private"), served, "leaving")

	addr := startSite(t, &Server{Path: filepath.Join(parent, "current")})
	wantBody(t, addr, "/page.txt", "page")
	wantBody(t, addr, "/inside/inner.txt", "inner")
	wantNotFound(t, addr, "/leaving/")
	wantNotFound(t, addr, "/leaving/note.txt")
	wantBody(t, addr, "/?output=plain-list", "sub/\ninside\npage.txt\n")
}
