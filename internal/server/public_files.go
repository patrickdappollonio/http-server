package server

import (
	"path"
	"path/filepath"
	"strings"
)

// localName converts the URL path of a file, without its path prefix, to a name
// inside the served folder. It returns false for a path no file there can have.
func localName(urlPath string) (string, bool) {
	name := path.Clean(strings.TrimLeft(urlPath, "/"))

	if filepath.Separator != '/' {
		if strings.ContainsRune(name, filepath.Separator) {
			return "", false
		}

		for segment := range strings.SplitSeq(name, "/") {
			// Windows ignores trailing dots and spaces, so ".. " can mean "..".
			if segment != "." && strings.TrimRight(segment, ". ") != segment {
				return "", false
			}
		}
	}

	return filepath.FromSlash(name), filepath.IsLocal(name)
}
