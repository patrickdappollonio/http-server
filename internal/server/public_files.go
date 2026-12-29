package server

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/patrickdappollonio/http-server/internal/middlewares"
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

// errOtherRoot is returned when a path inside another process's root meets a
// link with a full path or steps back past that root.
var errOtherRoot = errors.New("a link with a full path, or a step back past the root of another process, can't be followed")

// errNotPublic is returned for files that exist but are not for visitors. The
// errors that wrap it say why, for the log only.
var (
	errNotPublic = errors.New("file is not public")
	errOutside   = fmt.Errorf("%w: it leads outside the served folder", errNotPublic)
	errPrivate   = fmt.Errorf("%w: it is a private file", errNotPublic)
	errFolder    = fmt.Errorf("%w: it is a folder", errNotPublic)
	errIrregular = fmt.Errorf("%w: it is not a regular file or a folder", errNotPublic)
	errReplaced  = fmt.Errorf("%w: it was replaced during the request", errNotPublic)
	errUnsure    = fmt.Errorf("%w: the server can't tell whether the served folder shows a folder on the way to it", errNotPublic)
)

// errServedFolder is returned for a served folder that can't be looked up.
var errServedFolder = errors.New("unable to find the served folder")

// errNoMounts is returned where the system tells nothing about mounts.
var errNoMounts = errors.New("no information about mounts")

// errImpossible is returned for paths that no file can have.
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

// resolvePublic returns the served folder and path inside it for name, free of
// links. Callers must call the returned release function when done with them.
func (s *Server) resolvePublic(name string) (string, string, func(), error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return "", "", noopRelease, fmt.Errorf("unable to generate absolute path for %q: %w", s.Path, err)
	}

	root, boundary, release, err := evalSetting(nil, served, true)
	if err != nil {
		release()
		if errors.Is(err, errOtherRoot) {
			return "", "", noopRelease, fmt.Errorf("%w: %w", errNotPublic, err)
		}
		return "", "", noopRelease, err
	}

	links := linkTargets{}
	location, _, err := evalLinksFrom(links, root, boundary, name, nil)
	if err != nil {
		if errors.Is(err, errOtherRoot) {
			release()
			return "", "", noopRelease, fmt.Errorf("%w: %w", errOutside, err)
		}
		if errors.Is(err, errLoop) {
			release()
			return "", "", noopRelease, fmt.Errorf("%w: %w", errNotPublic, errLoop)
		}
		if errors.Is(err, fs.ErrNotExist) {
			release()
			return "", "", noopRelease, err
		}
		if isImpossible(name, err) {
			release()
			return "", "", noopRelease, fmt.Errorf("%w: %w", errImpossible, err)
		}

		// Visitors must not learn what a link leads to, so this is a refusal too.
		if links.followed() {
			release()
			if failed, ok := errors.AsType[*fs.PathError](err); ok {
				if _, inside := fileInPath(root, failed.Path); !inside {
					return "", "", noopRelease, fmt.Errorf("%w: %w", errOutside, err)
				}
			}
			return "", "", noopRelease, fmt.Errorf("%w: %w", errNotPublic, err)
		}

		// The error can be about where a link leads that came after the look at
		// its name. Opening name itself follows no link, so it tells.
		location = filepath.Join(root, name)
	}

	inside, err := filepath.Rel(root, location)
	if err != nil || !filepath.IsLocal(inside) {
		release()
		return "", "", noopRelease, errOutside
	}

	if s.hasFiltered(inside) {
		release()
		return "", "", noopRelease, errPrivate
	}

	return root, inside, release, nil
}

// hasFiltered returns true if a segment of a local path is hidden from visitors.
func (s *Server) hasFiltered(location string) bool {
	return slices.ContainsFunc(strings.Split(location, string(filepath.Separator)), s.isFiltered)
}

