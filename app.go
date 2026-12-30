package main

import (
	"bytes"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/patrickdappollonio/http-server/internal/common"
	"github.com/patrickdappollonio/http-server/internal/server"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.uber.org/automaxprocs/maxprocs"
	"go.yaml.in/yaml/v3"
)

const (
	configFilePrefix = ".http-server" // no extension, cobra will pick from several options
	envVarPrefix     = "file_server_" // case insensitive, it's uppercased in code
)

var version = "development"

func run() error {
	// A request that comes during startup waits until the server can act on it
	reloads := server.ReloadRequests()

	// Create a logger
	logger := log.New(os.Stdout, "", log.LstdFlags)

	// Configure max processes
	undoFn, err := maxprocs.Set()
	if err != nil {
		logger.Printf("Unable to set max procs: %s -- will continue without setting them", err)
		undoFn()
	}

	output := &lineLogger{logger: logger}

	srv := &server.Server{}
	if serve, err := loadSettings(srv, output); err != nil || !serve {
		return err
	}

	srv.PrintStartup()

	return srv.ListenAndReload(reloads, func(next *server.Server) error { //nolint:wrapcheck // no need to wrap this error
		_, err := loadSettings(next, output)
		return err
	})
}

// loadSettings populates srv for startup or reload. It returns false when
// the command line exits without serving, such as for --help or --version.
func loadSettings(srv *server.Server, output io.Writer) (bool, error) {
	serve := false

	srv.ConfigFilePrefix = configFilePrefix

	// Create the root command
	rootCmd := &cobra.Command{
		Use:           "http-server",
		Short:         "A simple HTTP server and a directory listing tool.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,

		Args: func(cmd *cobra.Command, words []string) error {
			if err := errors.Join(valueMistakes(cmd.Flags(), os.Args[1:])...); err != nil {
				return err
			}

			if len(words) > 0 {
				return errStrayWord
			}

			return nil
		},

		// Bind viper settings against the root command
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			return bindCobraAndViper(cmd, srv)
		},

		RunE: func(cmd *cobra.Command, _ []string) error {
			// Set the message output to the appropriate writer
			srv.LogOutput = cmd.OutOrStdout()
			srv.SetVersion(version)

			// Validate fields to make sure they're correct
			if err := srv.Validate(); err != nil {
				return fmt.Errorf("unable to validate configuration: %w", withSources(cmd.Flags(), err))
			}

			// Add custom CSS file to skip force download list if specified
			if srv.CustomCSS != "" {
				stylesheet, err := filepath.Abs(srv.CustomCSS)
				if err != nil {
					return fmt.Errorf("unable to find custom CSS file: %w", err)
				}
				srv.SkipForceDownloadFiles = append(srv.SkipForceDownloadFiles, stylesheet)
			}

			// Load redirections file if enabled
			if err := srv.LoadRedirectionsIfEnabled(); err != nil {
				return fmt.Errorf("unable to load redirections file: %w", err)
			}

			serve = true
			return nil
		},
	}

	rootCmd.SetOut(output)

	// Bypass output so help text does not get log prefixes.
	originalHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		cmd.SetOut(os.Stdout)
		originalHelp(cmd, args)
	})

	// Bypass output so usage text does not get log prefixes.
	origUsage := rootCmd.UsageFunc()
	rootCmd.SetUsageFunc(func(cmd *cobra.Command) error {
		cmd.SetOut(os.Stdout)
		return origUsage(cmd)
	})

	// Define the flags for the root command
	flags := rootCmd.Flags()
	flags.IntVarP(&srv.Port, "port", "p", 5000, "port to configure the server to listen on")
	flags.StringVarP(&srv.Path, "path", "d", "./", "path to the directory you want to serve")
	flags.StringVar(&srv.PathPrefix, "pathprefix", "/", "path prefix for the URL where the server will listen on")
	flags.BoolVar(&srv.CorsEnabled, "cors", false, "enable CORS support by setting the \"Access-Control-Allow-Origin\" header to \"*\"")
	flags.StringVar(&srv.Username, "username", "", "username for basic authentication")
	flags.StringVar(&srv.Password, "password", "", "password for basic authentication")
	flags.StringVar(&srv.PageTitle, "title", "", "title of the directory listing page")
	flags.BoolVar(&srv.HideLinks, "hide-links", false, "hide the links to this project's source code visible in the header and footer")
	flags.BoolVar(&srv.DisableCacheBuster, "disable-cache-buster", false, "disable the cache buster for assets from the directory listing feature")
	flags.BoolVar(&srv.DisableMarkdown, "disable-markdown", false, "disable the markdown rendering feature")
	flags.BoolVar(&srv.MarkdownBeforeDir, "markdown-before-dir", false, "render markdown content before the directory listing")
	flags.BoolVar(&srv.MarkdownAllowHTML, "markdown-allow-html", false, "keep raw HTML and script links in rendered markdown: use only if everyone who can write markdown files there is trusted")
	flags.StringVar(&srv.MarkdownMaxSize, "markdown-max-size", server.DefaultMarkdownMaxSize, "maximum size of a markdown file to render, where bigger size = more memory and processor usage: larger or too complex files are served as plain text")
	flags.StringVar(&srv.JWTSigningKey, "jwt-key", "", "signing key for JWT authentication")
	flags.BoolVar(&srv.ValidateTimedJWT, "ensure-unexpired-jwt", false, "require JWT tokens to carry the claims \"exp\" and \"iat\", and check them and \"nbf\", if present, against the current time")
	flags.StringVar(&srv.BannerMarkdown, "banner", "", "markdown text to be rendered at the top of the directory listing page")
	flags.BoolVar(&srv.ETagDisabled, "disable-etag", false, "disable etag header generation")
	flags.StringVar(&srv.ETagMaxSize, "etag-max-size", "5M", "maximum size for etag header generation, where bigger size = more processor usage")
	flags.BoolVar(&srv.GzipEnabled, "gzip", false, "enable gzip compression for supported content-types")
	flags.BoolVar(&srv.DisableRedirects, "disable-redirects", false, "disable redirection file handling")
	flags.BoolVar(&srv.DisableDirectoryList, "disable-directory-listing", false, "disable the directory listing feature and return 404s for directories without index")
	flags.StringVar(&srv.CustomNotFoundPage, "custom-404", "", "custom \"page not found\" to serve")
	flags.IntVar(&srv.CustomNotFoundStatusCode, "custom-404-code", 0, "custom status code for pages not found")
	flags.BoolVar(&srv.HideFilesInMarkdown, "hide-files-in-markdown", false, "hide file and directory listing in markdown rendering")
	flags.StringVar(&srv.CustomCSS, "custom-css-file", "", "path within the served files to a custom CSS file")
	flags.BoolVar(&srv.FullMarkdownRender, "render-all-markdown", false, "if enabled, all Markdown files will be rendered using the same rendering as the directory listing READMEs")
	flags.StringSliceVar(&srv.ForceDownloadExtensions, "force-download-extensions", nil, "file extensions that should be downloaded instead of displayed in browser")

	rootCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return flagError(knownSettings(cmd.Flags()), err)
	})

	err := rootCmd.Execute()
	return serve, err //nolint:wrapcheck // no need to wrap this error
}

