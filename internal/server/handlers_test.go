package server

import (
	"bytes"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

type failingResponseWriter struct {
	header      http.Header
	statuses    []int
	failAfter   int
	writeCalls  int
	writeErr    error
	wroteTarget bool
}

func (w *failingResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *failingResponseWriter) WriteHeader(code int) {
	w.statuses = append(w.statuses, code)
}

func (w *failingResponseWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	if bytes.Contains(p, []byte("markdown-payload")) {
		w.wroteTarget = true
	}
	if w.wroteTarget || w.writeCalls > w.failAfter {
		return 0, w.writeErr
	}
	return len(p), nil
}

func TestServePageDoesNotWrite500AfterOutputStarted(t *testing.T) {
	writeErr := errors.New("connection reset by peer")

	tests := []struct {
		name         string
		emptyTmpl    bool
		page         []byte
		failAfter    int
		wantStatuses []int
		wantInLog    string
	}{
		{
			name:         "first write returns zero bytes and error",
			failAfter:    0,
			wantStatuses: nil,
			wantInLog:    "connection reset by peer",
		},
		{
			name:         "markdown write fails after template output started",
			page:         []byte("<p>markdown-payload</p>"),
			failAfter:    1000,
			wantStatuses: nil,
			wantInLog:    "connection reset by peer",
		},
		{
			name:         "template fails before any write",
			emptyTmpl:    true,
			wantStatuses: []int{http.StatusInternalServerError},
			wantInLog:    "unable to render directory listing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged serverLog
			s := &Server{Path: t.TempDir(), PathPrefix: "/", LogOutput: &logged}
			var err error
			if tt.emptyTmpl {
				s.templates = template.New("empty")
			} else {
				s.templates, err = s.generateTemplates()
				if err != nil {
					t.Fatalf("generateTemplates error = %v", err)
				}
			}

			w := &failingResponseWriter{failAfter: tt.failAfter, writeErr: writeErr}
			content := map[string]any{
				"DirectoryRootPath": "/",
				"CurrentPath":       "/",
				"IsRoot":            true,
				"ShouldRenderFiles": false,
			}

			s.servePage(content, tt.page, w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))

			if !slices.Equal(w.statuses, tt.wantStatuses) {
				t.Errorf("servePage wrote statuses %v, want %v", w.statuses, tt.wantStatuses)
			}
			if got := logged.String(); !strings.Contains(got, tt.wantInLog) {
				t.Errorf("servePage logged %q, want %q", got, tt.wantInLog)
			}
		})
	}
}

type recordingStringWriter struct {
	bytesWritten  strings.Builder
	stringWritten strings.Builder
	err           error
}

func (w *recordingStringWriter) Write(p []byte) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	return w.bytesWritten.Write(p)
}

func (w *recordingStringWriter) WriteString(s string) (int, error) {
	if w.err != nil {
		return 0, w.err
	}
	return w.stringWritten.WriteString(s)
}

type plainWriter struct {
	buf bytes.Buffer
}

func (w *plainWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func TestTrackingWriter(t *testing.T) {
	writeErr := errors.New("write failed")

	t.Run("empty Write does not mark started", func(t *testing.T) {
		var buf bytes.Buffer
		tw := trackingWriter{w: &buf}

		if n, err := tw.Write(nil); n != 0 || err != nil {
			t.Errorf("Write(nil) = (%d, %v), want (0, nil)", n, err)
		}
		if n, err := tw.Write([]byte{}); n != 0 || err != nil {
			t.Errorf("Write([]byte{}) = (%d, %v), want (0, nil)", n, err)
		}
		if tw.started {
			t.Errorf("trackingWriter.started = true after empty writes, want false")
		}
	})

	t.Run("non-empty Write marks started", func(t *testing.T) {
		var buf bytes.Buffer
		tw := trackingWriter{w: &buf}

		n, err := tw.Write([]byte("hi"))
		if n != 2 || err != nil {
			t.Errorf("Write(%q) = (%d, %v), want (2, nil)", "hi", n, err)
		}
		if !tw.started || buf.String() != "hi" {
			t.Errorf("after Write(%q): started=%v body=%q, want true and %q", "hi", tw.started, buf.String(), "hi")
		}
	})

	t.Run("empty WriteString does not mark started", func(t *testing.T) {
		w := &recordingStringWriter{}
		tw := trackingWriter{w: w}
		sw, ok := io.Writer(&tw).(io.StringWriter)
		if !ok {
			t.Fatal("trackingWriter does not implement io.StringWriter")
		}

		if n, err := sw.WriteString(""); n != 0 || err != nil {
			t.Errorf("WriteString(%q) = (%d, %v), want (0, nil)", "", n, err)
		}
		if tw.started {
			t.Errorf("trackingWriter.started = true after empty WriteString, want false")
		}
	})

	t.Run("non-empty WriteString delegates directly and marks started", func(t *testing.T) {
		w := &recordingStringWriter{}
		tw := trackingWriter{w: w}
		sw, ok := io.Writer(&tw).(io.StringWriter)
		if !ok {
			t.Fatal("trackingWriter does not implement io.StringWriter")
		}

		n, err := sw.WriteString("hello")
		if n != 5 || err != nil {
			t.Errorf("WriteString(%q) = (%d, %v), want (5, nil)", "hello", n, err)
		}
		if !tw.started {
			t.Errorf("trackingWriter.started = false after non-empty WriteString, want true")
		}
		if w.stringWritten.String() != "hello" || w.bytesWritten.Len() != 0 {
			t.Errorf("WriteString wrote string=%q bytes=%q, want string=%q and empty bytes", w.stringWritten.String(), w.bytesWritten.String(), "hello")
		}
	})

	t.Run("non-empty WriteString falls back via io.WriteString and marks started on error", func(t *testing.T) {
		var w plainWriter
		tw := trackingWriter{w: &w}
		sw, ok := io.Writer(&tw).(io.StringWriter)
		if !ok {
			t.Fatal("trackingWriter does not implement io.StringWriter")
		}

		if n, err := sw.WriteString("world"); n != 5 || err != nil || w.buf.String() != "world" || !tw.started {
			t.Errorf("WriteString(%q) = (%d, %v) started=%v body=%q, want (5, nil) true %q", "world", n, err, tw.started, w.buf.String(), "world")
		}

		failing := &recordingStringWriter{err: writeErr}
		twFail := trackingWriter{w: failing}
		swFail, ok := io.Writer(&twFail).(io.StringWriter)
		if !ok {
			t.Fatal("trackingWriter does not implement io.StringWriter")
		}
		if _, err := swFail.WriteString("boom"); !errors.Is(err, writeErr) || !twFail.started {
			t.Errorf("WriteString(%q) error=%v started=%v, want %v and true", "boom", err, twFail.started, writeErr)
		}
	})
}
