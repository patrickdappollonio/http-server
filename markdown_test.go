package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMarkdownHTMLNeedsItsSetting(t *testing.T) {
	const (
		page = "Welcome <kbd>visitor</kbd>.\n\n> [!NOTE]\n> Read *this*.\n"
		html = "Welcome <kbd>visitor</kbd>."
	)

	bin := settingsBuild(t)

	tests := []struct {
		name    string
		file    string
		env     []string
		args    []string
		allowed bool
	}{
		{name: "nothing set"},
		{name: "the flag", args: []string{"--markdown-allow-html"}, allowed: true},
		{name: "the environment", env: []string{"MARKDOWN_ALLOW_HTML=true"}, allowed: true},
		{name: "the prefixed environment", env: []string{"FILE_SERVER_MARKDOWN_ALLOW_HTML=1"}, allowed: true},
		{name: "the settings file", file: "markdown-allow-html: true\n", allowed: true},
		{name: "the flag turning off the settings file", file: "markdown-allow-html: true\n", args: []string{"--markdown-allow-html=false"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := settingsRun{
				Files: map[string]string{
					"README.md":         page,
					"notes.md":          page,
					".http-server.yaml": "render-all-markdown: true\n" + tt.file,
				},
				Env:  tt.env,
				Args: tt.args,
			}.start(t, bin)
			s.serving(t)

			for _, target := range []string{"/", "/README.md", "/notes.md"} {
				got := s.get(t, target, "", "", "")
				if got.Status != http.StatusOK || !strings.Contains(got.Body, "Read <em>this</em>.") {
					t.Fatalf("GET %s = %d %q, want the page rendered", target, got.Status, got.Body)
				}
				if has := strings.Contains(got.Body, html); has != tt.allowed {
					t.Errorf("GET %s contains the raw HTML = %v, want %v", target, has, tt.allowed)
				}
			}
		})
	}
}

func TestMarkdownMaxSizeSetsTheLimits(t *testing.T) {
	bin := settingsBuild(t)

	sized := func(size int) string { return "*a*" + strings.Repeat("\n", size-3) }
	cells := func(count int) string {
		return strings.Repeat("a|", 50) + "\n" + strings.Repeat("-|", 50) + "\n" + strings.Repeat("|\n", count/50-1)
	}
	drawn := func(megabytes int) string {
		// Each link is drawn as a little over 5,000 bytes
		return "[a]: " + strings.Repeat("&", 1000) + "\n\n" + strings.Repeat("[a] ", megabytes*200)
	}

	oneK := map[string]bool{sized(1024): true, sized(1025): false}

	tests := []struct {
		name  string
		file  string
		env   []string
		args  []string
		pages map[string]bool // whether each content is rendered
	}{
		{name: "nothing set", pages: map[string]bool{sized(1025): true, sized(128 << 10): true, sized(128<<10 + 1): false}},
		{name: "the flag", args: []string{"--markdown-max-size", "1K"}, pages: oneK},
		{name: "the environment", env: []string{"MARKDOWN_MAX_SIZE=1K"}, pages: oneK},
		{name: "the prefixed environment", env: []string{"FILE_SERVER_MARKDOWN_MAX_SIZE=1024B"}, pages: oneK},
		{name: "the settings file", file: "markdown-max-size: 1K\n", pages: oneK},
		{name: "a number in the settings file", file: "markdown-max-size: 1024\n", pages: oneK},
		{
			name: "twice the default", args: []string{"--markdown-max-size", "256K"},
			pages: map[string]bool{
				sized(256 << 10): true, sized(256<<10 + 1): false,
				cells(200_000): true, cells(200_050): false,
				drawn(14): true, drawn(18): false,
				strings.Repeat("> ", 40) + "a": true, strings.Repeat("> ", 41) + "a": false,
			},
		},
		{
			name: "half the default", args: []string{"--markdown-max-size", "64K"},
			pages: map[string]bool{
				cells(50_000): true, cells(50_050): false,
				drawn(3): true, drawn(5): false,
				strings.Repeat("> ", 40) + "a": true, strings.Repeat("> ", 41) + "a": false,
			},
		},
		{
			name: "the largest size", args: []string{"--markdown-max-size", "9223372036854775807"},
			pages: map[string]bool{sized(1 << 20): true, cells(300_000): true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := settingsRun{
				Files: map[string]string{".http-server.yaml": "render-all-markdown: true\n" + tt.file},
				Env:   tt.env,
				Args:  tt.args,
			}
			targets := map[string]string{}
			for content := range tt.pages {
				name := fmt.Sprintf("%d.md", len(targets))
				run.Files[name] = content
				targets["/"+name] = content
			}

			s := run.start(t, bin)
			s.serving(t)

			for target, content := range targets {
				got := s.get(t, target, "", "", "")
				rendered := strings.Contains(got.Body, `class="markdown-body"`)
				if want := tt.pages[content]; got.Status != http.StatusOK || rendered != want {
					t.Errorf("GET a file of %d bytes that starts with %.20q = %d, rendered %v, want 200, rendered %v", len(content), content, got.Status, rendered, want)
				}
				if !rendered && got.Body != content {
					t.Errorf("GET a file of %d bytes that starts with %.20q = %d other bytes, want its text", len(content), content, len(got.Body))
				}
			}
		})
	}
}

