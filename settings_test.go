package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/golang-jwt/jwt/v5"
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

	// Messages name this folder, and t.TempDir would put the words of the
	// test's name in them, such as the setting the test looks for
	dir, err := os.MkdirTemp("", "run")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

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

// refused fails the test unless the program stopped by itself with an exit
// code that tells a supervisor it failed, and returns what it printed.
func (s *settingsServer) refused(t *testing.T) string {
	t.Helper()

	out := s.output()
	if s.started {
		t.Fatalf("the server started but should have stopped; it printed:\n%s", out)
	}

	if s.timedOut {
		t.Fatalf("the server neither started nor stopped within %s; it printed:\n%s", settingsStartTimeout, out)
	}

	if code := s.cmd.ProcessState.ExitCode(); code <= 0 {
		t.Errorf("expected a non-zero exit code when startup stops, got %d", code)
	}

	return out
}

// finished fails the test unless the program ended by itself reporting
// success, and returns what it printed.
func (s *settingsServer) finished(t *testing.T) string {
	t.Helper()

	out := s.output()
	if s.started {
		t.Fatalf("the server started but should have ended by itself; it printed:\n%s", out)
	}

	if s.timedOut {
		t.Fatalf("the program neither started nor ended within %s; it printed:\n%s", settingsStartTimeout, out)
	}

	if code := s.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("expected the exit code 0, got %d; it printed:\n%s", code, out)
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
	t.Run("values", func(t *testing.T) { settingsValueJourneys(t, bin) })
	t.Run("names", func(t *testing.T) { settingsNameJourneys(t, bin) })
	t.Run("list", func(t *testing.T) { settingsListJourneys(t, bin) })
	t.Run("ambient", func(t *testing.T) { settingsAmbientJourneys(t, bin) })
	t.Run("login", func(t *testing.T) { settingsLoginJourneys(t, bin) })
	t.Run("secrets", func(t *testing.T) { settingsSecretJourneys(t, bin) })
	t.Run("precedence", func(t *testing.T) { settingsPrecedenceJourneys(t, bin) })
	t.Run("flags", func(t *testing.T) { settingsFlagJourneys(t, bin) })
	t.Run("words", func(t *testing.T) { settingsWordJourneys(t, bin) })
	t.Run("stylesheet", func(t *testing.T) { settingsStylesheetJourneys(t, bin) })
}

// settingsStylesheetJourneys covers where a custom stylesheet may live: only
// inside the served folder.
func settingsStylesheetJourneys(t *testing.T, bin string) {
	inside := []struct {
		name  string
		path  string
		sheet string
	}{
		{"directly in the served folder", "site", "site/theme.css"},
		{"in a subfolder of the served folder", "site", "site/assets/theme.css"},
		{"in the working directory being served", ".", "theme.css"},
		{"anywhere while the whole filesystem is served", "/", "theme.css"},
		{"in a served folder written with a trailing slash", "site/", "site/theme.css"},
		{"named with two leading dots", "site", "site/..theme.css"},
	}

	for _, tt := range inside {
		t.Run("a stylesheet "+tt.name+" starts the server", func(t *testing.T) {
			settingsRun{
				Files: map[string]string{tt.sheet: "body {}"},
				Args:  []string{"--path", tt.path, "--custom-css-file", tt.sheet},
			}.start(t, bin).serving(t)
		})
	}

	outside := []struct {
		name  string
		path  string
		sheet string
		files map[string]string
	}{
		{
			"in a folder whose name begins with the served folder's", "site2", "site2-private/s.css",
			map[string]string{"site2/": "", "site2-private/s.css": "body {}"},
		},
		{
			"beside the served folder with a name that begins with its name", "site", "site.css",
			map[string]string{"site/": "", "site.css": "body {}"},
		},
		{
			"reached by climbing out of the served folder", "site", "site/../theme.css",
			map[string]string{"site/": "", "theme.css": "body {}"},
		},
		{
			"reached by climbing into a similarly named folder", "site", "site/../site-private/theme.css",
			map[string]string{"site/": "", "site-private/theme.css": "body {}"},
		},
		{"that is the served folder itself", "site", "site", map[string]string{"site/": ""}},
		{"that is the folder above the served one", "site", "site/..", map[string]string{"site/": ""}},
	}

	for _, tt := range outside {
		t.Run("a stylesheet "+tt.name+" stops startup", func(t *testing.T) {
			out := settingsRun{
				Files: tt.files,
				Args:  []string{"--path", tt.path, "--custom-css-file", tt.sheet},
			}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "is outside the server's path")
		})
	}

	unavailable := []struct {
		name  string
		sheet string
		files map[string]string
		setup func(t *testing.T, dir string)
	}{
		{
			"that is a link leading out of the served folder", "site/theme.css",
			map[string]string{"site/": "", "theme.css": "body {}"}, settingsLink("../theme.css", "site/theme.css"),
		},
		{
			"behind a folder link leading out of the served folder", "site/assets/theme.css",
			map[string]string{"site/": "", "private/theme.css": "body {}"}, settingsLink("../private", "site/assets"),
		},
		{"with a name that is never served", "site/.http-server.css", map[string]string{"site/.http-server.css": "body {}"}, nil},
		{"that is the rules file", "site/theme.css", map[string]string{"site/_redirections": "/old /new temporary\n"}, settingsLink("_redirections", "site/theme.css")},
		{
			"that is a link with a name that is never served", "site/.http-server-theme.css",
			map[string]string{"site/theme.css": "body {}"}, settingsLink("theme.css", "site/.http-server-theme.css"),
		},
		{
			"that is a link named like a redirections file", "site/_redirects",
			map[string]string{"site/theme.css": "body {}"}, settingsLink("theme.css", "site/_redirects"),
		},
		{
			"behind a folder link with a name that is never served", "site/.http-server-dir/a.css",
			map[string]string{"site/assets/a.css": "body {}"}, settingsLink("assets", "site/.http-server-dir"),
		},
		{
			"that the server can't read", "site/theme.css", map[string]string{"site/theme.css": "body {}"},
			func(t *testing.T, dir string) {
				location := filepath.Join(dir, "site", "theme.css")
				if err := os.Chmod(location, 0); err != nil {
					t.Fatal(err)
				}
				if _, err := os.ReadFile(location); err == nil {
					t.Skip("this user can read a file whatever its mode")
				}
			},
		},
	}

	for _, tt := range unavailable {
		t.Run("a stylesheet "+tt.name+" stops startup", func(t *testing.T) {
			out := settingsRun{
				Files: tt.files,
				Setup: tt.setup,
				Args:  []string{"--path", "site", "--custom-css-file", tt.sheet},
			}.start(t, bin).refused(t)

			settingsExpectContains(t, out, strconv.Quote(tt.sheet), "can't be served to visitors")
		})
	}

	t.Run("a stylesheet visitors can't get is not named when it may hold a secret", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{"site/": "", "theme.css": "body {}"},
			Setup: settingsLink("../theme.css", "site/password=hunter2-fake"),
			Args:  []string{"--path", "site", "--custom-css-file", "site/password=hunter2-fake"},
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, `"custom-css-file"`)
		settingsExpectAbsent(t, out, "hunter2-fake")
	})

	t.Run("a stylesheet that is a link inside the served folder reaches visitors", func(t *testing.T) {
		s := settingsRun{
			Files: map[string]string{"site/assets/theme.css": "body {}"},
			Setup: settingsLink("assets/theme.css", "site/theme.css"),
			Args:  []string{"--path", "site", "--custom-css-file", "site/theme.css"},
		}.start(t, bin)
		s.serving(t)

		page := s.get(t, "/", "", "", "")
		link := regexp.MustCompile(`<link rel="stylesheet" href="([^"]*)">\s*</head>`).FindStringSubmatch(page.Body)
		if link == nil {
			t.Fatalf("GET / = %d without a link to the stylesheet", page.Status)
		}

		if got := s.get(t, link[1], "", "", ""); got.Status != http.StatusOK || got.Body != "body {}" {
			t.Errorf("GET %s, which the page links to, = %d %q, want 200 %q", link[1], got.Status, got.Body, "body {}")
		}
	})
}

// settingsWordJourneys covers words in the command line that are not flags.
// A setting written without its dashes is one, and skipping it would start
// the server without that setting.
func settingsWordJourneys(t *testing.T, bin string) {
	words := []struct {
		name   string
		args   []string
		absent []string
	}{
		{"a setting written without its dashes", []string{"password=hunter2-fake"}, []string{"hunter2-fake", "password="}},
		{
			"a space after each equals sign",
			[]string{"--username=", "bobfake", "--password=", "hunter2-fake"},
			[]string{"bobfake", "hunter2-fake"},
		},
		{"a flag typed with a long dash", []string{"\u2013password=hunter2-fake"}, []string{"hunter2-fake", "password="}},
		{"a folder without the path flag", []string{"site-fake"}, []string{"site-fake"}},
		{"a value after a true or false flag", []string{"--cors", "false"}, nil},
		{"the word help", []string{"help"}, nil},
	}

	for _, tt := range words {
		t.Run(tt.name+" stops startup without repeating the word", func(t *testing.T) {
			run := settingsRun{Args: tt.args, Files: map[string]string{"site-fake/": ""}}
			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "not a flag", "\"--path\"")
			settingsExpectAbsent(t, out, tt.absent...)
		})
	}

	// These end by themselves, before any word is looked at
	asked := []struct {
		name string
		args []string
		want []string
	}{
		{"the help flag", []string{"--help"}, []string{
			"Usage:", "--path",
			`require JWT tokens to carry the claims "exp" and "iat", and check them and "nbf", if present, against the current time`,
			`maximum size of a markdown file to render, where bigger size = more memory and processor usage: larger or too complex files are served as plain text (default "128K")`,
			`maximum size for etag header generation, where bigger size = more processor usage (default "5M")`,
		}},
		{"the short help flag", []string{"-h"}, []string{"Usage:", "--path"}},
		{"the help flag next to a word", []string{"site-fake", "--help"}, []string{"Usage:", "--path"}},
		{"the version flag", []string{"--version"}, nil},
		{"the short version flag", []string{"-v"}, nil},
		{"the completion command", []string{"completion", "bash"}, nil},
		{"the completion command without a shell", []string{"completion"}, []string{"bash", "zsh"}},
	}

	for _, tt := range asked {
		t.Run(tt.name+" still ends without starting the server", func(t *testing.T) {
			run := settingsRun{Args: tt.args, NoPortFlag: true, Files: map[string]string{"site-fake/": ""}}

			settingsExpectContains(t, run.start(t, bin).finished(t), tt.want...)
		})
	}

	// A shell asks for completions from whatever folder it is in, and they
	// have nothing to do with the settings file there
	completions := []struct {
		name     string
		args     []string
		settings string
		want     string
	}{
		{"the completion command next to a settings file", []string{"completion", "bash"}, "title: fake\n", "bash completion"},
		{"the completion command next to a settings file that cannot be used", []string{"completion", "bash"}, "password hunter2-fake\n- fake\n", "bash completion"},
		{"a completion request next to a settings file", []string{"__complete", "--pa"}, "title: fake\n", "--path"},
		{"a completion request next to a settings file that cannot be used", []string{"__complete", "--pa"}, "unheard-of: fake\n", "--path"},
	}

	for _, tt := range completions {
		t.Run(tt.name+" still ends without starting the server", func(t *testing.T) {
			run := settingsRun{Args: tt.args, NoPortFlag: true, Files: map[string]string{".http-server.yaml": tt.settings}}

			settingsExpectContains(t, run.start(t, bin).finished(t), tt.want)
		})
	}
}