// usePublic is useInside for what name leads to. A 404 gets a second look
// first: links get re-pointed.
//
//nolint:ireturn // returns whatever type the caller's function makes
func usePublic[T any](s *Server, name string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	return lookAgain(isMissing, func() (T, error) {
		served, inside, release, err := s.resolvePublic(name)
		if err != nil {
			var zero T
			return zero, err
		}
		defer release()

		result, err := useInside(served, inside, fn)
		if inside != name && errors.Is(err, fs.ErrPermission) {
			// Behind a link, this is a refusal as in resolvePublic.
			err = fmt.Errorf("%w: %w", errNotPublic, err)
		}
		return result, err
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
	if errors.Is(err, syscall.ENOTDIR) {
		return zero, errReplaced
	}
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
	if runtime.GOOS == "linux" && errors.Is(err, fs.ErrPermission) {
		// That can be about where a link led that is gone again. Opened only to
		// refer to it, name needs no permission, and is not followed as a link.
		held, heldErr := parent.OpenFile(name, oPath, 0)
		if heldErr != nil {
			return nil, heldErr //nolint:wrapcheck // the error already names the path
		}
		defer held.Close()
		if again, againErr := os.OpenRoot(pathOf(held) + asFolder); !lacksProc(againErr) {
			folder, err = again, againErr
		}
	}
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
	return usePublic(s, name, s.openFileIn)
}

// openFileIn opens the file called base in folder, unless it is a link.
func (s *Server) openFileIn(folder *os.Root, base string) (*os.File, error) {
	return s.openChecked(folder.Lstat, func(name string) (*os.File, error) {
		return openUnleased(func(flag int) (*os.File, error) { return folder.OpenFile(name, flag, 0) })
	}, base)
}

// openPublicFolder opens the folder that name leads to as a root of its own,
// which keeps describing that folder's entries if the folder is moved.
func (s *Server) openPublicFolder(name string) (*os.Root, error) {
	return usePublic(s, name, openFolder)
}

// openWithoutWaiting opens a file for reading, and a named pipe without waiting
// for a writer.
const openWithoutWaiting = os.O_RDONLY | syscall.O_NONBLOCK

// openUnleased calls open with openWithoutWaiting, and waits out a lease that
// another program holds on the file: Linux makes that program give it up. A
// missing permission gets a second look, as it can be about where a link led.
func openUnleased(open func(flag int) (*os.File, error)) (*os.File, error) {
	f, err := open(openWithoutWaiting)
	if runtime.GOOS != "linux" || !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, fs.ErrPermission) {
		return f, err //nolint:wrapcheck // the error already names the path
	}

	// Opened only to refer to it, a named pipe waits for nobody either.
	held, heldErr := open(oPath)
	if heldErr != nil {
		return nil, heldErr //nolint:wrapcheck // the error already names the path
	}
	defer held.Close()

	info, statErr := held.Stat()
	if statErr != nil {
		return nil, statErr //nolint:wrapcheck // the error already names the path
	}
	if !info.Mode().IsRegular() {
		return nil, errReplaced
	}
	again, againErr := os.OpenFile(pathOf(held), os.O_RDONLY, 0)
	if lacksProc(againErr) {
		return nil, err //nolint:wrapcheck // the error already names the path
	}
	return again, againErr //nolint:wrapcheck // the error already names the path
}

// lacksProc returns true if err, from opening what pathOf returns, means that
// there is no /proc to open it through.
func lacksProc(err error) bool {
	return errors.Is(err, fs.ErrNotExist)
}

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

type notFoundPage struct {
	body        []byte
	modTime     time.Time
	contentType string
	etag        string
}

// loadNotFoundPage checks the custom 404 page and reads it into memory.
func (s *Server) loadNotFoundPage() (*notFoundPage, error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve served path %q: %w", s.Path, err)
	}
	page, err := fullPath(s.CustomNotFoundPage)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve custom 404 path %q: %w", s.CustomNotFoundPage, err)
	}

	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (*notFoundPage, error) {
		links := linkTargets{}
		location, boundary, releasePage, err := evalSetting(links, page, false)
		if err != nil {
			releasePage()
			return nil, err
		}
		defer releasePage()

		if s.isFiltered(filepath.Base(page)) || s.isFiltered(filepath.Base(location)) {
			return nil, errPrivate
		}
		if err := s.checkPublicFile(os.Lstat(location)); err != nil {
			return nil, err
		}

		// Clone links so links only on the way to the served folder aren't checked
		// against the custom 404 page.
		root, _, releaseRoot, err := evalSetting(maps.Clone(links), served, true)
		if err != nil {
			releaseRoot()
			return nil, err
		}
		defer releaseRoot()

		folder, err := os.Stat(root)
		if err != nil {
			return nil, err //nolint:wrapcheck // caller formats with setting context
		}

		at, isInside := pathInFolder(root, folder, filepath.Dir(location))
		inside := filepath.Join(at, filepath.Base(location))
		if !isInside || s.hasFiltered(inside) {
			for link, entry := range links {
				if entry.target == "" {
					continue
				}
				if _, held := pathInFolder(root, folder, filepath.Dir(link)); held {
					if isInside {
						return nil, errPrivate
					}
					return nil, errOutside
				}
			}
		}

		var f *os.File
		switch {
		case isInside:
			f, err = useInside(root, inside, s.openFileIn)
		case boundary != "":
			rel, relErr := filepath.Rel(boundary, location)
			if relErr != nil || !filepath.IsLocal(rel) {
				return nil, errOtherRoot
			}
			f, err = useInside(boundary, rel, s.openFileIn)
		default:
			f, err = s.openChecked(os.Lstat, func(name string) (*os.File, error) {
				return openUnleased(func(flag int) (*os.File, error) { return os.OpenFile(name, flag, 0) })
			}, location)
		}
		if err != nil {
			return nil, withPath(err, location)
		}
		defer f.Close()

		fi, err := f.Stat()
		if err != nil {
			return nil, withPath(err, location)
		}
		body, err := io.ReadAll(f)
		if err != nil {
			return nil, withPath(err, location)
		}

		statusCode := cmp.Or(s.CustomNotFoundStatusCode, http.StatusNotFound)
		var etag string
		if s.hasETag(statusCode, int64(len(body))) {
			etag = middlewares.EtagOf(body)
		}

		return &notFoundPage{
			body:        body,
			modTime:     fi.ModTime(),
			contentType: cmp.Or(detectContentType(s.CustomNotFoundPage, body), "application/octet-stream"),
			etag:        etag,
		}, nil
	})
}

