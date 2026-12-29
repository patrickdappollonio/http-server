//go:build !windows

package server

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestListenAndServeEndsByDeadlineWhenLogOutputIsStuck(t *testing.T) {
	tests := []struct {
		name         string
		stuckRequest bool
		shutdown     time.Duration
		maxWait      time.Duration
	}{
		{
			name:         "with stuck request",
			stuckRequest: true,
			shutdown:     time.Second,
			maxWait:      3 * time.Second,
		},
		{
			name:     "with only farewell log pending",
			shutdown: 15 * time.Second,
			maxWait:  8 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The test process must survive the stop signal whichever handler sees it first.
			guard := make(chan os.Signal, 1)
			signal.Notify(guard, syscall.SIGTERM)
			t.Cleanup(func() { signal.Stop(guard) })

			oldTimeout := shutdownTimeout
			shutdownTimeout = tt.shutdown
			t.Cleanup(func() { shutdownTimeout = oldTimeout })

			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("finding a free port: %v", err)
			}
			port := l.Addr().(*net.TCPAddr).Port
			l.Close()

			// Nothing ever reads pr, so once the pipe is full every log write blocks.
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatalf("creating the log pipe: %v", err)
			}
			t.Cleanup(func() {
				pr.Close()
				pw.Close()
			})

			s := &Server{Port: port, Path: t.TempDir(), PathPrefix: "/", ETagMaxSize: "5M", LogOutput: pw}
			if err := s.Validate(); err != nil {
				t.Fatalf("validating the server: %v", err)
			}

			served := make(chan error, 1)
			go func() { served <- s.ListenAndServe() }()

			addr := fmt.Sprintf("127.0.0.1:%d", port)
			client := &http.Client{Timeout: time.Second}

			ready := false
			for i := 0; i < 100 && !ready; i++ {
				if resp, err := client.Get("http://" + addr + "/_/health"); err == nil {
					resp.Body.Close()
					ready = true
				} else {
					time.Sleep(50 * time.Millisecond)
				}
			}
			if !ready {
				t.Fatal("the server never answered requests")
			}

			// Let the server finish registering for the stop signal.
			time.Sleep(200 * time.Millisecond)

			// Fill the pipe, then leave a request stuck on its log line.
			pw.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
			chunk := []byte(strings.Repeat("x", 4096))
			for {
				if _, err := pw.Write(chunk); err != nil {
					break
				}
			}
			pw.SetWriteDeadline(time.Time{})

			if tt.stuckRequest {
				stuck, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatalf("connecting to the server: %v", err)
				}
				t.Cleanup(func() { stuck.Close() })
				fmt.Fprint(stuck, "GET /gone HTTP/1.1\r\nHost: localhost\r\n\r\n")
				time.Sleep(200 * time.Millisecond)
			}

			stopped := time.Now()
			syscall.Kill(os.Getpid(), syscall.SIGTERM)

			closed := false
			for time.Since(stopped) < 3*time.Second && !closed {
				conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if err != nil {
					closed = true
					break
				}
				conn.Close()
				time.Sleep(50 * time.Millisecond)
			}
			if !closed {
				t.Errorf("the server still accepted connections 3s after the stop signal")
			}

			select {
			case <-served:
				if took := time.Since(stopped); took > tt.maxWait {
					t.Errorf("the server ended %s after the stop signal, want within %s", took, tt.maxWait)
				}
			case <-time.After(tt.maxWait):
				t.Errorf("the server did not end within %s of the stop signal", tt.maxWait)
			}
		})
	}
}