// settingsFlagJourneys covers mistakes in the command line, which can hold
// the password or the JWT key.
func settingsFlagJourneys(t *testing.T, bin string) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{"the password flag with one dash", []string{"-password=hunter2-fake"}, []string{"\"--password\"", "two dashes"}},
		{"the password flag with one dash and a space", []string{"-password", "hunter2-fake"}, []string{"\"--password\"", "two dashes"}},
		{"the username flag with one dash", []string{"-username=hunter2-fake"}, []string{"\"--username\"", "two dashes"}},
		{"the JWT key flag with one dash", []string{"-jwt-key=hunter2-fake"}, []string{"\"--jwt-key\"", "two dashes"}},
		{"a misspelled flag with one dash", []string{"-pasword=hunter2-fake"}, []string{"\"--password\"", "two dashes"}},
		{"an unknown flag with one dash", []string{"-secret=hunter2-fake"}, []string{"two dashes"}},
		{"the password flag with three dashes", []string{"---password=hunter2-fake"}, []string{"\"--password\"", "two dashes"}},
		{"a misspelled flag", []string{"--pasword=hunter2-fake"}, []string{"\"--pasword\"", "\"--password\""}},
		{"a misspelled flag in capitals", []string{"--PASWORD=hunter2-fake"}, []string{"\"--PASWORD\"", "\"--password\""}},
		{"a misspelled flag and a space", []string{"--jwt_key", "hunter2-fake"}, []string{"\"--jwt_key\"", "\"--jwt-key\""}},
		{"an unknown flag", []string{"--unheard-of=hunter2-fake"}, []string{"\"--unheard-of\""}},
		{"a misspelled flag that has digits", []string{"--custom-404-cod=hunter2-fake"}, []string{"\"--custom-404-cod\"", "\"--custom-404-code\""}},
		{"an unknown flag holding digits", []string{"--hunter2-fake"}, []string{"unknown flag"}},
		{"a colon after the flag", []string{"--password:hunter2-fake"}, []string{"unknown flag", "\"--password\""}},
		{"a colon after an unknown flag", []string{"--secret:hunter-fake"}, []string{"unknown flag"}},
		{"an unknown flag of one letter", []string{"-x"}, []string{"unknown flag \"-x\""}},
		{"a flag and its value in one argument", []string{"--password hunter2-fake"}, []string{"unknown flag", "\"--password\""}},
		{"a value run into the flag", []string{"--passwordhunter-fake"}, []string{"unknown flag"}},
		{"a value run into a misspelled flag", []string{"--paswordhunter-fake"}, []string{"unknown flag"}},
		{"a value run into a shortened flag", []string{"--passwdhunter-fake"}, []string{"unknown flag"}},
		{"a value run into a short word for the password", []string{"--passhunterfake"}, []string{"unknown flag", "not shown"}},
		{"a value run into a short word for the password in capitals", []string{"--PASShunterfake"}, []string{"unknown flag", "not shown"}},
		{"a value run into a short word for the JWT key", []string{"--jwthunterfake=x"}, []string{"unknown flag", "not shown"}},
		{"a value before a short word for the password", []string{"--hunterfakepass"}, []string{"unknown flag", "not shown"}},
		{"a shortened flag", []string{"--passwd=hunter2-fake"}, []string{"\"--passwd\"", "\"--password\""}},
		{"a short word for the password", []string{"--pass=hunter2-fake"}, []string{"\"--pass\""}},
		{"a value that is not a number", []string{"--port=hunter2-fake"}, []string{"\"--port\"", "whole number"}},
		{"a value that is not true or false", []string{"--gzip=hunter2-fake"}, []string{"\"--gzip\"", "true or false"}},
		{"a value that is not a list", []string{"--force-download-extensions", "hunter2-fake\""}, []string{"\"--force-download-extensions\""}},
		{"a setting without its dashes after the short path flag", []string{"-d", "password=hunter2-fake"}, []string{"path", "\"--password\""}},
		{"a setting without its dashes after the path flag", []string{"--path", "password=hunter2-fake"}, []string{"path", "\"--password\""}},
		{"a misspelled setting without its dashes after the path flag", []string{"--path", "pasword=hunter2-fake"}, []string{"path", "\"--password\""}},
		{"a setting and a colon after the path flag", []string{"--path", "jwt-key: hunter2-fake"}, []string{"path", "\"--jwt-key\""}},
		{"a setting joined to the short path flag", []string{"-dpassword=hunter2-fake"}, []string{"\"--password\"", "two dashes"}},
		{"a flag written with one dash that starts like the short path flag", []string{"-disable-etag"}, []string{"\"--disable-etag\"", "two dashes"}},
		{
			"a flag written with one dash that starts like the short path flag, before a folder",
			[]string{"-disable-directory-listing", "--path", "."},
			[]string{"\"--disable-directory-listing\"", "two dashes"},
		},
		{"a setting joined to the short path flag, before a folder", []string{"-dpassword=hunter2-fake", "--path", "."}, []string{"\"--password\"", "two dashes"}},
		{"a setting without its dashes after the short path flag, before a folder", []string{"-d", "password=hunter2-fake", "-d", "."}, []string{"path", "\"--password\""}},
		{"a setting without its dashes joined to the path flag, before a folder", []string{"--path=password=hunter2-fake", "--path=."}, []string{"path", "\"--password\""}},
		{"a setting without its dashes after the path flag, after a folder", []string{"--path", ".", "--path", "password=hunter2-fake"}, []string{"path", "\"--password\""}},
		{"a setting run into its value after the short path flag, before a folder", []string{"-d", "passwordhunter2-fake", "-d", "."}, []string{"path", "not shown"}},
	}

	for _, tt := range tests {
		t.Run(tt.name+" stops startup without printing the value", func(t *testing.T) {
			out := settingsRun{Args: tt.args}.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.want...)
			settingsExpectAbsent(t, out, "hunter", "\"assword", "assword=")
		})
	}

	// A value after a space that starts with a dash may be the next flag, taken
	// because the flag before it lost its value, so no part of it is printed.
	login := []string{"--username", "bobfake", "--password"}

	dashes := []struct {
		name   string
		args   []string
		flag   string
		absent []string
	}{
		{"a path prefix followed by the password flag", []string{"--pathprefix", "--password=hunter2-fake"}, "--pathprefix", []string{"password"}},
		{"a path prefix followed by a misspelled flag", []string{"--pathprefix", "--pasword=hunter2-fake"}, "--pathprefix", []string{"pasword"}},
		{"a title followed by the password flag", []string{"--title", "--password=hunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by the password flag and a colon", []string{"--title", "--password:hunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by the password flag and its value in one argument", []string{"--title", "--password hunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by the password flag run into its value", []string{"--title", "--passwordhunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by a shortened password flag", []string{"--title", "--pass=hunter2-fake"}, "--title", []string{"pass"}},
		{"a title followed by a misspelled flag", []string{"--title", "--pasword=hunter2-fake"}, "--title", []string{"pasword"}},
		{"a title followed by a flag written with one dash", []string{"--title", "-password=hunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by a flag typed with a long dash", []string{"--title", "\u2013password=hunter2-fake"}, "--title", []string{"password"}},
		{"a title followed by a flag typed with the longest dash", []string{"--title", "\u2014password=hunter2-fake"}, "--title", []string{"password"}},
		{"the short path flag followed by a flag", []string{"-d", "--gzip"}, "--path", []string{"gzip"}},
		{"a password followed by two dashes alone", append(login[:3:3], "--"), "--password", nil},
		{"a password followed by the short path flag", append(login[:3:3], "-d", "site-fake"), "--password", []string{"\"-d\"", "site-fake"}},
		{"a password followed by a short flag and its value", append(login[:3:3], "-p8080"), "--password", []string{"\"-p\"", "8080"}},
		{"a password followed by the help flag", append(login[:3:3], "--help"), "--password", []string{"help"}},
		{"a password followed by the short help flag", append(login[:3:3], "-h"), "--password", []string{"\"-h\""}},
		{"a password followed by the version flag", append(login[:3:3], "--version"), "--password", []string{"version"}},
		{"a password followed by the short version flag", append(login[:3:3], "-v"), "--password", []string{"\"-v\""}},
		{
			"a password followed by a flag before it is given again",
			append(login[:3:3], "--gzip", "--password", "second-fake"),
			"--password",
			[]string{"gzip", "second-fake"},
		},
		{"a list followed by the password flag", []string{"--force-download-extensions", "--password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{
			"a list followed by a flag the second time it is given",
			[]string{"--force-download-extensions", "jpg", "--force-download-extensions", "--gzip"},
			"--force-download-extensions",
			[]string{"gzip"},
		},
		{"a list with a flag after a comma", []string{"--force-download-extensions", "jpg,--gzip"}, "--force-download-extensions", []string{"gzip"}},
		{"a list with a flag after a comma and a space", []string{"--force-download-extensions", "jpg, --password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{"a list with a flag after a space", []string{"--force-download-extensions", "jpg --password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{"a list with a flag after a quote", []string{"--force-download-extensions", "jpg,\"--password=hunter2-fake\""}, "--force-download-extensions", []string{"password"}},
		{"a list with a flag typed with a long dash after a comma", []string{"--force-download-extensions", "jpg,\u2013password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{"a list after an equals sign with a flag after a comma", []string{"--force-download-extensions=jpg,--gzip"}, "--force-download-extensions", []string{"gzip"}},
		{"a list after an equals sign with a flag after a comma and a space", []string{"--force-download-extensions=jpg, --password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{"a list after an equals sign with a flag after a space", []string{"--force-download-extensions=jpg --password=hunter2-fake"}, "--force-download-extensions", []string{"password"}},
		{"a list after an equals sign with a flag after a quote", []string{"--force-download-extensions=jpg,\"--password=hunter2-fake\""}, "--force-download-extensions", []string{"password"}},
	}

	for _, tt := range dashes {
		t.Run(tt.name+" stops startup naming only the flag it was given to", func(t *testing.T) {
			out := settingsRun{Args: tt.args}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "\""+tt.flag+"\"", "equals sign")
			settingsExpectAbsent(t, out, append([]string{"hunter"}, tt.absent...)...)
		})
	}

	firsts := []struct {
		name string
		args []string
	}{
		{"after a space", []string{"--force-download-extensions", " --password=hunter2-fake"}},
		{"after an equals sign and a space", []string{"--force-download-extensions= --password=hunter2-fake"}},
		{"after a quote", []string{"--force-download-extensions", "\"--password=hunter2-fake\""}},
	}

	for _, tt := range firsts {
		t.Run("a list whose first item is a flag "+tt.name+" stops startup without calling it a later item", func(t *testing.T) {
			out := settingsRun{Args: tt.args}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "\"--force-download-extensions\"", "starts with a dash", "equals sign")
			settingsExpectAbsent(t, out, "hunter", "password", "after the first")
		})
	}

	// Every path in the command line is checked, also one that a later path replaces
	folders := []struct {
		name string
		args []string
		want []string
	}{
		{
			"the name of a setting after the short path flag, before a folder",
			[]string{"-d", "disable-directory-listing", "--path", "./site-fake"},
			[]string{"\"-d\"", "\"disable-directory-listing\"", "\"--disable-directory-listing\""},
		},
		{
			"a flag joined to the path flag, before a folder",
			[]string{"--path=--disable-directory-listing", "--path", "./site-fake"},
			[]string{"\"--path\"", "\"--disable-directory-listing\""},
		},
		{"a shortened flag written with one dash, before a folder", []string{"-disable-listing", "--path", "./site-fake"}, []string{"\"-d\"", "\"isable-listing\""}},
		{"a folder that does not exist", []string{"--path", "./missing-fake"}, []string{"\"--path\"", "\"./missing-fake\""}},
		{"a folder that does not exist, before a folder", []string{"--path", "./missing-fake", "--path", "./site-fake"}, []string{"\"--path\"", "\"./missing-fake\""}},
		{"a folder that does not exist, after a folder", []string{"--path", "./site-fake", "-d", "./missing-fake"}, []string{"\"-d\"", "\"./missing-fake\""}},
		{"a file, before a folder", []string{"--path", "./hello.txt", "--path", "./site-fake"}, []string{"\"--path\"", "\"./hello.txt\""}},
	}

	site := map[string]string{"site-fake/inside.txt": "inside the fake site"}

	for _, tt := range folders {
		t.Run(tt.name+" stops startup naming the flag and the path", func(t *testing.T) {
			out := settingsRun{Args: tt.args, Files: site}.start(t, bin).refused(t)

			settingsExpectContains(t, out, append([]string{"not a directory"}, tt.want...)...)
			settingsExpectAbsent(t, out, "not shown")
		})
	}

	t.Run("a setting and its value after the path flag, before a folder, stops startup naming the flag and not the path", func(t *testing.T) {
		out := settingsRun{
			Args:  []string{"--path", "disable-directory-listing: true", "-d", "./site-fake"},
			Files: site,
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "not a directory", "not shown", "\"--path\"", "\"--disable-directory-listing\"")
		settingsExpectAbsent(t, out, "listing: true")
	})

	// Command lines that look close to the mistakes above and are not one
	starts := []struct {
		name string
		args []string
		env  []string
		path string
		want string
	}{
		{"a true or false flag followed by another flag", []string{"--gzip", "--path", "./site-fake"}, nil, "/inside.txt", "inside the fake site"},
		{"a good folder given twice, the last one served,", []string{"--path", "./other-fake", "-d", "./site-fake"}, nil, "/inside.txt", "inside the fake site"},
		{
			"a folder in the command line over a path in the environment that is not a folder",
			[]string{"--path", "./site-fake"},
			[]string{"FILE_SERVER_PATH=./missing-fake"},
			"/inside.txt", "inside the fake site",
		},
		{"a value that starts with a dash after an equals sign", []string{"--title=-draft-"}, nil, "/", "<title>-draft-</title>"},
	}

	for _, tt := range starts {
		t.Run(tt.name+" starts the server", func(t *testing.T) {
			s := settingsRun{Args: tt.args, Env: tt.env, Files: map[string]string{
				"site-fake/inside.txt": "inside the fake site",
				"other-fake/other.txt": "inside the other fake site",
			}}.start(t, bin)
			s.serving(t)

			if got := s.get(t, tt.path, "", "", ""); got.Status != http.StatusOK || !strings.Contains(got.Body, tt.want) {
				t.Errorf("GET %s = status %d and a body without %q:\n%s", tt.path, got.Status, tt.want, got.Body)
			}
		})
	}
}

// settingsPrecedenceJourneys covers which value is used when a setting is
// given in more than one place.
func settingsPrecedenceJourneys(t *testing.T, bin string) {
	files := map[string]string{".http-server.yaml": "title: from-file\nusername: file-user\npassword: file-pass\n"}

	titles := []struct {
		name string
		run  settingsRun
		want string
	}{
		{"the settings file alone", settingsRun{}, "from-file"},
		{"the environment over the settings file", settingsRun{
			Env: []string{"FILE_SERVER_PAGE_TITLE=from-alias"},
		}, "from-alias"},
		{"the prefixed variable over its alias", settingsRun{
			Env: []string{"FILE_SERVER_PAGE_TITLE=from-alias", "FILE_SERVER_TITLE=from-prefixed"},
		}, "from-prefixed"},
		{"the short variable over the prefixed one", settingsRun{
			Env: []string{"FILE_SERVER_PAGE_TITLE=from-alias", "FILE_SERVER_TITLE=from-prefixed", "TITLE=from-short"},
		}, "from-short"},
		{"the flag over everything", settingsRun{
			Env:  []string{"FILE_SERVER_PAGE_TITLE=from-alias", "FILE_SERVER_TITLE=from-prefixed", "TITLE=from-short"},
			Args: []string{"--title", "from-flag"},
		}, "from-flag"},
		{"the settings file over an empty variable", settingsRun{
			Env: []string{"TITLE="},
		}, "from-file"},
	}

	for _, tt := range titles {
		t.Run("the title uses "+tt.name, func(t *testing.T) {
			run := tt.run
			run.Files = files

			s := run.start(t, bin)
			s.serving(t)

			got := s.get(t, "/", "file-user", "file-pass", "")
			if !strings.Contains(got.Body, "<title>"+tt.want+"</title>") {
				t.Errorf("expected the title %q in the page, got status %d and:\n%s", tt.want, got.Status, got.Body)
			}
		})
	}

	all := []string{
		"USERNAME=short-user", "PASSWORD=short-pass",
		"FILE_SERVER_USERNAME=prefixed-user", "FILE_SERVER_PASSWORD=prefixed-pass",
		"HTTP_USER=alias-user", "HTTP_PASS=alias-pass",
	}

	logins := []struct {
		name     string
		run      settingsRun
		wantUser string
		wantPass string
	}{
		{"the settings file alone", settingsRun{}, "file-user", "file-pass"},
		{"the settings file username over ambient USERNAME", settingsRun{
			Env: []string{"USERNAME=short-user"},
		}, "file-user", "file-pass"},
		{"the settings file username over an empty USERNAME", settingsRun{
			Env: []string{"USERNAME="},
		}, "file-user", "file-pass"},
		{"the aliases over the settings file", settingsRun{Env: all[4:]}, "alias-user", "alias-pass"},
		{"the prefixed variables over the aliases", settingsRun{Env: all[2:]}, "prefixed-user", "prefixed-pass"},
		{"the prefixed username and short password when all variables are set", settingsRun{Env: all}, "prefixed-user", "short-pass"},
		{"the flags over everything", settingsRun{
			Env:  all,
			Args: []string{"--username", "flag-user", "--password", "flag-pass"},
		}, "flag-user", "flag-pass"},
	}

	for _, tt := range logins {
		t.Run("the login uses "+tt.name, func(t *testing.T) {
			run := tt.run
			run.Files = files

			s := run.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", tt.wantUser, tt.wantPass, ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with (%s, %s), got %d", tt.wantUser, tt.wantPass, got.Status)
			}

			for _, prefix := range []string{"file", "alias", "prefixed", "short", "flag"} {
				user := prefix + "-user"
				if user != tt.wantUser {
					if got := s.get(t, "/hello.txt", user, tt.wantPass, ""); got.Status != http.StatusUnauthorized {
						t.Errorf("expected status 401 with rejected username %s, got %d", user, got.Status)
					}
				}
				if pass := prefix + "-pass"; user != tt.wantUser || pass != tt.wantPass {
					if got := s.get(t, "/hello.txt", user, pass, ""); got.Status != http.StatusUnauthorized {
						t.Errorf("expected status 401 with the %s login, got %d", prefix, got.Status)
					}
				}
			}
		})
	}
}

// settingsJWTKey is a fake signing key long enough to avoid the short key warning.
const settingsJWTKey = "fake-jwt-signing-key-0123456789-abcdefghij"

// settingsToken signs a token that carries no expiry, which the server only
// accepts when it is not asked to validate the time claims.
func settingsToken(t *testing.T) string {
	t.Helper()

	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "visitor"}).SignedString([]byte(settingsJWTKey))
	if err != nil {
		t.Fatal(err)
	}

	return token
}

// settingsSecretJourneys covers the username, password and JWT key staying
// out of the messages printed when startup stops.
func settingsSecretJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	secrets := []string{"bobfake", "hunter2-fake", settingsJWTKey}

	conflicts := []struct {
		name string
		run  settingsRun
	}{
		{"all three in the flags", settingsRun{Args: []string{
			"--username", "bobfake", "--password", "hunter2-fake", "--jwt-key", settingsJWTKey,
		}}},
		{"all three in the environment", settingsRun{Env: []string{
			"HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake", "JWT_KEY=" + settingsJWTKey,
		}}},
		{"all three in the settings file", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\njwt-key: " + settingsJWTKey + "\n",
		}}},
		{"a username with a password from another place", settingsRun{
			Args:  []string{"--username", "bobfake", "--jwt-key", settingsJWTKey},
			Files: map[string]string{file: "password: hunter2-fake\n"},
		}},
		{"a username and a JWT key", settingsRun{Args: []string{
			"--username", "bobfake", "--jwt-key", settingsJWTKey,
		}}},
	}

	for _, tt := range conflicts {
		t.Run("a login next to a JWT key, "+tt.name+", stops startup without printing them", func(t *testing.T) {
			settingsExpectAbsent(t, tt.run.start(t, bin).refused(t), secrets...)
		})
	}

	t.Run("a login next to a JWT key says what conflicts", func(t *testing.T) {
		out := settingsRun{Args: []string{
			"--username", "bobfake", "--password", "hunter2-fake", "--jwt-key", settingsJWTKey,
		}}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "username", "password", "jwt-key")
	})

	t.Run("a login next to a JWT key says what conflicts, whatever other variable of the key is empty", func(t *testing.T) {
		out := settingsRun{Env: []string{
			"JWT_KEY=", "FILE_SERVER_JWT_KEY=" + settingsJWTKey, "HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake",
		}}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "username", "password", "jwt-key")
		settingsExpectAbsent(t, out, secrets...)
	})

	// A setting typed where a path goes can bring its secret along, and a line of the
	// settings file without its colon joins the line above. Such a value has a space,
	// an equals sign, a colon, or "pass" or "jwt" in any capitals.
	withheld := []struct {
		name    string
		run     settingsRun
		setting string
	}{
		{"a path typed as a flag with a long dash", settingsRun{Args: []string{"--path=\u2013password=hunter2-fake"}}, "path"},
		{"a path that is a setting run into its value", settingsRun{Args: []string{"-d", "passwordhunter2-fake"}}, "path"},
		{"a path in capitals in the environment", settingsRun{Env: []string{"FILE_SERVER_PATH=Passwordhunter2-fake"}}, "path"},
		{"a path in the settings file", settingsRun{Files: map[string]string{file: "path: JWT-hunter2-fake\n"}}, "path"},
		{"a path with too many link steps", settingsRun{
			Args:  []string{"--path", "jwt=hunter2-fake"},
			Files: map[string]string{"real/": "", "sub/": ""},
			Setup: func(t *testing.T, dir string) {
				detour := strings.Repeat("sub/../", 25)
				for i := range 20 {
					settingsLink(detour+fmt.Sprintf("step-%d", i+1), fmt.Sprintf("step-%d", i))(t, dir)
				}
				settingsLink(detour+"real", "step-20")(t, dir)
				settingsLink("step-0", "jwt=hunter2-fake")(t, dir)
			},
		}, "path"},
		{"a custom 404 page that does not exist", settingsRun{Args: []string{"--custom-404", "password=hunter2-fake"}}, "custom-404"},
		{"a custom 404 page that is a folder", settingsRun{
			Args:  []string{"--custom-404", "PASS-hunter2-fake"},
			Files: map[string]string{"PASS-hunter2-fake/": ""},
		}, "custom-404"},
		{"a custom 404 page inside a file", settingsRun{
			Args:  []string{"--custom-404", "plain.txt/jwt-hunter2-fake"},
			Files: map[string]string{"plain.txt": "fake text"},
		}, "custom-404"},
		{"a custom 404 page that is a link leading to itself", settingsRun{
			Args:  []string{"--custom-404", "password=hunter2-fake.html"},
			Setup: settingsLink("password=hunter2-fake.html", "password=hunter2-fake.html"),
		}, "custom-404"},
		{"a custom 404 page in the environment", settingsRun{Env: []string{"CUSTOM_404=key=hunter2-fake"}}, "custom-404"},
		{"a custom 404 page in the settings file", settingsRun{Files: map[string]string{file: "custom-404: hunter2-fake=1\n"}}, "custom-404"},
		{"a stylesheet that does not exist", settingsRun{Args: []string{"--custom-css-file", "password=hunter2-fake"}}, "custom-css-file"},
		{"a stylesheet outside the served folder", settingsRun{
			Args:  []string{"--path", "site-fake", "--custom-css-file", "bypass-hunter2-fake.css"},
			Files: map[string]string{"site-fake/": "", "bypass-hunter2-fake.css": "body {}"},
		}, "custom-css-file"},
		{"a served folder that leaves the stylesheet outside", settingsRun{
			Args:  []string{"--path", "jwt=hunter2-fake", "--custom-css-file", "style.css"},
			Files: map[string]string{"jwt=hunter2-fake/": "", "style.css": "body {}"},
		}, "path"},
		{"a path joined to the next line of the settings file", settingsRun{Files: map[string]string{file: "path: ./site\n  jwt-key hunter2-fake\n"}}, "path"},
		{"a true or false setting joined to the next line of the settings file", settingsRun{Files: map[string]string{file: "gzip: true\n  jwt-key hunter2-fake\n"}}, "gzip"},
		{"a custom 404 page joined to the next line of the settings file", settingsRun{Files: map[string]string{file: "custom-404: ./404.html\n  hunter2-fake\n"}}, "custom-404"},
		{"a custom 404 page of several lines in the settings file", settingsRun{Files: map[string]string{file: "custom-404: |\n  404.html\n  hunter2-fake\n"}}, "custom-404"},
		{"a custom 404 page with a colon", settingsRun{Args: []string{"--custom-404", "404.html:hunter2-fake"}}, "custom-404"},
		{"a custom 404 page on a Windows drive with another colon", settingsRun{Args: []string{"--custom-404", "C:\\404.html:hunter2-fake"}}, "custom-404"},
		{"a custom 404 page with a colon after a word, which is no Windows drive", settingsRun{Args: []string{"--custom-404", "site:hunter2-fake"}}, "custom-404"},
		{"a path with a colon after a word, which is no Windows drive", settingsRun{Args: []string{"--path", "site:hunter2-fake"}}, "path"},
		{"a stylesheet outside the served folder joined to the next line of the settings file", settingsRun{
			Files: map[string]string{file: "custom-css-file: ../theme.css\n  hunter2-fake\n"},
		}, "custom-css-file"},
		{"a served folder with a space that leaves the stylesheet outside", settingsRun{
			Args:  []string{"--path", "site hunter2-fake", "--custom-css-file", "style.css"},
			Files: map[string]string{"site hunter2-fake/": "", "style.css": "body {}"},
		}, "path"},
		{"a path prefix", settingsRun{Args: []string{"--pathprefix", "password=hunter2-fake"}}, "pathprefix"},
		{"a path prefix in the environment", settingsRun{Env: []string{"FILE_SERVER_PATH_PREFIX=/jwt=hunter2-fake/"}}, "pathprefix"},
		{"a path prefix in the settings file", settingsRun{Files: map[string]string{file: "pathprefix: /PassWord hunter2-fake/\n"}}, "pathprefix"},
	}

	for _, tt := range withheld {
		t.Run(tt.name+" that may hold a secret stops startup without printing it", func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "\""+tt.setting+"\"", "not shown", "secret")
			settingsExpectAbsent(t, out, "hunter")
		})
	}

	// A link with a harmless name can lead to a path that would not be shown as a value
	const secretFolder = "password=hunter2-fake"

	linked := []struct {
		name   string
		files  map[string]string
		setup  func(t *testing.T, dir string)
		reason string
	}{
		{"with a file in the way", map[string]string{secretFolder: "fake text"}, nil, "not a directory"},
		{
			"in a folder that can't be entered", map[string]string{secretFolder + "/x.html": "fake page"},
			func(t *testing.T, dir string) {
				location := filepath.Join(dir, secretFolder)
				if err := os.Chmod(location, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(location, 0o755) })
				if _, err := os.Stat(filepath.Join(location, "x.html")); err == nil {
					t.Skip("this user can enter a folder whatever its mode")
				}
			},
			"permission denied",
		},
	}

	for _, tt := range linked {
		t.Run("a custom 404 page that links to a path that may hold a secret, "+tt.name+", stops startup without printing that path", func(t *testing.T) {
			out := settingsRun{
				Files: tt.files,
				Args:  []string{"--custom-404", "404-fake.html"},
				Setup: func(t *testing.T, dir string) {
					settingsLink(secretFolder+"/x.html", "404-fake.html")(t, dir)
					if tt.setup != nil {
						tt.setup(t, dir)
					}
				},
			}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "\"404-fake.html\"", tt.reason)
			settingsExpectAbsent(t, out, "hunter")
		})
	}

	visible := []struct {
		name string
		run  settingsRun
		want []string
	}{
		{"path in the environment", settingsRun{Env: []string{"FILE_SERVER_PATH=./sties"}}, []string{"\"./sties\"", "variable FILE_SERVER_PATH", "not a directory"}},
		{"path in the settings file", settingsRun{Files: map[string]string{file: "path: ./sties\n"}}, []string{"\"./sties\"", file, "not a directory"}},
		{"path on a Windows drive", settingsRun{Args: []string{"--path", "C:\\sties"}}, []string{`"C:\\sties"`, "not a directory"}},
		{"path on a Windows drive with plain slashes", settingsRun{Args: []string{"--path", "d:/sties"}}, []string{"\"d:/sties\"", "not a directory"}},
		{"custom 404 page", settingsRun{Args: []string{"--custom-404", "./404-fake.html"}}, []string{"\"./404-fake.html\"", "does not exist"}},
		{"stylesheet", settingsRun{Args: []string{"--custom-css-file", "./theme-fake.css"}}, []string{"\"./theme-fake.css\"", "the command line", "a file that exists"}},
	}

	for _, tt := range visible {
		t.Run("a mistyped "+tt.name+" stops startup showing it", func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.want...)
			settingsExpectAbsent(t, out, "not shown")
		})
	}

	// Any other value can hold a secret too, as when two lines of a settings file run together
	long := strings.Repeat("fake words ", 10) + "hunter2-fake"
	unusable := []struct {
		setting  string
		value    string
		variable string
		accepted string
	}{
		{"gzip", "true key hunter2-fake", "GZIP", "true or false"},
		{"custom-404-code", "404 key hunter2-fake", "CUSTOM_404_CODE", "whole number"},
		{"etag-max-size", "5M key hunter2-fake", "ETAG_MAX_SIZE", "B, K, M or G"},
		{"markdown-max-size", "128K key hunter2-fake", "MARKDOWN_MAX_SIZE", "B, K, M or G"},
		{"force-download-extensions", "jpg\" key hunter2-fake", "FORCE_DOWNLOAD_EXTENSIONS", "commas"},
		{"path", "site key hunter2-fake", "FILE_SERVER_PATH", "not a directory"},
		{"pathprefix", "/site/ key hunter2-fake", "PATHPREFIX", "forward slash"},
		{"title", long, "TITLE", "at most 100 characters"},
		{"banner", strings.Repeat(long, 10), "BANNER", "at most 1000 characters"},
		{"custom-css-file", "site.css key hunter2-fake", "CUSTOM_CSS_FILE", "a file that exists"},
	}

	for _, tt := range unusable {
		places := []struct {
			name string
			run  settingsRun
			want string
		}{
			{"the command line", settingsRun{Args: []string{"--" + tt.setting + "=" + tt.value}}, tt.setting},
			{"the environment", settingsRun{Env: []string{tt.variable + "=" + tt.value}}, "variable " + tt.variable},
			{"the settings file", settingsRun{Files: map[string]string{file: tt.setting + ": '" + tt.value + "'\n"}}, file},
		}

		for _, place := range places {
			t.Run("an unusable value for "+tt.setting+" in "+place.name+" stops startup without printing it", func(t *testing.T) {
				out := place.run.start(t, bin).refused(t)

				settingsExpectContains(t, out, tt.setting+"\"", place.want, tt.accepted)
				settingsExpectAbsent(t, strings.ToLower(out), "hunter")
			})
		}
	}

	// The redirect rules are read from the served folder, and errors about them
	// name the file only, with the reason, when its folder may hold a secret.
	rules := []struct {
		name   string
		run    settingsRun
		reason string
	}{
		{"a mistake in the redirect rules", settingsRun{
			Files: map[string]string{"jwt=hunter2-fake/_redirections": "/old\n"},
		}, "line 1"},
		{"a redirect rule that sends the token to another site", settingsRun{
			Env:   []string{"JWT_KEY=" + settingsJWTKey},
			Files: map[string]string{"jwt=hunter2-fake/_redirections": "/go?token=:t https://example.test/:t temporary\n"},
		}, "line 1"},
		{"a folder in place of the redirect rules", settingsRun{
			Files: map[string]string{"jwt=hunter2-fake/_redirections/": ""},
		}, "not a regular file"},
		{"redirect rules that are a link to themselves", settingsRun{
			Files: map[string]string{"jwt=hunter2-fake/": ""},
			Setup: settingsLink("_redirections", "jwt=hunter2-fake/_redirections"),
		}, "symbolic links"},
		{"a mistake in the redirect rules next to a space", settingsRun{
			Args:  []string{"--path", "site hunter2-fake"},
			Files: map[string]string{"site hunter2-fake/_redirections": "/old\n"},
		}, "line 1"},
	}

	for _, tt := range rules {
		t.Run(tt.name+" in a folder that may hold a secret stops startup without printing the folder", func(t *testing.T) {
			if tt.run.Args == nil {
				tt.run.Args = []string{"--path", "jwt=hunter2-fake"}
			}

			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "_redirections", "served folder", tt.reason)
			settingsExpectAbsent(t, out, "hunter")
		})
	}

	t.Run("a mistake in the redirect rules in an ordinary folder shows the path of the file", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{"site-fake/_redirections": "/old\n"},
			Args:  []string{"--path", "site-fake"},
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "site-fake/_redirections", "line 1")
	})

	t.Run("a folder named like a setting is served", func(t *testing.T) {
		s := settingsRun{
			Files: map[string]string{"title=fake/page.txt": "fake page"},
			Args:  []string{"--path", "title=fake"},
		}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/page.txt", "", "", ""); got.Status != http.StatusOK {
			t.Errorf("expected status 200 for a file in the folder, got %d", got.Status)
		}
	})
}

