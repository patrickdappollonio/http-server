package server

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"

	"github.com/patrickdappollonio/http-server/internal/middlewares"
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
	files := http.FileServer(http.FS(assets))
	etags := s.assetETags()

	// Create a static handler that auto-removes the prefix from the request
	handler := http.StripPrefix(prefix, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if etag, ok := etags[strings.TrimPrefix(r.URL.Path, "/")]; ok {
			w.Header().Set("ETag", etag())
		}
		files.ServeHTTP(w, r)
	}))

	// Return the file server handler
	return func(w http.ResponseWriter, r *http.Request) {
		// Set the cache control header
		w.Header().Set("Cache-Control", "public, max-age=31536000")
		// The type the system has for a script can be one that browsers, told
		// not to guess, don't run
		if path.Ext(r.URL.Path) == ".js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}

		handler.ServeHTTP(w, r)
	}
}

// assetETags returns a function for every asset that gets an ETag, by path. Each
// one calculates the ETag on its first call: assets never change.
func (s *Server) assetETags() map[string]func() string {
	etags := make(map[string]func() string)

	fs.WalkDir(assets, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		info, err := entry.Info()
		if err != nil || !s.hasETag(0, info.Size()) {
			return err //nolint:wrapcheck // the error already names the path
		}

		etags[name] = sync.OnceValue(func() string {
			content, _ := assets.ReadFile(name)
			return middlewares.EtagOf(content)
		})
		return nil
	})

	return etags
}
