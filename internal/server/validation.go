package server

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/patrickdappollonio/http-server/internal/common"
	"github.com/patrickdappollonio/http-server/internal/middlewares"
)

const warnPrefix = "[WARNING] >>> "

// _valid is a global validator instance
var _valid *validator.Validate

// getValidator returns a global validator instance or
// initializes it if it's not set
func getValidator() *validator.Validate {
	if _valid == nil {
		// Create a custom validator
		_valid = validator.New()
		// Add custom validation rules
		_valid.RegisterValidation("ispathprefix", validateIsPathPrefix)
	}

	return _valid
}

// Validate checks the configuration using struct tags and validate
// if the fields are valid per those rules
func (s *Server) Validate() error {
	// Read tag names from struct fields
	getValidator().RegisterTagNameFunc(func(fld reflect.StructField) string {
		return fld.Tag.Get("flagName")
	})

	// A login needs both halves, and starting with only one would leave
	// the site open or silently ignore what was configured. The messages
	// don't include the values, as both are secrets.
	if s.Username != "" && s.Password == "" {
		return errors.New("a username was set without a password: set both the username and password settings, or neither")
	}

	if s.Password != "" && s.Username == "" {
		return errors.New("a password was set without a username: set both the username and password settings, or neither")
	}

	// Remember the settings file in use before anything re-points its path
	if s.LoadedSettings == nil {
		if info, err := os.Stat(s.SettingsFile); err == nil {
			s.LoadedSettings = &LoadedFile{info: info}
		}
	}

	// Check that the status code is set only if the status page was also set
	if s.CustomNotFoundStatusCode != 0 && s.CustomNotFoundPage == "" {
		return errors.New("unable to set custom 404 status code if no custom page was set")
	}

	// Validate custom 404 page
	if s.CustomNotFoundPage != "" {
		// A served folder that can't be looked up has a check of its own below
		if _, _, err := s.resolveNotFoundPage(); err != nil && !errors.Is(err, errServedFolder) {
			page := shown("custom-404", s.CustomNotFoundPage)

			if errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("custom not found file %s does not exist", page)
			}

			if errors.Is(err, errOutside) {
				return fmt.Errorf(
					"custom not found file %s cannot be used: a link in the served folder leads to a file outside the served folder: copy the file into it, or give the path of the file itself",
					page,
				)
			}

			if errors.Is(err, errUnsure) {
				return fmt.Errorf(
					"custom not found file %s cannot be used: the server can't tell from the mounts it knows, those in /proc/self/mountinfo, whether visitors' files include a folder on the way to it: use a file in the served folder, or keep /proc/<pid>/root and folders mounted over each other out of its path and the path of the served folder",
					page,
				)
			}

			if errors.Is(err, errNotPublic) {
				return fmt.Errorf(
					"custom not found file %s cannot be used: names that start with %q and the names %q and \"_redirects\" are hidden from visitors: use a regular file with another name, and not a link to a hidden file",
					page, s.ConfigFilePrefix, redirectionsPath,
				)
			}

			// The cause repeats the path
			if MayHoldSecret(s.CustomNotFoundPage) {
				return fmt.Errorf("unable to process custom 404 page at %s", page)
			}

			return fmt.Errorf("unable to process custom 404 page at %s: %w", page, err)
		}
	}

	// Validate custom not found status code if one was set
	if str := http.StatusText(s.CustomNotFoundStatusCode); s.CustomNotFoundStatusCode != 0 && str == "" {
		return fmt.Errorf("unsupported custom not found status code: %d", s.CustomNotFoundStatusCode)
	}

	// Validate max size for ETag
	if s.ETagMaxSize == "" {
		return errors.New("etag max size is required: set it with --etag-max-size")
	}

	// Validate that if custom CSS is set, that it lives in the path where
	// we're serving files
	stylesheet, inPath := fileInPath(s.Path, s.CustomCSS)
	if s.CustomCSS != "" {
		if !inPath {
			return fmt.Errorf(
				"css file path %s is outside the server's path %s: it must be served from the server itself",
				shown("custom-css-file", s.CustomCSS), shown("path", s.Path),
			)
		}
	}

	size, err := common.ParseSize(s.ETagMaxSize)
	if err != nil {
		return fmt.Errorf("unable to parse ETag max size: %w", err)
	}

	s.etagMaxSizeBytes = size

	// Attempt to validate the structure, and grab the errors
	if err := getValidator().Struct(s); err != nil {
		// If the error isn't empty, and its type is of ValidationError
		// we can provide a better error message for its validation process
		var valerrs validator.ValidationErrors
		if errors.As(err, &valerrs) {
			var merrs MultiError

			for _, e := range valerrs {
				// Convert the error to a human-readable error
				merrs.Append(FieldToValidationError(e))
			}

			return &merrs
		}

		// If the error type is unknown or there's no error
		// return the error as-is
		return fmt.Errorf("unable to validate configuration: %w", err)
	}

	if err := s.validateServedFolder(); err != nil {
		return err
	}

	// Check that visitors can get the custom CSS file
	if s.CustomCSS != "" {
		// Requests are also refused for a hidden name before links are followed
		hidden := slices.ContainsFunc(strings.Split(stylesheet, string(filepath.Separator)), s.isFiltered)

		f, err := s.openPublic(stylesheet)
		if err == nil {
			f.Close()
		}

		if hidden || err != nil {
			return fmt.Errorf(
				"css file %s can't be served to visitors: it must be a file the server can read, with a name that isn't hidden, that doesn't lead outside the server's path %s",
				shown("custom-css-file", s.CustomCSS), shown("path", s.Path),
			)
		}
	}

	return nil
}

