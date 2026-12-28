//go:build unix

package server

import (
	"os"
	"os/signal"
	"syscall"
)

// ReloadRequests returns a channel that receives when the operator asks for the
// settings to be read again. A request waits there until it is received, and
// more of them in the meantime count as one.
func ReloadRequests() <-chan os.Signal {
	requests := make(chan os.Signal, 1)
	signal.Notify(requests, syscall.SIGUSR1)
	return requests
}
