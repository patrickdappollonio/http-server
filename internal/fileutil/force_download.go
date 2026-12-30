// Package fileutil provides utility functions for file operations.
package fileutil

import (
	"path/filepath"
	"slices"
	"strings"
)

// ShouldForceDownload reports whether filename matches forceExtensions (case-insensitively,
// by full path, base name, or extension) and is not equal to any entry in skipFiles.
func ShouldForceDownload(filename string, forceExtensions, skipFiles []string) bool {
	// Early return: if no force extensions are provided, nothing to force download
	if len(forceExtensions) == 0 {
		return false
	}

	if slices.Contains(skipFiles, filename) {
		return false
	}

	// Get the base filename for comparison
	baseFilename := filepath.Base(filename)

	// Prepare lowercase versions for case-insensitive comparisons
	lowerFilename := strings.ToLower(filename)
	lowerBaseFilename := strings.ToLower(baseFilename)

	// Check against force download extensions
	for _, ext := range forceExtensions {
		lowerExt := strings.ToLower(ext)

		// Check for exact match with full path
		if lowerFilename == lowerExt {
			return true
		}

		// Check for exact match with base filename (e.g., "Dockerfile")
		if lowerBaseFilename == lowerExt {
			return true
		}

		// Handle extension with leading dot (e.g., ".txt")
		if strings.HasPrefix(ext, ".") && strings.HasSuffix(lowerBaseFilename, lowerExt) {
			return true
		}

		// Handle extension without leading dot (e.g., "txt")
		if !strings.HasPrefix(ext, ".") && strings.HasSuffix(lowerBaseFilename, "."+lowerExt) {
			return true
		}
	}

	return false
}
