package middlewares

import "net/http"

// NoSniff tells browsers to use the content type of every answer as given,
// instead of guessing one from what the answer holds.
func NoSniff(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		next.ServeHTTP(w, r)
	})
}
