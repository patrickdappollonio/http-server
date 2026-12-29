package middlewares

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestDisableAccessToFile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		prefix         string
		path           string
		blockedSegment string
		wantSeen       []string
		wantStatus     int
		wantNext       bool
	}{
		{
			name:       "root path with slash prefix skips empty segment",
			prefix:     "/",
			path:       "/",
			wantSeen:   nil,
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "empty prefix skips leading empty segment",
			prefix:     "",
			path:       "/docs/file.txt",
			wantSeen:   []string{"docs", "file.txt"},
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "empty prefix on root path skips empty segments",
			prefix:     "",
			path:       "/",
			wantSeen:   nil,
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "double slashes and trailing slash skip empty segments",
			prefix:     "/",
			path:       "//docs//sub//file.txt/",
			wantSeen:   []string{"docs", "sub", "file.txt"},
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "subpath prefix with double slash skips empty segment",
			prefix:     "/app/",
			path:       "/app//index.html",
			wantSeen:   []string{"index.html"},
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "dot segment is blocked without calling fn on it",
			prefix:     "/",
			path:       "/docs/./file.txt",
			wantSeen:   []string{"docs"},
			wantStatus: http.StatusNotFound,
			wantNext:   false,
		},
		{
			name:       "dot-dot segment is blocked without calling fn on it",
			prefix:     "/",
			path:       "/docs/../secret",
			wantSeen:   []string{"docs"},
			wantStatus: http.StatusNotFound,
			wantNext:   false,
		},
		{
			name:           "blocked segment stops before calling next",
			prefix:         "/",
			path:           "/docs/.http-server/file.txt",
			blockedSegment: ".http-server",
			wantSeen:       []string{"docs", ".http-server"},
			wantStatus:     http.StatusNotFound,
			wantNext:       false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var seen []string
			nextCalled := false
			spy := func(segment string) bool {
				seen = append(seen, segment)
				return tt.blockedSegment != "" && segment == tt.blockedSegment
			}
			handler := DisableAccessToFile(tt.prefix, spy, http.StatusNotFound)(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					nextCalled = true
					w.WriteHeader(http.StatusOK)
				}),
			)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if slices.Contains(seen, "") {
				t.Errorf("DisableAccessToFile(%q, fn) called fn(\"\") for %q; seen = %q", tt.prefix, tt.path, seen)
			}
			if !slices.Equal(seen, tt.wantSeen) {
				t.Errorf("DisableAccessToFile(%q, fn) saw segments %q for %q, want %q", tt.prefix, seen, tt.path, tt.wantSeen)
			}
			if rr.Code != tt.wantStatus {
				t.Errorf("DisableAccessToFile(%q) status for %q = %d, want %d", tt.prefix, tt.path, rr.Code, tt.wantStatus)
			}
			if nextCalled != tt.wantNext {
				t.Errorf("DisableAccessToFile(%q) called next for %q = %t, want %t", tt.prefix, tt.path, nextCalled, tt.wantNext)
			}
		})
	}
}