// settingsLoginJourneys covers a username and a password, which only make
// sense together.
func settingsLoginJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	half := []struct {
		name string
		run  settingsRun
	}{
		{"the username flag alone", settingsRun{Args: []string{"--username", "bobfake"}}},
		{"the password flag alone", settingsRun{Args: []string{"--password", "hunter2-fake"}}},
		{"a username with an empty password", settingsRun{Args: []string{"--username", "bobfake", "--password", ""}}},
		{"a password with an empty username", settingsRun{Args: []string{"--username", "", "--password", "hunter2-fake"}}},
		{"FILE_SERVER_USERNAME alone", settingsRun{Env: []string{"FILE_SERVER_USERNAME=bobfake"}}},
		{"HTTP_USER alone", settingsRun{Env: []string{"HTTP_USER=bobfake"}}},
		{"HTTP_PASS alone", settingsRun{Env: []string{"HTTP_PASS=hunter2-fake"}}},
		{"FILE_SERVER_PASSWORD alone", settingsRun{Env: []string{"FILE_SERVER_PASSWORD=hunter2-fake"}}},
		{"PASSWORD alone", settingsRun{Env: []string{"PASSWORD=hunter2-fake"}}},
		{"a username alone in the settings file", settingsRun{Files: map[string]string{file: "username: bobfake\n"}}},
		{"a password alone in the settings file", settingsRun{Files: map[string]string{file: "password: hunter2-fake\n"}}},
		{"a password and a JWT key", settingsRun{Args: []string{"--password", "hunter2-fake", "--jwt-key", settingsJWTKey}}},
		{"USERNAME next to HTTP_USER", settingsRun{Env: []string{"USERNAME=ambientfake", "HTTP_USER=bobfake"}}},
		{"USERNAME next to FILE_SERVER_USERNAME", settingsRun{Env: []string{"USERNAME=ambientfake", "FILE_SERVER_USERNAME=bobfake"}}},
		{"USERNAME next to a username in the settings file", settingsRun{
			Env:   []string{"USERNAME=ambientfake"},
			Files: map[string]string{file: "username: bobfake\n"},
		}},
		{"USERNAME next to the username flag", settingsRun{
			Env:  []string{"USERNAME=ambientfake"},
			Args: []string{"--username", "bobfake"},
		}},
	}

	for _, tt := range half {
		t.Run(tt.name+" stops startup", func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "username", "password")
			settingsExpectAbsent(t, out, "hunter2-fake", "bobfake", "ambientfake")
		})
	}

	// A JWT key does not make up for the missing half of a username and password
	const (
		noPassword = "a username was set without a password"
		noUsername = "a password was set without a username"
	)

	halfWithKey := []struct {
		name string
		args []string
		file string
		want string
	}{
		{"a username without a password in the flags", []string{"--username", "bobfake"}, "", noPassword},
		{"a username with an empty password in the flags", []string{"--username", "bobfake", "--password="}, "", noPassword},
		{"a password without a username in the flags", []string{"--password", "hunter2-fake"}, "", noUsername},
		{"a password with an empty username in the flags", []string{"--password", "hunter2-fake", "--username="}, "", noUsername},
		{"a username without a password in the settings file", nil, "username: bobfake\n", noPassword},
		{"a username with an empty password in the settings file", nil, "username: bobfake\npassword:\n", noPassword},
		{"a password without a username in the settings file", nil, "password: hunter2-fake\n", noUsername},
		{"a password with an empty username in the settings file", nil, "password: hunter2-fake\nusername: \"\"\n", noUsername},
	}

	for _, tt := range halfWithKey {
		t.Run(tt.name+" stops startup next to a JWT key", func(t *testing.T) {
			run := settingsRun{Args: tt.args, Env: []string{"JWT_KEY=" + settingsJWTKey}}
			if tt.file != "" {
				run = settingsRun{Files: map[string]string{file: tt.file + "jwt-key: " + settingsJWTKey + "\n"}}
			}

			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.want)
			settingsExpectAbsent(t, out, "hunter2-fake", "bobfake", settingsJWTKey)
		})
	}

	// Both set, from whichever places, is a login
	pairs := []struct {
		name string
		run  settingsRun
	}{
		{"both flags", settingsRun{Args: []string{"--username", "bobfake", "--password", "hunter2-fake"}}},
		{"both variables", settingsRun{Env: []string{"HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"}}},
		{"both prefixed variables", settingsRun{Env: []string{"FILE_SERVER_USERNAME=bobfake", "FILE_SERVER_PASSWORD=hunter2-fake"}}},
		{"both in the settings file", settingsRun{Files: map[string]string{file: "username: bobfake\npassword: hunter2-fake\n"}}},
		{"a variable and the settings file", settingsRun{
			Env:   []string{"FILE_SERVER_USERNAME=bobfake"},
			Files: map[string]string{file: "password: hunter2-fake\n"},
		}},
		{"the settings file and a flag", settingsRun{
			Args:  []string{"--password", "hunter2-fake"},
			Files: map[string]string{file: "username: bobfake\n"},
		}},
		{"both flags over a list in the settings file", settingsRun{
			Args:  []string{"--username", "bobfake", "--password", "hunter2-fake"},
			Files: map[string]string{file: "username: [filefake]\n"},
		}},
		{"the prefixed variables over a list in the settings file", settingsRun{
			Env:   []string{"FILE_SERVER_USERNAME=bobfake", "FILE_SERVER_PASSWORD=hunter2-fake"},
			Files: map[string]string{file: "username: [filefake]\npassword: filepass-fake\n"},
		}},
		{"the aliases over a mapping in the settings file", settingsRun{
			Env:   []string{"HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
			Files: map[string]string{file: "username: {filefake: true}\n"},
		}},
		{"a prefixed variable next to USERNAME over a list in the settings file", settingsRun{
			Env:   []string{"USERNAME=otherfake", "FILE_SERVER_USERNAME=bobfake", "PASSWORD=hunter2-fake"},
			Files: map[string]string{file: "username: [filefake]\n"},
		}},
		{"the settings file over ambient USERNAME", settingsRun{
			Env:   []string{"USERNAME=otherfake"},
			Files: map[string]string{file: "username: bobfake\npassword: hunter2-fake\n"},
		}},
		{"the alias variable over ambient USERNAME", settingsRun{
			Env: []string{"USERNAME=otherfake", "HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
		}},
		{"the username flag over ambient USERNAME", settingsRun{
			Env:  []string{"USERNAME=otherfake"},
			Args: []string{"--username", "bobfake", "--password", "hunter2-fake"},
		}},
		{"the settings file over an empty USERNAME", settingsRun{
			Env:   []string{"USERNAME="},
			Files: map[string]string{file: "username: bobfake\npassword: hunter2-fake\n"},
		}},
		{"a prefixed variable over an empty USERNAME", settingsRun{
			Env: []string{"USERNAME=", "FILE_SERVER_USERNAME=bobfake", "PASSWORD=hunter2-fake"},
		}},
		{"both variables next to an empty USERNAME", settingsRun{
			Env: []string{"USERNAME=", "HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
		}},
		{"both variables next to an empty PASSWORD", settingsRun{
			Env: []string{"PASSWORD=", "HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
		}},
	}

	for _, tt := range pairs {
		t.Run(tt.name+" is a login", func(t *testing.T) {
			s := tt.run.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
				t.Errorf("expected status 401 without a login, got %d", got.Status)
			}

			if got := s.get(t, "/hello.txt", "bobfake", "hunter2-fake", ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with the login, got %d", got.Status)
			}
		})
	}

	// A flag that lost its own value takes the next flag as one, so the two can't be told apart
	t.Run("a password after a space that starts with a dash stops startup without printing it", func(t *testing.T) {
		out := settingsRun{Args: []string{"--username", "bobfake", "--password", "--hunter2-fake"}}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "\"--password\"", "equals sign")
		settingsExpectAbsent(t, out, "hunter2-fake")
	})

	// Nothing can go missing between a flag and a value joined by an equals sign
	t.Run("a password after an equals sign may be spelled like a flag", func(t *testing.T) {
		s := settingsRun{Args: []string{"--username", "bobfake", "--password=--gzip"}}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/hello.txt", "bobfake", "--gzip", ""); got.Status != http.StatusOK {
			t.Errorf("expected status 200 with the login, got %d", got.Status)
		}
	})

	// A blank username, password or JWT key is a login that went missing
	blanks := []struct {
		name string
		run  settingsRun
		want []string
	}{
		{"an empty username and password", settingsRun{
			Args: []string{"--username", "", "--password", ""},
		}, []string{"\"username\"", "\"password\"", "the command line"}},
		{"an empty username and password in the settings file", settingsRun{
			Files: map[string]string{file: "username: \"\"\npassword:\n"},
		}, []string{"\"username\"", "\"password\"", file}},
		{"an empty username", settingsRun{Args: []string{"--username="}}, []string{"\"username\"", "the command line"}},
		{"an empty password", settingsRun{Args: []string{"--password="}}, []string{"\"password\"", "the command line"}},
		{"an empty JWT key", settingsRun{Args: []string{"--jwt-key="}}, []string{"\"jwt-key\"", "the command line"}},
		{"an empty variable for the username", settingsRun{Env: []string{"HTTP_USER="}}, []string{"\"username\"", "HTTP_USER"}},
		{"an empty USERNAME", settingsRun{Env: []string{"USERNAME="}}, []string{"\"username\"", "variable USERNAME"}},
		{"an empty prefixed variable over ambient USERNAME", settingsRun{
			Env: []string{"USERNAME=ambientfake", "FILE_SERVER_USERNAME=", "PASSWORD=hunter2-fake"},
		}, []string{"\"username\"", "FILE_SERVER_USERNAME"}},
		{"an empty username in the settings file over ambient USERNAME", settingsRun{
			Env:   []string{"USERNAME=ambientfake", "PASSWORD=hunter2-fake"},
			Files: map[string]string{file: "username: \"\"\n"},
		}, []string{"\"username\"", file}},
		{"an empty variable for the password", settingsRun{Env: []string{"FILE_SERVER_PASSWORD="}}, []string{"\"password\"", "FILE_SERVER_PASSWORD"}},
		{"an empty variable for the JWT key", settingsRun{Env: []string{"JWT_KEY="}}, []string{"\"jwt-key\"", "JWT_KEY"}},
		{"a JWT key without a value in the settings file", settingsRun{Files: map[string]string{file: "jwt-key:\n"}}, []string{"\"jwt-key\"", file}},
		{"a JWT key in capitals without a value in the settings file", settingsRun{Files: map[string]string{file: "JWT-Key: \"\"\n"}}, []string{"\"jwt-key\"", file}},
		{"a JWT key in capitals with nothing after the colon in the settings file", settingsRun{Files: map[string]string{file: "JWT-Key:\n"}}, []string{"\"jwt-key\"", file}},
		{"an empty JWT key over a real one", settingsRun{
			Args: []string{"--jwt-key="},
			Env:  []string{"JWT_KEY=" + settingsJWTKey},
		}, []string{"\"jwt-key\"", "the command line"}},
		{"an empty variable for the JWT key over a real one in the settings file", settingsRun{
			Env:   []string{"JWT_KEY="},
			Files: map[string]string{file: "jwt-key: " + settingsJWTKey + "\n"},
		}, []string{"\"jwt-key\"", "JWT_KEY"}},
		{"empty variables for the username and password over a real login in the settings file", settingsRun{
			Env:   []string{"HTTP_USER=", "HTTP_PASS="},
			Files: map[string]string{file: "username: bobfake\npassword: hunter2-fake\n"},
		}, []string{"\"username\"", "HTTP_USER", "\"password\"", "HTTP_PASS"}},
		{"an empty password over a real login", settingsRun{
			Args: []string{"--password="},
			Env:  []string{"HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
		}, []string{"\"password\"", "the command line"}},
		{"an empty username next to a password and an empty JWT key", settingsRun{
			Args: []string{"--username=", "--password=hunter2-fake", "--jwt-key="},
		}, []string{"\"username\"", "\"jwt-key\"", "the command line"}},
	}

	for _, tt := range blanks {
		t.Run(tt.name+" stops startup saying where it is", func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, append([]string{"empty"}, tt.want...)...)
			settingsExpectAbsent(t, out, "bobfake", "hunter2-fake", settingsJWTKey)
		})
	}

	// Checking the dates of tokens turns no login on, so without one the site would be open
	datesOnly := []struct {
		name string
		run  settingsRun
	}{
		{"in the command line", settingsRun{Args: []string{"--ensure-unexpired-jwt"}}},
		{"in the environment", settingsRun{Env: []string{"ENSURE_UNEXPIRED_JWT=true"}}},
		{"in the settings file", settingsRun{Files: map[string]string{file: "ensure-unexpired-jwt: true\n"}}},
		{"in the command line over false in the environment", settingsRun{
			Args: []string{"--ensure-unexpired-jwt"},
			Env:  []string{"ENSURE_UNEXPIRED_JWT=false"},
		}},
	}

	for _, tt := range datesOnly {
		t.Run("checking the dates of tokens "+tt.name+" without a login stops startup saying that the JWT key is missing", func(t *testing.T) {
			settingsExpectContains(t, tt.run.start(t, bin).refused(t), "\"ensure-unexpired-jwt\"", "JWT key is missing", "\"jwt-key\"")
		})
	}

	login := []string{"HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"}

	datesStart := []struct {
		name  string
		run   settingsRun
		login bool
	}{
		{"off in the command line over true in the environment", settingsRun{
			Args: []string{"--ensure-unexpired-jwt=false"},
			Env:  []string{"ENSURE_UNEXPIRED_JWT=true"},
		}, false},
		{"off in the environment", settingsRun{Env: []string{"ENSURE_UNEXPIRED_JWT=false"}}, false},
		{"off in the settings file", settingsRun{Files: map[string]string{file: "ensure-unexpired-jwt: false\n"}}, false},
		{"on in the command line next to a username and password", settingsRun{Args: []string{"--ensure-unexpired-jwt"}, Env: login}, true},
		{"on in the environment next to a username and password", settingsRun{Env: append(login[:2:2], "ENSURE_UNEXPIRED_JWT=true")}, true},
		{"on in the settings file next to a username and password", settingsRun{Env: login, Files: map[string]string{file: "ensure-unexpired-jwt: true\n"}}, true},
	}

	for _, tt := range datesStart {
		t.Run("checking the dates of tokens "+tt.name+" starts the server", func(t *testing.T) {
			s := tt.run.start(t, bin)
			s.serving(t)

			open := http.StatusOK
			if tt.login {
				open = http.StatusUnauthorized
			}

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != open {
				t.Errorf("GET /hello.txt without a login = %d, want %d", got.Status, open)
			}

			if got := s.get(t, "/hello.txt", "bobfake", "hunter2-fake", ""); got.Status != http.StatusOK {
				t.Errorf("GET /hello.txt with the login = %d, want 200", got.Status)
			}
		})
	}

	t.Run("checking the dates of tokens next to a JWT key says at startup which claims it looks at", func(t *testing.T) {
		s := settingsRun{Args: []string{"--ensure-unexpired-jwt", "--jwt-key", settingsJWTKey}}.start(t, bin)
		s.serving(t)

		settingsExpectContains(t, s.output(), `JWT tokens must carry the claims "exp" and "iat", which are checked along with "nbf", if present`)
	})

	// Another complete login takes the place of a blank one
	complete := []struct {
		name string
		run  settingsRun
		jwt  bool
	}{
		{"an empty username and password next to a JWT key", settingsRun{
			Args: []string{"--username=", "--password="},
			Env:  []string{"JWT_KEY=" + settingsJWTKey},
		}, true},
		{"an empty variable for the password next to a JWT key", settingsRun{
			Args: []string{"--jwt-key", settingsJWTKey},
			Env:  []string{"HTTP_PASS="},
		}, true},
		{"a username and password without a value in the settings file next to a JWT key", settingsRun{
			Files: map[string]string{file: "username:\npassword: \"\"\njwt-key: " + settingsJWTKey + "\n"},
		}, true},
		{"USERNAME and an empty password next to a JWT key", settingsRun{
			Args: []string{"--password=", "--jwt-key", settingsJWTKey},
			Env:  []string{"USERNAME=ambientfake"},
		}, true},
		{"an empty username in the settings file over ambient USERNAME next to a JWT key", settingsRun{
			Env:   []string{"USERNAME=ambientfake"},
			Files: map[string]string{file: "username: \"\"\njwt-key: " + settingsJWTKey + "\n"},
		}, true},
		{"an empty JWT_KEY next to a JWT key in its prefixed variable", settingsRun{
			Env: []string{"JWT_KEY=", "FILE_SERVER_JWT_KEY=" + settingsJWTKey},
		}, true},
		{"a JWT key in JWT_KEY next to another one in its prefixed variable", settingsRun{
			Env: []string{"FILE_SERVER_JWT_KEY=another-" + settingsJWTKey, "JWT_KEY=" + settingsJWTKey},
		}, true},
		{"an empty JWT key over a real one next to a username and password", settingsRun{
			Args: []string{"--jwt-key="},
			Env:  []string{"JWT_KEY=" + settingsJWTKey, "HTTP_USER=bobfake", "HTTP_PASS=hunter2-fake"},
		}, false},
		{"an empty variable for the JWT key next to a username and password", settingsRun{
			Args: []string{"--username", "bobfake", "--password", "hunter2-fake"},
			Env:  []string{"JWT_KEY="},
		}, false},
	}

	for _, tt := range complete {
		t.Run(tt.name+" starts with the complete login", func(t *testing.T) {
			s := tt.run.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
				t.Errorf("expected status 401 without a login, got %d", got.Status)
			}

			user, pass, token := "bobfake", "hunter2-fake", ""
			if tt.jwt {
				user, pass, token = "", "", settingsToken(t)
			}

			if got := s.get(t, "/hello.txt", user, pass, token); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with the login, got %d", got.Status)
			}
		})
	}
}

