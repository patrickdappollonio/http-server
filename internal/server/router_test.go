package server

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// routerSite is a running server and the log it writes.
type routerSite struct {
	*httptest.Server
	log bytes.Buffer
}

// startRouterSite serves files, given by path and content, with the settings in s.
func startRouterSite(t *testing.T, s *Server, files map[string]string) *routerSite {
	t.Helper()

	if s.Path == "" {
		s.Path = t.TempDir()
	}
	for name, content := range files {
		location := filepath.Join(s.Path, name)
		if err := os.MkdirAll(filepath.Dir(location), 0o755); err != nil {
			t.Fatalf("failed to create directory for %q: %v", name, err)
		}
		if err := os.WriteFile(location, []byte(content), 0o600); err != nil {
			t.Fatalf("failed to write file %q: %v", name, err)
		}
	}

	site := &routerSite{}
	s.LogOutput = &site.log
	if s.PathPrefix == "" {
		s.PathPrefix = "/"
	}
	s.etagMaxSizeBytes = 1 << 20
	if s.CustomNotFoundPage != "" {
		s.Port = 5000
		s.ETagMaxSize = "1M"
		if err := s.Validate(); err != nil {
			t.Fatalf("failed to validate server: %v", err)
		}
	}

	if err := s.LoadRedirectionsIfEnabled(); err != nil {
		t.Fatalf("failed to load redirections: %v", err)
	}

	site.Server = httptest.NewServer(s.router())
	t.Cleanup(site.Close)

	return site
}

// get sends target to the server exactly as written, with optional header lines.
func (site *routerSite) get(t *testing.T, target string, headers ...string) *http.Response {
	t.Helper()

	conn, err := net.Dial("tcp", site.Listener.Addr().String())
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer conn.Close()

	lines := append([]string{"GET " + target + " HTTP/1.1", "Host: files.example", "Connection: close"}, headers...)
	fmt.Fprint(conn, strings.Join(lines, "\r\n")+"\r\n\r\n")

	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("failed to read the answer to %q: %v", target, err)
	}
	res.Body.Close()

	return res
}

// percentEncode writes every byte of text percent-encoded.
func percentEncode(text string) string {
	var b strings.Builder
	for i := range len(text) {
		fmt.Fprintf(&b, "%%%02x", text[i])
	}
	return b.String()
}

func TestRedirectsKeepTokenOnThisSite(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	encoded := percentEncode(token)
	first, second := token[:len(token)/2], token[len(token)/2:]
	broken := first + "%0A" + second
	other := logEscapeToken(t, jwt.MapClaims{"sub": "bob"})

	// A header that decodes to {"alg":"HS256"}, with a signature no key made.
	const unsigned = "eyJhbGciOiJIUzI1NiJ9.e30.c2ln"

	// Go reads no parameter at all from a query with more than 10000 of them.
	tooManyParams := strings.Repeat("&", 10_000)

	tests := []struct {
		name         string
		rule         string
		target       string
		header       string
		noJWT        bool
		wantStatus   int
		wantLocation string
	}{
		{
			name:         "keeping the query off the site drops the token",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "encoded and repeated token parameters are dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?%74oken=" + encoded + "&a=1&token=" + token + "&t%6Fken=other",
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "token sent again under another name is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&session=" + encoded + "&a=1",
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "token captured under another name is dropped",
			rule:         "/go?session=:s&lang=:l https://example.test/x?s=:s&l=:l temporary",
			target:       "/go?lang=en&session=" + token + "&token=" + token,
			wantLocation: "https://example.test/x?s=&l=en",
		},
		{
			name:         "token captured from the path is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + token + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token captured while still encoded is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + url.PathEscape(encoded) + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token from the Authorization header is dropped",
			rule:         "/go?session=:s https://example.test/x?s=:s temporary",
			target:       "/go?session=" + token,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?s=",
		},
		{
			name:         "token from an Authorization header with bearer in small letters is dropped",
			rule:         "/go?session=:s https://example.test/x?s=:s temporary",
			target:       "/go?session=" + token,
			header:       "Authorization: bearer " + token,
			wantLocation: "https://example.test/x?s=",
		},
		{
			name:         "token from an Authorization header with BEARER in capitals and several spaces is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + encoded,
			header:       "Authorization: BEARER   " + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token from an Authorization header with several spaces after Bearer is dropped",
			rule:         "/go?session=:s https://example.test/x?s=:s temporary",
			target:       "/go?session=" + token,
			header:       "Authorization: Bearer   " + token,
			wantLocation: "https://example.test/x?s=",
		},
		{
			name:         "second token parameter sent again under another name is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&token=" + other + "&copy=" + other + "&a=1",
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "token parameter after an empty one, sent again under another name, is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=&token=" + other + "&copy=" + percentEncode(other) + "&a=1",
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "third token parameter with an encoded name, captured from the path, is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + other + "?token=" + token + "&token=x&%74oken=" + other,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token parameter beside the Authorization header, captured under another name, is dropped",
			rule:         "/go?session=:s https://example.test/x?s=:s temporary",
			target:       "/go?session=" + other + "&token=" + other,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?s=",
		},
		{
			name:         "token parameter among too many parameters, sent again under another name, is rejected",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?session=" + token + "&token=" + token + tooManyParams,
			wantStatus:   http.StatusBadRequest,
			wantLocation: "",
		},
		{
			name:         "token parameter among too many parameters, captured from the path, is rejected",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + token + "?token=" + token + tooManyParams,
			wantStatus:   http.StatusBadRequest,
			wantLocation: "",
		},
		{
			name:         "token cut in two captured path parts is dropped",
			rule:         "/go/:a/:b https://example.test/:a:b temporary",
			target:       "/go/" + first + "/" + second + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token cut in two captured parameters is dropped",
			rule:         "/go?a=:a&b=:b https://example.test/x?t=:a:b temporary",
			target:       "/go?a=" + first + "&b=" + second,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?t=",
		},
		{
			name:         "token cut at its dots and joined by the dots of the rule is dropped",
			rule:         "/go/:h/:p/:s https://example.test/x?t=:h.:p.:s temporary",
			target:       "/go/" + strings.ReplaceAll(token, ".", "/") + "?token=" + token,
			wantLocation: "https://example.test/x?t=..",
		},
		{
			name:         "token cut in two encoded parts is dropped",
			rule:         "/go/:a/:b https://example.test/:a:b temporary",
			target:       "/go/" + url.PathEscape(percentEncode(first)) + "/" + url.PathEscape(percentEncode(second)) + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "other captured values go with a token cut in two",
			rule:         "/go/:a/:b?lang=:l https://example.test/:a:b?l=:l temporary",
			target:       "/go/" + first + "/" + second + "?lang=en&token=" + token,
			wantLocation: "https://example.test/?l=",
		},
		{
			name:         "token cut in two captured path parts with a tab between them is dropped",
			rule:         "/go/:a/:b https://example.test/:a:b temporary",
			target:       "/go/" + first + "%09/" + second + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token with a tab inside one captured parameter is dropped",
			rule:         "/go?next=:next https://example.test/x?t=:next temporary",
			target:       "/go?next=" + first + "%09" + second,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?t=",
		},
		{
			name:         "encoded token with tabs inside its escapes is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + url.PathEscape(strings.ReplaceAll(encoded, "%", "%\t")) + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token cut in two captured parameters with a new line between them is dropped",
			rule:         "/go?a=:a&b=:b https://example.test/x?t=:a:b temporary",
			target:       "/go?a=" + first + "%0A&b=%0D" + second + "&token=" + token,
			wantLocation: "https://example.test/x?t=",
		},
		{
			name:         "captured parts with an encoded tab between them are kept",
			rule:         "/go/:a/:b https://example.test/:a:b temporary",
			target:       "/go/" + first + "%2509/" + second + "?token=" + token,
			wantLocation: "https://example.test/" + first + "%2509" + second,
		},
		{
			name:         "captured parts that make no token are kept",
			rule:         "/go/:a/:b https://example.test/:a:b temporary",
			target:       "/go/" + first + "/x" + second + "?token=" + token,
			wantLocation: "https://example.test/" + first + "x" + second,
		},
		{
			name:         "token the rule writes into the destination stays",
			rule:         "/go?! https://example.test/x?token=fixed-by-the-rule temporary",
			target:       "/go?a=1&token=" + token,
			wantLocation: "https://example.test/x?token=fixed-by-the-rule&a=1",
		},
		{
			name:         "token the rule writes stays when the request carries the same value",
			rule:         "/go https://example.test/x?token=fixed-by-the-rule temporary",
			target:       "/go?token=fixed-by-the-rule",
			wantLocation: "https://example.test/x?token=fixed-by-the-rule",
		},
		{
			name:         "full URL naming this site drops the token",
			rule:         "/go?! http://files.example/x temporary",
			target:       "/go?a=1&token=" + token,
			wantLocation: "http://files.example/x?a=1",
		},
		{
			name:         "scheme-relative destination drops the token",
			rule:         "/go?! //example.test/x temporary",
			target:       "/go?a=1&token=" + token,
			wantLocation: "//example.test/x?a=1",
		},
		{
			name:         "captured value naming another site drops the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=https://example.test/x&key=" + token + "&token=" + token,
			wantLocation: "https://example.test/x?key=",
		},
		{
			name:         "captured value used as the whole destination keeps the token for a path on this site",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=/account&key=" + token + "&token=" + token,
			wantLocation: "/account?key=" + token,
		},
		{
			name:         "captured backslashes stay on the site and keep the token",
			rule:         "/s/:splat?key=:key /:splat?key=:key temporary",
			target:       "/s/%5C%5Cother.example?key=" + token + "&token=" + token,
			wantLocation: "/%5Cother.example?key=" + token,
		},
		{
			name:         "backslash behind a dot segment stays on the site and keeps the token",
			rule:         "/s?to=:to&key=:key /:to?key=:key temporary",
			target:       "/s?to=.%2F%5Cother.example&key=" + token + "&token=" + token,
			wantLocation: "/%5Cother.example?key=" + token,
		},
		{
			name:         "captured tab stays on the site and keeps the token",
			rule:         "/s/:splat?key=:key /:splat?key=:key temporary",
			target:       "/s/%09/other.example?key=" + token + "&token=" + token,
			wantLocation: "/%09/other.example?key=" + token,
		},
		{
			name:         "path part sent as the token parameter is kept",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/report.pdf?token=report.pdf",
			wantLocation: "https://example.test/report.pdf",
		},
		{
			name:         "path part sent in the Authorization header is kept",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/report.pdf",
			header:       "Authorization: Bearer report.pdf",
			wantLocation: "https://example.test/report.pdf",
		},
		{
			name:         "value sent as the token parameter and under another name is kept under the other name",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=abc&b=abc",
			wantLocation: "https://example.test/x?a=1&b=abc",
		},
		{
			name:         "token this server refuses, sent again under another name, is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + unsigned + "&b=" + unsigned,
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "off the site without a token",
			rule:         "/go/:id?! https://example.test/:id temporary",
			target:       "/go/7?a=1&b=2",
			wantLocation: "https://example.test/7?a=1&b=2",
		},
		{
			name:         "keeping the query on the site keeps the token",
			rule:         "/old?! /new temporary",
			target:       "/old?a=1&token=" + token,
			wantLocation: "/new?a=1&token=" + token,
		},
		{
			name:         "token captured for this site is kept",
			rule:         "/old?token=:t /new?token=:t temporary",
			target:       "/old?token=" + token,
			wantLocation: "/new?token=" + token,
		},
		{
			name:         "captured dot segments on the site keep the token",
			rule:         "/s?to=:to?! /:to temporary",
			target:       "/s?to=a/../b&token=" + token,
			wantLocation: "/b?token=" + token,
		},
		{
			name:         "without JWT the kept query is unchanged",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=abc",
			noJWT:        true,
			wantLocation: "https://example.test/x?a=1&token=abc",
		},
		{
			name:         "without JWT a captured token parameter is unchanged",
			rule:         "/go?token=:t https://example.test/x?t=:t temporary",
			target:       "/go?token=abc",
			noJWT:        true,
			wantLocation: "https://example.test/x?t=abc",
		},
		{
			name:         "token with a tab inside the captured path is dropped when the query is kept",
			rule:         "/go/:splat?! https://example.test/:splat temporary",
			target:       "/go/" + first + "%09" + second + "?token=" + token,
			wantLocation: "https://example.test/",
		},
		{
			name:         "token with a tab inside a captured parameter is dropped when the query is kept",
			rule:         "/go?next=:next?! https://example.test/x?t=:next temporary",
			target:       "/go?next=" + first + "%09" + second,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?t=",
		},
		{
			name:         "token with a tab sent again under another name is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&session=" + first + "%09" + second + "&a=1",
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "token with a tab under a parameter whose name is badly encoded is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&%zz=" + first + "%09" + second + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token of the Authorization header with a new line under a parameter whose name is badly encoded is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&s%=" + first + "%0D%0A" + second,
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "parameter with a badly encoded name and a tab in its value is kept when it holds no token",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&%zz=" + first + "%09x" + second,
			wantLocation: "https://example.test/x?%25zz=" + first + "%09x" + second,
		},
		{
			name:         "token with a tab right after a percent sign and a digit is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&x=%254" + first + "%09" + second,
			wantLocation: "https://example.test/x?a=1",
		},
		{
			name:         "badly encoded value with a tab is kept when it holds no token",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&x=%zz" + first + "%09y" + second,
			wantLocation: "https://example.test/x?x=%25zz" + first + "%2509y" + second,
		},
		{
			name:         "badly encoded name with a tab is kept when it holds no token",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&%zz" + first + "%09y" + second + "=1",
			wantLocation: "https://example.test/x?%25zz" + first + "%2509y" + second + "=1",
		},
		{
			name:         "value with a tab encoded twice is kept when it holds no token",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?token=" + token + "&x=" + first + "%2509y" + second,
			wantLocation: "https://example.test/x?x=" + first + "%2509y" + second,
		},
		{
			name:         "token with a tab after badly encoded text in a value is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&x=%zz" + first + "%09" + second + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token with a new line before badly encoded text in a value is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&x=" + first + "%0A" + second + "%zz&b=2",
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token with a carriage return after badly encoded text in a name is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&%zz" + first + "%0D" + second + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token with a tab in a badly encoded name that has a value is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&%zz" + first + "%09" + second + "=1&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token with a tab encoded twice in a value is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&x=" + first + "%2509" + second + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token with a new line and a carriage return encoded twice in a name is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&" + first + "%250D%250A" + second + "=1&b=2",
			header:       "Authorization: Bearer " + token,
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "encoded token with a tab encoded twice after badly encoded text is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + token + "&x=%zz" + percentEncode(first) + "%2509" + percentEncode(second) + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "captured path of this site behind a dot segment and a backslash stays on it and keeps the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=/.%2F%5Cother.example&key=" + token + "&token=" + token,
			wantLocation: "/%5Cother.example?key=" + token,
		},
		{
			name:         "captured path of this site behind a tab keeps the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=%09/account&key=" + token + "&token=" + token,
			wantLocation: "/account?key=" + token,
		},
		{
			name:         "captured path of this site keeps the token when the query is kept",
			rule:         "/go?next=:next?! :next temporary",
			target:       "/go?next=/account&a=1&token=" + token,
			wantLocation: "/account?a=1&token=" + token,
		},
		{
			name:         "captured value with a backslash after its slash drops the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=/%5Cother.example&key=" + token + "&token=" + token,
			wantLocation: `/\other.example?key=`,
		},
		{
			name:         "captured value with a tab between two slashes drops the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=/%09/other.example&key=" + token + "&token=" + token,
			wantLocation: "/\t/other.example?key=",
		},
		{
			name:         "captured value with two slashes drops the token",
			rule:         "/go?next=:next?! :next temporary",
			target:       "/go?next=//other.example/x&a=1&token=" + token,
			wantLocation: "//other.example/x?a=1",
		},
		{
			name:         "two captured values that make two slashes together drop the token",
			rule:         "/go?a=:a&b=:b&key=:key :a/:b?key=:key temporary",
			target:       "/go?a=&b=/other.example&key=" + token + "&token=" + token,
			wantLocation: "//other.example?key=",
		},
		{
			name:         "captured value without a leading slash drops the token",
			rule:         "/go?next=:next&key=:key :next?key=:key temporary",
			target:       "/go?next=account&key=" + token + "&token=" + token,
			wantLocation: "/account?key=",
		},
		{
			name:         "token parameter with a new line, sent again without it under another name, is dropped",
			rule:         "/go?! https://example.test/x temporary",
			target:       "/go?a=1&token=" + broken + "&x=" + token + "&y=" + broken + "&b=2",
			wantLocation: "https://example.test/x?a=1&b=2",
		},
		{
			name:         "token parameter with a carriage return, captured without it from the path, is dropped",
			rule:         "/go/:splat https://example.test/:splat temporary",
			target:       "/go/" + token + "?token=" + first + "%0D" + second,
			wantLocation: "https://example.test/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{JWTSigningKey: logEscapeKey}
			if tt.noJWT {
				s.JWTSigningKey = ""
			}
			site := startRouterSite(t, s, map[string]string{"_redirections": tt.rule})

			var headers []string
			if tt.header != "" {
				headers = append(headers, tt.header)
			}
			res := site.get(t, tt.target, headers...)

			wantStatus := tt.wantStatus
			if wantStatus == 0 {
				wantStatus = http.StatusFound
			}
			if res.StatusCode != wantStatus {
				t.Errorf("GET %s answered %d, want %d", tt.target, res.StatusCode, wantStatus)
			}
			if got := res.Header.Get("Location"); got != tt.wantLocation {
				t.Errorf("GET %s redirected to %q, want %q", tt.target, got, tt.wantLocation)
			}
		})
	}
}

