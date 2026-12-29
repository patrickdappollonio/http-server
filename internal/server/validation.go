package server

import (
	"cmp"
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
	"strconv"
	"strings"
	"sync"

	"github.com/go-playground/validator/v10"
	"github.com/patrickdappollonio/http-server/internal/common"
	"github.com/patrickdappollonio/http-server/internal/middlewares"
)

const warnPrefix = "[WARNING] >>> "

var getValidator = sync.OnceValue(func() *validator.Validate {
	v := validator.New()
	v.RegisterTagNameFunc(func(fld reflect.StructField) string {
		return fld.Tag.Get("flagName")
	})
	// Custom tag registration only fails on an empty tag or nil function.
	_ = v.RegisterValidation("ispathprefix", validateIsPathPrefix)
	_ = v.RegisterValidation("httpstatus", validateIsHTTPStatus)
	return v
})

// ErrTokenDatesWithoutLogin is the startup error for a server told to check the
// dates of tokens that has no JWT key and no other login.
var ErrTokenDatesWithoutLogin = errors.New("the \"ensure-unexpired-jwt\" setting is on but the JWT key is missing, so the site would be open to everyone: set the \"jwt-key\" setting, or turn off \"ensure-unexpired-jwt\"")

// Validate checks the configuration using struct tags and validate
// if the fields are valid per those rules
func (s *Server) Validate() error {
	// A login needs both halves, and starting with only one would leave
	// the site open or silently ignore what was configured. The messages
	// don't include the values, as both are secrets.
	if s.Username != "" && s.Password == "" {
		return errors.New("a username was set without a password: set both the username and password settings, or neither")
	}

	if s.Password != "" && s.Username == "" {
		return errors.New("a password was set without a username: set both the username and password settings, or neither")
	}

	// Checking the dates of tokens turns no login on
	if s.ValidateTimedJWT && s.JWTSigningKey == "" && !s.IsBasicAuthEnabled() {
		return ErrTokenDatesWithoutLogin
	}

	// Remember the settings file in use before anything re-points its path
	if s.LoadedSettings == nil {
		if info, err := os.Stat(s.SettingsFile); err == nil {
			s.LoadedSettings = &LoadedFile{info: info}
		}
	}

	// Check that the status code is set only if the status page was also set
	if s.CustomNotFoundStatusCode != 0 && s.CustomNotFoundPage == "" {
		return &SettingError{
			Setting: "custom-404-code",
			Value:   strconv.Itoa(s.CustomNotFoundStatusCode),
			Problem: "it needs a custom 404 page: set the \"custom-404\" setting too, or remove this one",
		}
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
			return &SettingError{
				Setting: "custom-css-file",
				Value:   s.CustomCSS,
				Problem: fmt.Sprintf("it is outside the server's path %s: it must be served from the server itself", shown("path", s.Path)),
				Other:   "path",
			}
		}
	}

	size, err := common.ParseSize(s.ETagMaxSize)
	if err != nil {
		return fmt.Errorf("unable to parse ETag max size: %w", err)
	}

	s.etagMaxSizeBytes = size

	s.markdownMaxBytes, err = common.ParseSize(cmp.Or(s.MarkdownMaxSize, DefaultMarkdownMaxSize))
	if err != nil {
		return fmt.Errorf("unable to parse the max size for markdown: %w", err)
	}

	if problem, refused := OtherRootProblem(s.Path); refused {
		return &SettingError{Setting: "path", Value: s.Path, Problem: problem}
	}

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

	s.notFoundPage = nil
	if s.CustomNotFoundPage != "" {
		page, err := s.loadNotFoundPage()
		if err != nil {
			return &SettingError{Setting: "custom-404", Value: s.CustomNotFoundPage, Problem: s.notFoundPageProblem(err)}
		}
		s.notFoundPage = page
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
			return &SettingError{
				Setting: "custom-css-file",
				Value:   s.CustomCSS,
				Problem: fmt.Sprintf(
					"it can't be served to visitors: it must be a file the server can read, with a name that isn't hidden, that doesn't lead outside the server's path %s",
					shown("path", s.Path),
				),
				Other: "path",
			}
		}
	}

	return nil
}

// notFoundPageProblem says why the custom 404 page, which failed with err, can't
// be used, and what to do when only its name is the problem.
func (s *Server) notFoundPageProblem(err error) string {
	if errors.Is(err, os.ErrNotExist) {
		return "it does not exist"
	}

	if errors.Is(err, errOutside) {
		return "a link in the served folder leads to a file outside the served folder: copy the file into it, or give the path of the file itself"
	}

	if errors.Is(err, errOtherRoot) {
		return err.Error()
	}

	if !errors.Is(err, errNotPublic) {
		// The cause repeats the path
		if MayHoldSecret(s.CustomNotFoundPage) {
			return "the server can't access it"
		}

		// It can also name the file that a link leads to
		if failed, ok := errors.AsType[*fs.PathError](err); ok && MayHoldSecret(failed.Path) {
			err = failed.Err
		}

		return "the server can't access it: " + err.Error()
	}

	if errors.Is(err, errFolder) {
		return "it is a folder"
	}

	if errors.Is(err, errIrregular) {
		return "it is not a regular file"
	}

	// These files mostly have a hidden name too, but another name would not help
	if info, err := os.Stat(s.CustomNotFoundPage); err == nil && isAnyOf(info, s.privateFiles()) {
		return "it is the settings file or the redirections file of this server"
	}

	return fmt.Sprintf(
		"its name, or the name of the file it links to, is hidden from visitors: use another name, one that doesn't start with %q and is not %q or \"_redirects\"",
		s.ConfigFilePrefix, redirectionsPath,
	)
}

// OtherRootProblem returns the refusal reason and true if location follows a
// full-path link or steps back past another process's root.
func OtherRootProblem(location string) (string, bool) {
	if location == "" {
		return "", false
	}
	served, err := fullPath(location)
	if err != nil {
		return "", false
	}
	_, _, release, err := evalSetting(nil, served, false)
	release()
	if errors.Is(err, errOtherRoot) {
		return err.Error(), true
	}
	return "", false
}

// validateServedFolder checks read permission on the served folder and pins
// the process root it resolves through, if any, for subsequent requests.
func (s *Server) validateServedFolder() error {
	served, err := fullPath(s.Path)
	if err == nil {
		_, err = lookAgain(func(err error) bool { return errors.Is(err, errReplaced) }, func() (struct{}, error) {
			root, boundary, release, err := evalSetting(nil, served, true)
			if err != nil {
				release()
				return struct{}{}, err
			}
			defer release()

			var folder *os.File
			if boundary != "" {
				folder, err = openServedFolder(boundary, root)
			} else {
				folder, err = os.Open(root)
			}
			if err != nil {
				return struct{}{}, err //nolint:wrapcheck // validateServedFolder wraps this error as SettingError
			}
			defer folder.Close()

			_, err = folder.Readdirnames(1)
			return struct{}{}, err //nolint:wrapcheck // validateServedFolder wraps this error as SettingError
		})
	}

	// An empty folder has no first name to read
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}

	if errors.Is(err, errOtherRoot) {
		return &SettingError{Setting: "path", Value: s.Path, Problem: err.Error()}
	}

	// The error repeats the path, which may hold a secret
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}

	return &SettingError{Setting: "path", Value: s.Path, Problem: "the server can't read the folder: " + err.Error()}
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

// validateIsHTTPStatus checks if the value is a known HTTP status code
func validateIsHTTPStatus(field validator.FieldLevel) bool {
	return http.StatusText(int(field.Field().Int())) != ""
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