const (
	drawnPage    = `class="markdown-body"`
	manyVisitors = 100
	busyWarning  = "the server is busy"

	// memoryForMany is what the program can take for that many visitors, in kB.
	memoryForMany = 400_000
)

// drawsLargePage returns a file of titles, drawn as about 120 bytes for each.
func drawsLargePage(titles int) string { return strings.Repeat("#\n", titles) }

// wantPeakMemory fails if the program ever took more memory than that.
func wantPeakMemory(t *testing.T, s *settingsServer, kilobytes int) {
	t.Helper()

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", s.cmd.Process.Pid))
	if err != nil {
		t.Logf("the memory of a program can't be read here: %v", err)
		return
	}

	_, peak, _ := strings.Cut(string(status), "VmHWM:")
	fields := strings.Fields(peak)
	if len(fields) == 0 {
		t.Fatalf("no peak memory in %q", status)
	}
	got, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the program took up to %d kB", got)
	if got > kilobytes {
		t.Errorf("the program took up to %d kB, want at most %d kB", got, kilobytes)
	}
}

// wantOrdinaryPageSoon fails if a visitor to a new folder with a small README
// has to wait for it, or gets the folder without it.
func wantOrdinaryPageSoon(t *testing.T, s *settingsServer) {
	t.Helper()

	// The server keeps the pages it has drawn, so each one is asked for once
	text := fmt.Sprintf("visitor-%d", time.Now().UnixNano())
	if err := os.Mkdir(filepath.Join(s.cmd.Dir, text), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.cmd.Dir, text, "README.md"), []byte("Welcome *"+text+"*.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	got := s.get(t, "/"+text+"/", "", "", "")
	// A page that waits for a heavy file takes the 3 seconds that file can
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("GET a folder with an ordinary README took %s, want little more than usual", took)
	}
	if !strings.Contains(got.Body, "Welcome <em>"+text+"</em>.") {
		t.Errorf("GET a folder with an ordinary README = %d without it, want its page", got.Status)
	}
}

// answer is what a visitor gets.
type answer struct {
	status       int
	body         string
	cacheControl string
	err          error
}

// visit gets target from s like one of many visitors.
func visit(s *settingsServer, target string) answer {
	client := &http.Client{Timeout: 60 * time.Second}
	res, err := client.Get("http://" + s.addr() + target)
	if err != nil {
		return answer{err: err}
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, string(body), res.Header.Get("Cache-Control"), err}
}

// slowMarkdown takes far longer to draw than the limit. No two of them are the
// same for different numbers.
func slowMarkdown(number int) string { return strings.Repeat("*a_ ", 32<<10-number) }

