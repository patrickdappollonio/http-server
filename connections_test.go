//go:build !windows

package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const visitorRequest = "GET /_/health HTTP/1.1\r\nHost: localhost\r\n\r\n"

// visitorConnect opens a connection to the program for the length of the test.
func visitorConnect(t *testing.T, p *loggingProgram) net.Conn {
	t.Helper()

	conn, err := net.DialTimeout("tcp", p.addr, time.Second)
	if err != nil {
		t.Fatalf("connecting to the program: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// visitorSend writes text and, for each answer expected, reads one.
func visitorSend(t *testing.T, conn net.Conn, text string, answers int) {
	t.Helper()

	if _, err := io.WriteString(conn, text); err != nil {
		t.Fatalf("sending %q: %v", text, err)
	}

	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	answer := bufio.NewReader(conn)
	for range answers {
		resp, err := http.ReadResponse(answer, nil)
		if err != nil {
			t.Fatalf("reading the answer: %v", err)
		}
		if _, err := io.Copy(io.Discard, resp.Body); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("answer = %d (%v), want 200", resp.StatusCode, err)
		}
	}
}

// wantClosed fails unless the program closes conn within the given time, and
// returns how many bytes it sent before that.
func wantClosed(t *testing.T, conn net.Conn, within time.Duration) int64 {
	t.Helper()

	conn.SetReadDeadline(time.Now().Add(within))
	n, err := io.Copy(io.Discard, conn)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("the connection was still open after %s", within)
	}
	return n
}

// wantDisconnected fails unless the program closes conn within the given time
// without sending anything.
func wantDisconnected(t *testing.T, conn net.Conn, within time.Duration) {
	t.Helper()

	if n := wantClosed(t, conn, within); n > 0 {
		t.Errorf("the program sent %d bytes nobody asked for", n)
	}
}

func TestConnectionsWithoutARequestAreClosed(t *testing.T) {
	bin := loggingBuildWithInit(t, fmt.Sprintf(
		"requestTimeout, idleTimeout = %d, %d", time.Second, 2*time.Second))
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard)

	for name, tt := range map[string]struct {
		send    string
		answers int
	}{
		"nothing sent":                             {"", 0},
		"headers left unfinished":                  {"GET / HTTP/1.1\r\nHost: localhost\r\n", 0},
		"idle after an answer":                     {visitorRequest, 1},
		"second request's headers left unfinished": {visitorRequest + "GET / HTTP/1.1\r\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			conn := visitorConnect(t, p)
			visitorSend(t, conn, tt.send, tt.answers)
			wantDisconnected(t, conn, 5*time.Second)
		})
	}

	t.Run("headers sent a little at a time", func(t *testing.T) {
		t.Parallel()

		conn := visitorConnect(t, p)
		visitorSend(t, conn, "GET / HTTP/1.1\r\n", 0)
		go func() {
			for {
				if _, err := io.WriteString(conn, "X-More: 1\r\n"); err != nil {
					return
				}
				time.Sleep(100 * time.Millisecond)
			}
		}()
		wantDisconnected(t, conn, 5*time.Second)
	})
}

func TestUnfinishedHeadersAreClosedByDefault(t *testing.T) {
	p := loggingStart(t, io.Discard)

	conn := visitorConnect(t, p)
	visitorSend(t, conn, "GET / HTTP/1.1\r\nHost: localhost\r\n", 0)
	wantDisconnected(t, conn, 15*time.Second)
}

// Some load balancers reuse a connection that has been idle for up to 10
// minutes, and their visitors get an error if the program closed it first.
func TestConnectionsIdleForTenMinutesCanBeReused(t *testing.T) {
	// A minute of the idle limit lasts a second in this build.
	bin := loggingBuildWithInit(t, "idleTimeout /= 60")
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard)

	reused := visitorConnect(t, p)
	visitorSend(t, reused, visitorRequest, 1)
	abandoned := visitorConnect(t, p)
	visitorSend(t, abandoned, visitorRequest, 1)

	time.Sleep(10 * time.Second)
	visitorSend(t, reused, visitorRequest, 1)
	wantDisconnected(t, abandoned, 5*time.Second)
}

