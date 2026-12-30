//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// reloadSite is the built program running in a folder of its own, which holds
// its settings file and is the one it serves unless a flag says otherwise.
type reloadSite struct {
	*loggingProgram
	dir string
	log *loggingBuffer
}

// reloadCommand is the program about to run in dir, with nothing in its
// environment but env.
func reloadCommand(bin, dir string, env []string, args ...string) *exec.Cmd {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"HOME=" + dir}, env...)
	return cmd
}

// reloadStart runs the program in a folder with files, and returns once it
// answers requests. Without a port in args, it gets a free one.
func reloadStart(t *testing.T, bin string, files map[string]string, env []string, args ...string) *reloadSite {
	t.Helper()

	s := &reloadSite{dir: t.TempDir(), log: &loggingBuffer{}}
	for name, content := range files {
		s.write(t, name, content)
	}

	port := loggingFreePort(t)
	if i := slices.Index(args, "--port"); i >= 0 {
		port, _ = strconv.Atoi(args[i+1])
	} else if !strings.Contains(files[".http-server.yaml"], "port:") {
		args = append(args, "--port", strconv.Itoa(port))
	} else if _, err := fmt.Sscanf(files[".http-server.yaml"], "port: %d", &port); err != nil {
		t.Fatalf("the settings file does not begin with the port: %v", err)
	}

	cmd := reloadCommand(bin, s.dir, env, args...)
	cmd.Stdout, cmd.Stderr = s.log, s.log
	s.loggingProgram = &loggingProgram{cmd: cmd, addr: fmt.Sprintf("127.0.0.1:%d", port), done: make(chan struct{})}
	s.run(t)

	if !loggingWaitFor(func() bool {
		status, err := loggingGet(s.addr, "/_/health", time.Second)
		return err == nil && status == http.StatusOK
	}) {
		t.Fatalf("the program never answered requests; it printed:\n%s", s.log)
	}
	return s
}

// run starts the program, and ends it with the test.
func (s *reloadSite) run(t *testing.T) {
	t.Helper()

	if err := s.cmd.Start(); err != nil {
		t.Fatalf("starting the program: %v", err)
	}
	go func() {
		s.cmd.Wait()
		close(s.done)
	}()
	t.Cleanup(func() {
		s.cmd.Process.Kill()
		<-s.done
	})
}

// write gives a file of the site new content the way many editors do: with a
// new file that takes its name.
func (s *reloadSite) write(t *testing.T, name, content string) {
	t.Helper()

	location := filepath.Join(s.dir, name)
	if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(location+".new", []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(location+".new", location); err != nil {
		t.Fatal(err)
	}
}

const (
	reloadAsked    = "Reload requested"
	reloadApplied  = "Reload applied"
	reloadRejected = "Reload not applied"
)

// signal asks the program to read its settings again.
func (s *reloadSite) signal(t *testing.T) {
	t.Helper()

	if err := s.cmd.Process.Signal(syscall.SIGUSR1); err != nil {
		t.Fatalf("sending SIGUSR1 to the program: %v", err)
	}
}

// reload sends the signal, and returns what the program logged up to the line
// that ends with outcome, which it fails without.
func (s *reloadSite) reload(t *testing.T, outcome string) string {
	t.Helper()

	before := len(s.log.String())
	s.signal(t)

	logged := func() string { return s.log.String()[before:] }
	ended := loggingWaitFor(func() bool {
		return strings.Contains(logged(), reloadApplied) || strings.Contains(logged(), reloadRejected)
	})
	if text := logged(); !ended || !strings.Contains(text, reloadAsked) || !strings.Contains(text, outcome) {
		t.Errorf("after SIGUSR1 the program logged %q, want %q and %q", text, reloadAsked, outcome)
	}
	return logged()
}

// visit asks for target, as the fake user "ada" when password is not empty.
func (s *reloadSite) visit(t *testing.T, target, password string) settingsResponse {
	t.Helper()

	answer, err := s.tryVisit(target, password)
	if err != nil {
		t.Fatalf("GET %s: %v; the program printed:\n%s", target, err, s.log)
	}
	return answer
}

// tryVisit is visit for other goroutines than the one of the test. Every visit
// has a connection of its own.
func (s *reloadSite) tryVisit(target, password string) (settingsResponse, error) {
	conn, err := net.DialTimeout("tcp", s.addr, 5*time.Second)
	if err != nil {
		return settingsResponse{}, err
	}
	defer conn.Close()

	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return settingsResponse{}, err
	}
	headers := "Host: localhost\r\nConnection: close\r\n"
	if password != "" {
		headers += "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("ada:"+password)) + "\r\n"
	}
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\n%s\r\n", target, headers)

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return settingsResponse{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	return settingsResponse{Status: resp.StatusCode, Body: string(body), Header: resp.Header}, err
}

// wantVisit fails the test unless target answers with status and text.
func (s *reloadSite) wantVisit(t *testing.T, target, password string, status int, text string) {
	t.Helper()

	if got := s.visit(t, target, password); got.Status != status || !strings.Contains(got.Body, text) {
		t.Errorf("GET %s with the password %q = %d %.3000q, want %d with %q", target, password, got.Status, got.Body, status, text)
	}
}

// wantRedirect fails the test unless target sends the visitor to location.
func (s *reloadSite) wantRedirect(t *testing.T, target, location string) {
	t.Helper()

	if got := s.visit(t, target, ""); got.Header.Get("Location") != location {
		t.Errorf("GET %s = %d to %q, want a redirect to %q", target, got.Status, got.Header.Get("Location"), location)
	}
}

func TestReloadReadsTheSettingsAndRulesAgain(t *testing.T) {
	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": "title: First title\nforce-download-extensions: [txt]\n",
		"_redirections":     "/old /first temporary\n",
		"page.txt":          "page",
		"inner/deep.txt":    "deep",
	}, []string{"CORS=true"}, "--banner", "banner of the command line")

	s.wantVisit(t, "/", "", http.StatusOK, "First title")
	s.wantRedirect(t, "/old", "/first")

	s.write(t, ".http-server.yaml", "title: Second title\nbanner: banner of the file\ncors: false\npath: inner\nusername: ada\npassword: fake-pass-1\n")
	s.write(t, "_redirections", "/old /second temporary\n")
	s.write(t, "inner/_redirections", "/old /inner temporary\n")

	// Nothing but the signal makes the program read them.
	time.Sleep(300 * time.Millisecond)
	s.wantVisit(t, "/", "", http.StatusOK, "First title")
	s.wantRedirect(t, "/old", "/first")

	logged := s.reload(t, reloadApplied)

	s.wantVisit(t, "/", "", http.StatusUnauthorized, "")
	s.wantVisit(t, "/", "fake-pass-1", http.StatusOK, "Second title")
	s.wantVisit(t, "/", "fake-pass-1", http.StatusOK, "banner of the command line")
	s.wantRedirect(t, "/old", "/inner")

	page := s.visit(t, "/deep.txt", "fake-pass-1")
	if page.Status != http.StatusOK || page.Body != "deep" {
		t.Errorf("GET /deep.txt = %d %q, want the file of the folder served now", page.Status, page.Body)
	}
	if got := page.Header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Errorf("GET /deep.txt has Access-Control-Allow-Origin %q, want the \"*\" set in the environment", got)
	}
	if got := page.Header.Get("Content-Disposition"); got != "" {
		t.Errorf("GET /deep.txt has Content-Disposition %q, want none: the file has no such setting any more", got)
	}

	settingsExpectAbsent(t, logged, "fake-pass-1")
}

