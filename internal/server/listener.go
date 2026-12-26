package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownTimeout is how long a stop request waits for open connections.
var shutdownTimeout = 5 * time.Minute

// requestTimeout is how long a visitor has to send a whole request, body included.
var requestTimeout = 10 * time.Second

// idleTimeout is how long a connection stays open between requests. Google Cloud's
// application load balancer reuses connections that have been idle for up to 10 minutes.
var idleTimeout = 11 * time.Minute

func (s *Server) ListenAndServe() error {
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

	// Set up an initial server
	srv := &http.Server{
		Addr:        fmt.Sprintf(":%d", s.Port),
		Handler:     s.router(),
		ReadTimeout: requestTimeout,
		IdleTimeout: idleTimeout,
	}

	// Create a signal to wait for an error
	done := make(chan error, 1)

	// Closed once the stop request is logged, so the farewell comes after it
	stopLogged := make(chan struct{})

	// Closed once the farewell is logged, so a normal stop does not lose it
	farewellLogged := make(chan struct{})

	// Start the server asynchronously
	go func() {
		fmt.Fprintln(s.LogOutput, "Starting server...")
		if err := srv.ListenAndServe(); err != nil {
			if err != http.ErrServerClosed {
				done <- fmt.Errorf("unable to start server: %w", err)
			} else {
				<-stopLogged
				fmt.Fprintln(s.LogOutput, "Server closed. Bye!")
				close(farewellLogged)
			}
		}
	}()

	// Wait for a closing signal
	go func() {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		<-ctx.Done()

		nctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		// Logging can block when nothing reads the output, so it must not
		// hold back closing the listener or the shutdown deadline.
		go func() {
			fmt.Fprintln(s.LogOutput, "Requesting server to stop. Please wait...")
			close(stopLogged)
		}()

		err := srv.Shutdown(nctx)
		if err == nil {
			select {
			case <-farewellLogged:
			case <-nctx.Done():
			}
		}

		done <- err
	}()

	return <-done
}