var errStrayWord = errors.New("the command line has a word that is not a flag, not shown because it may hold a secret: " +
	"the folder to serve is set with \"--path\"; a flag starts with two plain dashes, not a long dash; " +
	"its value follows a space or comes right after an equals sign, and a true or false flag only takes a value " +
	"with an equals sign, as in \"--gzip=false\"; \"--help\" lists every flag")

// lineLogger sends each line written to it, of any length, to a logger.
// A finished line has reached the logger's output when Write returns.
type lineLogger struct {
	logger *log.Logger

	mu      sync.Mutex
	pending []byte
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	data := p
	if len(l.pending) > 0 {
		l.pending = append(l.pending, p...)
		data = l.pending
	}

	for {
		line, rest, found := bytes.Cut(data, []byte("\n"))
		if !found {
			break
		}

		l.logger.Println(string(bytes.TrimSuffix(line, []byte("\r"))))
		data = rest
	}

	if len(data) == 0 {
		l.pending = nil
	} else if len(l.pending) == 0 || len(data) < len(l.pending) {
		l.pending = append([]byte(nil), data...)
	}

	return len(p), nil
}

// A list of cobra flags that should be ignored from automatic
// environment variable binding generation
var ignoredFlags = map[string]struct{}{
	"help":    {},
	"version": {},
}

// A list of cobra flags that need the long form of the environment
// variable name, because the short form can be ambiguous
var skipShortVersionFlag = map[string]struct{}{
	"path": {},
}

// A set of cobra flag names to environment variable aliases
// user to maintain backwards compatibility
var bindingAliases = map[string][]string{
	"username":   {"http_user", envVarPrefix + "username"},
	"password":   {"http_pass", envVarPrefix + "password"},
	"pathprefix": {envVarPrefix + "path_prefix"},
	"title":      {envVarPrefix + "page_title"},
}

// reYAMLLine finds the line a YAML parse error points at. The parser
// quotes the offending text after it, so only the first match is used.
var reYAMLLine = regexp.MustCompile(`\bline (\d+):`)

var reYAMLRepeated = regexp.MustCompile(`\bline (\d+): mapping key .* already defined at line \d+`)

// readSettingsFile returns an empty path and nil error when no settings file
// exists. Returned errors never quote file contents.
func readSettingsFile(v *viper.Viper, srv *server.Server) (string, *yaml.Node, []byte, error) {
	name := findSettingsFile()
	if name == "" {
		return "", nil, nil, nil
	}

	path, err := filepath.Abs(name)
	if err != nil {
		path = name
	}

	info, err := statSettingsFile(name)
	if err != nil {
		srv.SettingsFile = path

		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, nil, fmt.Errorf("settings file %q is a link to a file that does not exist", path)
		}

		return "", nil, nil, fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
	}

	// Without an extension, it can be a folder that has nothing to do with the settings
	if name == configFilePrefix && info.IsDir() {
		return "", nil, nil, nil
	}

	srv.SettingsFile = path

	// Reading a pipe or a device would wait for data that may never come
	if !server.IsContentFile(info) {
		return "", nil, nil, fmt.Errorf("settings file %q is not a regular file", path)
	}

	data, loaded, err := server.ReadLoadedFile(path)
	if err != nil {
		return "", nil, nil, fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
	}
	srv.LoadedSettings = loaded

	contents, err := decodeSettingsYAML(v, path, data)
	if err != nil {
		return "", nil, nil, err
	}

	return path, contents, data, nil
}

