package middlewares

import (
	"bytes"
	"io"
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
		{name: "plain text with zip filename parameter", contentType: "text/plain; filename=archive.zip", wantCompress: true},
		{name: "malformed parameter", contentType: "text/plain; badparam", wantCompress: false},
		{name: "unterminated quoted parameter", contentType: `text/plain; charset="utf-8`, wantCompress: false},
		{name: "missing type before semicolon", contentType: "; charset=utf-8", wantCompress: false},
		{name: "extra slash in media type", contentType: "text/plain/extra", wantCompress: false},
		{name: "duplicate conflicting parameter", contentType: "text/plain; a=1; a=2", wantCompress: false},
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
			name:           "304 rewrites weak handler ETag matching weak gzip If-None-Match",
			acceptEncoding: "gzip",
			ifNoneMatch:    `W/"v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `W/"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `W/"v1-gzip"`,
		},
		{
			name:           "304 rewrites weak handler ETag matching strong gzip If-None-Match",
			acceptEncoding: "gzip",
			ifNoneMatch:    `"v1-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `W/"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `W/"v1-gzip"`,
		},
		{
			name:           "304 rewrites weak handler ETag matching weak zstd If-None-Match",
			acceptEncoding: "zstd",
			ifNoneMatch:    `W/"v1-zstd"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `W/"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `W/"v1-zstd"`,
		},
		{
			name:           "304 rewrites weak handler ETag matching strong zstd If-None-Match",
			acceptEncoding: "zstd",
			ifNoneMatch:    `"v1-zstd"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `W/"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `W/"v1-zstd"`,
		},
		{
			name:           "304 keeps weak handler ETag for wildcard gzip",
			acceptEncoding: "gzip",
			ifNoneMatch:    `*, "other-gzip"`,
			handlerStatus:  http.StatusNotModified,
			handlerETag:    `W/"v1"`,
			wantStatus:     http.StatusNotModified,
			wantETag:       `W/"v1"`,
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

func TestShouldCompress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		contentType string
		want        bool
	}{
		{name: "empty content type", contentType: "", want: false},
		{name: "malformed parameter", contentType: "text/plain; badparam", want: false},
		{name: "unterminated quote", contentType: `text/plain; charset="utf-8`, want: false},
		{name: "missing type", contentType: "; charset=utf-8", want: false},
		{name: "extra slash", contentType: "text/plain/extra", want: false},
		{name: "duplicate conflicting parameter", contentType: "text/plain; a=1; a=2", want: false},
		{name: "uppercase png with params", contentType: "IMAGE/PNG; charset=utf-8", want: false},
		{name: "zip archive", contentType: "application/zip", want: false},
		{name: "plain text with zip parameter", contentType: "text/plain; filename=archive.zip", want: true},
		{name: "html with charset", contentType: "text/html; charset=utf-8", want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := shouldCompress(tt.contentType); got != tt.want {
				t.Errorf("shouldCompress(%q) = %t, want %t", tt.contentType, got, tt.want)
			}
		})
	}
}

