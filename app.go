package main

import (
	"bytes"
	"cmp"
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
	"strings"
	"sync"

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
	// Server and settings holder
	var srv server.Server

	// Define the config prefix for config files
	srv.ConfigFilePrefix = configFilePrefix

	// Create a logger
	logger := log.New(os.Stdout, "", log.LstdFlags)

	// Configure max processes
	undoFn, err := maxprocs.Set()
	if err != nil {
		logger.Printf("Unable to set max procs: %s -- will continue without setting them", err)
		undoFn()
	}

	// Create the root command
	rootCmd := &cobra.Command{
		Use:           "http-server",
		Short:         "A simple HTTP server and a directory listing tool.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,

		// Accept only flags, each with a value of its own
		Args: func(cmd *cobra.Command, words []string) error {
			if err := errors.Join(swallowedFlags(cmd.Flags(), os.Args[1:])...); err != nil {
				return err
			}

			if len(words) > 0 {
				return errStrayWord
			}

			return nil
		},

		// Bind viper settings against the root command
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return bindCobraAndViper(cmd, &srv)
		},

		// Execute the server
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Set the message output to the appropriate writer
			srv.LogOutput = cmd.OutOrStdout()
			srv.SetVersion(version)

			// Ahead of the validation, which prints a path that is not a directory
			if err := pathMistake(cmd.Flags(), srv.Path); err != nil {
				return err
			}

			// Validate fields to make sure they're correct
			if err := srv.Validate(); err != nil {
				return fmt.Errorf("unable to validate configuration: %w", err)
			}

			// Add custom CSS file to skip force download list if specified
			if srv.CustomCSS != "" {
				stylesheet, err := filepath.Abs(srv.CustomCSS)
				if err != nil {
					return fmt.Errorf("unable to find custom CSS file %q: %w", srv.CustomCSS, err)
				}
				srv.SkipForceDownloadFiles = append(srv.SkipForceDownloadFiles, stylesheet)
			}

			// Load redirections file if enabled
			if err := srv.LoadRedirectionsIfEnabled(); err != nil {
				return fmt.Errorf("unable to load redirections file: %w", err)
			}

			// Print some sane defaults and some information about the request
			srv.PrintStartup()

			// Run the server
			return srv.ListenAndServe()
		},
	}

	// Prepend dates to everything the command and the server print
	rootCmd.SetOut(&lineLogger{logger: logger})

	// Configure a custom help command to avoid writing to the customized writer
	originalHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		cmd.SetOut(os.Stdout)
		originalHelp(cmd, args)
	})

	// Configure a custom usage command to avoid writing to the customized writer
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
	flags.StringVar(&srv.JWTSigningKey, "jwt-key", "", "signing key for JWT authentication")
	flags.BoolVar(&srv.ValidateTimedJWT, "ensure-unexpired-jwt", false, "enable time validation for JWT claims \"exp\" and \"nbf\"")
	flags.StringVar(&srv.BannerMarkdown, "banner", "", "markdown text to be rendered at the top of the directory listing page")
	flags.BoolVar(&srv.ETagDisabled, "disable-etag", false, "disable etag header generation")
	flags.StringVar(&srv.ETagMaxSize, "etag-max-size", "5M", "maximum size for etag header generation, where bigger size = more memory usage")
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

	//nolint:wrapcheck // no need to wrap this error
	return rootCmd.Execute()
}

// errStrayWord leaves the word out: it can be a setting written without its
// dashes, with a password after it.
var errStrayWord = errors.New("the command line has a word that is not a flag, not shown because it may hold a secret: " +
	"the folder to serve is set with \"--path\"; a flag starts with two plain dashes, not a long dash; " +
	"its value follows a space or comes right after an equals sign, and a true or false flag only takes a value " +
	"with an equals sign, as in \"--gzip=false\"; \"--help\" lists every flag")