// findSettingsFile checks the same names, in the same order, viper itself would try.
func findSettingsFile() string {
	// Lstat doesn't follow links, so only a name that isn't there is skipped
	for _, ext := range viper.SupportedExts {
		name := configFilePrefix + "." + ext
		if _, err := os.Lstat(name); !errors.Is(err, fs.ErrNotExist) {
			return name
		}
	}

	if _, err := os.Lstat(configFilePrefix); !errors.Is(err, fs.ErrNotExist) {
		return configFilePrefix
	}

	return ""
}

func decodeSettingsYAML(v *viper.Viper, path string, data []byte) (*yaml.Node, error) {
	var contents yaml.Node

	documents := yaml.NewDecoder(bytes.NewReader(data))

	err := documents.Decode(&contents)
	if err == nil {
		err = v.ReadConfig(bytes.NewReader(data))
	}

	// An empty file has no document to read
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, invalidYAML(path, &contents, err)
	}

	// Only the first document is loaded, so settings in the rest would be ignored
	for {
		var next yaml.Node

		err := documents.Decode(&next)
		if errors.Is(err, io.EOF) {
			return &contents, nil
		}

		if err != nil {
			return nil, invalidYAML(path, &contents, err)
		}

		if len(next.Content) > 0 && next.Content[0].ShortTag() != "!!null" {
			return nil, fmt.Errorf("settings file %q has more than one YAML document: write all the settings in one, without \"---\" between them", path)
		}
	}
}

// statSettingsFile is overridden by tests to simulate OS-specific file modes.
var statSettingsFile = os.Stat

// invalidYAML omits the raw YAML error text so file contents are not quoted.
func invalidYAML(path string, contents *yaml.Node, err error) error {
	if m := reYAMLRepeated.FindStringSubmatch(err.Error()); m != nil {
		if line := repeatedSettingLine(contents); line != "" {
			return fmt.Errorf("unable to parse settings file %q: a setting is written more than once, again on line %s: keep only one", path, line)
		}

		return fmt.Errorf("unable to parse settings file %q: a value repeats a name, again on line %s: a setting takes a single value or a list of them, not a mapping", path, m[1])
	}

	if strings.HasPrefix(err.Error(), "yaml: unknown anchor ") {
		return fmt.Errorf("unable to parse settings file %q: it uses a YAML alias that is not defined: a value that starts with \"*\" needs quotes around it", path)
	}

	if m := reYAMLLine.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("unable to parse settings file %q: invalid YAML: the parser reported line %s, which may not be the line with the mistake", path, m[1])
	}

	return fmt.Errorf("unable to parse settings file %q: invalid YAML", path)
}

// repeatedSettingLine returns the line where the settings file repeats the name of
// a setting, or an empty string if only the values inside it repeat names.
func repeatedSettingLine(contents *yaml.Node) string {
	// Values that stay as nodes are not checked for repeated names
	var settings map[string]yaml.Node

	err := contents.Decode(&settings)
	if err == nil {
		return ""
	}

	if m := reYAMLRepeated.FindStringSubmatch(err.Error()); m != nil {
		return m[1]
	}

	return ""
}

func withoutPath(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}

	return err
}

func bindCobraAndViper(rootCommand *cobra.Command, srv *server.Server) error {
	v := viper.New()

	// Settings files are always parsed as YAML, whatever their extension
	v.SetConfigType("yaml")

	settingsFile, contents, text, err := readSettingsFile(v, srv)
	if err != nil {
		return err
	}

	// Without the file, the settings it had would go back to their defaults
	if settingsFile == "" && srv.SettingsFile != "" {
		return fmt.Errorf("settings file %q is gone: put it back, or restart the server to run without it", srv.SettingsFile)
	}

	flags := rootCommand.Flags()

	known := knownSettings(flags)
	problems := append(unknownSettings(contents, known, settingsFile), repeatedSettings(contents, known, settingsFile)...)
	problems = append(problems, joinedSettings(contents, text, known, settingsFile)...)
	problems = append(problems, bindFlags(v, flags, contents, settingsFile)...)
	problems = append(problems, flagValueProblems(flags)...)

	// A login that could not be read would also look incomplete
	if len(problems) == 0 {
		problems = loginProblems(flags, usernameOnlyFromSystem(flags))
	}

	return errors.Join(problems...)
}

func bindFlags(v *viper.Viper, flags *pflag.FlagSet, contents *yaml.Node, settingsFile string) []error {
	var problems []error

	flags.VisitAll(func(f *pflag.Flag) {
		if _, ok := ignoredFlags[f.Name]; ok {
			return
		}

		// Flags given in the command line take precedence over everything else
		if f.Changed {
			return
		}

		setting, err := lookupSetting(v, f, contents, settingsFile)
		if err != nil {
			problems = append(problems, err)
			return
		}

		if !setting.found {
			return
		}

		_ = flags.SetAnnotation(f.Name, sourceAnnotation, []string{setting.source}) // only fails for a flag that doesn't exist

		if err := applySetting(flags, f, setting.value); err != nil {
			problems = append(problems, err)
		}
	})

	return problems
}

