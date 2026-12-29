package server

import (
	"bytes"
	"cmp"
	"crypto/sha1"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/patrickdappollonio/http-server/internal/ctype"
	"github.com/patrickdappollonio/http-server/internal/fileutil"
	"github.com/patrickdappollonio/http-server/internal/mdrendering"
	"github.com/patrickdappollonio/http-server/internal/middlewares"
	"github.com/patrickdappollonio/http-server/internal/renderer"
	isort "github.com/patrickdappollonio/http-server/internal/sort"
	"github.com/saintfish/chardet"
)

const (
	logFormat   = `{http_method} "{url}" -- {proto} {status_code} {status_text} (served in {duration}; {bytes_written} bytes)`
	specialPath = "_"
)

// showOrRender is the main handler for the server. It will either render the
// content requested or show a directory listing.
func (s *Server) showOrRender(w http.ResponseWriter, r *http.Request) {
	name, ok := localName(strings.TrimPrefix(r.URL.Path, s.PathPrefix))
	if !ok {
		s.serveNotFound(w, r)
		return
	}

	// Generate an absolute path off a relative one
	served, err := filepath.Abs(s.Path)
	if err != nil {
		fmt.Fprintln(s.LogOutput, "error generating absolute path:", err)
		httpErrorf(http.StatusInternalServerError, w, "internal error generating full paths -- see application logs for details")
		return
	}
	currentPath := filepath.Join(served, name)

	// Stat the current path
	info, err := s.statPublic(name)
	if err != nil {
		// If the path doesn't exist or isn't public, return the 404 error but also
		// print in the log of the app the full path to the given location
		if isMissing(err) {
			s.warnNotFound(r, currentPath, err)
			s.serveNotFound(w, r)
			return
		}

		// If it's any other kind of error, return the 500 error and log the actual error
		// to the app log
		s.printRequestWarningf(r, "unable to stat directory %q: %s", currentPath, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to stat directory -- see application logs for more information")
		return
	}

	// Check if the current path is a directory
	if info.IsDir() {
		// Check if the path doesn't ends in a slash, and redirect accordingly
		if !strings.HasSuffix(r.URL.Path, "/") {
			target := middlewares.KeepOnSite(r.URL.Path + "/")
			http.Redirect(w, r, target, http.StatusMovedPermanently) //nolint:gosec // target is the request path kept on this site, so it is always same-origin
			return
		}

		s.walk(name, currentPath, w, r)
		return
	}

	f, err := s.openPublic(name)
	if err != nil {
		s.serveOpenError(err, currentPath, w, r)
		return
	}
	defer f.Close()

	// Render markdown files named like an index, or all of them if enabled
	ext := strings.ToLower(filepath.Ext(currentPath))
	isMarkdown := ext == ".md" || ext == ".markdown"
	isIndex := slices.Contains(allowedIndexFiles, filepath.Base(currentPath))
	if !s.DisableMarkdown && isMarkdown && (s.FullMarkdownRender || isIndex) {
		s.serveMarkdown(f, currentPath, w, r)
		return
	}

	s.serveFile(f, currentPath, w, r)
}

// serveNotFound answers with the custom "not found" page loaded at startup or reload, if any.
func (s *Server) serveNotFound(w http.ResponseWriter, r *http.Request) {
	if s.notFoundPage == nil {
		httpErrorf(http.StatusNotFound, w, "404 not found")
		return
	}

	page := s.notFoundPage
	statusCode := cmp.Or(s.CustomNotFoundStatusCode, http.StatusNotFound)

	if fileutil.ShouldForceDownload(s.CustomNotFoundPage, s.ForceDownloadExtensions, s.SkipForceDownloadFiles) {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(s.CustomNotFoundPage)))
	}
	if page.etag != "" {
		w.Header().Set("ETag", page.etag)
	}
	w.Header().Set("Content-Type", page.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(page.body)))
	w.Header().Set("Last-Modified", page.modTime.UTC().Format(http.TimeFormat))
	w.WriteHeader(statusCode)

	if r.Method != http.MethodHead {
		_, _ = w.Write(page.body)
	}
}