// lineLogger sends each line written to it, of any length, to a logger.
// A finished line has reached the logger's output when Write returns.
type lineLogger struct {
	logger *log.Logger

	mu      sync.Mutex
	pending []byte // start of a line whose end is not written yet
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.pending = append(l.pending, p...)

	for {
		line, rest, found := bytes.Cut(l.pending, []byte("\n"))
		if !found {
			return len(p), nil
		}

		l.logger.Println(string(bytes.TrimSuffix(line, []byte("\r"))))
		l.pending = rest
	}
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

// readSettingsFile loads the settings file from the working directory
// into v and returns its absolute path and its contents, or an empty path if
// there is no settings file. A file that exists but cannot be used is an
// error, and the error never quotes the file's contents.
func readSettingsFile(v *viper.Viper) (string, *yaml.Node, error) {
	// Same names, in the same order, viper itself would try
	names := make([]string, 0, len(viper.SupportedExts)+1)
	for _, ext := range viper.SupportedExts {
		names = append(names, configFilePrefix+"."+ext)
	}
	names = append(names, configFilePrefix)

	for _, name := range names {
		// Lstat doesn't follow links, so only a name that isn't there is skipped
		if _, err := os.Lstat(name); errors.Is(err, fs.ErrNotExist) {
			continue
		}

		path, err := filepath.Abs(name)
		if err != nil {
			path = name
		}

		info, err := os.Stat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, fmt.Errorf("settings file %q is a link to a file that does not exist", path)
		}

		if err != nil {
			return "", nil, fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
		}

		// Reading a pipe or a device would wait for data that may never come
		if !info.Mode().IsRegular() {
			return "", nil, fmt.Errorf("settings file %q is not a regular file", path)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return "", nil, fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
		}

		var contents, next yaml.Node

		documents := yaml.NewDecoder(bytes.NewReader(data))

		err = documents.Decode(&contents)
		if err == nil {
			err = v.ReadConfig(bytes.NewReader(data))
		}

		// An empty file has no document to read
		if err != nil && !errors.Is(err, io.EOF) {
			return "", nil, invalidYAML(path, err)
		}

		// Only the first document is loaded, and the rest would be ignored
		switch err := documents.Decode(&next); {
		case err == nil:
			return "", nil, fmt.Errorf("settings file %q has more than one YAML document: write all the settings in one, without \"---\" between them", path)
		case !errors.Is(err, io.EOF):
			return "", nil, invalidYAML(path, err)
		}

		return path, &contents, nil
	}

	return "", nil, nil
}

// invalidYAML describes a parse error of the settings file by its line alone.
func invalidYAML(path string, err error) error {
	if m := reYAMLLine.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("unable to parse settings file %q: invalid YAML at line %s", path, m[1])
	}

	return fmt.Errorf("unable to parse settings file %q: invalid YAML", path)
}

// withoutPath drops the operation and path a file system error carries,
// since callers name the file themselves.
func withoutPath(err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}

	return err
}

// binds the cobra command flags against the viper configuration
func bindCobraAndViper(rootCommand *cobra.Command, srv *server.Server) error {
	v := viper.New()

	// Settings files are always parsed as YAML, whatever their extension
	v.SetConfigType("yaml")

	settingsFile, contents, err := readSettingsFile(v)
	if err != nil {
		return err
	}

	srv.SettingsFile = settingsFile

	flags := rootCommand.Flags()

	known := knownSettings(flags)
	problems := append(unknownSettings(contents, known, settingsFile), repeatedSettings(contents, known, settingsFile)...)

	flags.VisitAll(func(f *pflag.Flag) {
		// Skip those flags that don't need to be bound
		if _, ok := ignoredFlags[f.Name]; ok {
			return
		}

		// Flags given in the command line take precedence over everything else
		if f.Changed {
			return
		}

		if f.Name == usernameSetting && !usernameVariableSet(f) {
			// The system can set USERNAME, so it doesn't make up for a mistake in the file
			if _, _, _, err := fileSetting(v, f, settingsFile); err != nil {
				problems = append(problems, err)
				return
			}

			if ambientUsername(v, flags, settingsFile) {
				return
			}
		}

		value, source, found, err := lookupSetting(v, f, settingsFile)
		if err != nil {
			problems = append(problems, err)
			return
		}

		if !found {
			return
		}

		if err := applySetting(flags, f, value); err != nil {
			problems = append(problems, fmt.Errorf("invalid value %q for the %q setting, read from %s: %w", value, f.Name, source, err))
		}
	})

	flags.VisitAll(func(f *pflag.Flag) {
		list, ok := f.Value.(pflag.SliceValue)
		if !ok {
			return
		}

		if slices.ContainsFunc(list.GetSlice(), func(item string) bool { return strings.TrimSpace(item) == "" }) {
			problems = append(problems, fmt.Errorf("the %q setting has an empty item", f.Name))
		}
	})

	return errors.Join(problems...)
}

