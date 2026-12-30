package middlewares

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// --- firstNonEmpty tests ---
func TestFirstNonEmpty(t *testing.T) {
	tests := []struct {
		input []string
		want  string
	}{
		{[]string{"   ", "\tfoo", "bar"}, "foo"},
		{[]string{"", "  ", ""}, ""},
		{[]string{"first", "second"}, "first"},
	}
	for _, tc := range tests {
		if got := firstNonEmpty(tc.input...); got != tc.want {
			t.Errorf("firstNonEmpty(%q) = %q; want %q", tc.input, got, tc.want)
		}
	}
}

// --- signMethod tests ---
func TestSignMethod_ValidHS256(t *testing.T) {
	key := []byte("secret")
	validator := signMethod(key)

	// Create a dummy token with HS256
	token := &jwt.Token{Method: jwt.SigningMethodHS256, Header: map[string]any{"alg": "HS256"}}
	got, err := validator(token)
	if err != nil {
		t.Fatalf("expected no error for HS256, got %v", err)
	}
	if sk := got.([]byte); string(sk) != string(key) {
		t.Errorf("signMethod returned %v; want %v", sk, key)
	}
}

func TestSignMethod_InvalidMethod(t *testing.T) {
	key := []byte("secret")
	validator := signMethod(key)

	// Simulate RS256 token
	token := &jwt.Token{Method: jwt.SigningMethodRS256, Header: map[string]any{"alg": "RS256"}}
	_, err := validator(token)
	if err == nil || !strings.Contains(err.Error(), "unexpected signing method") {
		t.Errorf("expected unexpected signing method error, got %v", err)
	}
}

// --- middleware tests ---
func TestValidateJWTHS256_NoToken(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/foo", nil)

	var warns []string
	var logs []string

	// Middleware with timing disabled
	mw := ValidateJWTHS256(
		func(fmtStr string, args ...any) { warns = append(warns, fmt.Sprintf(fmtStr, args...)) },
		func(msg string) { logs = append(logs, msg) },
		"secret",
		false,
	)

	// next handler should never be called
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
	})

	mw(next).ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d; want %d", rr.Code, http.StatusUnauthorized)
	}
	if nextCalled {
		t.Error("next handler was called on missing token")
	}
	if len(warns) != 0 || len(logs) != 0 {
		t.Error("no warnings or logs expected when token is missing")
	}
}

func TestValidateJWTHS256_BadSignature(t *testing.T) {
	// Create a token signed with the wrong key
	wrongKey := []byte("wrong")
	claims := jwt.MapClaims{"sub": "alice"}
	tkn, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(wrongKey)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/secure", nil)
	req.Header.Set("Authorization", "Bearer "+tkn)

	var warns []string
	var logs []string

	mw := ValidateJWTHS256(
		func(fmtStr string, args ...any) { warns = append(warns, fmt.Sprintf(fmtStr, args...)) },
		func(msg string) { logs = append(logs, msg) },
		"secret", // correct key
		false,
	)

	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
	})

	mw(next).ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d; want %d on bad signature", rr.Code, http.StatusUnauthorized)
	}
	if nextCalled {
		t.Error("next handler was called on invalid signature")
	}
	if len(warns) == 0 {
		t.Error("expected a warning for parse error")
	}
}

func TestValidateJWTHS256_ValidToken_NoTiming(t *testing.T) {
	// Sign a valid token
	signingKey := []byte("secret")
	claims := jwt.MapClaims{"sub": "bob", "iss": "issuer"}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tknStr, err := token.SignedString(signingKey)
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/home", nil)
	req.Header.Set("Authorization", "Bearer "+tknStr)

	var warns []string
	var logs []string

	mw := ValidateJWTHS256(
		func(fmtStr string, args ...any) { warns = append(warns, fmt.Sprintf(fmtStr, args...)) },
		func(msg string) { logs = append(logs, msg) },
		string(signingKey),
		false, // timing disabled
	)

	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	})

	mw(next).ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Errorf("status = %d; want %d on valid token", rr.Code, http.StatusOK)
	}
	if !nextCalled {
		t.Error("next handler was not called on valid token")
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "JWT auth passed for url") {
		t.Errorf("expected a login log, got %v", logs)
	}
	if len(warns) != 0 {
		t.Errorf("unexpected warnings: %v", warns)
	}
}

