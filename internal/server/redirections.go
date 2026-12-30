package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/patrickdappollonio/http-server/internal/redirects"
)

// redirectionsPath is the path to the redirections file
const redirectionsPath = "_redirections"

// getPathToRedirectionsFile returns the path to the redirections file
// with the current http-server "served" directory
func (s *Server) getPathToRedirectionsFile() string {
	return path.Join(s.Path, redirectionsPath)
}

// shownRedirectionsFile returns the redirections file for a startup error,
// without its path when the path may hold a secret.
func (s *Server) shownRedirectionsFile() string {
	file := s.getPathToRedirectionsFile()
	if MayHoldSecret(file) {
		return strconv.Quote(redirectionsPath) + " in the served folder"
	}

	return strconv.Quote(file)
}

type loadedContent struct {
	data   []byte
	loaded *LoadedFile
}

// readRedirectionsFile reads the redirections file of the folder that visitors get,
// which its path may no longer lead to. The LoadedFile is nil if there is no file.
func (s *Server) readRedirectionsFile() ([]byte, *LoadedFile, error) {
	served, err := fullPath(s.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("unable to find the working folder: %w", err)
	}

	result, err := lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (loadedContent, error) {
		root, boundary, release, err := evalSetting(served, true)
		if err != nil {
			return loadedContent{}, err
		}
		defer release()

		file, _, err := evalLinksFrom(nil, root, boundary, redirectionsPath, nil, nil)
		if errors.Is(err, fs.ErrNotExist) {
			// Having no rules is fine, unlike a folder that is gone by now.
			_, statErr := statIn(boundary, root)
			return loadedContent{}, statErr //nolint:wrapcheck // withPath sets the path on return
		}
		if err != nil {
			return loadedContent{}, err
		}

		target, err := rulesTarget(root, boundary, file)
		if err != nil {
			return loadedContent{}, err
		}

		res, err := useTarget(target, readLoadedRegularFile)
		if errors.Is(err, fs.ErrNotExist) {
			_, statErr := statIn(boundary, root)
			return loadedContent{}, statErr //nolint:wrapcheck // withPath sets the path on return
		}
		return res, err
	})
	return result.data, result.loaded, withPath(err, s.getPathToRedirectionsFile())
}

// rulesTarget returns the folder and relative path to open file inside,
// refusing targets outside boundary and keeping the boundary walk when set.
func rulesTarget(root, boundary, file string) (fileTarget, error) {
	dir, base := filepath.Dir(file), filepath.Base(file)
	if dir == file {
		return fileTarget{}, errIrregular
	}
	if boundary != "" {
		return boundaryTarget(boundary, file)
	}
	if rel, err := filepath.Rel(root, file); err == nil && filepath.IsLocal(rel) {
		return fileTarget{dir: root, rel: rel}, nil
	}
	return fileTarget{dir: dir, rel: base}, nil
}

// readLoadedRegularFile reads base in folder without following symlinks,
// returning its bytes and LoadedFile identity from the same open file.
func readLoadedRegularFile(folder dirHandle, base string) (loadedContent, error) {
	found, err := lstatDirHandle(folder, base)
	if err != nil {
		return loadedContent{}, err
	}
	if found.Mode()&fs.ModeSymlink != 0 {
		return loadedContent{}, errReplaced
	}
	if !IsContentFile(found) {
		return loadedContent{}, errIrregular
	}

	f, err := openUnleased(func(flag int) (*os.File, error) { return folder.OpenFile(base, flag, 0) })
	if err != nil {
		return loadedContent{}, err //nolint:wrapcheck // the error already names the path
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
		return loadedContent{}, err
	}

	data, err := io.ReadAll(f)
	if err != nil {
		f.Close()
		return loadedContent{}, err //nolint:wrapcheck // the error already names the path
	}

	loaded, err := newLoadedFile(f)
	if err != nil {
		return loadedContent{}, err
	}
	return loadedContent{data: data, loaded: loaded}, nil
}

// LoadRedirectionsIfEnabled loads the served folder's redirections file if
// present, restricting redirects to same-site targets when JWT auth is active.
func (s *Server) LoadRedirectionsIfEnabled() error {
	// If redirections are disabled, return immediately
	if s.DisableRedirects {
		return nil
	}

	// Load the redirections file
	b, loaded, err := s.readRedirectionsFile()
	if errors.Is(err, errIrregular) {
		return fmt.Errorf("redirections file %s is not a regular file", s.shownRedirectionsFile())
	}
	if errors.Is(err, errLoop) {
		return fmt.Errorf("unable to read redirections file at %s: %w", s.shownRedirectionsFile(), syscall.ELOOP)
	}
	if err != nil {
		// The cause repeats the path
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok && MayHoldSecret(s.getPathToRedirectionsFile()) {
			err = pathErr.Err
		}

		return fmt.Errorf("unable to read redirections file at %s: %w", s.shownRedirectionsFile(), err)
	}
	if loaded == nil {
		return nil
	}
	s.loadedRules = loaded

	// Parse the redirections file
	engine, err := redirects.New(string(b))
	if err != nil {
		return fmt.Errorf("redirection error on file %s: %w", s.shownRedirectionsFile(), err)
	}

	// With JWT, requests can carry a token that belongs to this site only
	if s.JWTSigningKey != "" {
		if err := engine.KeepTokenOnSite(); err != nil {
			return fmt.Errorf("redirection error on file %s: %w", s.shownRedirectionsFile(), err)
		}
	}

	// Set the redirections engine
	s.redirects = engine
	return nil
}
