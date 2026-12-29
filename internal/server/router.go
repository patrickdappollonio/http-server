package server

import (
	"fmt"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/patrickdappollonio/http-server/internal/middlewares"
)

func (s *Server) router() http.Handler {
	if s.PathPrefix == "" {
		s.PathPrefix = "/"
	}

	r := chi.NewRouter()

	// Allow logging all request to our custom logger
	r.Use(middlewares.LogRequest(s.LogOutput, logFormat, "token"))

	// Keep browsers from guessing the type of any answer
	r.Use(middlewares.NoSniff)

	r.Use(s.rejectTooManyQueryParams)

	// Recover the request in case of a panic
	r.Use(middleware.Recoverer)

	// Only allow specific methods in all our requests
	r.Use(middlewares.VerbsAllowed("GET", "HEAD"))

	// Disable access to specific files
	r.Use(middlewares.DisableAccessToFile(s.PathPrefix, s.isFiltered, http.StatusNotFound))

	// Enable basic authentication if needed
	basicAuth := func(next http.Handler) http.Handler { return next }
	if s.IsBasicAuthEnabled() {
		basicAuth = middleware.BasicAuth("http-server", map[string]string{
			s.Username: s.Password,
		})
	}

	// Limit how the responses behind a login can be cached
	privateCache := func(next http.Handler) http.Handler { return next }
	if s.IsBasicAuthEnabled() || s.JWTSigningKey != "" {
		privateCache = middlewares.PrivateCache
	}

	// Check if JWT authentication is enabled
	jwtAuth := func(next http.Handler) http.Handler { return next }
	if s.JWTSigningKey != "" {
		jwtAuth = middlewares.ValidateJWTHS256(
			s.printWarningf,
			func(str string) { fmt.Fprintln(s.LogOutput, str) },
			s.JWTSigningKey,
			s.ValidateTimedJWT,
		)
	}

	// Check if gzip is enabled
	if s.GzipEnabled {
		r.Use(middlewares.Gzip)
	}

	// Enable etag support for generated pages up to the size
	// limit, and only if the feature is enabled
	maxBodySize := s.etagMaxSizeBytes
	r.Use(middlewares.Etag(!s.ETagDisabled, maxBodySize))

	// Enable CORS if needed
	if s.CorsEnabled {
		r.Use(middlewares.EnableCORS)
	}

	// With JWT, redirects can hold a token in their request or destination
	if s.JWTSigningKey != "" {
		r.Use(middlewares.NoStoreTokenRedirects)
	}

	// Check if the redirect engine is enabled, and if so, load
	// the middleware for it
	if s.redirects != nil {
		r.Use(s.redirects.Middleware(s.LogOutput))
	}

	// Check if the request is against a URL ending on a known
	// index file, and if so, redirect to the directory
	r.Use(middlewares.RedirectIndexes(http.StatusMovedPermanently))

	// Create a route based on a path prefix, prevalidated that
	// the prefix is a valid prefix, and including any potential
	// authentication method
	routePrefix := path.Join(s.PathPrefix, "*")
	r.With(privateCache, basicAuth, jwtAuth).HandleFunc(routePrefix, s.showOrRender)

	// Create a route for static assets, including
	// the cache buster randomized string so we can
	// force reload the assets on each execution
	assetsPrefix := path.Join(s.PathPrefix, specialPath, s.cacheBuster)
	r.HandleFunc(path.Join(assetsPrefix, "assets", "*"), s.serveAssets(assetsPrefix))

	// Create a health check endpoint
	r.HandleFunc(path.Join(s.PathPrefix, specialPath, "health"), s.healthCheck)

	// Handle special path prefix cases
	if s.PathPrefix != "/" {
		// If the path prefix is not the root of the server, then we
		// can preemptively redirect users to the appropriate destination
		// so they don't see a not found error
		r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s.PathPrefix, http.StatusFound)
		})

		// Redirect path prefix without trailing slash to a canonical location
		r.HandleFunc(strings.TrimSuffix(s.PathPrefix, "/"), func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, s.PathPrefix, http.StatusMovedPermanently)
		})
	}

	return r
}

func (s *Server) rejectTooManyQueryParams(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if middlewares.HasTooManyQueryParams(r.URL.RawQuery) {
			s.printRequestWarningf(r, "rejected request to %q: too many query parameters", r.URL.Path)
			httpErrorf(http.StatusBadRequest, w, "too many query parameters")
			return
		}

		next.ServeHTTP(w, r)
	})
}
