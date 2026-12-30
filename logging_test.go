//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// loggingBuffer collects what the program prints while the test reads it.
type loggingBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *loggingBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *loggingBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// loggingProgram is the built program running on a free port.
type loggingProgram struct {
	cmd  *exec.Cmd
	addr string
	done chan struct{}
}

// loggingBuild compiles the program into a temporary directory.
func loggingBuild(t *testing.T, buildFlags ...string) string {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "http-server")
	args := append([]string{"build", "-o", bin}, buildFlags...)
	if out, err := exec.Command("go", append(args, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("building the program: %v\n%s", err, out)
	}

	return bin
}

// loggingFreePort asks the system for a port nobody is listening on.
func loggingFreePort(t *testing.T) int {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	defer l.Close()

	return l.Addr().(*net.TCPAddr).Port
}

// loggingStart runs the built program serving an empty directory, with its
// output going to stdout, and returns once it answers requests.
func loggingStart(t *testing.T, stdout io.Writer) *loggingProgram {
	t.Helper()

	return loggingStartBuilt(t, loggingBuild(t), stdout, &loggingBuffer{})
}

// loggingStartBuilt is loggingStart for a program that is already compiled,
// with its error output going to stderr and any extra flags it should get.
func loggingStartBuilt(t *testing.T, bin string, stdout, stderr io.Writer, flags ...string) *loggingProgram {
	t.Helper()

	port := loggingFreePort(t)
	cmd := exec.Command(bin, append([]string{"--port", strconv.Itoa(port), "--path", t.TempDir()}, flags...)...)
	cmd.Dir = t.TempDir()
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	p := &loggingProgram{
		cmd:  cmd,
		addr: fmt.Sprintf("127.0.0.1:%d", port),
		done: make(chan struct{}),
	}

	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the program: %v", err)
	}

	go func() {
		cmd.Wait()
		close(p.done)
	}()

	t.Cleanup(func() {
		cmd.Process.Kill()
		<-p.done
	})

	deadline := time.Now().Add(10 * time.Second)
	for {
		if status, err := loggingGet(p.addr, "/_/health", time.Second); err == nil && status == 200 {
			return p
		}

		if time.Now().After(deadline) {
			t.Fatalf("the program never answered requests\nstderr: %v", stderr)
		}

		time.Sleep(50 * time.Millisecond)
	}
}

// loggingStop sends the program a stop signal and reports whether it ended
// within the given time.
func (p *loggingProgram) loggingStop(within time.Duration) bool {
	p.cmd.Process.Signal(syscall.SIGTERM)

	select {
	case <-p.done:
		return true
	case <-time.After(within):
		return false
	}
}

// loggingGet sends a request with the target exactly as given, so the client
// does not clean it, and returns the status code of the answer.
func loggingGet(addr, target string, timeout time.Duration) (int, error) {
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	conn.SetDeadline(time.Now().Add(timeout))

	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n", target); err != nil {
		return 0, err
	}

	statusLine, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return 0, err
	}

	fields := strings.Fields(statusLine)
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected status line %q", statusLine)
	}

	return strconv.Atoi(fields[1])
}

// loggingWaitFor polls until cond holds, or reports failure after a few seconds.
func loggingWaitFor(cond func() bool) bool {
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(25 * time.Millisecond)
	}

	return true
}

// loggingLongLine reports whether the output has a line that starts with
// prefix and is longer than min characters.
func loggingLongLine(output, prefix string, min int) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, prefix) && len(line) > min {
			return true
		}
	}

	return false
}

// loggingLinesWith counts the lines of output that contain text.
func loggingLinesWith(output, text string) int {
	n := 0
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, text) {
			n++
		}
	}

	return n
}