func TestHeavyMarkdownForManyVisitorsAtOnce(t *testing.T) {
	bin := settingsBuild(t)

	tests := []struct {
		name    string
		content string
		target  string
		drawn   bool // whether visitors get a page
	}{
		{name: "a listing with a small README that draws a large page", content: drawsLargePage(64 << 10), target: "/heavy/", drawn: true},
		{name: "a file that takes too long", content: slowMarkdown(0), target: "/heavy/README.md"},
		{
			name: "a README that draws a large page fast, and then takes too long",
			content: "[a]: " + strings.Repeat("&", 1000) + "\n\n[b]: javascript:" + strings.Repeat("%", 60_000) + "\n\n" +
				strings.Repeat("[a] ", 1550) + strings.Repeat("![b]", 14_000),
			target: "/heavy/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := settingsRun{Files: map[string]string{
				"heavy/README.md": tt.content,
			}}.start(t, bin)
			s.serving(t)

			answers := make(chan answer, manyVisitors)
			for range manyVisitors {
				go func() { answers <- visit(s, tt.target) }()
			}

			time.Sleep(200 * time.Millisecond)
			for range 3 {
				wantOrdinaryPageSoon(t, s)
			}

			for range manyVisitors {
				got := <-answers
				if got.err != nil || got.status != http.StatusOK {
					t.Fatalf("GET %s = %d, %v, want 200", tt.target, got.status, got.err)
				}
				if drawn := strings.Contains(got.body, drawnPage); drawn != tt.drawn {
					t.Errorf("GET %s has the page = %v, want %v for every visitor", tt.target, drawn, tt.drawn)
				}
				if tt.target == "/heavy/README.md" && got.body != tt.content {
					t.Errorf("GET %s = %d other bytes, want the text", tt.target, len(got.body))
				}
				if tt.target == "/heavy/" && !strings.Contains(got.body, `href="/heavy/README.md"`) {
					t.Errorf("GET %s lists no files, want a listing", tt.target)
				}
			}
			wantPeakMemory(t, s, memoryForMany)

			want := manyVisitors
			if tt.drawn {
				want = 0
			}
			logged := s.output()
			if got := strings.Count(logged, "[WARNING]"); got != want {
				t.Errorf("the log has %d warnings, want one for each of the %d visitors who got no page", got, want)
			}
			if strings.Contains(logged, busyWarning) {
				t.Errorf("a warning says that %s, want room for all the visitors to one file", busyWarning)
			}
		})
	}
}

func TestSteadyVisitorsToAHeavyFileLeaveRoomForOthers(t *testing.T) {
	s := settingsRun{Files: map[string]string{
		"heavy/README.md": slowMarkdown(0),
	}}.start(t, settingsBuild(t))
	s.serving(t)

	const each = time.Second / 120
	// Long enough for the server to try the file again after it ran out of time
	stop := time.Now().Add(17 * time.Second)
	failures := make(chan error, 1)
	var visitors sync.WaitGroup
	visitors.Go(func() {
		for time.Now().Before(stop) {
			visitors.Go(func() {
				got := visit(s, "/heavy/")
				if got.err == nil && got.status == http.StatusOK {
					return
				}
				select {
				case failures <- fmt.Errorf("GET /heavy/ = %d, %w", got.status, got.err):
				default:
				}
			})
			time.Sleep(each)
		}
	})

	for time.Now().Before(stop) {
		time.Sleep(500 * time.Millisecond)
		wantOrdinaryPageSoon(t, s)
	}
	visitors.Wait()

	select {
	case err := <-failures:
		t.Error(err)
	default:
	}
	if strings.Contains(s.output(), busyWarning) {
		t.Errorf("a warning says that %s, want room for all the visitors to one file", busyWarning)
	}
}

func TestManyHeavyMarkdownFilesAtOnce(t *testing.T) {
	files := map[string]string{}
	const heavyFiles = 8
	for i := range heavyFiles {
		files[fmt.Sprintf("heavy-%d/README.md", i)] = slowMarkdown(i)
	}
	s := settingsRun{Files: files}.start(t, settingsBuild(t))
	s.serving(t)

	answers := make(chan answer, heavyFiles)
	for i := range heavyFiles {
		go func() { answers <- visit(s, fmt.Sprintf("/heavy-%d/README.md", i)) }()
	}

	time.Sleep(200 * time.Millisecond)
	for range 3 {
		wantOrdinaryPageSoon(t, s)
	}

	notStored := 0
	for range heavyFiles {
		got := <-answers
		if got.err != nil || got.status != http.StatusOK || !strings.HasPrefix(got.body, "*a_ *a_ ") {
			t.Errorf("GET a heavy file = %d %.20q, %v, want its text", got.status, got.body, got.err)
		}
		if got.cacheControl == "no-store" {
			notStored++
		}
	}

	logged := s.output()
	if got := strings.Count(logged, "[WARNING]"); got != heavyFiles {
		t.Errorf("the log has %d warnings, want one for each of the %d visitors who got no page", got, heavyFiles)
	}
	if !strings.Contains(logged, busyWarning) {
		t.Errorf("no warning says that %s, want a limit on the files drawn at once", busyWarning)
	}
	// Browsers would keep the text of a file for days, going by its age
	if notStored != heavyFiles {
		t.Errorf("%d answers may not be stored, want all %d, as the files can get their page later", notStored, heavyFiles)
	}
}