// validateServedFolder checks that the server can read the served folder,
// which takes more permissions than entering it. From here on, requests get the
// folder of the process it is taken from, if any.
func (s *Server) validateServedFolder() error {
	served, err := filepath.Abs(s.Path)
	links, root := linkTargets{}, ""
	if err == nil {
		root, err = evalLinks(links, served)
	}
	var folder *os.File
	if err == nil {
		if links.anyIn(root) {
			ledFromInside.Store(served, nil)
		}
		folder, err = os.Open(root)
	}
	if err == nil {
		defer folder.Close()
		_, err = folder.Readdirnames(1)
	}

	// An empty folder has no first name to read
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}

	// The error repeats the path, which may hold a secret
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}

	return fmt.Errorf("unable to read the served folder %s: %w", shown("path", s.Path), err)
}

var reIsPathPrefix = regexp.MustCompile(`^/[\w\-\_]+(/[\w\-\_]+)*/$`)

// validateIsPathPrefix checks if the value is a valid path prefix
// which needs to start or end with a forward slash, and include
// within alphanumeric, dashes or underscores, or additional forward slashes
func validateIsPathPrefix(field validator.FieldLevel) bool {
	if field.Field().String() == "/" {
		return true
	}

	return reIsPathPrefix.MatchString(field.Field().String())
}

// fileInPath returns the name of file inside basepath, or false if it isn't
// written as a path inside it.
func fileInPath(basepath, file string) (string, bool) {
	absbasepath, err := filepath.Abs(basepath)
	if err != nil {
		return "", false
	}

	absfile, err := filepath.Abs(file)
	if err != nil {
		return "", false
	}

	rel, err := filepath.Rel(absbasepath, absfile)
	if err != nil {
		return "", false
	}

	return rel, rel != "." && filepath.IsLocal(rel)
}

func (s *Server) printWarningf(format string, args ...interface{}) {
	if s.LogOutput != nil {
		fmt.Fprintln(s.LogOutput, warnPrefix+middlewares.EscapeLogText(fmt.Sprintf(format, args...)))
	}
}
