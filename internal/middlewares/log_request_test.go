package middlewares

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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
