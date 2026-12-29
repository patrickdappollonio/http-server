package middlewares

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestGzipContentTypeFilter(t *testing.T) {
	payload := bytes.Repeat([]byte("compressible-payload-"), 200)

	tests := []struct {
		name         string
		contentType  string
		wantCompress bool
	}{
		{name: "png", contentType: "image/png", wantCompress: false},
		{name: "png uppercase with params", contentType: "IMAGE/PNG; charset=utf-8", wantCompress: false},
		{name: "gif", contentType: "image/gif", wantCompress: false},
		{name: "webp", contentType: "image/webp", wantCompress: false},
		{name: "avif", contentType: "image/avif", wantCompress: false},
		{name: "heic", contentType: "image/heic", wantCompress: false},
		{name: "heif", contentType: "image/heif", wantCompress: false},
		{name: "apng", contentType: "image/apng", wantCompress: false},
		{name: "jpeg", contentType: "image/jpeg", wantCompress: false},
		{name: "woff2", contentType: "font/woff2", wantCompress: false},
		{name: "woff", contentType: "font/woff", wantCompress: false},
		{name: "video", contentType: "video/mp4", wantCompress: false},
		{name: "audio", contentType: "audio/mpeg", wantCompress: false},
		{name: "zip", contentType: "application/zip", wantCompress: false},
		{name: "svg", contentType: "image/svg+xml", wantCompress: true},
		{name: "svg with charset", contentType: "image/svg+xml; charset=utf-8", wantCompress: true},
		{name: "plain text", contentType: "text/plain; charset=utf-8", wantCompress: true},
		{name: "html", contentType: "text/html; charset=utf-8", wantCompress: true},
		{name: "json", contentType: "application/json; charset=utf-8", wantCompress: true},
		{name: "xml", contentType: "application/xml; charset=utf-8", wantCompress: true},
		{name: "javascript", contentType: "text/javascript; charset=utf-8", wantCompress: true},
	}

	for _, tt := range tests {
		for _, coding := range []string{"gzip", "zstd"} {
			t.Run(tt.name+" "+coding, func(t *testing.T) {
				handler := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", tt.contentType)
					w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
					w.Header().Set("ETag", `"v1"`)
					w.WriteHeader(http.StatusOK)
					if r.Method != http.MethodHead {
						_, _ = w.Write(payload)
					}
				}))

				wantEncoding := ""
				wantETag := `"v1"`
				if tt.wantCompress {
					wantEncoding = coding
					wantETag = `"v1-` + coding + `"`
				}

				for _, method := range []string{http.MethodGet, http.MethodHead} {
					req := httptest.NewRequestWithContext(t.Context(), method, "/asset", nil)
					req.Header.Set("Accept-Encoding", coding)
					rr := httptest.NewRecorder()

					handler.ServeHTTP(rr, req)

					if rr.Code != http.StatusOK {
						t.Fatalf("%s status = %d, want 200", method, rr.Code)
					}
					if got := rr.Header().Get("Content-Encoding"); got != wantEncoding {
						t.Errorf("%s Content-Encoding = %q, want %q", method, got, wantEncoding)
					}
					if got := rr.Header().Get("ETag"); got != wantETag {
						t.Errorf("%s ETag = %q, want %q", method, got, wantETag)
					}
					if method == http.MethodGet && !tt.wantCompress && !bytes.Equal(rr.Body.Bytes(), payload) {
						t.Errorf("GET uncompressed body length = %d, want %d", rr.Body.Len(), len(payload))
					}
					if method == http.MethodHead && rr.Body.Len() != 0 {
						t.Errorf("HEAD body length = %d, want 0", rr.Body.Len())
					}
				}
			})
		}
	}
}