func TestRedirectsMeantForThisSiteStayOnIt(t *testing.T) {
	const (
		splat   = "/s/:splat /:splat temporary"
		noRule  = ""
		offSite = "/out/:splat //other.example/:splat temporary"
	)

	// A browser reads a backslash as a slash and skips tabs and new lines, so
	// "/\evil.example", "/\t/evil.example" and "//evil.example" all name the
	// site evil.example. The server resolves dot segments before it answers,
	// which can bring such a start to the front.
	tests := []struct {
		name         string
		rule         string
		target       string
		wantStatus   int
		wantLocation string
	}{
		{name: "index file behind a backslash", rule: noRule, target: "/%5Cevil.example/index.html", wantStatus: 301, wantLocation: "/%5Cevil.example/"},
		{name: "short index file behind a backslash", rule: noRule, target: "/%5Cevil.example/index.htm", wantStatus: 301, wantLocation: "/%5Cevil.example/"},
		{name: "index file behind an encoded slash", rule: noRule, target: "/%5cevil.example%2findex.html", wantStatus: 301, wantLocation: "/%5Cevil.example/"},
		{name: "index file behind a slash and a backslash", rule: noRule, target: "/%2F%5Cevil.example/index.html", wantStatus: 301, wantLocation: "/%5Cevil.example/"},
		{name: "index file behind a tab", rule: noRule, target: "/%09/evil.example/index.html", wantStatus: 301, wantLocation: "/%09/evil.example/"},
		{name: "index file behind a new line", rule: noRule, target: "/%0a/evil.example/index.html", wantStatus: 301, wantLocation: "/%0A/evil.example/"},
		{name: "index file behind a carriage return", rule: noRule, target: "/%0d%5Cevil.example/index.html", wantStatus: 301, wantLocation: "/%0D%5Cevil.example/"},
		{name: "index file behind a dot segment", rule: noRule, target: "/.%2F%5Cevil.example/index.html", wantStatus: 404, wantLocation: ""},
		{name: "index file behind two slashes", rule: noRule, target: "//evil.example/index.html", wantStatus: 301, wantLocation: "/evil.example/"},
		{name: "index file in a folder", rule: noRule, target: "/docs/index.html", wantStatus: 301, wantLocation: "/docs/"},
		{name: "index file in a folder with a space", rule: noRule, target: "/my%20docs/index.html", wantStatus: 301, wantLocation: "/my docs/"},

		{name: "rule capturing backslashes", rule: splat, target: "/s/%5C%5Cevil.example", wantStatus: 302, wantLocation: "/%5Cevil.example"},
		{name: "rule capturing a backslash behind a dot segment", rule: "/q?to=:to /:to temporary", target: "/q?to=.%2F%5Cevil.example", wantStatus: 302, wantLocation: "/%5Cevil.example"},
		{name: "rule capturing a tab", rule: splat, target: "/s/%09/evil.example", wantStatus: 302, wantLocation: "/%09/evil.example"},
		{name: "rule capturing a new line", rule: splat, target: "/s/%0A/evil.example", wantStatus: 302, wantLocation: "/%0A/evil.example"},
		{name: "rule capturing a carriage return", rule: splat, target: "/s/%0D/evil.example", wantStatus: 302, wantLocation: "/%0D/evil.example"},
		{name: "rule capturing a slash and a backslash", rule: splat, target: "/s//%5C%5Cevil.example", wantStatus: 302, wantLocation: "/%5Cevil.example"},
		{name: "rule capturing two slashes", rule: splat, target: "/s//evil.example", wantStatus: 302, wantLocation: "/evil.example"},
		{name: "rule written with a backslash after its slash", rule: `/go /\evil.example/x temporary`, target: "/go", wantStatus: 302, wantLocation: "/%5Cevil.example/x"},
		{name: "rule capturing an ordinary path", rule: splat, target: "/s/docs/my%20file.txt", wantStatus: 302, wantLocation: "/docs/my file.txt"},
		{name: "rule capturing a backslash into the query", rule: "/q?v=:v /find?v=:v temporary", target: "/q?v=a%5Cb", wantStatus: 302, wantLocation: "/find?v=a%5Cb"},

		{name: "rule naming another site", rule: offSite, target: "/out/x", wantStatus: 302, wantLocation: "//other.example/x"},
		{name: "rule naming another site with a captured backslash", rule: offSite, target: "/out/a%5C%5Cb", wantStatus: 302, wantLocation: `//other.example/a\b`},
		{name: "rule naming another site by its full address", rule: "/out/:splat https://other.example/:splat permanent", target: "/out/a/b", wantStatus: 301, wantLocation: "https://other.example/a/b"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			site := startRouterSite(t, &Server{}, map[string]string{"_redirections": tt.rule})

			res := site.get(t, tt.target)

			if res.StatusCode != tt.wantStatus {
				t.Errorf("GET %s answered %d, want %d", tt.target, res.StatusCode, tt.wantStatus)
			}
			if got := res.Header.Get("Location"); got != tt.wantLocation {
				t.Errorf("GET %s redirected to %q, want %q", tt.target, got, tt.wantLocation)
			}
		})
	}
}