func flagValueProblems(flags *pflag.FlagSet) []error {
	var problems []error

	for _, name := range []string{etagSizeSetting, markdownSizeSetting} {
		size := flags.Lookup(name)
		if size == nil {
			continue
		}

		if _, err := common.ParseSize(size.Value.String()); err != nil {
			problems = append(problems, unusableValue(size, size.Value.String(), err.Error()))
		}
	}

	flags.VisitAll(func(f *pflag.Flag) {
		list, ok := f.Value.(pflag.SliceValue)
		if !ok {
			return
		}

		if slices.ContainsFunc(list.GetSlice(), func(item string) bool { return strings.TrimSpace(item) == "" }) {
			problems = append(problems, fmt.Errorf("the %q setting in %s has an empty item", f.Name, settingSource(f)))
		}
	})

	return problems
}

const sourceAnnotation = "http-server-source"

func settingSource(f *pflag.Flag) string {
	if source := f.Annotations[sourceAnnotation]; len(source) > 0 {
		return source[0]
	}

	return "the command line"
}

func unusableValue(f *pflag.Flag, value, accepted string) error {
	return &server.SettingError{Setting: f.Name, Value: value, Source: settingSource(f), Problem: accepted}
}

func changedSettingSource(flags *pflag.FlagSet, name string) string {
	if f := flags.Lookup(name); f != nil && f.Changed {
		return settingSource(f)
	}

	return ""
}

func withSources(flags *pflag.FlagSet, err error) error {
	if invalid, ok := errors.AsType[*server.SettingError](err); ok {
		// A default was not read from anywhere
		invalid.Source = changedSettingSource(flags, invalid.Setting)
		invalid.OtherSource = changedSettingSource(flags, invalid.Other)

		return invalid
	}

	found, ok := errors.AsType[*server.MultiError](err)
	if !ok {
		return err
	}

	for i, problem := range found.Errors {
		invalid, ok := errors.AsType[*server.ValidationError](problem)
		if !ok {
			continue
		}

		f := flags.Lookup(invalid.Field)
		if f == nil {
			continue
		}

		if accepted := acceptedValue(f, invalid); accepted != "" {
			found.Errors[i] = unusableValue(f, f.Value.String(), accepted)
		}
	}

	return found
}

// acceptedValue describes what the setting that broke a validation rule
// accepts, or returns an empty string for a conflict between settings.
func acceptedValue(f *pflag.Flag, invalid *server.ValidationError) string {
	switch invalid.Tag {
	case "required":
		return "must not be empty or zero"
	case "min":
		return "must be at least " + invalid.Param
	case "max":
		if f.Value.Type() == "string" {
			return "must have at most " + invalid.Param + " characters"
		}

		return "must be at most " + invalid.Param
	case "ispathprefix":
		return "must start and end with a forward slash, with only letters, digits, dashes, underscores and single slashes in between"
	case "httpstatus":
		return "must be a known HTTP status code, such as 404"
	case "file":
		return "must be a file that exists"
	}

	return ""
}

func knownSettings(flags *pflag.FlagSet) []string {
	var known []string
	flags.VisitAll(func(f *pflag.Flag) {
		if _, ok := ignoredFlags[f.Name]; !ok {
			known = append(known, f.Name)
		}
	})

	return known
}

// dashes are the characters a flag can start with as typed: the plain dash,
// and the long ones that text editors put in its place.
const dashes = "-\u2013\u2014"

// reDashItem matches a dash after a comma, a space or a quote, with text right
// after it as in a flag, and not with a space as in "Q1 - report.pdf".
var reDashItem = regexp.MustCompile(`[,\s"'][` + dashes + `]+[^` + dashes + `\s,"]`)

// valueMistakes reports, without the value, each value in args that its flag
// accepts and that is a mistake all the same.
func valueMistakes(flags *pflag.FlagSet, args []string) []error {
	var problems []error

	known := knownSettings(flags)

	for i := 0; i < len(args) && args[i] != "--"; i++ {
		written := args[i]
		f, value, joined := splitFlag(flags, written)

		// A true or false flag stands on its own
		if f == nil || !joined && (f.NoOptDefVal != "" || i+1 == len(args)) {
			continue
		}

		if !joined {
			i++
			value = args[i]
		}

		if err := dashValue(f, value, joined); err != nil {
			problems = append(problems, err)
			continue
		}

		if err := pathMistake(known, f, written, value); err != nil {
			problems = append(problems, err)
		}
	}

	return problems
}

func splitFlag(flags *pflag.FlagSet, arg string) (*pflag.Flag, string, bool) {
	switch {
	case strings.HasPrefix(arg, "--"):
		name, after, found := strings.Cut(arg[2:], "=")
		return flags.Lookup(name), after, found
	case len(arg) > 1 && arg[0] == '-':
		return flags.ShorthandLookup(arg[1:2]), strings.TrimPrefix(arg[2:], "="), len(arg) > 2
	}

	return nil, "", false
}

