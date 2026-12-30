package server

import (
	"bytes"
	"errors"
	"html/template"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func TestWalkMissingFolderServesCustomNotFoundPage(t *testing.T) {
	t.Parallel()

	const customBody = "custom not found page"

	tests := []struct {
		name             string
		method           string
		folderName       string
		useCustom404     bool
		customStatusCode int
		wantStatus       int
		wantBody         string
		wantLength       string
		wantWarning      string
	}{
		{
			name:         "missing folder serves custom 404 page with default status",
			method:       http.MethodGet,
			folderName:   "gone",
			useCustom404: true,
			wantStatus:   http.StatusNotFound,
			wantBody:     customBody,
			wantLength:   strconv.Itoa(len(customBody)),
			wantWarning:  "attempted to access non-existent path",
		},
		{
			name:             "missing folder serves custom 404 page with custom status code",
			method:           http.MethodGet,
			folderName:       "gone",
			useCustom404:     true,
			customStatusCode: http.StatusGone,
			wantStatus:       http.StatusGone,
			wantBody:         customBody,
			wantLength:       strconv.Itoa(len(customBody)),
			wantWarning:      "attempted to access non-existent path",
		},
		{
			name:         "missing folder on HEAD omits custom 404 body",
			method:       http.MethodHead,
			folderName:   "gone",
			useCustom404: true,
			wantStatus:   http.StatusNotFound,
			wantBody:     "",
			wantLength:   strconv.Itoa(len(customBody)),
			wantWarning:  "attempted to access non-existent path",
		},
		{
			name:         "missing folder without custom 404 page returns default 404 text",
			method:       http.MethodGet,
			folderName:   "gone",
			useCustom404: false,
			wantStatus:   http.StatusNotFound,
			wantBody:     "404 not found",
			wantWarning:  "attempted to access non-existent path",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			parent := t.TempDir()
			served := filepath.Join(parent, "site")
			if err := os.MkdirAll(served, 0o755); err != nil {
				t.Fatalf("failed to create served folder: %v", err)
			}

			var out bytes.Buffer
			s := &Server{
				Port:        5000,
				Path:        served,
				PathPrefix:  "/",
				ETagMaxSize: "5M",
				LogOutput:   &out,
			}
			if tt.useCustom404 {
				pagePath := filepath.Join(parent, "404.html")
				if err := os.WriteFile(pagePath, []byte(customBody), 0o600); err != nil {
					t.Fatalf("failed to write custom 404 page: %v", err)
				}
				s.CustomNotFoundPage = pagePath
				s.CustomNotFoundStatusCode = tt.customStatusCode
			}
			if err := s.Validate(); err != nil {
				t.Fatalf("Validate() error = %v", err)
			}

			req := httptest.NewRequest(tt.method, "/"+tt.folderName+"/", nil)
			rec := httptest.NewRecorder()

			s.walk(tt.folderName, filepath.Join(served, tt.folderName), rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("walk(%q) status = %d, want %d", tt.folderName, rec.Code, tt.wantStatus)
			}
			if rec.Body.String() != tt.wantBody {
				t.Errorf("walk(%q) body = %q, want %q", tt.folderName, rec.Body.String(), tt.wantBody)
			}
			if tt.wantLength != "" && rec.Header().Get("Content-Length") != tt.wantLength {
				t.Errorf("walk(%q) Content-Length = %q, want %q", tt.folderName, rec.Header().Get("Content-Length"), tt.wantLength)
			}
			if !strings.Contains(out.String(), tt.wantWarning) {
				t.Errorf("walk(%q) log = %q, want warning containing %q", tt.folderName, out.String(), tt.wantWarning)
			}
		})
	}
}

func TestWalkOutputRenderErrorAfterStartDoesNotWrite500(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("connection reset by peer")

	tests := []struct {
		name         string
		outputFormat string
		failAfter    int
		wantStatuses []int
		wantInLog    string
	}{
		{
			name:         "plain-list write fails after response starts",
			outputFormat: "plain-list",
			failAfter:    0,
			wantStatuses: nil,
			wantInLog:    "connection reset by peer",
		},
		{
			name:         "json write fails after response starts",
			outputFormat: "json",
			failAfter:    0,
			wantStatuses: nil,
			wantInLog:    "connection reset by peer",
		},
		{
			name:         "terminal write fails after response starts",
			outputFormat: "terminal",
			failAfter:    0,
			wantStatuses: nil,
			wantInLog:    "connection reset by peer",
		},
		{
			name:         "html output format fails before any write",
			outputFormat: "html",
			failAfter:    1000,
			wantStatuses: []int{http.StatusInternalServerError},
			wantInLog:    "error rendering directory listing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			served := t.TempDir()
			if err := os.WriteFile(filepath.Join(served, "notes.txt"), []byte("hello"), 0o600); err != nil {
				t.Fatalf("failed to write test file: %v", err)
			}

			var logged serverLog
			s := &Server{
				Path:       served,
				PathPrefix: "/",
				LogOutput:  &logged,
			}
			w := &failingResponseWriter{failAfter: tt.failAfter, writeErr: writeErr}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?output="+tt.outputFormat, nil)

			s.walk(".", served, w, req)

			if !slices.Equal(w.statuses, tt.wantStatuses) {
				t.Errorf("walk(?output=%s) wrote statuses %v, want %v", tt.outputFormat, w.statuses, tt.wantStatuses)
			}
			if got := logged.String(); !strings.Contains(got, "[WARNING]") || !strings.Contains(got, tt.wantInLog) {
				t.Errorf("walk(?output=%s) logged %q, want warning containing %q", tt.outputFormat, got, tt.wantInLog)
			}
		})
	}
}