func TestRuleSendingTokenOffSiteStopsStartup(t *testing.T) {
	tests := []struct {
		name     string
		rules    string
		noJWT    bool
		wantLine string // empty when the server must start
	}{
		{
			name:     "captured for another site",
			rules:    "# moved\n/old /new permanent\n\n/go?a=1&token=:t https://example.test/?token=:t temporary",
			wantLine: "line 4",
		},
		{
			name:     "captured under another name for this site's own domain",
			rules:    "/go?token=:session http://files.example/x?s=:session temporary",
			wantLine: "line 1",
		},
		{
			name:     "captured for a scheme-relative destination",
			rules:    "/go?token=:t //example.test/:t temporary",
			wantLine: "line 1",
		},
		{
			name:     "captured but not used off the site",
			rules:    "/go?token=:t https://example.test/x temporary",
			wantLine: "line 1",
		},
		{
			name:  "captured for this site",
			rules: "/go?token=:t /new?token=:t temporary",
		},
		{
			name:  "captured for this site by a rule with a backslash after its slash",
			rules: `/go?token=:t /\files.example/x?token=:t temporary`,
		},
		{
			name:  "fixed token value matched for another site",
			rules: "/go?token=abc https://example.test/x temporary",
		},
		{
			name:  "other parameter captured for another site",
			rules: "/go?id=:token https://example.test/:token temporary",
		},
		{
			name:  "captured for another site without JWT",
			rules: "/go?token=:t https://example.test/?token=:t temporary",
			noJWT: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{Path: t.TempDir(), JWTSigningKey: logEscapeKey}
			if tt.noJWT {
				s.JWTSigningKey = ""
			}
			if err := os.WriteFile(filepath.Join(s.Path, "_redirections"), []byte(tt.rules), 0o600); err != nil {
				t.Fatalf("failed to write redirections: %v", err)
			}

			err := s.LoadRedirectionsIfEnabled()

			if tt.wantLine == "" {
				if err != nil {
					t.Errorf("loading %q returned unexpected error: %v", tt.rules, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("loading %q returned no error, want one naming %s", tt.rules, tt.wantLine)
			}
			if !strings.Contains(err.Error(), tt.wantLine+" ") || !strings.Contains(err.Error(), "token") {
				t.Errorf("loading %q returned error %q, want it to name %s and the token", tt.rules, err, tt.wantLine)
			}
		})
	}
}

func TestRedirectLogHidesToken(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	encoded := percentEncode(token)
	broken := token[:len(token)-5] + "%0A" + token[len(token)-5:]
	other := logEscapeToken(t, jwt.MapClaims{"sub": "bob"})
	const temporary = " (status: 302)\n"

	tests := []struct {
		name       string
		rule       string
		target     string
		header     string
		noJWT      bool
		wantStatus int
		want       string
	}{
		{
			name:   "kept on this site",
			rule:   "/old?! /new temporary",
			target: "/old?a=1&token=" + token + "&b=2",
			want:   `REDIR "/old?a=1&token=REDACTED&b=2" -> "/new?a=1&token=REDACTED&b=2"` + temporary,
		},
		{
			name:   "sent off the site",
			rule:   "/go?! https://example.test/x temporary",
			target: "/go?token=" + token + "&a=1",
			want:   `REDIR "/go?token=REDACTED&a=1" -> "https://example.test/x?a=1"` + temporary,
		},
		{
			name:   "encoded and repeated",
			rule:   "/old?! /new temporary",
			target: "/old?%74oken=" + encoded + "&token=other",
			want:   `REDIR "/old?%74oken=REDACTED&token=REDACTED" -> "/new?token=REDACTED&token=REDACTED"` + temporary,
		},
		{
			name:   "under another name and in the path",
			rule:   "/s/:id?session=:s&token=:t /files/:t/:id?s=:s temporary",
			target: "/s/" + encoded + "?session=x" + token + "y&token=" + token,
			want:   `REDIR "/s/REDACTED?session=xREDACTEDy&token=REDACTED" -> "/files/REDACTED/REDACTED?s=xREDACTEDy"` + temporary,
		},
		{
			name:   "encoded twice",
			rule:   "/s/:id /files/:id temporary",
			target: "/s/" + url.PathEscape(encoded) + "?token=" + token,
			want:   `REDIR "/s/REDACTED?token=REDACTED" -> "/files/REDACTED"` + temporary,
		},
		{
			name:   "sent in the Authorization header and in the path",
			rule:   "/s/:id /files/:id temporary",
			target: "/s/" + token,
			header: "Authorization: Bearer " + token,
			want:   `REDIR "/s/REDACTED" -> "/files/REDACTED"` + temporary,
		},
		{
			name:   "sent in an Authorization header with bearer in mixed letters and several spaces, and in the path",
			rule:   "/s/:id?session=:s /files/:id?s=:s temporary",
			target: "/s/" + token + "?session=" + encoded,
			header: "Authorization: bEaReR  " + token,
			want:   `REDIR "/s/REDACTED?session=REDACTED" -> "/files/REDACTED?s=REDACTED"` + temporary,
		},
		{
			name:   "second token parameter sent again under another name and in the path",
			rule:   "/s/:id?! /files/:id temporary",
			target: "/s/" + other + "?token=" + token + "&%74oken=" + other + "&copy=" + percentEncode(other),
			want:   `REDIR "/s/REDACTED?token=REDACTED&%74oken=REDACTED&copy=REDACTED" -> "/files/REDACTED?token=REDACTED&token=REDACTED&copy=REDACTED"` + temporary,
		},
		{
			name:       "token parameter among too many parameters is rejected before redirect logging",
			rule:       "/old?! /new temporary",
			target:     "/old?copy=" + token + "&token=" + token + strings.Repeat("&", 10_000),
			wantStatus: http.StatusBadRequest,
			want:       "[WARNING] >>> rejected request to \"/old\": too many query parameters\n",
		},
		{
			name:   "token parameter without JWT",
			rule:   "/go?token=:t&b=:b https://example.test/x?t=:t&b=:b temporary",
			target: "/go?token=" + token + "&b=" + token,
			noJWT:  true,
			want:   `REDIR "/go?token=REDACTED&b=REDACTED" -> "https://example.test/x?t=REDACTED&b=REDACTED"` + temporary,
		},
		{
			name:   "value that is no signed token, sent as the token parameter and under another name",
			rule:   "/go?token=:t&b=:b https://example.test/x?token=:t&b=:b temporary",
			target: "/go?token=pass%2Bword+1&b=pass%2Bword+1",
			noJWT:  true,
			want:   `REDIR "/go?token=REDACTED&b=pass%2Bword+1" -> "https://example.test/x?token=REDACTED&b=pass%2Bword+1"` + temporary,
		},
		{
			name:   "path sent as the token parameter",
			rule:   "/old/:splat?! /new/:splat temporary",
			target: "/old/report.pdf?token=/old/report.pdf",
			want:   `REDIR "/old/report.pdf?token=REDACTED" -> "/new/report.pdf?token=REDACTED"` + temporary,
		},
		{
			name:   "token value that is part of the hidden mark",
			rule:   "/old?! /new temporary",
			target: "/old?token=RED&token=DACT",
			noJWT:  true,
			want:   `REDIR "/old?token=REDACTED&token=REDACTED" -> "/new?token=REDACTED&token=REDACTED"` + temporary,
		},
		{
			name:   "ordinary redirect",
			rule:   "/old/:splat?! https://example.test/:splat temporary",
			target: "/old/a/b%20c?x=1&tokens=2",
			want:   `REDIR "/old/a/b%20c?x=1&tokens=2" -> "https://example.test/a/b%20c?x=1&tokens=2"` + temporary,
		},
		{
			name:   "token in the path after an encoded question mark, with the rest of the path shown",
			rule:   "/s/:splat /files/:splat temporary",
			target: "/s/a%3Ftoken=eyJhbGciOiJIUzI1NiJ9.e30.c2ln/plan.txt",
			want:   `REDIR "/s/a%3Ftoken=REDACTED/plan.txt" -> "/files/a%3Ftoken=REDACTED/plan.txt"` + temporary,
		},
		{
			name:   "token in the path after an encoded question mark, sent on in a parameter",
			rule:   "/s/:splat /new?from=:splat temporary",
			target: "/s/a%3Ftoken=x.token=eyJhbGciOiJIUzI1NiJ9.e30.c2ln",
			want:   `REDIR "/s/a%3Ftoken=x.token=REDACTED" -> "/new?from=a%3Ftoken%3Dx.token%3DREDACTED"` + temporary,
		},
		{
			name:   "token in the path after an encoded question mark, sent on without the text before it",
			rule:   "/s/:a/:b /files/:b temporary",
			target: "/s/a%3Ftoken=/eyJhbGciOiJIUzI1NiJ9.e30.c2ln",
			want:   `REDIR "/s/a%3Ftoken=/REDACTED" -> "/files/REDACTED"` + temporary,
		},
		{
			name:   "with a new line, sent again without it under another name",
			rule:   "/old?! /new temporary",
			target: "/old?token=" + broken + "&x=" + token + "&y=" + broken,
			want:   `REDIR "/old?token=REDACTED&x=REDACTED&y=REDACTED" -> "/new?token=REDACTED&x=REDACTED&y=REDACTED"` + temporary,
		},
		{
			name:   "with text around it in one token parameter and alone in another",
			rule:   "/old?! /new temporary",
			target: "/old?token=x." + token + ".tail&token=" + token,
			want:   `REDIR "/old?token=REDACTED&token=REDACTED" -> "/new?token=REDACTED&token=REDACTED"` + temporary,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{JWTSigningKey: logEscapeKey}
			if tt.noJWT {
				s.JWTSigningKey = ""
			}
			site := startRouterSite(t, s, map[string]string{"_redirections": tt.rule})

			var headers []string
			if tt.header != "" {
				headers = append(headers, tt.header)
			}
			res := site.get(t, tt.target, headers...)
			site.Close()

			wantStatus := tt.wantStatus
			if wantStatus == 0 {
				wantStatus = http.StatusFound
			}
			if res.StatusCode != wantStatus {
				t.Errorf("GET %s answered %d, want %d", tt.target, res.StatusCode, wantStatus)
			}
			got, _, _ := strings.Cut(site.log.String(), "GET ")
			if got != tt.want {
				t.Errorf("GET %s logged %q, want %q", tt.target, got, tt.want)
			}
		})
	}
}

