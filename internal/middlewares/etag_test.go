package middlewares

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"slices"
	"strings"
	"testing"
)

// Test that responses under the size limit receive an ETag header.
func TestEtag_UnderLimitSetsHeader(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello world")
	})
	mw := Etag(true, 64)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	mw(handler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; want %d", rr.Code, http.StatusOK)
	}
	if etag := rr.Header().Get("ETag"); etag == "" {
		t.Error("expected ETag header to be set")
	}
}

// Test that a matching If-None-Match header returns 304 Not Modified.
func TestEtag_IfNoneMatchReturnsNotModified(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "hello world")
	})
	mw := Etag(true, 64)

	// First request to obtain the ETag
	rr1 := httptest.NewRecorder()
	req1 := httptest.NewRequest("GET", "/", nil)
	mw(handler).ServeHTTP(rr1, req1)
	etag := rr1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag from first response")
	}

	// Second request with If-None-Match
	rr2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.Header.Set("If-None-Match", etag)
	mw(handler).ServeHTTP(rr2, req2)

	if rr2.Code != http.StatusNotModified {
		t.Fatalf("status = %d; want %d", rr2.Code, http.StatusNotModified)
	}
	if got := rr2.Header().Get("ETag"); got != etag {
		t.Errorf("ETag = %q; want %q", got, etag)
	}
}

// Test that responses over the size limit do not include an ETag header.
func TestEtag_OverLimitNoHeader(t *testing.T) {
	body := strings.Repeat("a", 20)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, body)
	})
	mw := Etag(true, 10)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/", nil)
	mw(handler).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d; want %d", rr.Code, http.StatusOK)
	}
	if etag := rr.Header().Get("ETag"); etag != "" {
		t.Errorf("unexpected ETag header %q", etag)
	}
}

func TestMatchesEtag(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		known string
		etag  string
		want  bool
	}{
		{name: "exact strong match", known: `"v1"`, etag: `"v1"`, want: true},
		{name: "weak header matches strong etag", known: `W/"v1"`, etag: `"v1"`, want: true},
		{name: "strong header matches weak etag", known: `"v1"`, etag: `W/"v1"`, want: true},
		{name: "weak header matches weak etag", known: `W/"v1"`, etag: `W/"v1"`, want: true},
		{name: "comma-separated list matches weak etag", known: `"v0", W/"v1" , "v2"`, etag: `W/"v1"`, want: true},
		{name: "wildcard matches strong etag", known: `*`, etag: `"v1"`, want: true},
		{name: "wildcard matches weak etag", known: `*`, etag: `W/"v1"`, want: true},
		{name: "non-matching list", known: `"v0", "v2"`, etag: `"v1"`, want: false},
		{name: "empty header", known: ``, etag: `"v1"`, want: false},
		{name: "empty etag does not match empty header", known: ``, etag: ``, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := MatchesEtag(tt.known, tt.etag); got != tt.want {
				t.Errorf("MatchesEtag(%q, %q) = %t, want %t", tt.known, tt.etag, got, tt.want)
			}
		})
	}
}

func TestEtag_WriteHeader(t *testing.T) {
	t.Parallel()

	const body = "hello world"
	const wantBodyETag = `"2aae6c35c94fcfb415dbe95f408b9ce91ee846ed"`

	type interimResponse struct {
		status int
		links  []string
	}

	tests := []struct {
		name        string
		ifNoneMatch string
		handle      func(http.ResponseWriter)
		wantInterim []interimResponse
		wantStatus  int
		wantETag    string
		wantBody    string
	}{
		{
			name: "103 early hints followed by 201 created computes ETag",
			handle: func(w http.ResponseWriter) {
				w.Header().Add("Link", "</style.css>; rel=preload; as=style")
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, body)
			},
			wantInterim: []interimResponse{
				{status: http.StatusEarlyHints, links: []string{"</style.css>; rel=preload; as=style"}},
			},
			wantStatus: http.StatusCreated,
			wantETag:   wantBodyETag,
			wantBody:   body,
		},
		{
			name: "103 early hints followed by implicit 200 body computes ETag",
			handle: func(w http.ResponseWriter) {
				w.Header().Add("Link", "</style.css>; rel=preload; as=style")
				w.WriteHeader(http.StatusEarlyHints)
				_, _ = io.WriteString(w, body)
			},
			wantInterim: []interimResponse{
				{status: http.StatusEarlyHints, links: []string{"</style.css>; rel=preload; as=style"}},
			},
			wantStatus: http.StatusOK,
			wantETag:   wantBodyETag,
			wantBody:   body,
		},
		{
			name:        "103 early hints followed by matching If-None-Match returns 304",
			ifNoneMatch: wantBodyETag,
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, body)
			},
			wantInterim: []interimResponse{
				{status: http.StatusEarlyHints},
			},
			wantStatus: http.StatusNotModified,
			wantETag:   wantBodyETag,
			wantBody:   "",
		},
		{
			name: "103 early hints followed by 404 skips ETag",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, "not found")
			},
			wantInterim: []interimResponse{
				{status: http.StatusEarlyHints},
			},
			wantStatus: http.StatusNotFound,
			wantETag:   "",
			wantBody:   "not found",
		},
		{
			name: "second final WriteHeader while buffering is ignored",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusCreated)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, body)
			},
			wantStatus: http.StatusCreated,
			wantETag:   wantBodyETag,
			wantBody:   body,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(Etag(true, 64)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tt.handle(w)
			})))
			t.Cleanup(srv.Close)

			var gotInterim []interimResponse
			trace := &httptrace.ClientTrace{
				Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
					gotInterim = append(gotInterim, interimResponse{
						status: code,
						links:  slices.Clone(header.Values("Link")),
					})
					return nil
				},
			}

			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), trace), http.MethodGet, srv.URL+"/", nil)
			if err != nil {
				t.Fatalf("http.NewRequestWithContext: %v", err)
			}
			if tt.ifNoneMatch != "" {
				req.Header.Set("If-None-Match", tt.ifNoneMatch)
			}

			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("GET /: %v", err)
			}
			gotBody, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("read response body: %v", err)
			}

			if !slices.EqualFunc(gotInterim, tt.wantInterim, func(got, want interimResponse) bool {
				return got.status == want.status && slices.Equal(got.links, want.links)
			}) {
				t.Errorf("GET / interim responses = %+v, want %+v", gotInterim, tt.wantInterim)
			}
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("GET / status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := resp.Header.Get("ETag"); got != tt.wantETag {
				t.Errorf("GET / ETag = %q, want %q", got, tt.wantETag)
			}
			if string(gotBody) != tt.wantBody {
				t.Errorf("GET / body = %q, want %q", string(gotBody), tt.wantBody)
			}
		})
	}
}