// settingsAmbientJourneys covers the USERNAME environment variable, which
// Windows and some Linux desktops set to the name of the logged in user.
func settingsAmbientJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	incomplete := []struct {
		name       string
		run        settingsRun
		missingKey bool // whether tokens are to be checked, which takes a JWT key
	}{
		{"alone", settingsRun{}, false},
		{"next to an empty password flag", settingsRun{Env: []string{"HTTP_PASS=fakepass"}, Args: []string{"--password", ""}}, false},
		{"next to an empty JWT key", settingsRun{Args: []string{"--jwt-key="}}, false},
		{"next to checking the dates of tokens turned off", settingsRun{Env: []string{"ENSURE_UNEXPIRED_JWT=false"}}, false},
		{"next to checking the dates of tokens in the command line", settingsRun{Args: []string{"--ensure-unexpired-jwt"}}, true},
		{"next to checking the dates of tokens in the environment", settingsRun{Env: []string{"ENSURE_UNEXPIRED_JWT=true"}}, true},
		{"next to checking the dates of tokens in the settings file", settingsRun{Files: map[string]string{file: "ensure-unexpired-jwt: true\n"}}, true},
		{"next to checking the dates of tokens and an empty JWT key", settingsRun{Args: []string{"--ensure-unexpired-jwt", "--jwt-key="}}, true},
	}

	for _, tt := range incomplete {
		t.Run(tt.name+" it stops startup saying what to do about it", func(t *testing.T) {
			run := tt.run
			run.Env = append([]string{"USERNAME=ambientfake"}, run.Env...)

			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "variable USERNAME", "give a password", "clear USERNAME")
			settingsExpectAbsent(t, out, "ambientfake", "fakepass")

			// The operator asked for tokens, so the key is what they forgot
			const missingKey = "JWT key is missing"
			if tt.missingKey {
				settingsExpectContains(t, out, "\"ensure-unexpired-jwt\"", missingKey, "\"jwt-key\"")
			} else {
				settingsExpectAbsent(t, out, missingKey)
			}
		})
	}

	t.Run("next to a JWT key the server starts with JWT", func(t *testing.T) {
		s := settingsRun{
			Env:  []string{"USERNAME=ambientfake"},
			Args: []string{"--jwt-key", settingsJWTKey},
		}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
			t.Errorf("expected status 401 without a token, got %d", got.Status)
		}

		if got := s.get(t, "/hello.txt", "", "", settingsToken(t)); got.Status != http.StatusOK {
			t.Errorf("expected status 200 with a token, got %d", got.Status)
		}
	})

	t.Run("next to a JWT key from the settings file the server starts with JWT", func(t *testing.T) {
		s := settingsRun{
			Env:   []string{"USERNAME=ambientfake"},
			Files: map[string]string{file: "jwt-key: " + settingsJWTKey + "\n"},
		}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
			t.Errorf("expected status 401 without a token, got %d", got.Status)
		}
	})

	// Next to a JWT key only the system's username is left out, not one an operator gave
	own := []struct {
		name string
		run  settingsRun
	}{
		{"from the username flag", settingsRun{Args: []string{"--username", "bobfake"}}},
		{"from the HTTP_USER variable", settingsRun{Env: []string{"HTTP_USER=bobfake"}}},
		{"from the FILE_SERVER_USERNAME variable", settingsRun{Env: []string{"FILE_SERVER_USERNAME=bobfake"}}},
		{"from the settings file", settingsRun{Files: map[string]string{file: "username: bobfake\n"}}},
	}

	for _, tt := range own {
		t.Run("next to a JWT key and a username "+tt.name+" startup stops", func(t *testing.T) {
			run := tt.run
			run.Env = append([]string{"USERNAME=ambientfake", "JWT_KEY=" + settingsJWTKey}, run.Env...)

			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "a username was set without a password")
			settingsExpectAbsent(t, out, "ambientfake", "bobfake", settingsJWTKey)
		})
	}

	t.Run("next to a password and a JWT key startup stops saying what conflicts", func(t *testing.T) {
		out := settingsRun{
			Env: []string{"USERNAME=ambientfake", "HTTP_PASS=fakepass", "JWT_KEY=" + settingsJWTKey},
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "username", "password", "jwt-key")
		settingsExpectAbsent(t, out, "ambientfake", "fakepass", settingsJWTKey)
	})

	shapes := []struct {
		name string
		run  settingsRun
	}{
		{"a list", settingsRun{Files: map[string]string{file: "username: [bobfake]\n"}}},
		{"a mapping", settingsRun{Files: map[string]string{file: "username: {bobfake: true}\n"}}},
		{"a list and a password", settingsRun{Files: map[string]string{file: "username: [bobfake]\npassword: hunter2-fake\n"}}},
		{"a mapping and a password from a flag", settingsRun{
			Files: map[string]string{file: "username: {bobfake: true}\n"},
			Args:  []string{"--password", "hunter2-fake"},
		}},
		{"a list and a JWT key", settingsRun{Files: map[string]string{file: "username: [bobfake]\njwt-key: " + settingsJWTKey + "\n"}}},
	}

	for _, tt := range shapes {
		t.Run("next to a username in the settings file that is "+tt.name+" startup stops", func(t *testing.T) {
			run := tt.run
			run.Env = append([]string{"USERNAME=ambientfake"}, run.Env...)

			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, "\"username\"", "single value")
			settingsExpectAbsent(t, out, "bobfake", "hunter2-fake", settingsJWTKey)
		})
	}

	// With a password it is a login, as the README documents
	passwords := []struct {
		name string
		run  settingsRun
	}{
		{"from the password flag", settingsRun{Args: []string{"--password", "fakepass"}}},
		{"from the PASSWORD variable", settingsRun{Env: []string{"PASSWORD=fakepass"}}},
		{"from the FILE_SERVER_PASSWORD variable", settingsRun{Env: []string{"FILE_SERVER_PASSWORD=fakepass"}}},
		{"from the HTTP_PASS variable", settingsRun{Env: []string{"HTTP_PASS=fakepass"}}},
		{"from the settings file", settingsRun{Files: map[string]string{file: "password: fakepass\n"}}},
	}

	for _, tt := range passwords {
		t.Run("next to a password "+tt.name+" it is the login", func(t *testing.T) {
			run := tt.run
			run.Env = append([]string{"USERNAME=ambientfake"}, run.Env...)

			s := run.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
				t.Errorf("expected status 401 without a login, got %d", got.Status)
			}

			if got := s.get(t, "/hello.txt", "ambientfake", "fakepass", ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with the login, got %d", got.Status)
			}
		})
	}
}

