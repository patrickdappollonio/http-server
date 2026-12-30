package server

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

var errLoop = errors.New("path goes through too many links or folders")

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
)

var errNoMounts = errors.New("no information about mounts")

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

// resolvePublic returns the served folder, any root boundary, and link-free
// path inside it for name. Callers must invoke release when done with them.
func (s *Server) resolvePublic(name string) (string, string, string, func(), error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return "", "", "", noopRelease, fmt.Errorf("unable to generate absolute path for %q: %w", s.Path, err)
	}

	root, boundary, release, err := evalSetting(served, true)
	if err != nil {
		release()
		if errors.Is(err, errOtherRoot) {
			return "", "", "", noopRelease, fmt.Errorf("%w: %w", errNotPublic, err)
		}
		return "", "", "", noopRelease, err
	}

	links := linkTargets{}
	location, _, err := evalLinksFrom(links, root, boundary, name, nil, nil)
	if err != nil {
		if classified := classifyPublicResolveError(root, name, links, err); classified != nil {
			release()
			return "", "", "", noopRelease, classified
		}

		// The error can be about where a link leads that came after the look at
		// its name. Opening name itself follows no link, so it tells.
		location = filepath.Join(root, name)
	}

	inside, err := filepath.Rel(root, location)
	if err != nil || !filepath.IsLocal(inside) {
		release()
		return "", "", "", noopRelease, errOutside
	}

	if s.hasFiltered(inside) {
		release()
		return "", "", "", noopRelease, errPrivate
	}

	return root, boundary, inside, release, nil
}

func classifyPublicResolveError(root, name string, links linkTargets, err error) error {
	switch {
	case errors.Is(err, errOtherRoot):
		return fmt.Errorf("%w: %w", errOutside, err)
	case errors.Is(err, errLoop):
		return fmt.Errorf("%w: %w", errNotPublic, errLoop)
	case errors.Is(err, fs.ErrNotExist):
		return err
	case isImpossible(name, err):
		return fmt.Errorf("%w: %w", errImpossible, err)
	case !links.followed():
		return nil
	}

	// Visitors must not learn what a link leads to, so this is a refusal too.
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		if _, inside := fileInPath(root, failed.Path); !inside {
			return fmt.Errorf("%w: %w", errOutside, err)
		}
	}
	return fmt.Errorf("%w: %w", errNotPublic, err)
}

func (s *Server) hasFiltered(location string) bool {
	return slices.ContainsFunc(strings.Split(location, string(filepath.Separator)), s.isFiltered)
}

// usePublic resolves name inside the served folder and calls fn on its parent
// root and base name, retrying once on a 404 error in case a link re-pointed.
//
//nolint:ireturn // returns whatever type the caller's function makes
func usePublic[T any](s *Server, name string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	return lookAgain(isMissing, func() (T, error) {
		served, boundary, inside, release, err := s.resolvePublic(name)
		if err != nil {
			var zero T
			return zero, err
		}
		defer release()

		var result T
		if boundary != "" {
			result, err = useInsideBoundary(boundary, served, inside, fn)
		} else {
			result, err = useInside(served, inside, fn)
		}
		if inside != name && errors.Is(err, fs.ErrPermission) {
			// Behind a link, permission errors become refusals so link targets stay hidden.
			err = fmt.Errorf("%w: %w", errNotPublic, err)
		}
		return result, err
	})
}

// lookAgain retries look once when again accepts its error. Attempts where a
// file was replaced do not consume that retry, up to the attempt cap.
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

// useInside walks the link-free path inside under served and calls fn with its
// parent *os.Root and base name, refusing any folder replaced by a link.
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
	return useInRoot(folder, inside, fn)
}