// printRequestWarningf prints a warning about r, with the tokens of r hidden in
// args the way the request line hides them.
func (s *Server) printRequestWarningf(r *http.Request, format string, args ...any) {
	tokens := middlewares.RequestTokens(r).AlsoFrom(r.URL.Path)
	for i, arg := range args {
		switch arg := arg.(type) {
		case string:
			args[i] = tokens.HideInPath(arg)
		case error:
			args[i] = tokens.HideInPath(arg.Error())
		}
	}

	s.printWarningf(format, args...)
}

// isMissing returns true for errors that visitors see as "not found".
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, errImpossible) || errors.Is(err, errNotPublic)
}

// isUnlisted returns true for errors of what listings leave out by design,
// unlike a failure to look it up.
func isUnlisted(err error) bool {
	return slices.ContainsFunc([]error{fs.ErrNotExist, errImpossible, errOutside, errPrivate, errIrregular, errLoop}, func(target error) bool {
		return errors.Is(err, target)
	})
}

// warnNotFound logs why visitors see location as "not found".
func (s *Server) warnNotFound(r *http.Request, location string, err error) {
	if errors.Is(err, errNotPublic) {
		s.printRequestWarningf(r, "refused to serve %q: %s", location, err)
		return
	}

	s.printRequestWarningf(r, "attempted to access non-existent path: %s", location)
}

// serveOpenError answers a request for a file that could not be opened.
func (s *Server) serveOpenError(err error, location string, w http.ResponseWriter, r *http.Request) {
	if isMissing(err) {
		s.warnNotFound(r, location, err)
		s.serveNotFound(w, r)
		return
	}

	s.printRequestWarningf(r, "unable to open %q: %s", location, err)
	httpErrorf(http.StatusInternalServerError, w, "unable to open file -- see application logs for more information")
}

// serveReadError answers a request for a file that opened but can't be read.
func (s *Server) serveReadError(err error, location string, w http.ResponseWriter, r *http.Request) {
	s.printRequestWarningf(r, "unable to read %q: %s", location, err)
	http.Error(w, "unable to read file -- see application logs for more information", http.StatusInternalServerError)
}

func (s *Server) serveMarkdown(f *os.File, requestedPath string, w http.ResponseWriter, r *http.Request) {
	page, release, err := s.renderMarkdownFile(f, requestedPath)
	defer release()
	if errors.Is(err, errServerBusy) || errors.Is(err, mdrendering.ErrOverTime) {
		w.Header().Set("Cache-Control", "no-store") // a later visit can get the page
	}
	if errors.Is(err, mdrendering.ErrOverLimit) || errors.Is(err, errServerBusy) {
		s.printRequestWarningf(r, "sent the text of a markdown file instead of a page: %s", err)
		s.serveMarkdownText(f, requestedPath, w, r)
		return
	}
	if err != nil {
		s.printRequestWarningf(r, "unable to generate markdown: %s", err)
		httpErrorf(http.StatusInternalServerError, w, "unable to generate markdown for current directory -- see application logs for more information")
		return
	}

	// Define the parent directory
	parent := getParentURL(s.PathPrefix, r.URL.Path)

	// Render the directory listing
	content := map[string]any{
		"DirectoryRootPath":      s.PathPrefix,
		"PageTitle":              s.PageTitle,
		"CurrentPath":            r.URL.Path,
		"CacheBuster":            s.cacheBuster,
		"RequestedPath":          requestedPath,
		"IsRoot":                 s.PathPrefix == r.URL.Path,
		"UpDirectory":            parent,
		"Files":                  nil,
		"ShouldRenderFiles":      false, // we don't want file rendering for non index pages
		"IsSingleMarkdownRender": true,  // we want to differentiate single markdown render pages
		"HideLinks":              s.HideLinks,
		"MarkdownBeforeDir":      s.MarkdownBeforeDir,
		"CustomCSS":              s.getCustomCSSURL(),
	}

	s.servePage(content, page, w, r)
}