func dashValue(f *pflag.Flag, value string, joined bool) error {
	if first, _ := utf8.DecodeRuneInString(value); !joined && strings.ContainsRune(dashes, first) {
		return fmt.Errorf(
			"the value after the %q flag starts with a dash and is not shown, as it may be another flag: a value that starts with a dash is joined to its flag with an equals sign",
			"--"+f.Name,
		)
	}

	if _, ok := f.Value.(pflag.SliceValue); ok && reDashItem.MatchString(value) {
		return fmt.Errorf(
			"the %q flag has an item that starts with a dash and is not shown, as it may be another flag: give such an item on its own, joined to the flag with an equals sign and with nothing before its dash",
			"--"+f.Name,
		)
	}

	return nil
}

// flagError rewrites an error from parsing the command line so that it never
// includes a value, since a mistyped flag can carry a password or a key.
func flagError(known []string, err error) error {
	if missing, ok := errors.AsType[*pflag.ValueRequiredError](err); ok {
		return missing
	}

	if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
		return invalidValueFlagError(invalid, known)
	}

	var written string
	if unknown, ok := errors.AsType[*pflag.NotExistError](err); ok {
		written = unknown.GetSpecifiedShortnames()

		switch len(written) {
		case 0:
			return unknownFlagError(unknown.GetSpecifiedName(), known)
		case 1:
			return fmt.Errorf("unknown flag %q", "-"+written)
		}
	} else if syntax, ok := errors.AsType[*pflag.InvalidSyntaxError](err); ok {
		written = strings.TrimLeft(syntax.GetSpecifiedFlag(), "-")
	}

	msg := "invalid flag: names longer than one letter are written with two dashes"
	if guess := intendedSetting(written, known); guess != "" {
		msg += fmt.Sprintf(", did you mean %q?", "--"+guess)
	}

	return errors.New(msg)
}

func invalidValueFlagError(invalid *pflag.InvalidValueError, known []string) error {
	f := invalid.GetFlag()
	msg := fmt.Sprintf("invalid value for the %q flag", "--"+f.Name)

	if accepted := acceptedType(f); accepted != "" {
		msg += ": " + accepted
	}

	// With one dash, -password is the -p flag with the value "assword"
	if f.Shorthand != "" {
		if guess := intendedSetting(f.Shorthand+invalid.GetValue(), known); guess != "" {
			msg += fmt.Sprintf("; if you meant %q, write it with two dashes", "--"+guess)
		}
	}

	return errors.New(msg)
}

func unknownFlagError(name string, known []string) error {
	msg := "unknown flag"
	if printableName(name, known) {
		msg += fmt.Sprintf(" %q", "--"+name)
	} else {
		msg += ", not shown because it may include a value (separate them with a space or an equals sign)"
	}

	if guess := intendedSetting(name, known); guess != "" {
		msg += fmt.Sprintf(": did you mean %q?", "--"+guess)
	}

	return errors.New(msg)
}

var loginSettings = []string{usernameSetting, passwordSetting, jwtKeySetting}

var reSettingName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// printableName rejects names that may have a value glued on from a mistyped
// separator, such as "password:secret" or "passwordsecret".
func printableName(name string, known []string) bool {
	if !reSettingName.MatchString(name) {
		return false
	}

	const digits = "0123456789"
	checkSecret := len(name) > len("pass") && server.MayHoldSecret(name)
	hasDigits := strings.ContainsAny(name, digits)
	if checkSecret || hasDigits {
		closest := closestSetting(name, known)
		// "pass" and "jwt" are what people shorten the secret settings to
		if checkSecret && closest == "" {
			return false
		}
		// Digits mostly come from a value, unless the name is close to a setting that has them
		if hasDigits && !strings.ContainsAny(closest, digits) {
			return false
		}
	}

	likelySecret := closestSetting(name, loginSettings) != ""
	for i := range name {
		start := name[:i]
		guess := closestSetting(start, loginSettings)

		if guess != "" && (!likelySecret || len(start) >= len(guess)) {
			return false
		}
	}

	return true
}

const settingSeparators = "=: "

func intendedSetting(text string, known []string) string {
	if i := strings.IndexAny(text, settingSeparators); i >= 0 {
		text = text[:i]
	}

	return closestSetting(text, known)
}

func pathMistake(known []string, f *pflag.Flag, written, path string) error {
	if f.Name != pathSetting || isDirectory(path) {
		return nil
	}
	if _, refused := server.OtherRootProblem(path); refused {
		return nil
	}

	short := "-" + f.Shorthand

	flag := "--" + f.Name
	if !strings.HasPrefix(written, "--") {
		flag = short
	}

	msg := fmt.Sprintf("the %q setting given to the %q flag is not a directory, and is not shown because it may hold a secret", f.Name, flag)
	if quoted, ok := server.HarmlessValue(f.Name, path); ok {
		msg = fmt.Sprintf("the path %s given to the %q flag is not a directory", quoted, flag)
	}

	// With one dash, -disable-etag is the -d flag with the value "isable-etag"
	if guess := intendedSetting(f.Shorthand+path, known); guess != "" && written == short+path {
		return fmt.Errorf("%s; if you meant %q, write it with two dashes", msg, "--"+guess)
	}

	if guess := intendedSetting(path, known); guess != "" {
		msg += fmt.Sprintf("; if you meant the %q setting, write it as a flag, as in %q", guess, "--"+guess)
	}

	return errors.New(msg)
}