// useInRoot walks inside within folder and closes it on return, giving fn an
// *os.Root for OS-level root confinement rather than a dirHandle.
//
//nolint:ireturn // returns whatever type the caller's function makes
func useInRoot[T any](folder *os.Root, inside string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	var zero T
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
	if leavesRoot(folder, err) {
		if last == 0 {
			return zero, errOutside
		}
		return zero, errReplaced
	}
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return zero, errReplaced
	}
	return result, withPath(err, inside)
}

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
		folder, err = openFolderViaProc(parent, name, err)
	}
	if metLink(parent, err) {
		return nil, errReplaced
	}
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}

	// A link is a file of its own, so it differs from the folder it leads to.
	opened, err := folder.Stat(".")
	if err != nil {
		folder.Close()
		return nil, err //nolint:wrapcheck // the error already names the path
	}
	named, err := parent.Lstat(name)
	if err != nil {
		folder.Close()
		return nil, err //nolint:wrapcheck // the error already names the path
	}
	if !os.SameFile(opened, named) {
		folder.Close()
		return nil, errReplaced
	}
	return folder, nil
}

func openFolderViaProc(parent *os.Root, name string, origErr error) (*os.Root, error) {
	// That can be about where a link led that is gone again. Opened only to
	// refer to it, name needs no permission, and is not followed as a link.
	held, err := parent.OpenFile(name, oPath, 0)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}
	defer held.Close()

	again, againErr := os.OpenRoot(pathOf(held) + asFolder)
	if lacksProc(againErr) {
		return nil, origErr
	}
	return again, againErr //nolint:wrapcheck // the error already names the path
}

// metLink returns true if err, from looking up a name in folder that was not a
// link before, means that it is a link now, or not a folder anymore.
func metLink(folder *os.Root, err error) bool {
	return errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) || leavesRoot(folder, err)
}

var rootEscapeErr atomic.Pointer[error]

// leavesRoot returns true if err is what root answers for a path leading out
// of it. The os package keeps that error to itself, so root is probed once.
func leavesRoot(root *os.Root, err error) bool {
	if err == nil {
		return false
	}

	cached := rootEscapeErr.Load()
	if cached == nil {
		if root == nil {
			return false
		}
		var refusal *fs.PathError
		_, absolute := root.Lstat(string(filepath.Separator))
		if !errors.As(absolute, &refusal) || errors.Is(refusal.Err, fs.ErrClosed) {
			return false
		}
		sentinel := refusal.Err
		rootEscapeErr.CompareAndSwap(nil, &sentinel)
		cached = rootEscapeErr.Load()
	}
	return cached != nil && errors.Is(err, *cached)
}

//nolint:ireturn // os.FileInfo is what stat calls return
func (s *Server) statPublic(name string) (os.FileInfo, error) {
	return usePublic(s, name, func(folder *os.Root, base string) (os.FileInfo, error) {
		return s.checkPublic(lstatNoJunction(folder.Lstat, folder.Readlink, base))
	})
}

//nolint:ireturn // os.FileInfo is what stat calls return
func (s *Server) statPublicWith(name string, privateFiles []os.FileInfo) (os.FileInfo, error) {
	return usePublic(s, name, func(folder *os.Root, base string) (os.FileInfo, error) {
		info, err := lstatNoJunction(folder.Lstat, folder.Readlink, base)
		return checkPublicWith(info, err, privateFiles)
	})
}

func (s *Server) openPublic(name string) (*os.File, error) {
	return usePublic(s, name, s.openFileIn)
}

type dirHandle interface {
	Lstat(name string) (os.FileInfo, error)
	OpenFile(name string, flag int, perm os.FileMode) (*os.File, error)
}

type fileTarget struct {
	dir        string
	rel        string
	inBoundary bool
}

//nolint:ireturn // returns whatever type the caller's function makes
func useTarget[T any](target fileTarget, fn func(folder dirHandle, base string) (T, error)) (T, error) {
	if target.inBoundary {
		return useInBoundary(target.dir, target.rel, fn)
	}
	return useInside(target.dir, target.rel, func(folder *os.Root, base string) (T, error) {
		return fn(folder, base)
	})
}

func boundaryTarget(boundary, location string) (fileTarget, error) {
	rel, err := filepath.Rel(boundary, location)
	if err != nil || !filepath.IsLocal(rel) {
		return fileTarget{}, errOtherRoot
	}
	return fileTarget{dir: boundary, rel: rel, inBoundary: true}, nil
}