// pathInFolder returns the relative path of folder inside root (or false if not inside),
// matching by file identity as well as path for mounts and case-insensitive file systems.
func pathInFolder(root string, rootInfo os.FileInfo, folder string) (string, bool) {
	for above := folder; ; above = filepath.Dir(above) {
		found := above == root
		if !found {
			named, err := os.Lstat(above)
			found = err == nil && os.SameFile(named, rootInfo)
		}
		if found {
			if inside, err := filepath.Rel(above, folder); err == nil {
				return inside, true
			}
		}
		if above == filepath.Dir(above) {
			return "", false
		}
	}
}

// resolveNotFoundPage returns where the custom 404 page leads to: the served
// folder and a path inside it, or no folder and the path of a file outside. It
// fails with errNotPublic if the page can't be shown to visitors.
func (s *Server) resolveNotFoundPage() (string, string, error) {
	served, location, release, err := s.findNotFoundPage(true)
	release()
	return served, location, err
}

// findNotFoundPage is resolveNotFoundPage. Without byMounts, it doesn't look at
// the mounts for a page that no link leads to: startup did, for shownBefore.
func (s *Server) findNotFoundPage(byMounts bool) (string, string, func(), error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return "", "", noopRelease, fmt.Errorf("unable to generate absolute path for %q: %w", s.Path, err)
	}
	page, err := filepath.Abs(s.CustomNotFoundPage)
	if err != nil {
		return "", "", noopRelease, fmt.Errorf("unable to generate absolute path for %q: %w", s.CustomNotFoundPage, err)
	}

	links := linkTargets{}
	location, _, releasePage, err := evalSetting(links, page, byMounts)
	if err != nil {
		releasePage()
		return "", "", noopRelease, err
	}

	if s.isFiltered(filepath.Base(page)) || s.isFiltered(filepath.Base(location)) {
		releasePage()
		return "", "", noopRelease, errPrivate
	}
	if err := s.checkPublicFile(os.Lstat(location)); err != nil {
		releasePage()
		return "", "", noopRelease, err
	}

	// The copy keeps the links that lead to the served folder alone out of
	// those on the way to the page.
	root, _, releaseRoot, err := evalSetting(maps.Clone(links), served, true)
	release := func() {
		releaseRoot()
		releasePage()
	}
	var folder os.FileInfo
	if err == nil {
		folder, err = os.Stat(root)
	}
	if err != nil {
		release()
		return "", "", noopRelease, fmt.Errorf("%w: %w", errServedFolder, err)
	}

	// A page that visitors could ask for is opened the way their files are. Any
	// other is the operator's choice, unless visitors' files hold a link on the way.
	linked := location != page
	shown := shownFolders{root: root, info: folder, onlyPaths: !linked && !byMounts}
	at, isInside, unsure := shown.pathOf(filepath.Dir(location))
	inside := filepath.Join(at, filepath.Base(location))
	if isInside && !s.hasFiltered(inside) {
		return root, inside, release, nil
	}
	for link, entry := range links {
		if entry.target == "" {
			continue
		}
		switch _, held, err := shown.pathOf(filepath.Dir(link)); {
		case held && isInside:
			release()
			return "", "", noopRelease, errPrivate
		case held:
			release()
			return "", "", noopRelease, errOutside
		case err != nil:
			unsure = err
		}
	}

	if linked && unsure != nil {
		release()
		return "", "", noopRelease, unsure
	}
	if isInside {
		return root, inside, release, nil
	}
	return "", location, release, nil
}

// shownFolders tells which folders visitors are shown: those in the served
// folder at root, which info describes. On Linux that includes the folders of
// every mount below root, which can have other paths by other mounts.
type shownFolders struct {
	root string
	info os.FileInfo

	// Don't look at the mounts, or there is nothing to learn about them.
	onlyPaths bool

	// Read when a folder is not below root by its path.
	mounts map[string]mounted
	parts  []shownPart
}

// shownPart is a folder on a device, and its path inside the served folder.
type shownPart struct {
	onDevice
	inside string
}

// shownBefore has the paths, on the way to a custom 404 page, of folders that
// visitors were shown whole. Links there are visitors' files also once another
// folder is served.
var shownBefore sync.Map

// pathOf returns the path inside the served folder of folder, a path free of
// links, if visitors are shown it. It fails with errUnsure if it can't tell, or
// if they were shown it before.
func (f *shownFolders) pathOf(folder string) (string, bool, error) {
	inside, start, err := f.find(folder)
	if err != nil {
		return "", false, err
	}
	if start != "" {
		shownBefore.Store(start, nil)
		return inside, true, nil
	}

	for above := folder; ; above = filepath.Dir(above) {
		if _, ok := shownBefore.Load(above); ok {
			return "", false, errUnsure
		}
		if above == filepath.Dir(above) {
			return "", false, nil
		}
	}
}

// find is pathOf for the folder served now. It also returns the first folder on
// the way that visitors are shown, or an empty path if they are not shown folder.
func (f *shownFolders) find(folder string) (string, string, error) {
	if inside, start := f.pathInRoot(folder); start != "" || f.onlyPaths || runtime.GOOS != "linux" {
		return inside, start, nil
	}
	if f.mounts == nil {
		err := f.readParts()
		if errors.Is(err, errNoMounts) {
			f.onlyPaths = true
			return "", "", nil
		}
		if err != nil {
			return "", "", err
		}
	}

	for above := folder; ; above = filepath.Dir(above) {
		inside, top, ok, err := f.pathByMounts(above)
		if err != nil || ok && above == folder {
			return inside, top, err
		}
		if ok {
			// Someone who can write there can change what is mounted at folder.
			return "", "", errUnsure
		}

		// Visitors who are shown a folder are shown all below it on its mount.
		above = top
		if above == filepath.Dir(above) {
			return "", "", nil
		}
	}
}