// knownSettings returns the names of the flags that are settings.
func knownSettings(flags *pflag.FlagSet) []string {
	var known []string
	flags.VisitAll(func(f *pflag.Flag) {
		if _, ok := ignoredFlags[f.Name]; !ok {
			known = append(known, f.Name)
		}
	})

	return known
}

// swallowedFlags reports each flag in args that is followed by another flag
// of this program where its value goes, as an empty shell variable leaves it.
func swallowedFlags(flags *pflag.FlagSet, args []string) []error {
	var problems []error

	for i := 0; i+1 < len(args) && args[i] != "--"; i++ {
		f := valueFlag(flags, args[i])
		if f == nil {
			continue
		}

		// The next argument is the value, whatever it looks like
		i++

		next := flagWritten(flags, args[i])
		if _, ok := f.Value.(pflag.SliceValue); ok {
			for item := range strings.SplitSeq(args[i], ",") {
				next = cmp.Or(next, flagWritten(flags, item))
			}
		}

		if next != "" {
			problems = append(problems, fmt.Errorf(
				"the %q flag is followed by what reads as the %q flag, not by a value: a value that starts with a dash is joined to its flag with an equals sign",
				"--"+f.Name, next,
			))
		}
	}

	return problems
}

// valueFlag returns the flag that arg names when the value of that flag is
// the argument after it, or nil.
func valueFlag(flags *pflag.FlagSet, arg string) *pflag.Flag {
	var f *pflag.Flag

	switch {
	case strings.HasPrefix(arg, "--"):
		f = flags.Lookup(arg[2:])
	case len(arg) == 2 && arg[0] == '-':
		f = flags.ShorthandLookup(arg[1:])
	}

	// A true or false flag stands on its own
	if f == nil || f.NoOptDefVal != "" {
		return nil
	}

	return f
}

// flagWritten returns the flag of this program that text reads as, written as
// "--name" or "-n", or an empty string. A misspelled or one-dash name counts.
func flagWritten(flags *pflag.FlagSet, text string) string {
	if !strings.HasPrefix(text, "-") {
		return ""
	}

	var names []string
	flags.VisitAll(func(f *pflag.Flag) {
		names = append(names, f.Name)
	})

	name, _, _ := strings.Cut(strings.TrimLeft(text, "-"), "=")
	if guess := closestSetting(name, names); guess != "" {
		return "--" + guess
	}

	if len(text) < 2 || text[1] == '-' {
		return ""
	}

	if f := flags.ShorthandLookup(text[1:2]); f != nil {
		return "-" + f.Shorthand
	}

	return ""
}

