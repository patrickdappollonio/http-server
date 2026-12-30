//go:build !linux

package server

import "os"

const oPath = 0

//nolint:ireturn // returns whatever type the caller's function makes
func useInBoundary[T any](boundary, inside string, fn func(folder dirHandle, base string) (T, error)) (T, error) {
	return useInside(boundary, inside, func(folder *os.Root, base string) (T, error) {
		return fn(folder, base)
	})
}

//nolint:ireturn // returns whatever type the caller's function makes
func useInsideBoundary[T any](_, served, inside string, fn func(folder *os.Root, base string) (T, error)) (T, error) {
	return useInside(served, inside, fn)
}

func openServedFolder(_, served string) (*os.File, error) {
	return os.Open(served) //nolint:wrapcheck // caller inspects the path error
}
