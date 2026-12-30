package middlewares

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestLogRequestLine(t *testing.T) {
	// A copy of the token parameter in the path is hidden only when the first
	// part of the value is a JSON object that names an algorithm.
	token := func(header string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(header)) + ".e30.c2ln"
	}
	copied := func(header string) string {
		return "/" + token(header) + "/a?token=" + token(header)
	}
	hidden := `GET "/REDACTED/a?token=REDACTED" -- 200`
	inPath := func(header string) string {
		return "/a%3Ftoken=" + token(header)
	}
	const hiddenInPath = `GET "/a?token=REDACTED" -- 200`
	kept := func(header string) string {
		return `GET "/` + token(header) + `/a?token=REDACTED" -- 200`
	}

	tests := []struct {
		name     string
		target   string
		handle   func(http.ResponseWriter)
		want     string
		wantCode int
	}{
		{name: "ordinary request", target: "/docs/a.txt?x=1", want: `GET "/docs/a.txt?x=1" -- 200`},
		{name: "token value hidden", target: "/a?token=secret&x=1", want: `GET "/a?token=REDACTED&x=1" -- 200`},
		{name: "printable text kept", target: "/caf%C3%A9%5Cb", want: `GET "/café\b" -- 200`},
		{name: "new line escaped", target: "/a%0aFORGED", want: `GET "/a\nFORGED" -- 200`},
		{name: "carriage return escaped", target: "/a%0dFORGED", want: `GET "/a\rFORGED" -- 200`},
		{name: "tab escaped", target: "/a%09b", want: `GET "/a\tb" -- 200`},
		{name: "escape character escaped", target: "/a%1b%5b31m", want: `GET "/a\x1b[31m" -- 200`},
		{name: "null escaped", target: "/a%00b", want: `GET "/a\x00b" -- 200`},
		{name: "delete escaped", target: "/a%7fb", want: `GET "/a\x7fb" -- 200`},
		{name: "next line escaped", target: "/a%c2%85b", want: `GET "/a\u0085b" -- 200`},
		{name: "line separator escaped", target: "/a%e2%80%a8b", want: `GET "/a\u2028b" -- 200`},
		{name: "paragraph separator escaped", target: "/a%e2%80%a9b", want: `GET "/a\u2029b" -- 200`},
		{name: "right-to-left override escaped", target: "/a%e2%80%aeb", want: `GET "/a\u202eb" -- 200`},
		{name: "direction isolate escaped", target: "/a%e2%81%a6b", want: `GET "/a\u2066b" -- 200`},
		{name: "zero width space escaped", target: "/a%e2%80%8bb", want: `GET "/a\u200bb" -- 200`},
		{name: "invisible tag character escaped", target: "/a%f3%a0%80%81b", want: `GET "/a\U000e0001b" -- 200`},
		{name: "variation selector escaped", target: "/a%ef%b8%8fb", want: `GET "/a\ufe0fb" -- 200`},
		{name: "invisible filler letter escaped", target: "/a%e3%85%a4b", want: `GET "/a\u3164b" -- 200`},
		{name: "invalid byte escaped", target: "/a%ffb", want: `GET "/a\xffb" -- 200`},
		{name: "cut off character escaped", target: "/a%e2%80b", want: `GET "/a\xe2\x80b" -- 200`},
		{name: "other scripts and symbols kept", target: "/%D9%85%D8%B1%D8%AD%D8%A8%D8%A7-%E6%97%A5%E6%9C%AC-e%CC%81-%F0%9F%98%80%0a", want: `GET "/مرحبا-日本-é-😀\n" -- 200`},
		{name: "replacement character kept", target: "/a%ef%bf%bdb%0a", want: "GET \"/a\ufffdb\\n\" -- 200"},
		{name: "copy hidden when the algorithm name is written with an escape", target: copied(`{"\u0061lg":"HS256"}`), want: hidden},
		{name: "copy hidden when other members surround the algorithm", target: copied(`{"a":[1],"alg":"HS256","b":{"alg":1}}`), want: hidden},
		{name: "copy hidden when the last algorithm of two is a text", target: copied(`{"alg":1,"alg":"HS256"}`), want: hidden},
		{name: "copy kept when the last algorithm of two is not a text", target: copied(`{"alg":"HS256","alg":1}`), want: kept(`{"alg":"HS256","alg":1}`)},
		{name: "copy kept when the algorithm name is in another letter case", target: copied(`{"ALG":"HS256"}`), want: kept(`{"ALG":"HS256"}`)},
		{name: "copy kept when only an object inside names an algorithm", target: copied(`{"a":{"alg":"HS256"}}`), want: kept(`{"a":{"alg":"HS256"}}`)},
		{name: "copy kept when the algorithm is empty", target: copied(`{"alg":""}`), want: kept(`{"alg":""}`)},
		{name: "copy kept when the algorithm is null", target: copied(`{"alg":null}`), want: kept(`{"alg":null}`)},
		{name: "copy kept when the first part is an array", target: copied(`["alg","HS256"]`), want: kept(`["alg","HS256"]`)},
		{name: "copy kept when the first part is null", target: copied(`null`), want: kept(`null`)},
		{name: "copy kept when text follows the object", target: copied(`{"alg":"HS256"}x`), want: kept(`{"alg":"HS256"}x`)},
		{name: "token in the path hidden when a text in its first part holds an opening brace", target: inPath(`{"a":"{","alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden when a text in its first part holds a closing brace", target: inPath(`{"a":"}","alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden when a text in its first part holds a quote", target: inPath(`{"a":"\"","alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden when a text in its first part ends with a backslash", target: inPath(`{"a":"\\","alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden with the spaces its first part starts with", target: inPath(`  {"alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden with the tab and line breaks its first part starts with", target: inPath("\t\r\n" + `{"alg":"HS256"}`), want: hiddenInPath},
		{name: "token in the path hidden without the letters before the space its first part starts with", target: inPath(`ab {"alg":"HS256"}`), want: `GET "/a?token=YWIgREDACTED" -- 200`},
		{
			name:   "first status code kept after second WriteHeader",
			target: "/a",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusCreated)
				w.WriteHeader(http.StatusInternalServerError)
			},
			want:     `GET "/a" -- 201`,
			wantCode: http.StatusCreated,
		},
		{
			name:   "implicit 200 kept after Write and later WriteHeader",
			target: "/a",
			handle: func(w http.ResponseWriter) {
				_, _ = w.Write([]byte("ok"))
				w.WriteHeader(http.StatusInternalServerError)
			},
			want:     `GET "/a" -- 200`,
			wantCode: http.StatusOK,
		},
		{
			name:   "explicit status code kept after Write",
			target: "/a",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte("ok"))
			},
			want:     `GET "/a" -- 201`,
			wantCode: http.StatusCreated,
		},
		{
			name:   "101 switching protocols kept after second WriteHeader",
			target: "/a",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusSwitchingProtocols)
				w.WriteHeader(http.StatusInternalServerError)
			},
			want:     `GET "/a" -- 101`,
			wantCode: http.StatusSwitchingProtocols,
		},
		{name: "query string at parameter limit omits query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 9999) + "a=1", want: `GET "/docs/a.txt" -- 200`},
		{name: "query string above parameter limit omits query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 10005) + "token=secret", want: `GET "/docs/a.txt" -- 200`},
		{name: "query string just below parameter limit logs query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 9998) + "a=1", want: `GET "/docs/a.txt?` + strings.Repeat("a=1&", 9998) + `a=1" -- 200`},
		{name: "token in path still hidden when query string reaches parameter limit", target: "/" + token(`{"alg":"HS256"}`) + "/a?" + strings.Repeat("a=1&", 9999) + "token=" + token(`{"alg":"HS256"}`), want: `GET "/REDACTED/a" -- 200`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			handler := LogRequest(&out, `{http_method} "{url}" -- {status_code}`, "token")(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tt.handle != nil {
						tt.handle(w)
					}
				}),
			)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, tt.target, nil))

			if got := strings.TrimSuffix(out.String(), "\n"); got != tt.want {
				t.Errorf("request line = %q, want %q", got, tt.want)
			}
			if tt.wantCode != 0 && rr.Code != tt.wantCode {
				t.Errorf("response status = %d, want %d", rr.Code, tt.wantCode)
			}
		})
	}
}

func TestLogRequestInformationalStatus(t *testing.T) {
	tests := []struct {
		name     string
		handle   func(http.ResponseWriter)
		wantCode int
		wantLog  string
	}{
		{
			name: "103 early hints followed by 201 created",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusCreated)
			},
			wantCode: http.StatusCreated,
			wantLog:  `GET "/a" -- 201`,
		},
		{
			name: "103 early hints followed by implicit 200 body",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				_, _ = w.Write([]byte("ok"))
			},
			wantCode: http.StatusOK,
			wantLog:  `GET "/a" -- 200`,
		},
		{
			name: "103 early hints followed by 201 and ignored 500",
			handle: func(w http.ResponseWriter) {
				w.WriteHeader(http.StatusEarlyHints)
				w.WriteHeader(http.StatusCreated)
				w.WriteHeader(http.StatusInternalServerError)
			},
			wantCode: http.StatusCreated,
			wantLog:  `GET "/a" -- 201`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			done := make(chan struct{})
			logged := LogRequest(&out, `{http_method} "{url}" -- {status_code}`)(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					tt.handle(w)
				}),
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				logged.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/a", nil)
			if err != nil {
				t.Fatalf("http.NewRequestWithContext: %v", err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("GET /a: %v", err)
			}
			defer resp.Body.Close()
			<-done

			if resp.StatusCode != tt.wantCode {
				t.Errorf("response status = %d, want %d", resp.StatusCode, tt.wantCode)
			}
			if got := strings.TrimSuffix(out.String(), "\n"); got != tt.wantLog {
				t.Errorf("request line = %q, want %q", got, tt.wantLog)
			}
		})
	}
}

func TestLoggingLongTokensUsesLittleMemory(t *testing.T) {
	// The URLs are about as long as the server takes them, so a few visitors
	// at once can ask for this memory many times over.
	const signedStart = "eyJhbGciOiJIUzI1NiJ9.e30." // {"alg":"HS256"} and {}
	long, half := signedStart+strings.Repeat("abcd", 1<<18), signedStart+strings.Repeat("abcd", 1<<17)

	tests := []struct {
		name       string
		target     string
		want       string
		wantAtMost uint64 // MiB
	}{
		{name: "token in the token parameter", target: "/a?token=" + long, want: `GET "/a?token=REDACTED" -- 200`, wantAtMost: 4},
		{name: "token in the token parameter and in the path", target: "/" + half + "/a?token=" + half, want: `GET "/REDACTED/a?token=REDACTED" -- 200`, wantAtMost: 4},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			handler := LogRequest(&out, `{http_method} "{url}" -- {status_code}`, "token")(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}),
			)
			req := httptest.NewRequest(http.MethodGet, tt.target, nil)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			handler.ServeHTTP(httptest.NewRecorder(), req)
			runtime.ReadMemStats(&after)

			if got := strings.TrimSuffix(out.String(), "\n"); got != tt.want {
				t.Errorf("request line = %.200q, want %q", got, tt.want)
			}
			if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > tt.wantAtMost {
				t.Errorf("logging a URL of %d bytes allocated %d MiB, want at most %d MiB", len(tt.target), got, tt.wantAtMost)
			}
		})
	}
}
func TestTokensAlsoFromCachingAndMerging(t *testing.T) {
	const (
		tokA = "eyJhbGciOiJIUzI1NiJ9.e30.aaaa"
		tokB = "eyJhbGciOiJIUzI1NiJ9.e30.bbbb"
		tokC = "eyJhbGciOiJIUzI1NiJ9.e30.cccc"
	)

	requestTokens := func(rawQuery string) *Tokens {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?"+rawQuery, nil)
		return RequestTokens(req)
	}

	t.Run("repeated HideIn and HideInPath reuse decoded path tokens", func(t *testing.T) {
		encodedPath := "/%61" + strings.Repeat("%20", 16<<10) + "token=" + tokA
		tokens := (&Tokens{}).AlsoFrom(encodedPath)

		if got := tokens.HideInPath(encodedPath); !strings.HasSuffix(got, "token=REDACTED") {
			t.Fatalf("HideInPath(encodedPath) = %.80q, want REDACTED suffix", got)
		}

		for _, tc := range []struct {
			name string
			call func() string
			want string
		}{
			{
				name: "HideIn with query only",
				call: func() string { return tokens.HideIn("?other=" + tokA) },
				want: "?other=REDACTED",
			},
			{
				name: "HideInPath with unrelated plain path",
				call: func() string { return tokens.HideInPath("/plain/" + tokA) },
				want: "/plain/REDACTED",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for range 100 {
					if got := tc.call(); got != tc.want {
						t.Fatalf("%s = %q, want %q", tc.name, got, tc.want)
					}
				}
				runtime.ReadMemStats(&after)

				const wantAtMostMiB = 1
				if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > wantAtMostMiB {
					t.Errorf("100 calls to %s allocated %d MiB, want at most %d MiB", tc.name, got, wantAtMostMiB)
				}
			})
		}
	})

	t.Run("HideInPath hides path tokens when path matches AlsoFrom", func(t *testing.T) {
		samePath := "/" + tokA + "/token=" + tokA + "/" + tokB
		tokens := (&Tokens{}).AlsoFrom(samePath)

		for range 2 {
			if got := tokens.HideInPath(samePath); got != "/REDACTED/token=REDACTED/REDACTED" {
				t.Errorf("HideInPath(%q) = %q, want %q", samePath, got, "/REDACTED/token=REDACTED/REDACTED")
			}
		}
		if got := tokens.HideIn("?copy=" + tokA + "&other=" + tokB); got != "?copy=REDACTED&other=REDACTED" {
			t.Errorf("HideIn(query) = %q, want %q", got, "?copy=REDACTED&other=REDACTED")
		}
	})

	t.Run("AlsoFrom resets cached path tokens and leaves In unchanged", func(t *testing.T) {
		tokens := requestTokens("token=" + tokC).AlsoFrom("/first%3Ftoken=" + tokA)

		if got := tokens.HideInPath("/" + tokA + "/" + tokB + "/" + tokC); got != "/REDACTED/"+tokB+"/REDACTED" {
			t.Fatalf("before reset HideInPath = %q, want tokA and tokC hidden", got)
		}
		if tokens.In(tokA) {
			t.Errorf("In(tokA) = true, want false: AlsoFrom must not affect In")
		}

		tokens.AlsoFrom("/second%3Ftoken=" + tokB)

		if got := tokens.HideInPath("/" + tokA + "/" + tokB + "/" + tokC); got != "/"+tokA+"/REDACTED/REDACTED" {
			t.Errorf("after reset HideInPath = %q, want only tokB and tokC hidden", got)
		}
		if got := tokens.HideIn("?a=" + tokA + "&b=" + tokB); got != "?a="+tokA+"&b=REDACTED" {
			t.Errorf("after reset HideIn = %q, want only tokB hidden", got)
		}
		if tokens.In(tokB) {
			t.Errorf("In(tokB) = true, want false: AlsoFrom must not affect In")
		}
	})

	t.Run("merging request and path tokens preserves cached redactions across calls", func(t *testing.T) {
		samePath := "/token=" + tokB + "/" + tokA
		tokens := requestTokens("token=" + tokC).AlsoFrom(samePath)

		if got := tokens.HideInPath(samePath); got != "/token=REDACTED/REDACTED" {
			t.Fatalf("HideInPath(samePath) = %q, want %q", got, "/token=REDACTED/REDACTED")
		}
		if got := tokens.HideIn("/other/" + tokA + "/" + tokB + "/" + tokC + "?q=" + tokB); got != "/other/REDACTED/REDACTED/REDACTED?q=REDACTED" {
			t.Errorf("HideIn(other) = %q, want all three tokens hidden", got)
		}
		if !tokens.In(tokC) {
			t.Errorf("In(tokC) = false, want true")
		}
		if tokens.In(tokA) || tokens.In(tokB) {
			t.Errorf("In(path token) = true, want false")
		}
	})

	t.Run("mixed token header lengths match across dot boundaries", func(t *testing.T) {
		short := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"a"}`)) + ".e30.sig"
		medium1 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","k":"11"}`)) + ".e30.sig1"
		medium2 := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","k":"22"}`)) + ".e30.sig2"
		long := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","kid":"long-header-id"}`)) + ".e30.sig"

		tokens := requestTokens("token=" + long + "&token=" + medium2 + "&token=" + short + "&token=" + medium1 + "&token=" + short)

		for _, tok := range []string{short, medium1, medium2, long} {
			if !tokens.In("prefix/" + tok + "/suffix") {
				t.Errorf("In(prefix/%q/suffix) = false, want true", tok)
			}
			if got := tokens.HideInPath("prefix/" + tok + "/suffix"); got != "prefix/REDACTED/suffix" {
				t.Errorf("HideInPath(prefix/%q/suffix) = %q, want %q", tok, got, "prefix/REDACTED/suffix")
			}
		}

		if !tokens.In("x." + short + "/suffix") {
			t.Errorf("In(x.%q/suffix) = false, want true", short)
		}
		if got := tokens.HideInPath("x." + short + "/suffix"); got != "x.REDACTED/suffix" {
			t.Errorf("HideInPath(x.%q/suffix) = %q, want %q", short, got, "x.REDACTED/suffix")
		}
	})
}

func TestHasTooManyQueryParams(t *testing.T) {
	tests := []struct {
		name     string
		rawQuery string
		want     bool
	}{
		{name: "empty query", rawQuery: "", want: false},
		{name: "short query", rawQuery: "a=1&b=2", want: false},
		{name: "9998 ampersands only", rawQuery: strings.Repeat("&", 9998), want: false},
		{name: "9999 bytes without ampersands", rawQuery: strings.Repeat("a", 9999), want: false},
		{name: "10000 bytes with 9998 ampersands", rawQuery: strings.Repeat("&", 9998) + "ab", want: false},
		{name: "9999 key-value parameters", rawQuery: strings.Repeat("a=1&", 9998) + "a=1", want: false},
		{name: "9999 ampersands only", rawQuery: strings.Repeat("&", 9999), want: true},
		{name: "10000 key-value parameters", rawQuery: strings.Repeat("a=1&", 9999) + "a=1", want: true},
		{name: "well over limit", rawQuery: strings.Repeat("&", 10050), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := HasTooManyQueryParams(tt.rawQuery); got != tt.want {
				t.Errorf("HasTooManyQueryParams(len=%d) = %t, want %t", len(tt.rawQuery), got, tt.want)
			}
		})
	}

	large := strings.Repeat("a=1&", 10050)
	if allocs := testing.AllocsPerRun(20, func() {
		_ = HasTooManyQueryParams(large)
	}); allocs != 0 {
		t.Errorf("HasTooManyQueryParams(len=%d) allocated %.0f times per run, want 0", len(large), allocs)
	}
}

func TestLogRequestHeadLogsZeroBytes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		method            string
		path              string
		handler           http.Handler
		wantStatus        int
		wantContentLength string
		wantContentType   string
		wantBody          string
		wantLog           string
	}{
		{
			name:   "HEAD without Gzip logs 0 bytes and preserves inferred Content-Length",
			method: http.MethodHead,
			path:   "/doc",
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("hello world"))
			}),
			wantStatus:        http.StatusOK,
			wantContentLength: "11",
			wantContentType:   "text/plain; charset=utf-8",
			wantBody:          "",
			wantLog:           `HEAD "/doc" (200; 0 bytes)`,
		},
		{
			name:   "HEAD rejected by middleware before Gzip logs 0 bytes",
			method: http.MethodHead,
			path:   "/secret",
			handler: DisableAccessToFile("/", func(seg string) bool { return seg == "secret" }, http.StatusNotFound)(
				Gzip(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte("should not reach"))
				})),
			),
			wantStatus:        http.StatusNotFound,
			wantContentLength: "14",
			wantContentType:   "text/plain; charset=utf-8",
			wantBody:          "",
			wantLog:           `HEAD "/secret" (404; 0 bytes)`,
		},
		{
			name:   "GET without Gzip logs written bytes",
			method: http.MethodGet,
			path:   "/doc",
			handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("hello world"))
			}),
			wantStatus:        http.StatusOK,
			wantContentLength: "11",
			wantContentType:   "text/plain; charset=utf-8",
			wantBody:          "hello world",
			wantLog:           `GET "/doc" (200; 11 bytes)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer
			done := make(chan struct{})
			logged := LogRequest(&out, `{http_method} "{url}" ({status_code}; {bytes_written} bytes)`)(tt.handler)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				logged.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			req, err := http.NewRequestWithContext(t.Context(), tt.method, srv.URL+tt.path, nil)
			if err != nil {
				t.Fatalf("http.NewRequestWithContext: %v", err)
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("%s %s: %v", tt.method, tt.path, err)
			}
			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("%s %s read body: %v", tt.method, tt.path, err)
			}
			<-done

			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := resp.Header.Get("Content-Length"); got != tt.wantContentLength {
				t.Errorf("Content-Length = %q, want %q", got, tt.wantContentLength)
			}
			if got := resp.Header.Get("Content-Type"); got != tt.wantContentType {
				t.Errorf("Content-Type = %q, want %q", got, tt.wantContentType)
			}
			if string(body) != tt.wantBody {
				t.Errorf("body = %q, want %q", string(body), tt.wantBody)
			}
			if got := strings.TrimSpace(out.String()); got != tt.wantLog {
				t.Errorf("log = %q, want %q", got, tt.wantLog)
			}
		})
	}
}