func TestReloadOfSettingsThatCannotBeUsedKeepsTheRunningOnes(t *testing.T) {
	bin := loggingBuild(t)

	const running = "title: Running title\nusername: ada\npassword: fake-pass-1\n"

	for name, files := range map[string]map[string]string{
		"a YAML string for a boolean":        {".http-server.yaml": running + "gzip: yes\n"},
		"invalid YAML":                       {".http-server.yaml": "title: \"New title\npassword: fake-pass-2\n"},
		"an unknown setting":                 {".http-server.yaml": "title: New title\npasswrd: fake-pass-2\n"},
		"half a login":                       {".http-server.yaml": "title: New title\npassword: fake-pass-2\n"},
		"a value that does not fit":          {".http-server.yaml": running + "gzip: fake-pass-2\n"},
		"a folder that is not there":         {".http-server.yaml": running + "path: missing\n"},
		"a stylesheet that is not there":     {".http-server.yaml": running + "custom-css-file: missing.css\n"},
		"several mistakes":                   {".http-server.yaml": "gzip: fake-pass-2\ncors: fake-pass-2\nport: fake-pass-2\n"},
		"a folder in place of the file":      {".http-server.yaml/inside.txt": ""},
		"rules that cannot be read as rules": {".http-server.yaml": "title: New title\n", "_redirections": "/old /new\n"},
	} {
		t.Run(name, func(t *testing.T) {
			s := reloadStart(t, bin, map[string]string{
				".http-server.yaml": running,
				"_redirections":     "/old /running temporary\n",
			}, nil)

			if err := os.Remove(filepath.Join(s.dir, ".http-server.yaml")); err != nil {
				t.Fatal(err)
			}
			for name, content := range files {
				s.write(t, name, content)
			}

			// The same folder tells what the program says when it starts with it.
			var said bytes.Buffer
			start := reloadCommand(bin, s.dir, nil, s.cmd.Args[1:]...)
			start.Stderr = &said
			if err := start.Run(); err == nil {
				t.Fatal("the program started with the new settings, want a mistake in them")
			}
			mistake := strings.TrimPrefix(strings.TrimSpace(said.String()), "Error: ")

			logged := s.reload(t, reloadRejected)

			settingsExpectContains(t, logged, strings.Split(mistake, "\n")...)
			settingsExpectAbsent(t, logged, "fake-pass", reloadApplied)
			s.wantVisit(t, "/", "", http.StatusUnauthorized, "")
			s.wantVisit(t, "/", "fake-pass-1", http.StatusOK, "Running title")
			s.wantRedirect(t, "/old", "/running")

			// Once the mistake is gone, the next signal is as good as the first.
			if err := os.RemoveAll(filepath.Join(s.dir, ".http-server.yaml")); err != nil {
				t.Fatal(err)
			}
			s.write(t, ".http-server.yaml", "title: Right title\nusername: ada\npassword: fake-pass-3\n")
			s.write(t, "_redirections", "/old /right temporary\n")
			s.reload(t, reloadApplied)
			s.wantVisit(t, "/", "fake-pass-1", http.StatusUnauthorized, "")
			s.wantVisit(t, "/", "fake-pass-3", http.StatusOK, "Right title")
			s.wantRedirect(t, "/old", "/right")
		})
	}
}

// reloadDownloadLimit is how long the answer to a download can take to begin,
// and then its rest to arrive.
const reloadDownloadLimit = 30 * time.Second

// reloadDownload asks for /big.bin, and returns once the answer begins. The file
// has to be larger than what the system stores of an answer nobody reads, so
// that the server is still sending it. The function it returns reads the rest
// and the number of its bytes.
//
// The receive buffer keeps its size: with one made smaller, some systems drop
// what the server sends, and it then waits up to minutes to send it again.
func reloadDownload(t *testing.T, s *reloadSite) func() (int64, error) {
	t.Helper()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+s.addr+"/big.bin", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	var line net.Conn
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			line = conn
			return conn, line.SetDeadline(time.Now().Add(reloadDownloadLimit))
		},
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /big.bin: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /big.bin = %d, want 200", resp.StatusCode)
	}

	return func() (int64, error) {
		if err := line.SetDeadline(time.Now().Add(reloadDownloadLimit)); err != nil {
			return 0, err
		}
		n, err := io.Copy(io.Discard, resp.Body)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			err = fmt.Errorf("the rest of the download did not arrive within %v: %w", reloadDownloadLimit, err)
		}
		return n, err
	}
}