func TestLoggingLongURLsDoNotStopTheServer(t *testing.T) {
	for _, n := range []int{40_000, 70_000, 300_000} {
		t.Run(fmt.Sprintf("%d characters", n), func(t *testing.T) {
			out := &loggingBuffer{}
			p := loggingStart(t, out)

			// The file name is longer than the system allows, so the server
			// logs a warning that holds the path more than once.
			if status, err := loggingGet(p.addr, "/"+strings.Repeat("a", n), 5*time.Second); err != nil {
				t.Fatalf("the long request got no answer: %v", err)
			} else if status < 400 {
				t.Fatalf("the long request got status %d, want an error status for a missing file", status)
			}

			if status, err := loggingGet(p.addr, "/_/health", 5*time.Second); err != nil || status != 200 {
				t.Fatalf("after the long request the server stopped answering: status %d, error %v", status, err)
			}

			// The audit log keeps both lines of the long request, whole.
			if !loggingWaitFor(func() bool {
				s := out.String()
				return loggingLongLine(s, "[WARNING] >>> ", n) && loggingLongLine(s, `" -- HTTP/1.1 `, n)
			}) {
				t.Errorf("the warning and the request line for the long request are not both in the log")
			}

			if !p.loggingStop(5 * time.Second) {
				t.Fatalf("the program did not end within 5s of the stop signal")
			}
		})
	}
}

func TestLoggingEscapesURLText(t *testing.T) {
	out := &loggingBuffer{}
	p := loggingStart(t, out)

	targets := []string{
		"/gone%0aFORGED%20ENTRY",
		"/gone%0dFORGED",
		"/gone%1b%5b2JFORGED",
		"/gone%00FORGED",
		"/gone%7fFORGED",
		"/gone%c2%85FORGED",
		"/gone%e2%80%a8FORGED",
		"/gone%e2%80%aeFORGED",
		"/gone%ffFORGED",
	}

	for _, target := range targets {
		if _, err := loggingGet(p.addr, target, 5*time.Second); err != nil {
			t.Fatalf("request %q got no answer: %v", target, err)
		}
	}

	// Every request logs a warning and a request line.
	loggingWaitFor(func() bool { return loggingLinesWith(out.String(), "FORGED") >= 2*len(targets) })

	output := out.String()
	ownLine := regexp.MustCompile(`^\d{4}/\d\d/\d\d \d\d:\d\d:\d\d (\[WARNING\] >>> |GET ")`)

	for _, line := range strings.Split(strings.TrimSuffix(output, "\n"), "\n") {
		if strings.Contains(line, "FORGED") && !ownLine.MatchString(line) {
			t.Errorf("log line %q is neither a warning nor a request line: request text started a line of its own", line)
		}
	}

	if got := loggingLinesWith(output, "FORGED"); got != 2*len(targets) {
		t.Errorf("log has %d lines with the request text, want %d (one warning and one request line per request)", got, 2*len(targets))
	}

	for _, r := range output {
		if (r < 0x20 && r != '\n') || (r >= 0x7f && r < 0xa0) {
			t.Errorf("log holds the raw control character %q", r)
		}
	}

	for _, raw := range []string{"\u2028", "\u202e", "\xff"} {
		if strings.Contains(output, raw) {
			t.Errorf("log holds %+q as it was sent, want it escaped", raw)
		}
	}

	if !strings.Contains(output, `gone\nFORGED ENTRY`) {
		t.Errorf("log does not show the new line in escaped form")
	}
}

func TestLoggingStopClosesListenerWhenOutputIsNotRead(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating the output pipe: %v", err)
	}

	t.Cleanup(func() {
		pr.Close()
		pw.Close()
	})

	// Nothing ever reads pr, so once the pipe is full every log write blocks.
	p := loggingStart(t, pw)

	blocked := false
	for i := 0; i < 10 && !blocked; i++ {
		go loggingGet(p.addr, "/"+strings.Repeat("a", 20_000), 30*time.Second)
		time.Sleep(100 * time.Millisecond)

		_, err := loggingGet(p.addr, "/_/health", time.Second)
		blocked = err != nil
	}

	if !blocked {
		t.Fatalf("the program kept answering: could not make its output stall")
	}

	p.cmd.Process.Signal(syscall.SIGTERM)

	if !loggingWaitFor(func() bool {
		conn, err := net.DialTimeout("tcp", p.addr, time.Second)
		if err == nil {
			conn.Close()
		}

		return err != nil
	}) {
		t.Errorf("the program still accepted connections 5s after the stop signal")
	}
}

