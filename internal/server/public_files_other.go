//go:build !linux

package server

import "os"

//nolint:ireturn // returns whatever type the caller's function makes
func useInBoundary[T any](boundary, inside string, fn func(folder dirHandle, base string) (T, error)) (T, error) {
	return useInside(boundary, inside, func(folder *os.Root, base string) (T, error) {
		return fn(folder, base)
	})
}
