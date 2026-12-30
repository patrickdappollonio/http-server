package middlewares

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestNoStoreTokenRedirects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		target             string
		opaque             string
		auth               string
		location           string
		presetCacheControl string
		status             int
		wantCacheControl   string
	}{
		{
			name:             "bearer token header with redirect sets no-store",
			target:           "/",
			auth:             "Bearer secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "whitespace bearer token with non-token redirect leaves cache-control unset",
			target:           "/",
			auth:             "Bearer   ",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "query token with redirect sets no-store",
			target:           "/?token=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "non-first query token with redirect sets no-store",
			target:           "/?page=1&token=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "encoded token query key with redirect sets no-store",
			target:           "/?%74oken=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "empty token query value with non-token redirect leaves cache-control unset",
			target:           "/?token=",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "token query key without equals leaves cache-control unset",
			target:           "/?token",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "invalid percent-encoding in query key leaves cache-control unset",
			target:           "/?%ZZ=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "token-like path without query leaves cache-control unset",
			target:           "/token=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "opaque URL with token query sets no-store",
			target:           "/",
			opaque:           "/target?token=secret",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "opaque URL without token query leaves cache-control unset",
			target:           "/",
			opaque:           "/target?page=1",
			location:         "/next",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "location header with query token sets no-store",
			target:           "/",
			location:         "/next?token=secret",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "location header with encoded token key sets no-store",
			target:           "/",
			location:         "/next?%74oken=secret",
			status:           http.StatusFound,
			wantCacheControl: "no-store",
		},
		{
			name:             "location header with empty token value leaves cache-control unset",
			target:           "/",
			location:         "/next?token=",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "non-token redirect leaves cache-control unset",
			target:           "/",
			location:         "/next?page=1",
			status:           http.StatusFound,
			wantCacheControl: "",
		},
		{
			name:             "token request without location header leaves cache-control unset",
			target:           "/?token=secret",
			status:           http.StatusOK,
			wantCacheControl: "",
		},
		{
			name:               "token redirect overwrites existing cache-control header",
			target:             "/?token=secret",
			location:           "/next",
			presetCacheControl: "public, max-age=3600",
			status:             http.StatusFound,
			wantCacheControl:   "no-store",
		},
		{
			name:               "non-token redirect preserves existing cache-control header",
			target:             "/",
			location:           "/next",
			presetCacheControl: "public, max-age=3600",
			status:             http.StatusFound,
			wantCacheControl:   "public, max-age=3600",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			handler := NoStoreTokenRedirects(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.presetCacheControl != "" {
					w.Header().Set("Cache-Control", tt.presetCacheControl)
				}
				if tt.location != "" {
					w.Header().Set("Location", tt.location)
				}
				w.WriteHeader(tt.status)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil)
			if tt.opaque != "" {
				req.URL = &url.URL{Opaque: tt.opaque}
			}
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if rr.Code != tt.status {
				t.Errorf("NoStoreTokenRedirects(%q) status = %d, want %d", tt.target, rr.Code, tt.status)
			}
			if got := rr.Header().Get("Cache-Control"); got != tt.wantCacheControl {
				t.Errorf("NoStoreTokenRedirects(%q) Cache-Control = %q, want %q", tt.target, got, tt.wantCacheControl)
			}
		})
	}
}
