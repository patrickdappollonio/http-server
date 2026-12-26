package middlewares

import (
	"fmt"
	"net/http"
	"strings"
)

// PrivateCache is a middleware that lets only the visitor's own browser keep a
// response, and makes it ask the server again before each use.
func PrivateCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pw := &privateCacheWriter{ResponseWriter: w}
		pw.setCacheControl()
		next.ServeHTTP(pw, r)
	})
}

// privateCacheWriter keeps the header in place up to the moment it is sent:
// http.ServeContent removes it before it answers with an error.
type privateCacheWriter struct {
	http.ResponseWriter
}

func (w *privateCacheWriter) setCacheControl() {
	if w.Header().Get("Cache-Control") == "" {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *privateCacheWriter) WriteHeader(statusCode int) {
	w.setCacheControl()
	w.ResponseWriter.WriteHeader(statusCode)
}

// Write implements the http.ResponseWriter interface.
func (w *privateCacheWriter) Write(p []byte) (int, error) {
	w.setCacheControl()

	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		return n, fmt.Errorf("failed to write response: %w", err)
	}

	return n, nil
}

// NoStoreTokenRedirects is a middleware that keeps redirects out of every cache
// when the request or the destination carries a JWT token.
func NoStoreTokenRedirects(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&tokenRedirectWriter{
			ResponseWriter: w,
			requestToken:   strings.TrimSpace(bearerToken(r)) != "" || len(tokenParamSpans(r.URL.RequestURI())) > 0,
		}, r)
	})
}

// tokenRedirectWriter sets the header of redirects that involve a token.
type tokenRedirectWriter struct {
	http.ResponseWriter
	requestToken bool
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *tokenRedirectWriter) WriteHeader(statusCode int) {
	location := w.Header().Get("Location")
	if location != "" && (w.requestToken || len(tokenParamSpans(location)) > 0) {
		w.Header().Set("Cache-Control", "no-store")
	}

	w.ResponseWriter.WriteHeader(statusCode)
}