func isDirectory(path string) bool {
	info, err := os.Stat(path) //nolint:gosec // the path comes from whoever starts the server

	return err == nil && info.IsDir()
}

// settingEnvNames lists the environment variables a flag can be set from,
// in order of preference.
func settingEnvNames(f *pflag.Flag) []string {
	newName := strings.ReplaceAll(f.Name, "-", "_")

	var names []string

	if _, found := skipShortVersionFlag[f.Name]; !found {
		names = append(names, strings.ToUpper(newName))
	}

	names = append(names, strings.ToUpper(envVarPrefix+newName))

	for _, alias := range bindingAliases[f.Name] {
		names = append(names, strings.ToUpper(alias))
	}

	return names
}

const (
	pathSetting         = "path"
	usernameSetting     = "username"
	passwordSetting     = "password"
	jwtKeySetting       = "jwt-key"
	tokenDatesSetting   = "ensure-unexpired-jwt"
	etagSizeSetting     = "etag-max-size"
	markdownSizeSetting = "markdown-max-size"

	// ambientUsernameVar collides with the username setting's env var because
	// Windows and some Linux desktops set USERNAME to the logged-in user.
	ambientUsernameVar = "USERNAME"
)

func usernameOnlyFromSystem(flags *pflag.FlagSet) bool {
	username := flags.Lookup(usernameSetting)

	return username != nil && username.Value.String() != "" &&
		settingSource(username) == "the environment variable "+ambientUsernameVar
}

// loginProblems reports incomplete or empty login settings. When a JWT key is
// set alongside an ambient USERNAME without a password, it clears username.
func loginProblems(flags *pflag.FlagSet, onlyFromSystem bool) []error {
	username, _ := flags.GetString(usernameSetting)
	password, _ := flags.GetString(passwordSetting)
	key, _ := flags.GetString(jwtKeySetting)

	if key != "" && password == "" && onlyFromSystem {
		_ = flags.Set(usernameSetting, "") // a text flag takes any value
	}

	if key != "" || username != "" && password != "" {
		return nil
	}

	var problems []error

	if onlyFromSystem {
		if dates, _ := flags.GetBool(tokenDatesSetting); dates {
			problems = append(problems, server.ErrTokenDatesWithoutLogin)
		}

		problems = append(problems, fmt.Errorf(
			"the environment variable %[1]s sets a username without a password: give a password, or clear %[1]s: remove the variable, as an empty one also stops the server (Windows and some desktops set it to the name of the logged in user)",
			ambientUsernameVar,
		))
	}

	for _, name := range loginSettings {
		if f := flags.Lookup(name); f != nil && f.Changed && f.Value.String() == "" {
			problems = append(problems, fmt.Errorf(
				"the %q setting read from %s is empty: give it a value or remove it (without a username, a password or a JWT key, the server starts without a login)",
				name, settingSource(f),
			))
		}
	}

	return problems
}

func unknownSettings(contents *yaml.Node, known []string, settingsFile string) []error {
	var problems []error

	for _, entry := range topLevelEntries(contents) {
		name := entry.key.Value
		if slices.Contains(known, strings.ToLower(name)) {
			continue
		}

		// A missing colon turns a value into a name without a value of its own
		printable := printableName(name, known)
		if entry.value.ShortTag() == "!!null" && closestSetting(name, known) == "" {
			printable = false
		}

		where := fmt.Sprintf("on line %d of the settings file %q", entry.key.Line, settingsFile)

		msg := fmt.Sprintf("unknown setting %q %s", name, where)
		if !printable {
			msg = fmt.Sprintf("unknown setting %s, not shown because it may include a value (separate them with a colon and a space)", where)
		}

		if guess := intendedSetting(name, known); guess != "" {
			msg += fmt.Sprintf(": did you mean %q?", guess)
		}

		problems = append(problems, errors.New(msg))
	}

	return problems
}

// repeatedSettings reports the settings written twice in the settings file in
// different capitals. Names are read in any capitals, so one value would be lost.
func repeatedSettings(contents *yaml.Node, known []string, settingsFile string) []error {
	var problems []error

	spellings := map[string]string{}
	for _, entry := range topLevelEntries(contents) {
		written := entry.key.Value
		name := strings.ToLower(written)

		first, seen := spellings[name]
		if !seen {
			spellings[name] = written
			continue
		}

		if first != written && slices.Contains(known, name) {
			problems = append(problems, fmt.Errorf(
				"the %q setting on line %d of the settings file %q is written more than once, in different capitals: keep only one",
				name, entry.key.Line, settingsFile,
			))
		}
	}

	return problems
}

// reLineEnd matches what the YAML parser counts as the end of a line.
var reLineEnd = regexp.MustCompile(`\r\n|[\r\n\x{85}\x{2028}\x{2029}]`)