func TestValidateJWTHS256_ExpiredToken_WithTiming(t *testing.T) {
	// Sign a token that expired an hour ago
	signingKey := []byte("secret")
	claims := jwt.MapClaims{
		"sub": "carol",
		"exp": jwt.NewNumericDate(time.Now().Add(-1 * time.Hour)),
		"iat": jwt.NewNumericDate(time.Now().Add(-2 * time.Hour)),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tknStr, err := token.SignedString(signingKey)
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/timed", nil)
	req.Header.Set("Authorization", "Bearer "+tknStr)

	var warns []string
	mw := ValidateJWTHS256(
		func(fmtStr string, args ...any) { warns = append(warns, fmt.Sprintf(fmtStr, args...)) },
		func(msg string) { /* ignore */ },
		string(signingKey),
		true, // timing enabled
	)

	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
	})

	mw(next).ServeHTTP(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("status = %d; want %d on expired token", rr.Code, http.StatusUnauthorized)
	}
	if nextCalled {
		t.Error("next handler should not be called on expired token")
	}
	if len(warns) == 0 || !strings.Contains(warns[0], "token has invalid claims") {
		t.Errorf("expected a parse‐error warning about expired claims, got %v", warns)
	}
}

func TestValidateTimedClaims(t *testing.T) {
	t.Parallel()

	now := time.Now()
	past := float64(now.Add(-time.Hour).Unix())
	earlier := float64(now.Add(-2 * time.Hour).Unix())
	future := float64(now.Add(time.Hour).Unix())
	later := float64(now.Add(2 * time.Hour).Unix())

	tests := []struct {
		name           string
		claims         jwt.MapClaims
		wantExact      string
		wantSubstrings []string
	}{
		{
			name:   "valid exp and iat pass",
			claims: jwt.MapClaims{"exp": future, "iat": past},
		},
		{
			name:      "missing exp fails",
			claims:    jwt.MapClaims{"iat": past},
			wantExact: "JWT token validation failed: missing 'exp' claim for url: /timed",
		},
		{
			name:           "invalid exp type fails",
			claims:         jwt.MapClaims{"exp": "not-a-number", "iat": past},
			wantSubstrings: []string{"JWT token validation failed: invalid 'exp' claim value for url: /timed:"},
		},
		{
			name:      "zero exp fails",
			claims:    jwt.MapClaims{"exp": float64(0), "iat": past},
			wantExact: "JWT token validation failed: zero 'exp' claim for url: /timed",
		},
		{
			name:      "expired exp fails",
			claims:    jwt.MapClaims{"exp": past, "iat": earlier},
			wantExact: "JWT token validation failed: token expired for url: /timed",
		},
		{
			name:      "missing iat fails",
			claims:    jwt.MapClaims{"exp": future},
			wantExact: "JWT token validation failed: missing 'iat' claim for url: /timed",
		},
		{
			name:           "invalid iat type fails",
			claims:         jwt.MapClaims{"exp": future, "iat": "not-a-number"},
			wantSubstrings: []string{"JWT token validation failed: invalid 'iat' claim value for url: /timed:"},
		},
		{
			name:      "zero iat fails",
			claims:    jwt.MapClaims{"exp": future, "iat": float64(0)},
			wantExact: "JWT token validation failed: zero 'iat' claim for url: /timed",
		},
		{
			name:      "future iat fails",
			claims:    jwt.MapClaims{"exp": later, "iat": future},
			wantExact: "JWT token validation failed: token issued in the future for url: /timed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := validateTimedClaims(tt.claims, "/timed")

			if len(tt.wantSubstrings) > 0 {
				for _, want := range tt.wantSubstrings {
					if !strings.Contains(got, want) {
						t.Errorf("validateTimedClaims(%v, \"/timed\") = %q, want it to contain %q", tt.claims, got, want)
					}
				}
				return
			}
			if got != tt.wantExact {
				t.Errorf("validateTimedClaims(%v, \"/timed\") = %q, want %q", tt.claims, got, tt.wantExact)
			}
		})
	}
}

