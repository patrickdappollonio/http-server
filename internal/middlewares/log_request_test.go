package middlewares

import (
	"bytes"
	"encoding/base64"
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
		name   string
		target string
		want   string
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
		{name: "query string at parameter limit omits query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 9999) + "a=1", want: `GET "/docs/a.txt" -- 200`},
		{name: "query string above parameter limit omits query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 10005) + "token=secret", want: `GET "/docs/a.txt" -- 200`},
		{name: "query string just below parameter limit logs query parameters", target: "/docs/a.txt?" + strings.Repeat("a=1&", 9998) + "a=1", want: `GET "/docs/a.txt?` + strings.Repeat("a=1&", 9998) + `a=1" -- 200`},
		{name: "token in path still hidden when query string reaches parameter limit", target: "/" + token(`{"alg":"HS256"}`) + "/a?" + strings.Repeat("a=1&", 9999) + "token=" + token(`{"alg":"HS256"}`), want: `GET "/REDACTED/a" -- 200`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			handler := LogRequest(&out, `{http_method} "{url}" -- {status_code}`, "token")(
				http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}),
			)
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tt.target, nil))

			if got := strings.TrimSuffix(out.String(), "\n"); got != tt.want {
				t.Errorf("request line = %q, want %q", got, tt.want)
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