func TestReloadLeavesRequestsInProgressAlone(t *testing.T) {
	const size = 32 << 20

	// The files served are in a folder of their own: a listing fails when a file
	// goes away while it is made, as the ones that write leaves for a moment do.
	pages := map[string]string{}
	for _, name := range []string{"one", "two"} {
		pages[name] = fmt.Sprintf("path: site\ntitle: title %[1]s\nbanner: banner %[1]s\n", name)
	}

	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": pages["one"],
		"site/big.bin":      strings.Repeat("0123456789abcdef", size/16),
		"small/page.txt":    "page",
	}, nil)

	rest := reloadDownload(t, s)

	// The visitors come one after another, some on a connection that stays open.
	var visitors sync.WaitGroup
	stop := make(chan struct{})
	var mu sync.Mutex
	answers := map[string]int{}
	report := func(text string) {
		mu.Lock()
		defer mu.Unlock()
		answers[text]++
	}
	visitors.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			answer, err := s.tryVisit("/", "")
			report(reloadPage(answer, err))
		}
	})
	visitors.Go(func() {
		client := &http.Client{Timeout: 10 * time.Second}
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := client.Get("http://" + s.addr + "/")
			if err != nil {
				report(reloadPage(settingsResponse{}, err))
				continue
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			report(reloadPage(settingsResponse{Status: resp.StatusCode, Body: string(body)}, err))
		}
	})

	for i := range 20 {
		s.write(t, ".http-server.yaml", pages[[]string{"two", "one"}[i%2]])
		s.reload(t, reloadApplied)
		if t.Failed() {
			break
		}
	}
	close(stop)
	visitors.Wait()

	for text := range answers {
		if text != "title one, banner one" && text != "title two, banner two" {
			t.Errorf("a visitor got %s, want a page with all of one set of settings", text)
		}
	}
	if len(answers) < 2 {
		t.Errorf("the visitors got %v, want pages from before and after a reload", answers)
	}

	if strings.Contains(s.log.String(), "/big.bin") {
		t.Error("the server was done with the download before the last reload, want one in progress")
	}

	// The folder served now has no such file, and visitors need a login.
	s.write(t, ".http-server.yaml", "path: small\nusername: ada\npassword: fake-pass-1\n")
	s.reload(t, reloadApplied)
	s.wantVisit(t, "/big.bin", "", http.StatusUnauthorized, "")
	s.wantVisit(t, "/big.bin", "fake-pass-1", http.StatusNotFound, "")

	if n, err := rest(); err != nil || n != size {
		t.Errorf("the download begun before the reloads ended after %d bytes with error %v, want all %d", n, err, size)
	}
}

var reloadSettingsShown = regexp.MustCompile(`(title|banner) (one|two)`)

// reloadPage says which settings a listing was made with.
func reloadPage(answer settingsResponse, err error) string {
	if err != nil || answer.Status != http.StatusOK {
		return fmt.Sprintf("the status %d and the error %v", answer.Status, err)
	}

	shown := reloadSettingsShown.FindAllString(answer.Body, -1)
	slices.Sort(shown)
	shown = slices.Compact(shown)
	slices.Reverse(shown)
	return strings.Join(shown, ", ")
}