// servePage answers with content, the values of the template, and page as its
// Markdown.
func (s *Server) servePage(content map[string]any, page []byte, w http.ResponseWriter, r *http.Request) {
	write := func(w io.Writer) error {
		if len(page) > 0 {
			content["WriteMarkdown"] = func() (string, error) {
				_, err := w.Write(page)
				return "", err //nolint:wrapcheck // a writer passes errors on as they are
			}
		}
		return s.templates.ExecuteTemplate(w, "app.tmpl", content) //nolint:wrapcheck // logged as it is
	}

	if len(page) > ordinaryPage {
		// The Etag middleware would hold a copy of the page for every visitor
		w.Header()["Etag"] = nil

		if s.hasETag(0, int64(len(page))) {
			sum := &sizedHash{Hash: sha1.New()}
			if err := write(sum); err == nil && s.hasETag(0, sum.size) {
				etag := middlewares.FormatEtag(sum.Sum(nil))
				w.Header().Set("ETag", etag)
				if middlewares.MatchesEtag(r.Header.Get("If-None-Match"), etag) {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}

	tw := trackingWriter{w: w}
	if err := write(&tw); err != nil {
		s.printRequestWarningf(r, "unable to render directory listing: %s", err)
		if !tw.started {
			httpErrorf(http.StatusInternalServerError, w, "unable to render directory listing -- see application logs for more information")
		}
	}
}

type trackingWriter struct {
	w       io.Writer
	started bool
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		t.started = true
	}
	return t.w.Write(p) //nolint:wrapcheck // a writer passes errors on as they are
}

func (t *trackingWriter) WriteString(s string) (int, error) {
	if len(s) > 0 {
		t.started = true
	}
	return io.WriteString(t.w, s) //nolint:wrapcheck // a writer passes errors on as they are
}

// sizedHash is a hash that counts what is written to it.
type sizedHash struct {
	hash.Hash
	size int64
}

func (h *sizedHash) Write(p []byte) (int, error) {
	h.size += int64(len(p))
	return h.Hash.Write(p) //nolint:wrapcheck // a hash returns no error
}

// serveMarkdownText serves a markdown file, already read in part, as it is.
func (s *Server) serveMarkdownText(f *os.File, location string, w http.ResponseWriter, r *http.Request) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		s.serveReadError(err, location, w, r)
		return
	}

	s.serveFile(f, location, w, r)
}

// FileInfo represents a file's metadata for JSON output
type FileInfo struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	IsDirectory bool   `json:"is_directory"`
	ModTime     string `json:"mod_time"`
	Path        string `json:"path"`
}

// serveIndex answers with the index file that name leads to, or with why it
// can't be opened. It returns false, without answering, if there is no file.
func (s *Server) serveIndex(name, indexPath string, w http.ResponseWriter, r *http.Request) bool {
	f, err := s.openPublic(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		s.serveOpenError(err, indexPath, w, r)
		return true
	}
	defer f.Close()

	s.serveFile(f, indexPath, w, r)
	return true
}

