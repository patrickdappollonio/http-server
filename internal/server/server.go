package server

import (
	"html/template"
	"io"
	"path"
	"path/filepath"
	"strings"

	"github.com/patrickdappollonio/http-server/internal/redirects"
)

const repositoryURL = "https://github.com/patrickdappollonio/http-server/"

// Server is an HTTP server with optional directory listing enabled. Startup errors
// leave out the value of every setting not tagged sensitive:"false".
type Server struct {
	// Core settings
	Port                 int       `flagName:"port" sensitive:"true" validate:"required,min=1,max=65535"`
	Path                 string    `flagName:"path" sensitive:"false" validate:"required,dir"`
	PathPrefix           string    `flagName:"pathprefix" sensitive:"true" validate:"omitempty,ispathprefix"`
	PageTitle            string    `flagName:"title" sensitive:"true" validate:"omitempty,max=100"`
	BannerMarkdown       string    `flagName:"banner" sensitive:"true" validate:"omitempty,max=1000"`
	LogOutput            io.Writer `validate:"-"`
	DisableDirectoryList bool      `flagName:"disable-directory-listing" sensitive:"true"`

	// Custom NOTFOUND setting
	CustomNotFoundPage       string `flagName:"custom-404" sensitive:"false"`
	CustomNotFoundStatusCode int    `flagName:"custom-404-code" sensitive:"true" validate:"omitempty,httpstatus"`
	notFoundPage             *notFoundPage

	// Basic auth settings
	Username string `flagName:"username" sensitive:"true" validate:"omitempty,excluded_with=JWTSigningKey"`
	Password string `flagName:"password" sensitive:"true" validate:"omitempty,excluded_with=JWTSigningKey"`

	// Boolean specific settings
	CorsEnabled         bool   `flagName:"cors" sensitive:"true"`
	HideLinks           bool   `flagName:"hide-links" sensitive:"true"`
	ETagDisabled        bool   `flagName:"disable-etag" sensitive:"true"`
	ETagMaxSize         string `flagName:"etag-max-size" sensitive:"true"`
	etagMaxSizeBytes    int64
	GzipEnabled         bool   `flagName:"gzip" sensitive:"true"`
	DisableCacheBuster  bool   `flagName:"disable-cache-buster" sensitive:"true"`
	DisableMarkdown     bool   `flagName:"disable-markdown" sensitive:"true"`
	MarkdownBeforeDir   bool   `flagName:"markdown-before-dir" sensitive:"true"`
	MarkdownAllowHTML   bool   `flagName:"markdown-allow-html" sensitive:"true"`
	MarkdownMaxSize     string `flagName:"markdown-max-size" sensitive:"true"`
	markdownMaxBytes    int64
	HideFilesInMarkdown bool `flagName:"hide-files-in-markdown" sensitive:"true"`
	FullMarkdownRender  bool `flagName:"render-all-markdown" sensitive:"true"`

	// Redirection handling
	DisableRedirects bool `flagName:"disable-redirects" sensitive:"true"`
	redirects        *redirects.Engine
	loadedRules      *LoadedFile

	// JWT Specific settings
	JWTSigningKey    string `flagName:"jwt-key" sensitive:"true" validate:"omitempty,excluded_with=Username,excluded_with=Password"`
	ValidateTimedJWT bool   `flagName:"ensure-unexpired-jwt" sensitive:"true"`

	// Custom CSS settings
	CustomCSS string `flagName:"custom-css-file" sensitive:"false" validate:"omitempty,file"`

	// Viper config settings
	ConfigFilePrefix string
	SettingsFile     string
	LoadedSettings   *LoadedFile
	earlierFiles     []*LoadedFile // settings and rules files that were in use before, or that a reload rejected

	// Internal fields
	cacheBuster       string
	templates         *template.Template
	version           string
	forbiddenPrefixes []string
	forbiddenSuffixes []string
	forbiddenMatches  []string

	// Force download settings
	ForceDownloadExtensions []string `flagName:"force-download-extensions" sensitive:"true"`
	SkipForceDownloadFiles  []string
}

// IsBasicAuthEnabled returns true if the server has been configured with
// a username and password
func (s *Server) IsBasicAuthEnabled() bool {
	return s.Username != "" && s.Password != ""
}

// SetVersion sets the server version
func (s *Server) SetVersion(version string) {
	s.version = version
}

// cssURLEscaper encodes the characters that end the path of an address or begin
// an encoded one. The page template encodes the rest.
var cssURLEscaper = strings.NewReplacer("%", "%25", "#", "%23", "?", "%3F")

// getCustomCSSURL returns the address of the custom CSS file, from the place it
// has inside the served folder, or an empty string without one.
func (s *Server) getCustomCSSURL() string {
	if s.CustomCSS == "" {
		return ""
	}

	name, ok := fileInPath(s.Path, s.CustomCSS)
	if !ok {
		return ""
	}

	return cssURLEscaper.Replace(path.Join("/", s.PathPrefix, filepath.ToSlash(name)))
}
