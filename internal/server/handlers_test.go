package server

import (
	"bytes"
	"errors"
	"html/template"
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
		tmpl         string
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
			name:         "template fails after zero-length write",
			tmpl:         `{{""}}{{fail}}`,
			failAfter:    1000,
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
			switch {
			case tt.emptyTmpl:
				s.templates = template.New("empty")
			case tt.tmpl != "":
				s.templates, err = template.New("app.tmpl").Funcs(template.FuncMap{
					"fail": func() (string, error) { return "", writeErr },
				}).Parse(tt.tmpl)
				if err != nil {
					t.Fatalf("Parse(%q) error = %v", tt.tmpl, err)
				}
			default:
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