func (s *Server) walk(name, requestedPath string, w http.ResponseWriter, r *http.Request) {
	// Append index.html or index.htm to the path and see if the index
	// file exists, if so, return it instead
	for _, index := range []string{"index.html", "index.htm"} {
		if s.serveIndex(filepath.Join(name, index), filepath.Join(requestedPath, index), w, r) {
			return
		}
	}

	// Check if directory listing is disabled, if so,
	// return here with a 404 error
	if s.DisableDirectoryList {
		httpErrorf(http.StatusNotFound, w, "404 not found")
		return
	}

	// Open the directory path and read all files
	dir, err := s.openPublicFolder(name)
	if err != nil {
		// If the directory doesn't exist or isn't public, render an appropriate message
		if isMissing(err) {
			s.warnNotFound(r, requestedPath, err)
			httpErrorf(http.StatusNotFound, w, "404 not found")
			return
		}

		// Otherwise handle it generically speaking
		s.printRequestWarningf(r, "unable to open directory %q: %s", requestedPath, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to open directory -- see application logs for more information")
		return
	}

	defer dir.Close()

	// Read all files in the directory
	list, err := fs.ReadDir(dir.FS(), ".")
	// Handle error on readdir call
	if err != nil {
		s.printRequestWarningf(r, "unable to read directory %q: %s", requestedPath, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to read directory -- see application logs for more information")
		return
	}

	// Render the directory listing
	sort.Sort(isort.FoldersFirst(list))

	privateFiles := s.privateFiles()

	// Generate a list of FileInfo objects
	files := make([]os.FileInfo, 0, len(list))
	var (
		failures     int
		firstFailed  string
		firstFailure error
	)
	for _, f := range list {
		fi, err := dir.Lstat(f.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			s.printRequestWarningf(r, "unable to stat file %q: %s", f.Name(), err)
			httpErrorf(http.StatusInternalServerError, w, "unable to stat file %q -- see application logs for more information", f.Name())
			return
		}

		// Check if file starts with config prefix
		if s.isFiltered(fi.Name()) || isAnyOf(fi, privateFiles) {
			continue
		}

		// List anything other than plain files and folders only if visitors
		// can open it, which leaves out links leading outside
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			if _, err := s.statPublic(filepath.Join(name, fi.Name())); err != nil {
				if !isUnlisted(err) {
					if failures == 0 {
						firstFailed, firstFailure = fi.Name(), err
					}
					failures++
				}
				continue
			}
		}

		files = append(files, fi)
	}

	// One warning for all of them: hiding the tokens of the request takes time
	if failures > 0 {
		s.printRequestWarningf(r, "left %q out of the listing: %s; %d more could not be looked up", filepath.Join(requestedPath, firstFailed), firstFailure, failures-1)
	}

	// Handle different output formats
	if outputFormat := r.URL.Query().Get("output"); outputFormat != "" {
		// Get parent directory URL
		parent := getParentURL(s.PathPrefix, r.URL.Path)

		// Create renderer configuration
		config := renderer.Config{
			CurrentPath: r.URL.Path,
			ParentPath:  parent,
			Logger:      s.LogOutput,
		}

		// Render the directory listing
		if err := renderer.Render(outputFormat, config, w, files); err != nil {
			if errors.Is(err, renderer.UnsupportedFormatError{}) {
				s.printRequestWarningf(r, "unsupported output format: %s", err)
				httpErrorf(http.StatusBadRequest, w, "unsupported output format: %q (supported formats: %s)",
					outputFormat, renderer.GetSupportedFormatsString())
				return
			}

			s.printRequestWarningf(r, "error rendering directory listing: %s", err)
			httpErrorf(http.StatusInternalServerError, w, "error rendering directory listing -- see application logs for more information")
			return
		}
		return
	}

	// Find if among the files there's a markdown readme
	page, release, err := s.findAndGenerateMarkdown(name, requestedPath, files)
	defer release()
	if errors.Is(err, errServerBusy) || errors.Is(err, mdrendering.ErrOverTime) {
		w.Header().Set("Cache-Control", "no-store")
	}
	if errors.Is(err, mdrendering.ErrOverLimit) || errors.Is(err, errServerBusy) {
		s.printRequestWarningf(r, "left a markdown file out of a directory listing: %s", err)
		err = nil
	}
	if err != nil {
		s.printRequestWarningf(r, "unable to generate markdown: %s", err)
		httpErrorf(http.StatusInternalServerError, w, "unable to generate markdown for current directory -- see application logs for more information")
		return
	}

	// Define the parent directory
	parent := getParentURL(s.PathPrefix, r.URL.Path)

	// Render the directory listing
	content := map[string]any{
		"DirectoryRootPath": s.PathPrefix,
		"PageTitle":         s.PageTitle,
		"CurrentPath":       r.URL.Path,
		"CacheBuster":       s.cacheBuster,
		"RequestedPath":     requestedPath,
		"IsRoot":            s.PathPrefix == r.URL.Path,
		"UpDirectory":       parent,
		"Files":             files,
		"ShouldRenderFiles": !s.HideFilesInMarkdown,
		"HideLinks":         s.HideLinks,
		"MarkdownBeforeDir": s.MarkdownBeforeDir,
		"CustomCSS":         s.getCustomCSSURL(),
	}

	s.servePage(content, page, w, r)
}

// detectContentType determines the Content-Type header value for location from
// its extension, leading bytes, and detected text charset.
func detectContentType(location string, sample []byte) string {
	contentType := ctype.GetContentTypeForFilename(filepath.Base(location))
	if len(sample) > sniffSize {
		sample = sample[:sniffSize]
	}

	if contentType == "" && len(sample) > 0 {
		if local := http.DetectContentType(sample); local != "application/octet-stream" {
			contentType = local
		}
	}

	charset := ""
	if len(sample) > 0 && isTextContentType(contentType) && !strings.Contains(contentType, "charset=") {
		if utf8.Valid(sample) {
			charset = "utf-8"
		} else {
			res, err := chardet.NewTextDetector().DetectBest(sample)
			if err == nil && res.Confidence > 50 && res.Charset != "" {
				charset = res.Charset
			}
		}
	}

	if charset != "" {
		contentType += "; charset=" + charset
	}

	return contentType
}

func isTextContentType(contentType string) bool {
	mediaType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(contentType)), ";")
	mediaType = strings.TrimSpace(mediaType)
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	if strings.HasSuffix(mediaType, "+xml") || strings.HasSuffix(mediaType, "+json") {
		return true
	}
	switch mediaType {
	case "application/json",
		"application/json5",
		"application/xml",
		"application/xml-dtd",
		"application/javascript",
		"application/x-javascript",
		"application/ecmascript",
		"application/yaml",
		"application/x-yaml",
		"application/toml",
		"application/sql",
		"application/x-sh",
		"application/x-shellscript",
		"application/x-perl",
		"application/x-ruby",
		"application/dart",
		"application/x-tex",
		"application/x-bibtex",
		"application/x-subrip":
		return true
	default:
		return false
	}
}

