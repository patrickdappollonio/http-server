package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const logEscapeKey = "a-signing-key-used-only-by-these-tests"

func logEscapeToken(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()

	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(logEscapeKey))
	if err != nil {
		t.Fatalf("failed to sign test token: %v", err)
	}

	return token
}

func TestLogLinesEscapeRequestText(t *testing.T) {
	now := time.Now()
	noIssuedAt := logEscapeToken(t, jwt.MapClaims{"exp": now.Add(time.Hour).Unix()})
	validAlice := logEscapeToken(t, jwt.MapClaims{"sub": "alice\nFORGED", "iss": "idp\nFORGED"})
	validInvisible := logEscapeToken(t, jwt.MapClaims{"sub": "ali\ufe0fce\"", "iss": "id\u3164p"})

	tests := []struct {
		name      string
		redirect  string
		target    string
		jwt       bool
		timed     bool
		wantLines int
		wantInLog string
	}{
		{
			name:      "missing file warning and request line",
			target:    "/gone%0aFORGED",
			wantLines: 2,
			wantInLog: `gone\nFORGED`,
		},
		{
			name:      "token without issue time warning",
			target:    "/gone%0aFORGED?token=" + noIssuedAt,
			jwt:       true,
			timed:     true,
			wantLines: 2,
			wantInLog: `missing 'iat' claim for url: /gone\nFORGED`,
		},
		{
			name:      "rejected token warning",
			target:    "/gone%0aFORGED?token=not-a-token",
			jwt:       true,
			wantLines: 2,
			wantInLog: `gone\nFORGED`,
		},
		{
			name:      "accepted token line",
			target:    "/gone%0aFORGED?token=" + validAlice,
			jwt:       true,
			wantLines: 3,
			wantInLog: `user: "alice\nFORGED" (issuer: "idp\nFORGED")`,
		},
		{
			name:      "accepted token line with invisible characters",
			target:    "/go%e3%85%a4ne?token=" + validInvisible,
			jwt:       true,
			wantLines: 3,
			wantInLog: `JWT auth passed for url "/go\u3164ne": user: "ali\ufe0fce\"" (issuer: "id\u3164p")`,
		},
		{
			name:      "redirect line with a new line",
			redirect:  "/old/:splat https://example.test/new/:splat temporary",
			target:    "/old/a%0aFORGED",
			wantLines: 2,
			wantInLog: `REDIR "/old/a%0aFORGED" -> "https://example.test/new/a\nFORGED" (status: 302)`,
		},
		{
			name:      "redirect line with invisible characters",
			redirect:  "/old/:splat /new/:splat temporary",
			target:    "/old/a%ef%b8%8fb%e3%85%a4c%ff?x=\ufe0f",
			wantLines: 2,
			wantInLog: `REDIR "/old/a%ef%b8%8fb%e3%85%a4c%ff?x=\ufe0f" -> "/new/a\ufe0fb\u3164c\xff" (status: 302)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			s := &Server{Path: t.TempDir(), PathPrefix: "/", LogOutput: &out, ETagDisabled: true}
			if tt.jwt {
				s.JWTSigningKey = logEscapeKey
				s.ValidateTimedJWT = tt.timed
			}
			if tt.redirect != "" {
				if err := os.WriteFile(filepath.Join(s.Path, "_redirections"), []byte(tt.redirect), 0o600); err != nil {
					t.Fatalf("failed to write redirections: %v", err)
				}
				if err := s.LoadRedirectionsIfEnabled(); err != nil {
					t.Fatalf("failed to load redirections: %v", err)
				}
			}

			s.router().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tt.target, nil))

			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if len(lines) != tt.wantLines {
				t.Errorf("log has %d lines, want %d:\n%s", len(lines), tt.wantLines, out.String())
			}

			for _, line := range lines {
				if !strings.HasPrefix(line, "[WARNING] >>> ") && !strings.HasPrefix(line, `GET "`) && !strings.HasPrefix(line, "JWT auth passed") && !strings.HasPrefix(line, "REDIR ") {
					t.Errorf("log line %q is not a line the server writes", line)
				}
			}

			if !strings.Contains(out.String(), tt.wantInLog) {
				t.Errorf("log does not contain %q:\n%s", tt.wantInLog, out.String())
			}
		})
	}
}

