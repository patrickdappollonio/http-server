package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

var shutdownTimeout = 5 * time.Minute

// farewellTimeout caps waiting for the closing log line, matching errorPrintTimeout in main.go.
var farewellTimeout = 5 * time.Second

var requestTimeout = 10 * time.Second

// idleTimeout exceeds Google Cloud ALB's 10-minute idle keep-alive window.
var idleTimeout = 11 * time.Minute

// ListenAndServe answers requests until the program is asked to stop.
func (s *Server) ListenAndServe() error {
	return s.ListenAndReload(nil, nil)
}

// ListenAndReload serves requests like ListenAndServe and reloads settings via
// load on each signal from reloads; if load fails, the running settings stay.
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

	done := make(chan error, 2)

	// Closed once the stop request is logged, so the farewell comes after it
	stopLogged := make(chan struct{})

	// Closed once the farewell is logged, so a normal stop does not lose it
	farewellLogged := make(chan struct{})

	stopping := make(chan struct{})
	closeStopping := sync.OnceFunc(func() { close(stopping) })

	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	ended := make(chan struct{})
	var wg sync.WaitGroup
	defer func() {
		closeStopping()
		close(ended)
		stopSignals()
		wg.Wait()
	}()

	if reloads != nil {
		wg.Go(func() {
			for {
				select {
				case <-ended:
					return
				default:
				}
				select {
				case <-ended:
					return
				case _, ok := <-reloads:
					if !ok {
						return
					}
					site.reload(load, stopping)
				}
			}
		})
	}

	go func() {
		fmt.Fprintln(logOutput, "Starting server...")
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			<-stopLogged
			fmt.Fprintln(logOutput, "Server closed. Bye!")
			close(farewellLogged)
			return
		}
		if err != nil {
			done <- fmt.Errorf("unable to start server: %w", err)
		}
	}()

	wg.Go(func() {
		done <- waitForShutdown(sigCtx, srv, logOutput, ended, closeStopping, stopLogged, farewellLogged)
	})

	return <-done
}

func waitForShutdown(ctx context.Context, srv *http.Server, logOutput io.Writer, ended <-chan struct{}, closeStopping func(), stopLogged chan<- struct{}, farewellLogged <-chan struct{}) error {
	select {
	case <-ended:
		return nil
	case <-ctx.Done():
		select {
		case <-ended:
			return nil
		default:
		}
	}
	closeStopping()

	nctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()

	// Logging can block when nothing reads the output, so it must not
	// hold back closing the listener or the shutdown deadline.
	go func() {
		fmt.Fprintln(logOutput, "Requesting server to stop. Please wait...")
		close(stopLogged)
	}()

	if err := srv.Shutdown(nctx); err != nil {
		return err //nolint:wrapcheck // returned as-is by ListenAndReload
	}

	timer := time.NewTimer(farewellTimeout)
	defer timer.Stop()
	select {
	case <-farewellLogged:
	case <-ended:
	case <-timer.C:
	case <-nctx.Done():
	}

	return nil
}
