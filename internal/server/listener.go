package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// shutdownTimeout is how long a stop request waits for open connections.
var shutdownTimeout = 5 * time.Minute

// farewellTimeout caps waiting for the closing log line, matching errorPrintTimeout in main.go.
var farewellTimeout = 5 * time.Second

// requestTimeout is how long a visitor has to send a whole request, body included.
var requestTimeout = 10 * time.Second

// idleTimeout is how long a connection stays open between requests. Google Cloud's
// application load balancer reuses connections that have been idle for up to 10 minutes.
var idleTimeout = 11 * time.Minute

// ListenAndServe answers requests until the program is asked to stop.
func (s *Server) ListenAndServe() error {
	return s.ListenAndReload(nil, nil)
}

// ListenAndReload is ListenAndServe for settings that can change: at each of
// reloads, a server that load fills in with settings takes over the requests that
// come from then on. If load fails, the running settings stay.
func (s *Server) ListenAndReload(reloads <-chan os.Signal, load func(next *Server) error) error {
	site := &reloadable{}
	if err := site.use(s); err != nil {
		return err
	}

	// What runs until the end keeps no reference to s, which a reload replaces
	logOutput := s.LogOutput

	if s.GzipEnabled {
		fmt.Fprintln(logOutput, "Gzip enabled for all requests")
	}

	// Set up an initial server
	srv := &http.Server{
		Addr:        fmt.Sprintf(":%d", s.Port),
		Handler:     site,
		ReadTimeout: requestTimeout,
		IdleTimeout: idleTimeout,
		ErrorLog:    log.New(logOutput, "", 0),
	}

	// Create a signal to wait for an error
	done := make(chan error, 1)

	// Closed once the stop request is logged, so the farewell comes after it
	stopLogged := make(chan struct{})

	// Closed once the farewell is logged, so a normal stop does not lose it
	farewellLogged := make(chan struct{})

	// Closed once a stop is requested
	stopping := make(chan struct{})

	// Closed when the server ends
	ended := make(chan struct{})
	defer close(ended)

	// Reload one at a time
	go func() {
		for {
			select {
			case <-ended:
				return
			case <-reloads:
				site.reload(load, stopping)
			}
		}
	}()

	// Start the server asynchronously
	go func() {
		fmt.Fprintln(logOutput, "Starting server...")
		if err := srv.ListenAndServe(); err != nil {
			if err != http.ErrServerClosed {
				done <- fmt.Errorf("unable to start server: %w", err)
			} else {
				<-stopLogged
				fmt.Fprintln(logOutput, "Server closed. Bye!")
				close(farewellLogged)
			}
		}
	}()

	// Wait for a closing signal
	go func() {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGINT, syscall.SIGTERM)
		defer cancel()

		<-ctx.Done()
		close(stopping)

		nctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		// Logging can block when nothing reads the output, so it must not
		// hold back closing the listener or the shutdown deadline.
		go func() {
			fmt.Fprintln(logOutput, "Requesting server to stop. Please wait...")
			close(stopLogged)
		}()

		err := srv.Shutdown(nctx)
		if err == nil {
			timer := time.NewTimer(farewellTimeout)
			defer timer.Stop()
			select {
			case <-farewellLogged:
			case <-timer.C:
			case <-nctx.Done():
			}
		}

		done <- err
	}()

	return <-done
}