// signal sends the program a signal, by the name that kill knows it by.
func signal(t *testing.T, s *settingsServer, name string) {
	t.Helper()

	if out, err := exec.Command("kill", "-"+name, strconv.Itoa(s.cmd.Process.Pid)).CombinedOutput(); err != nil {
		t.Skipf("programs can't be paused here: %v %s", err, out)
	}
}

func TestMarkdownOfABusyComputerGetsItsPageSoonAfter(t *testing.T) {
	// Drawing one of these takes a good part of a second, and far less than the limit
	name := func(try int) string { return fmt.Sprintf("late-%d.md", try) }
	const tries = 5
	files := map[string]string{}
	for i := range tries {
		files[name(i)] = strings.Repeat("*a_ ", 9000-i)
	}
	s := settingsRun{Files: files, Args: []string{"--render-all-markdown"}}.start(t, settingsBuild(t))
	s.serving(t)

	var target string
	for i := range tries {
		answers := make(chan answer, 1)
		go func() { answers <- visit(s, "/"+name(i)) }()

		// A paused program gets as little done as one on a busy computer
		time.Sleep(100 * time.Millisecond)
		signal(t, s, "STOP")
		time.Sleep(3500 * time.Millisecond)
		signal(t, s, "CONT")

		got := <-answers
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("GET /%s = %d, %v, want 200", name(i), got.status, got.err)
		}
		// The pause can come before or after the drawing
		if !strings.Contains(got.body, drawnPage) {
			target = "/" + name(i)
			break
		}
	}
	if target == "" {
		t.Skip("this computer is too fast or too slow to pause the program while it draws a page")
	}

	late := time.Now()
	texts, notStored := 0, 0
	for ; ; time.Sleep(250 * time.Millisecond) {
		got := visit(s, target)
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("GET %s = %d, %v, want 200", target, got.status, got.err)
		}
		if strings.Contains(got.body, drawnPage) {
			t.Logf("GET %s got the page %s after it was late", target, time.Since(late))
			break
		}

		texts++
		if got.cacheControl == "no-store" {
			notStored++
		}
		if since := time.Since(late); since > 15*time.Second {
			t.Errorf("GET %s has no page %s after the computer was busy, want it within about 10s", target, since)
			break
		}
	}
	if notStored != texts {
		t.Errorf("GET %s until it had its page gave %d of %d texts that may not be stored, want all", target, notStored, texts)
	}
}

// visitWithoutReading asks for target, and reads no more than the first line of
// the answer. The visitor stays until the connection is closed.
func visitWithoutReading(s *settingsServer, target string) (net.Conn, error) {
	conn, err := net.Dial("tcp", s.addr())
	if err != nil {
		return nil, err
	}
	conn.(*net.TCPConn).SetReadBuffer(4 << 10)
	conn.SetDeadline(time.Now().Add(60 * time.Second))
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\n\r\n", target)
	_, err = bufio.NewReader(conn).ReadString('\n')
	return conn, err
}

func TestLargeMarkdownPagesNobodyReads(t *testing.T) {
	s := settingsRun{Files: map[string]string{
		"larger/README.md":  drawsLargePage(64 << 10),
		"smaller/README.md": drawsLargePage(40 << 10), // under the 5 MB that get an ETag
		"other/README.md":   drawsLargePage(64<<10 - 1),
	}}.start(t, settingsBuild(t))
	s.serving(t)

	stay := func(targets []string, count int) {
		started := make(chan error, count)
		for i := range count {
			go func() {
				conn, err := visitWithoutReading(s, targets[i%len(targets)])
				if conn != nil {
					t.Cleanup(func() { conn.Close() })
				}
				started <- err
			}()
		}
		for range count {
			if err := <-started; err != nil {
				t.Fatalf("reading the first line of an answer: %v", err)
			}
		}
	}

	stay([]string{"/larger/"}, 3)
	for _, target := range []string{"/larger/", "/smaller/", "/other/"} {
		if got := s.get(t, target, "", "", ""); !strings.Contains(got.Body, drawnPage) {
			t.Errorf("GET %s = %d without its README, want the page while a few visitors don't read theirs", target, got.Status)
		}
	}
	wantOrdinaryPageSoon(t, s)

	stay([]string{"/larger/", "/smaller/"}, manyVisitors)
	wantOrdinaryPageSoon(t, s)
	wantPeakMemory(t, s, memoryForMany)
}

