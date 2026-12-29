package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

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
