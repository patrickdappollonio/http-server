package server

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

// A path that goes through more links than maxLinks, the limit Linux has, or
// more segments than maxSegments, those of its links included, is a loop.
const (
	maxLinks    = 40
	maxSegments = 1000
)

// maxLooks is how often a request looks for something that keeps being replaced.
const maxLooks = 10

// errLoop is returned for paths that go over the limits.
var errLoop = errors.New("path goes through too many links or folders")

// errNotPublic is returned for files that exist but are not for visitors. The
// errors that wrap it say why, for the log only.
var (
	errNotPublic = errors.New("file is not public")
	errOutside   = fmt.Errorf("%w: it leads outside the served folder", errNotPublic)
	errPrivate   = fmt.Errorf("%w: it is a private file", errNotPublic)
	errFolder    = fmt.Errorf("%w: it is a folder", errNotPublic)
	errIrregular = fmt.Errorf("%w: it is not a regular file or a folder", errNotPublic)
	errReplaced  = fmt.Errorf("%w: it was replaced during the request", errNotPublic)
)

// errImpossible is returned for paths behind a link that no file can have.
var errImpossible = errors.New("no file can have this path")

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

// resolvePublic returns the served folder and the path inside it that name
// leads to, both free of links. It fails with errImpossible, or with errNotPublic
// for what is outside, hidden, or behind a link that can't be followed.
func (s *Server) resolvePublic(name string) (string, string, error) {
	served, err := filepath.Abs(s.Path)
	if err != nil {
		return "", "", fmt.Errorf("unable to generate absolute path for %q: %w", s.Path, err)
	}

	root, err := evalLinks(served)
	if err != nil {
		return "", "", err
	}

	location, err := evalLinksFrom(root, name)
	if err != nil {
		if errors.Is(err, errLoop) {
			return "", "", fmt.Errorf("%w: %w", errNotPublic, errLoop)
		}
		if errors.Is(err, fs.ErrNotExist) || !hasLink(root, name) {
			return "", "", err
		}
		if isImpossible(name, err) {
			return "", "", fmt.Errorf("%w: %w", errImpossible, err)
		}

		// Visitors must not learn what a link leads to, so this is a refusal too.
		if failed, ok := errors.AsType[*fs.PathError](err); ok {
			if _, inside := fileInPath(root, failed.Path); !inside {
				return "", "", fmt.Errorf("%w: %w", errOutside, err)
			}
		}
		return "", "", fmt.Errorf("%w: %w", errNotPublic, err)
	}

	inside, err := filepath.Rel(root, location)
	if err != nil || !filepath.IsLocal(inside) {
		return "", "", errOutside
	}

	for segment := range strings.SplitSeq(inside, string(filepath.Separator)) {
		if s.isFiltered(segment) {
			return "", "", errPrivate
		}
	}

	return root, inside, nil
}

// usePublic is useInside for what name leads to. A 404 gets a second look
// first: links get re-pointed.
//
//nolint:ireturn // returns whatever type the caller's function makes
func usePublic[T any](s *Server, name string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	return lookAgain(isMissing, func() (T, error) {
		served, inside, err := s.resolvePublic(name)
		if err != nil {
			var zero T
			return zero, err
		}
		return useInside(served, inside, fn)
	})
}

// lookAgain calls look once more if again accepts its error. Looks during which
// something is replaced don't count, up to maxLooks in all.
//
//nolint:ireturn // returns whatever type the caller's function makes
func lookAgain[T any](again func(error) bool, look func() (T, error)) (T, error) {
	failures := 0
	for looks := 1; ; looks++ {
		result, err := look()
		if err == nil || !again(err) || looks == maxLooks {
			return result, err
		}

		if !errors.Is(err, errReplaced) {
			failures++
		}
		if failures > 1 {
			return result, err
		}
	}
}

// asFolder at the end of a path makes opening it fail for a named pipe, which
// otherwise waits for a writer.
const asFolder = string(filepath.Separator) + "."

// useInside calls fn with the folder that has the last segment of inside, a
// path in served free of links, and that segment. A link that took the place of
// a folder since inside was resolved is not followed.
//
//nolint:ireturn // returns whatever type the caller's function makes
func useInside[T any](served, inside string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	var zero T

	location := served
	if runtime.GOOS != "windows" {
		location += asFolder
	}
	folder, err := os.OpenRoot(location)
	if err != nil {
		return zero, withPath(err, served)
	}
	defer func() { folder.Close() }()

	segments := strings.Split(inside, string(filepath.Separator))
	last := len(segments) - 1
	for i, segment := range segments[:last] {
		next, err := openFolder(folder, segment)
		if err != nil {
			return zero, withPath(err, filepath.Join(segments[:i+1]...))
		}
		folder.Close()
		folder = next
	}

	result, err := fn(folder, segments[last])
	if last == 0 && leavesRoot(folder, err) {
		return zero, errOutside
	}
	if metLink(folder, err) {
		return zero, errReplaced
	}
	return result, withPath(err, inside)
}