func TestReloadSignalsAtAnyTimeAreSafe(t *testing.T) {
	bin := loggingBuild(t)

	t.Run("many in a row", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{".http-server.yaml": "title: title 0\n"}, nil)

		for i := range 200 {
			s.write(t, ".http-server.yaml", fmt.Sprintf("title: title %d\n", i+1))
			s.signal(t)
		}

		if !loggingWaitFor(func() bool {
			answer, err := s.tryVisit("/", "")
			return err == nil && strings.Contains(answer.Body, "title 200")
		}) {
			t.Errorf("the page does not have the last settings asked for; the program printed:\n%s", s.log)
		}
	})

	t.Run("during startup", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("reads the open files of the program from /proc")
		}

		dir := t.TempDir()
		s := &reloadSite{dir: dir, log: &loggingBuffer{}}
		s.write(t, ".http-server.yaml", "title: First title\n")

		// The program waits for a reader of its first line, with its settings read.
		pr, pw, fill := loggingFullPipe(t)
		fill()
		port := loggingFreePort(t)
		cmd := reloadCommand(bin, dir, nil, "--port", strconv.Itoa(port))
		cmd.Stdout, cmd.Stderr = pw, s.log
		s.loggingProgram = &loggingProgram{cmd: cmd, addr: fmt.Sprintf("127.0.0.1:%d", port), done: make(chan struct{})}
		s.run(t)
		if !loggingWaitFor(func() bool {
			return slices.ContainsFunc(s.openFiles(t), func(name string) bool { return strings.HasSuffix(name, ".http-server.yaml") })
		}) {
			t.Fatal("the program never read its settings file")
		}
		time.Sleep(200 * time.Millisecond)

		s.write(t, ".http-server.yaml", "title: Second title\n")
		s.signal(t)
		time.Sleep(200 * time.Millisecond)
		go io.Copy(s.log, pr)

		if !loggingWaitFor(func() bool {
			answer, err := s.tryVisit("/", "")
			return err == nil && strings.Contains(answer.Body, "Second title")
		}) {
			answer, err := s.tryVisit("/", "")
			t.Errorf("GET / = %d %q with error %v, want the settings of the signal sent during startup", answer.Status, answer.Body, err)
		}
	})

	t.Run("during shutdown", func(t *testing.T) {
		const size = 32 << 20
		s := reloadStart(t, bin, map[string]string{
			".http-server.yaml": "title: First title\n",
			"big.bin":           strings.Repeat("0123456789abcdef", size/16),
		}, nil)
		rest := reloadDownload(t, s)

		if s.loggingStop(300 * time.Millisecond) {
			t.Fatal("the program ended with a download in progress")
		}
		for range 5 {
			if s.reload(t, reloadRejected); t.Failed() {
				break
			}
		}

		if n, err := rest(); err != nil || n != size {
			t.Errorf("the download ended after %d bytes with error %v, want all %d", n, err, size)
		}
		select {
		case <-s.done:
			if code := s.cmd.ProcessState.ExitCode(); code != 0 {
				t.Errorf("the program ended with code %d, want 0", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("the program did not end once its last download was over")
		}
		settingsExpectContains(t, s.log.String(), "Server closed. Bye!")
	})
}

// openFiles returns the names of the files that the program holds open.
func (s *reloadSite) openFiles(t *testing.T) []string {
	t.Helper()

	folder := fmt.Sprintf("/proc/%d/fd", s.cmd.Process.Pid)
	entries, err := os.ReadDir(folder)
	if err != nil {
		t.Fatalf("listing the open files of the program: %v", err)
	}

	var names []string
	for _, entry := range entries {
		name, err := os.Readlink(filepath.Join(folder, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // closed since
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	return names
}

// reloadLiveMemory finds the memory in use after a collection, in MiB, in the
// lines that GODEBUG=gctrace=1 makes the program print.
var reloadLiveMemory = regexp.MustCompile(`(?m)^gc \d+ .* \d+->\d+->(\d+) MB`)

// The settings here are large because of the rules, which are kept with the
// text they were written in.
func TestReloadLetsGoOfTheOldSettings(t *testing.T) {
	const large = 48 // MiB

	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": "title: First title\n",
		"_redirections":     "/old /first temporary\n# " + strings.Repeat("x", large<<20) + "\n",
		"big.bin":           strings.Repeat("0123456789abcdef", 2<<20),
	}, []string{"GODEBUG=gctrace=1", "GOMEMLIMIT=20MiB"})

	live := func() int {
		found := reloadLiveMemory.FindAllStringSubmatch(s.log.String(), -1)
		if found == nil {
			return 0
		}
		size, _ := strconv.Atoi(found[len(found)-1][1])
		return size
	}

	rest := reloadDownload(t, s)
	if got := live(); got < large {
		t.Fatalf("the program uses %d MiB with its first settings, want the %d MiB of its rules or more", got, large)
	}

	s.write(t, "_redirections", "/old /second temporary\n")
	s.reload(t, reloadApplied)
	if n, err := rest(); err != nil {
		t.Fatalf("the download ended after %d bytes with error %v", n, err)
	}

	if !loggingWaitFor(func() bool {
		s.visit(t, "/", "")
		return live() < large/2
	}) {
		t.Errorf("the program still uses %d MiB once the last request with the old settings is over, want less than %d", live(), large/2)
	}
	s.wantRedirect(t, "/old", "/second")
}

// Requests come at the same time, so one that writes to the settings of the
// server can spoil the answers of the others. A cut-off banner is what a visitor
// sees of it now and then, and the race detector sees it each time.
func TestReloadAndStartupGiveEveryVisitorTheWholeBanner(t *testing.T) {
	if out, err := exec.Command("go", "env", "CGO_ENABLED").Output(); err != nil || strings.TrimSpace(string(out)) != "1" {
		t.Skipf("the race detector needs a C compiler: CGO_ENABLED is %q (%v)", out, err)
	}

	const visitors = 12

	settings := func(i int) string {
		return fmt.Sprintf("path: site\ngzip: true\nbanner: |\n  Banner %d is **open**\n  %s\n  until [late](hours.html)\n", i, strings.Repeat("day and night, ", 50))
	}
	banner := func(i int) string {
		return fmt.Sprintf("<p>Banner %d is <strong>open</strong> %s until <a href=\"hours.html\">late</a></p>", i, strings.Repeat("day and night, ", 50))
	}

	s := reloadStart(t, loggingBuild(t, "-race"), map[string]string{
		".http-server.yaml":  settings(0),
		"site/_redirections": "/old /new temporary\n",
		"site/page.txt":      "page",
		"site/docs/index.md": "# Docs",
		"site/big.bin":       strings.Repeat("0123456789abcdef", 2<<20),
	}, nil)

	for i := range 6 {
		if i > 0 {
			s.write(t, ".http-server.yaml", settings(i))
			s.reload(t, reloadApplied)
		}

		var group sync.WaitGroup
		for range visitors {
			group.Go(func() {
				for target, want := range map[string]string{"/": banner(i), "/docs/": banner(i), "/page.txt": "page", "/old": "/new"} {
					answer, err := s.tryVisit(target, "")
					if err != nil || !strings.Contains(answer.Body, want) {
						t.Errorf("GET %s = %d %q with error %v, want %q in it", target, answer.Status, answer.Body, err, want)
					}
				}
			})
		}
		group.Wait()
	}

	// The race detector has nothing to say about a request that is over when the
	// reload begins: a download is not, and the listings read most settings.
	for i, outcome := range []string{reloadApplied, reloadRejected, reloadApplied, reloadRejected} {
		rest := reloadDownload(t, s)
		stop := make(chan struct{})
		var group sync.WaitGroup
		for range visitors {
			group.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if answer, err := s.tryVisit("/", ""); err != nil || answer.Status != http.StatusOK {
						t.Errorf("GET / during a reload = %d with error %v, want 200", answer.Status, err)
						return
					}
				}
			})
		}

		content := settings(i)
		if outcome == reloadRejected {
			content += "titel: New title\n"
		}
		s.write(t, ".http-server.yaml", content)
		s.reload(t, outcome)

		close(stop)
		group.Wait()
		if n, err := rest(); err != nil {
			t.Errorf("the download ended after %d bytes with error %v", n, err)
		}
	}

	if _, race, found := strings.Cut(s.log.String(), "WARNING: DATA RACE"); found {
		t.Errorf("requests at the same time used what one of them was writing:%.1500s", race)
	}
}

func TestReloadSaysHowManyRedirectionsAreInUse(t *testing.T) {
	const (
		login = "username: fake-user-1\npassword: fake-pass-1\n"
		none  = "> No redirections in use"
	)

	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": login,
		"_redirections":     "/old /new temporary\n/other /new temporary\n",
	}, nil)
	settingsExpectContains(t, s.log.String(), `> Redirections enabled from "_redirections" (found 2 redirections)`)

	reload := func(want string) {
		t.Helper()

		logged := s.reload(t, reloadApplied)
		settingsExpectContains(t, logged, want)
		settingsExpectAbsent(t, logged, "fake-user-1", "fake-pass-1")
	}

	s.write(t, "_redirections", "/old /newer temporary\n")
	reload(`> Redirections enabled from "_redirections" (found 1 redirections)`)

	// A rules file that went missing by mistake is no reason to reject the reload.
	if err := os.Remove(filepath.Join(s.dir, "_redirections")); err != nil {
		t.Fatal(err)
	}
	reload(none)
	s.wantVisit(t, "/old", "", http.StatusUnauthorized, "")

	s.write(t, "_redirections", "")
	reload(`> Redirections enabled from "_redirections" (found 0 redirections)`)

	s.write(t, "_redirections", "/old /new temporary\n")
	s.write(t, ".http-server.yaml", login+"disable-redirects: true\n")
	reload(none)
}