// loggingFullPipe returns a pipe for a program's output, and a function that
// fills it so that the program's next write waits for a reader.
func loggingFullPipe(t *testing.T) (pr, pw *os.File, fill func()) {
	t.Helper()

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("creating the output pipe: %v", err)
	}

	t.Cleanup(func() {
		pr.Close()
		pw.Close()
	})

	return pr, pw, func() {
		t.Helper()

		fd := int(pw.Fd())
		if err := syscall.SetNonblock(fd, true); err != nil {
			t.Fatalf("preparing to fill the output pipe: %v", err)
		}

		// Single bytes at the end take the room a whole chunk does not fit in.
		for _, size := range []int{4096, 1} {
			chunk := bytes.Repeat([]byte("x"), size)
			for {
				if _, err := syscall.Write(fd, chunk); err == syscall.EAGAIN {
					break
				} else if err != nil && err != syscall.EINTR {
					t.Fatalf("filling the output pipe: %v", err)
				}
			}
		}

		// The program shares this setting and expects writes that wait.
		if err := syscall.SetNonblock(fd, false); err != nil {
			t.Fatalf("restoring the output pipe: %v", err)
		}
	}
}

// loggingDrain reads everything left in the pipe until the program, the last
// one to hold it open, ends.
func loggingDrain(t *testing.T, pr, pw *os.File) string {
	t.Helper()

	pw.Close()

	read := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(pr)
		read <- string(out)
	}()

	select {
	case out := <-read:
		return out
	case <-time.After(10 * time.Second):
		t.Fatalf("the program did not end within 10s of its output being read")
		return ""
	}
}

func TestLoggingStopKeepsLinesOfAnsweredRequests(t *testing.T) {
	bin := loggingBuild(t)

	// With no request left to wait for, only the last log lines can keep the
	// program running.
	tests := []struct {
		name    string
		request string
	}{
		{name: "with a request waiting for its log line", request: "/_/health?audited=yes"},
		{name: "with nothing left to answer"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, pw, fill := loggingFullPipe(t)
			p := loggingStartBuilt(t, bin, pw, &loggingBuffer{})

			// Let the program finish logging the readiness checks.
			time.Sleep(200 * time.Millisecond)
			fill()

			want := []string{
				"Requesting server to stop. Please wait...",
				"Server closed. Bye!",
			}

			answered := make(chan int, 1)
			if tt.request != "" {
				want = append(want, `GET "`+tt.request+`"`)

				go func() {
					status, _ := loggingGet(p.addr, tt.request, 10*time.Second)
					answered <- status
				}()
				time.Sleep(300 * time.Millisecond)
			}

			// The output is read only after the stop signal, as by a slow collector.
			if p.loggingStop(time.Second) {
				t.Errorf("the program ended before anyone read its output")
			}
			output := loggingDrain(t, pr, pw)

			if tt.request != "" {
				if status := <-answered; status != 200 {
					t.Fatalf("the request got status %d, want 200", status)
				}
			}

			for _, line := range want {
				if got := strings.Count(output, line); got != 1 {
					t.Errorf("the output has %q %d times, want once", line, got)
				}
			}

			<-p.done
			if code := p.cmd.ProcessState.ExitCode(); code != 0 {
				t.Errorf("the program ended with code %d, want 0", code)
			}
		})
	}
}

func TestLoggingVersionReachesASlowReader(t *testing.T) {
	pr, pw, fill := loggingFullPipe(t)
	cmd := exec.Command(loggingBuild(t), "--version")
	cmd.Stdout = pw
	fill()

	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the program: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	time.Sleep(300 * time.Millisecond)

	if output := loggingDrain(t, pr, pw); !strings.Contains(output, "http-server version development\n") {
		t.Errorf("the output does not hold the version: %q", strings.TrimLeft(output, "x"))
	}
}

// loggingBuildWithDeadline compiles the program with another shutdown deadline.
func loggingBuildWithDeadline(t *testing.T, deadline time.Duration) string {
	t.Helper()

	return loggingBuildWithInit(t, fmt.Sprintf("shutdownTimeout = %d", deadline))
}

