package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// program makes the test binary hold the whole program. Go takes a test result
// from its cache when that binary did not change, and does not see what a child
// "go build" reads.
var program func()

func init() { program = main }

// startBinary builds the program, runs it inside dir, and returns its address.
func startBinary(t *testing.T, dir string, args ...string) string {
	t.Helper()

	binary := filepath.Join(t.TempDir(), "http-server.exe")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("unable to build the program: %v: %s", err, out)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	cmd := exec.Command(binary, append(args, "--port", fmt.Sprint(port))...)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatalf("unable to start the program: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	addr := fmt.Sprintf("http://127.0.0.1:%d", port)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if resp, err := http.Get(addr + "/_/health"); err == nil {
			resp.Body.Close()
			return addr
		}
	}
	t.Fatal("the program did not start listening")
	return ""
}

func TestOnlyTheCustomStylesheetSkipsForcedDownloads(t *testing.T) {
	served := t.TempDir()
	for _, name := range []string{"theme/style.css", "style.css", "vendor/theme/style.css", "other.css"} {
		location := filepath.Join(served, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(location, []byte("body {}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	addr := startBinary(t, served, "--custom-css-file", "theme/style.css", "--force-download-extensions", "css")

	for target, want := range map[string]string{
		"/theme/style.css":        "",
		"/style.css":              `attachment; filename="style.css"`,
		"/vendor/theme/style.css": `attachment; filename="style.css"`,
		"/other.css":              `attachment; filename="other.css"`,
	} {
		resp, err := http.Get(addr + target)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Content-Disposition"); resp.StatusCode != http.StatusOK || got != want {
			t.Errorf("GET %s = %d with Content-Disposition %q, want 200 with %q", target, resp.StatusCode, got, want)
		}
	}
}