func TestReloadDoesNotAnnounceGzipAgain(t *testing.T) {
	const line = "Gzip enabled for all requests\n"

	s := reloadStart(t, loggingBuild(t), map[string]string{".http-server.yaml": "gzip: true\n"}, nil)
	if logged := s.log.String(); strings.Count(logged, line) != 1 {
		t.Errorf("the program logged %q when it started, want %q in it once", logged, line)
	}

	settingsExpectAbsent(t, s.reload(t, reloadApplied), line)

	s.write(t, ".http-server.yaml", "gzip: true\ntitel: Second title\n")
	settingsExpectAbsent(t, s.reload(t, reloadRejected), line)

	s.write(t, ".http-server.yaml", "gzip: false\n")
	settingsExpectAbsent(t, s.reload(t, reloadApplied), line)
}

// What a server works out from its settings has to be there after a reload too.
func TestReloadPreparesTheNewServerAsStartupDoes(t *testing.T) {
	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": "title: First title\n",
		"theme.css":         "body {}",
		"other.css":         "body {}",
	}, nil)

	s.write(t, ".http-server.yaml", "custom-css-file: theme.css\nforce-download-extensions: [css]\n")
	s.reload(t, reloadApplied)

	for target, want := range map[string]string{"/theme.css": "", "/other.css": `attachment; filename="other.css"`} {
		got := s.visit(t, target, "")
		if got.Status != http.StatusOK || got.Header.Get("Content-Disposition") != want {
			t.Errorf("GET %s = %d with Content-Disposition %q, want 200 with %q", target, got.Status, got.Header.Get("Content-Disposition"), want)
		}
	}

	// Browsers keep the assets of a page for as long as their address has the same version.
	const asset = "/_/development/assets/style.css"
	s.wantVisit(t, "/", "", http.StatusOK, `href="`+asset+`"`)
	s.wantVisit(t, asset, "", http.StatusOK, "")

	s.write(t, ".http-server.yaml", "jwt-key: fake-short-key\n")
	logged := s.reload(t, reloadApplied)
	settingsExpectContains(t, logged, "[WARNING] >>> JWT key is less than 32 characters")
	settingsExpectAbsent(t, logged, "fake-short-key")
}

func TestReloadDoesNotApplyAChangedPort(t *testing.T) {
	first, second := loggingFreePort(t), loggingFreePort(t)
	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": fmt.Sprintf("port: %d\ntitle: First title\n", first),
	}, nil)

	settings := func(port int, title string) string {
		return fmt.Sprintf("port: %d\ntitle: %s\n", port, title)
	}
	stillOn := fmt.Sprintf("needs a restart: still listening on port %d", first)

	// The server says so for as long as the port is not the one it listens on.
	for _, title := range []string{"Second title", "Third title"} {
		s.write(t, ".http-server.yaml", settings(second, title))
		settingsExpectContains(t, s.reload(t, reloadApplied), stillOn)
		s.wantVisit(t, "/", "", http.StatusOK, title)
		if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", second), time.Second); err == nil {
			conn.Close()
			t.Error("the program also listens on the new port")
		}
	}

	s.write(t, ".http-server.yaml", settings(first, "Fourth title"))
	settingsExpectAbsent(t, s.reload(t, reloadApplied), "restart")
	s.wantVisit(t, "/", "", http.StatusOK, "Fourth title")
}

func TestReloadWithoutTheSettingsFileInUseKeepsTheRunningSettings(t *testing.T) {
	bin := loggingBuild(t)

	const running = "title: Running title\nusername: ada\npassword: fake-pass-1\n"

	t.Run("a file that is gone", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{".http-server.yaml": running}, nil)
		if err := os.Remove(filepath.Join(s.dir, ".http-server.yaml")); err != nil {
			t.Fatal(err)
		}

		for range 2 {
			logged := s.reload(t, reloadRejected)
			settingsExpectContains(t, logged, filepath.Join(s.dir, ".http-server.yaml"))
			s.wantVisit(t, "/", "", http.StatusUnauthorized, "")
			s.wantVisit(t, "/", "fake-pass-1", http.StatusOK, "Running title")
		}

		// Another of the names a settings file can have is as good.
		s.write(t, ".http-server.yml", "title: Other title\nusername: ada\npassword: fake-pass-2\n")
		s.reload(t, reloadApplied)
		s.wantVisit(t, "/", "fake-pass-2", http.StatusOK, "Other title")
	})

	// What is left of the settings is a mistake too, which would hide the reason.
	t.Run("a file with half of a login that is gone", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{".http-server.yaml": "password: fake-pass-1\n"}, []string{"HTTP_USER=ada"})
		if err := os.Remove(filepath.Join(s.dir, ".http-server.yaml")); err != nil {
			t.Fatal(err)
		}

		settingsExpectContains(t, s.reload(t, reloadRejected), filepath.Join(s.dir, ".http-server.yaml"))
		s.wantVisit(t, "/", "", http.StatusUnauthorized, "")
	})

	t.Run("a server that never had one", func(t *testing.T) {
		s := reloadStart(t, bin, nil, nil)
		s.reload(t, reloadApplied)

		s.write(t, ".http-server.yaml", "title: First title\n")
		s.reload(t, reloadApplied)
		s.wantVisit(t, "/", "", http.StatusOK, "First title")
	})
}

