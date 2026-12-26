//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	cmd    *exec.Cmd
	addr   string
	stderr *loggingBuffer
	done   chan struct{}
}

// loggingBuild compiles the program into a temporary directory.
func loggingBuild(t *testing.T) string {
	t.Helper()

	bin := filepath.Join(t.TempDir(), "http-server")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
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

	port := loggingFreePort(t)
	cmd := exec.Command(loggingBuild(t), "--port", strconv.Itoa(port), "--path", t.TempDir())
	cmd.Dir = t.TempDir()
	cmd.Stdout = stdout

	p := &loggingProgram{
		cmd:    cmd,
		addr:   fmt.Sprintf("127.0.0.1:%d", port),
		stderr: &loggingBuffer{},
		done:   make(chan struct{}),
	}
	cmd.Stderr = p.stderr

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
			t.Fatalf("the program never answered requests\nstderr: %s", p.stderr.String())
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
