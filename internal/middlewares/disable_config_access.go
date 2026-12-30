package middlewares

import (
	"fmt"
	"net/http"
	"strings"
)

// DisableAccessToFile answers with statusCode when any segment of the URL path
// after prefix is "." or "..", or is a name that fn reports as disabled.
func DisableAccessToFile(prefix string, fn func(string) bool, statusCode int) func(http.Handler) http.Handler {
	errMsg := fmt.Sprintf("%d %s", statusCode, strings.ToLower(http.StatusText(statusCode)))

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for segment := range strings.SplitSeq(strings.TrimPrefix(r.URL.Path, prefix), "/") {
				if segment == "" {
					continue
				}
				if segment == "." || segment == ".." || fn(segment) {
					http.Error(w, errMsg, statusCode)
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}