// pathInRoot is find by the folders above folder: one of them is root, maybe by
// another path, as where letter case makes no difference.
func (f *shownFolders) pathInRoot(folder string) (string, string) {
	for above := folder; ; above = filepath.Dir(above) {
		found := above == f.root
		if !found {
			named, err := os.Lstat(above)
			found = err == nil && os.SameFile(named, f.info)
		}
		if found {
			if inside, err := filepath.Rel(above, folder); err == nil {
				return inside, above
			}
		}
		if above == filepath.Dir(above) {
			return "", ""
		}
	}
}

// readParts looks up the mounts, and what they show of the served folder.
func (f *shownFolders) readParts() error {
	mounts, err := readMounts()
	if err != nil {
		return fmt.Errorf("%w: %w", errUnsure, err)
	}
	served, _, err := findOnDevice(mounts, f.root)
	if err != nil {
		return err
	}

	f.mounts, f.parts = mounts, []shownPart{{onDevice: served}}
	for _, mount := range mounts {
		if inside, ok := localPath(f.root, mount.point); ok {
			f.parts = append(f.parts, shownPart{onDevice: mount.onDevice, inside: inside})
		}
	}
	return nil
}

// pathByMounts is find for folder alone, whatever is above it, by the mount it is
// on. If visitors are not shown folder, it returns the top of that mount instead.
func (f *shownFolders) pathByMounts(folder string) (string, string, bool, error) {
	found, top, err := findOnDevice(f.mounts, folder)
	if err != nil {
		return "", "", false, err
	}

	for _, part := range f.parts {
		below, ok := localPath(part.folder, found.folder)
		if !ok || part.device != found.device {
			continue
		}
		inside := filepath.Join(part.inside, below)
		if !isSameFile(folder, filepath.Join(f.root, inside)) {
			// A mount covers it, or the system tells no paths on a device, as for NFS.
			err = errUnsure
			continue
		}

		start := folder
		for ; below != "." && start != top; below = filepath.Dir(below) {
			start = filepath.Dir(start)
		}
		return inside, start, true, nil
	}
	return "", top, false, err
}

// localPath returns the path that location has inside folder, "." for folder
// itself, if it is there.
func localPath(folder, location string) (string, bool) {
	inside, err := filepath.Rel(folder, location)
	return inside, err == nil && filepath.IsLocal(inside)
}

// onDevice is a folder by the device that has its files and its path on that
// device, which are the same through every mount.
type onDevice struct{ device, folder string }

// mounted is a line of /proc/self/mountinfo: the folder that is mounted, and
// the path where it is.
type mounted struct {
	onDevice
	point string
}

// unescapeMount restores a space in a path of a mount, and what else would end
// it, which Linux writes as an octal code.
var unescapeMount = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// readMounts returns the mounts of this process by their number.
func readMounts() (map[string]mounted, error) {
	text, err := os.ReadFile("/proc/self/mountinfo")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoMounts
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	mounts := map[string]mounted{}
	for line := range strings.Lines(string(text)) {
		if fields := strings.Fields(line); len(fields) > 4 {
			mounts[fields[0]] = mounted{onDevice{device: fields[2], folder: unescapeMount.Replace(fields[3])}, unescapeMount.Replace(fields[4])}
		}
	}
	return mounts, nil
}

// findOnDevice looks up the folder at location, and the top of those above it
// that are on its mount. It fails with errUnsure for a folder that no mount of
// this process has, as in the folders of another process.
func findOnDevice(mounts map[string]mounted, location string) (onDevice, string, error) {
	number, opened, err := mountOf(location)
	if err != nil {
		return onDevice{}, "", err
	}
	mount, known := mounts[number]
	below, ok := localPath(mount.point, opened)
	if !known || !ok {
		return onDevice{}, "", errUnsure
	}

	// A link that came in between leads elsewhere than location goes.
	top := location
	if opened == location {
		top = mount.point
	}
	return onDevice{device: mount.device, folder: filepath.Join(mount.folder, below)}, top, nil
}

// openNotFoundPage opens the custom 404 page. Any failure gets another look: a
// link that changes during the first one can make it fail in several ways.
func (s *Server) openNotFoundPage() (*os.File, error) {
	always := func(error) bool { return true }
	return lookAgain(always, func() (*os.File, error) {
		served, location, release, err := s.findNotFoundPage(false)
		if err != nil {
			return nil, err
		}
		defer release()

		if served != "" {
			return useInside(served, location, s.openFileIn)
		}
		f, err := s.openChecked(os.Lstat, func(name string) (*os.File, error) {
			return openUnleased(func(flag int) (*os.File, error) { return os.OpenFile(name, flag, 0) })
		}, location)
		if page, _ := filepath.Abs(s.CustomNotFoundPage); err == nil && location == page && !isAt(f, location) {
			f.Close()
			return nil, errReplaced
		}
		return f, withPath(err, location)
	})
}