func TestReloadWarnsWhenTheLoginIsGone(t *testing.T) {
	bin := loggingBuild(t)

	const (
		basic   = "username: ada\npassword: fake-pass-1\n"
		signed  = "jwt-key: fake-key-that-is-long-enough-for-this\n"
		warning = "[WARNING] >>> The new settings have no login"
	)

	for _, tt := range []struct {
		name          string
		before, after string
		warned        bool
		status        int
	}{
		{"a username and password taken out", basic, "title: Open\n", true, http.StatusOK},
		{"a username and password taken out with all the rest", basic, "", true, http.StatusOK},
		{"a JWT key taken out", signed, "title: Open\n", true, http.StatusOK},
		{"a JWT key in place of a password", basic, signed, false, http.StatusUnauthorized},
		{"no login before or after", "title: Open\n", "title: Also open\n", false, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := reloadStart(t, bin, map[string]string{".http-server.yaml": tt.before}, nil)

			s.write(t, ".http-server.yaml", tt.after)
			logged := s.reload(t, reloadApplied)

			if got := strings.Contains(logged, warning); got != tt.warned {
				t.Errorf("the program logged %q, want %q in it: %v", logged, warning, tt.warned)
			}
			s.wantVisit(t, "/", "", tt.status, "")
		})
	}
}

func TestReloadKeepsOldAndNewSettingsAndRulesPrivate(t *testing.T) {
	const secret = "# keep private"

	settings := func(title string) string { return "title: " + title + "\n" + secret + "\n" }
	rules := func(to string) string { return "/old " + to + " temporary\n" + secret + "\n" }

	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": settings("title 0"),
		"_redirections":     rules("/to-0"),
		"page.txt":          "page",
	}, nil)

	// Each time, the files in use get a public name and new ones take their place.
	var private []string
	for i := range 3 {
		for name, content := range map[string]string{
			".http-server.yaml": settings(fmt.Sprintf("title %d", i+1)),
			"_redirections":     rules(fmt.Sprintf("/to-%d", i+1)),
		} {
			public := fmt.Sprintf("%s-%d.txt", strings.Trim(name, "._"), i)
			if err := os.Rename(filepath.Join(s.dir, name), filepath.Join(s.dir, public)); err != nil {
				t.Fatal(err)
			}
			s.write(t, name, content)
			private = append(private, public)
		}

		s.reload(t, reloadApplied)
		s.wantVisit(t, "/", "", http.StatusOK, fmt.Sprintf("title %d", i+1))
		s.wantRedirect(t, "/old", fmt.Sprintf("/to-%d", i+1))
	}

	// The files in use now have a public name too.
	for _, name := range []string{".http-server.yaml", "_redirections"} {
		public := strings.Trim(name, "._") + "-now.txt"
		if err := os.Link(filepath.Join(s.dir, name), filepath.Join(s.dir, public)); err != nil {
			t.Skipf("hard links are not available: %v", err)
		}
		private = append(private, public)
	}

	for _, name := range private {
		if got := s.visit(t, "/"+name, ""); got.Status != http.StatusNotFound || strings.Contains(got.Body, "keep private") {
			t.Errorf("GET /%s = %d %q, want 404", name, got.Status, got.Body)
		}
	}
	if got := s.visit(t, "/?output=plain-list", ""); got.Body != "page.txt\n" {
		t.Errorf("GET / lists %q, want only page.txt", got.Body)
	}

	// Nor can the new settings hand one of them to visitors.
	s.write(t, ".http-server.yaml", "custom-404: "+private[0]+"\n")
	s.reload(t, reloadRejected)
	s.wantVisit(t, "/missing", "", http.StatusNotFound, "404 not found")

	// The rules stay private when another folder is served.
	s.write(t, "inner/page.txt", "inner page")
	for i, name := range private {
		if err := os.Link(filepath.Join(s.dir, name), filepath.Join(s.dir, "inner", fmt.Sprintf("%d.txt", i))); err != nil {
			t.Fatal(err)
		}
	}
	s.write(t, ".http-server.yaml", "path: inner\n")
	s.reload(t, reloadApplied)
	if got := s.visit(t, "/?output=plain-list", ""); got.Body != "page.txt\n" {
		t.Errorf("GET / lists %q in the other folder, want only page.txt", got.Body)
	}
}