func TestGzipHeadGetParity(t *testing.T) {
	t.Parallel()

	smallText := []byte("hello world!")
	smallHTML := []byte("<html><body>ok</body></html>")
	largeHTML := []byte("<html><body>" + strings.Repeat("<p>compressible-content-block</p>", 120) + "</body></html>")
	largePNG := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte("pngdata"), 400)...)

	tests := []struct {
		name            string
		handler         http.HandlerFunc
		headOmitsZeroCL bool
		wantStatus      int
	}{
		{
			name: "Content-Length set without Content-Type on small body",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(smallText)))
				w.Header().Set("ETag", `"small"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(smallText)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "Content-Length set without Content-Type on large compressible HTML",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(largeHTML)))
				w.Header().Set("ETag", `"html"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(largeHTML)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "Content-Length set without Content-Type on large incompressible PNG",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", strconv.Itoa(len(largePNG)))
				w.Header().Set("ETag", `"png"`)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(largePNG)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "Content-Length >= minSize with no body written on HEAD",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Length", strconv.Itoa(len(largeHTML)))
				w.Header().Set("ETag", `"file"`)
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(largeHTML)
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "Content-Length >= minSize incompressible with no body written on HEAD",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Content-Length", strconv.Itoa(len(largePNG)))
				w.Header().Set("ETag", `"img"`)
				w.WriteHeader(http.StatusOK)
				if r.Method != http.MethodHead {
					_, _ = w.Write(largePNG)
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "small body without Content-Length or Content-Type",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("ETag", `"inferred"`)
				_, _ = w.Write(smallHTML)
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "204 No Content",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("ETag", `"no-content"`)
				w.WriteHeader(http.StatusNoContent)
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "204 No Content with Content-Length header",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Length", "4096")
				w.Header().Set("ETag", `"no-content-cl"`)
				w.WriteHeader(http.StatusNoContent)
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "304 Not Modified with Content-Length header",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Length", "4096")
				w.Header().Set("ETag", `"cached"`)
				w.WriteHeader(http.StatusNotModified)
			},
			wantStatus: http.StatusNotModified,
		},
		{
			name: "empty 200 handler with explicit zero Content-Length",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "0")
				w.WriteHeader(http.StatusOK)
			},
			wantStatus: http.StatusOK,
		},
		{
			name:            "empty 200 handler without WriteHeader or Content-Length",
			handler:         func(http.ResponseWriter, *http.Request) {},
			headOmitsZeroCL: true,
			wantStatus:      http.StatusOK,
		},
	}

	for _, tt := range tests {
		for _, coding := range []string{"", "gzip", "zstd"} {
			name := tt.name
			if coding != "" {
				name += " " + coding
			} else {
				name += " plain"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				srv := httptest.NewServer(Gzip(tt.handler))
				t.Cleanup(srv.Close)

				transport := srv.Client().Transport.(*http.Transport).Clone()
				transport.DisableCompression = true
				client := &http.Client{Transport: transport}

				do := func(method string) (*http.Response, []byte) {
					t.Helper()
					req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+"/item", nil)
					if err != nil {
						t.Fatalf("http.NewRequestWithContext(%s): %v", method, err)
					}
					if coding != "" {
						req.Header.Set("Accept-Encoding", coding)
					}
					resp, err := client.Do(req)
					if err != nil {
						t.Fatalf("%s /item: %v", method, err)
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					if err != nil {
						t.Fatalf("%s /item read body: %v", method, err)
					}
					return resp, body
				}

				getResp, _ := do(http.MethodGet)
				headResp, headBody := do(http.MethodHead)

				if getResp.StatusCode != tt.wantStatus {
					t.Fatalf("GET status = %d, want %d", getResp.StatusCode, tt.wantStatus)
				}
				if headResp.StatusCode != getResp.StatusCode {
					t.Errorf("HEAD status = %d, want %d (GET)", headResp.StatusCode, getResp.StatusCode)
				}
				if len(headBody) != 0 {
					t.Errorf("HEAD body length = %d, want 0", len(headBody))
				}

				for _, header := range []string{"Content-Type", "Content-Encoding", "ETag"} {
					if got, want := headResp.Header.Get(header), getResp.Header.Get(header); got != want {
						t.Errorf("HEAD %s = %q, want %q (GET)", header, got, want)
					}
				}

				switch {
				case getResp.Header.Get("Content-Encoding") != "":
					if got := headResp.Header.Get("Content-Length"); got != "" {
						t.Errorf("HEAD Content-Length on compressed response = %q, want empty", got)
					}
				case tt.headOmitsZeroCL:
					if got := headResp.Header.Get("Content-Length"); got != "" {
						t.Errorf("HEAD Content-Length on empty 200 without Content-Length = %q, want empty", got)
					}
				default:
					if got, want := headResp.Header.Get("Content-Length"), getResp.Header.Get("Content-Length"); got != want {
						t.Errorf("HEAD Content-Length = %q, want %q (GET)", got, want)
					}
				}
			})
		}
	}
}