// joinedSettings reports the lines that begin with the name of a setting and that YAML reads
// as text of an unquoted value, as with a setting that lost its colon or the space after it.
func joinedSettings(contents *yaml.Node, text []byte, known []string, settingsFile string) []error {
	var problems []error

	lines := reLineEnd.Split(asUTF8(text), -1)
	nodes := writtenNodes(contents)
	named := mappingValueNodes(nodes)

	for i, n := range nodes {
		if n.Kind != yaml.ScalarNode || n.Style&^yaml.TaggedStyle != 0 {
			continue
		}

		first, last := scalarCheckRange(nodes, i, lines, named[n])
		for number := first; number <= last; number++ {
			if err := joinedSettingOnLine(lines[number-1], number, known, settingsFile); err != nil {
				problems = append(problems, err)
			}
		}
	}

	return problems
}

func mappingValueNodes(nodes []*yaml.Node) map[*yaml.Node]bool {
	named := map[*yaml.Node]bool{}
	for _, n := range nodes {
		if n.Kind != yaml.MappingNode {
			continue
		}

		for value := 1; value < len(n.Content); value += 2 {
			named[n.Content[value]] = true
		}
	}

	return named
}

func scalarCheckRange(nodes []*yaml.Node, i int, lines []string, isMappingValue bool) (int, int) {
	n := nodes[i]

	// An item of a list can be the name of a setting, so only the value of a name
	// is checked from the line it begins on
	first := n.Line + 1
	if isMappingValue && startsLine(lines, n) {
		first = n.Line
	}

	// An unquoted value can go on until the next thing written in the file
	last := len(lines)
	if i+1 < len(nodes) {
		last = min(last, nodes[i+1].Line)
		if startsLine(lines, nodes[i+1]) {
			last--
		}
	}

	return first, last
}

func joinedSettingOnLine(line string, number int, known []string, settingsFile string) error {
	written := strings.TrimLeftFunc(line, looksBlank)

	name, colon := settingAtStart(written, known)
	if name == "" {
		return nil
	}

	mistake, advice := "without a colon after it", "add the colon"
	if colon {
		mistake, advice = "with no space after its colon", "add the space"
	}

	return fmt.Errorf(
		"line %d of the settings file %q begins with the name of the %q setting, %s, so it is read as text of the value of the setting above it: %s, or put that value in quotes if the line is part of its text",
		number, settingsFile, name, mistake, advice,
	)
}

// asUTF8 returns text converted from UTF-16 when it begins with the byte order mark
// of either order, which is when the YAML parser reads it as such.
func asUTF8(text []byte) string {
	var order binary.ByteOrder

	switch {
	case bytes.HasPrefix(text, []byte{0xFF, 0xFE}):
		order = binary.LittleEndian
	case bytes.HasPrefix(text, []byte{0xFE, 0xFF}):
		order = binary.BigEndian
	default:
		return string(text)
	}

	units := make([]uint16, 0, len(text)/2)
	for i := 2; i+1 < len(text); i += 2 {
		units = append(units, order.Uint16(text[i:]))
	}

	return string(utf16.Decode(units))
}

func writtenNodes(n *yaml.Node) []*yaml.Node {
	if n == nil {
		return nil
	}

	nodes := []*yaml.Node{n}
	for _, child := range n.Content {
		nodes = append(nodes, writtenNodes(child)...)
	}

	return nodes
}

func startsLine(lines []string, n *yaml.Node) bool {
	if n.Line < 1 || n.Line > len(lines) {
		return false
	}

	line := lines[n.Line-1]

	return len(line)-len(strings.TrimLeft(line, " \t")) == n.Column-1
}

func settingAtStart(text string, known []string) (string, bool) {
	colon := false
	if i := strings.IndexFunc(text, func(r rune) bool { return r == '=' || r == ':' || looksBlank(r) }); i >= 0 {
		colon = text[i] == ':'
		text = text[:i]
	}

	name := strings.ReplaceAll(strings.ToLower(text), "_", "-")
	if slices.Contains(known, name) {
		return name, colon
	}

	return "", false
}

// looksBlank reports whether r shows as a space or as nothing at all, as some
// characters in text copied from a web page do.
func looksBlank(r rune) bool {
	const blankBraille = '\u2800' // Unicode files it under symbols

	return r == blankBraille || unicode.IsSpace(r) || !unicode.IsGraphic(r) ||
		unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

type settingsEntry struct {
	key, value *yaml.Node
}

// topLevelEntries lists the entries at the top level of a settings file,
// including those merged into it with "<<".
func topLevelEntries(n *yaml.Node) []settingsEntry {
	if n == nil {
		return nil
	}

	var entries []settingsEntry

	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range n.Content {
			entries = append(entries, topLevelEntries(child)...)
		}

	case yaml.AliasNode:
		return topLevelEntries(n.Alias)

	case yaml.ScalarNode:
		return nil

	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if key.Kind == yaml.AliasNode {
				key = key.Alias
			}

			if key.ShortTag() == "!!merge" {
				entries = append(entries, topLevelEntries(value)...)
				continue
			}

			entries = append(entries, settingsEntry{key, value})
		}
	}

	return entries
}