// isAt returns false if the system has f by another path than location, a path
// free of links: something on the way was a link when f was opened. Letter case
// can differ, and a file that was replaced has a note after its path.
func isAt(f *os.File, location string) bool {
	const deleted = " (deleted)"
	opened, err := os.Readlink(pathOf(f))
	return err != nil || strings.EqualFold(strings.TrimSuffix(opened, deleted), strings.TrimSuffix(location, deleted))
}

// isRegular returns true for files with stored content, unlike pipes and
// devices. Go reports some of them on Windows, like cloud files, as irregular.
func isRegular(info os.FileInfo) bool {
	return info.Mode().Type()&^fs.ModeIrregular == 0
}

// LoadedFile identifies a file that was read at startup or at a reload, or one
// that a rejected reload would have read.
type LoadedFile struct {
	info os.FileInfo

	// When set, it stands for whichever file this path leads to, in place of info.
	path     string
	rulesDir bool

	// While a file is open, the system can't give its identity to a new one.
	file *os.File
}

type privatePath struct {
	location string
	rulesDir bool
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

	loaded, err := newLoadedFile(f)
	if err != nil {
		return nil, nil, err
	}

	return data, loaded, nil
}

// newLoadedFile takes over f, an open file, to identify it.
func newLoadedFile(f *os.File) (*LoadedFile, error) {
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	// Windows doesn't let anyone replace a file that is open.
	if runtime.GOOS == "windows" {
		f.Close()
	}

	return &LoadedFile{info: info, file: f}, nil
}

// resolveRulesFile resolves _redirections inside servedPath without creating
// new /proc pins or following links past another process's root.
func resolveRulesFile(servedPath string) (string, string, func(), error) {
	served, err := fullPath(servedPath)
	if err != nil {
		return "", "", noopRelease, err
	}
	root, boundary, release, err := evalSetting(nil, served, false)
	if err != nil {
		release()
		return "", "", noopRelease, err
	}
	file, _, err := evalLinksFrom(nil, root, boundary, redirectionsPath, nil)
	if err != nil {
		release()
		return "", "", noopRelease, err
	}
	dir, base, err := rulesTarget(root, boundary, file)
	if err != nil {
		release()
		return "", "", noopRelease, err
	}
	return dir, base, release, nil
}

//nolint:ireturn // os.FileInfo is what stat calls return
func statPrivatePath(target privatePath) (os.FileInfo, error) {
	if !target.rulesDir {
		return os.Stat(target.location) //nolint:wrapcheck // caller ignores errors
	}
	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (os.FileInfo, error) {
		dir, base, release, err := resolveRulesFile(target.location)
		if err != nil {
			return nil, err
		}
		defer release()
		return useInside(dir, base, func(folder *os.Root, name string) (os.FileInfo, error) {
			info, err := folder.Lstat(name)
			if err != nil {
				return nil, err //nolint:wrapcheck // caller ignores errors
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				return nil, errReplaced
			}
			return info, nil
		})
	})
}

func openPrivatePath(target privatePath, seen []*LoadedFile) (*LoadedFile, error) {
	hasFile := func(info os.FileInfo) bool {
		return slices.ContainsFunc(seen, func(file *LoadedFile) bool { return os.SameFile(file.info, info) })
	}
	if !target.rulesDir {
		// Opening a named pipe waits for a writer, so look at the file first.
		info, err := os.Stat(target.location)
		if err != nil || !isRegular(info) || hasFile(info) {
			return nil, err //nolint:wrapcheck // caller ignores errors
		}
		f, err := os.Open(target.location)
		if err != nil {
			return nil, err //nolint:wrapcheck // caller ignores errors
		}
		return newLoadedFile(f)
	}

	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (*LoadedFile, error) {
		dir, base, release, err := resolveRulesFile(target.location)
		if err != nil {
			return nil, err
		}
		defer release()

		return useInside(dir, base, func(folder *os.Root, name string) (*LoadedFile, error) {
			found, err := folder.Lstat(name)
			if err != nil {
				return nil, err //nolint:wrapcheck // caller ignores errors
			}
			if found.Mode()&fs.ModeSymlink != 0 {
				return nil, errReplaced
			}
			if !isRegular(found) {
				return nil, errIrregular
			}
			if hasFile(found) {
				return nil, nil
			}
			f, err := openUnleased(func(flag int) (*os.File, error) { return folder.OpenFile(name, flag, 0) })
			if err != nil {
				return nil, err //nolint:wrapcheck // caller ignores errors
			}
			opened, err := f.Stat()
			if err == nil && !isRegular(opened) {
				err = errIrregular
			}
			if err == nil && !os.SameFile(found, opened) {
				err = errReplaced
			}
			if err != nil {
				f.Close()
				return nil, err
			}
			return newLoadedFile(f)
		})
	})
}

// withPaths adds to files the paths, and the files that all the paths in it
// lead to now, each once.
func withPaths(files []*LoadedFile, paths []privatePath) []*LoadedFile {
	for _, target := range paths {
		if target.location == "" {
			continue
		}
		if !slices.ContainsFunc(files, func(file *LoadedFile) bool {
			return file.path == target.location && file.rulesDir == target.rulesDir
		}) {
			files = append(files, &LoadedFile{path: target.location, rulesDir: target.rulesDir})
		}
	}

	for _, named := range files {
		if named.path == "" {
			continue
		}
		if loaded, err := openPrivatePath(privatePath{location: named.path, rulesDir: named.rulesDir}, files); err == nil && loaded != nil {
			files = append(files, loaded)
		}
	}
	return files
}