// settingsListJourneys covers the extensions to download rather than display,
// written as a list in the settings file and as comma separated text anywhere.
func settingsListJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	site := map[string]string{
		"photo.jpg":  "fake photo",
		"app.min.js": "fake script",
		"notes.pdf":  "fake notes",
	}

	with := func(files map[string]string) map[string]string {
		all := map[string]string{}
		for k, v := range site {
			all[k] = v
		}

		for k, v := range files {
			all[k] = v
		}

		return all
	}

	downloads := func(t *testing.T, s *settingsServer, path string) bool {
		t.Helper()

		got := s.get(t, path, "", "", "")
		if got.Status != http.StatusOK {
			t.Fatalf("expected status 200 for %s, got %d", path, got.Status)
		}

		return strings.HasPrefix(got.Header.Get("Content-Disposition"), "attachment")
	}

	// expect checks which of the three files are offered as downloads
	expect := func(t *testing.T, s *settingsServer, jpg, js, pdf bool) {
		t.Helper()
		s.serving(t)

		for path, want := range map[string]bool{"/photo.jpg": jpg, "/app.min.js": js, "/notes.pdf": pdf} {
			if got := downloads(t, s, path); got != want {
				t.Errorf("expected %s to be a download: %v, got %v", path, want, got)
			}
		}
	}

	t.Run("a list in the settings file", func(t *testing.T) {
		s := settingsRun{Files: with(map[string]string{file: "force-download-extensions:\n  - jpg\n  - min.js\n"})}.start(t, bin)

		expect(t, s, true, true, false)
	})

	t.Run("a one line list in the settings file", func(t *testing.T) {
		s := settingsRun{Files: with(map[string]string{file: "force-download-extensions: [pdf, .jpg]\n"})}.start(t, bin)

		expect(t, s, true, false, true)
	})

	t.Run("a list holding a mapping stops startup naming the setting", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file: "force-download-extensions: [{leaky: value}]\n"}}.start(t, bin)
		out := s.refused(t)

		settingsExpectContains(t, out, file, "force-download-extensions")
		settingsExpectAbsent(t, out, "leaky")
	})

	t.Run("a list item holding a comma stays one item", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{
			file:          "force-download-extensions: [\"one,two.txt\"]\n",
			"one,two.txt": "fake notes",
			"two.txt":     "fake notes",
		}}.start(t, bin)
		s.serving(t)

		if !downloads(t, s, "/one,two.txt") {
			t.Error("expected /one,two.txt to be a download")
		}

		if downloads(t, s, "/two.txt") {
			t.Error("expected /two.txt to be displayed, not downloaded")
		}
	})

	dashed := []struct {
		name string
		args []string
	}{
		{"with a space after it", []string{"--force-download-extensions=Q1 - report.pdf,jpg"}},
		{"with a space after it, after a space", []string{"--force-download-extensions", "jpg,Q1 - report.pdf"}},
		{"typed long with a space after it", []string{"--force-download-extensions", "Q1 \u2013 report.pdf,jpg"}},
		{"at the end of an item", []string{"--force-download-extensions", "Q1 -,Q1 - report.pdf,jpg"}},
		{"inside a word", []string{"--force-download-extensions", "Q1-report.pdf,Q1 - report.pdf,jpg"}},
	}

	for _, tt := range dashed {
		t.Run("a list with a dash "+tt.name+" is accepted", func(t *testing.T) {
			s := settingsRun{Files: with(map[string]string{"Q1 - report.pdf": "fake report", "Q1 \u2013 report.pdf": "fake report"}), Args: tt.args}.start(t, bin)

			expect(t, s, true, false, false)

			if short, long := downloads(t, s, "/Q1%20-%20report.pdf"), downloads(t, s, "/Q1%20%E2%80%93%20report.pdf"); short == long {
				t.Errorf("expected only the listed report to be a download, got %v and %v", short, long)
			}
		})
	}

	empties := []struct {
		name   string
		run    settingsRun
		source string
	}{
		{"a list in the settings file", settingsRun{Files: map[string]string{file: "force-download-extensions: [jpg, \"\"]\n"}}, "the settings file"},
		{"a list of one in the settings file", settingsRun{Files: map[string]string{file: "force-download-extensions: [\"\"]\n"}}, "the settings file"},
		{"a list with nothing after the dash in the settings file", settingsRun{Files: map[string]string{
			file: "force-download-extensions:\n  - jpg\n  -\n",
		}}, "the settings file"},
		{"a list with only a space in the settings file", settingsRun{Files: map[string]string{file: "force-download-extensions: [\" \", jpg]\n"}}, "the settings file"},
		{"text in the settings file", settingsRun{Files: map[string]string{file: "force-download-extensions: jpg,,pdf\n"}}, "the settings file"},
		{"the environment", settingsRun{Env: []string{"FORCE_DOWNLOAD_EXTENSIONS=jpg,"}}, "the environment variable FORCE_DOWNLOAD_EXTENSIONS"},
		{"the environment under the longer name", settingsRun{Env: []string{"FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS=jpg, ,pdf"}}, "the environment variable FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS"},
		{"the command line", settingsRun{Args: []string{"--force-download-extensions", ",jpg"}}, "the command line"},
	}

	for _, tt := range empties {
		t.Run("an empty item in "+tt.name+" stops startup naming the setting and where it was read from", func(t *testing.T) {
			settingsExpectContains(t, tt.run.start(t, bin).refused(t), "\"force-download-extensions\"", "empty item", tt.source)
		})
	}

	t.Run("an empty list in the settings file downloads nothing", func(t *testing.T) {
		s := settingsRun{Files: with(map[string]string{file: "force-download-extensions: []\n"})}.start(t, bin)

		expect(t, s, false, false, false)
	})

	t.Run("an empty text in the command line downloads nothing", func(t *testing.T) {
		s := settingsRun{Files: with(nil), Args: []string{"--force-download-extensions", ""}}.start(t, bin)

		expect(t, s, false, false, false)
	})

	// The comma forms have always worked
	t.Run("comma separated text in the settings file", func(t *testing.T) {
		s := settingsRun{Files: with(map[string]string{file: "force-download-extensions: jpg,min.js\n"})}.start(t, bin)

		expect(t, s, true, true, false)
	})

	t.Run("comma separated text in the command line", func(t *testing.T) {
		s := settingsRun{Files: with(nil), Args: []string{"--force-download-extensions", "jpg,min.js"}}.start(t, bin)

		expect(t, s, true, true, false)
	})

	t.Run("the command line flag repeated", func(t *testing.T) {
		s := settingsRun{
			Files: with(nil),
			Args:  []string{"--force-download-extensions", "jpg", "--force-download-extensions", "min.js"},
		}.start(t, bin)

		expect(t, s, true, true, false)
	})

	t.Run("comma separated text in the environment", func(t *testing.T) {
		s := settingsRun{Files: with(nil), Env: []string{"FORCE_DOWNLOAD_EXTENSIONS=jpg,min.js"}}.start(t, bin)

		expect(t, s, true, true, false)
	})

	t.Run("comma separated text in the prefixed environment variable", func(t *testing.T) {
		s := settingsRun{Files: with(nil), Env: []string{"FILE_SERVER_FORCE_DOWNLOAD_EXTENSIONS=pdf,min.js"}}.start(t, bin)

		expect(t, s, false, true, true)
	})

	t.Run("the command line wins over a list in the settings file", func(t *testing.T) {
		s := settingsRun{
			Files: with(map[string]string{file: "force-download-extensions: [jpg]\n"}),
			Args:  []string{"--force-download-extensions", "pdf"},
		}.start(t, bin)

		expect(t, s, false, false, true)
	})
}

// settingsNameJourneys covers setting names the program does not know, values
// of the wrong shape, and numbers given where text is expected.
func settingsNameJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	unknown := []struct {
		name    string
		content string
		want    []string
		absent  []string
	}{
		{
			name:    "a misspelled setting",
			content: "pasword: hunter2-fake\n",
			want:    []string{file, "pasword", "password"},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "a setting written with underscores",
			content: "disable_markdown: true\n",
			want:    []string{file, "disable_markdown", "disable-markdown"},
		},
		{
			name:    "a setting that does not exist",
			content: "title: fine\nunheard-of: 1\n",
			want:    []string{file, "unheard-of"},
		},
		{
			name:    "several unknown settings",
			content: "first-oddity: 1\nsecond-oddity: 2\n",
			want:    []string{"first-oddity", "second-oddity"},
		},
		{
			name:    "a misspelled setting merged from a mapping",
			content: "<<: {pasword: hunter2-fake}\ntitle: fine\n",
			want:    []string{file, "pasword", "password"},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "a misspelled setting without a value",
			content: "username: bobfake\npasword:\n",
			want:    []string{file, "line 2", "\"pasword\"", "\"password\""},
			absent:  []string{"bobfake"},
		},
		{
			name:    "a setting that does not exist without a value",
			content: "title: fine\nunheard-of: ~\n",
			want:    []string{file, "unknown setting", "line 2"},
		},
		{
			name:    "a misspelled setting with an empty mapping",
			content: "pasword: {}\n",
			want:    []string{file, "line 1", "\"pasword\"", "\"password\""},
		},
		{
			name:    "a name with a dot",
			content: "title.text: fine\n",
			want:    []string{file, "line 1", "\"title.text\""},
		},
		{
			name:    "a secret setting with a dot",
			content: "title: fine\npassword.x: hunter2-fake\n",
			want:    []string{file, "unknown setting", "line 2"},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "a missing space after each colon",
			content: "{username:bobfake, password:hunter2-fake}\n",
			want:    []string{file, "line 1", "\"username\"", "\"password\"", "colon and a space"},
			absent:  []string{"bobfake", "hunter2-fake"},
		},
		{
			name:    "a missing space after one colon",
			content: "{username: bobfake,\npassword:hunter2-fake}\n",
			want:    []string{file, "line 2", "\"password\"", "colon and a space"},
			absent:  []string{"bobfake", "hunter2-fake"},
		},
		{
			name:    "a missing colon",
			content: "{username: bobfake, password, correct-fake}\n",
			want:    []string{file, "unknown setting", "line 1"},
			absent:  []string{"bobfake", "correct-fake"},
		},
		{
			name:    "an equals sign instead of a colon",
			content: "title: fine\npassword=hunter2-fake:\n",
			want:    []string{file, "line 2", "\"password\"", "colon and a space"},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "a setting that has digits written with an underscore",
			content: "custom_404: missing-fake.html\n",
			want:    []string{file, "line 1", "\"custom_404\"", "\"custom-404\""},
		},
		{
			name:    "a misspelled setting that has digits",
			content: "custom-404-cod: 410\n",
			want:    []string{file, "line 1", "\"custom-404-cod\"", "\"custom-404-code\""},
		},
		{
			name:    "an unknown name holding digits",
			content: "title: fine\nhunter2-fake: x\n",
			want:    []string{file, "unknown setting", "line 2"},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "digits run into the name of a secret setting",
			content: "title: fine\njwt-key12345: x\n",
			want:    []string{file, "unknown setting", "line 2"},
			absent:  []string{"12345"},
		},
		{
			name:    "a misspelled setting merged from an anchored mapping",
			content: "base: &base {pasword: hunter2-fake}\n<<: *base\n",
			want:    []string{file, "\"pasword\"", "\"password\""},
			absent:  []string{"hunter2-fake"},
		},
		{
			name:    "an equals sign after a name that is not a setting",
			content: "apikey=hunter-fake: x\n",
			want:    []string{file, "unknown setting", "line 1"},
			absent:  []string{"hunter-fake"},
		},
		{
			name:    "a short value run into the name of a secret setting",
			content: "title: fine\npasswordqz: x\n",
			want:    []string{file, "unknown setting", "line 2"},
			absent:  []string{"passwordqz"},
		},
		{
			name:    "a value run into a short word for the password",
			content: "title: fine\npasshunterfake: x\n",
			want:    []string{file, "unknown setting", "line 2", "not shown"},
			absent:  []string{"hunterfake"},
		},
		{
			name:    "a value run into a short word for the JWT key",
			content: "title: fine\nJWThunterfake: x\n",
			want:    []string{file, "unknown setting", "line 2", "not shown"},
			absent:  []string{"hunterfake"},
		},
		{
			name:    "a value run into the name of a secret setting",
			content: "title: fine\npasswordhunter-fake: x\n",
			want:    []string{file, "unknown setting", "line 2"},
			absent:  []string{"hunter-fake"},
		},
	}

	for _, tt := range unknown {
		t.Run(tt.name+" in the settings file stops startup naming it", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.want...)
			settingsExpectAbsent(t, out, tt.absent...)
		})
	}

	// Names are read whatever their capitals, so only one of these would be used
	repeated := []struct {
		name    string
		content string
		want    []string
	}{
		{
			name:    "in different capitals",
			content: "username: bobfake\nPassword: first-fake\npassword: second-fake\n",
			want:    []string{"\"password\"", "line 3"},
		},
		{
			name:    "in capitals in a merged mapping",
			content: "<<: {Username: other-fake}\nusername: bobfake\npassword: first-fake\n",
			want:    []string{"\"username\"", "line 2"},
		},
		{
			name:    "in different capitals without a value",
			content: "username: bobfake\npassword: first-fake\nJWT-Key:\njwt-key: ~\n",
			want:    []string{"\"jwt-key\"", "line 4"},
		},
	}

	for _, tt := range repeated {
		t.Run("a setting written twice "+tt.name+" stops startup naming it", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, "different capitals")
			settingsExpectContains(t, out, tt.want...)
			settingsExpectAbsent(t, out, "bobfake", "first-fake", "second-fake", "other-fake")
		})
	}

	guesses := []struct {
		name string
		want string
	}{
		{"pasword", "password"},
		{"passwd", "password"},
		{"usrname", "username"},
		{"jwt_key", "jwt-key"},
		{"jwtkey", "jwt-key"},
		{"tile", "title"},
		{"table", ""},
		{"disable-markdwon", "disable-markdown"},
		{"pass", ""},
		{"host", ""},
		{"user", ""},
		{"key", ""},
		{"core", ""},
	}

	for _, tt := range guesses {
		t.Run("the unknown setting "+tt.name+" only gets a suggestion close to it", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.name + ": fake\n"}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.name)

			if tt.want == "" {
				settingsExpectAbsent(t, out, "did you mean")
				return
			}

			settingsExpectContains(t, out, "did you mean \""+tt.want+"\"")
		})
	}

	shapes := []struct {
		name    string
		content string
		setting string
		absent  []string
	}{
		{"a list for the JWT key", "jwt-key: [leaky-key-one, leaky-key-two]\n", "jwt-key", []string{"leaky-key"}},
		{"a list for the password", "username: bob\npassword: [leaky-pass-one]\n", "password", []string{"leaky-pass"}},
		{"a mapping for the username", "username: {leaky: name}\n", "username", []string{"leaky"}},
		{"a list for the port", "port: [1, 2]\n", "port", nil},
		{"a mapping for the title", "title: {a: b}\n", "title", nil},
		{"a quoted status code", "custom-404-code: '404'\n", "custom-404-code", nil},
		{"a list for a true or false setting", "cors: [true]\n", "cors", nil},
	}

	for _, tt := range shapes {
		t.Run(tt.name+" stops startup naming the setting", func(t *testing.T) {
			run := settingsRun{Files: map[string]string{file: tt.content}}
			if tt.setting == "port" {
				run.NoPortFlag = true
			}

			out := run.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.setting)
			settingsExpectAbsent(t, out, tt.absent...)
		})
	}

	// Numbers have always worked wherever text is expected
	t.Run("a number as the password still logs in", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file: "username: bobfake\npassword: 12345\n"}}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/hello.txt", "bobfake", "12345", ""); got.Status != http.StatusOK {
			t.Errorf("expected status 200 with the right password, got %d", got.Status)
		}

		if got := s.get(t, "/hello.txt", "bobfake", "wrong", ""); got.Status != http.StatusUnauthorized {
			t.Errorf("expected status 401 with a wrong password, got %d", got.Status)
		}
	})

	t.Run("a number as the title still shows", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file: "title: 2024\n"}}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/", "", "", ""); !strings.Contains(got.Body, "<title>2024</title>") {
			t.Errorf("expected the title 2024 in the page, got:\n%s", got.Body)
		}
	})
}

