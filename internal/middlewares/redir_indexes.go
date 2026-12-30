package middlewares

import (
	"net/http"
	"strings"
)

var indexes = [...]string{"index.html", "index.htm"}

// RedirectIndexes redirects requests whose path ends in a known index file
// back to their directory path using statusCode.
func RedirectIndexes(statusCode int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for _, index := range indexes {
				if prefix, ok := strings.CutSuffix(r.URL.Path, index); ok {
					target := KeepOnSite(prefix)
					http.Redirect(w, r, target, statusCode) //nolint:gosec // target is the request path kept on this site, so it is always same-origin
					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

// unsafeInPath percent-encodes what a browser does not take as written in a
// path: it reads a backslash as a slash and skips tabs and new lines.
var unsafeInPath = strings.NewReplacer(`\`, "%5C", "\t", "%09", "\n", "%0A", "\r", "%0D")

// KeepOnSite returns location, a path with an optional query, written so that
// every browser follows it to this site, as a single leading slash intends.
func KeepOnSite(location string) string {
	end := strings.IndexByte(location, '?')
	if end < 0 {
		end = len(location)
	}

	return "/" + strings.TrimLeft(unsafeInPath.Replace(location[:end]), "/") + location[end:]
}