//nolint:ireturn // os.FileInfo is what stat calls return
func lstatNoJunction(lstat func(string) (os.FileInfo, error), readlink func(string) (string, error), name string) (os.FileInfo, error) {
	info, err := lstat(name)
	if err == nil && info.Mode()&fs.ModeIrregular != 0 && readlink != nil {
		// Windows reports directory junctions as irregular; cloud files fail Readlink.
		if _, linkErr := readlink(name); linkErr == nil {
			return nil, errReplaced
		}
	}
	return info, err
}

//nolint:ireturn // os.FileInfo is what stat calls return
func lstatDirHandle(folder dirHandle, base string) (os.FileInfo, error) {
	var readlink func(string) (string, error)
	if reader, ok := folder.(interface {
		Readlink(name string) (string, error)
	}); ok {
		readlink = reader.Readlink
	}
	return lstatNoJunction(folder.Lstat, readlink, base)
}

//nolint:ireturn // os.FileInfo is what stat calls return
func lstatIn(boundary, location string) (os.FileInfo, error) {
	if boundary == "" {
		return lstatNoJunction(os.Lstat, os.Readlink, location)
	}
	target, err := boundaryTarget(boundary, location)
	if err != nil {
		return nil, err
	}
	return useInBoundary(target.dir, target.rel, lstatDirHandle)
}

//nolint:ireturn // os.FileInfo is what stat calls return
func statIn(boundary, location string) (os.FileInfo, error) {
	if boundary == "" {
		return os.Stat(location) //nolint:wrapcheck // the error already names the path
	}
	info, err := lstatIn(boundary, location)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errReplaced
	}
	return info, nil
}

func (s *Server) openFileIn(folder *os.Root, base string) (*os.File, error) {
	return s.openChecked(func(name string) (os.FileInfo, error) {
		return lstatNoJunction(folder.Lstat, folder.Readlink, name)
	}, func(name string) (*os.File, error) {
		return openUnleased(func(flag int) (*os.File, error) { return folder.OpenFile(name, flag, 0) })
	}, base)
}