// loadedFiles lists the settings and rules files in use, and the ones that were
// in use before a reload or that a reload rejected, each once.
func (s *Server) loadedFiles() []*LoadedFile {
	files := slices.Clone(s.earlierFiles)
	for _, loaded := range []*LoadedFile{s.LoadedSettings, s.loadedRules} {
		if loaded == nil || slices.ContainsFunc(files, func(file *LoadedFile) bool { return os.SameFile(file.info, loaded.info) }) {
			continue
		}
		files = append(files, loaded)
	}
	return files
}

// privatePaths lists where the settings and rules files of s are.
func (s *Server) privatePaths() []privatePath {
	var paths []privatePath
	if s.SettingsFile != "" {
		paths = append(paths, privatePath{location: s.SettingsFile})
	}
	if s.Path != "" {
		paths = append(paths, privatePath{location: s.Path, rulesDir: true})
	}
	return paths
}

// privateFiles describes the settings and rules files, both the ones that were
// read and the ones their paths lead to now, whatever their real names are.
func (s *Server) privateFiles() []os.FileInfo {
	var files []os.FileInfo
	paths := s.privatePaths()
	for _, loaded := range s.loadedFiles() {
		if loaded.path != "" {
			target := privatePath{location: loaded.path, rulesDir: loaded.rulesDir}
			if !slices.Contains(paths, target) {
				paths = append(paths, target)
			}
			continue
		}
		files = append(files, loaded.info)
	}
	for _, target := range paths {
		if info, err := statPrivatePath(target); err == nil {
			files = append(files, info)
		}
	}
	return files
}

// isSameFile returns true if both paths lead to the same file or folder.
func isSameFile(a, b string) bool {
	first, err := os.Stat(a) //nolint:gosec // only compares where paths lead; files are opened through os.Root
	if err != nil {
		return false
	}
	second, err := os.Stat(b) //nolint:gosec // as above
	return err == nil && os.SameFile(first, second)
}

