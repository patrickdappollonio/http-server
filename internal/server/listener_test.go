//go:build !windows

package server

import (
	"bytes"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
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

type panicOnceWriter struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	trigger  string
	panicked bool
}

func (w *panicOnceWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.trigger != "" && !w.panicked && bytes.Contains(p, []byte(w.trigger)) {
		w.panicked = true
		w.mu.Unlock()
		panic("forced log write panic")
	}
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	return n, err
}

func (w *panicOnceWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestListenAndReloadRoutesGzipNoticeAndErrorLogToLogOutput(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(guard) })

	defaultLog := &panicOnceWriter{}
	log.SetOutput(defaultLog)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("finding a free port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()

	logOut := &panicOnceWriter{trigger: `GET "/trigger-error-log"`}
	s := &Server{
		Port:        port,
		Path:        t.TempDir(),
		PathPrefix:  "/",
		ETagMaxSize: "5M",
		GzipEnabled: true,
		LogOutput:   logOut,
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	served := make(chan error, 1)
	go func() { served <- s.ListenAndServe() }()

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	client := &http.Client{Timeout: time.Second}

	ready := false
	for range 100 {
		if resp, err := client.Get("http://" + addr + "/_/health"); err == nil {
			resp.Body.Close()
			ready = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatal("the server never answered requests")
	}

	// LogRequest runs outside Recoverer, so a panic in LogOutput reaches
	// net/http's connection handler and writes through http.Server.ErrorLog.
	if resp, err := client.Get("http://" + addr + "/trigger-error-log"); err == nil {
		resp.Body.Close()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(logOut.String(), "http: panic serving") || strings.Contains(defaultLog.String(), "http: panic serving") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	stopDeadline := time.Now().Add(5 * time.Second)
	stopped := false
	for !stopped && time.Now().Before(stopDeadline) {
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		select {
		case err := <-served:
			if err != nil {
				t.Errorf("ListenAndServe() error = %v, want nil", err)
			}
			stopped = true
		case <-time.After(100 * time.Millisecond):
		}
	}
	if !stopped {
		t.Fatal("the server did not stop after SIGTERM")
	}

	gotLog := logOut.String()
	gotDefault := defaultLog.String()

	if count := strings.Count(gotLog, "Gzip enabled for all requests\n"); count != 1 {
		t.Errorf("LogOutput has %d gzip notices, want 1:\n%s", count, gotLog)
	}
	if strings.Contains(gotDefault, "Gzip enabled for all requests") {
		t.Errorf("default stdlib logger received gzip notice: %q", gotDefault)
	}
	if !strings.Contains(gotLog, "http: panic serving") || !strings.Contains(gotLog, "forced log write panic") {
		t.Errorf("LogOutput did not receive http.Server ErrorLog output:\n%s", gotLog)
	}
	if strings.Contains(gotDefault, "http: panic serving") {
		t.Errorf("default stdlib logger received http.Server ErrorLog output: %q", gotDefault)
	}
}

func TestListenAndServeStopsShutdownWatcherOnBindError(t *testing.T) {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	t.Cleanup(func() { signal.Stop(guard) })

	occupied, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() { occupied.Close() })
	port := occupied.Addr().(*net.TCPAddr).Port

	logOut := &panicOnceWriter{}
	s := &Server{
		Port:        port,
		Path:        t.TempDir(),
		PathPrefix:  "/",
		ETagMaxSize: "5M",
		LogOutput:   logOut,
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}

	err = s.ListenAndServe()
	if err == nil {
		t.Fatalf("ListenAndServe() on occupied port %d returned nil, want error", port)
	}

	time.Sleep(50 * time.Millisecond)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatalf("syscall.Kill(SIGTERM) error = %v", err)
	}
	select {
	case <-guard:
	case <-time.After(time.Second):
		t.Fatal("guard did not receive SIGTERM")
	}
	time.Sleep(50 * time.Millisecond)

	if got := logOut.String(); strings.Contains(got, "Requesting server to stop") {
		t.Errorf("ListenAndServe() left shutdown watcher active after bind error; log = %q", got)
	}
}
