//go:build unix

package server

import (
	"os"
	"os/signal"
	"syscall"
)

// ReloadRequests returns a channel notified when a reload is signaled;
// pending requests coalesce into one until received.
func ReloadRequests() <-chan os.Signal {
	requests := make(chan os.Signal, 1)
	signal.Notify(requests, syscall.SIGUSR1)
	return requests
}

// isDeleted returns true if no name leads to the file any more, so that no
// visitor can ask for it.
func (f *LoadedFile) isDeleted() bool {
	if f.file == nil {
		return false
	}

	info, err := f.file.Stat()
	if err != nil {
		return false
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 0
}