// loggingBuildWithInit compiles the program with statements that run when the
// server package starts, from a source file that is never in the repository.
func loggingBuildWithInit(t *testing.T, statements string) string {
	t.Helper()

	dir := t.TempDir()
	extra := filepath.Join(dir, "deadline.go")
	source := fmt.Sprintf("package server\n\nfunc init() { %s }\n", statements)
	if err := os.WriteFile(extra, []byte(source), 0o600); err != nil {
		t.Fatalf("writing the extra source file: %v", err)
	}

	target, err := filepath.Abs(filepath.Join("internal", "server", "logging_test_deadline.go"))
	if err != nil {
		t.Fatalf("finding the server package: %v", err)
	}

	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {target: extra}})
	if err != nil {
		t.Fatalf("encoding the build overlay: %v", err)
	}

	overlayFile := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(overlayFile, overlay, 0o600); err != nil {
		t.Fatalf("writing the build overlay: %v", err)
	}

	return loggingBuild(t, "-overlay", overlayFile)
}

func TestLoggingDeadlineEndsTheProgram(t *testing.T) {
	const deadline = 2 * time.Second
	bin := loggingBuildWithDeadline(t, deadline)

	// start runs the program with one pipe for standard output and standard
	// error, fills it, and leaves a request open so the deadline has to pass.
	start := func(t *testing.T) (p *loggingProgram, pr, pw *os.File) {
		pr, pw, fill := loggingFullPipe(t)
		p = loggingStartBuilt(t, bin, pw, pw)

		time.Sleep(200 * time.Millisecond)
		fill()

		go loggingGet(p.addr, "/_/health", 30*time.Second)
		time.Sleep(200 * time.Millisecond)

		return p, pr, pw
	}

	wantFailure := func(t *testing.T, p *loggingProgram) {
		if code := p.cmd.ProcessState.ExitCode(); code != 1 {
			t.Errorf("the program ended with code %d, want 1", code)
		}
	}

	t.Run("nobody reads the output", func(t *testing.T) {
		p, _, _ := start(t)

		if !p.loggingStop(deadline + 10*time.Second) {
			t.Fatalf("the program still ran 10s after its shutdown deadline")
		}

		wantFailure(t, p)
	})

	t.Run("the output is read again after the deadline", func(t *testing.T) {
		p, pr, pw := start(t)

		if p.loggingStop(deadline + time.Second) {
			t.Fatalf("the program ended without waiting for a reader of its final error")
		}

		if output := loggingDrain(t, pr, pw); strings.Count(output, "Error: context deadline exceeded\n") != 1 {
			t.Errorf("the output does not hold the final error: %q", strings.TrimLeft(output, "x"))
		}

		<-p.done
		wantFailure(t, p)
	})
}

// loggingPeakMemory returns the most memory the program has used so far, in MiB.
func (p *loggingProgram) loggingPeakMemory(t *testing.T) int {
	t.Helper()

	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", p.cmd.Process.Pid))
	if err != nil {
		t.Fatalf("reading the memory use of the program: %v", err)
	}

	peak := regexp.MustCompile(`(?m)^VmHWM:\s+(\d+) kB$`).FindSubmatch(status)
	if peak == nil {
		t.Fatalf("the system reports no memory use for the program:\n%s", status)
	}

	kib, err := strconv.Atoi(string(peak[1]))
	if err != nil {
		t.Fatalf("reading the memory use of the program: %v", err)
	}

	return kib >> 10
}