func (s *Server) openFileAt(folder dirHandle, base string) (*os.File, error) {
	return s.openChecked(func(name string) (os.FileInfo, error) {
		return lstatDirHandle(folder, name)
	}, func(name string) (*os.File, error) {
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

// openUnleased opens non-blockingly and waits out any Linux file lease.
// Permission errors retry through a descriptor in case a link was swapped.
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

func (s *Server) checkPublicFile(info os.FileInfo, err error) error {
	info, err = s.checkPublic(info, err)
	if err == nil && info.IsDir() {
		return errFolder
	}
	return err
}

//nolint:ireturn // passes on the os.FileInfo of a stat call
func (s *Server) checkPublic(info os.FileInfo, err error) (os.FileInfo, error) {
	if err != nil {
		return nil, err
	}
	return checkPublicWith(info, err, s.privateFiles())
}

// checkPublicWith treats a symlink as a replaced target because links are resolved earlier.
//
//nolint:ireturn // passes on the os.FileInfo of a stat call
func checkPublicWith(info os.FileInfo, err error, privateFiles []os.FileInfo) (os.FileInfo, error) {
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errReplaced
	}
	if !info.IsDir() && !IsContentFile(info) {
		return nil, errIrregular
	}
	if isAnyOf(info, privateFiles) {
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

func (s *Server) loadNotFoundPage() (*notFoundPage, error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve served path %q: %w", s.Path, err)
	}
	page, err := fullPath(s.CustomNotFoundPage)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve custom 404 path %q: %w", s.CustomNotFoundPage, err)
	}

	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) || errors.Is(err, fs.ErrNotExist) }, func() (*notFoundPage, error) {
		servedLinks := linkTargets{}
		root, rootBoundary, rootPins, releaseRoot, err := evalSettingWith(servedLinks, served, nil, pinOptions{pinLocal: true, persist: true})
		if err != nil {
			releaseRoot()
			return nil, err
		}
		defer releaseRoot()

		pageLinks := linkTargets{}
		if rootPins == nil {
			rootPins = noBorrowedPins
		}
		location, boundary, _, releasePage, err := evalSettingWith(pageLinks, page, servedLinks, pinOptions{pinLocal: true, borrowed: rootPins})
		if err != nil {
			releasePage()
			return nil, err
		}
		defer releasePage()

		if s.isFiltered(filepath.Base(filepath.Clean(page))) || s.isFiltered(filepath.Base(location)) {
			return nil, errPrivate
		}
		if err := s.checkPublicFile(lstatIn(boundary, location)); err != nil {
			return nil, withPath(err, location)
		}

		f, err := s.openCustomNotFound(root, rootBoundary, location, boundary, pageLinks)
		if err != nil {
			return nil, err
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

func (s *Server) openCustomNotFound(root, rootBoundary, location, boundary string, pageLinks linkTargets) (*os.File, error) {
	folder, err := statIn(rootBoundary, root)
	if err != nil {
		return nil, withPath(err, root)
	}

	at, isInside := pathInFolder(root, folder, filepath.Dir(location), boundary)
	inside := filepath.Join(at, filepath.Base(location))
	if (!isInside || s.hasFiltered(inside)) && hasLinkInFolder(root, folder, pageLinks, boundary) {
		if isInside {
			return nil, errPrivate
		}
		return nil, errOutside
	}

	var f *os.File
	switch {
	case isInside && rootBoundary != "":
		f, err = s.openFileInBoundary(rootBoundary, filepath.Join(root, inside))
	case boundary != "":
		f, err = s.openFileInBoundary(boundary, location)
	case isInside:
		f, err = useInside(root, inside, s.openFileIn)
	default:
		f, err = s.openChecked(func(name string) (os.FileInfo, error) {
			return lstatNoJunction(os.Lstat, os.Readlink, name)
		}, func(name string) (*os.File, error) {
			return openUnleased(func(flag int) (*os.File, error) { return os.OpenFile(name, flag, 0) })
		}, location)
	}
	if err != nil {
		return nil, withPath(err, location)
	}
	return f, nil
}

func (s *Server) openFileInBoundary(boundary, location string) (*os.File, error) {
	target, err := boundaryTarget(boundary, location)
	if err != nil {
		return nil, err
	}
	return useTarget(target, s.openFileAt)
}

func hasLinkInFolder(root string, rootInfo os.FileInfo, pageLinks linkTargets, boundary string) bool {
	for link, entry := range pageLinks {
		if entry.target == "" {
			continue
		}
		if _, held := pathInFolder(root, rootInfo, filepath.Dir(link), boundary); held {
			return true
		}
	}
	return false
}

// pathInFolder returns the relative path of folder inside root (or false if not inside),
// matching by file identity as well as path for mounts and case-insensitive file systems.
func pathInFolder(root string, rootInfo os.FileInfo, folder, folderBoundary string) (string, bool) {
	for above := folder; ; above = filepath.Dir(above) {
		found := above == root
		if !found {
			named, err := lstatMaybeBoundary(folderBoundary, above)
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

//nolint:ireturn // os.FileInfo is what stat calls return
func lstatMaybeBoundary(folderBoundary, above string) (os.FileInfo, error) {
	if folderBoundary != "" {
		if rel, err := filepath.Rel(folderBoundary, above); err == nil && filepath.IsLocal(rel) {
			return lstatIn(folderBoundary, above)
		}
	}
	return os.Lstat(above) //nolint:wrapcheck // caller only checks os.SameFile
}

// IsContentFile reports whether info describes a file with stored contents,
// unlike a folder, a pipe, or a device. Go reports Windows cloud files as irregular.
func IsContentFile(info fs.FileInfo) bool {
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
	found, err := os.Stat(location) //nolint:gosec // settings files may be links outside the served folder
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // the error already names the path
	}
	if !IsContentFile(found) {
		return nil, nil, errIrregular
	}

	f, err := openMatchingFile(location, found)
	if err != nil {
		return nil, nil, err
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

// openMatchingFile follows links so symlinked settings files work, while
// opening without blocking on a named pipe.
func openMatchingFile(location string, found os.FileInfo) (*os.File, error) {
	return openMatching(found, func(flag int) (*os.File, error) { return os.OpenFile(location, flag, 0) }) //nolint:gosec // settings files may be links outside the served folder
}

func openMatching(found os.FileInfo, open func(flag int) (*os.File, error)) (*os.File, error) {
	f, err := openUnleased(open)
	if err != nil {
		return nil, err
	}

	opened, err := f.Stat()
	if err == nil && !IsContentFile(opened) {
		err = errIrregular
	}
	if err == nil && !os.SameFile(found, opened) {
		err = errReplaced
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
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
func resolveRulesFile(servedPath string) (fileTarget, func(), error) {
	served, err := fullPath(servedPath)
	if err != nil {
		return fileTarget{}, noopRelease, err
	}
	root, boundary, release, err := evalSetting(served, false)
	if err != nil {
		release()
		return fileTarget{}, noopRelease, err
	}
	file, _, err := evalLinksFrom(nil, root, boundary, redirectionsPath, nil, nil)
	if err != nil {
		release()
		return fileTarget{}, noopRelease, err
	}
	target, err := rulesTarget(root, boundary, file)
	if err != nil {
		release()
		return fileTarget{}, noopRelease, err
	}
	return target, release, nil
}

//nolint:ireturn // os.FileInfo is what stat calls return
func statPrivateFileAt(folder dirHandle, name string) (os.FileInfo, error) {
	info, err := lstatDirHandle(folder, name)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errReplaced
	}
	return info, nil
}

//nolint:ireturn // os.FileInfo is what stat calls return
func statPrivatePath(target privatePath) (os.FileInfo, error) {
	if !target.rulesDir {
		return os.Stat(target.location) //nolint:wrapcheck // caller ignores errors
	}
	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (os.FileInfo, error) {
		resolved, release, err := resolveRulesFile(target.location)
		if err != nil {
			return nil, err
		}
		defer release()
		return useTarget(resolved, statPrivateFileAt)
	})
}

//nolint:ireturn // os.FileInfo is what stat calls return
func lstatRegularAt(folder dirHandle, name string) (os.FileInfo, error) {
	found, err := statPrivateFileAt(folder, name)
	if err != nil {
		return nil, err
	}
	if !IsContentFile(found) {
		return nil, errIrregular
	}
	return found, nil
}

func openPrivateFileAt(folder dirHandle, name string, hasFile func(os.FileInfo) bool) (*LoadedFile, error) {
	found, err := lstatRegularAt(folder, name)
	if err != nil {
		return nil, err
	}
	if hasFile(found) {
		return nil, nil //nolint:nilnil // file is already in seen
	}
	f, err := openMatching(found, func(flag int) (*os.File, error) { return folder.OpenFile(name, flag, 0) })
	if err != nil {
		return nil, err
	}
	return newLoadedFile(f)
}

func openPrivatePath(target privatePath, seen []*LoadedFile) (*LoadedFile, error) {
	hasFile := func(info os.FileInfo) bool {
		return slices.ContainsFunc(seen, func(file *LoadedFile) bool { return os.SameFile(file.info, info) })
	}
	if !target.rulesDir {
		info, err := os.Stat(target.location)
		if err != nil || !IsContentFile(info) || hasFile(info) {
			return nil, err //nolint:wrapcheck // caller ignores errors
		}
		f, err := openMatchingFile(target.location, info)
		if err != nil {
			return nil, err //nolint:wrapcheck // caller ignores errors
		}
		return newLoadedFile(f)
	}

	return lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (*LoadedFile, error) {
		resolved, release, err := resolveRulesFile(target.location)
		if err != nil {
			return nil, err
		}
		defer release()

		return useTarget(resolved, func(folder dirHandle, name string) (*LoadedFile, error) {
			return openPrivateFileAt(folder, name, hasFile)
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

func isSameFile(a, b string) bool {
	first, err := os.Stat(a) //nolint:gosec // only compares where paths lead; files are opened through os.Root
	if err != nil {
		return false
	}
	second, err := os.Stat(b) //nolint:gosec // as above
	return err == nil && os.SameFile(first, second)
}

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
	return readProcLink(folder, location, target, lookup)
}

func readProcLink(folder, location, target string, lookup *pinLookup) (linkStep, error) {
	through := location
	if pin, ok := lookup.existing(location); ok {
		through = pin.through
		var err error
		if target, err = os.Readlink(through); err != nil {
			return linkStep{}, err //nolint:wrapcheck // the error already names the path
		}
	} else if lookup != nil && lookup.pinLocal && filepath.IsAbs(target) {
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

var noBorrowedPins = map[string]*pinnedLink{}

type pinOptions struct {
	pinLocal bool
	persist  bool
	borrowed map[string]*pinnedLink
}

type pinLookup struct {
	key       string
	pinLocal  bool
	persist   bool
	snap      *procSnapshot
	borrowed  map[string]*pinnedLink
	reusedKey string
	used      map[string]*pinnedLink
	owned     []*pinnedLink
}

func (l *pinLookup) baseLinks() map[string]*pinnedLink {
	if l.borrowed != nil {
		return l.borrowed
	}
	if l.snap != nil {
		return l.snap.links
	}
	return nil
}

func (l *pinLookup) existing(location string) (*pinnedLink, bool) {
	if l == nil {
		return nil, false
	}
	pin, ok := l.baseLinks()[location]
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
		l.reusedKey: l.baseLinks()[l.reusedKey],
		location:    pin,
	}
}

func (l *pinLookup) addOwned(location string, pin *pinnedLink) {
	l.owned = append(l.owned, pin)
	if l.used == nil {
		l.used = map[string]*pinnedLink{}
		if l.reusedKey != "" {
			l.used[l.reusedKey] = l.baseLinks()[l.reusedKey]
		}
	}
	l.used[location] = pin
}

func (l *pinLookup) usedPins() map[string]*pinnedLink {
	if l.used != nil {
		return l.used
	}
	if l.reusedKey != "" {
		return map[string]*pinnedLink{l.reusedKey: l.baseLinks()[l.reusedKey]}
	}
	return nil
}

func (l *pinLookup) unchanged() bool {
	if len(l.owned) > 0 {
		return false
	}
	if l.snap == nil {
		return true
	}
	usedCount := len(l.used)
	if l.used == nil && l.reusedKey != "" {
		usedCount = 1
	}
	return usedCount == len(l.snap.links)
}

func (l *pinLookup) finish(err error) {
	if err != nil || !l.persist || l.borrowed != nil || l.unchanged() {
		return
	}
	keptLinks.slot(l.key).replace(l.snap, l.usedPins())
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

	here, err := mountOf(text)
	if err != nil {
		return true
	}
	there, err := mountOf(link)
	return err != nil || there != here || !isSameFile(link, text)
}

// pathOf returns a path that leads to what f has open, on Linux, whatever its
// own path leads to by now.
func pathOf(f *os.File) string {
	return "/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
}

// mountOf returns the number of the mount that location is on, which differs
// for a process with other mounts.
func mountOf(location string) (string, error) {
	f, err := os.OpenFile(location, oPath, 0) //nolint:gosec // only refers to what is there; files are opened through os.Root
	if err != nil {
		return "", err //nolint:wrapcheck // the error already names the path
	}
	defer f.Close()

	about, err := os.ReadFile("/proc/self/fdinfo/" + filepath.Base(pathOf(f)))
	if err != nil {
		return "", err //nolint:wrapcheck // the error already names the path
	}
	for line := range strings.Lines(string(about)) {
		if number, ok := strings.CutPrefix(line, "mnt_id:"); ok {
			return strings.TrimSpace(number), nil
		}
	}
	return "", errNoMounts
}

type linkEntry struct {
	target string
	proc   bool
}

// linkTargets records link targets by path so lookups sharing it agree across
// re-points; /proc process links are marked proc and re-evaluated per lookup.
type linkTargets map[string]linkEntry

func (l linkTargets) followed() bool {
	for _, entry := range l {
		if entry.target != "" {
			return true
		}
	}
	return false
}

func (l linkTargets) cached(location string, shared linkTargets) (linkEntry, bool) {
	if entry, ok := l[location]; ok {
		return entry, true
	}
	if shared == nil {
		return linkEntry{}, false
	}
	entry, ok := shared[location]
	if !ok || entry.proc {
		return linkEntry{}, false
	}
	if l != nil {
		l[location] = entry
	}
	return entry, true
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
func evalSetting(location string, pinNew bool) (string, string, func(), error) {
	resolved, boundary, _, release, err := evalSettingWith(nil, location, nil, pinOptions{pinLocal: pinNew, persist: pinNew})
	return resolved, boundary, release, err
}

func evalSettingWith(links linkTargets, location string, shared linkTargets, opts pinOptions) (string, string, map[string]*pinnedLink, func(), error) {
	var snap *procSnapshot
	persist := opts.persist
	if opts.borrowed != nil {
		persist = false
	} else {
		snap = keptLinks.borrow(location)
	}
	lookup := &pinLookup{
		key:      location,
		pinLocal: opts.pinLocal,
		persist:  persist,
		snap:     snap,
		borrowed: opts.borrowed,
	}
	volume := filepath.VolumeName(location)
	resolved, boundary, err := evalLinksFrom(links, volume+string(filepath.Separator), "", location[len(volume):], shared, lookup)
	lookup.finish(err)
	if err != nil {
		lookup.release()
		return "", "", nil, noopRelease, err
	}
	if lookup.snap == nil && len(lookup.owned) == 0 {
		return resolved, boundary, lookup.usedPins(), noopRelease, nil
	}
	return resolved, boundary, lookup.usedPins(), lookup.release, nil
}

// evalLinksFrom resolves name inside folder, a path free of links. When boundary
// is non-empty, full-path links and ".." past boundary are refused.
func evalLinksFrom(links linkTargets, folder, boundary, name string, shared linkTargets, lookup *pinLookup) (string, string, error) {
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

		step, err := resolveLinkStep(resolved, filepath.Join(resolved, segment), links, shared, lookup)
		if err != nil {
			return "", "", err
		}
		if step.target == "" {
			resolved = step.next
			if step.elsewhere {
				boundary = step.next
			}
			continue
		}

		followed++
		if followed > maxLinks {
			return "", "", &fs.PathError{Op: "resolve", Path: location, Err: errLoop}
		}

		resolved, pending, err = applyLinkTarget(resolved, boundary, step.target, pending)
		if err != nil {
			return "", "", err
		}
	}

	if runtime.GOOS != "windows" {
		return resolved, boundary, nil
	}

	// Give short names and other spellings their one true form.
	resolved, err := filepath.EvalSymlinks(resolved)
	return resolved, boundary, err //nolint:wrapcheck // the error already names the path
}

func resolveLinkStep(resolved, location string, links, shared linkTargets, lookup *pinLookup) (linkStep, error) {
	if pin, ok := lookup.existing(location); ok {
		lookup.record(location, pin)
		if pin.elsewhere {
			return linkStep{next: pin.through, proc: true, elsewhere: true}, nil
		}
	}

	if entry, ok := links.cached(location, shared); ok && !entry.proc {
		return linkStep{target: entry.target, next: location}, nil
	}

	step, err := readLink(resolved, location, lookup)
	if err != nil {
		return linkStep{}, err
	}
	if links != nil {
		links[location] = linkEntry{target: step.target, proc: step.proc}
	}
	return step, nil
}

func applyLinkTarget(resolved, boundary, rawTarget string, pending []string) (string, []string, error) {
	const separator = string(filepath.Separator)
	target := filepath.FromSlash(rawTarget)
	volume := filepath.VolumeName(target)
	if volume != "" || strings.HasPrefix(target, separator) {
		if boundary != "" {
			return "", nil, errOtherRoot
		}
		resolved = cmp.Or(volume, filepath.VolumeName(resolved)) + separator
	}
	return resolved, append(strings.Split(target[len(volume):], separator), pending...), nil
}