func TestUnfinishedBodiesDoNotHoldAConnection(t *testing.T) {
	bin := loggingBuildWithInit(t, fmt.Sprintf(
		"requestTimeout, idleTimeout = %d, %d", time.Second, time.Minute))
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard)

	for name, tt := range map[string]struct {
		header    string
		bodyStart string
	}{
		"content length": {"Content-Length: 100", ""},
		"chunked":        {"Transfer-Encoding: chunked", "64\r\n"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
			headers := method + " /_/health HTTP/1.1\r\nHost: localhost\r\n" + tt.header + "\r\n\r\n"

			t.Run(method+" "+name+" never sent", func(t *testing.T) {
				t.Parallel()

				conn := visitorConnect(t, p)
				visitorSend(t, conn, headers, 0)
				wantClosed(t, conn, 5*time.Second)
			})

			t.Run(method+" "+name+" sent a little at a time", func(t *testing.T) {
				t.Parallel()

				conn := visitorConnect(t, p)
				visitorSend(t, conn, headers+tt.bodyStart, 0)
				go func() {
					for {
						if _, err := io.WriteString(conn, "x"); err != nil {
							return
						}
						time.Sleep(100 * time.Millisecond)
					}
				}()
				wantClosed(t, conn, 5*time.Second)
			})
		}
	}
}

func TestUnfinishedBodyDoesNotHoldBackAStop(t *testing.T) {
	bin := loggingBuildWithInit(t, fmt.Sprintf(
		"requestTimeout, idleTimeout = %d, %d", time.Second, time.Minute))
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard)

	unfinished := visitorConnect(t, p)
	visitorSend(t, unfinished, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n", 0)
	idle := visitorConnect(t, p)
	visitorSend(t, idle, visitorRequest, 1)

	if !p.loggingStop(5 * time.Second) {
		t.Error("the program was still running 5 seconds after the stop signal")
	}
}

// A visitor may need far longer to download a file than to ask for it.
func TestSlowDownloadsAreNotCutOff(t *testing.T) {
	const size = 64 << 20

	served := t.TempDir()
	if err := os.WriteFile(filepath.Join(served, "big.bin"), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}

	bin := loggingBuildWithInit(t, fmt.Sprintf(
		"requestTimeout, idleTimeout = %d, %d", 500*time.Millisecond, 500*time.Millisecond))
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard, "--path", served)

	for name, body := range map[string]io.Reader{
		"request without a body": nil,
		"request with a body":    strings.NewReader("hello"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+p.addr+"/big.bin", body)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET /big.bin: %v", err)
			}
			defer resp.Body.Close()

			// The file is larger than what the system buffers, so the program is
			// still sending during every pause.
			var received int64
			for range 3 {
				time.Sleep(time.Second)
				n, err := io.CopyN(io.Discard, resp.Body, 1<<20)
				received += n
				if err != nil {
					t.Fatalf("the download stopped after %d bytes: %v", received, err)
				}
			}

			n, err := io.Copy(io.Discard, resp.Body)
			if received += n; err != nil || received != size {
				t.Errorf("the download ended after %d bytes with error %v, want all %d", received, err, size)
			}
		})
	}
}

func TestSeveralRequestsOnOneConnectionAreAnswered(t *testing.T) {
	bin := loggingBuildWithInit(t, fmt.Sprintf(
		"requestTimeout, idleTimeout = %d, %d", time.Second, time.Minute))
	p := loggingStartBuilt(t, bin, io.Discard, io.Discard)

	const requestWithBody = "GET /_/health HTTP/1.1\r\nHost: localhost\r\nContent-Length: 5\r\n\r\nhello"

	conn := visitorConnect(t, p)
	visitorSend(t, conn, visitorRequest+requestWithBody+visitorRequest, 3)

	// Longer than a request may take, so a limit left over from the requests
	// above would close the connection.
	time.Sleep(1500 * time.Millisecond)
	visitorSend(t, conn, visitorRequest, 1)
}