// link makes name lead to target, in one step as write does.
func (s *reloadSite) link(t *testing.T, target, name string) {
	t.Helper()

	location := filepath.Join(s.dir, name)
	if err := os.Symlink(target, location+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(location+".new", location); err != nil {
		t.Fatal(err)
	}
}

func TestReloadKeepsRejectedSettingsAndRulesPrivate(t *testing.T) {
	bin := loggingBuild(t)

	const (
		settings = ".http-server.yaml"
		rules    = "_redirections"
		running  = "title: Running title\n"
		secret   = "fake-pass-2"
	)

	// wantPrivate checks everything a visitor can ask for.
	wantPrivate := func(t *testing.T, s *reloadSite, when, public string) {
		t.Helper()

		if got := s.visit(t, "/"+public, ""); got.Status != http.StatusNotFound || strings.Contains(got.Body, secret) {
			t.Errorf("%s, GET /%s = %d %q, want 404", when, public, got.Status, got.Body)
		}
		if got := s.visit(t, "/?output=plain-list", ""); strings.Contains(got.Body, public) {
			t.Errorf("%s, GET / lists %q, want no %s", when, got.Body, public)
		}
	}

	// The files are read one after another, and each has mistakes of its own that
	// are found while it is read, or later.
	for name, mistake := range map[string]struct{ file, content string }{
		"invalid YAML":                   {settings, "title: \"New title\npassword: " + secret + "\n"},
		"an unknown setting":             {settings, "title: New title\npasswrd: " + secret + "\n"},
		"half a login":                   {settings, "title: New title\npassword: " + secret + "\n"},
		"a stylesheet that is not there": {settings, "username: ada\npassword: " + secret + "\ncustom-css-file: missing.css\n"},
		"rules without a kind":           {rules, "/old /" + secret + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			valid := map[string]string{settings: running, rules: "/old /running temporary\n"}
			s := reloadStart(t, bin, valid, nil)

			s.write(t, mistake.file, mistake.content)
			s.reload(t, reloadRejected)

			// The operator puts the file aside, and later goes on without it.
			if err := os.Rename(filepath.Join(s.dir, mistake.file), filepath.Join(s.dir, "broken.txt")); err != nil {
				t.Fatal(err)
			}
			wantPrivate(t, s, "after the reload that rejected it", "broken.txt")

			s.write(t, mistake.file, mistake.content)
			s.reload(t, reloadRejected)
			wantPrivate(t, s, "after another rejected reload", "broken.txt")

			for range 2 {
				s.write(t, mistake.file, valid[mistake.file])
				s.reload(t, reloadApplied)
				wantPrivate(t, s, "after a reload that was applied", "broken.txt")
			}
		})
	}

	t.Run("rules that a token could leave the site with", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{settings: running}, nil)

		s.write(t, settings, "path: inner\njwt-key: fake-key-that-is-long-enough-for-this\n")
		s.write(t, "inner/"+rules, "/go?token=:t https://example.com/?"+secret+"=:t temporary\n")
		s.reload(t, reloadRejected)

		if err := os.Rename(filepath.Join(s.dir, "inner", rules), filepath.Join(s.dir, "broken.txt")); err != nil {
			t.Fatal(err)
		}
		wantPrivate(t, s, "after the reload that rejected it", "broken.txt")
	})

	// A mistake in the settings ends the reload before it gets to the rules.
	for name, mistake := range map[string]string{
		"rules next to settings that are invalid YAML":    "title: \"New title\n",
		"rules next to settings with an unknown one":      "titel: New title\n",
		"rules next to settings that fail the last check": "custom-css-file: missing.css\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := reloadStart(t, bin, map[string]string{settings: running}, nil)

			s.write(t, settings, mistake)
			s.write(t, rules, "/old /"+secret+" temporary\n")
			s.reload(t, reloadRejected)

			if err := os.Rename(filepath.Join(s.dir, rules), filepath.Join(s.dir, "unread.txt")); err != nil {
				t.Fatal(err)
			}
			wantPrivate(t, s, "after the reload that did not read it", "unread.txt")

			s.reload(t, reloadRejected)
			wantPrivate(t, s, "after another rejected reload", "unread.txt")

			s.write(t, settings, running)
			s.reload(t, reloadApplied)
			wantPrivate(t, s, "after a reload that was applied", "unread.txt")
		})
	}

	t.Run("a link to rules in the folder that rejected settings name", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{settings: running, "inner/page.txt": "page"}, nil)
		s.write(t, "first.txt", "/old /"+secret+" temporary\n")
		s.write(t, "second.txt", "/old /"+secret+" temporary\n")

		s.write(t, settings, "path: inner\ntitel: New title\n")
		s.link(t, "../first.txt", "inner/"+rules)
		s.reload(t, reloadRejected)
		wantPrivate(t, s, "after the reload that did not read it", "first.txt")

		s.link(t, "../second.txt", "inner/"+rules)
		wantPrivate(t, s, "once the link leads elsewhere", "first.txt")
		wantPrivate(t, s, "once the link leads elsewhere", "second.txt")

		s.write(t, settings, running)
		s.reload(t, reloadApplied)
		wantPrivate(t, s, "after a reload that was applied", "first.txt")
		wantPrivate(t, s, "after a reload that was applied", "second.txt")
	})

	for _, tt := range []struct {
		name  string
		files map[string]string
		link  string
	}{
		{"a link that leads elsewhere now", map[string]string{settings: running}, settings},
		{"a link where there was no settings file", nil, settings},
		{"a link with another of the names a settings file can have", map[string]string{settings: running}, ".http-server.yml"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := reloadStart(t, bin, tt.files, nil)
			s.write(t, "bad.txt", "password: "+secret+"\n")
			s.write(t, "good.txt", "title: Good title\n")

			if err := os.RemoveAll(filepath.Join(s.dir, settings)); err != nil {
				t.Fatal(err)
			}
			s.link(t, "bad.txt", tt.link)
			s.reload(t, reloadRejected)
			wantPrivate(t, s, "after the reload that rejected it", "bad.txt")

			s.link(t, "good.txt", tt.link)
			wantPrivate(t, s, "once the link leads elsewhere", "bad.txt")
			wantPrivate(t, s, "once the link leads elsewhere", "good.txt")

			s.reload(t, reloadApplied)
			s.wantVisit(t, "/", "", http.StatusOK, "Good title")
			wantPrivate(t, s, "after a reload that was applied", "bad.txt")
			wantPrivate(t, s, "after a reload that was applied", "good.txt")
		})
	}

	t.Run("a link to a settings file that comes later", func(t *testing.T) {
		s := reloadStart(t, bin, nil, nil)
		s.link(t, "later.txt", settings)
		s.reload(t, reloadRejected)

		s.write(t, "later.txt", "password: "+secret+"\n")
		wantPrivate(t, s, "once the link leads to a file", "later.txt")
	})
}

// The program holds the files it read open, so that no new file gets the
// identity of a private one. A deleted file has no name to be asked for by.
func TestReloadLetsGoOfDeletedSettingsAndRules(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the open files of the program from /proc")
	}

	// GOGC=1 makes the program collect what it no longer uses all the time.
	s := reloadStart(t, loggingBuild(t), map[string]string{
		".http-server.yaml": "title: title 0\n",
		"_redirections":     "/old /to-0 temporary\n",
	}, []string{"GOGC=1"})

	kept := func(public string) bool {
		return slices.ContainsFunc(s.openFiles(t), func(name string) bool { return strings.HasSuffix(name, public) })
	}
	open := func() int { return len(s.openFiles(t)) }

	if err := os.Rename(filepath.Join(s.dir, ".http-server.yaml"), filepath.Join(s.dir, "kept.txt")); err != nil {
		t.Fatal(err)
	}
	s.write(t, ".http-server.yaml", "title: another title\n")
	s.reload(t, reloadApplied)
	before := open()

	for i := range 40 {
		s.write(t, ".http-server.yaml", fmt.Sprintf("title: title %d\n", i))
		s.write(t, "_redirections", fmt.Sprintf("/old /to-%d temporary\n", i))
		s.reload(t, reloadApplied)
	}
	for i := range 40 {
		s.write(t, ".http-server.yaml", fmt.Sprintf("titel: title %d\n", i))
		s.write(t, "_redirections", fmt.Sprintf("/old /unread-%d temporary\n", i))
		s.reload(t, reloadRejected)
		s.write(t, ".http-server.yaml", fmt.Sprintf("title: title %d\n", i))
		s.write(t, "_redirections", fmt.Sprintf("/old /to-%d\n", i))
		s.reload(t, reloadRejected)
	}

	if !loggingWaitFor(func() bool {
		s.visit(t, "/", "")
		return open() <= before+4
	}) {
		t.Errorf("the program holds %d files open after many reloads, and %d after the first: %q", open(), before, s.openFiles(t))
	}
	if !kept("/kept.txt") {
		t.Errorf("the program holds %q open, want the old settings file that still has a name too", s.openFiles(t))
	}
}