// withPath returns err with location as the path it names, if it names one.
func withPath(err error, location string) error {
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		return &fs.PathError{Op: failed.Op, Path: location, Err: failed.Err}
	}
	return err
}

// openFolder opens the folder called name in parent, unless name is a link.
func openFolder(parent *os.Root, name string) (*os.Root, error) {
	folder, err := parent.OpenRoot(name + asFolder)
	if metLink(parent, err) {
		return nil, errReplaced
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	// A link is a file of its own, so it differs from the folder it leads to.
	opened, err := folder.Stat(".")
	if err == nil {
		var named os.FileInfo
		if named, err = parent.Lstat(name); err == nil && !os.SameFile(opened, named) {
			err = errReplaced
		}
	}
	if err != nil {
		folder.Close()
		return nil, err
	}
	return folder, nil
}

// metLink returns true if err, from looking up a name in folder that was not a
// link before, means that it is a link now, or not a folder anymore.
func metLink(folder *os.Root, err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || leavesRoot(folder, err)
}

// leavesRoot returns true if err is what root answers for a path leading out
// of it. The os package keeps that error to itself, so root is asked for it.
func leavesRoot(root *os.Root, err error) bool {
	if err == nil {
		return false
	}

	var refusal *fs.PathError
	_, absolute := root.Lstat(string(filepath.Separator))
	return errors.As(absolute, &refusal) && errors.Is(err, refusal.Err)
}

// statPublic describes the file or folder that name leads to.
//
//nolint:ireturn // os.FileInfo is what stat calls return
func (s *Server) statPublic(name string) (os.FileInfo, error) {
	return usePublic(s, name, func(folder *os.Root, base string) (os.FileInfo, error) {
		return s.checkPublic(folder.Lstat(base))
	})
}

// openPublic opens the file that name leads to.
func (s *Server) openPublic(name string) (*os.File, error) {
	return usePublic(s, name, func(folder *os.Root, base string) (*os.File, error) {
		return s.openChecked(folder.Lstat, func(name string) (*os.File, error) {
			return folder.OpenFile(name, openWithoutWaiting, 0)
		}, base)
	})
}

// openPublicFolder opens the folder that name leads to as a root of its own,
// which keeps describing that folder's entries if the folder is moved.
func (s *Server) openPublicFolder(name string) (*os.Root, error) {
	return usePublic(s, name, openFolder)
}

// openWithoutWaiting opens a file for reading, and a named pipe without waiting
// for a writer.
const openWithoutWaiting = os.O_RDONLY | syscall.O_NONBLOCK

// openChecked opens the file that stat and open find at location, if
// checkPublicFile allows it.
func (s *Server) openChecked(stat func(string) (os.FileInfo, error), open func(string) (*os.File, error), location string) (*os.File, error) {
	// Opening a device can have effects of its own, so look at the file first.
	found, err := stat(location)
	if err := s.checkPublicFile(found, err); err != nil {
		return nil, err
	}

	f, err := open(location)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	opened, err := f.Stat()
	err = s.checkPublicFile(opened, err)
	if err == nil && !os.SameFile(found, opened) {
		err = errReplaced
	}
	if err != nil {
		f.Close()
		return nil, err
	}

	return f, nil
}

// checkPublicFile is checkPublic for where a folder is not an answer either.
func (s *Server) checkPublicFile(info os.FileInfo, err error) error {
	info, err = s.checkPublic(info, err)
	if err == nil && info.IsDir() {
		return errFolder
	}
	return err
}

// checkPublic takes the result of a stat call and returns errNotPublic if it
// describes the settings file, the rules file, or neither a file nor a folder.
// Links are resolved before, so one it describes took the place of something.
//
//nolint:ireturn // passes on the os.FileInfo of a stat call
func (s *Server) checkPublic(info os.FileInfo, err error) (os.FileInfo, error) {
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errReplaced
	}
	if !info.IsDir() && !isRegular(info) {
		return nil, errIrregular
	}
	if isAnyOf(info, s.privateFiles()) {
		return nil, errPrivate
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
		return "", errPrivate
	}

	if err := s.checkPublicFile(os.Stat(location)); err != nil {
		return "", err
	}

	return location, nil
}

// openNotFoundPage opens the custom 404 page. Any failure gets another look: a
// link that changes during the first one can make it fail in several ways.
func (s *Server) openNotFoundPage() (*os.File, error) {
	always := func(error) bool { return true }
	return lookAgain(always, func() (*os.File, error) {
		location, err := s.resolveNotFoundPage()
		if err != nil {
			return nil, err
		}
		return s.openChecked(os.Stat, func(name string) (*os.File, error) {
			return os.OpenFile(name, openWithoutWaiting, 0)
		}, location)
	})
}

