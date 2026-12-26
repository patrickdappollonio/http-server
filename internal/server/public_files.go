package server

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// maxLinks is how many links a path can go through before it counts as a loop.
const maxLinks = 255

// errNotPublic is returned for files that exist but are not for visitors.
var errNotPublic = errors.New("file is not public")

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

// resolvePublic returns where name, a path relative to the served folder, leads
// to. It returns errNotPublic if that is outside the served folder or hidden.
func (s *Server) resolvePublic(name string) (string, error) {
	served, err := filepath.Abs(s.Path)
	if err != nil {
		return "", fmt.Errorf("unable to generate absolute path for %q: %w", s.Path, err)
	}

	root, err := evalLinks(served)
	if err != nil {
		return "", err
	}

	location, err := evalLinks(filepath.Join(root, name))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) && hasLink(root, name) {
			// The failure may describe something outside the served folder.
			return "", errNotPublic
		}
		return "", err
	}

	inside, err := filepath.Rel(root, location)
	if err != nil || !filepath.IsLocal(inside) {
		return "", errNotPublic
	}

	for segment := range strings.SplitSeq(inside, string(filepath.Separator)) {
		if s.isFiltered(segment) {
			return "", errNotPublic
		}
	}

	return location, nil
}

// usePublic calls fn with the location that name leads to. A missing file gets
// a second look: a link may have been re-pointed after it was resolved.
func usePublic[T any](s *Server, name string, fn func(location string) (T, error)) (T, error) {
	use := func() (T, error) {
		location, err := s.resolvePublic(name)
		if err != nil {
			var zero T
			return zero, err
		}
		return fn(location)
	}

	result, err := use()
	if errors.Is(err, fs.ErrNotExist) {
		return use()
	}
	return result, err
}

// statPublic describes the file or folder that name leads to.
func (s *Server) statPublic(name string) (os.FileInfo, error) {
	return usePublic(s, name, func(location string) (os.FileInfo, error) {
		return s.checkPublic(os.Stat(location))
	})
}

// openPublic opens the file or folder that name leads to.
func (s *Server) openPublic(name string) (*os.File, error) {
	return usePublic(s, name, s.openChecked)
}

// openChecked opens the file or folder at location if checkPublic allows it.
func (s *Server) openChecked(location string) (*os.File, error) {
	// Opening a named pipe waits for a writer, so look at the file first.
	if _, err := s.checkPublic(os.Stat(location)); err != nil {
		return nil, err
	}

	f, err := os.Open(location) //nolint:gosec // callers pass resolved locations
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	if _, err := s.checkPublic(f.Stat()); err != nil {
		f.Close()
		return nil, err
	}

	return f, nil
}

// checkPublic takes the result of a stat call and returns errNotPublic if it
// describes the settings file, the rules file, or neither a file nor a folder.
func (s *Server) checkPublic(info os.FileInfo, err error) (os.FileInfo, error) {
	if err != nil {
		return nil, err
	}
	if (!info.IsDir() && !isRegular(info)) || isAnyOf(info, s.privateFiles()) {
		return nil, errNotPublic
	}
	return info, nil
}

// resolveNotFoundPage returns where the custom 404 page leads to, which may be
// outside the served folder, or errNotPublic if it can't be shown to visitors.
func (s *Server) resolveNotFoundPage() (string, error) {
	page, err := filepath.Abs(s.CustomNotFoundPage)
	if err != nil {
		return "", fmt.Errorf("unable to generate absolute path for %q: %w", s.CustomNotFoundPage, err)
	}

	location, err := evalLinks(page)
	if err != nil {
		return "", err
	}

	if s.isFiltered(filepath.Base(page)) || s.isFiltered(filepath.Base(location)) {
		return "", errNotPublic
	}

	info, err := s.checkPublic(os.Stat(location))
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errNotPublic
	}

	return location, nil
}

// isRegular returns true for files with stored content, unlike pipes and
// devices. Go reports some of them on Windows, like cloud files, as irregular.
func isRegular(info os.FileInfo) bool {
	return info.Mode().Type()&^fs.ModeIrregular == 0
}

// privateFiles describes the settings and rules files in use, whatever their
// real names are.
func (s *Server) privateFiles() []os.FileInfo {
	var files []os.FileInfo
	for _, location := range []string{s.SettingsFile, s.getPathToRedirectionsFile()} {
		if info, err := os.Stat(location); err == nil {
			files = append(files, info)
		}
	}
	return files
}

// isAnyOf returns true if info describes the same file on disk as any of files.
func isAnyOf(info os.FileInfo, files []os.FileInfo) bool {
	return slices.ContainsFunc(files, func(file os.FileInfo) bool {
		return os.SameFile(info, file)
	})
}

// hasLink returns true if any segment of name, inside root, is a link.
func hasLink(root, name string) bool {
	for ; name != "."; name = filepath.Dir(name) {
		if info, err := os.Lstat(filepath.Join(root, name)); err == nil && isLink(info) {
			return true
		}
	}
	return false
}

// isLink returns true for symbolic links and for Windows directory junctions,
// which Go reports as irregular files.
func isLink(info os.FileInfo) bool {
	return info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// evalLinks resolves every link in an absolute path. Unlike
// filepath.EvalSymlinks, it also follows Windows directory junctions.
func evalLinks(location string) (string, error) {
	separator := string(filepath.Separator)
	volume := filepath.VolumeName(location)
	resolved := volume + separator
	pending := strings.Split(location[len(volume):], separator)

	for links := 0; len(pending) > 0; {
		segment := pending[0]
		pending = pending[1:]

		if segment == "" || segment == "." {
			continue
		}
		if segment == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, segment)
		info, err := os.Lstat(next)
		if err != nil {
			return "", err //nolint:wrapcheck // the error already names the path
		}

		if !isLink(info) {
			resolved = next
			continue
		}

		target, err := os.Readlink(next)
		if err != nil {
			if info.Mode()&fs.ModeSymlink != 0 {
				return "", err //nolint:wrapcheck // the error already names the path
			}

			// Windows also reports files that are not links as irregular.
			resolved = next
			continue
		}

		if links++; links > maxLinks {
			return "", fmt.Errorf("too many links in %q", location)
		}

		target = filepath.FromSlash(target)
		volume := filepath.VolumeName(target)
		if volume != "" || strings.HasPrefix(target, separator) {
			resolved = cmp.Or(volume, filepath.VolumeName(resolved)) + separator
		}
		pending = append(strings.Split(target[len(volume):], separator), pending...)
	}

	// Give Windows short names and other spellings their one true form.
	return filepath.EvalSymlinks(resolved) //nolint:wrapcheck // the error already names the path
}