func TestLoggingLongTokensAtOnceUseLittleMemory(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the memory use of the program from /proc")
	}

	const (
		visitors   = 30
		wantAtMost = 300 // MiB

		signedStart = "eyJhbGciOiJIUzI1NiJ9." // {"alg":"HS256"}
	)

	// The URLs are about as long as the server takes them.
	long := signedStart + strings.Repeat("abcd", 120_000) + "." + strings.Repeat("abcd", 120_000)
	half := signedStart + strings.Repeat("abcd", 60_000) + "." + strings.Repeat("abcd", 60_000)

	// Tokens whose first part is one large JSON object.
	object := func(members string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"`+members+`}`)) + ".."
	}
	var keys strings.Builder
	for i := range 84_000 {
		fmt.Fprintf(&keys, `,"%x":1`, i)
	}

	tests := []struct {
		name       string
		target     string
		flags      []string
		wantStatus int
		wantInLog  string
	}{
		{
			name:       "token parameter without a login",
			target:     "/gone?token=" + long,
			wantStatus: 404,
			wantInLog:  `GET "/gone?token=REDACTED" -- HTTP/1.1 404`,
		},
		{
			name:       "token parameter with an encoded end",
			target:     "/gone?token=" + long + "%61%62%63%64",
			wantStatus: 404,
			wantInLog:  `GET "/gone?token=REDACTED" -- HTTP/1.1 404`,
		},
		{
			name:       "token parameter copied under another name",
			target:     "/gone?token=" + half + "&x=1%20" + half,
			wantStatus: 404,
			wantInLog:  `GET "/gone?token=REDACTED&x=1+REDACTED" -- HTTP/1.1 404`,
		},
		{
			name:       "token parameter with a JWT login",
			target:     "/gone?token=" + long,
			flags:      []string{"--jwt-key", "a-signing-key-used-only-by-these-tests"},
			wantStatus: 401,
			wantInLog:  `GET "/gone?token=REDACTED" -- HTTP/1.1 401`,
		},
		{
			name:       "token with a huge array in its first part",
			target:     "/gone?token=" + object(`,"a":[`+strings.Repeat("1,", 385_000)+`1]`),
			wantStatus: 404,
			wantInLog:  `GET "/gone?token=REDACTED" -- HTTP/1.1 404`,
		},
		{
			name:       "token with thousands of keys in its first part",
			target:     "/gone?token=" + object(keys.String()),
			wantStatus: 404,
			wantInLog:  `GET "/gone?token=REDACTED" -- HTTP/1.1 404`,
		},
	}

	bin := loggingBuild(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &loggingBuffer{}
			p := loggingStartBuilt(t, bin, out, &loggingBuffer{}, tt.flags...)

			var wg sync.WaitGroup
			for range visitors {
				wg.Go(func() {
					if status, err := loggingGet(p.addr, tt.target, 30*time.Second); err != nil || status != tt.wantStatus {
						t.Errorf("the request answered %d, error %v, want %d", status, err, tt.wantStatus)
					}
				})
			}
			wg.Wait()

			loggingWaitFor(func() bool { return loggingLinesWith(out.String(), tt.wantInLog) >= visitors })
			if got := loggingLinesWith(out.String(), tt.wantInLog); got != visitors {
				t.Errorf("the log has %d lines with %q, want %d", got, tt.wantInLog, visitors)
			}
			if got := p.loggingPeakMemory(t); got > wantAtMost {
				t.Errorf("%d requests at once with URLs of %d bytes used %d MiB, want at most %d MiB", visitors, len(tt.target), got, wantAtMost)
			}
		})
	}
}

