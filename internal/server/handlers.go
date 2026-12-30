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

	if s.shouldRenderMarkdown(currentPath) {
		s.serveMarkdown(f, currentPath, w, r)
		return
	}

	s.serveFile(f, currentPath, w, r)
}

func (s *Server) shouldRenderMarkdown(location string) bool {
	if s.DisableMarkdown {
		return false
	}

	ext := strings.ToLower(filepath.Ext(location))
	if ext != ".md" && ext != ".markdown" {
		return false
	}

	return s.FullMarkdownRender || slices.Contains(allowedIndexFiles, filepath.Base(location))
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

// printRequestWarningf redacts request tokens from string and error args before logging.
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

func (s *Server) warnNotFound(r *http.Request, location string, err error) {
	if errors.Is(err, errNotPublic) {
		s.printRequestWarningf(r, "refused to serve %q: %s", location, err)
		return
	}

	s.printRequestWarningf(r, "attempted to access non-existent path: %s", location)
}

func (s *Server) serveOpenError(err error, location string, w http.ResponseWriter, r *http.Request) {
	if isMissing(err) {
		s.warnNotFound(r, location, err)
		s.serveNotFound(w, r)
		return
	}

	s.printRequestWarningf(r, "unable to open %q: %s", location, err)
	httpErrorf(http.StatusInternalServerError, w, "unable to open file -- see application logs for more information")
}

func (s *Server) serveReadError(err error, location string, w http.ResponseWriter, r *http.Request) {
	s.printRequestWarningf(r, "unable to read %q: %s", location, err)
	http.Error(w, "unable to read file -- see application logs for more information", http.StatusInternalServerError)
}

func (s *Server) serveMarkdown(f *os.File, requestedPath string, w http.ResponseWriter, r *http.Request) {
	page, release, err := s.renderMarkdownFile(f, requestedPath)
	defer release()
	if err != nil {
		if s.handleMarkdownError(err, "sent the text of a markdown file instead of a page: %s", w, r) {
			s.serveMarkdownText(f, requestedPath, w, r)
		}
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

	if len(page) > ordinaryPage && s.handleLargePageETag(int64(len(page)), write, w, r) {
		return
	}

	tw := trackingWriter{w: w}
	if err := write(&tw); err != nil {
		s.printRequestWarningf(r, "unable to render directory listing: %s", err)
		if !tw.started {
			httpErrorf(http.StatusInternalServerError, w, "unable to render directory listing -- see application logs for more information")
		}
	}
}

func (s *Server) handleLargePageETag(pageSize int64, write func(io.Writer) error, w http.ResponseWriter, r *http.Request) bool {
	// The Etag middleware would hold a copy of the page for every visitor
	w.Header()["Etag"] = nil

	if !s.hasETag(0, pageSize) {
		return false
	}

	sum := &sizedHash{Hash: sha1.New()}
	if err := write(sum); err != nil || !s.hasETag(0, sum.size) {
		return false
	}

	etag := middlewares.FormatEtag(sum.Sum(nil))
	w.Header().Set("ETag", etag)
	if !middlewares.MatchesEtag(r.Header.Get("If-None-Match"), etag) {
		return false
	}

	w.WriteHeader(http.StatusNotModified)
	return true
}

type trackingWriter struct {
	w       io.Writer
	started bool
}

func (t *trackingWriter) Write(p []byte) (int, error) {
	t.started = true
	return t.w.Write(p) //nolint:wrapcheck // a writer passes errors on as they are
}

type trackingResponseWriter struct {
	http.ResponseWriter
	started bool
}

func (w *trackingResponseWriter) WriteHeader(statusCode int) {
	if statusCode < 100 || statusCode >= 200 {
		w.started = true
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *trackingResponseWriter) Write(p []byte) (int, error) {
	w.started = true
	return w.ResponseWriter.Write(p) //nolint:wrapcheck // a writer passes errors on as they are
}

type sizedHash struct {
	hash.Hash
	size int64
}

func (h *sizedHash) Write(p []byte) (int, error) {
	h.size += int64(len(p))
	return h.Hash.Write(p) //nolint:wrapcheck // a hash returns no error
}

// handleMarkdownError responds to a markdown render error, returning true when
// the caller should fall back instead of aborting with the 500 already written.
func (s *Server) handleMarkdownError(err error, fallbackWarning string, w http.ResponseWriter, r *http.Request) bool {
	if errors.Is(err, errServerBusy) || errors.Is(err, mdrendering.ErrOverTime) {
		w.Header().Set("Cache-Control", "no-store") // a later visit can get the page
	}
	if errors.Is(err, mdrendering.ErrOverLimit) || errors.Is(err, errServerBusy) {
		s.printRequestWarningf(r, fallbackWarning, err)
		return true
	}

	s.printRequestWarningf(r, "unable to generate markdown: %s", err)
	httpErrorf(http.StatusInternalServerError, w, "unable to generate markdown for current directory -- see application logs for more information")
	return false
}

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

	if s.DisableDirectoryList {
		s.serveNotFound(w, r)
		return
	}

	list, ok := s.readPublicDir(name, requestedPath, w, r)
	if !ok {
		return
	}

	files, failedFile, err := s.listPublicFiles(name, requestedPath, list, r)
	if err != nil {
		s.printRequestWarningf(r, "unable to stat file %q: %s", failedFile, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to stat file %q -- see application logs for more information", failedFile)
		return
	}

	if outputFormat := r.URL.Query().Get("output"); outputFormat != "" {
		s.serveFormattedListing(outputFormat, files, w, r)
		return
	}

	// Find if among the files there's a markdown readme
	page, release, err := s.findAndGenerateMarkdown(name, requestedPath, files)
	defer release()
	if err != nil && !s.handleMarkdownError(err, "left a markdown file out of a directory listing: %s", w, r) {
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

func (s *Server) readPublicDir(name, requestedPath string, w http.ResponseWriter, r *http.Request) ([]fs.DirEntry, bool) {
	dir, err := s.openPublicFolder(name)
	if err != nil {
		if isMissing(err) {
			s.warnNotFound(r, requestedPath, err)
			s.serveNotFound(w, r)
			return nil, false
		}

		s.printRequestWarningf(r, "unable to open directory %q: %s", requestedPath, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to open directory -- see application logs for more information")
		return nil, false
	}
	defer dir.Close()

	list, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		s.printRequestWarningf(r, "unable to read directory %q: %s", requestedPath, err)
		httpErrorf(http.StatusInternalServerError, w, "unable to read directory -- see application logs for more information")
		return nil, false
	}

	return list, true
}

func (s *Server) listPublicFiles(name, requestedPath string, list []fs.DirEntry, r *http.Request) ([]os.FileInfo, string, error) {
	sort.Sort(isort.FoldersFirst(list))

	privateFiles := s.privateFiles()
	files := make([]os.FileInfo, 0, len(list))
	var (
		failures     int
		firstFailed  string
		firstFailure error
	)
	for _, f := range list {
		fi, err := f.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, f.Name(), err //nolint:wrapcheck // logged with the filename by the caller
		}

		listable, lookupErr := s.isListableEntry(name, fi, privateFiles)
		if lookupErr != nil {
			if failures == 0 {
				firstFailed, firstFailure = fi.Name(), lookupErr
			}
			failures++
			continue
		}
		if listable {
			files = append(files, fi)
		}
	}

	// One warning for all of them: hiding the tokens of the request takes time
	if failures > 0 {
		s.printRequestWarningf(r, "left %q out of the listing: %s; %d more could not be looked up", filepath.Join(requestedPath, firstFailed), firstFailure, failures-1)
	}

	return files, "", nil
}

func (s *Server) isListableEntry(name string, fi os.FileInfo, privateFiles []os.FileInfo) (bool, error) {
	if s.isFiltered(fi.Name()) || isAnyOf(fi, privateFiles) {
		return false, nil
	}

	if fi.Mode().IsRegular() || fi.IsDir() {
		return true, nil
	}

	// Symlinks and irregular entries are listed only if visitors can open them.
	if _, err := s.statPublicWith(filepath.Join(name, fi.Name()), privateFiles); err != nil {
		if isUnlisted(err) {
			return false, nil
		}
		return false, err
	}

	return true, nil
}

func (s *Server) serveFormattedListing(outputFormat string, files []os.FileInfo, w http.ResponseWriter, r *http.Request) {
	config := renderer.Config{
		CurrentPath: r.URL.Path,
		ParentPath:  getParentURL(s.PathPrefix, r.URL.Path),
		Logger:      s.LogOutput,
	}

	tw := &trackingResponseWriter{ResponseWriter: w}
	err := renderer.Render(outputFormat, config, tw, files)
	if err == nil {
		return
	}
	if errors.Is(err, renderer.UnsupportedFormatError{}) {
		s.printRequestWarningf(r, "unsupported output format: %s", err)
		httpErrorf(http.StatusBadRequest, w, "unsupported output format: %q (supported formats: %s)",
			outputFormat, renderer.GetSupportedFormatsString())
		return
	}

	s.printRequestWarningf(r, "error rendering directory listing: %s", err)
	if !tw.started {
		httpErrorf(http.StatusInternalServerError, w, "error rendering directory listing -- see application logs for more information")
	}
}

func detectContentType(location string, sample []byte) string {
	contentType := ctype.GetContentTypeForFilename(filepath.Base(location))
	if len(sample) == 0 {
		return contentType
	}
	if len(sample) > sniffSize {
		sample = sample[:sniffSize]
	}

	if contentType == "" {
		if local := http.DetectContentType(sample); local != "application/octet-stream" {
			contentType = local
		}
	}

	if !ctype.IsText(contentType) || strings.Contains(contentType, "charset=") {
		return contentType
	}

	if charset := detectCharset(sample); charset != "" {
		return contentType + "; charset=" + charset
	}

	return contentType
}

func detectCharset(sample []byte) string {
	if utf8.Valid(sample) {
		return "utf-8"
	}

	res, err := chardet.NewTextDetector().DetectBest(sample)
	if err == nil && res.Confidence > 50 && res.Charset != "" {
		return res.Charset
	}

	return ""
}

// serveFile derives Content-Type and download filename from location, the requested path.
func (s *Server) serveFile(f *os.File, location string, w http.ResponseWriter, r *http.Request) {
	fi, err := f.Stat()
	if err != nil {
		s.serveReadError(err, location, w, r)
		return
	}

	tagged := s.hasETag(0, fi.Size())
	// Several ranges are read by a goroutine that can outlive this call, so
	// those never come from a shared buffer.
	if tagged && fi.Size() <= smallFile && !strings.Contains(r.Header.Get("Range"), ",") {
		s.serveSmallFile(f, fi, location, w, r)
		return
	}

	s.serveStreamedFile(f, fi, tagged, location, w, r)
}

func (s *Server) serveSmallFile(f *os.File, fi os.FileInfo, location string, w http.ResponseWriter, r *http.Request) {
	buf := fileBuffers.Get().(*[smallFile]byte)
	defer fileBuffers.Put(buf)

	data := buf[:fi.Size()]
	n, err := io.ReadFull(f, data)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		s.serveReadError(err, location, w, r)
		return
	}

	body := data[:n]
	s.writeFileContent(location, fi.ModTime(), body[:min(n, sniffSize)], middlewares.EtagOf(body), bytes.NewReader(body), w, r)
}

func (s *Server) serveStreamedFile(f *os.File, fi os.FileInfo, tagged bool, location string, w http.ResponseWriter, r *http.Request) {
	var sniff [sniffSize]byte
	n, err := io.ReadFull(f, sniff[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		s.serveReadError(err, location, w, r)
		return
	}

	sent := &watchedContent{ReadSeeker: f, size: fi.Size()}
	var etag string
	if tagged {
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

	s.writeFileContent(location, fi.ModTime(), sniff[:n], etag, sent, w, r)
}

func (s *Server) writeFileContent(location string, modTime time.Time, sample []byte, etag string, content io.ReadSeeker, w http.ResponseWriter, r *http.Request) {
	if contentType := detectContentType(location, sample); contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}

	if fileutil.ShouldForceDownload(location, s.ForceDownloadExtensions, s.SkipForceDownloadFiles) {
		filename := filepath.Base(location)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	}

	if _, err := content.Seek(0, io.SeekStart); err != nil {
		s.serveReadError(err, location, w, r)
		return
	}

	if etag != "" {
		w.Header().Set("ETag", etag)
	}

	http.ServeContent(w, r, filepath.Base(location), modTime, content)
}

const (
	// sniffSize matches http.DetectContentType's 512-byte limit.
	sniffSize = 512

	// smallFile is the size up to which a file with an ETag is read once, and
	// sent from memory.
	smallFile = 128 << 10
)

var fileBuffers = sync.Pool{New: func() any { return new([smallFile]byte) }}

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

func (c *steadyContent) Read(p []byte) (int, error) {
	n, err := c.SectionReader.Read(p)
	if changed := c.check(); changed != nil {
		return 0, changed
	}
	return n, err //nolint:wrapcheck // io.EOF goes on as it is
}

func (c *steadyContent) check() error {
	for waited := time.Duration(0); ; waited += growCheck {
		now, err := c.f.Stat()
		if err != nil {
			if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
				err = pathErr.Err
			}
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

// watchedContent uses atomics because multi-range ServeContent reads on its own goroutine.
type watchedContent struct {
	io.ReadSeeker
	size    int64
	changed atomic.Bool
	readErr atomic.Pointer[error]
}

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