// serveFile serves a file with ETag, Last-Modified, and range support.
// The name and type sent come from location, the path the file was requested by.
func (s *Server) serveFile(f *os.File, location string, w http.ResponseWriter, r *http.Request) {
	fi, err := f.Stat()
	if err != nil {
		s.serveReadError(err, location, w, r)
		return
	}

	tagged := s.hasETag(0, fi.Size())
	data := make([]byte, sniffSize)

	// Several ranges are read by a goroutine that can outlive this call, so
	// those never come from a shared buffer.
	inMemory := tagged && fi.Size() <= smallFile && !strings.Contains(r.Header.Get("Range"), ",")
	if inMemory {
		buf := fileBuffers.Get().(*[smallFile]byte)
		defer fileBuffers.Put(buf)
		data = buf[:fi.Size()]
	}

	n, err := io.ReadFull(f, data)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		s.serveReadError(err, location, w, r)
		return
	}

	var (
		sent                  = &watchedContent{ReadSeeker: f, size: fi.Size()}
		content io.ReadSeeker = sent
		etag    string
	)
	if inMemory {
		content = bytes.NewReader(data[:n])
		etag = middlewares.EtagOf(data[:n])
		n = min(n, sniffSize)
	} else if tagged {
		var fpErr error
		sent.ReadSeeker, etag, fpErr = fingerprint(f, fi)
		if fpErr != nil {
			s.printRequestWarningf(r, "unable to fingerprint %q: %s", location, fpErr)
		}
	}
	defer func() {
		if sent.changed.Load() {
			s.printRequestWarningf(r, "stopped sending %q: the file changed while it was sent", location)
		}
		if readErr := sent.readErr.Load(); readErr != nil {
			s.printRequestWarningf(r, "stopped sending %q: %s", location, *readErr)
		}
	}()

	if contentType := detectContentType(location, data[:n]); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}

	// Check if we should force download this file based on its extension
	if fileutil.ShouldForceDownload(location, s.ForceDownloadExtensions, s.SkipForceDownloadFiles) {
		filename := filepath.Base(location)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	}

	// Reset file position to beginning after reading first bytes for content detection
	if _, err := content.Seek(0, io.SeekStart); err != nil {
		s.serveReadError(err, location, w, r)
		return
	}

	if etag != "" {
		w.Header().Set("ETag", etag)
	}

	http.ServeContent(w, r, filepath.Base(location), fi.ModTime(), content)
}

const (
	// sniffSize is how much of a file its type is told from.
	sniffSize = 512

	// smallFile is the size up to which a file with an ETag is read once, and
	// sent from memory.
	smallFile = 128 << 10
)

// fileBuffers is the memory that every request shares to calculate ETags.
var fileBuffers = sync.Pool{New: func() any { return new([smallFile]byte) }}

// hasETag reports whether a file of that size, sent with that status code or
// as an ordinary answer if it is 0, gets an ETag.
func (s *Server) hasETag(statusCode int, size int64) bool {
	successful := statusCode == 0 || statusCode >= 200 && statusCode < 300
	return !s.ETagDisabled && successful && size > 0 && size <= s.etagMaxSizeBytes
}

