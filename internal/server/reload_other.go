//go:build !unix

package server

import "os"

// ReloadRequests returns a channel that never receives: this system has no
// signal to ask for the settings to be read again.
func ReloadRequests() <-chan os.Signal {
	return nil
}
