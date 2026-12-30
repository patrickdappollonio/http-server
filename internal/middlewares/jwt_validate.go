package middlewares

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func signMethod(signingKey []byte) func(*jwt.Token) (any, error) {
	return func(token *jwt.Token) (any, error) {
		hm, ok := token.Method.(*jwt.SigningMethodHMAC)
		if !ok || hm.Hash != jwt.SigningMethodHS256.Hash {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		return signingKey, nil
	}
}

// TokenParam is the query parameter a request can carry its JWT token in.
const TokenParam = "token"

// Redact both copies even when the JWT parser rejects the one with line breaks.
var lineBreaks = strings.NewReplacer("\r", "", "\n", "")

// RequestTokens returns signed-JWT-shaped values from r's Authorization header
// and token query parameters, each as sent and with line breaks stripped.
func RequestTokens(r *http.Request) *Tokens {
	tokens := &Tokens{}
	if auth := authorizationToken(r); auth != "" {
		tokens.values = appendToken(tokens.values, auth)
	}

	if r.URL.RawQuery != "" {
		// r.URL.Query reads nothing from a query with more parameters than its limit.
		for pair := range strings.SplitSeq(r.URL.RawQuery, "&") {
			if !IsTokenParam(pair) {
				continue
			}

			_, value, _ := strings.Cut(pair, "=")
			if value, err := url.QueryUnescape(value); err == nil {
				tokens.values = appendToken(tokens.values, value)
			}
		}
	}

	return tokens
}

func appendToken(values []string, raw string) []string {
	token := strings.TrimSpace(raw)
	if !hasTokenShape(token) {
		return values
	}

	values = append(values, token)
	if whole := lineBreaks.Replace(token); whole != token {
		values = append(values, whole)
	}
	return values
}

func hasTokenShape(value string) bool {
	parts := strings.SplitN(value, ".", 4)
	if len(parts) != 3 {
		return false
	}

	var header map[isAlg]json.RawMessage
	for i, part := range parts {
		decoded, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return false
		}
		if i == 0 && json.Unmarshal(decoded, &header) != nil {
			return false
		}
	}

	var alg string
	return json.Unmarshal(header[true], &alg) == nil && alg != ""
}

// isAlg keeps of a member name only whether it is "alg", so that a header with
// many members does not fill a map with them.
type isAlg bool

func (k *isAlg) UnmarshalText(name []byte) error {
	*k = string(name) == "alg"
	return nil
}

func bearerToken(r *http.Request) string {
	return withoutPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// authorizationToken returns what bearerToken does, also when no space follows
// the word, so that a token refused for that is still known.
func authorizationToken(r *http.Request) string {
	return withoutPrefix(r.Header.Get("Authorization"), "Bearer")
}

func withoutPrefix(value, prefix string) string {
	if len(value) >= len(prefix) && strings.EqualFold(value[:len(prefix)], prefix) {
		return value[len(prefix):]
	}

	return value
}

// IsTokenParam reports whether pair, a "key=value" part of a raw query, is the
// token parameter in any encoding.
func IsTokenParam(pair string) bool {
	key, _, _ := strings.Cut(pair, "=")
	key, err := url.QueryUnescape(key)

	return err == nil && key == TokenParam
}

// ValidateJWTHS256 validates an HS256 JWT passed in the Authorization header
// or the "token" query parameter.
func ValidateJWTHS256(warnFunctionf func(string, ...any), loggedInFunction func(string), jwtSigningKey string, validateTimedJWT bool) func(http.Handler) http.Handler {
	keyFunc := signMethod([]byte(jwtSigningKey))

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var claims jwt.MapClaims

			// Get the token from the "Authorization" header or from the "token" query parameter
			token := firstNonEmpty(bearerToken(r), r.URL.Query().Get(TokenParam))

			// Check if the token is not empty
			if token == "" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			urlPath := RequestTokens(r).HideInPath(r.URL.Path)

			tkn, err := jwt.ParseWithClaims(token, &claims, keyFunc)
			if err != nil {
				warnFunctionf("error parsing token for URL %q: %s", urlPath, err.Error())
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			// Basic token validity check (mainly signature and structure if no options passed)
			if !tkn.Valid {
				// This case should ideally not be hit if err is nil above, unless custom validation
				// options were passed which they are not. Including defensively.
				warnFunctionf("JWT token basic validation failed: invalid token for url: %s", urlPath)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}

			if validateTimedJWT {
				if msg := validateTimedClaims(claims, urlPath); msg != "" {
					warnFunctionf("%s", msg)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
			}

			if user := claims["sub"]; user != nil {
				s := fmt.Sprintf("JWT auth passed for url %q: user: %q", urlPath, user)

				if issuer := claims["iss"]; issuer != nil {
					s += fmt.Sprintf(" (issuer: %q)", issuer)
				}

				loggedInFunction(EscapeLogText(s))
			}

			next.ServeHTTP(w, r)
		})
	}
}

func validateTimedClaims(claims jwt.MapClaims, urlPath string) string {
	now := time.Now()

	exp, err := claims.GetExpirationTime()
	if msg := requireNumericDateClaim(claims, "exp", exp, err, urlPath); msg != "" {
		return msg
	}
	if now.After(exp.Time) {
		return fmt.Sprintf("JWT token validation failed: token expired for url: %s", urlPath)
	}

	iat, err := claims.GetIssuedAt()
	if msg := requireNumericDateClaim(claims, "iat", iat, err, urlPath); msg != "" {
		return msg
	}
	if now.Before(iat.Time) {
		return fmt.Sprintf("JWT token validation failed: token issued in the future for url: %s", urlPath)
	}

	return ""
}

func requireNumericDateClaim(claims jwt.MapClaims, claimName string, date *jwt.NumericDate, err error, urlPath string) string {
	if _, ok := claims[claimName]; !ok {
		return fmt.Sprintf("JWT token validation failed: missing '%s' claim for url: %s", claimName, urlPath)
	}
	if err != nil {
		return fmt.Sprintf("JWT token validation failed: invalid '%s' claim value for url: %s: %s", claimName, urlPath, err.Error())
	}
	// A zero NumericDate is the Unix epoch, not the zero value of time.Time.
	if date == nil || date.Time.Equal(time.Unix(0, 0)) {
		return fmt.Sprintf("JWT token validation failed: zero '%s' claim for url: %s", claimName, urlPath)
	}
	return ""
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		v = strings.TrimSpace(v)

		if v != "" {
			return v
		}
	}

	return ""
}