func TestGzipHeadDiscardsBody(t *testing.T) {
	smallHTML := []byte("<html><body>directory</body></html>")
	largeHTML := bytes.Repeat([]byte("<li>directory-entry</li>"), 150)
	incompressible := bytes.Repeat([]byte("\x89PNG"), 600)
	boundaryBody := bytes.Repeat([]byte("a"), 2048)
	notFoundBody := []byte("404 not found")

	tests := []struct {
		name              string
		statusCode        int
		contentType       string
		contentLength     string
		body              []byte
		acceptEncoding    string
		withEtag          bool
		wantEncoding      string
		wantContentType   string
		wantContentLength string
	}{
		{name: "small generated page with gzip", contentType: "text/html; charset=utf-8", body: smallHTML, acceptEncoding: "gzip", withEtag: true, wantContentType: "text/html; charset=utf-8", wantContentLength: "35"},
		{name: "small generated page with zstd", contentType: "text/html; charset=utf-8", body: smallHTML, acceptEncoding: "zstd", withEtag: true, wantContentType: "text/html; charset=utf-8", wantContentLength: "35"},
		{name: "small generated page without compression", contentType: "text/html; charset=utf-8", body: smallHTML, withEtag: true, wantContentType: "text/html; charset=utf-8", wantContentLength: "35"},
		{name: "large generated page with gzip", contentType: "text/html; charset=utf-8", body: largeHTML, acceptEncoding: "gzip", withEtag: true, wantEncoding: "gzip", wantContentType: "text/html; charset=utf-8"},
		{name: "large generated page with zstd", contentType: "text/html; charset=utf-8", body: largeHTML, acceptEncoding: "zstd", withEtag: true, wantEncoding: "zstd", wantContentType: "text/html; charset=utf-8"},
		{name: "large generated page without compression", contentType: "text/html; charset=utf-8", body: largeHTML, withEtag: true, wantContentType: "text/html; charset=utf-8"},
		{name: "incompressible generated page with gzip", contentType: "image/png", body: incompressible, acceptEncoding: "gzip", wantContentType: "image/png"},
		{name: "chunked generated page without etag", contentType: "text/html; charset=utf-8", body: smallHTML, acceptEncoding: "gzip", wantContentType: "text/html; charset=utf-8", wantContentLength: "35"},
		{name: "uncompressed buffer-boundary page sets Content-Length", contentType: "image/png", body: boundaryBody, acceptEncoding: "gzip", wantContentType: "image/png", wantContentLength: "2048"},
		{name: "error body without Content-Type with gzip", statusCode: http.StatusNotFound, body: notFoundBody, acceptEncoding: "gzip", wantContentType: "text/plain; charset=utf-8", wantContentLength: "13"},
		{name: "error body without Content-Type with zstd", statusCode: http.StatusNotFound, body: notFoundBody, acceptEncoding: "zstd", wantContentType: "text/plain; charset=utf-8", wantContentLength: "13"},
		{name: "error body without Content-Type without compression", statusCode: http.StatusNotFound, body: notFoundBody, wantContentType: "text/plain; charset=utf-8", wantContentLength: "13"},
		{name: "explicit Content-Length smaller than minSize is preserved", contentType: "text/plain; charset=utf-8", contentLength: "5", body: []byte("hello"), acceptEncoding: "gzip", wantContentType: "text/plain; charset=utf-8", wantContentLength: "5"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wantStatus := tt.statusCode
			if wantStatus == 0 {
				wantStatus = http.StatusOK
			}

			var logged bytes.Buffer
			inner := http.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				if tt.contentLength != "" {
					w.Header().Set("Content-Length", tt.contentLength)
				}
				w.WriteHeader(wantStatus)
				_, _ = w.Write(tt.body)
			}))
			if tt.withEtag {
				inner = Etag(true, 1<<20)(inner)
			}
			handler := LogRequest(&logged, `{http_method} "{url}" ({status_code}; {bytes_written} bytes)`)(Gzip(inner))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/dir/", nil)
			if tt.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tt.acceptEncoding)
			}
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if rr.Code != wantStatus {
				t.Fatalf("HEAD /dir/ status = %d, want %d", rr.Code, wantStatus)
			}
			if rr.Body.Len() != 0 {
				t.Errorf("HEAD /dir/ body length = %d, want 0", rr.Body.Len())
			}
			if got := rr.Header().Get("Content-Encoding"); got != tt.wantEncoding {
				t.Errorf("HEAD /dir/ Content-Encoding = %q, want %q", got, tt.wantEncoding)
			}
			if got := rr.Header().Get("Content-Type"); got != tt.wantContentType {
				t.Errorf("HEAD /dir/ Content-Type = %q, want %q", got, tt.wantContentType)
			}
			if got := rr.Header().Get("Content-Length"); got != tt.wantContentLength {
				t.Errorf("HEAD /dir/ Content-Length = %q, want %q", got, tt.wantContentLength)
			}
			wantLog := `HEAD "/dir/" (` + strconv.Itoa(wantStatus) + `; 0 bytes)`
			if got := strings.TrimSpace(logged.String()); got != wantLog {
				t.Errorf("HEAD /dir/ log = %q, want %q", got, wantLog)
			}
		})
	}
}