// isAnyOf returns true if info describes the same file on disk as any of files.
func isAnyOf(info os.FileInfo, files []os.FileInfo) bool {
	return slices.ContainsFunc(files, func(file os.FileInfo) bool {
		return os.SameFile(info, file)
	})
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

type linkStep struct {
	target    string
	next      string
	proc      bool
	elsewhere bool
}

// readLink resolves location in folder, returning an empty target and the path
// to continue from when location is not a link or enters another root or mount.
func readLink(folder, location string, lookup *pinLookup) (linkStep, error) {
	info, err := os.Lstat(location) //nolint:gosec // only resolves links; files are opened through os.Root
	if err != nil {
		return linkStep{}, err //nolint:wrapcheck // the error already names the path
	}
	if !isLink(info) {
		return linkStep{next: location}, nil
	}

	target, err := os.Readlink(location)
	if err != nil {
		if info.Mode()&fs.ModeSymlink == 0 {
			// Windows also reports files that are not links as irregular.
			return linkStep{next: location}, nil
		}

		// The system says so for what is not a link, which it was a moment ago.
		if errors.Is(err, syscall.EINVAL) {
			return linkStep{}, errReplaced
		}
		return linkStep{}, err //nolint:wrapcheck // the error already names the path
	}

	// The size of a link is the length of its text, except for the links of
	// /proc to the folders of a process, which can lead elsewhere than they read.
	if runtime.GOOS != "linux" || info.Size() == int64(len(target)) || !hasProc() {
		return linkStep{target: target, next: location}, nil
	}
	through := location
	if pin, ok := lookup.existing(location); ok {
		through = pin.through
		if target, err = os.Readlink(through); err != nil {
			return linkStep{}, err //nolint:wrapcheck // the error already names the path
		}
	} else if lookup != nil && lookup.pinNew && filepath.IsAbs(target) {
		pin, readTarget, err := openPinnedLink(folder, location)
		if err != nil {
			return linkStep{}, err
		}
		lookup.addOwned(location, pin)
		if pin.elsewhere {
			return linkStep{next: pin.through, proc: true, elsewhere: true}, nil
		}
		return linkStep{target: readTarget, next: location, proc: true}, nil
	}
	if readsAsElsewhere(folder, through, target) {
		return linkStep{next: through, proc: true, elsewhere: true}, nil
	}
	return linkStep{target: target, next: location, proc: true}, nil
}

// hasProc returns true if there is a /proc, also one of other processes only.
func hasProc() bool {
	_, err := os.Lstat("/proc/self")
	return !errors.Is(err, fs.ErrNotExist)
}

func noopRelease() {}

// pinnedLink holds an O_PATH descriptor on the /proc folder of a process link
// so the link stays bound to that process after it ends.
type pinnedLink struct {
	folder    *os.File
	through   string
	elsewhere bool
	refs      atomic.Int64
}

func (p *pinnedLink) retain() *pinnedLink {
	p.refs.Add(1)
	return p
}

func (p *pinnedLink) release() {
	if p != nil && p.refs.Add(-1) == 0 {
		p.folder.Close()
	}
}

type procSnapshot struct {
	links map[string]*pinnedLink
	refs  atomic.Int64
}

func (s *procSnapshot) release() {
	if s == nil || s.refs.Add(-1) != 0 {
		return
	}
	for _, link := range s.links {
		link.release()
	}
}

type procSlot struct {
	mu      sync.Mutex
	current *procSnapshot
}

func (s *procSlot) borrow() *procSnapshot {
	s.mu.Lock()
	snap := s.current
	if snap != nil {
		snap.refs.Add(1)
	}
	s.mu.Unlock()
	return snap
}

func (s *procSlot) replace(expected *procSnapshot, links map[string]*pinnedLink) {
	var next *procSnapshot
	if len(links) > 0 {
		copied := make(map[string]*pinnedLink, len(links))
		for k, v := range links {
			copied[k] = v.retain()
		}
		next = &procSnapshot{links: copied}
		next.refs.Store(1)
	}

	s.mu.Lock()
	if s.current != expected {
		s.mu.Unlock()
		next.release()
		return
	}
	old := s.current
	s.current = next
	s.mu.Unlock()
	old.release()
}

// procPins stores the active /proc link snapshot per setting path and closes
// replaced descriptors once in-flight lookups finish.
type procPins struct {
	slots sync.Map
}

var keptLinks procPins

func (p *procPins) slot(key string) *procSlot {
	if raw, ok := p.slots.Load(key); ok {
		return raw.(*procSlot) //nolint:forcetypeassert // slots stores only *procSlot
	}
	fresh := &procSlot{}
	actual, _ := p.slots.LoadOrStore(key, fresh)
	return actual.(*procSlot) //nolint:forcetypeassert // slots stores only *procSlot
}

func (p *procPins) borrow(key string) *procSnapshot {
	if raw, ok := p.slots.Load(key); ok {
		return raw.(*procSlot).borrow() //nolint:forcetypeassert // slots stores only *procSlot
	}
	return nil
}

func (p *procPins) Clear() {
	p.slots.Range(func(_, raw any) bool {
		slot := raw.(*procSlot) //nolint:forcetypeassert // slots stores only *procSlot
		slot.mu.Lock()
		old := slot.current
		slot.current = nil
		slot.mu.Unlock()
		old.release()
		return true
	})
}

type pinLookup struct {
	key       string
	pinNew    bool
	snap      *procSnapshot
	reusedKey string
	used      map[string]*pinnedLink
	owned     []*pinnedLink
}

func (l *pinLookup) existing(location string) (*pinnedLink, bool) {
	if l == nil || l.snap == nil {
		return nil, false
	}
	pin, ok := l.snap.links[location]
	return pin, ok
}

func (l *pinLookup) record(location string, pin *pinnedLink) {
	if l.used != nil {
		l.used[location] = pin
		return
	}
	if l.reusedKey == "" || l.reusedKey == location {
		l.reusedKey = location
		return
	}
	l.used = map[string]*pinnedLink{
		l.reusedKey: l.snap.links[l.reusedKey],
		location:    pin,
	}
}

func (l *pinLookup) addOwned(location string, pin *pinnedLink) {
	l.owned = append(l.owned, pin)
	if l.used == nil {
		l.used = map[string]*pinnedLink{}
		if l.reusedKey != "" {
			l.used[l.reusedKey] = l.snap.links[l.reusedKey]
		}
	}
	l.used[location] = pin
}

func (l *pinLookup) finish(err error) {
	if err != nil || !l.pinNew {
		return
	}
	if l.snap == nil && len(l.owned) == 0 {
		return
	}
	if l.snap != nil && len(l.owned) == 0 {
		if len(l.snap.links) == 1 && l.reusedKey != "" && l.used == nil {
			return
		}
		if len(l.used) == len(l.snap.links) {
			return
		}
	}
	next := l.used
	if next == nil && l.reusedKey != "" {
		next = map[string]*pinnedLink{l.reusedKey: l.snap.links[l.reusedKey]}
	}
	keptLinks.slot(l.key).replace(l.snap, next)
}

func (l *pinLookup) release() {
	l.snap.release()
	for _, pin := range l.owned {
		pin.release()
	}
}

func openPinnedLink(folder, location string) (*pinnedLink, string, error) {
	held, err := os.OpenFile(folder, oPath, 0) //nolint:gosec // only refers to the folder; files are opened through os.Root
	if err != nil {
		return nil, "", err //nolint:wrapcheck // the error already names the path
	}
	through := filepath.Join(pathOf(held), filepath.Base(location))
	target, err := os.Readlink(through)
	if err != nil {
		held.Close()
		return nil, "", err //nolint:wrapcheck // the error already names the path
	}
	pin := &pinnedLink{
		folder:    held,
		through:   through,
		elsewhere: readsAsElsewhere(folder, through, target),
	}
	pin.refs.Store(1)
	return pin, target, nil
}

// readsAsElsewhere returns true unless link, in folder, is seen to lead where
// its text does: a process with other mounts has other files in the same path.
func readsAsElsewhere(folder, link, text string) bool {
	if !filepath.IsAbs(text) {
		text = folder + string(filepath.Separator) + text
	}

	here, _, err := mountOf(text)
	if err != nil {
		return true
	}
	there, _, err := mountOf(link)
	return err != nil || there != here || !isSameFile(link, text)
}

// oPath is O_PATH of Linux, which opens a file only to refer to it. The syscall
// package does not have it for every processor.
const oPath = 0x200000

// pathOf returns a path that leads to what f has open, on Linux, whatever its
// own path leads to by now.
func pathOf(f *os.File) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
}

