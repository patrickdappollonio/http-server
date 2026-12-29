//go:build linux

package server

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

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

	dirFD, err := openPath(boundary, oPath|syscall.O_DIRECTORY|syscall.O_CLOEXEC)
	if errors.Is(err, syscall.ENOTDIR) {
		return zero, errReplaced
	}
	if err != nil {
		return zero, &fs.PathError{Op: "open", Path: boundary, Err: err}
	}
	defer func() { _ = syscall.Close(dirFD) }()

	segments := strings.Split(inside, string(filepath.Separator))
	last := len(segments) - 1
	for i, segment := range segments[:last] {
		nextFD, err := openat(dirFD, segment, oPath|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
				return zero, errReplaced
			}
			return zero, &fs.PathError{Op: "open", Path: filepath.Join(segments[:i+1]...), Err: err}
		}
		_ = syscall.Close(dirFD)
		dirFD = nextFD
	}

	result, err := fn(boundaryDir{fd: dirFD}, segments[last])
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR) {
		return zero, errReplaced
	}
	return result, withPath(err, inside)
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