// settingsValueJourneys covers values from the environment and the settings
// file that cannot be used, and the words accepted for true and false.
func settingsValueJourneys(t *testing.T, bin string) {
	const file = ".http-server.yaml"

	refusals := []struct {
		name   string
		run    settingsRun
		want   []string
		absent []string
	}{
		{
			name: "a port that is a service address in the environment",
			run:  settingsRun{Env: []string{"FILE_SERVER_PORT=tcp://10.0.0.1:80"}, NoPortFlag: true},
			want: []string{"\"port\"", "FILE_SERVER_PORT", "whole number"},
		},
		{
			name: "a status code that is not a number in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404_CODE=abc"}},
			want: []string{"\"custom-404-code\"", "CUSTOM_404_CODE", "whole number"},
		},
		{
			name: "a true or false setting that is neither in the environment",
			run:  settingsRun{Env: []string{"GZIP=sometimes"}},
			want: []string{"\"gzip\"", "GZIP", "true or false"},
		},
		{
			name: "a port that is not a number in the settings file",
			run:  settingsRun{Files: map[string]string{file: "port: eighty\n"}, NoPortFlag: true},
			want: []string{file, "\"port\"", "whole number"},
		},
		{
			name: "a true or false setting that is neither in the settings file",
			run:  settingsRun{Files: map[string]string{file: "cors: perhaps\n"}},
			want: []string{file, "\"cors\"", "true or false"},
		},
		{
			name: "a port that is too large in the settings file",
			run:  settingsRun{Files: map[string]string{file: "port: 70000\n"}, NoPortFlag: true},
			want: []string{file, "\"port\"", "at most 65535"},
		},
		{
			name: "a status code that does not exist in the command line",
			run:  settingsRun{Args: []string{"--custom-404", "hello.txt", "--custom-404-code", "40414041"}},
			want: []string{"\"custom-404-code\"", "the command line", "HTTP status code"},
		},
		{
			name: "a status code that does not exist in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404=hello.txt", "CUSTOM_404_CODE=-40414041"}},
			want: []string{"\"custom-404-code\"", "variable CUSTOM_404_CODE", "HTTP status code"},
		},
		{
			name: "a status code that does not exist in the settings file",
			run:  settingsRun{Files: map[string]string{file: "custom-404: hello.txt\ncustom-404-code: 40414041\n"}},
			want: []string{file, "\"custom-404-code\"", "HTTP status code"},
		},
		{
			name: "a custom 404 page that does not exist in the command line",
			run:  settingsRun{Args: []string{"--custom-404", "nope-fake.html"}},
			want: []string{"\"custom-404\"", "the command line", "\"nope-fake.html\"", "does not exist"},
		},
		{
			name: "a custom 404 page that does not exist in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404=nope-fake.html"}},
			want: []string{"\"custom-404\"", "variable CUSTOM_404", "\"nope-fake.html\"", "does not exist"},
		},
		{
			name: "a custom 404 page that does not exist in the settings file",
			run:  settingsRun{Files: map[string]string{file: "custom-404: nope-fake.html\n"}},
			want: []string{"\"custom-404\"", file, "\"nope-fake.html\"", "does not exist"},
		},
		{
			name: "a custom 404 page that does not exist and may hold a secret in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404=key=hunter2-fake"}},
			want: []string{"\"custom-404\"", "variable CUSTOM_404", "not shown", "does not exist"},
		},
		{
			name: "a custom 404 page with a hidden name in the settings file",
			run:  settingsRun{Files: map[string]string{file: "custom-404: .http-server-404.html\n", ".http-server-404.html": "fake page"}},
			want: []string{"\"custom-404\"", file, "hidden from visitors"},
		},
		{
			name: "a custom 404 page inside a file in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404=hello.txt/404-fake.html"}},
			want: []string{"\"custom-404\"", "variable CUSTOM_404", "\"hello.txt/404-fake.html\"", "not a directory"},
		},
		{
			name: "a status code without a custom 404 page in the command line",
			run:  settingsRun{Args: []string{"--custom-404-code", "410"}},
			want: []string{"\"custom-404-code\"", "the command line", "not shown", "\"custom-404\""},
		},
		{
			name: "a status code without a custom 404 page in the environment",
			run:  settingsRun{Env: []string{"CUSTOM_404_CODE=410"}},
			want: []string{"\"custom-404-code\"", "variable CUSTOM_404_CODE", "not shown", "\"custom-404\""},
		},
		{
			name: "a status code without a custom 404 page in the settings file",
			run:  settingsRun{Files: map[string]string{file: "custom-404-code: 410\n"}},
			want: []string{"\"custom-404-code\"", file, "not shown", "\"custom-404\""},
		},
		{
			name: "a stylesheet outside the served folder, both in the environment",
			run: settingsRun{
				Files: map[string]string{"site-fake/": "", "theme-fake.css": "body {}"},
				Env:   []string{"FILE_SERVER_PATH=site-fake", "CUSTOM_CSS_FILE=theme-fake.css"},
			},
			want: []string{"\"custom-css-file\"", "variable CUSTOM_CSS_FILE", "outside the server's path", "variable FILE_SERVER_PATH"},
		},
		{
			name: "a stylesheet in the settings file outside a served folder that may hold a secret in the environment",
			run: settingsRun{
				Files: map[string]string{"jwt=hunter2-fake/": "", "theme-fake.css": "body {}", file: "custom-css-file: theme-fake.css\n"},
				Env:   []string{"FILE_SERVER_PATH=jwt=hunter2-fake"},
			},
			want: []string{"\"custom-css-file\"", file, "outside the server's path", "\"path\"", "not shown", "variable FILE_SERVER_PATH"},
		},
		{
			name: "a stylesheet that visitors can't get in the environment, in a served folder in the settings file",
			run: settingsRun{
				Files: map[string]string{"site-fake/.http-server.css": "body {}", file: "path: site-fake\n"},
				Env:   []string{"CUSTOM_CSS_FILE=site-fake/.http-server.css"},
			},
			want: []string{"\"custom-css-file\"", "variable CUSTOM_CSS_FILE", "can't be served to visitors", "\"path\"", file},
		},
		{
			name:   "a stylesheet in the command line outside the served folder that nothing sets",
			run:    settingsRun{Args: []string{"--custom-css-file", "../theme-fake.css"}},
			want:   []string{"\"custom-css-file\"", "the command line", "outside the server's path"},
			absent: []string{"\"path\" setting was read from"},
		},
	}

	for _, tt := range refusals {
		t.Run(tt.name+" stops startup naming the setting", func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, tt.want...)
			settingsExpectAbsent(t, out, "tcp://", "abc", "sometimes", "eighty", "perhaps", "70000", "40414041", "hunter")
			settingsExpectAbsent(t, out, tt.absent...)
		})
	}

	// Sizes are counted in bytes, and only so many fit
	for _, size := range []string{"8589934592G", "9000000000G", "9223372036854775807K", "9223372036854775808"} {
		t.Run("the size "+size+" that does not fit stops startup", func(t *testing.T) {
			out := settingsRun{Args: []string{"--etag-max-size", size}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "too large", "8589934591G")
		})
	}

	for _, size := range []string{"8589934591G", "9223372036854775807"} {
		t.Run("the largest size "+size+" starts the server", func(t *testing.T) {
			s := settingsRun{Args: []string{"--etag-max-size", size}}.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Header.Get("Etag") == "" {
				t.Error("expected an ETag for a file smaller than the limit")
			}
		})
	}

	for _, page := range []string{".http-server-404.html", ".HTTP-Server.html", "_redirects"} {
		t.Run("the custom 404 page "+page+" that visitors can't see stops startup saying which names those are", func(t *testing.T) {
			out := settingsRun{
				Files: map[string]string{"site-fake/": "", page: "fake page"},
				Args:  []string{"--path", "site-fake", "--custom-404", page},
			}.start(t, bin).refused(t)

			settingsExpectContains(t, out, "cannot be used", "hidden from visitors", "start with \".http-server\"", "\"_redirections\"", "\"_redirects\"")
		})
	}

	t.Run("a custom 404 page that links to the settings file in use stops startup saying so", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{file: "title: fake\n"},
			Args:  []string{"--custom-404", "404-fake.html"},
			Setup: settingsLink(file, "404-fake.html"),
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, "\"404-fake.html\"", "it is the settings file")
		settingsExpectAbsent(t, out, "another name")
	})

	// The time claims are only checked when the setting is on, and the
	// token used here has none.
	words := []struct {
		value   string
		enforce bool
	}{
		{"true", true}, {"True", true}, {"TRUE", true}, {"1", true}, {"t", true},
		{"false", false}, {"False", false}, {"FALSE", false}, {"0", false}, {"f", false},
		{"", false}, {"\"\"", false},
	}

	check := func(t *testing.T, s *settingsServer, enforce bool) {
		t.Helper()
		s.serving(t)

		want := http.StatusOK
		if enforce {
			want = http.StatusUnauthorized
		}

		if got := s.get(t, "/hello.txt", "", "", settingsToken(t)); got.Status != want {
			t.Errorf("expected status %d for a token without expiry, got %d", want, got.Status)
		}
	}

	for _, tt := range words {
		switch tt.value {
		case "1", "0", "t", "f":
			// These are flag and environment spellings only.
		default:
			t.Run("the word "+tt.value+" in the settings file is understood", func(t *testing.T) {
				s := settingsRun{
					Files: map[string]string{file: "ensure-unexpired-jwt: " + tt.value + "\n"},
					Args:  []string{"--jwt-key", settingsJWTKey},
				}.start(t, bin)

				check(t, s, tt.enforce)
			})
		}

		t.Run("the word "+tt.value+" in the environment is understood", func(t *testing.T) {
			s := settingsRun{
				Env:  []string{"ENSURE_UNEXPIRED_JWT=" + strings.Trim(tt.value, "\"")},
				Args: []string{"--jwt-key", settingsJWTKey},
			}.start(t, bin)

			check(t, s, tt.enforce)
		})
	}

	for _, word := range []string{"yes", "YES", "Yes", "no", "NO", "No", "on", "ON", "On", "off", "OFF", "Off", "y", "n"} {
		t.Run("the word "+word+" for a true or false setting stops startup", func(t *testing.T) {
			runs := []settingsRun{
				{Files: map[string]string{file: "gzip: " + word + "\n"}},
				{Env: []string{"GZIP=" + word}},
				{Args: []string{"--gzip=" + word}},
			}
			for _, run := range runs {
				settingsExpectContains(t, run.start(t, bin).refused(t), "gzip", "must be true or false")
			}
		})
	}

	for _, word := range []string{"1", "0", "t", "f", "'true'", "!!str false"} {
		t.Run("YAML boolean rejects "+word, func(t *testing.T) {
			run := settingsRun{Files: map[string]string{file: "gzip: " + word + "\n"}}
			settingsExpectContains(t, run.start(t, bin).refused(t), "gzip", "must be true or false")
		})
	}

	for value, want := range map[string]string{"yes": "yes", "010": "10", "0o10": "8", "'010'": "010", "2026-01-02": "2026-01-02", "0b101": "0b101"} {
		t.Run("YAML 1.2 title "+value, func(t *testing.T) {
			s := settingsRun{Files: map[string]string{file: "%YAML 1.2\n---\ntitle: " + value + "\n"}}.start(t, bin)
			s.serving(t)
			if got := s.get(t, "/", "", "", ""); !strings.Contains(got.Body, "<title>"+want+"</title>") {
				t.Errorf("expected title %q, got %s", want, got.Body)
			}
		})
	}
}

// settingsLink returns a setup step that creates a link called name in the
// working directory.
func settingsLink(target, name string) func(t *testing.T, dir string) {
	return func(t *testing.T, dir string) {
		t.Helper()

		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skipf("unable to create a link: %v", err)
		}
	}
}