// fingerprint returns the ETag of f and a reader capped at info's size.
// If f changed it returns f and no ETag; read or stat failures also return an error.
//
//nolint:ireturn // the content is the file or a check around it
func fingerprint(f *os.File, info os.FileInfo) (io.ReadSeeker, string, error) {
	buf := fileBuffers.Get().(*[smallFile]byte)
	defer fileBuffers.Put(buf)

	content := io.NewSectionReader(f, 0, info.Size())
	hasher := sha1.New()
	n, err := io.CopyBuffer(hasher, content, buf[:])
	if err != nil {
		return f, "", fmt.Errorf("failed to read file: %w", err)
	}
	if n != info.Size() {
		return f, "", nil
	}

	now, err := f.Stat()
	if err != nil {
		return f, "", fmt.Errorf("failed to stat file: %w", err)
	}
	if now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		return f, "", nil
	}

	return &steadyContent{SectionReader: content, f: f, info: info}, middlewares.FormatEtag(hasher.Sum(nil)), nil
}

// errFileChanged is the state of a file that no longer has the content it had.
var errFileChanged = errors.New("file changed while it was read")

const (
	// Data being added to a file moves its time before its size: growWait is
	// how long the size gets to follow, looked at every growCheck.
	growWait  = 100 * time.Millisecond
	growCheck = time.Millisecond
)

// steadyContent is the content that f had at info. Reading it fails once f is
// shorter or, at the same size, modified: a longer f passes, rewritten or not.
type steadyContent struct {
	*io.SectionReader
	f    *os.File
	info os.FileInfo
}

// Read implements the io.Reader interface.
func (c *steadyContent) Read(p []byte) (int, error) {
	n, err := c.SectionReader.Read(p)
	if changed := c.check(); changed != nil {
		return 0, changed
	}
	return n, err //nolint:wrapcheck // io.EOF goes on as it is
}

// check returns an error if f no longer has the content.
func (c *steadyContent) check() error {
	for waited := time.Duration(0); ; waited += growCheck {
		now, err := c.f.Stat()
		if err != nil {
			return fmt.Errorf("failed to stat file: %w", err)
		}

		size, modified := c.info.Size(), !now.ModTime().Equal(c.info.ModTime())
		if now.Size() > size || now.Size() == size && !modified {
			return nil
		}
		if now.Size() < size || waited >= growWait {
			return errFileChanged
		}
		time.Sleep(growCheck)
	}
}

// watchedContent records whether a file changed or hit a non-change read or
// seek error while it was sent.
type watchedContent struct {
	io.ReadSeeker
	size    int64
	changed atomic.Bool // several ranges are read by a goroutine of their own
	readErr atomic.Pointer[error]
}

// Read implements the io.Reader interface.
func (c *watchedContent) Read(p []byte) (int, error) {
	n, err := c.ReadSeeker.Read(p)
	switch {
	case errors.Is(err, errFileChanged):
		c.changed.Store(true)
	case errors.Is(err, io.EOF):
		if at, seekErr := c.Seek(0, io.SeekCurrent); seekErr == nil && at < c.size {
			c.changed.Store(true)
		} else if seekErr != nil {
			c.readErr.CompareAndSwap(nil, &seekErr)
		}
	case err != nil:
		c.readErr.CompareAndSwap(nil, &err)
	}
	return n, err //nolint:wrapcheck // io.EOF goes on as it is
}

// healthCheck is a simple health check endpoint that returns 200 OK
func (s *Server) healthCheck(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	w.Write([]byte("OK"))
}

// httpErrorf writes an error message to the response writer.
func httpErrorf(statusCode int, w http.ResponseWriter, format string, args ...any) {
	w.WriteHeader(statusCode)
	fmt.Fprintf(w, format, args...) //nolint:gosec // error messages are controlled strings, not user input
}

// getParentURL returns the parent URL for the given location.
func getParentURL(base, loc string) string {
	if loc == base {
		return ""
	}

	s := path.Dir(strings.TrimSuffix(loc, "/"))

	if strings.HasSuffix(s, "/") {
		return s
	}

	return s + "/"
}