func TestRequestLogHidesToken(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	encoded := percentEncode(token)
	partlyEncoded := percentEncode(token[:20]) + token[20:]
	broken := token[:len(token)-5] + "%0A" + token[len(token)-5:]
	other := logEscapeToken(t, jwt.MapClaims{"sub": "bob"})
	const passed = `: user: "alice"`

	// The headers decode to {"alg":"HS256"}, to the same behind spaces, and to
	// {"typ":"JWT"}. No key made the signature of unsigned.
	const (
		header       = "eyJhbGciOiJIUzI1NiJ9"
		paddedHeader = "ICAg" + header
		noAlgHeader  = "eyJ0eXAiOiJKV1QifQ"
		unsigned     = header + ".e30.c2ln"
	)

	files := map[string]string{
		"a.txt":                            "hello",
		"docs/" + token + "/a.txt":         "hello",
		"docs/" + partlyEncoded + "/a.txt": "hello",
		"docs/x" + other + "y/a.txt":       "hello",
		"docs/" + token + other + "/a.md":  "hello",
	}

	tests := []struct {
		name        string
		target      string
		header      string
		noJWT       bool
		wantPassed  string // empty when no sign-in is logged
		wantRequest string
	}{
		{
			name:        "token copied into the path",
			target:      "/docs/" + token + "/a.txt?token=" + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token copied into the path encoded",
			target:      "/docs/" + encoded + "/a.txt?token=" + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token copied into the path encoded twice",
			target:      "/docs/" + url.PathEscape(partlyEncoded) + "/a.txt?token=" + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token copied under another name",
			target:      "/a.txt?session=" + token + "&token=" + token + "&x=1",
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?session=REDACTED&token=REDACTED&x=1" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token copied encoded inside a longer value",
			target:      "/a.txt?session=x" + encoded + "y&token=" + token,
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?session=xREDACTEDy&token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token of the Authorization header copied into the path and under another name",
			target:      "/docs/" + token + "/a.txt?session=" + token,
			header:      "Authorization: Bearer " + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?session=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token of an Authorization header with bearer in small letters copied into the path and under another name",
			target:      "/docs/" + token + "/a.txt?session=" + token,
			header:      "Authorization: bearer " + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?session=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token of an Authorization header with BEARER in capitals and several spaces copied under another name",
			target:      "/a.txt?session=" + encoded,
			header:      "Authorization: BEARER    " + token,
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?session=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token of an Authorization header with several spaces after Bearer copied into the path",
			target:      "/docs/" + token + "/a.txt",
			header:      "Authorization: Bearer    " + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "second token parameter copied into the path and under another name",
			target:      "/docs/x" + other + "y/a.txt?token=" + token + "&%74oken=" + other + "&copy=" + other,
			wantPassed:  `JWT auth passed for url "/docs/xREDACTEDy/a.txt"` + passed,
			wantRequest: `GET "/docs/xREDACTEDy/a.txt?copy=REDACTED&token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "tokens of the header and of a parameter side by side in the path",
			target:      "/docs/" + token + other + "/a.md?token=" + other,
			header:      "Authorization: Bearer " + token,
			wantPassed:  `JWT auth passed for url "/docs/REDACTEDREDACTED/a.md"` + passed,
			wantRequest: `GET "/docs/REDACTEDREDACTED/a.md?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token parameter copied under another name without JWT",
			target:      "/a.txt?token=" + token + "&b=" + token,
			noJWT:       true,
			wantRequest: `GET "/a.txt?b=REDACTED&token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token this server refuses, copied under another name",
			target:      "/a.txt?token=" + unsigned + "&x=" + unsigned,
			wantRequest: `GET "/a.txt?token=REDACTED&x=REDACTED" -- HTTP/1.1 401 Unauthorized`,
		},
		{
			name:        "path sent as the token parameter",
			target:      "/a.txt?token=/a.txt",
			wantRequest: `GET "/a.txt?token=REDACTED" -- HTTP/1.1 401 Unauthorized`,
		},
		{
			name:        "path sent as the token parameter beside a token in the Authorization header",
			target:      "/a.txt?token=/a.txt",
			header:      "Authorization: Bearer " + token,
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "part of the path sent as a second token parameter",
			target:      "/docs/" + token + "/a.txt?token=" + token + "&token=docs",
			wantPassed:  `JWT auth passed for url "/docs/REDACTED/a.txt"` + passed,
			wantRequest: `GET "/docs/REDACTED/a.txt?token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "path sent in the Authorization header and under another name",
			target:      "/a.txt?x=/a.txt",
			header:      "Authorization: Bearer /a.txt",
			wantRequest: `GET "/a.txt?x=%2Fa.txt" -- HTTP/1.1 401 Unauthorized`,
		},
		{
			name:        "value that is no signed token, sent as the token parameter and under another name",
			target:      "/a.txt?token=pass%2Bword+1&b=pass%2Bword+1",
			noJWT:       true,
			wantRequest: `GET "/a.txt?b=pass%2Bword+1&token=REDACTED" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "value with two parts",
			target:      "/a.txt?token=" + header + ".e30&x=" + header + ".e30",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=eyJhbGciOiJIUzI1NiJ9.e30" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "value with four parts",
			target:      "/a.txt?token=" + unsigned + ".c2ln&x=" + unsigned + ".c2ln",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=eyJhbGciOiJIUzI1NiJ9.e30.c2ln.c2ln" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "value whose first part is no JSON object",
			target:      "/a.txt?token=abc.e30.c2ln&x=abc.e30.c2ln",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=abc.e30.c2ln" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "value whose first part names no algorithm",
			target:      "/a.txt?token=" + noAlgHeader + ".e30.c2ln&x=" + noAlgHeader + ".e30.c2ln",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=eyJ0eXAiOiJKV1QifQ.e30.c2ln" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "value with a part that is not base64url",
			target:      "/a.txt?token=" + header + ".e~30.c2ln&x=" + header + ".e~30.c2ln",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=eyJhbGciOiJIUzI1NiJ9.e~30.c2ln" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token parameter among too many parameters, copied into the path",
			target:      "/docs/" + token + "/a.txt?token=" + token + strings.Repeat("&", 10_000),
			wantRequest: `GET "/docs/REDACTED/a.txt" -- HTTP/1.1 400 Bad Request`,
		},
		{
			name:        "short token that ends inside the start of a longer one",
			target:      "/a.txt?token=" + paddedHeader + ".pp.ssss&token=" + header + ".pp.ss&x=" + paddedHeader + ".pp.ssx-" + header + ".pp.sss",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=ICAgREDACTEDx-REDACTEDs" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token inside a longer token",
			target:      "/a.txt?token=" + paddedHeader + ".pp.ssss&token=" + header + ".pp.ss&x=" + paddedHeader + ".pp.ssss-" + header + ".pp.ssu",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=REDACTED-REDACTEDu" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "path that starts with a token but not with a longer one that starts the same",
			target:      "/" + header + ".pp.ssb/x?token=" + header + ".pp.ss&token=" + header + ".pp.ssa",
			noJWT:       true,
			wantRequest: `GET "/REDACTEDb/x?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "path that starts with a longer token that starts with a shorter one",
			target:      "/" + header + ".pp.ssab/x?token=" + header + ".pp.ss&token=" + header + ".pp.ssa",
			noJWT:       true,
			wantRequest: `GET "/REDACTEDb/x?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token that begins inside another one and ends after it",
			target:      "/" + paddedHeader + ".pp.ssssu/x?token=" + paddedHeader + ".pp.ss&token=" + header + ".pp.ssss",
			noJWT:       true,
			wantRequest: `GET "/REDACTEDu/x?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "two tokens that overlap",
			target:      "/a.txt?token=" + header + ".pp." + header + "&token=" + header + ".qq.ss&x=1" + header + ".pp." + header + ".qq.ss2",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=1REDACTED2" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token that overlaps a copy of itself",
			target:      "/a.txt?token=" + header + "." + header + "." + header + "&x=1" + header + "." + header + "." + header + "." + header + "2",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=1REDACTED2" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token in the token parameter only",
			target:      "/a.txt?x=1&token=" + token + "&b=2",
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?b=2&token=REDACTED&x=1" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "token in the Authorization header only",
			target:      "/a.txt?x=1&tokens=2",
			header:      "Authorization: Bearer " + token,
			wantPassed:  `JWT auth passed for url "/a.txt"` + passed,
			wantRequest: `GET "/a.txt?tokens=2&x=1" -- HTTP/1.1 200 OK`,
		},
		{
			name:        "no token",
			target:      "/docs/../a.txt?x=1&b=a%20b",
			noJWT:       true,
			wantRequest: `GET "/docs/../a.txt?b=a+b&x=1" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "path with an encoded question mark and the word token shows whole",
			target:      "/a.txt%3Ftoken=/private/plan.txt",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=/private/plan.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "path with an encoded question mark and the word token shows whole beside a token parameter",
			target:      "/a.txt%3Ftoken=/private/plan.txt?x=1&token=" + token,
			wantPassed:  `JWT auth passed for url "/a.txt?token=/private/plan.txt"` + passed,
			wantRequest: `GET "/a.txt?token=/private/plan.txt?token=REDACTED&x=1" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after an encoded question mark, with the rest of the path shown",
			target:      "/a.txt%3Ftoken=" + unsigned + "/private/plan.txt",
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED/private/plan.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path without a question mark",
			target:      "/token=" + unsigned + "/a.txt",
			noJWT:       true,
			wantRequest: `GET "/token=REDACTED/a.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a question mark encoded twice",
			target:      "/a.txt%253Ftoken%253D" + percentEncode(unsigned) + "%252Fplan.txt",
			noJWT:       true,
			wantRequest: `GET "/a.txt%3Ftoken%3DREDACTED%2Fplan.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "tokens in the path after an encoded question mark and an encoded ampersand",
			target:      "/a.txt%3Ftoken=" + unsigned + "%26x=1%26token=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a.txt?token=REDACTED&x=1&token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with a dot after it",
			target:      "/a%3Ftoken=" + unsigned + ".",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED." -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with a file extension after it",
			target:      "/a%3Ftoken=" + unsigned + ".txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with an encoded dot after it",
			target:      "/a%3Ftoken=" + unsigned + "%2E",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED." -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "encoded token in the path with a dot encoded twice after it",
			target:      "/a%253Ftoken%253D" + percentEncode(unsigned) + "%252Etxt/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a%3Ftoken%3DREDACTED%2Etxt/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with a hyphen after it",
			target:      "/a%3Ftoken=" + unsigned + "-/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with an underscore after it",
			target:      "/a%3Ftoken=" + unsigned + "_",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with a space before it",
			target:      "/a%3Ftoken=%20" + unsigned + "/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token= REDACTED/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path with a space written as a plus sign before it, and a dot after it",
			target:      "/a%3Ftoken=+" + unsigned + ".txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=+REDACTED.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "three parts after the word token in the path that are no token show whole",
			target:      "/a%3Ftoken=plan.final.txt/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=plan.final.txt/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "text after the word token and a space in the path shows whole",
			target:      "/a%3Ftoken=%20plan.final.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token= plan.final.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "value in the path whose first part names no algorithm shows whole",
			target:      "/a%3Ftoken=" + noAlgHeader + ".e30.c2ln.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=eyJ0eXAiOiJKV1QifQ.e30.c2ln.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "value in the path with two parts shows whole",
			target:      "/a%3Ftoken=" + header + ".e30/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=eyJhbGciOiJIUzI1NiJ9.e30/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path before the word token shows whole",
			target:      "/" + header + ".e30.eA/a%3Ftoken=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/eyJhbGciOiJIUzI1NiJ9.e30.eA/a?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in a path without the word token shows whole",
			target:      "/a%3Fkey=" + header + ".e30.eA/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?key=eyJhbGciOiJIUzI1NiJ9.e30.eA/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "value in the path right after letters whose first part names no algorithm shows whole",
			target:      "/a%3Ftoken=xy" + noAlgHeader + ".e30.c2ln",
			noJWT:       true,
			wantRequest: `GET "/a?token=xyeyJ0eXAiOiJKV1QifQ.e30.c2ln" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after the word token twice",
			target:      "/a%3Ftoken=token=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a token, a dot and the word token",
			target:      "/a%3Ftoken=" + other + ".token=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED.token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a value with a dot and the word token",
			target:      "/a%3Ftoken=x.token=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=x.token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path right after another one and the word token",
			target:      "/a%3Ftoken=" + other + "token=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path right after another one",
			target:      "/a%3Ftoken=" + other + unsigned + "/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path in quotes",
			target:      "/a%3Ftoken=%22" + unsigned + "%22/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token="REDACTED"/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after the word Bearer",
			target:      "/a%3Ftoken=Bearer%20" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=Bearer REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a dot",
			target:      "/a%3Ftoken=." + unsigned + "/b.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=.REDACTED/b.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a second equals sign",
			target:      "/a%3Ftoken==" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token==REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after a zero width space",
			target:      "/a%3Ftoken=%E2%80%8B" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=\u200bREDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path right after letters",
			target:      "/a%3Ftoken=xy" + unsigned + ".txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=xyREDACTED.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "tokens in later parts of the path",
			target:      "/a%3Ftoken=x/" + unsigned + "/b%26c=" + other + "/d.txt",
			noJWT:       true,
			wantRequest: `GET "/a?token=x/REDACTED/b&c=REDACTED/d.txt" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "encoded token in the path after the word token encoded twice",
			target:      "/a%253F%2574oken%253D%2522" + url.PathEscape(percentEncode(unsigned)) + "%2522",
			noJWT:       true,
			wantRequest: `GET "/a%3F%74oken%3D%22REDACTED%22" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path after an encoded word token and a cut off escape",
			target:      "/a%253Ftoken%253D%254" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a%3Ftoken%3D%4REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path copied under a parameter",
			target:      "/a%3Ftoken=" + unsigned + "?x=" + percentEncode(unsigned),
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED?x=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token parameter with a new line in its signature, copied with and without it",
			target:      "/docs/" + token + "/a.txt?token=" + broken + "&x=" + token + "&y=" + broken,
			wantRequest: `GET "/docs/REDACTED/a.txt?token=REDACTED&x=REDACTED&y=REDACTED" -- HTTP/1.1 401 Unauthorized`,
		},
		{
			name:        "token parameter this server refuses with line breaks in every part, copied with and without them",
			target:      "/a.txt?token=eyJ%0AhbGciOiJIUzI1NiJ9.e%0D30.c2%0D%0Aln&x=" + unsigned + "&y=eyJ%0AhbGciOiJIUzI1NiJ9.e%0D30.c2%0D%0Aln",
			wantRequest: `GET "/a.txt?token=REDACTED&x=REDACTED&y=REDACTED" -- HTTP/1.1 401 Unauthorized`,
		},
		{
			name:        "token parameter copied under another name and before another token in the path",
			target:      "/" + token + "/a%3Ftoken=" + unsigned + "?token=" + token + "&x=" + token,
			noJWT:       true,
			wantRequest: `GET "/REDACTED/a?token=REDACTED?token=REDACTED&x=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path that starts at the second part of another one",
			target:      "/a%3Ftoken=" + header + "." + unsigned,
			noJWT:       true,
			wantRequest: `GET "/a?token=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "token in the path before an encoded question mark and the word token shows whole",
			target:      "/" + header + ".e30.eA/a%253Ftoken=" + unsigned,
			noJWT:       true,
			wantRequest: `GET "/eyJhbGciOiJIUzI1NiJ9.e30.eA/a%3Ftoken=REDACTED" -- HTTP/1.1 404 Not Found`,
		},
		{
			name:        "value in the path whose second part has a length no base64 text has shows whole",
			target:      "/a%3Ftoken=" + header + ".e30ab.c2ln",
			noJWT:       true,
			wantRequest: `GET "/a?token=eyJhbGciOiJIUzI1NiJ9.e30ab.c2ln" -- HTTP/1.1 404 Not Found`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{JWTSigningKey: logEscapeKey}
			if tt.noJWT {
				s.JWTSigningKey = ""
			}
			site := startRouterSite(t, s, files)

			var headers []string
			if tt.header != "" {
				headers = append(headers, tt.header)
			}
			site.get(t, tt.target, headers...)
			site.Close()

			var gotPassed, gotRequest string
			for line := range strings.SplitSeq(site.log.String(), "\n") {
				switch {
				case strings.HasPrefix(line, "JWT auth passed"):
					gotPassed = line
				case strings.HasPrefix(line, "GET "):
					gotRequest, _, _ = strings.Cut(line, " (served in ")
				default:
					for _, secret := range []string{token, encoded, other, unsigned, percentEncode(unsigned)} {
						if strings.Contains(line, secret) {
							t.Errorf("GET %s left a token in the log line %q", tt.target, line)
						}
					}
				}
			}
			if gotPassed != tt.wantPassed {
				t.Errorf("GET %s logged the sign-in as %q, want %q", tt.target, gotPassed, tt.wantPassed)
			}
			if gotRequest != tt.wantRequest {
				t.Errorf("GET %s logged the request as %q, want %q", tt.target, gotRequest, tt.wantRequest)
			}
			for _, secret := range []string{token, other} {
				if strings.Contains(site.log.String(), secret) {
					t.Errorf("GET %s left a token in the log:\n%s", tt.target, site.log.String())
				}
			}
		})
	}
}

func TestManyTokenParametersDoNotSlowTheServer(t *testing.T) {
	// The server compares what a request carries with each of its tokens. An
	// answer in time shows that this work does not grow with the number of
	// tokens times the length of the request. The limit is far above what the
	// answer takes when it does not.
	const limit = 2 * time.Second

	var manyTokens strings.Builder
	for i := range 9900 {
		fmt.Fprintf(&manyTokens, "&token=%x", 0x10000+i)
	}

	// Values with the shape of a signed token, and a text that starts each of
	// them over and over.
	const signedStart = "eyJhbGciOiJIUzI1NiJ9.e30."
	var manySigned strings.Builder
	for i := range 9900 {
		fmt.Fprintf(&manySigned, "&token=%s%x", signedStart, 0x100000+i)
	}
	rules := "/old?! /new temporary\n/go?! https://example.test/x temporary"

	// One such value sent over and over.
	repeated := strings.Repeat("&token="+signedStart+"c2ln", 9900)

	// Values that each hold the shorter ones at their start or at their end:
	// spaces before the JSON object make a longer first part, "ICAg" each.
	var nestedSigned, nestedText strings.Builder
	for i := 1; i <= 260; i++ {
		start := strings.Repeat("ICAg", i) + signedStart
		for _, end := range []string{strings.Repeat("abcd", i), strings.Repeat("abcd", 260-i) + "ab"} {
			nestedSigned.WriteString("&token=" + start + end)
		}
	}
	for range 180 {
		nestedText.WriteString(strings.Repeat("ICAg", 260) + signedStart + strings.Repeat("abcd", 260) + ".")
	}

	// Paths with many signed tokens after the word token.
	var manyInPath strings.Builder
	for i := range 28_000 {
		fmt.Fprintf(&manyInPath, "token=%s%x/", signedStart, 0x10000+i)
	}

	tests := []struct {
		name       string
		target     string
		wantStatus int
	}{
		{name: "file with a long parameter", target: "/a.txt?x=" + strings.Repeat("ab", 200_000) + manyTokens.String(), wantStatus: 401},
		{name: "redirect on this site", target: "/old?x=1" + manyTokens.String(), wantStatus: 302},
		{name: "redirect to another site", target: "/go?x=1" + manyTokens.String(), wantStatus: 302},
		{name: "file with a long parameter and values shaped like signed tokens", target: "/a.txt?x=" + strings.Repeat(signedStart+"10", 15_000) + manySigned.String(), wantStatus: 401},
		{name: "redirect on this site with values shaped like signed tokens", target: "/old?x=1" + manySigned.String(), wantStatus: 302},
		{name: "redirect to another site with values shaped like signed tokens", target: "/go?x=1" + manySigned.String(), wantStatus: 302},
		{name: "file with a long parameter and one signed value repeated", target: "/a.txt?x=" + strings.Repeat(signedStart+"c2ln.", 15_000) + repeated, wantStatus: 401},
		{name: "redirect to another site with one signed value repeated", target: "/go?x=1" + repeated, wantStatus: 302},
		{name: "file with a long parameter and signed values that hold each other", target: "/a.txt?x=" + nestedText.String() + nestedSigned.String(), wantStatus: 401},
		{name: "redirect to another site with signed values that hold each other", target: "/go?x=" + nestedText.String() + nestedSigned.String(), wantStatus: 302},
		{name: "path with many signed tokens after the word token", target: "/" + manyInPath.String(), wantStatus: 401},
		{name: "path with a long text that starts a JSON object everywhere", target: "/token=" + strings.Repeat("e3t7", 250_000) + ".e30.c2ln", wantStatus: 401},
		{name: "path with a long text that ends JSON objects everywhere", target: "/token=" + strings.Repeat("fX19", 250_000) + ".e30.c2ln", wantStatus: 401},
		{name: "path with a long text of quotes and backslashes", target: "/token=" + strings.Repeat("XFxc", 125_000) + strings.Repeat("Ilwi", 125_000) + ".e30.c2ln", wantStatus: 401},
		{name: "path with the word token over and over", target: "/" + strings.Repeat("token=", 170_000), wantStatus: 401},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			site := startRouterSite(t, &Server{JWTSigningKey: logEscapeKey}, map[string]string{"a.txt": "hello", "_redirections": rules})

			start := time.Now()
			res := site.get(t, tt.target)
			took := time.Since(start)

			if res.StatusCode != tt.wantStatus {
				t.Errorf("the request answered %d, want %d", res.StatusCode, tt.wantStatus)
			}
			if took > limit {
				t.Errorf("the request with %d bytes was answered in %s, want less than %s", len(tt.target), took, limit)
			}
		})
	}
}

func TestCacheControlBehindLogin(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	const (
		bearer      = "jwt"
		password    = "password"
		revalidate  = "private, no-cache"
		notStored   = "no-store"
		assetPolicy = "public, max-age=31536000"
	)

	files := map[string]string{
		"a.txt":      "hello",
		"empty.txt":  "",
		"dir/b.txt":  "hello",
		"404.html":   "gone",
		"index.html": "home",
		"_redirections": `/old?! /new permanent
/go?! https://example.test/x permanent
/fixed /a.txt?token=abc permanent
/plain /a.txt permanent`,
	}

	tests := []struct {
		name       string
		login      string // empty for a site without a login
		target     string
		header     string
		anonymous  bool
		custom404  bool
		noETag     bool
		wantStatus int
		want       string
	}{
		{name: "file", login: bearer, target: "/a.txt", wantStatus: 200, want: revalidate},
		{name: "file with the token in the URL", login: bearer, target: "/a.txt?token=" + token, anonymous: true, wantStatus: 200, want: revalidate},
		{name: "file with username and password", login: password, target: "/a.txt", wantStatus: 200, want: revalidate},
		{name: "file without etag support", login: bearer, target: "/a.txt", noETag: true, wantStatus: 200, want: revalidate},
		{name: "empty file", login: bearer, target: "/empty.txt", wantStatus: 200, want: revalidate},
		{name: "directory index", login: bearer, target: "/", wantStatus: 200, want: revalidate},
		{name: "partial download", login: bearer, target: "/a.txt", header: "Range: bytes=1-2", wantStatus: 206, want: revalidate},
		{name: "unchanged since the last visit", login: bearer, target: "/a.txt", header: "If-Modified-Since: Fri, 31 Dec 2100 00:00:00 GMT", wantStatus: 304, want: revalidate},
		{name: "range outside the file", login: bearer, target: "/a.txt", header: "Range: bytes=90-99", wantStatus: 416, want: revalidate},
		{name: "range outside the file without etag support", login: password, target: "/a.txt", header: "Range: bytes=90-99", noETag: true, wantStatus: 416, want: revalidate},
		{name: "missing file", login: bearer, target: "/gone", wantStatus: 404, want: revalidate},
		{name: "custom page for a missing file", login: bearer, target: "/gone", custom404: true, wantStatus: 404, want: revalidate},
		{name: "range outside the custom page for a missing file", login: bearer, target: "/gone", header: "Range: bytes=90-99", custom404: true, wantStatus: 404, want: revalidate},
		{name: "no token", login: bearer, target: "/a.txt", anonymous: true, wantStatus: 401, want: revalidate},
		{name: "no password", login: password, target: "/a.txt", anonymous: true, wantStatus: 401, want: revalidate},
		{name: "directory without its slash with a password", login: password, target: "/dir", wantStatus: 301, want: revalidate},

		{name: "redirect keeping the token", login: bearer, target: "/old?token=" + token, anonymous: true, wantStatus: 301, want: notStored},
		{name: "redirect dropping the token", login: bearer, target: "/go?%74oken=" + token, anonymous: true, wantStatus: 301, want: notStored},
		{name: "redirect to a destination with a token", login: bearer, target: "/fixed", anonymous: true, wantStatus: 301, want: notStored},
		{name: "directory without its slash with the token in the URL", login: bearer, target: "/dir?token=" + token, anonymous: true, wantStatus: 301, want: notStored},
		{name: "index file with the token in the URL", login: bearer, target: "/index.html?token=" + token, anonymous: true, wantStatus: 301, want: notStored},

		{name: "redirect with the token in the Authorization header", login: bearer, target: "/plain", wantStatus: 301, want: notStored},
		{name: "redirect with an Authorization header that holds no signed token", login: bearer, target: "/plain", header: "Authorization: Bearer not-a-token", anonymous: true, wantStatus: 301, want: notStored},

		{name: "redirect without a token", login: bearer, target: "/plain", anonymous: true, wantStatus: 301, want: ""},
		{name: "static asset", login: bearer, target: "/_/assets/style.css", anonymous: true, wantStatus: 200, want: assetPolicy},
		{name: "file on a site without a login", target: "/a.txt", wantStatus: 200, want: ""},
		{name: "missing file on a site without a login", target: "/gone", wantStatus: 404, want: ""},
		{name: "redirect with a token parameter on a site without a login", target: "/old?token=abc", wantStatus: 301, want: ""},
		{name: "redirect with a token parameter on a site with a password", login: password, target: "/old?token=abc", wantStatus: 301, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var headers []string
			if tt.header != "" {
				headers = append(headers, tt.header)
			}

			s := &Server{ETagDisabled: tt.noETag}
			switch tt.login {
			case bearer:
				s.JWTSigningKey = logEscapeKey
				if !tt.anonymous {
					headers = append(headers, "Authorization: Bearer "+token)
				}
			case password:
				s.Username, s.Password = "alice", "pass"
				if !tt.anonymous {
					headers = append(headers, "Authorization: Basic YWxpY2U6cGFzcw==")
				}
			}
			if tt.custom404 {
				s.Path = t.TempDir()
				s.CustomNotFoundPage = filepath.Join(s.Path, "404.html")
			}
			site := startRouterSite(t, s, files)

			res := site.get(t, tt.target, headers...)

			if res.StatusCode != tt.wantStatus {
				t.Errorf("GET %s answered %d, want %d", tt.target, res.StatusCode, tt.wantStatus)
			}
			if tt.custom404 && res.Header.Get("Content-Length") != "4" {
				t.Errorf("GET %s Content-Length = %q, want %q for the custom 404 page", tt.target, res.Header.Get("Content-Length"), "4")
			}
			if got := strings.Join(res.Header.Values("Cache-Control"), "; "); got != tt.want {
				t.Errorf("GET %s has Cache-Control %q, want %q", tt.target, got, tt.want)
			}
		})
	}
}

func TestRepeatVisitBehindLoginIsNotModified(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	site := startRouterSite(t, &Server{JWTSigningKey: logEscapeKey}, map[string]string{"a.txt": "hello"})

	first := site.get(t, "/a.txt?token="+token)
	etag := first.Header.Get("Etag")
	if first.StatusCode != http.StatusOK || etag == "" {
		t.Fatalf("first visit answered %d with ETag %q, want %d with an ETag", first.StatusCode, etag, http.StatusOK)
	}

	repeat := site.get(t, "/a.txt?token="+token, "If-None-Match: "+etag)

	if repeat.StatusCode != http.StatusNotModified {
		t.Errorf("repeat visit answered %d, want %d", repeat.StatusCode, http.StatusNotModified)
	}
	if got := repeat.Header.Get("Cache-Control"); got != "private, no-cache" {
		t.Errorf("repeat visit has Cache-Control %q, want %q", got, "private, no-cache")
	}
}

func TestJWTSignIn(t *testing.T) {
	valid := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	const rejected = "not-a-token"

	hourAgo, inAnHour := time.Now().Add(-time.Hour).Unix(), time.Now().Add(time.Hour).Unix()
	dated := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": hourAgo})
	expired := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": hourAgo, "iat": hourAgo})
	issuedLater := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": inAnHour})
	noExpiry := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "iat": hourAgo})
	zeroExpiry := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": 0, "iat": hourAgo})
	zeroIssueTime := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": 0})
	zeroDates := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": 0, "iat": 0})
	noIssueTime := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour})
	notYetValid := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": hourAgo, "nbf": inAnHour})
	alreadyValid := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": hourAgo, "nbf": hourAgo})
	zeroNotBefore := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "exp": inAnHour, "iat": hourAgo, "nbf": 0})
	notYetValidUntimed := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "nbf": inAnHour})
	alreadyValidUntimed := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "nbf": hourAgo})
	zeroNotBeforeUntimed := logEscapeToken(t, jwt.MapClaims{"sub": "alice", "nbf": 0})

	otherKey, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "alice"}).SignedString([]byte("a key this server does not have"))
	if err != nil {
		t.Fatalf("failed to sign test token: %v", err)
	}

	tests := []struct {
		name        string
		target      string
		header      string
		timed       bool // whether --ensure-unexpired-jwt is on
		wantStatus  int
		wantWarning string // start of the warning; empty when the log must hold none
	}{
		{name: "token in the Authorization header", target: "/a.txt", header: "Authorization: Bearer " + valid, wantStatus: 200},
		{name: "token in the token parameter", target: "/a.txt?token=" + valid, wantStatus: 200},
		{name: "no token", target: "/a.txt", wantStatus: 401},
		{name: "rejected token", target: "/a.txt?token=" + rejected, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "valid token parameter after an empty one", target: "/a.txt?token=&token=" + valid, wantStatus: 401},
		{name: "valid token parameter after a rejected one", target: "/a.txt?token=" + rejected + "&token=" + valid, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "valid token parameter beside a rejected Authorization header", target: "/a.txt?token=" + valid, header: "Authorization: Bearer " + rejected, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "valid Authorization header beside a rejected token parameter", target: "/a.txt?token=" + rejected, header: "Authorization: Bearer " + valid, wantStatus: 200},
		{name: "Authorization header with several spaces after Bearer", target: "/a.txt", header: "Authorization: Bearer   " + valid, wantStatus: 200},
		{name: "Authorization header with bearer in small letters", target: "/a.txt", header: "Authorization: bearer " + valid, wantStatus: 200},
		{name: "Authorization header with BEARER in capitals", target: "/a.txt", header: "Authorization: BEARER " + valid, wantStatus: 200},
		{name: "Authorization header without the word Bearer", target: "/a.txt", header: "Authorization: " + valid, wantStatus: 200},

		{name: "dated token with date checks", target: "/a.txt?token=" + dated, timed: true, wantStatus: 200},
		{name: "expired token with date checks", target: "/a.txt?token=" + expired, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "expired token without date checks", target: "/a.txt?token=" + expired, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "future not-before with date checks", target: "/a.txt?token=" + notYetValid, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "future not-before without date checks", target: "/a.txt?token=" + notYetValidUntimed, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "past not-before with date checks", target: "/a.txt?token=" + alreadyValid, timed: true, wantStatus: 200},
		{name: "past not-before without date checks", target: "/a.txt?token=" + alreadyValidUntimed, wantStatus: 200},
		{name: "zero not-before with date checks", target: "/a.txt?token=" + zeroNotBefore, timed: true, wantStatus: 200},
		{name: "zero not-before without date checks", target: "/a.txt?token=" + zeroNotBeforeUntimed, wantStatus: 200},
		{name: "token issued later with date checks", target: "/a.txt?token=" + issuedLater, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: token issued in the future for url: /a.txt"},
		{name: "token without expiry with date checks", target: "/a.txt?token=" + noExpiry, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: missing 'exp' claim for url: /a.txt"},
		{name: "token without dates with date checks", target: "/a.txt?token=" + valid, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: missing 'exp' claim for url: /a.txt"},
		{name: "zero expiry with date checks", target: "/a.txt?token=" + zeroExpiry, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": token has invalid claims: token is expired`},
		{name: "zero issue time with date checks", target: "/a.txt?token=" + zeroIssueTime, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: zero 'iat' claim for url: /a.txt"},
		{name: "zero expiry and issue time with date checks", target: "/a.txt", header: "Authorization: Bearer " + zeroDates, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": token has invalid claims: token is expired`},
		{name: "zero expiry and issue time without date checks", target: "/a.txt?token=" + zeroDates, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": token has invalid claims: token is expired`},

		{name: "token signed with another key, copied into the path", target: "/" + otherKey + "/a.txt?token=" + otherKey, wantStatus: 401, wantWarning: `error parsing token for URL "/REDACTED/a.txt": `},
		{name: "expired token copied into the path", target: "/" + expired + "/a.txt?token=" + expired, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/REDACTED/a.txt": `},
		{name: "token issued later copied into the path", target: "/" + issuedLater + "/a.txt?token=" + issuedLater, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: token issued in the future for url: /REDACTED/a.txt"},
		{name: "token without expiry copied into the path", target: "/" + noExpiry + "/a.txt?token=" + noExpiry, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: missing 'exp' claim for url: /REDACTED/a.txt"},
		{name: "token without issue time copied into the path", target: "/" + noIssueTime + "/a.txt?token=" + noIssueTime, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: missing 'iat' claim for url: /REDACTED/a.txt"},
		{name: "zero expiry copied into the path", target: "/" + zeroExpiry + "/a.txt?token=" + zeroExpiry, timed: true, wantStatus: 401, wantWarning: `error parsing token for URL "/REDACTED/a.txt": token has invalid claims: token is expired`},
		{name: "zero issue time in the Authorization header, copied into the path encoded", target: "/" + percentEncode(zeroIssueTime) + "/a.txt", header: "Authorization: Bearer " + zeroIssueTime, timed: true, wantStatus: 401, wantWarning: "JWT token validation failed: zero 'iat' claim for url: /REDACTED/a.txt"},
		{name: "rejected token beside a path with an encoded question mark and the word token", target: "/a%3Ftoken=/plan.txt?token=" + rejected, wantStatus: 401, wantWarning: `error parsing token for URL "/a?token=/plan.txt": `},
		{name: "Authorization header with no space after Bearer", target: "/a.txt", header: "Authorization: Bearer" + valid, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
		{name: "Authorization header with a tab after bearer", target: "/a.txt", header: "Authorization: bearer\t" + valid, wantStatus: 401, wantWarning: `error parsing token for URL "/a.txt": `},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{JWTSigningKey: logEscapeKey, ValidateTimedJWT: tt.timed}
			site := startRouterSite(t, s, map[string]string{"a.txt": "hello"})

			var headers []string
			if tt.header != "" {
				headers = append(headers, tt.header)
			}
			res := site.get(t, tt.target, headers...)
			site.Close()

			if res.StatusCode != tt.wantStatus {
				t.Errorf("GET %s answered %d, want %d", tt.target, res.StatusCode, tt.wantStatus)
			}

			var warnings []string
			for line := range strings.SplitSeq(site.log.String(), "\n") {
				if warning, ok := strings.CutPrefix(line, "[WARNING] >>> "); ok {
					warnings = append(warnings, warning)
				}
			}
			if tt.wantWarning == "" && len(warnings) != 0 {
				t.Errorf("GET %s logged the warnings %q, want none", tt.target, warnings)
			}
			if tt.wantWarning != "" && (len(warnings) != 1 || !strings.HasPrefix(warnings[0], tt.wantWarning)) {
				t.Errorf("GET %s logged the warnings %q, want one that starts with %q", tt.target, warnings, tt.wantWarning)
			}
		})
	}
}

func TestContentTypeComesFromTheExtensionInAnyLetterCase(t *testing.T) {
	const page = "<!DOCTYPE html><script>visitor()</script>"

	files := map[string]string{
		"holiday.JPG":  page,
		"EVIL.MD":      page,
		"STYLE.CSS":    "body {}",
		"Script.Js":    "visitor()",
		"notes.txt":    page,
		"Makefile":     "all:",
		"DOCKERFILE":   "FROM scratch",
		"package.JSON": "{}",
	}
	addr := startSite(t, &Server{Path: newSite(t, files)})

	for target, want := range map[string]string{
		"/holiday.JPG":  "image/jpeg",
		"/EVIL.MD":      "text/markdown",
		"/STYLE.CSS":    "text/css",
		"/Script.Js":    "text/javascript",
		"/notes.txt":    "text/plain",
		"/Makefile":     "text/x-makefile",
		"/DOCKERFILE":   "text/plain",
		"/package.JSON": "application/json",
	} {
		t.Run(target, func(t *testing.T) {
			got := get(t, addr, target)
			if contentType, _, _ := strings.Cut(got.header.Get("Content-Type"), ";"); got.status != http.StatusOK || contentType != want {
				t.Errorf("GET %s = %d with Content-Type %q, want 200 with %q", target, got.status, contentType, want)
			}
		})
	}
}

func TestEveryAnswerTellsBrowsersNotToGuessItsType(t *testing.T) {
	files := map[string]string{
		"page.txt":        "page",
		"docs/README.md":  "Welcome *visitor*",
		"site/index.html": "<html>home</html>",
		"_redirections":   "/old /new temporary",
	}

	tests := []struct {
		name       string
		server     Server
		target     string
		headers    []string
		wantStatus int
		wantType   string
	}{
		{name: "a file", target: "/page.txt", wantStatus: 200, wantType: "text/plain"},
		{name: "part of a file", target: "/page.txt", headers: []string{"Range: bytes=0-1"}, wantStatus: 206, wantType: "text/plain"},
		{name: "a file the visitor already has", target: "/page.txt", headers: []string{"If-Modified-Since: " + time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)}, wantStatus: 304},
		{name: "a listing", target: "/", wantStatus: 200, wantType: "text/html"},
		{name: "a compressed listing", server: Server{GzipEnabled: true}, target: "/", headers: []string{"Accept-Encoding: gzip"}, wantStatus: 200, wantType: "text/html"},
		{name: "a rendered page", target: "/docs/README.md", wantStatus: 200, wantType: "text/html"},
		{name: "an index page", target: "/site/", wantStatus: 200, wantType: "text/html"},
		{name: "the page script", target: "/_/assets/code.js", wantStatus: 200, wantType: "text/javascript"},
		{name: "the page stylesheet", target: "/_/assets/style.css", wantStatus: 200, wantType: "text/css"},
		{name: "the health check", target: "/_/health", wantStatus: 200, wantType: "text/plain"},
		{name: "a missing file", target: "/missing", wantStatus: 404, wantType: "text/plain"},
		{name: "a hidden file", target: "/_redirections", wantStatus: 404, wantType: "text/plain"},
		{name: "a rule", target: "/old", wantStatus: 302, wantType: "text/html"},
		{name: "a folder without its slash", target: "/docs", wantStatus: 301, wantType: "text/html"},
		{name: "an index file by its name", target: "/site/index.html", wantStatus: 301, wantType: "text/html"},
		{name: "the address above the path prefix", server: Server{PathPrefix: "/files/"}, target: "/", wantStatus: 302, wantType: "text/html"},
		{name: "an address outside the path prefix", server: Server{PathPrefix: "/files/"}, target: "/other", wantStatus: 404, wantType: "text/plain"},
		{name: "a visitor without a password", server: Server{Username: "visitor", Password: "hunter2"}, target: "/page.txt", wantStatus: 401},
		{name: "a visitor without a token", server: Server{JWTSigningKey: logEscapeKey}, target: "/page.txt", wantStatus: 401, wantType: "text/plain"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.server
			s.Path = newSite(t, files)
			addr := startSite(t, &s)

			got := get(t, addr, tt.target, tt.headers...)
			contentType, _, _ := strings.Cut(got.header.Get("Content-Type"), ";")
			if got.status != tt.wantStatus || contentType != tt.wantType {
				t.Errorf("GET %s = %d with Content-Type %q, want %d with %q", tt.target, got.status, contentType, tt.wantStatus, tt.wantType)
			}
			if sniff := got.header.Values("X-Content-Type-Options"); len(sniff) != 1 || sniff[0] != "nosniff" {
				t.Errorf("GET %s has X-Content-Type-Options %q, want it to be nosniff", tt.target, sniff)
			}
		})
	}

	// Windows takes the types of files from its registry and Linux from the
	// files of its desktop, and a browser that may not guess runs no script
	// that comes as something else.
	t.Run("the page script where the system has another type for scripts", func(t *testing.T) {
		before := mime.TypeByExtension(".js")
		if err := mime.AddExtensionType(".js", "application/x-script"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { mime.AddExtensionType(".js", before) })
		addr := startSite(t, &Server{Path: newSite(t, files)})

		got := get(t, addr, "/_/assets/code.js")
		if contentType, _, _ := strings.Cut(got.header.Get("Content-Type"), ";"); got.status != http.StatusOK || contentType != "text/javascript" {
			t.Errorf("GET /_/assets/code.js = %d with Content-Type %q, want 200 with \"text/javascript\"", got.status, contentType)
		}
	})

	t.Run("a method that is not allowed", func(t *testing.T) {
		addr := startSite(t, &Server{Path: newSite(t, files)})

		resp, err := http.Post("http://"+addr+"/page.txt", "text/plain", strings.NewReader("page"))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		if sniff := resp.Header.Get("X-Content-Type-Options"); resp.StatusCode != http.StatusMethodNotAllowed || sniff != "nosniff" {
			t.Errorf("POST /page.txt = %d with X-Content-Type-Options %q, want 405 with nosniff", resp.StatusCode, sniff)
		}
	})
}

func TestContentTypeCharset(t *testing.T) {
	utf16Sample := []byte("\xff\xfeH\x00e\x00l\x00l\x00o\x00")

	tests := []struct {
		name     string
		location string
		sample   []byte
		want     string
	}{
		{name: "plain text", location: "notes.txt", sample: []byte("hello world"), want: "text/plain; charset=utf-8"},
		{name: "non-utf8 text", location: "notes.txt", sample: utf16Sample, want: "text/plain; charset=UTF-16LE"},
		{name: "html", location: "index.html", sample: []byte("<h1>hi</h1>"), want: "text/html; charset=utf-8"},
		{name: "css", location: "style.css", sample: []byte("body {}"), want: "text/css; charset=utf-8"},
		{name: "javascript", location: "app.js", sample: []byte("console.log(1)"), want: "text/javascript; charset=utf-8"},
		{name: "json", location: "data.json", sample: []byte(`{"ok":true}`), want: "application/json; charset=utf-8"},
		{name: "xml", location: "feed.xml", sample: []byte("<feed/>"), want: "application/xml; charset=utf-8"},
		{name: "xhtml", location: "page.xhtml", sample: []byte("<html/>"), want: "application/xhtml+xml; charset=utf-8"},
		{name: "svg", location: "icon.svg", sample: []byte("<svg/>"), want: "image/svg+xml; charset=utf-8"},
		{name: "yaml", location: "config.yaml", sample: []byte("port: 8080\n"), want: "application/x-yaml; charset=utf-8"},
		{name: "pem", location: "cert.pem", sample: []byte("-----BEGIN CERTIFICATE-----\n"), want: "application/x-pem-file; charset=utf-8"},
		{name: "png with utf16 bom bytes", location: "photo.png", sample: utf16Sample, want: "image/png"},
		{name: "png with ascii bytes", location: "photo.png", sample: []byte("PNG-placeholder-text"), want: "image/png"},
		{name: "jpeg with ascii bytes", location: "photo.jpg", sample: []byte("JFIF-placeholder-text"), want: "image/jpeg"},
		{name: "gif with header bytes", location: "anim.gif", sample: []byte("GIF89a\x01\x00\x01\x00"), want: "image/gif"},
		{name: "webp with header bytes", location: "pic.webp", sample: []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), want: "image/webp"},
		{name: "pdf with ascii header", location: "doc.pdf", sample: []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n"), want: "application/pdf"},
		{name: "woff2 with ascii header", location: "font.woff2", sample: []byte("wOF2\x00\x01\x00\x00"), want: "font/woff2"},
		{name: "ttf with ascii bytes", location: "font.ttf", sample: []byte("OTTO-ascii"), want: "font/ttf"},
		{name: "zip with ascii bytes", location: "archive.zip", sample: []byte("PK-ascii"), want: "application/zip"},
		{name: "wasm with ascii bytes", location: "app.wasm", sample: []byte("asm-ascii"), want: "application/wasm"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detectContentType(tt.location, tt.sample); got != tt.want {
				t.Errorf("detectContentType(%q, %q) = %q, want %q", tt.location, tt.sample, got, tt.want)
			}
		})
	}

	t.Run("served responses omit charset on binary files", func(t *testing.T) {
		files := map[string]string{
			"doc.pdf":    "%PDF-1.4\n1 0 obj\n<<>>\nendobj\n",
			"photo.png":  "PNG-placeholder-text",
			"photo.jpg":  "JFIF-placeholder-text",
			"font.woff2": "wOF2\x00\x01\x00\x00",
			"icon.svg":   "<svg xmlns=\"http://www.w3.org/2000/svg\"/>",
			"data.json":  `{"ok":true}`,
		}
		addr := startSite(t, &Server{Path: newSite(t, files)})

		for target, want := range map[string]string{
			"/doc.pdf":    "application/pdf",
			"/photo.png":  "image/png",
			"/photo.jpg":  "image/jpeg",
			"/font.woff2": "font/woff2",
			"/icon.svg":   "image/svg+xml; charset=utf-8",
			"/data.json":  "application/json; charset=utf-8",
		} {
			got := get(t, addr, target)
			if ct := got.header.Get("Content-Type"); got.status != http.StatusOK || ct != want {
				t.Errorf("GET %s = %d with Content-Type %q, want 200 with %q", target, got.status, ct, want)
			}
		}
	})
}

func TestRouterRejectsTooManyQueryParameters(t *testing.T) {
	t.Parallel()

	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	atLimit := strings.Repeat("a=1&", 9999) + "a=1"
	aboveLimit := strings.Repeat("a=1&", 10005) + "secret=val"
	belowLimit := strings.Repeat("a=1&", 9998) + "a=1"

	tests := []struct {
		name            string
		method          string
		target          string
		wantStatus      int
		wantBody        string
		wantWarning     string
		wantLogContains string
		wantLogAbsent   string
	}{
		{
			name:            "GET at 10000 query parameters returns 400 before redirects and auth and omits query from log",
			method:          http.MethodGet,
			target:          "/old?" + atLimit,
			wantStatus:      http.StatusBadRequest,
			wantBody:        "too many query parameters",
			wantWarning:     `rejected request to "/old": too many query parameters`,
			wantLogContains: `GET "/old" -- HTTP/1.1 400 Bad Request`,
			wantLogAbsent:   "a=1",
		},
		{
			name:            "GET above 10000 query parameters returns 400 before auth and omits query from log",
			method:          http.MethodGet,
			target:          "/a.txt?" + aboveLimit,
			wantStatus:      http.StatusBadRequest,
			wantBody:        "too many query parameters",
			wantWarning:     `rejected request to "/a.txt": too many query parameters`,
			wantLogContains: `GET "/a.txt" -- HTTP/1.1 400 Bad Request`,
			wantLogAbsent:   "secret=val",
		},
		{
			name:            "GET above 10000 query parameters hides token in path warning",
			method:          http.MethodGet,
			target:          "/" + token + "/a.txt?token=" + token + "&" + atLimit,
			wantStatus:      http.StatusBadRequest,
			wantBody:        "too many query parameters",
			wantWarning:     `rejected request to "/REDACTED/a.txt": too many query parameters`,
			wantLogContains: `GET "/REDACTED/a.txt" -- HTTP/1.1 400 Bad Request`,
			wantLogAbsent:   token,
		},
		{
			name:            "HEAD at 10000 query parameters returns 400 and omits query from log",
			method:          http.MethodHead,
			target:          "/a.txt?" + atLimit,
			wantStatus:      http.StatusBadRequest,
			wantWarning:     `rejected request to "/a.txt": too many query parameters`,
			wantLogContains: `HEAD "/a.txt" -- HTTP/1.1 400 Bad Request`,
			wantLogAbsent:   "a=1",
		},
		{
			name:            "GET with 9999 query parameters reaches normal handling and logs query",
			method:          http.MethodGet,
			target:          "/a.txt?" + belowLimit,
			wantStatus:      http.StatusUnauthorized,
			wantLogContains: `GET "/a.txt?a=1`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0o600); err != nil {
				t.Fatalf("failed to write test file: %v", err)
			}
			if err := os.WriteFile(filepath.Join(dir, "_redirections"), []byte("/old?! /new temporary\n"), 0o600); err != nil {
				t.Fatalf("failed to write redirections: %v", err)
			}

			var out bytes.Buffer
			s := &Server{
				Path:          dir,
				PathPrefix:    "/",
				LogOutput:     &out,
				ETagDisabled:  true,
				GzipEnabled:   true,
				JWTSigningKey: logEscapeKey,
			}
			if err := s.LoadRedirectionsIfEnabled(); err != nil {
				t.Fatalf("LoadRedirectionsIfEnabled() error = %v", err)
			}

			req := httptest.NewRequest(tt.method, tt.target, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()

			s.router().ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("%s %s status = %d, want %d (body: %q)", tt.method, req.URL.Path, rec.Code, tt.wantStatus, rec.Body.String())
			}
			if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
				t.Errorf("%s %s body = %q, want %q", tt.method, req.URL.Path, rec.Body.String(), tt.wantBody)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("%s %s X-Content-Type-Options = %q, want %q", tt.method, req.URL.Path, got, "nosniff")
			}
			if !strings.Contains(out.String(), tt.wantLogContains) {
				t.Errorf("%s %s log = %.200q, want it to contain %q", tt.method, req.URL.Path, out.String(), tt.wantLogContains)
			}
			if tt.wantLogAbsent != "" && strings.Contains(out.String(), tt.wantLogAbsent) {
				t.Errorf("%s %s log leaked %q", tt.method, req.URL.Path, tt.wantLogAbsent)
			}
			var warnings []string
			for line := range strings.SplitSeq(out.String(), "\n") {
				if warning, ok := strings.CutPrefix(line, "[WARNING] >>> "); ok {
					warnings = append(warnings, warning)
				}
			}
			if tt.wantWarning == "" && len(warnings) != 0 {
				t.Errorf("%s %s logged warnings %q, want none", tt.method, req.URL.Path, warnings)
			}
			if tt.wantWarning != "" && (len(warnings) != 1 || warnings[0] != tt.wantWarning) {
				t.Errorf("%s %s logged warnings %q, want [%q]", tt.method, req.URL.Path, warnings, tt.wantWarning)
			}
		})
	}
}

