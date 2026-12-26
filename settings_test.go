package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/patrickdappollonio/http-server/internal/server"
	"github.com/spf13/cobra"
)

// settingsStartTimeout is how long a launched server gets to either
// listen or exit before the journey is considered stuck.
const settingsStartTimeout = 5 * time.Second

// settingsRun describes one launch of the built program the way an
// operator would run it: a working directory holding the settings file
// and the files being served, an explicit environment and command line.
type settingsRun struct {
	// Files are created in the working directory. A name ending in a
	// slash creates a directory.
	Files map[string]string

	// Env is the complete environment of the program. Nothing is
	// inherited, so variables such as USERNAME never leak in.
	Env []string

	Args []string

	// Setup runs after the files are created, for anything they cannot express.
	Setup func(t *testing.T, dir string)

	// NoPortFlag leaves --port off the command line, for journeys where
	// the port comes from the environment or the settings file.
	NoPortFlag bool
}

// settingsServer is a launched program.
type settingsServer struct {
	port     int
	cmd      *exec.Cmd
	log      *bytes.Buffer
	exited   chan struct{}
	started  bool
	timedOut bool
}

// settingsBuild compiles the program once for a test and returns its path.
func settingsBuild(t *testing.T) string {
	t.Helper()

	name := "http-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}

	bin := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("unable to build the program: %v\n%s", err, out)
	}

	return bin
}

// settingsFreePort asks the system for a port nobody is listening on.
func settingsFreePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unable to find a free port: %v", err)
	}
	defer l.Close()

	return l.Addr().(*net.TCPAddr).Port
}

// start launches the program and waits until it either listens or exits.
func (r settingsRun) start(t *testing.T, bin string) *settingsServer {
	t.Helper()

	dir := t.TempDir()
	files := map[string]string{"hello.txt": "hello from the fake site"}
	for name, content := range r.Files {
		files[name] = content
	}

	for name, content := range files {
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if r.Setup != nil {
		r.Setup(t, dir)
	}

	s := &settingsServer{
		port:   settingsFreePort(t),
		log:    &bytes.Buffer{},
		exited: make(chan struct{}),
	}

	args := append([]string{}, r.Args...)
	if !r.NoPortFlag {
		args = append(args, "--port", strconv.Itoa(s.port))
	}

	s.cmd = exec.Command(bin, args...)
	s.cmd.Dir = dir
	s.cmd.Env = append([]string{"HOME=" + dir}, r.Env...)
	s.cmd.Stdout = s.log
	s.cmd.Stderr = s.log

	if err := s.cmd.Start(); err != nil {
		t.Fatalf("unable to launch the program: %v", err)
	}

	go func() {
		_ = s.cmd.Wait()
		close(s.exited)
	}()

	t.Cleanup(func() { s.stop() })

	deadline := time.Now().Add(settingsStartTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-s.exited:
			return s
		case <-time.After(25 * time.Millisecond):
		}

		if c, err := net.DialTimeout("tcp", s.addr(), 100*time.Millisecond); err == nil {
			c.Close()
			s.started = true
			return s
		}
	}

	s.timedOut = true

	return s
}

func (s *settingsServer) addr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.port))
}

// stop ends the program and waits for it, so its output can be read safely.
func (s *settingsServer) stop() {
	select {
	case <-s.exited:
	default:
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
}

// output returns everything the program printed.
func (s *settingsServer) output() string {
	s.stop()
	return s.log.String()
}

// refused fails the test unless the program stopped by itself, and
// returns what it printed.
func (s *settingsServer) refused(t *testing.T) string {
	t.Helper()

	out := s.output()
	if s.started {
		t.Fatalf("the server started but should have stopped; it printed:\n%s", out)
	}

	if s.timedOut {
		t.Fatalf("the server neither started nor stopped within %s; it printed:\n%s", settingsStartTimeout, out)
	}

	return out
}

// serving fails the test unless the program is listening.
func (s *settingsServer) serving(t *testing.T) {
	t.Helper()

	if !s.started {
		t.Fatalf("the server did not start; it printed:\n%s", s.output())
	}
}

// settingsResponse is what a visitor gets back.
type settingsResponse struct {
	Status int
	Body   string
	Header http.Header
}

// get requests a path from the running server. Credentials are sent
// as basic authentication when user is not empty, and a bearer token
// when token is not empty.
func (s *settingsServer) get(t *testing.T, path, user, pass, token string) settingsResponse {
	t.Helper()

	req, err := http.NewRequest(http.MethodGet, "http://"+s.addr()+path, nil)
	if err != nil {
		t.Fatal(err)
	}

	if user != "" {
		req.SetBasicAuth(user, pass)
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 5 * time.Second}

	res, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v\nthe server printed:\n%s", path, err, s.log.String())
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}

	return settingsResponse{Status: res.StatusCode, Body: string(body), Header: res.Header}
}

