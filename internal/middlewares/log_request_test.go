package middlewares

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestLogRequestLine(t *testing.T) {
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
		{name: "token in the token parameter", target: "/a?token=" + long, want: `GET "/a?token=REDACTED" -- 200`, wantAtMost: 50},
		{name: "token in the token parameter and in the path", target: "/" + half + "/a?token=" + half, want: `GET "/REDACTED/a?token=REDACTED" -- 200`, wantAtMost: 35},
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