// flagError rewrites an error from parsing the command line so that it never
// includes a value, since a mistyped flag can carry a password or a key.
func flagError(known []string, err error) error {
	if missing, ok := errors.AsType[*pflag.ValueRequiredError](err); ok {
		return missing
	}

	if invalid, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
		f := invalid.GetFlag()
		msg := fmt.Sprintf("invalid value for the %q flag", "--"+f.Name)

		switch f.Value.Type() {
		case "bool":
			msg += ": must be true or false"
		case "int":
			msg += ": must be a whole number"
		}

		// With one dash, -password is the -p flag with the value "assword"
		if guess := intendedSetting(f.Shorthand+invalid.GetValue(), known); f.Shorthand != "" && guess != "" {
			msg += fmt.Sprintf("; if you meant %q, write it with two dashes", "--"+guess)
		}

		return errors.New(msg)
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

// unknownFlagError describes a flag written with two dashes that does not exist.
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

// secretSettings are the settings whose value is never printed.
var secretSettings = []string{usernameSetting, passwordSetting, "jwt-key"}

// reSettingName matches text that looks like the name of a setting.
var reSettingName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// printableName reports whether an unknown name can be printed. A mistyped
// separator leaves the value in the name, as in "password:secret" or
// "passwordsecret".
func printableName(name string, known []string) bool {
	if !reSettingName.MatchString(name) {
		return false
	}

	// Digits mostly come from a value, unless the name is close to a setting that has them
	const digits = "0123456789"
	if strings.ContainsAny(name, digits) && !strings.ContainsAny(closestSetting(name, known), digits) {
		return false
	}

	likelySecret := closestSetting(name, secretSettings) != ""
	for i := range name {
		start := name[:i]
		guess := closestSetting(start, secretSettings)

		if guess != "" && (!likelySecret || len(start) >= len(guess)) {
			return false
		}
	}

	return true
}

// settingSeparators are the characters written between a setting and its value.
const settingSeparators = "=: "

// intendedSetting returns the known setting that text most likely starts
// with, leaving out a value written after it, or an empty string.
func intendedSetting(text string, known []string) string {
	if i := strings.IndexAny(text, settingSeparators); i >= 0 {
		text = text[:i]
	}

	return closestSetting(text, known)
}

// pathMistake describes a path that is not a directory and reads as a setting,
// or returns nil. It leaves the path out: a secret can follow the setting's name.
func pathMistake(flags *pflag.FlagSet, path string) error {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil
	}

	known := knownSettings(flags)

	// With one dash, -disable-etag is the -d flag with the value "isable-etag"
	short := flags.Lookup("path").Shorthand
	if guess := intendedSetting(short+path, known); guess != "" && slices.Contains(os.Args[1:], "-"+short+path) {
		return fmt.Errorf("the path given to the %q flag is not a directory; if you meant %q, write it with two dashes", "-"+short, "--"+guess)
	}

	if guess := intendedSetting(path, known); guess != "" && strings.ContainsAny(path, settingSeparators) {
		return fmt.Errorf("the path to serve is not a directory, and is not shown because it reads as the %q setting with a value: a setting is written as a flag, as in %q", guess, "--"+guess)
	}

	return nil
}

// settingEnvNames lists the environment variables a flag can be set from,
// in order of preference.
func settingEnvNames(f *pflag.Flag) []string {
	// Generate a new name without dashes, replaced to underscores
	newName := strings.ReplaceAll(f.Name, "-", "_")

	var names []string

	// The short name, unless it can be ambiguous
	if _, found := skipShortVersionFlag[f.Name]; !found {
		names = append(names, strings.ToUpper(newName))
	}

	// The name including the prefix
	names = append(names, strings.ToUpper(envVarPrefix+newName))

	// Aliases kept for backwards compatibility
	for _, alias := range bindingAliases[f.Name] {
		names = append(names, strings.ToUpper(alias))
	}

	return names
}

const (
	usernameSetting = "username"
	passwordSetting = "password"

	// ambientUsernameVar is set to the name of the logged in user by Windows
	// and some Linux desktops, and also happens to be the environment
	// variable of the username setting.
	ambientUsernameVar = "USERNAME"
)

// usernameVariableSet reports whether a variable other than USERNAME sets
// the username, which only an operator does.
func usernameVariableSet(username *pflag.Flag) bool {
	return slices.ContainsFunc(settingEnvNames(username), func(name string) bool {
		return name != ambientUsernameVar && os.Getenv(name) != ""
	})
}