// settingsExpectContains fails the test when text lacks any of the parts.
func settingsExpectContains(t *testing.T, text string, parts ...string) {
	t.Helper()

	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Errorf("expected the message to contain %q, got:\n%s", p, text)
		}
	}
}

// settingsExpectAbsent fails the test when text holds any of the parts.
func settingsExpectAbsent(t *testing.T, text string, parts ...string) {
	t.Helper()

	for _, p := range parts {
		if strings.Contains(text, p) {
			t.Errorf("the message must not contain %q, got:\n%s", p, text)
		}
	}
}

func TestSettings(t *testing.T) {
	bin := settingsBuild(t)

	t.Run("file", func(t *testing.T) { settingsFileJourneys(t, bin) })
}

// settingsFileJourneys covers the settings file being found, read and parsed.
func settingsFileJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	broken := []struct {
		name    string
		content string
		line    string
	}{
		{
			name:    "a repeated setting",
			content: "username: bobfake\npassword: hunter2-fake\npassword: again-fake\n",
			line:    "line 3",
		},
		{
			name:    "text instead of settings",
			content: "password hunter2-fake\n",
			line:    "line 1",
		},
		{
			name:    "a list instead of settings",
			content: "- hunter2-fake\n- bobfake\n",
			line:    "line 1",
		},
	}

	for _, tt := range broken {
		t.Run("a file with "+tt.name+" stops startup naming the file and line", func(t *testing.T) {
			s := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin)
			out := s.refused(t)

			settingsExpectContains(t, out, file, tt.line)
			settingsExpectAbsent(t, out, "hunter2-fake", "bobfake", "again-fake", "passwor...")
		})
	}

	t.Run("a directory in place of the file stops startup", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file + "/": ""}}.start(t, bin)

		settingsExpectContains(t, s.refused(t), file)
	})

	t.Run("a file nobody can read stops startup", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("file permissions are not enforced here")
		}

		s := settingsRun{
			Files: map[string]string{file: "username: bobfake\npassword: hunter2-fake\n"},
			Setup: func(t *testing.T, dir string) {
				if err := os.Chmod(filepath.Join(dir, file), 0o000); err != nil {
					t.Fatal(err)
				}
			},
		}.start(t, bin)
		out := s.refused(t)

		settingsExpectContains(t, out, file)
		settingsExpectAbsent(t, out, "hunter2-fake", "bobfake")
	})

	t.Run("a pipe in place of the file stops startup instead of waiting on it", func(t *testing.T) {
		if _, err := exec.LookPath("mkfifo"); err != nil {
			t.Skip("mkfifo is not available")
		}

		s := settingsRun{
			Setup: func(t *testing.T, dir string) {
				if err := exec.Command("mkfifo", filepath.Join(dir, file)).Run(); err != nil {
					t.Skipf("unable to create a pipe: %v", err)
				}
			},
		}.start(t, bin)

		settingsExpectContains(t, s.refused(t), file)
	})

	t.Run("no settings file starts the server", func(t *testing.T) {
		s := settingsRun{}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusOK {
			t.Errorf("expected status 200, got %d", got.Status)
		}
	})

	t.Run("an empty settings file starts the server", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file: "# nothing to see\n"}}.start(t, bin)
		s.serving(t)
	})
}

// TestSettingsFileRecordedOnServer checks the absolute path of the loaded
// settings file is recorded on the server, and left empty without one.
func TestSettingsFileRecordedOnServer(t *testing.T) {
	newCommand := func() *cobra.Command {
		cmd := &cobra.Command{}
		cmd.Flags().String("title", "", "")
		return cmd
	}

	resolve := func(t *testing.T, p string) string {
		t.Helper()

		got, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}

		return got
	}

	for _, name := range []string{".http-server.yaml", ".http-server.yml"} {
		t.Run("the loaded "+name+" is recorded", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("title: fake title\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			t.Chdir(dir)

			var srv server.Server
			if err := bindCobraAndViper(newCommand(), &srv); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !filepath.IsAbs(srv.SettingsFile) {
				t.Fatalf("expected an absolute path, got %q", srv.SettingsFile)
			}

			if got, want := resolve(t, srv.SettingsFile), resolve(t, filepath.Join(dir, name)); got != want {
				t.Errorf("expected %q, got %q", want, got)
			}
		})
	}

	t.Run("no settings file leaves it empty", func(t *testing.T) {
		t.Chdir(t.TempDir())

		var srv server.Server
		if err := bindCobraAndViper(newCommand(), &srv); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if srv.SettingsFile != "" {
			t.Errorf("expected no settings file, got %q", srv.SettingsFile)
		}
	})
}