func TestReloadReadsTheCustomNotFoundPageAgain(t *testing.T) {
	bin := loggingBuild(t)

	t.Run("configured in the settings file", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{
			".http-server.yaml":           "path: site\ncustom-404: pages/404.html\n",
			"site/page.txt":               "page",
			"pages/404.html":              "first custom page",
			"pages/folder/file.txt":       "inside",
			"pages/.http-server-404.html": "hidden",
			"outside.html":                "outside secret",
		}, nil)

		wantNotFoundBody := func(when string, status int, want string) settingsResponse {
			t.Helper()
			got := s.visit(t, "/missing", "")
			if got.Status != status || got.Body != want {
				t.Errorf("%s: GET /missing = %d %q, want %d %q", when, got.Status, got.Body, status, want)
			}
			return got
		}

		wantNotFoundBody("at startup", http.StatusNotFound, "first custom page")

		// Edits and deletions after startup do not change 404 responses until SIGUSR1.
		s.write(t, "pages/404.html", "second custom page")
		wantNotFoundBody("after editing on disk", http.StatusNotFound, "first custom page")

		if err := os.Remove(filepath.Join(s.dir, "pages", "404.html")); err != nil {
			t.Fatal(err)
		}
		wantNotFoundBody("after deleting on disk", http.StatusNotFound, "first custom page")

		// A reload when the custom 404 file is missing is rejected and keeps the loaded page.
		s.reload(t, reloadRejected)
		wantNotFoundBody("after rejected reload for missing file", http.StatusNotFound, "first custom page")

		// Once restored, SIGUSR1 loads the updated page.
		s.write(t, "pages/404.html", "second custom page")
		s.reload(t, reloadApplied)
		wantNotFoundBody("after applied reload", http.StatusNotFound, "second custom page")

		// Rejected reloads for invalid custom 404 targets keep serving the loaded page.
		s.link(t, "../outside.html", "site/escape.html")
		pipePath := filepath.Join(s.dir, "pages", "pipe.html")
		if err := syscall.Mkfifo(pipePath, 0o644); err != nil {
			t.Fatalf("failed to create named pipe: %v", err)
		}
		t.Cleanup(func() {
			if w, err := os.OpenFile(pipePath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				w.Close()
			}
		})

		for _, tc := range []struct {
			name string
			page string
		}{
			{"a folder", "pages/folder"},
			{"a hidden name", "pages/.http-server-404.html"},
			{"the settings file", ".http-server.yaml"},
			{"a link inside the served folder pointing outside", "site/escape.html"},
			{"a named pipe", "pages/pipe.html"},
		} {
			s.write(t, ".http-server.yaml", "path: site\ncustom-404: "+tc.page+"\n")
			s.reload(t, reloadRejected)
			wantNotFoundBody("after rejected reload for "+tc.name, http.StatusNotFound, "second custom page")
		}

		// Reloading with a new status code, content, and force-download-extensions updates all headers.
		s.write(t, "pages/404.html", "third custom page")
		s.write(t, ".http-server.yaml", "path: site\ncustom-404: pages/404.html\ncustom-404-code: 200\nforce-download-extensions: [html]\n")
		s.reload(t, reloadApplied)

		got := wantNotFoundBody("after reload with status 200", http.StatusOK, "third custom page")
		if got.Header.Get("ETag") == "" {
			t.Error("GET /missing after reload with status 200 has no ETag, want one")
		}
		if want := `attachment; filename="404.html"`; got.Header.Get("Content-Disposition") != want {
			t.Errorf("GET /missing Content-Disposition = %q, want %q", got.Header.Get("Content-Disposition"), want)
		}
	})

	t.Run("configured on the command line", func(t *testing.T) {
		s := reloadStart(t, bin, map[string]string{
			"site/page.txt": "page",
			"pages/v1.html": "version one",
			"pages/v2.html": "version two",
		}, nil, "--path", "site", "--custom-404", "pages/v1.html")

		if got := s.visit(t, "/missing", ""); got.Status != http.StatusNotFound || got.Body != "version one" {
			t.Fatalf("GET /missing at startup = %d %q, want 404 %q", got.Status, got.Body, "version one")
		}

		// Swapping the path to a symlink pointing elsewhere does not change responses before SIGUSR1.
		s.link(t, "v2.html", "pages/v1.html")
		if got := s.visit(t, "/missing", ""); got.Status != http.StatusNotFound || got.Body != "version one" {
			t.Errorf("GET /missing after symlink swap before reload = %d %q, want 404 %q", got.Status, got.Body, "version one")
		}

		s.reload(t, reloadApplied)
		if got := s.visit(t, "/missing", ""); got.Status != http.StatusNotFound || got.Body != "version two" {
			t.Errorf("GET /missing after reload = %d %q, want 404 %q", got.Status, got.Body, "version two")
		}

		if err := os.Remove(filepath.Join(s.dir, "pages", "v1.html")); err != nil {
			t.Fatal(err)
		}
		s.reload(t, reloadRejected)
		if got := s.visit(t, "/missing", ""); got.Status != http.StatusNotFound || got.Body != "version two" {
			t.Errorf("GET /missing after rejected reload = %d %q, want 404 %q", got.Status, got.Body, "version two")
		}
	})
}
