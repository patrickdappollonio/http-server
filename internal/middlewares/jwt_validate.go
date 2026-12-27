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

func signMethod(signingKey []byte) func(*jwt.Token) (interface{}, error) {
	return func(token *jwt.Token) (interface{}, error) {
		// Validate the signing method
		hm, ok := token.Method.(*jwt.SigningMethodHMAC)
		if !ok || hm.Hash != jwt.SigningMethodHS256.Hash {
			// This error will be caught by the err check below
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}

		return signingKey, nil
	}
}

// TokenParam is the query parameter a request can carry its JWT token in.
const TokenParam = "token"

// lineBreaks removes the characters that base64 decoding skips: a token can be
// accepted with some of them in its signature.
var lineBreaks = strings.NewReplacer("\r", "", "\n", "")

// RequestTokens returns every JWT token r carries: the values with the shape
// of a signed token in its Authorization header and in its token parameters,
// each as it was sent and without line breaks.
func RequestTokens(r *http.Request) *Tokens {
	candidates := []string{authorizationToken(r)}

	// r.URL.Query reads nothing from a query with more parameters than its limit.
	for pair := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if !IsTokenParam(pair) {
			continue
		}

		_, value, _ := strings.Cut(pair, "=")
		if value, err := url.QueryUnescape(value); err == nil {
			candidates = append(candidates, value)
		}
	}

	tokens := &Tokens{}
	for _, token := range candidates {
		if token = strings.TrimSpace(token); !hasTokenShape(token) {
			continue
		}

		tokens.values = append(tokens.values, token)
		if whole := lineBreaks.Replace(token); whole != token {
			tokens.values = append(tokens.values, whole)
		}
	}

	return tokens
}

// hasTokenShape reports whether value has the shape of a signed JWT token:
// three base64url parts joined by dots, the first a JSON object with an "alg".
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

// UnmarshalText sets k from the name of a member.
func (k *isAlg) UnmarshalText(name []byte) error {
	*k = string(name) == "alg"
	return nil
}

// bearerToken returns the JWT token in the Authorization header of r: what
// follows the word Bearer, in any letter case, and a space, or all of it.
func bearerToken(r *http.Request) string {
	return withoutPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// authorizationToken returns what bearerToken does, also when no space follows
// the word, so that a token refused for that is still known.
func authorizationToken(r *http.Request) string {
	return withoutPrefix(r.Header.Get("Authorization"), "Bearer")
}

// withoutPrefix returns value without prefix, in any letter case, that it may
// start with.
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

// ValidateJWTHS256 validates a JWT token using the HS256 algorithm,
// the token can be passed in the "Authorization" header or in the
// "token" query parameter.
func ValidateJWTHS256(warnFunctionf func(string, ...interface{}), loggedInFunction func(string), jwtSigningKey string, validateTimedJWT bool) func(http.Handler) http.Handler {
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

			// Check for errors during parsing (includes signature validation errors and method mismatch errors)
			tkn, err := jwt.ParseWithClaims(token, &claims, signMethod([]byte(jwtSigningKey)))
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
				now := time.Now()

				// Check for missing 'exp' claim first
				if _, ok := claims["exp"]; !ok {
					warnFunctionf("JWT token validation failed: missing 'exp' claim for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// Claim exists, now try to get it as a NumericDate
				exp, err := claims.GetExpirationTime()
				if err != nil {
					warnFunctionf("JWT token validation failed: invalid 'exp' claim value for url: %s: %s", urlPath, err.Error())
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// The jwt library returns no date for a claim that is zero.
				if exp == nil {
					warnFunctionf("JWT token validation failed: zero 'exp' claim for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// Now compare the time directly
				if now.After(exp.Time) {
					warnFunctionf("JWT token validation failed: token expired for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// We check for 'iat' existence first
				if _, ok := claims["iat"]; !ok {
					warnFunctionf("JWT token validation failed: missing 'iat' claim for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// Claim exists, now try to get it as a NumericDate
				iss, err := claims.GetIssuedAt()
				if err != nil {
					warnFunctionf("JWT token validation failed: invalid 'iat' claim value for url: %s: %s", urlPath, err.Error())
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				if iss == nil {
					warnFunctionf("JWT token validation failed: zero 'iat' claim for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}

				// Now compare the time directly
				if now.Before(iss.Time) {
					warnFunctionf("JWT token validation failed: token issued in the future for url: %s", urlPath)
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
			}

			// Logging successful authentication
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

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		v = strings.TrimSpace(v)

		if v != "" {
			return v
		}
	}

	return ""
}