func TestGzipNotModifiedETag(t *testing.T) {
	tests := []struct {
		name           string
		acceptEncoding string
		ifNoneMatch    string
		handlerStatus  int
		handlerETag    string
		wantStatus     int
		wantETag       string
	}{
		{
			name:           "304 without ETag stays empty for gzip",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			wantStatus:     http.StatusNotModified,
			wantETag:       "",
		},
		{
			name:           "304 without ETag stays empty for zstd",
			acceptEncoding: "zstd",
			ifNoneMatch:    `"v1-zstd"`,
			handlerStatus:  http.StatusNotModified,
			wantStatus:     http.StatusNotModified,
			wantETag:       "",
		},
		{
			name:           "304 does not match compressed ETag as substring for gzip",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"v1-gzip"extra, "v1"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1"`,
		},
		{
			name:           "304 does not match compressed ETag as substring for zstd",
			acceptEncoding: "zstd",
			ifNoneMatch:    `"v1-zstd"extra, "v1"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1"`,
		},
		{
			name:           "304 rewrites matching gzip ETag",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1-gzip"`,
		},
		{
			name:           "304 rewrites matching zstd ETag",
			acceptEncoding: "zstd",
			ifNoneMatch:    `"v1-zstd"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1-zstd"`,
		},
		{
			name:           "304 rewrites matching weak gzip ETag",
			acceptEncoding: "gzip",
			ifNoneMatch:    `W/"v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1-gzip"`,
		},
		{
			name:           "304 keeps plain ETag when only another compressed ETag matches",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"other-gzip", "v1"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1"`,
		},
		{
			name:           "304 does not fabricate compressed ETag for wildcard gzip",
			acceptEncoding: "gzip",
			ifNoneMatch:    `*, "other-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1"`,
		},
		{
			name:           "304 does not fabricate compressed ETag for wildcard zstd",
			acceptEncoding: "zstd",
			ifNoneMatch:    `*, "other-zstd"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1"`,
		},
		{
			name:           "304 rewrites explicitly listed compressed ETag alongside wildcard",
			acceptEncoding: "gzip",
			ifNoneMatch:    `*, "v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `"v1-gzip"`,
		},
		{
			name:           "non-304 forwards status without rewriting ETag",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"v1-gzip"`,
			handlerStatus:  http.StatusNoContent,
			handlerETag:    `"v1"`,
			wantStatus:     http.StatusNoContent,
			wantETag:       `"v1"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler := Gzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.handlerETag != "" {
					w.Header().Set("ETag", tt.handlerETag)
				}
				w.WriteHeader(tt.handlerStatus)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/asset", nil)
			req.Header.Set("Accept-Encoding", tt.acceptEncoding)
			req.Header.Set("If-None-Match", tt.ifNoneMatch)
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if got := rr.Header().Get("ETag"); got != tt.wantETag {
				t.Errorf("ETag = %q, want %q", got, tt.wantETag)
			}
		})
	}
}