func TestManyLargeMarkdownPagesTakeLittleMemory(t *testing.T) {
	const pages = 14
	files := map[string]string{}
	for i := range pages {
		files[fmt.Sprintf("large-%d/README.md", i)] = drawsLargePage(64<<10 - i)
	}
	s := settingsRun{Files: files}.start(t, settingsBuild(t))
	s.serving(t)

	for i := range pages {
		if got := s.get(t, fmt.Sprintf("/large-%d/", i), "", "", ""); !strings.Contains(got.Body, drawnPage) {
			t.Errorf("GET /large-%d/ = %d without its README, want the page, as nobody holds another", i, got.Status)
		}
	}

	var visitors []net.Conn
	for i := range pages {
		conn, err := visitWithoutReading(s, fmt.Sprintf("/large-%d/", i))
		if err != nil {
			t.Fatalf("reading the first line of an answer: %v", err)
		}
		defer conn.Close()
		visitors = append(visitors, conn)
	}
	wantOrdinaryPageSoon(t, s)
	wantPeakMemory(t, s, memoryForMany)

	// Large pages are drawn again once the visitors who held them are gone
	for _, conn := range visitors {
		conn.Close()
	}
	last := fmt.Sprintf("/large-%d/", pages-1)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if got := s.get(t, last, "", "", ""); strings.Contains(got.Body, drawnPage) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET %s shows no README after the other visitors left", last)
		}
	}

	if !strings.Contains(s.output(), busyWarning) {
		t.Errorf("no warning says that %s, want a limit on the pages that visitors hold", busyWarning)
	}
}

func TestStartupSaysWhenMarkdownRenders(t *testing.T) {
	bin := settingsBuild(t)

	const (
		rendered = "Welcome <em>visitor</em>."
		all      = "All markdown file rendering enabled"
		off      = "Markdown rendering disabled"
		named    = "README.md, README.markdown, readme.md, readme.markdown, index.md, index.markdown"
		first    = "Markdown rendering before directory listing enabled"
		html     = "Raw HTML in rendered markdown enabled"
	)

	tests := []struct {
		name   string
		args   []string
		says   []string
		silent []string
		readme bool
		notes  bool
	}{
		{name: "defaults", says: []string{named}, silent: []string{all, off, first, html}, readme: true},
		{name: "directory listing disabled", args: []string{"--disable-directory-listing"}, says: []string{"Directory listing disabled\n", named}, silent: []string{off}, readme: true},
		{name: "every page", args: []string{"--disable-directory-listing", "--render-all-markdown"}, says: []string{"Directory listing disabled\n", all}, silent: []string{named, off}, readme: true, notes: true},
		{name: "raw HTML", args: []string{"--markdown-allow-html"}, says: []string{named, html}, silent: []string{off}, readme: true},
		{
			name:   "markdown disabled over everything else",
			args:   []string{"--disable-markdown", "--render-all-markdown", "--markdown-before-dir", "--markdown-allow-html"},
			says:   []string{off},
			silent: []string{all, named, first, html},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := settingsRun{
				Files: map[string]string{"README.md": "Welcome *visitor*.\n", "notes.md": "Welcome *visitor*.\n"},
				Args:  tt.args,
			}.start(t, bin)
			s.serving(t)

			for target, want := range map[string]bool{"/README.md": tt.readme, "/notes.md": tt.notes} {
				if got := strings.Contains(s.get(t, target, "", "", "").Body, rendered); got != want {
					t.Errorf("GET %s rendered = %v, want %v", target, got, want)
				}
			}

			out := s.output()
			settingsExpectContains(t, out, tt.says...)
			settingsExpectAbsent(t, out, tt.silent...)
		})
	}
}