func closestSetting(name string, known []string) string {
	// Names are lowercase with dashes, and capitals and underscores are an easy mistake
	name = strings.ReplaceAll(strings.ToLower(name), "_", "-")

	best, bestDistance := "", 0
	for _, candidate := range known {
		d := editDistance(name, candidate)
		if d <= allowedTypos(max(len(name), len(candidate))) && (best == "" || d < bestDistance) {
			best, bestDistance = candidate, d
		}
	}

	return best
}

// allowedTypos returns how many single character edits still make a name of
// this length a likely misspelling, since most short words are close.
func allowedTypos(length int) int {
	switch {
	case length < 5:
		return 0
	case length < 8:
		return 1
	default:
		return 2
	}
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= len(a); i++ {
		cur[0] = i

		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}

			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}

		prev, cur = cur, prev
	}

	return prev[len(b)]
}

type settingValue struct {
	value, source string
	found         bool
}

// lookupSetting resolves an unset flag from deliberate environment variables,
// the settings file, and finally USERNAME; errors never include the value.
func lookupSetting(v *viper.Viper, f *pflag.Flag, contents *yaml.Node, settingsFile string) (settingValue, error) {
	if setting := envSetting(f); setting.found {
		return setting, nil
	}

	setting, err := fileSetting(v, f, contents, settingsFile)
	if err != nil || setting.found || f.Name != usernameSetting {
		return setting, err
	}

	if value, present := os.LookupEnv(ambientUsernameVar); present {
		return settingValue{value, "the environment variable " + ambientUsernameVar, true}, nil
	}

	return settingValue{}, nil
}

func envSetting(f *pflag.Flag) settingValue {
	var blank settingValue
	isLogin := slices.Contains(loginSettings, f.Name)

	for _, name := range settingEnvNames(f) {
		if f.Name == usernameSetting && name == ambientUsernameVar {
			continue
		}

		value, present := os.LookupEnv(name)
		if !present {
			continue
		}

		setting := settingValue{value, "the environment variable " + name, true}
		if value != "" {
			return setting
		}

		if !blank.found && isLogin {
			blank = setting
		}
	}

	return blank
}

func fileSetting(v *viper.Viper, f *pflag.Flag, contents *yaml.Node, settingsFile string) (settingValue, error) {
	source := fmt.Sprintf("the settings file %q", settingsFile)

	// viper says that a name without a value is not set
	if !v.IsSet(f.Name) {
		written := slices.Contains(loginSettings, f.Name) && slices.ContainsFunc(topLevelEntries(contents), func(entry settingsEntry) bool {
			return strings.EqualFold(entry.key.Value, f.Name)
		})

		return settingValue{source: source, found: written}, nil
	}

	switch raw := v.Get(f.Name).(type) {
	case string:
		if f.Value.Type() == "bool" {
			// Viper reads YAML 1.1 booleans such as yes and off as strings.
			// Let the YAML decoder interpret the scalar with a boolean target.
			var node yaml.Node
			node.SetString(raw)
			var enabled bool
			if node.Decode(&enabled) == nil {
				return settingValue{strconv.FormatBool(enabled), source, true}, nil
			}
		}

	case []any:
		if f.Value.Type() != "stringSlice" {
			return settingValue{source: source, found: true}, fmt.Errorf("the %q setting in %s must be a single value, not a list", f.Name, source)
		}

		value, err := fileSliceSetting(f.Name, source, raw)
		return settingValue{value, source, true}, err

	case map[string]any:
		return settingValue{source: source, found: true}, fmt.Errorf("the %q setting in %s must be a single value, not a mapping", f.Name, source)
	}

	value := v.GetString(f.Name)

	return settingValue{value, source, value != "" || slices.Contains(loginSettings, f.Name)}, nil
}

func fileSliceSetting(name, source string, raw []any) (string, error) {
	// Hand the items over in the comma separated form the flag reads
	items := make([]string, 0, len(raw))
	for _, item := range raw {
		switch item.(type) {
		case []any, map[string]any:
			return "", fmt.Errorf("the %q setting in %s must be a list of single values", name, source)
		}

		text := fmt.Sprint(item)
		if item == nil || strings.TrimSpace(text) == "" {
			return "", fmt.Errorf("the %q setting in %s has an empty item", name, source)
		}

		items = append(items, text)
	}

	var csvLine strings.Builder

	w := csv.NewWriter(&csvLine)
	_ = w.Write(items) // a strings.Builder never fails
	w.Flush()

	return strings.TrimSuffix(csvLine.String(), "\n"), nil
}

func applySetting(flags *pflag.FlagSet, f *pflag.Flag, value string) error {
	if f.Name == pathSetting && !isDirectory(value) {
		if problem, refused := server.OtherRootProblem(value); refused {
			return unusableValue(f, value, problem)
		}
		return unusableValue(f, value, "it is not a directory")
	}

	if err := flags.Set(f.Name, value); err != nil {
		return unusableValue(f, value, acceptedType(f))
	}

	return nil
}

func acceptedType(f *pflag.Flag) string {
	switch f.Value.Type() {
	case "bool":
		return "must be true or false (1 and 0 also work)"
	case "int":
		return "must be a whole number"
	case "stringSlice":
		return "must be a list separated by commas, where an item with a quote or a comma is inside quotes"
	}

	return ""
}
