package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