// ambientUsername reports whether the username would only come from the
// USERNAME environment variable and no password goes with it. That is
// the system's own variable and not a login the operator asked for, so
// it is ignored. Every other way of setting a username is deliberate.
func ambientUsername(v *viper.Viper, flags *pflag.FlagSet, settingsFile string) bool {
	if os.Getenv(ambientUsernameVar) == "" || usernameVariableSet(flags.Lookup(usernameSetting)) {
		return false
	}

	if v.IsSet(usernameSetting) && v.GetString(usernameSetting) != "" {
		return false
	}

	password := flags.Lookup(passwordSetting)
	if password.Changed {
		return password.Value.String() == ""
	}

	value, _, _, _ := lookupSetting(v, password, settingsFile)

	return value == ""
}

// unknownSettings reports the settings in the settings file that do not
// match any flag, suggesting the closest flag when there is an obvious one.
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

// settingsEntry is a name in the settings file and what was written for it.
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

// closestSetting returns the known setting that name is most likely a
// misspelling of, or an empty string if none is close enough.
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

// editDistance returns the number of single character edits that turn a into b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}

	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i

		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}

			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}

		prev = cur
	}

	return prev[len(b)]
}

// lookupSetting finds the value of a flag that was not given in the command
// line, from the environment first and the settings file after. The source
// describes where the value was read from, for error messages. Empty
// environment variables count as not set. The error never includes the
// value, since the setting can be a secret.
func lookupSetting(v *viper.Viper, f *pflag.Flag, settingsFile string) (value, source string, found bool, err error) {
	for _, name := range settingEnvNames(f) {
		if value := os.Getenv(name); value != "" {
			return value, "the environment variable " + name, true, nil
		}
	}

	return fileSetting(v, f, settingsFile)
}

// fileSetting finds the value of a flag in the settings file, and returns the
// same as lookupSetting.
func fileSetting(v *viper.Viper, f *pflag.Flag, settingsFile string) (value, source string, found bool, err error) {
	if !v.IsSet(f.Name) {
		return "", "", false, nil
	}

	source = fmt.Sprintf("the settings file %q", settingsFile)

	switch raw := v.Get(f.Name).(type) {
	case []any:
		if f.Value.Type() != "stringSlice" {
			return "", source, true, fmt.Errorf("the %q setting in %s must be a single value, not a list", f.Name, source)
		}

		// Hand the items over in the comma separated form the flag reads
		items := make([]string, 0, len(raw))
		for _, item := range raw {
			switch item.(type) {
			case []any, map[string]any:
				return "", source, true, fmt.Errorf("the %q setting in %s must be a list of single values", f.Name, source)
			}

			text := fmt.Sprint(item)
			if item == nil || strings.TrimSpace(text) == "" {
				return "", source, true, fmt.Errorf("the %q setting in %s has an empty item", f.Name, source)
			}

			items = append(items, text)
		}

		var csvLine strings.Builder

		w := csv.NewWriter(&csvLine)
		_ = w.Write(items) // a strings.Builder never fails
		w.Flush()

		return strings.TrimSuffix(csvLine.String(), "\n"), source, true, nil

	case map[string]any:
		return "", source, true, fmt.Errorf("the %q setting in %s must be a single value, not a mapping", f.Name, source)
	}

	return v.GetString(f.Name), source, true, nil
}

// applySetting sets a flag from a value read from the environment or the
// settings file.
func applySetting(flags *pflag.FlagSet, f *pflag.Flag, value string) error {
	switch f.Value.Type() {
	case "bool":
		// Accept the words that settings files and environments commonly
		// use besides what strconv understands
		switch strings.ToLower(value) {
		case "yes", "on":
			value = "true"
		case "no", "off":
			value = "false"
		}

		if err := flags.Set(f.Name, value); err != nil {
			return errors.New("must be true or false (yes, no, on and off also work)")
		}

		return nil

	case "int":
		if err := flags.Set(f.Name, value); err != nil {
			return errors.New("must be a whole number")
		}

		return nil
	}

	//nolint:wrapcheck // the flag set already names the flag
	return flags.Set(f.Name, value)
}
