package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/patrickdappollonio/http-server/internal/server"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"go.uber.org/automaxprocs/maxprocs"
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

	// Create a piped reader/writer for logging
	// then intercept logging statements as they
	// come to prepend dates
	pr, pw := io.Pipe()
	go sendPipeToLogger(logger, pr)

	// Create the root command
	rootCmd := &cobra.Command{
		Use:           "http-server",
		Short:         "A simple HTTP server and a directory listing tool.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,

		// Bind viper settings against the root command
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			return bindCobraAndViper(cmd, &srv)
		},

		// Execute the server
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Set the message output to the appropriate writer
			srv.LogOutput = cmd.OutOrStdout()
			srv.SetVersion(version)

			// Validate fields to make sure they're correct
			if err := srv.Validate(); err != nil {
				return fmt.Errorf("unable to validate configuration: %w", err)
			}

			// Add custom CSS file to skip force download list if specified
			if srv.CustomCSS != "" {
				srv.SkipForceDownloadFiles = append(srv.SkipForceDownloadFiles, srv.CustomCSS)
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

	// Customize writer inside the command
	rootCmd.SetOut(pw)

	// Configure a custom help command to avoid writing to the customized pipe
	originalHelp := rootCmd.HelpFunc()
	rootCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		cmd.SetOut(os.Stdout)
		originalHelp(cmd, args)
	})

	// Configure a custom usage command to avoid writing to the customized pipe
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

	//nolint:wrapcheck // no need to wrap this error
	return rootCmd.Execute()
}

// sendPipeToLogger reads from the pipe and sends the output to the logger
func sendPipeToLogger(logger *log.Logger, pipe io.Reader) {
	// Scan the log messages per line
	scanner := bufio.NewScanner(pipe)

	// Print every new line to the logger
	for scanner.Scan() {
		logger.Println(scanner.Text())
	}

	// Err renders the first non-EOF error found
	if err := scanner.Err(); err != nil {
		logger.Println("Error writing pipe:", err)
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
// into v and returns its absolute path, or an empty path if there is no
// settings file. A file that exists but cannot be used is an error, and
// the error never quotes the file's contents.
func readSettingsFile(v *viper.Viper) (string, error) {
	// Same names, in the same order, viper itself would try
	names := make([]string, 0, len(viper.SupportedExts)+1)
	for _, ext := range viper.SupportedExts {
		names = append(names, configFilePrefix+"."+ext)
	}
	names = append(names, configFilePrefix)

	for _, name := range names {
		info, err := os.Stat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}

		path, absErr := filepath.Abs(name)
		if absErr != nil {
			path = name
		}

		if err != nil {
			return "", fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
		}

		// Reading a pipe or a device would wait for data that may never come
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("settings file %q is not a regular file", path)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("unable to read settings file %q: %w", path, withoutPath(err))
		}

		if err := v.ReadConfig(bytes.NewReader(data)); err != nil {
			if m := reYAMLLine.FindStringSubmatch(err.Error()); m != nil {
				return "", fmt.Errorf("unable to parse settings file %q: invalid YAML at line %s", path, m[1])
			}

			return "", fmt.Errorf("unable to parse settings file %q: invalid YAML", path)
		}

		return path, nil
	}

	return "", nil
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

	settingsFile, err := readSettingsFile(v)
	if err != nil {
		return err
	}

	srv.SettingsFile = settingsFile

	var problems []error

	flags := rootCommand.Flags()
	flags.VisitAll(func(f *pflag.Flag) {
		// Skip those flags that don't need to be bound, and those given
		// in the command line, which take precedence over everything else
		if _, ok := ignoredFlags[f.Name]; ok || f.Changed {
			return
		}

		value, source, found := lookupSetting(v, f, settingsFile)
		if !found {
			return
		}

		if err := applySetting(flags, f, value); err != nil {
			problems = append(problems, fmt.Errorf("invalid value %q for the %q setting, read from %s: %w", value, f.Name, source, err))
		}
	})

	return errors.Join(problems...)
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

// lookupSetting finds the value of a flag that was not given in the command
// line, from the environment first and the settings file after. The source
// describes where the value was read from, for error messages. Empty
// environment variables count as not set.
func lookupSetting(v *viper.Viper, f *pflag.Flag, settingsFile string) (value, source string, found bool) {
	for _, name := range settingEnvNames(f) {
		if value := os.Getenv(name); value != "" {
			return value, "the environment variable " + name, true
		}
	}

	if v.IsSet(f.Name) {
		return v.GetString(f.Name), fmt.Sprintf("the settings file %q", settingsFile), true
	}

	return "", "", false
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