func TestWarningsHideTokens(t *testing.T) {
	token := logEscapeToken(t, jwt.MapClaims{"sub": "alice"})
	encoded := percentEncode(token)
	_, signature, _ := strings.Cut(token, ".")

	files := map[string]string{
		"a.txt":                         "hello",
		"docs/" + token + "/lost.txt":   "hello",
		"notes/" + token + "/README.md": "hello",
		"open/" + token + "/b.txt":      "hello",

		"home/" + token + "/index.html/b.txt": "hello",
		"shut/lost.txt":                       "hello",
	}
	locked := []string{"docs/" + token + "/lost.txt", "notes/" + token + "/README.md"}

	tests := []struct {
		name        string
		target      string
		header      string
		permissions bool   // whether the warning comes from what files allow
		link        string // a link to shut/lost.txt
		file        string // one more file, with a name Windows doesn't take
		wantWarning []string
	}{
		{
			name:        "missing file",
			target:      "/docs/" + token + "/a.txt?token=" + token,
			wantWarning: []string{"/docs/REDACTED/a.txt"},
		},
		{
			name:        "missing file with the token encoded twice",
			target:      "/docs/" + url.PathEscape(encoded) + "/a.txt?token=" + token,
			wantWarning: []string{"/docs/REDACTED/a.txt"},
		},
		{
			name:        "missing file with the token of the Authorization header",
			target:      "/docs/" + token + "/a.txt",
			header:      "Bearer " + token,
			wantWarning: []string{"/docs/REDACTED/a.txt"},
		},
		{
			name:        "missing file with a token after an encoded question mark",
			target:      "/a%3Ftoken=" + token + ".txt",
			wantWarning: []string{"/a?token=REDACTED.txt"},
		},
		{
			name:        "missing file without a token",
			target:      "/docs/plan.final.txt?token=plan.final.txt",
			wantWarning: []string{"/docs/plan.final.txt"},
		},
		{
			name:        "name longer than the system takes",
			target:      "/docs/" + token + strings.Repeat("a", 300) + "?token=" + token,
			wantWarning: []string{"/docs/REDACTEDaaa"},
		},
		{
			name:        "file that can't be opened",
			target:      "/docs/" + token + "/lost.txt?token=" + token,
			permissions: true,
			wantWarning: []string{"/docs/REDACTED/lost.txt", "permission denied"},
		},
		{
			name:        "listing with a page that can't be opened",
			target:      "/notes/" + token + "/?token=" + token,
			permissions: true,
			wantWarning: []string{"notes/REDACTED/README.md", "permission denied"},
		},
		{
			name:        "listing without a link that can't be followed",
			target:      "/open/" + token + "/?output=json&token=" + token,
			permissions: true,
			link:        "open/" + token + "/lost.txt",
			wantWarning: []string{"/open/REDACTED/lost.txt", "permission denied"},
		},
		{
			name:        "refused file",
			target:      "/home/" + token + "/?token=" + token,
			wantWarning: []string{"refused to serve", "/home/REDACTED/index.html"},
		},
		{
			name:        "output format that holds the token",
			target:      "/open/" + token + "/?output=x" + token + "&token=" + token,
			wantWarning: []string{"unsupported output format: xREDACTED"},
		},
		{
			name:        "output format that holds the token encoded",
			target:      "/open/" + token + "/?output=x" + url.QueryEscape(encoded) + "&token=" + token,
			wantWarning: []string{"unsupported output format: xREDACTED"},
		},
		{
			name:        "output format that holds the token of the path",
			target:      "/d%3Ftoken=" + token + "/?output=" + token,
			file:        "d?token=" + token + "/b.txt",
			wantWarning: []string{"unsupported output format: REDACTED"},
		},
		{
			name:        "output format that holds the token of the path encoded",
			target:      "/d%3Ftoken=" + token + "/?output=x" + url.QueryEscape(encoded),
			file:        "d?token=" + token + "/b.txt",
			wantWarning: []string{"unsupported output format: xREDACTED"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.file != "" && runtime.GOOS == "windows" {
				t.Skip("a file name can't have a question mark here")
			}
			if tt.permissions && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("file permissions are not enforced here")
			}

			s := &Server{}
			site := startRouterSite(t, s, files)
			for _, name := range locked {
				if err := os.Chmod(filepath.Join(s.Path, name), 0o000); err != nil {
					t.Fatalf("failed to lock %q: %v", name, err)
				}
			}

			if tt.file != "" {
				writeFiles(t, s.Path, map[string]string{tt.file: "hello"})
			}
			if tt.link != "" {
				link(t, filepath.Join(s.Path, "shut", "lost.txt"), s.Path, tt.link)
				lockFolder(t, filepath.Join(s.Path, "shut"))
			}

			var headers []string
			if tt.header != "" {
				headers = append(headers, "Authorization: "+tt.header)
			}
			site.get(t, tt.target, headers...)
			site.Close()

			warnings := 0
			for line := range strings.Lines(site.log.String()) {
				for _, secret := range []string{signature, percentEncode(signature)} {
					if strings.Contains(line, secret) {
						t.Errorf("GET %s left the token in the log line %q", tt.target, line)
					}
				}

				if !strings.HasPrefix(line, "[WARNING] >>> ") {
					continue
				}
				warnings++

				// A path of Windows has backslashes, which the log writes
				// twice, and four times inside quotes.
				if runtime.GOOS == "windows" {
					line = regexp.MustCompile(`\\+`).ReplaceAllString(line, "/")
				}
				for _, want := range tt.wantWarning {
					if !strings.Contains(line, want) {
						t.Errorf("GET %s logged the warning %q, want it to have %q", tt.target, line, want)
					}
				}
			}
			if warnings != 1 {
				t.Errorf("GET %s logged %d warnings, want 1:\n%s", tt.target, warnings, site.log.String())
			}
		})
	}
}
