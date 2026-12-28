package server

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
)

// reloadable answers each request from start to end with the settings in use
// when it came. Nothing here holds on to earlier ones.
type reloadable struct {
	running *Server
	handler atomic.Pointer[http.Handler]
}

// ServeHTTP implements the http.Handler interface.
func (a *reloadable) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*a.handler.Load()).ServeHTTP(w, r)
}

// use answers the requests that come from now on with the settings of s.
func (a *reloadable) use(s *Server) error {
	// Generate the appropriate templates for the entire server
	dltemplates, err := s.generateTemplates()
	if err != nil {
		return err
	}
	s.templates = dltemplates

	// Configure a cache buster if the option is enabled
	if !s.DisableCacheBuster {
		s.cacheBuster = s.version
	}

	handler := s.router()
	a.running = s
	a.handler.Store(&handler)
	return nil
}

// reload uses the server that load fills in, and logs how that went. The
// settings stay as they are if load fails, or once stopping is closed.
func (a *reloadable) reload(load func(next *Server) error, stopping <-chan struct{}) {
	before := a.running
	logOutput := before.LogOutput
	fmt.Fprintln(logOutput, "Reload requested: reading the settings file and the redirection rules again")

	select {
	case <-stopping:
		fmt.Fprintln(logOutput, "Reload not applied: the server is stopping")
		return
	default:
	}

	portChanged := false

	next := before.Successor()
	err := load(next)
	if err == nil {
		portChanged = next.Port != before.Port
		next.Port = before.Port
		err = a.use(next)
	}

	if err != nil {
		// The same settings go on in a server that also keeps the rejected files private
		same := *before
		same.earlierFiles = withPaths(next.loadedFiles(), slices.Concat(before.privatePaths(), next.privatePaths()))
		err = errors.Join(err, a.use(&same))

		for line := range strings.Lines(err.Error()) {
			before.printWarningf("%s", strings.TrimSuffix(line, "\n"))
		}
		fmt.Fprintln(logOutput, "Reload not applied: the server keeps running with the settings it had")
		return
	}

	if portChanged {
		next.printWarningf("The \"port\" setting changed, and that needs a restart: still listening on port %d", next.Port)
	}
	if before.hasLogin() && !next.hasLogin() {
		next.printWarningf("The new settings have no login: everyone who can reach the server can see its files")
	}
	next.printRedirections()
	next.printWarnings()
	fmt.Fprintln(logOutput, "Reload applied: new requests use the new settings")
}

// hasLogin returns true if visitors have to say who they are.
func (s *Server) hasLogin() bool {
	return s.IsBasicAuthEnabled() || s.JWTSigningKey != ""
}

// Successor returns a server that is ready to get the settings that replace the
// ones of s. It has nothing of s but what is still needed after that.
func (s *Server) Successor() *Server {
	return &Server{
		SettingsFile: s.SettingsFile,
		earlierFiles: slices.DeleteFunc(s.loadedFiles(), (*LoadedFile).isDeleted),
	}
}
