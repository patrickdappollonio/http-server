package middlewares

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
)

// DisableAccessToFile answers with statusCode when the URL path has a "." or
// ".." segment, or ends in a name that fn reports as disabled.
func DisableAccessToFile(fn func(string) bool, statusCode int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			segments := strings.Split(r.URL.Path, "/")
			hasDots := slices.Contains(segments, ".") || slices.Contains(segments, "..")

			if hasDots || fn(filepath.Base(r.URL.Path)) {
				http.Error(w, fmt.Sprintf("%d %s", statusCode, strings.ToLower(http.StatusText(statusCode))), statusCode)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}