func TestValidateJWTHS256_TimedClaims(t *testing.T) {
	t.Parallel()

	const signingKey = "secret"
	now := time.Now()
	past := jwt.NewNumericDate(now.Add(-time.Hour))
	future := jwt.NewNumericDate(now.Add(time.Hour))

	tests := []struct {
		name       string
		claims     jwt.MapClaims
		inQuery    bool
		wantStatus int
		wantNext   bool
		wantWarn   string
	}{
		{
			name:       "valid timed token in Authorization header passes",
			claims:     jwt.MapClaims{"sub": "alice", "exp": future, "iat": past},
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "valid timed token in query parameter passes",
			claims:     jwt.MapClaims{"sub": "alice", "exp": future, "iat": past},
			inQuery:    true,
			wantStatus: http.StatusOK,
			wantNext:   true,
		},
		{
			name:       "missing exp returns 401 with warning",
			claims:     jwt.MapClaims{"sub": "alice", "iat": past},
			wantStatus: http.StatusUnauthorized,
			wantWarn:   "JWT token validation failed: missing 'exp' claim for url: /timed",
		},
		{
			name:       "missing iat returns 401 with warning",
			claims:     jwt.MapClaims{"sub": "alice", "exp": future},
			wantStatus: http.StatusUnauthorized,
			wantWarn:   "JWT token validation failed: missing 'iat' claim for url: /timed",
		},
		{
			name:       "zero iat returns 401 with warning",
			claims:     jwt.MapClaims{"sub": "alice", "exp": future, "iat": 0},
			wantStatus: http.StatusUnauthorized,
			wantWarn:   "JWT token validation failed: zero 'iat' claim for url: /timed",
		},
		{
			name:       "future iat returns 401 with warning",
			claims:     jwt.MapClaims{"sub": "alice", "exp": jwt.NewNumericDate(now.Add(2 * time.Hour)), "iat": future},
			wantStatus: http.StatusUnauthorized,
			wantWarn:   "JWT token validation failed: token issued in the future for url: /timed",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			tknStr, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tt.claims).SignedString([]byte(signingKey))
			if err != nil {
				t.Fatalf("SignedString(): %v", err)
			}

			var warns []string
			var logs []string
			mw := ValidateJWTHS256(
				func(fmtStr string, args ...any) { warns = append(warns, fmt.Sprintf(fmtStr, args...)) },
				func(msg string) { logs = append(logs, msg) },
				signingKey,
				true,
			)

			nextCalled := false
			handler := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				nextCalled = true
				w.WriteHeader(http.StatusOK)
			}))

			target := "/timed"
			if tt.inQuery {
				target += "?token=" + tknStr
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			if !tt.inQuery {
				req.Header.Set("Authorization", "Bearer "+tknStr)
			}
			rr := httptest.NewRecorder()

			handler.ServeHTTP(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rr.Code, tt.wantStatus)
			}
			if nextCalled != tt.wantNext {
				t.Errorf("nextCalled = %t, want %t", nextCalled, tt.wantNext)
			}
			if tt.wantWarn == "" {
				if len(warns) != 0 {
					t.Errorf("warns = %q, want empty", warns)
				}
				if len(logs) != 1 || !strings.Contains(logs[0], `JWT auth passed for url "/timed": user: "alice"`) {
					t.Errorf("logs = %q, want login log for alice", logs)
				}
			} else if len(warns) != 1 || warns[0] != tt.wantWarn {
				t.Errorf("warns = %q, want [%q]", warns, tt.wantWarn)
			}
		})
	}
}
