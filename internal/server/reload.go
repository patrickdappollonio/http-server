package server

import (
	"fmt"
	"net/http"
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

// reload uses the server that load returns, and logs how that went. Nothing
// changes if load fails, or once stopping is closed.
func (a *reloadable) reload(load func() (*Server, error), stopping <-chan struct{}) {
	logOutput := a.running.LogOutput
	fmt.Fprintln(logOutput, "Reload requested: reading the settings file and the redirection rules again")

	select {
	case <-stopping:
		fmt.Fprintln(logOutput, "Reload not applied: the server is stopping")
		return
	default:
	}

	next, err := load()
	if err == nil {
		err = a.use(next)
	}

	if err != nil {
		for line := range strings.Lines(err.Error()) {
			a.running.printWarningf("%s", strings.TrimSuffix(line, "\n"))
		}
		fmt.Fprintln(logOutput, "Reload not applied: the server keeps running with the settings it had")
		return
	}

	next.printWarnings()
	fmt.Fprintln(logOutput, "Reload applied: new requests use the new settings")
}
