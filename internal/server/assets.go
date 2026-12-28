package server

import (
	"embed"
	"net/http"
	"path"
)

// Assets contains all the assets in the server/assets folder
//
//go:embed assets/*
var assets embed.FS

// serveAssets returns a handler that serves the assets from the code's "assets"
// folder as an embedded filesystem. The handler strips any potential prefix from
// the request path. Assets will be served after the server-wide prefix has been
// set.
func (s *Server) serveAssets(prefix string) func(http.ResponseWriter, *http.Request) {
	// Create a static handler that auto-removes the prefix from the request
	fs := http.StripPrefix(prefix, http.FileServer(http.FS(assets)))

	// Return the file server handler
	return func(w http.ResponseWriter, r *http.Request) {
		// Set the cache control header
		w.Header().Set("Cache-Control", "public, max-age=31536000")

		// The type the system has for a script can be one that browsers, told
		// not to guess, don't run
		if path.Ext(r.URL.Path) == ".js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}

		fs.ServeHTTP(w, r)
	}
}
