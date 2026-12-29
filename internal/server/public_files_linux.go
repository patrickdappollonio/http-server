//go:build linux

package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const oPath = unix.O_PATH

type boundaryDir struct {
	fd int
}

//nolint:ireturn // os.FileInfo is what stat calls return
func (d boundaryDir) Lstat(name string) (os.FileInfo, error) {
	fd, err := openat(d.fd, name, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: err}
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names the path
	}
	return info, nil
}

func (d boundaryDir) OpenFile(name string, flag int, perm os.FileMode) (*os.File, error) {
	fd, err := openat(d.fd, name, flag|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(perm))
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// useInBoundary walks inside from boundary with O_PATH descriptors without
// following links or requiring read permission on traversed folders.
//
//nolint:ireturn // returns whatever type the caller's function makes
func useInBoundary[T any](boundary, inside string, fn func(folder dirHandle, base string) (T, error)) (T, error) {
	var zero T
	if !filepath.IsLocal(inside) {
		return zero, errOtherRoot
	}
	inside = filepath.Clean(inside)

	segments := strings.Split(inside, string(filepath.Separator))
	last := len(segments) - 1
	dir, err := walkBoundaryDir(boundary, segments[:last], true)
	if err != nil {
		return zero, err
	}
	defer dir.Close()

	result, err := fn(boundaryDir{fd: int(dir.Fd())}, segments[last])
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return zero, errReplaced
	}
	return result, withPath(err, inside)
}

// useInsideBoundary opens served as an *os.Root via boundary so fn gets *os.Root
// confinement for public requests, unlike useInBoundary's dirHandle walk.
//
//nolint:ireturn // returns whatever type the caller's function makes
func useInsideBoundary[T any](boundary, served, inside string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	folder, err := openRootInBoundary(boundary, served)
	if err != nil {
		var zero T
		return zero, err
	}
	return useInRoot(folder, inside, fn)
}

//nolint:ireturn // returns whatever type the caller's function makes
func withBoundaryDir[T any](boundary, served string, replacedOnNotDir bool, fn func(held *os.File) (T, error)) (T, error) {
	var zero T
	held, err := openBoundaryDir(boundary, served, replacedOnNotDir)
	if err != nil {
		return zero, withPath(err, served)
	}
	defer held.Close()

	result, err := fn(held)
	if err != nil {
		return zero, withPath(err, served)
	}
	return result, nil
}

func openRootInBoundary(boundary, served string) (*os.Root, error) {
	return withBoundaryDir(boundary, served, true, func(held *os.File) (*os.Root, error) {
		folder, err := os.OpenRoot(pathOf(held) + asFolder)
		if errors.Is(err, syscall.ENOTDIR) {
			return nil, errReplaced
		}
		return folder, err //nolint:wrapcheck // withBoundaryDir sets the path on return
	})
}

func openServedFolder(boundary, served string) (*os.File, error) {
	return withBoundaryDir(boundary, served, false, func(held *os.File) (*os.File, error) {
		return os.Open(pathOf(held)) //nolint:wrapcheck // withBoundaryDir sets the path on return
	})
}

func openBoundaryDir(boundary, served string, replacedOnNotDir bool) (*os.File, error) {
	target, err := boundaryTarget(boundary, served)
	if err != nil {
		return nil, err
	}
	rel := filepath.Clean(target.rel)
	if rel == "." {
		return walkBoundaryDir(target.dir, nil, replacedOnNotDir)
	}
	return walkBoundaryDir(target.dir, strings.Split(rel, string(filepath.Separator)), replacedOnNotDir)
}

func walkBoundaryDir(boundary string, segments []string, replacedOnNotDir bool) (*os.File, error) {
	// boundary is a /proc mount-namespace link, so O_NOFOLLOW applies only to walked segments.
	dirFD, err := openPath(boundary, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC)
	if err != nil {
		if replacedOnNotDir && errors.Is(err, syscall.ENOTDIR) {
			return nil, errReplaced
		}
		return nil, &fs.PathError{Op: "open", Path: boundary, Err: err}
	}
	dir := os.NewFile(uintptr(dirFD), boundary)

	for i, segment := range segments {
		if segment == "" || segment == "." {
			continue
		}
		path := filepath.Join(segments[:i+1]...)
		nextFD, err := openat(int(dir.Fd()), segment, oPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			dir.Close()
			return nil, &fs.PathError{Op: "open", Path: path, Err: err}
		}

		next := os.NewFile(uintptr(nextFD), path)
		info, err := next.Stat()
		if err != nil {
			next.Close()
			dir.Close()
			return nil, err //nolint:wrapcheck // the error already names the path
		}
		if info.IsDir() {
			dir.Close()
			dir = next
			continue
		}
		next.Close()
		dir.Close()
		if info.Mode()&fs.ModeSymlink != 0 || i < len(segments)-1 || replacedOnNotDir {
			return nil, errReplaced
		}
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.ENOTDIR}
	}
	return dir, nil
}

func openPath(name string, flags int) (int, error) {
	for {
		fd, err := syscall.Open(name, flags, 0)
		if !errors.Is(err, syscall.EINTR) {
			return fd, err //nolint:wrapcheck // callers wrap in fs.PathError
		}
	}
}

func openat(dirFD int, name string, flags int, mode uint32) (int, error) {
	for {
		fd, err := syscall.Openat(dirFD, name, flags, mode)
		if !errors.Is(err, syscall.EINTR) {
			return fd, err //nolint:wrapcheck // callers wrap in fs.PathError
		}
	}
}
