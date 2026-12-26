package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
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

	tests := []struct {
		name      string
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
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer

			s := &Server{Path: t.TempDir(), PathPrefix: "/", LogOutput: &out, ETagDisabled: true}
			if tt.jwt {
				s.JWTSigningKey = logEscapeKey
				s.ValidateTimedJWT = tt.timed
			}

			s.router().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, tt.target, nil))

			lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
			if len(lines) != tt.wantLines {
				t.Errorf("log has %d lines, want %d:\n%s", len(lines), tt.wantLines, out.String())
			}

			for _, line := range lines {
				if !strings.HasPrefix(line, "[WARNING] >>> ") && !strings.HasPrefix(line, `GET "`) && !strings.HasPrefix(line, "JWT auth passed") {
					t.Errorf("log line %q is not a line the server writes", line)
				}
			}

			if !strings.Contains(out.String(), tt.wantInLog) {
				t.Errorf("log does not contain %q:\n%s", tt.wantInLog, out.String())
			}
		})
	}
}