// settingsUTF16 encodes text as UTF-16 in the given byte order, after the mark
// that tells a reader which order it is.
func settingsUTF16(order binary.AppendByteOrder, text string) string {
	encoded := order.AppendUint16(nil, 0xFEFF)
	for _, unit := range utf16.Encode([]rune(text)) {
		encoded = order.AppendUint16(encoded, unit)
	}

	return string(encoded)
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
			name:    "text instead of settings",
			content: "password hunter2-fake\n",
			line:    "reported line 1",
		},
		{
			name:    "a list instead of settings",
			content: "- hunter2-fake\n- bobfake\n",
			line:    "reported line 1",
		},
		{
			name:    "a list item on the third line, after the settings",
			content: "title: fake\ncors: true\n- hunter2-fake\n",
			line:    "reported line 3",
		},
		{
			name:    "a list left open on the second line",
			content: "title: fake\nforce-download-extensions: [hunter2-fake\ncors: true\n",
			line:    "reported line 3",
		},
		{
			name:    "a quote left open on the first line",
			content: "title: \"fake\ncors: true\ngzip: true\nport: 5000\n",
			line:    "reported line 2",
		},
	}

	for _, tt := range broken {
		t.Run("a file with "+tt.name+" stops startup naming the file and line", func(t *testing.T) {
			s := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin)
			out := s.refused(t)

			settingsExpectContains(t, out, file, tt.line)
			settingsExpectAbsent(t, out, "hunter2-fake", "bobfake", "again-fake", "passwor...", "near line", "after it")
		})
	}

	// Mistakes the parser describes with text from the file
	explained := []struct {
		name    string
		content string
		want    []string
	}{
		{
			"a setting written twice", "username: bobfake\npassword: hunter2-fake\npassword: again-fake\n",
			[]string{"written more than once", "line 3"},
		},
		{
			"an unknown name written twice", "title: fake\nhunter2-fake: 1\nhunter2-fake: 2\n",
			[]string{"written more than once", "line 3"},
		},
		{
			"an alias that is not defined", "username: bobfake\npassword: *hunter2-fake\n",
			[]string{"YAML alias", "not defined", "quotes"},
		},
		{
			"a setting written twice in a merged mapping", "title: fake\n<<: {password: hunter2-fake, password: again-fake}\n",
			[]string{"a setting is written more than once", "line 2"},
		},
		{
			"a setting written twice after a value that repeats a name", "title: {a: 1, a: 2}\npassword: hunter2-fake\npassword: again-fake\n",
			[]string{"a setting is written more than once", "line 3"},
		},
	}

	for _, tt := range explained {
		t.Run("a file with "+tt.name+" stops startup saying so without quoting it", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, append([]string{file}, tt.want...)...)
			settingsExpectAbsent(t, out, "hunter2-fake", "bobfake", "again-fake", "may not be the line")
		})
	}

	// The names inside a value are not settings, even when they are spelled like one
	inside := []struct {
		name    string
		content string
		line    string
	}{
		{"on one line", "title: {hunter2-fake: 1, hunter2-fake: 2}\n", "line 1"},
		{"on several lines", "cors: true\ntitle:\n  hunter2-fake: 1\n  hunter2-fake: 2\n", "line 4"},
		{"that is also the name of the setting", "title: {title: hunter2-fake, title: again-fake}\n", "line 1"},
		{"inside a list", "force-download-extensions: [{hunter2-fake: 1, hunter2-fake: 2}]\n", "line 1"},
	}

	for _, tt := range inside {
		t.Run("a file with a value that repeats a name "+tt.name+" stops startup without calling it a setting", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.line, "not a mapping")
			settingsExpectAbsent(t, out, "setting is written more than once", "hunter2-fake", "again-fake")
		})
	}

	documents := []struct {
		name    string
		content string
	}{
		{"text after the end of the document", "username: bobfake\npassword: hunter2-fake\n...\nstray-fake text\n"},
		{"the login in the second document", "title: fake\n---\nusername: bobfake\npassword: hunter2-fake\n"},
		{"an empty first document", "---\n---\njwt-key: " + settingsJWTKey + "\n"},
		{"a third document after an empty one", "title: fake\n---\n---\njwt-key: " + settingsJWTKey + "\n"},
		{"plain text in the second document", "title: fake\n---\nhunter2-fake\n"},
		{"a list in the second document", "title: fake\n---\n- hunter2-fake\n- bobfake\n"},
	}

	for _, tt := range documents {
		t.Run("a file with "+tt.name+" stops startup", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, "more than one YAML document")
			settingsExpectAbsent(t, out, "bobfake", "hunter2-fake", settingsJWTKey)
		})
	}

	// Text after the document that is not another document is a mistake of its own
	trailing := []struct {
		name    string
		content string
		want    string
	}{
		{"a JWT key under lines that end in a next line character", "cors: true\u0085title: My site\u0085  jwt-key my-secret-fake\u0085", "invalid YAML"},
		{"a JWT key under lines that end in a line separator", "cors: true\u2028title: My site\u2028  jwt-key my-secret-fake\u2028", "invalid YAML"},
		{"a JWT key under lines that end in a paragraph separator", "cors: true\u2029title: My site\u2029  jwt-key my-secret-fake\u2029", "invalid YAML"},
		{"a JWT key after a byte order mark", "title: My site\n  \ufeffjwt-key my-secret-fake\n", "invalid YAML"},
		{"a closing brace too many", "{username: bobfake, password: hunter2-fake}}\n", "invalid YAML"},
		{"a second document that is not valid", "title: fake\n---\npassword: [hunter2-fake\n", "invalid YAML: the parser reported line 4"},
	}

	for _, tt := range trailing {
		t.Run("a file with "+tt.name+" stops startup as a file that cannot be parsed", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.want)
			settingsExpectAbsent(t, out, "more than one", "bobfake", "hunter2-fake", "stray-fake")
		})
	}

	// A setting that lost its colon is not a setting: YAML reads its line as more text
	// of the unquoted value above, and the secret on it would show wherever that value does
	joined := []struct {
		name    string
		content string
		line    string
		setting string
	}{
		{"a JWT key under a title", "title: My site\n  jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key with an equals sign", "title: My site\n  jwt-key=my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after a tab", "title: My site\n  jwt-key\tmy-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key in capitals with an underscore", "title: My site\n  JWT_Key my-secret-fake\n", "line 2", "jwt-key"},
		{"a password alone on its line", "title: My site\n  password\n", "line 2", "password"},
		{"a JWT key on the third line of a value", "title: My site\n  is here\n  jwt-key my-secret-fake\n", "line 3", "jwt-key"},
		{"a JWT key after an empty line", "title: My site\n\n  jwt-key my-secret-fake\n", "line 3", "jwt-key"},
		{"a JWT key under a value on a line of its own", "title:\n  My site\n  jwt-key my-secret-fake\n", "line 3", "jwt-key"},
		{"a JWT key under a value with a tag", "title: !!str My site\n  jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key under a value that comes after a tag and a comment", "title: !!str\n  # a note\n  My site\n  jwt-key my-secret-fake\n", "line 4", "jwt-key"},
		{"a JWT key under a value that comes after an anchor and a comment", "title: &name\n  # a note\n  My site\n  jwt-key my-secret-fake\n", "line 4", "jwt-key"},
		{"a JWT key between two settings", "cors: true\ntitle: My site\n  jwt-key my-secret-fake\ngzip: true\n", "line 3", "jwt-key"},
		{"a JWT key under an item of a list", "force-download-extensions:\n  - jpg\n    jwt-key my-secret-fake\n  - png\n", "line 3", "jwt-key"},
		{"a JWT key inside a list in brackets", "force-download-extensions: [jpg\n  jwt-key my-secret-fake, png]\n", "line 2", "jwt-key"},
		{"a JWT key under a nested value", "title:\n  name: My site\n    jwt-key my-secret-fake\n", "line 3", "jwt-key"},
		{"a JWT key before the mark that ends the document", "title: My site\n  jwt-key my-secret-fake\n...\n", "line 2", "jwt-key"},
		{"a JWT key before the mark of an empty document", "title: My site\n  jwt-key my-secret-fake\n---\n", "line 2", "jwt-key"},
		{"a JWT key in a file with Windows line ends", "title: My site\r\n  jwt-key my-secret-fake\r\ncors: true\r\n", "line 2", "jwt-key"},
		{"a password alone on its line in a file with Windows line ends", "cors: true\r\ntitle: My site\r\n  password\r\n", "line 3", "password"},
		{"a JWT key under lines that end in a carriage return", "cors: true\rtitle: My site\r  jwt-key my-secret-fake\r", "line 3", "jwt-key"},
		{"a JWT key under UTF-8 text that begins with a byte order mark", "\ufeffcors: true\ntitle: My site\n  jwt-key my-secret-fake\n", "line 3", "jwt-key"},
		{"a JWT key in a UTF-16 file, low byte first", settingsUTF16(binary.LittleEndian, "cors: true\ntitle: My site\n  jwt-key my-secret-fake\n"), "line 3", "jwt-key"},
		{"a JWT key in a UTF-16 file, high byte first", settingsUTF16(binary.BigEndian, "cors: true\ntitle: My site\n  jwt-key my-secret-fake\n"), "line 3", "jwt-key"},
		{"a JWT key in a UTF-16 file, low byte first, with Windows line ends", settingsUTF16(binary.LittleEndian, "cors: true\r\ntitle: My site\r\n  jwt-key my-secret-fake\r\n"), "line 3", "jwt-key"},
		{"a JWT key in a UTF-16 file, high byte first, with Windows line ends", settingsUTF16(binary.BigEndian, "cors: true\r\ntitle: My site\r\n  jwt-key my-secret-fake\r\n"), "line 3", "jwt-key"},
		{"a JWT key after a non-breaking space", "title: My site\n  \u00a0jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after an ideographic space", "title: My site\n  \u3000jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after a zero width space", "title: My site\n  \u200bjwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after a soft hyphen", "title: My site\n  \u00adjwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after a blank Hangul letter", "title: My site\n  \u3164jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key after a blank Braille pattern", "title: My site\n  \u2800jwt-key my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key with a non-breaking space right after it", "title: My site\n  jwt-key\u00a0my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key with a zero width space right after it", "title: My site\n  jwt-key\u200bmy-secret-fake\n", "line 2", "jwt-key"},
		{"a password alone on its line between non-breaking spaces", "title: My site\n \u00a0 \u00a0password\u00a0\n", "line 2", "password"},
	}

	for _, tt := range joined {
		t.Run("a file with "+tt.name+" without its colon stops startup naming the line and the setting", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.line, "\""+tt.setting+"\"", "add the colon", "in quotes")
			settingsExpectAbsent(t, out, "my-secret-fake", "My site", "is here", "jpg", "JWT_Key")
		})
	}

	// YAML only ends a name at a colon that has a space after it, so a line with the colon
	// and no space is more text of the value above too
	unspaced := []struct {
		name    string
		content string
		line    string
		setting string
	}{
		{"a JWT key under a title", "title: My site\n  jwt-key:my-secret-fake\n", "line 2", "jwt-key"},
		{"a JWT key in capitals with an underscore", "title: My site\n  JWT_Key:my-secret-fake\n", "line 2", "jwt-key"},
		{"a password on the third line of a value", "cors: true\ntitle: My site\n  is here\n  password:my-secret-fake\n", "line 4", "password"},
		{"a JWT key under an item of a list", "force-download-extensions:\n  - jpg\n    jwt-key:my-secret-fake\n  - png\n", "line 3", "jwt-key"},
		{"a JWT key in a UTF-16 file", settingsUTF16(binary.LittleEndian, "title: My site\r\n  jwt-key:my-secret-fake\r\n"), "line 2", "jwt-key"},
		{"a JWT key after a non-breaking space", "title: My site\n  \u00a0jwt-key:my-secret-fake\n", "line 2", "jwt-key"},
	}

	for _, tt := range unspaced {
		t.Run("a file with "+tt.name+" with no space after its colon stops startup naming the line and the setting", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.line, "\""+tt.setting+"\"", "add the space", "in quotes")
			settingsExpectAbsent(t, out, "my-secret-fake", "My site", "is here", "jpg", "JWT_Key", "without a colon", "add the colon")
		})
	}

	// Under a setting with nothing after its colon, such a line is where the value of that
	// setting begins: there is no value above the line for it to join
	alone := []struct {
		name    string
		content string
		line    string
		setting string
		advice  string
	}{
		{"a JWT key without its colon", "title:\n  jwt-key my-secret-fake\n", "line 2", "jwt-key", "add the colon"},
		{"a JWT key with no space after its colon", "title:\n  jwt-key:my-secret-fake\n", "line 2", "jwt-key", "add the space"},
		{"a password alone on its line", "cors: true\ntitle:\n  password\n", "line 3", "password", "add the colon"},
		{"a JWT key without its colon and more lines after it", "title:\n  jwt-key my-secret-fake\n  and more\ncors: true\n", "line 2", "jwt-key", "add the colon"},
		{"a JWT key without its colon after a tag", "title: !!str\n  jwt-key my-secret-fake\n", "line 2", "jwt-key", "add the colon"},
		{"a JWT key with no space after its colon after a tag", "title: !!str\n  jwt-key:my-secret-fake\n", "line 2", "jwt-key", "add the space"},
		{"a JWT key without its colon after an anchor", "title: &name\n  jwt-key my-secret-fake\n", "line 2", "jwt-key", "add the colon"},
		{"a JWT key with no space after its colon after an anchor", "title: &name\n  jwt-key:my-secret-fake\n", "line 2", "jwt-key", "add the space"},
		{"a JWT key without its colon after a tag and a comment", "title: !!str\n  # a note\n  jwt-key my-secret-fake\n", "line 3", "jwt-key", "add the colon"},
		{"a JWT key without its colon in a UTF-16 file", settingsUTF16(binary.BigEndian, "title:\r\n  jwt-key my-secret-fake\r\n"), "line 2", "jwt-key", "add the colon"},
		{"a JWT key without its colon after a non-breaking space", "title:\n  \u00a0jwt-key my-secret-fake\n", "line 2", "jwt-key", "add the colon"},
	}

	for _, tt := range alone {
		t.Run("a file with "+tt.name+", under a setting with nothing after its colon, stops startup naming the line and the setting", func(t *testing.T) {
			out := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin).refused(t)

			settingsExpectContains(t, out, file, tt.line, "\""+tt.setting+"\"", tt.advice, "in quotes")
			settingsExpectAbsent(t, out, "my-secret-fake", "and more", "value above it")
		})
	}

	// Text that is not an unquoted value joined to a setting stays what it was
	wrapped := []struct {
		name    string
		content string
		title   string
	}{
		{"a value in double quotes over two lines", "title: \"My site\n  password is not asked\"\n", "My site password is not asked"},
		{"a value in single quotes over two lines", "title: 'My site\n  path of the fake'\n", "My site path of the fake"},
		{"a value in a | block", "title: |-\n  My site\n  password is not asked\n", "My site\npassword is not asked"},
		{"a value in a > block", "title: >-\n  My site\n  password is not asked\n", "My site password is not asked"},
		{"an unquoted value whose next line begins with another word", "title: My site\n  has no password\n", "My site has no password"},
		{"an unquoted value whose next line begins with a longer word", "title: My site\n  passwords are not asked\n", "My site passwords are not asked"},
		{"an unquoted value whose next line begins with a non-breaking space and another word", "title: My site\n  \u00a0has no password\n", "My site \u00a0has no password"},
		{"an unquoted value whose next line begins with a non-breaking space and a longer word", "title: My site\n  \u00a0passwords are not asked\n", "My site \u00a0passwords are not asked"},
		{"an unquoted value over two lines with Windows line ends", "title: My site\r\n  has no password\r\ncors: true\r\n", "My site has no password"},
		{"a comment that begins with the name of a setting", "title: My site\n# password is set elsewhere\ncors: true\n", "My site"},
		{"a list in brackets with an item named like a setting on its own line", "title: My site\nforce-download-extensions: [jpg,\n  path]\n", "My site"},
		{"a list with an item named like a setting", "title: My site\nforce-download-extensions:\n  - jpg\n  - path\n", "My site"},
		{"a comment that begins with the name of a setting after the document", "title: My site\n...\n# password is set elsewhere\n", "My site"},
		{"a setting with a space before its colon", "title: My site\npath : .\n", "My site"},
		{"an unquoted value whose next lines are a web address and a Windows path", "title: My site\n  http://example.com/fake\n  C:\\site\\fake\n", "My site http://example.com/fake C:\\site\\fake"},
		{"a web address on the line after its setting", "title:\n  http://example.com/fake\n", "http://example.com/fake"},
		{"a value on the line after its setting", "title:\n  My site\ncors: true\n", "My site"},
		{"a value in quotes on the line after its setting that begins with the name of a setting", "title:\n  \"password is not asked\"\n", "password is not asked"},
		{"a value in double quotes whose next line has the name of a setting and a colon", "title: \"My site\n  password:none\"\n", "My site password:none"},
		{"a value in a | block whose next line has the name of a setting and a colon", "title: |-\n  My site\n  password:none\n", "My site\npassword:none"},
		{"a value with a tag that comes after a comment", "title: !!str\n  # a note\n  My site\n", "My site"},
		{"a list with an item named like a setting on a line of its own", "title: My site\nforce-download-extensions:\n  -\n    path\n  - jpg\n", "My site"},
		{"settings merged from a mapping written over several lines", "<<:\n  title: My site\n  cors: true\n", "My site"},
		{"a UTF-16 file, low byte first, with a value over two lines", settingsUTF16(binary.LittleEndian, "title: My site\r\n  has no password\r\npath : .\r\n"), "My site has no password"},
		{"a UTF-16 file, high byte first, with a value over two lines", settingsUTF16(binary.BigEndian, "title: My site\n  has no password\npath : .\n"), "My site has no password"},
	}

	for _, tt := range wrapped {
		t.Run("a file with "+tt.name+" starts the server", func(t *testing.T) {
			s := settingsRun{Files: map[string]string{file: tt.content}}.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/", "", "", ""); !strings.Contains(got.Body, "<title>"+tt.title+"</title>") {
				t.Errorf("expected the title %q in the page, got:\n%s", tt.title, got.Body)
			}
		})
	}

	for _, name := range []string{
		".http-server", ".http-server.yml", ".http-server.json", ".http-server.toml", ".http-server.ini",
		".http-server.env", ".http-server.dotenv", ".http-server.hcl", ".http-server.tfvars",
		".http-server.properties", ".http-server.props", ".http-server.prop",
	} {
		t.Run("the settings are also read from "+name, func(t *testing.T) {
			s := settingsRun{Files: map[string]string{name: "username: bobfake\npassword: hunter2-fake\n"}}.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
				t.Errorf("expected status 401 without a login, got %d", got.Status)
			}

			if got := s.get(t, "/hello.txt", "bobfake", "hunter2-fake", ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with the login, got %d", got.Status)
			}
		})
	}

	// With several of them in the folder, the one loaded is the first in this order
	names := []string{
		".http-server.json", ".http-server.toml", ".http-server.yaml", ".http-server.yml",
		".http-server.properties", ".http-server.props", ".http-server.prop", ".http-server.hcl",
		".http-server.tfvars", ".http-server.dotenv", ".http-server.env", ".http-server.ini", ".http-server",
	}

	for i, name := range names[:len(names)-1] {
		t.Run(name+" is loaded ahead of the names after it", func(t *testing.T) {
			files := map[string]string{}
			for _, later := range names[i:] {
				files[later] = "title: from " + later + "\n"
			}

			s := settingsRun{Files: files}.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/", "", "", ""); !strings.Contains(got.Body, "<title>from "+name+"</title>") {
				t.Errorf("expected the title from %s in the page, got:\n%s", name, got.Body)
			}
		})
	}

	t.Run("a directory in place of the file stops startup", func(t *testing.T) {
		s := settingsRun{Files: map[string]string{file + "/": ""}}.start(t, bin)

		settingsExpectContains(t, s.refused(t), file)
	})

	folders := []struct {
		name  string
		files map[string]string
		setup func(t *testing.T, dir string)
	}{
		{"a folder", map[string]string{".http-server/notes.txt": "fake notes"}, nil},
		{"a link to a folder", map[string]string{"elsewhere/notes.txt": "fake notes"}, settingsLink("elsewhere", ".http-server")},
	}

	for _, tt := range folders {
		t.Run(tt.name+" named like a settings file without extension is ignored", func(t *testing.T) {
			s := settingsRun{Files: tt.files, Setup: tt.setup}.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 for a served file, got %d", got.Status)
			}

			if got := s.get(t, "/.http-server/notes.txt", "", "", ""); got.Status != http.StatusNotFound {
				t.Errorf("expected status 404 for a file in the folder, got %d", got.Status)
			}
		})
	}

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

	t.Run("a link that leads back to itself in place of the file stops startup", func(t *testing.T) {
		s := settingsRun{Setup: settingsLink(file, file)}.start(t, bin)

		settingsExpectContains(t, s.refused(t), file)
	})

	for _, name := range []string{file, ".http-server.yml", ".http-server"} {
		t.Run("a link named "+name+" to a file that does not exist stops startup", func(t *testing.T) {
			s := settingsRun{Setup: settingsLink("missing-fake.yaml", name)}.start(t, bin)

			settingsExpectContains(t, s.refused(t), name, "link", "does not exist")
		})
	}

	loads := []struct {
		name string
		run  settingsRun
	}{
		{"a link to a file elsewhere", settingsRun{
			Files: map[string]string{"elsewhere/settings": "username: bobfake\npassword: hunter2-fake\n"},
			Setup: settingsLink(filepath.Join("elsewhere", "settings"), file),
		}},
		{"a file with its document marked", settingsRun{Files: map[string]string{
			file: "# the login\n---\nusername: bobfake\npassword: hunter2-fake\n...\n",
		}}},
		{"a file that ends with a document marker", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\n---\n",
		}}},
		{"a file followed by several empty documents", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\n---\n# nothing here\n---\n...\n",
		}}},
		{"a file with names in capitals", settingsRun{Files: map[string]string{
			file: "Username: bobfake\nPASSWORD: hunter2-fake\n",
		}}},
		{"a file with settings merged from a mapping", settingsRun{Files: map[string]string{
			file: "<<: {username: bobfake, password: hunter2-fake}\ntitle: fake\n",
		}}},
		{"a file that replaces settings merged from a mapping", settingsRun{Files: map[string]string{
			file: "<<: {username: otherfake, password: other-pass-fake}\nusername: bobfake\npassword: hunter2-fake\n",
		}}},
		{"a file with a name written as an alias", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\ntitle: &name banner\n*name : fake\n",
		}}},
		{"a file with other settings left as empty text", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\npath: \"\"\netag-max-size: \"\"\ncustom-404-code: \"\"\n",
		}}},
		{"a file with other settings left without a value", settingsRun{Files: map[string]string{
			file: "username: bobfake\npassword: hunter2-fake\ntitle:\njwt-key: ~\nforce-download-extensions:\n",
		}}},
	}

	for _, tt := range loads {
		t.Run("the login is read from "+tt.name, func(t *testing.T) {
			s := tt.run.start(t, bin)
			s.serving(t)

			if got := s.get(t, "/hello.txt", "", "", ""); got.Status != http.StatusUnauthorized {
				t.Errorf("expected status 401 without a login, got %d", got.Status)
			}

			if got := s.get(t, "/hello.txt", "bobfake", "hunter2-fake", ""); got.Status != http.StatusOK {
				t.Errorf("expected status 200 with the login, got %d", got.Status)
			}
		})
	}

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

