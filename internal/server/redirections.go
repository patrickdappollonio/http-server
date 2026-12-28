package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strconv"

	"github.com/patrickdappollonio/http-server/internal/redirects"
)

// redirectionsPath is the path to the redirections file
const redirectionsPath = "_redirections"

// getPathToRedirectionsFile returns the path to the redirections file
// with the current http-server "served" directory
func (s *Server) getPathToRedirectionsFile() string {
	return path.Join(s.Path, redirectionsPath)
}

// shownRedirectionsFile returns the redirections file for a startup error,
// without its path when the path may hold a secret.
func (s *Server) shownRedirectionsFile() string {
	file := s.getPathToRedirectionsFile()
	if MayHoldSecret(file) {
		return strconv.Quote(redirectionsPath) + " in the served folder"
	}

	return strconv.Quote(file)
}

// LoadRedirectionsIfEnabled loads the redirections file if redirections are enabled
func (s *Server) LoadRedirectionsIfEnabled() error {
	// If redirections are disabled, return immediately
	if s.DisableRedirects {
		return nil
	}

	// Load the redirections file
	info, err := os.Stat(s.getPathToRedirectionsFile())
	if err == nil && !isRegular(info) {
		return fmt.Errorf("redirections file %s is not a regular file", s.shownRedirectionsFile())
	}

	b, loaded, err := ReadLoadedFile(s.getPathToRedirectionsFile())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}

		// The cause repeats the path
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok && MayHoldSecret(s.getPathToRedirectionsFile()) {
			err = pathErr.Err
		}

		return fmt.Errorf("unable to read redirections file at %s: %w", s.shownRedirectionsFile(), err)
	}
	s.loadedRules = loaded

	// Parse the redirections file
	engine, err := redirects.New(string(b))
	if err != nil {
		return fmt.Errorf("redirection error on file %s: %w", s.shownRedirectionsFile(), err)
	}

	// With JWT, requests can carry a token that belongs to this site only
	if s.JWTSigningKey != "" {
		if err := engine.KeepTokenOnSite(); err != nil {
			return fmt.Errorf("redirection error on file %s: %w", s.shownRedirectionsFile(), err)
		}
	}

	// Set the redirections engine
	s.redirects = engine
	return nil
}