// isRegular returns true for files with stored content, unlike pipes and
// devices. Go reports some of them on Windows, like cloud files, as irregular.
func isRegular(info os.FileInfo) bool {
	return info.Mode().Type()&^fs.ModeIrregular == 0
}

// LoadedFile identifies a file that was read at startup.
type LoadedFile struct {
	info os.FileInfo

	// While a file is open, the system can't give its identity to a new one.
	file *os.File
}

// ReadLoadedFile returns the contents and the identity of the regular file at
// location, both taken from the same open file.
func ReadLoadedFile(location string) ([]byte, *LoadedFile, error) {
	f, err := os.Open(location)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // the error already names the path
	}

	data, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		return nil, nil, err //nolint:wrapcheck // the error already names the path
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err //nolint:wrapcheck // the error already names the path
	}

	// Windows doesn't let anyone replace a file that is open.
	if runtime.GOOS == "windows" {
		f.Close()
	}

	return data, &LoadedFile{info: info, file: f}, nil
}

// privateFiles describes the settings and rules files, both the ones read at
// startup and the ones their paths lead to now, whatever their real names are.
func (s *Server) privateFiles() []os.FileInfo {
	var files []os.FileInfo
	for _, loaded := range []*LoadedFile{s.LoadedSettings, s.loadedRules} {
		if loaded != nil {
			files = append(files, loaded.info)
		}
	}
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

// hasLink returns true if a segment of name, inside root, is a link that can
// be reached.
func hasLink(root, name string) bool {
	location := root
	for segment := range strings.SplitSeq(name, string(filepath.Separator)) {
		location = filepath.Join(location, segment)

		info, err := os.Lstat(location) //nolint:gosec // only looks for links; files are opened through os.Root
		if err != nil {
			return false
		}
		if isLink(info) {
			return true
		}
	}
	return false
}

// isImpossible returns true if err, the failure to look up name, means that no
// file can have that path: it goes on after a file, or a name in it is not valid.
func isImpossible(name string, err error) bool {
	if strings.ContainsRune(name, 0) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ENAMETOOLONG) {
		return true
	}

	// Windows has its own errors for names that are too long or not valid.
	const (
		invalidName = syscall.Errno(123)
		nameTooLong = syscall.Errno(206)
	)
	return runtime.GOOS == "windows" && (errors.Is(err, invalidName) || errors.Is(err, nameTooLong))
}

// isLink returns true for symbolic links and for Windows directory junctions,
// which Go reports as irregular files.
func isLink(info os.FileInfo) bool {
	return info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0
}

// readsAsElsewhere returns true if link, in folder, leads to something else
// than its text does. Links of /proc into another container do: their text is a
// path there. They have no size, unlike most links.
func readsAsElsewhere(folder, link string, info os.FileInfo, text string) bool {
	if runtime.GOOS != "linux" || info.Size() == int64(len(text)) {
		return false
	}

	if !filepath.IsAbs(text) {
		text = folder + string(filepath.Separator) + text
	}
	linked, err := os.Stat(link)
	if err != nil {
		return false
	}
	read, err := os.Stat(text)
	return err != nil || !os.SameFile(linked, read)
}

// evalLinks resolves every link in an absolute path. Unlike
// filepath.EvalSymlinks, it also follows Windows directory junctions.
func evalLinks(location string) (string, error) {
	volume := filepath.VolumeName(location)
	return evalLinksFrom(volume+string(filepath.Separator), location[len(volume):])
}

// evalLinksFrom is evalLinks for name inside folder, a path free of links.
func evalLinksFrom(folder, name string) (string, error) {
	separator := string(filepath.Separator)
	location := filepath.Join(folder, name)
	resolved := folder
	pending := strings.Split(name, separator)

	for links, segments := 0, 0; len(pending) > 0; {
		segment := pending[0]
		pending = pending[1:]

		if segment == "" || segment == "." {
			continue
		}

		segments++
		if segments > maxSegments {
			return "", fmt.Errorf("unable to resolve %q: %w", location, errLoop)
		}

		if segment == ".." {
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, segment)
		info, err := os.Lstat(next) //nolint:gosec // only resolves links; files are opened through os.Root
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

		links++
		if links > maxLinks {
			return "", fmt.Errorf("unable to resolve %q: %w", location, errLoop)
		}

		if readsAsElsewhere(resolved, next, info, target) {
			resolved = next
			continue
		}

		target = filepath.FromSlash(target)
		volume := filepath.VolumeName(target)
		if volume != "" || strings.HasPrefix(target, separator) {
			resolved = cmp.Or(volume, filepath.VolumeName(resolved)) + separator
		}
		pending = append(strings.Split(target[len(volume):], separator), pending...)
	}

	if runtime.GOOS != "windows" {
		return resolved, nil
	}

	// Give short names and other spellings their one true form.
	return filepath.EvalSymlinks(resolved) //nolint:wrapcheck // the error already names the path
}