func TestEverySettingIsMarkedSensitiveOrHarmless(t *testing.T) {
	help := settingsRun{Args: []string{"--help"}, NoPortFlag: true}.start(t, settingsBuild(t)).finished(t)

	marks := map[string]string{}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[server.Server]()) {
		marks[field.Tag.Get("flagName")] = field.Tag.Get("sensitive")
	}

	var harmless []string
	for _, found := range regexp.MustCompile(`(?m)^ +(?:-\w, )?--([\w-]+)`).FindAllStringSubmatch(help, -1) {
		switch name := found[1]; marks[name] {
		case "true":
		case "false":
			harmless = append(harmless, name)
		default:
			if name != "help" && name != "version" {
				t.Errorf("the setting %q is marked %q, want it marked sensitive (true) or harmless (false) on its Server field", name, marks[name])
			}
		}
	}

	// Startup errors show harmless values, so only files and folders are
	if want := []string{"custom-404", "custom-css-file", "path"}; !slices.Equal(harmless, want) {
		t.Errorf("the harmless settings are %q, want %q", harmless, want)
	}
}

// fakeFileInfo describes a file of a kind that a test can't create.
type fakeFileInfo struct {
	fs.FileInfo
	mode fs.FileMode
}

func (f fakeFileInfo) Mode() fs.FileMode { return f.mode }
func (f fakeFileInfo) IsDir() bool       { return f.mode.IsDir() }

// Go reports files that a cloud sync program manages on Windows as irregular.
// Only the FileInfo of such a file can be made here, so each case is a real
// settings file that the program is told is of that kind.
func TestSettingsAreReadOnlyFromFilesWithContents(t *testing.T) {
	tests := []struct {
		name string
		mode fs.FileMode
		want bool
	}{
		{"a regular file", 0o644, true},
		{"a cloud file on Windows", fs.ModeIrregular | 0o666, true},
		{"a folder", fs.ModeDir | 0o755, false},
		{"a cloud folder on Windows", fs.ModeDir | fs.ModeIrregular | 0o777, false},
		{"a pipe", fs.ModeNamedPipe | 0o644, false},
		{"a socket", fs.ModeSocket | 0o644, false},
		{"a device", fs.ModeDevice | 0o644, false},
		{"a terminal", fs.ModeDevice | fs.ModeCharDevice | 0o644, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, ".http-server.yaml"), []byte("title: fake title\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			t.Chdir(dir)

			stat := statSettingsFile
			statSettingsFile = func(name string) (fs.FileInfo, error) {
				info, err := stat(name)
				return fakeFileInfo{FileInfo: info, mode: tt.mode}, err
			}
			t.Cleanup(func() { statSettingsFile = stat })

			cmd := &cobra.Command{}
			cmd.Flags().String("title", "", "")

			var srv server.Server

			err := bindSettings(cmd, &srv)
			title, _ := cmd.Flags().GetString("title")

			if got := err == nil && title == "fake title"; got != tt.want {
				t.Errorf("bindSettings() with a settings file of mode %v: error = %v, title = %q, so settings read = %v, want %v", tt.mode, err, title, got, tt.want)
			}
		})
	}
}

func TestSettingsYAML12(t *testing.T) {
	values := make(map[string]any)
	_, err := decodeSettingsYAML(values, ".http-server.yaml", []byte(`%YAML 1.2
---
<<: {port: 05000}
gzip: &enabled true
cors: *enabled
force-download-extensions: [yes, 010, "010", 2026-01-02]
`))
	if err != nil {
		t.Fatal(err)
	}

	cmd := &cobra.Command{}
	flags := cmd.Flags()
	port := flags.Int("port", 0, "")
	cors := flags.Bool("cors", false, "")
	extensions := flags.StringSlice("force-download-extensions", nil, "")
	for _, name := range []string{"port", "cors", "force-download-extensions"} {
		setting, err := fileSetting(values, flags.Lookup(name), ".http-server.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if err := flags.Set(name, setting.value); err != nil {
			t.Fatal(err)
		}
	}

	if *port != 5000 || !*cors || !slices.Equal(*extensions, []string{"yes", "10", "010", "2026-01-02"}) {
		t.Errorf("got port %d, cors %t, extensions %q", *port, *cors, *extensions)
	}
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
			if err := bindSettings(newCommand(), &srv); err != nil {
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
		if err := bindSettings(newCommand(), &srv); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if srv.SettingsFile != "" {
			t.Errorf("expected no settings file, got %q", srv.SettingsFile)
		}
	})
}

func TestServedFolderMustBeReadable(t *testing.T) {
	bin := settingsBuild(t)

	// The program can enter a folder with this mode but not read it.
	lock := func(name string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			location := filepath.Join(dir, name)
			if err := os.Chmod(location, 0o311); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(location, 0o755) })
			if _, err := os.ReadDir(location); err == nil {
				t.Skip("this user can read a folder whatever its mode")
			}
		}
	}

	t.Run("a folder that can only be entered stops startup", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{"site/page.txt": "page"},
			Args:  []string{"--path", "site"},
			Setup: lock("site"),
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, `"site"`, "the command line", "permission denied")
	})

	t.Run("the folder the server starts in, with no path set, is not said to be read from anywhere", func(t *testing.T) {
		out := settingsRun{Setup: lock("")}.start(t, bin).refused(t)

		settingsExpectContains(t, out, `"path"`, "permission denied")
		settingsExpectAbsent(t, out, "read from")
	})

	t.Run("a folder from the environment whose name may hold a secret is not named, but the variable is", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{"password=hunter2-fake/page.txt": "page"},
			Env:   []string{"FILE_SERVER_PATH=./password=hunter2-fake"},
			Setup: lock("password=hunter2-fake"),
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, `"path"`, "variable FILE_SERVER_PATH", "permission denied")
		settingsExpectAbsent(t, out, "hunter2-fake")
	})

	t.Run("a folder whose name may hold a secret is not named", func(t *testing.T) {
		out := settingsRun{
			Files: map[string]string{"password=hunter2-fake/page.txt": "page"},
			Args:  []string{"--path", "./password=hunter2-fake"},
			Setup: lock("password=hunter2-fake"),
		}.start(t, bin).refused(t)

		settingsExpectContains(t, out, `"path"`, "permission denied")
		settingsExpectAbsent(t, out, "hunter2-fake")
	})

	t.Run("an empty folder starts the server", func(t *testing.T) {
		s := settingsRun{
			Files: map[string]string{"site/": ""},
			Args:  []string{"--path", "site"},
		}.start(t, bin)
		s.serving(t)

		if got := s.get(t, "/?output=plain-list", "", "", ""); got.Status != http.StatusOK || got.Body != "" {
			t.Errorf("GET / = %d %q, want an empty listing", got.Status, got.Body)
		}
	})
}

func TestPathLeavingAnotherProcessRootRefusedAtStartup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/<pid>/root namespaces only")
	}

	container := t.TempDir()
	onlyInContainer := filepath.Join(container, "container_only_dir")
	if err := os.MkdirAll(onlyInContainer, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(onlyInContainer, "page.txt"), []byte("container only"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/container_only_dir", filepath.Join(container, "site")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(container, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), "unshare", "--user", "--map-root-user", "--mount", "sh", "-c",
		`mount --bind "$1" "$1" && cd "$1" && mkdir -p old && pivot_root . old && echo ready && read -r wait`, "sh", container)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var failure strings.Builder
	cmd.Stderr = &failure
	if err := cmd.Start(); err != nil {
		t.Skipf("no process with mounts of its own can be started here: %v", err)
	}
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = stdin.Close()
		_ = cmd.Wait()
	})
	t.Cleanup(stop)
	if line, _ := bufio.NewReader(stdout).ReadString('\n'); line != "ready\n" {
		stop()
		t.Skipf("no process can change its mounts here: %s", failure.String())
	}

	bin := settingsBuild(t)
	fullLinkPath := fmt.Sprintf("/proc/%d/root/site", cmd.Process.Pid)
	stepBackPath := fmt.Sprintf("/proc/%d/root/sub/%snonexistent_host_dir", cmd.Process.Pid, strings.Repeat("../", 12))

	tests := []struct {
		name string
		run  settingsRun
		want string
	}{
		{
			name: "command line flag with full-path link existing only in container",
			run:  settingsRun{Args: []string{"--path", fullLinkPath}},
			want: "the command line",
		},
		{
			name: "environment variable with full-path link existing only in container",
			run:  settingsRun{Env: []string{"FILE_SERVER_PATH=" + fullLinkPath}},
			want: "variable FILE_SERVER_PATH",
		},
		{
			name: "settings file with full-path link existing only in container",
			run:  settingsRun{Files: map[string]string{".http-server.yaml": "path: " + fullLinkPath + "\n"}},
			want: ".http-server.yaml",
		},
		{
			name: "command line flag stepping back past container root to missing path",
			run:  settingsRun{Args: []string{"--path", stepBackPath}},
			want: "the command line",
		},
		{
			name: "environment variable stepping back past container root to missing path",
			run:  settingsRun{Env: []string{"FILE_SERVER_PATH=" + stepBackPath}},
			want: "variable FILE_SERVER_PATH",
		},
		{
			name: "settings file stepping back past container root to missing path",
			run:  settingsRun{Files: map[string]string{".http-server.yaml": "path: " + stepBackPath + "\n"}},
			want: ".http-server.yaml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := tt.run.start(t, bin).refused(t)

			settingsExpectContains(t, out, "another process", tt.want)
			settingsExpectAbsent(t, out, "not a directory", "dir:")
		})
	}
}