// mountOf returns the number of the mount that location is on, which differs
// for a process with other mounts, and the path Linux has for what it opened.
func mountOf(location string) (string, string, error) {
	f, err := os.OpenFile(location, oPath, 0) //nolint:gosec // only refers to what is there; files are opened through os.Root
	if err != nil {
		return "", "", err //nolint:wrapcheck // the error already names the path
	}
	defer f.Close()

	opened, err := os.Readlink(pathOf(f))
	if err != nil {
		return "", "", err //nolint:wrapcheck // the error already names the path
	}
	about, err := os.ReadFile("/proc/self/fdinfo/" + filepath.Base(pathOf(f)))
	if err != nil {
		return "", "", err //nolint:wrapcheck // the error already names the path
	}
	for line := range strings.Lines(string(about)) {
		if number, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strings.TrimSpace(number), opened, nil
		}
	}
	return "", "", errNoMounts
}

type linkEntry struct {
	target string
	proc   bool
}

// linkTargets records link targets by path so lookups sharing it agree across
// re-points; /proc process links are marked proc and re-evaluated per lookup.
type linkTargets map[string]linkEntry

// followed returns true if a path resolved with l went through a link.
func (l linkTargets) followed() bool {
	for _, entry := range l {
		if entry.target != "" {
			return true
		}
	}
	return false
}

// fullPath returns an absolute path for location without collapsing "..",
// preserving steps back past another process's root for link resolution.
func fullPath(location string) (string, error) {
	if runtime.GOOS == "windows" {
		return filepath.Abs(location) //nolint:wrapcheck // callers add path context
	}
	if filepath.IsAbs(location) {
		return location, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to find working folder: %w", err)
	}
	return wd + string(filepath.Separator) + location, nil
}

// evalSetting resolves location and returns the resolved path, any other-process
// root boundary it entered, and a release function for pinned /proc descriptors.
func evalSetting(links linkTargets, location string, pinNew bool) (string, string, func(), error) {
	lookup := &pinLookup{
		key:    location,
		pinNew: pinNew,
		snap:   keptLinks.borrow(location),
	}
	volume := filepath.VolumeName(location)
	resolved, boundary, err := evalLinksFrom(links, volume+string(filepath.Separator), "", location[len(volume):], lookup)
	lookup.finish(err)
	if err != nil {
		lookup.release()
		return "", "", noopRelease, err
	}
	if lookup.snap == nil && len(lookup.owned) == 0 {
		return resolved, boundary, noopRelease, nil
	}
	return resolved, boundary, lookup.release, nil
}

// evalLinksFrom resolves name inside folder, a path free of links. When boundary
// is non-empty, full-path links and ".." past boundary are refused.
func evalLinksFrom(links linkTargets, folder, boundary, name string, lookup *pinLookup) (string, string, error) {
	separator := string(filepath.Separator)
	location := filepath.Join(folder, name)
	resolved := folder
	pending := strings.Split(name, separator)

	for followed, segments := 0, 0; len(pending) > 0; {
		segment := pending[0]
		pending = pending[1:]

		if segment == "" || segment == "." {
			continue
		}

		segments++
		if segments > maxSegments {
			return "", "", &fs.PathError{Op: "resolve", Path: location, Err: errLoop}
		}

		if segment == ".." {
			if boundary != "" && resolved == boundary {
				return "", "", errOtherRoot
			}
			resolved = filepath.Dir(resolved)
			continue
		}

		next := filepath.Join(resolved, segment)
		if pin, ok := lookup.existing(next); ok {
			lookup.record(next, pin)
			if pin.elsewhere {
				resolved = pin.through
				boundary = resolved
				continue
			}
		}

		entry, known := links[next]
		var elsewhere bool
		if !known || entry.proc {
			step, err := readLink(resolved, next, lookup)
			if err != nil {
				return "", "", err
			}
			entry = linkEntry{target: step.target, proc: step.proc}
			next, elsewhere = step.next, step.elsewhere
			if links != nil {
				links[filepath.Join(resolved, segment)] = entry
			}
		}

		if entry.target == "" {
			resolved = next
			if elsewhere {
				boundary = next
			}
			continue
		}

		followed++
		if followed > maxLinks {
			return "", "", &fs.PathError{Op: "resolve", Path: location, Err: errLoop}
		}

		target := filepath.FromSlash(entry.target)
		volume := filepath.VolumeName(target)
		if volume != "" || strings.HasPrefix(target, separator) {
			if boundary != "" {
				return "", "", errOtherRoot
			}
			resolved = cmp.Or(volume, filepath.VolumeName(resolved)) + separator
		}
		pending = append(strings.Split(target[len(volume):], separator), pending...)
	}

	if runtime.GOOS != "windows" {
		return resolved, boundary, nil
	}

	// Give short names and other spellings their one true form.
	resolved, err := filepath.EvalSymlinks(resolved)
	return resolved, boundary, err //nolint:wrapcheck // the error already names the path
}