func TestLineLoggerWrite(t *testing.T) {
	t.Parallel()

	newLineLogger := func() (*lineLogger, *bytes.Buffer) {
		var buf bytes.Buffer
		return &lineLogger{logger: log.New(&buf, "", 0)}, &buf
	}

	tests := []struct {
		name        string
		writes      []string
		wantOut     string
		wantPending string
	}{
		{
			name:    "single complete line",
			writes:  []string{"hello\n"},
			wantOut: "hello\n",
		},
		{
			name:    "multiple lines in one write",
			writes:  []string{"one\ntwo\nthree\n"},
			wantOut: "one\ntwo\nthree\n",
		},
		{
			name:    "blank line",
			writes:  []string{"\n"},
			wantOut: "\n",
		},
		{
			name:    "split partial writes",
			writes:  []string{"part1", "part2\n"},
			wantOut: "part1part2\n",
		},
		{
			name:        "multiple partial writes with trailing incomplete line",
			writes:      []string{"a", "b", "c\nd"},
			wantOut:     "abc\n",
			wantPending: "d",
		},
		{
			name:    "CRLF line ending",
			writes:  []string{"hello\r\n"},
			wantOut: "hello\n",
		},
		{
			name:    "CRLF split across writes",
			writes:  []string{"hello\r", "\nworld\r", "\n"},
			wantOut: "hello\nworld\n",
		},
		{
			name:    "empty writes around a partial line",
			writes:  []string{"", "part", "", "\n", ""},
			wantOut: "part\n",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l, buf := newLineLogger()

			for _, chunk := range tc.writes {
				n, err := l.Write([]byte(chunk))
				if err != nil {
					t.Fatalf("Write(%q) returned unexpected error: %v", chunk, err)
				}
				if n != len(chunk) {
					t.Errorf("Write(%q) = %d, want %d", chunk, n, len(chunk))
				}
			}

			if got := buf.String(); got != tc.wantOut {
				t.Errorf("output = %q, want %q", got, tc.wantOut)
			}
			if got := string(l.pending); got != tc.wantPending {
				t.Errorf("pending = %q, want %q", got, tc.wantPending)
			}
		})
	}

	t.Run("does not retain caller slice after mutation", func(t *testing.T) {
		t.Parallel()

		l, buf := newLineLogger()
		steps := []struct {
			data string
			fill byte
		}{
			{data: "hello", fill: 'X'},
			{data: " world", fill: 'Y'},
			{data: "\nnext", fill: 'Z'},
			{data: "\na\nb", fill: 'W'},
			{data: "\n", fill: 'Q'},
			{data: "c\nd", fill: 'R'},
			{data: "\n", fill: 'S'},
		}

		for _, step := range steps {
			p := []byte(step.data)
			n, err := l.Write(p)
			if err != nil {
				t.Fatalf("Write(%q) returned unexpected error: %v", step.data, err)
			}
			if n != len(step.data) {
				t.Errorf("Write(%q) = %d, want %d", step.data, n, len(step.data))
			}
			for i := range p {
				p[i] = step.fill
			}
		}

		const want = "hello world\nnext\na\nb\nc\nd\n"
		if got := buf.String(); got != want {
			t.Errorf("output = %q, want %q", got, want)
		}
		if len(l.pending) != 0 {
			t.Errorf("pending = %q, want empty", l.pending)
		}
	})

	t.Run("releases pending buffer after large partial line drains", func(t *testing.T) {
		t.Parallel()

		const largeSize = 1 << 16
		largeLine := strings.Repeat("a", largeSize)

		drainCases := []struct {
			name        string
			finish      string
			wantPending string
			maxCap      int
		}{
			{
				name:   "drains completely",
				finish: "\n",
				maxCap: 0,
			},
			{
				name:        "drains to short tail",
				finish:      "\ntail",
				wantPending: "tail",
				maxCap:      1024,
			},
		}

		for _, dc := range drainCases {
			t.Run(dc.name, func(t *testing.T) {
				t.Parallel()

				l, buf := newLineLogger()

				if _, err := l.Write([]byte(largeLine)); err != nil {
					t.Fatalf("Write(large line) returned unexpected error: %v", err)
				}
				if cap(l.pending) < largeSize {
					t.Fatalf("cap(pending) after large partial write = %d, want at least %d", cap(l.pending), largeSize)
				}

				if _, err := l.Write([]byte(dc.finish)); err != nil {
					t.Fatalf("Write(%q) returned unexpected error: %v", dc.finish, err)
				}

				if got := buf.String(); got != largeLine+"\n" {
					t.Errorf("output length = %d (matches want: %t), want large line followed by newline", len(got), got == largeLine+"\n")
				}
				if got := string(l.pending); got != dc.wantPending {
					t.Errorf("pending = %q, want %q", got, dc.wantPending)
				}
				if cap(l.pending) > dc.maxCap {
					t.Errorf("cap(pending) after drain = %d, want at most %d", cap(l.pending), dc.maxCap)
				}
			})
		}
	})
}