func TestRouterDefaultsEmptyPathPrefixBeforeDisableAccessToFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"a.txt":             "hello",
		"_redirections":     "/old /new temporary\n",
		".http-server.yaml": "port: 8080\n",
		"secret-prefix.txt": "secret",
		"file.secret":       "secret",
		"secret-a":          "secret",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("failed to write test file %q: %v", name, err)
		}
	}

	s := &Server{
		Path:              dir,
		PathPrefix:        "",
		LogOutput:         io.Discard,
		ETagDisabled:      true,
		ConfigFilePrefix:  ".http-server",
		forbiddenPrefixes: []string{"secret-prefix"},
		forbiddenSuffixes: []string{".secret"},
		forbiddenMatches:  []string{"secret-a", "secret-b"},
	}
	h := s.router()
	if s.PathPrefix != "/" {
		t.Errorf("PathPrefix after router() = %q, want %q", s.PathPrefix, "/")
	}

	tests := []struct {
		target     string
		wantStatus int
		wantBody   string
	}{
		{target: "/_/health", wantStatus: http.StatusOK, wantBody: "OK"},
		{target: "/a.txt", wantStatus: http.StatusOK, wantBody: "hello"},
		{target: "/_redirections", wantStatus: http.StatusNotFound},
		{target: "/.http-server.yaml", wantStatus: http.StatusNotFound},
		{target: "/secret-prefix.txt", wantStatus: http.StatusNotFound},
		{target: "/file.secret", wantStatus: http.StatusNotFound},
		{target: "/secret-a", wantStatus: http.StatusNotFound},
	}

	for _, tt := range tests {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil))
		if rec.Code != tt.wantStatus {
			t.Errorf("GET %s with empty initial PathPrefix = %d, want %d", tt.target, rec.Code, tt.wantStatus)
		}
		if tt.wantBody != "" && rec.Body.String() != tt.wantBody {
			t.Errorf("GET %s body = %q, want %q", tt.target, rec.Body.String(), tt.wantBody)
		}
	}
}
