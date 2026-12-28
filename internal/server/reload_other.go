//go:build !unix

package server

import "os"

// ReloadRequests returns a channel that never receives: this system has no
// signal to ask for the settings to be read again.
func ReloadRequests() <-chan os.Signal {
	return nil
}

// isDeleted returns false, as the file is not kept open to tell.
func (f *LoadedFile) isDeleted() bool {
	return false
}