func TestWalkDisableDirectoryListServesCustomNotFoundPage(t *testing.T) {
	t.Parallel()

	const customBody = "custom not found page"

	tests := []struct {
		name             string
		method           string
		useCustom404     bool
		customStatusCode int
		wantStatus       int
		wantBody         string
		wantLength       string
	}{
		{
			name:         "disabled listing serves custom 404 page with default status",
			method:       http.MethodGet,
			useCustom404: true,
			wantStatus:   http.StatusNotFound,
			wantBody:     customBody,
			wantLength:   strconv.Itoa(len(customBody)),
		},
		{
			name:             "disabled listing serves custom 404 page with custom status code",
			method:           http.MethodGet,
			useCustom404:     true,
			customStatusCode: http.StatusGone,
			wantStatus:       http.StatusGone,
			wantBody:         customBody,
			wantLength:       strconv.Itoa(len(customBody)),
		},
		{
			name:         "disabled listing on HEAD omits custom 404 body",
			method:       http.MethodHead,
			useCustom404: true,
			wantStatus:   http.StatusNotFound,
			wantBody:     "",
			wantLength:   strconv.Itoa(len(customBody)),
		},
		{
			name:         "disabled listing without custom 404 page returns default 404 text",
			method:       http.MethodGet,
			useCustom404: false,
			wantStatus:   http.StatusNotFound,
			wantBody:     "404 not found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			parent := t.TempDir()
			served := filepath.Join(parent, "site")
			if err := os.MkdirAll(served, 0o755); err != nil {
				t.Fatalf("failed to create served folder: %v", err)
			}
			if err := os.WriteFile(filepath.Join(served, "notes.txt"), []byte("hello"), 0o600); err != nil {
				t.Fatalf("failed to write test file: %v", err)
			}

			var out bytes.Buffer
			s := &Server{
				Port:                 5000,
				Path:                 served,
				PathPrefix:           "/",
				ETagMaxSize:          "5M",
				DisableDirectoryList: true,
				LogOutput:            &out,
			}
			if tt.useCustom404 {
				pagePath := filepath.Join(parent, "404.html")
				if err := os.WriteFile(pagePath, []byte(customBody), 0o600); err != nil {
					t.Fatalf("failed to write custom 404 page: %v", err)
				}
				s.CustomNotFoundPage = pagePath
				s.CustomNotFoundStatusCode = tt.customStatusCode
			}
			if err := s.Validate(); err != nil {
				t.Fatalf("Validate() error = %v", err)
			}

			req := httptest.NewRequestWithContext(t.Context(), tt.method, "/", nil)
			rec := httptest.NewRecorder()

			s.walk(".", served, rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("walk(.) status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if rec.Body.String() != tt.wantBody {
				t.Errorf("walk(.) body = %q, want %q", rec.Body.String(), tt.wantBody)
			}
			if tt.wantLength != "" && rec.Header().Get("Content-Length") != tt.wantLength {
				t.Errorf("walk(.) Content-Length = %q, want %q", rec.Header().Get("Content-Length"), tt.wantLength)
			}
			if out.Len() != 0 {
				t.Errorf("walk(.) logged %q, want no warnings", out.String())
			}
		})
	}
}

func TestTrackingResponseWriterMarksStarted(t *testing.T) {
	t.Parallel()

	writeErr := errors.New("connection reset by peer")

	tests := []struct {
		name        string
		action      func(w *trackingResponseWriter)
		wantStarted bool
	}{
		{
			name:        "1xx informational header does not mark started",
			action:      func(w *trackingResponseWriter) { w.WriteHeader(http.StatusEarlyHints) },
			wantStarted: false,
		},
		{
			name:        "100 continue header does not mark started",
			action:      func(w *trackingResponseWriter) { w.WriteHeader(http.StatusContinue) },
			wantStarted: false,
		},
		{
			name:        "200 header marks started",
			action:      func(w *trackingResponseWriter) { w.WriteHeader(http.StatusOK) },
			wantStarted: true,
		},
		{
			name:        "404 header marks started",
			action:      func(w *trackingResponseWriter) { w.WriteHeader(http.StatusNotFound) },
			wantStarted: true,
		},
		{
			name:        "failed write still marks started",
			action:      func(w *trackingResponseWriter) { _, _ = w.Write([]byte("hi")) },
			wantStarted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			inner := &failingResponseWriter{failAfter: 0, writeErr: writeErr}
			tw := &trackingResponseWriter{ResponseWriter: inner}

			tt.action(tw)

			if tw.started != tt.wantStarted {
				t.Errorf("trackingResponseWriter.started = %v, want %v", tw.started, tt.wantStarted)
			}
		})
	}
}