func TestLoadedSettingsFileStaysHiddenUnderOtherNames(t *testing.T) {
	const secret = "# keep private"

	s := settingsRun{
		Files: map[string]string{
			".http-server.yaml": "render-all-markdown: true\n" + secret + "\n",
			"docs/copy.txt":     "public",
		},
		Setup: func(t *testing.T, dir string) {
			for _, name := range []string{"shared.txt", "docs/shared.yaml", "docs/README.md"} {
				if err := os.Link(filepath.Join(dir, ".http-server.yaml"), filepath.Join(dir, filepath.FromSlash(name))); err != nil {
					t.Skipf("hard links are not available: %v", err)
				}
			}
		},
	}.start(t, settingsBuild(t))
	s.serving(t)

	for _, target := range []string{"/.http-server.yaml", "/shared.txt", "/docs/shared.yaml", "/docs/README.md"} {
		if got := s.get(t, target, "", "", ""); got.Status != http.StatusNotFound || strings.Contains(got.Body, "keep private") {
			t.Errorf("GET %s = %d %q, want 404", target, got.Status, got.Body)
		}
	}

	for target, want := range map[string]string{
		"/?output=plain-list":      "docs/\nhello.txt\n",
		"/docs/?output=plain-list": "copy.txt\n",
	} {
		if got := s.get(t, target, "", "", ""); got.Body != want {
			t.Errorf("GET %s lists %q, want %q", target, got.Body, want)
		}
	}
	if got := s.get(t, "/docs/", "", "", ""); got.Status != http.StatusOK || strings.Contains(got.Body, "keep private") {
		t.Errorf("GET /docs/ = %d %q, want a listing without the settings", got.Status, got.Body)
	}
}

// skipWithoutIdentityReuse skips the test unless the file system of dir gives
// a new file the identity, or inode, of a deleted one, as ext4 does.
func skipWithoutIdentityReuse(t *testing.T, dir string) {
	t.Helper()

	location := filepath.Join(dir, "probe")
	write := func() os.FileInfo {
		if err := os.WriteFile(location, []byte("probe"), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(location)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(location); err != nil {
			t.Fatal(err)
		}
		return info
	}

	if !os.SameFile(write(), write()) {
		t.Skipf("new files in %q don't take the identity of deleted ones: set TMPDIR to a folder on ext4 to run this", dir)
	}
}

func TestReplacingTheSettingsOrRulesFileHidesNoNewFile(t *testing.T) {
	bin := settingsBuild(t)

	for name, content := range map[string]string{
		".http-server.yaml": "title: keep private\n",
		"_redirections":     "# keep private\n/old /new temporary\n",
	} {
		start := func(t *testing.T, setup func(t *testing.T, dir string)) (*settingsServer, string) {
			var served string
			s := settingsRun{
				Files: map[string]string{name: content},
				Setup: func(t *testing.T, dir string) {
					served = dir
					setup(t, dir)
				},
			}.start(t, bin)
			s.serving(t)
			return s, served
		}

		t.Run("files made after deleting "+name, func(t *testing.T) {
			s, dir := start(t, skipWithoutIdentityReuse)

			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
			for i := range 50 {
				target := fmt.Sprintf("new-%d.txt", i)
				if err := os.WriteFile(filepath.Join(dir, target), []byte("public"), 0o644); err != nil {
					t.Fatal(err)
				}
				if got := s.get(t, "/"+target, "", "", ""); got.Status != http.StatusOK || got.Body != "public" {
					t.Errorf("GET /%s = %d %q, want 200 \"public\"", target, got.Status, got.Body)
				}
				if got := s.get(t, "/?output=plain-list", "", "", ""); !strings.Contains(got.Body, target+"\n") {
					t.Errorf("GET / lists %q, want %s in it", got.Body, target)
				}
			}
		})

		t.Run("the old "+name+" under another name", func(t *testing.T) {
			s, dir := start(t, func(*testing.T, string) {})

			if err := os.Rename(filepath.Join(dir, name), filepath.Join(dir, "moved.txt")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if got := s.get(t, "/moved.txt", "", "", ""); got.Status != http.StatusNotFound || strings.Contains(got.Body, "keep private") {
				t.Errorf("GET /moved.txt = %d %q, want 404", got.Status, got.Body)
			}
			if got := s.get(t, "/?output=plain-list", "", "", ""); got.Body != "hello.txt\n" {
				t.Errorf("GET / lists %q, want only hello.txt", got.Body)
			}
		})
	}
}
