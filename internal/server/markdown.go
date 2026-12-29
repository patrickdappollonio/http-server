package server

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/patrickdappollonio/http-server/internal/mdrendering"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	"github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/util"
	mermaid "go.abhg.dev/goldmark/mermaid"
)

// allowedIndexFiles is a list of filenames that are allowed to be rendered
// in the directory listing page.
var allowedIndexFiles = []string{"README.md", "README.markdown", "readme.md", "readme.markdown", "index.md", "index.markdown"}

// DefaultMarkdownMaxSize is the size of the largest markdown file that is
// rendered when the server is not given one.
const DefaultMarkdownMaxSize = "128K"

const (
	// Files of up to quickFile bytes don't wait for a turn behind larger ones.
	quickFile = 16 << 10

	// maxTurnWait is how long visitors wait for the turn of their file.
	maxTurnWait = 5 * time.Second

	// Pages over ordinaryPage bytes are refused while visitors hold too much:
	// this many times the largest file, or eight of the largest pages.
	ordinaryPage   = 256 << 10
	maxHeldInFiles = 512

	// pageLife is how long a page is kept for the next visitors.
	pageLife = time.Minute

	// lateLife is how long a file that ran out of time isn't tried again.
	lateLife = 10 * time.Second
)

// Turning a file into a page can take 100 MB, so few of them are at it at once.
var (
	quickTurns = make(chan struct{}, 1)
	turns      = make(chan struct{}, 2)
)

var errServerBusy = errors.New("the server is busy with other markdown files")

// markdownSettings is all that a page depends on, other than its file.
type markdownSettings struct {
	maxBytes   int64
	allowHTML  bool
	mermaidURL string
}

// markdownVersion tells a page from the ones of other files and settings, and
// from the ones the same file had before.
type markdownVersion struct {
	markdownSettings
	content [sha256.Size]byte
}

// markdownPage is a file turned into a page once, for all who ask for it.
type markdownPage struct {
	id    uint64
	draw  func() ([]byte, error)
	size  int64 // 0 until it is drawn
	users int   // requests that wait for it or send it
	kept  bool  // whether it stays without users
	timer *time.Timer
}

// drawnPages holds the pages in use and the latest ones.
var drawnPages = struct {
	sync.Mutex
	byVersion map[markdownVersion]*markdownPage
	size      int64 // of all of them
	nextID    uint64
}{byVersion: map[markdownVersion]*markdownPage{}}

// drop forgets the page unless a request uses it. Callers hold the lock.
func (p *markdownPage) drop(version markdownVersion) {
	if p.users == 0 && drawnPages.byVersion[version] == p {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		drawnPages.size -= p.size
		delete(drawnPages.byVersion, version)
	}
}

// markdownPageOf returns source as a page and a non-nil release function.
// It fails with mdrendering.ErrOverLimit or errServerBusy.
func markdownPageOf(source []byte, settings markdownSettings) ([]byte, func(), error) {
	version := markdownVersion{settings, sha256.Sum256(source)}

	drawnPages.Lock()
	page := drawnPages.byVersion[version]
	if page == nil {
		drawnPages.nextID++
		page = &markdownPage{id: drawnPages.nextID}
		page.draw = sync.OnceValues(func() ([]byte, error) {
			completed := false
			defer func() {
				if !completed {
					drawnPages.Lock()
					if drawnPages.byVersion[version] == page {
						delete(drawnPages.byVersion, version)
					}
					drawnPages.Unlock()
				}
			}()
			content, err := settings.drawInTurn(source)
			err = page.keep(version, int64(len(content)), err)
			completed = true
			return content, err
		})
		drawnPages.byVersion[version] = page
	}
	page.users++
	drawnPages.Unlock()

	release := func() {
		drawnPages.Lock()
		defer drawnPages.Unlock()
		page.users--
		if !page.kept {
			page.drop(version)
		}
	}
	returned := false
	defer func() {
		if !returned {
			release()
		}
	}()

	content, err := page.draw()
	if err != nil {
		return nil, func() {}, err
	}
	returned = true
	return content, release, nil
}

// keep records a rendered page or error in the cache for a while.
// It returns err, or errServerBusy when visitors already hold too much.
func (p *markdownPage) keep(version markdownVersion, size int64, err error) error {
	drawnPages.Lock()
	defer drawnPages.Unlock()

	if errors.Is(err, errServerBusy) {
		if drawnPages.byVersion[version] == p {
			delete(drawnPages.byVersion, version)
		}
		return err
	}

	full := func() bool { return (drawnPages.size+size)/maxHeldInFiles > version.maxBytes }
	if full() {
		for version, page := range drawnPages.byVersion {
			page.drop(version)
		}
	}
	if size > ordinaryPage && full() {
		if drawnPages.byVersion[version] == p {
			delete(drawnPages.byVersion, version)
		}
		return errServerBusy
	}

	p.size, p.kept = size, true
	drawnPages.size += size

	life := pageLife
	if errors.Is(err, mdrendering.ErrOverTime) {
		life = lateLife // the computer can be less busy by then
	}
	// The timer captures no page pointer, so it cannot keep a dropped page in memory.
	id := p.id
	p.timer = time.AfterFunc(life, func() {
		drawnPages.Lock()
		defer drawnPages.Unlock()
		if page := drawnPages.byVersion[version]; page != nil && page.id == id {
			page.timer = nil
			page.kept = false
			page.drop(version)
		}
	})
	return err
}

// drawInTurn returns source as a page once few others are being drawn, or fails
// with errServerBusy if that takes too long.
func (m markdownSettings) drawInTurn(source []byte) ([]byte, error) {
	turns := turns
	if len(source) <= quickFile {
		turns = quickTurns
	}

	select {
	case turns <- struct{}{}:
	case <-time.After(maxTurnWait):
		return nil, errServerBusy
	}
	defer func() { <-turns }()

	rendererOptions := []renderer.Option{
		renderer.WithNodeRenderers(
			util.Prioritized(&mdrendering.HTTPServerRendering{Config: html.NewConfig()}, 500),
		),
	}
	if m.allowHTML {
		rendererOptions = append(rendererOptions, html.WithUnsafe())
	}

	page, err := mdrendering.Convert(source, mdrendering.LimitsFor(m.maxBytes),
		goldmark.WithExtensions(
			extension.GFM, // enables Table, Strikethrough, Linkify and TaskList
			extension.Footnote,
			extension.DefinitionList,
			&mermaid.Extender{
				RenderMode: mermaid.RenderModeClient,
				MermaidURL: m.mermaidURL,
			},
			&mdrendering.AdmonitionExtension{},
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
		goldmark.WithRendererOptions(rendererOptions...),
	)
	return bytes.Clone(page), err // without the room it had to grow
}

// renderMarkdownFile returns an open markdown file as a page, naming the served path in errors.
func (s *Server) renderMarkdownFile(f *os.File, location string) ([]byte, func(), error) {
	source, err := io.ReadAll(io.LimitReader(f, mdrendering.LimitsFor(s.markdownMaxBytes).Size+1))
	if err != nil {
		return nil, func() {}, fmt.Errorf("unable to read markdown file %q: %w", location, err)
	}

	page, release, err := markdownPageOf(source, markdownSettings{
		maxBytes:   s.markdownMaxBytes,
		allowHTML:  s.MarkdownAllowHTML,
		mermaidURL: s.assetpath("mermaid-11.17.2.min.js"),
	})
	if err != nil {
		err = fmt.Errorf("unable to render markdown file %q: %w", location, err)
	}

	return page, release, err
}

// findAndGenerateMarkdown renders a directory's index markdown file, naming the served path in errors.
func (s *Server) findAndGenerateMarkdown(pathLocation, requestedPath string, files []os.FileInfo) ([]byte, func(), error) {
	// Check if markdown is enabled or not, if not, don't bother running
	// the rest of the code
	if s.DisableMarkdown {
		return nil, func() {}, nil
	}

	// Find a file name among the available options that can be rendered
	var foundFilename string
	for _, f := range files {
		if !slices.Contains(allowedIndexFiles, f.Name()) {
			continue
		}

		// f describes a link itself, not the folder it may lead to
		if info, err := s.statPublic(filepath.Join(pathLocation, f.Name())); err == nil && info.IsDir() {
			continue
		}

		foundFilename = f.Name()
	}

	// If we couldn't find one, we exit
	if foundFilename == "" {
		return nil, func() {}, nil
	}

	f, err := s.openPublic(filepath.Join(pathLocation, foundFilename))
	location := filepath.Join(requestedPath, foundFilename)
	if err != nil {
		return nil, func() {}, fmt.Errorf("unable to open markdown file %q: %w", location, err)
	}
	defer f.Close()

	return s.renderMarkdownFile(f, location)
}

var bannerLineBreaks = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// generateBannerMarkdown generates the markdown needed to render the banner
// in the directory listing page.
func (s *Server) generateBannerMarkdown() (string, error) {
	if s.BannerMarkdown == "" {
		return "", nil
	}

	srvParser := parser.NewParser(
		parser.WithBlockParsers(
			util.Prioritized(parser.NewParagraphParser(), 500),
		),
		parser.WithInlineParsers(
			util.Prioritized(parser.NewEmphasisParser(), 500),
			util.Prioritized(parser.NewLinkParser(), 501),
			util.Prioritized(parser.NewAutoLinkParser(), 502),
			util.Prioritized(parser.NewCodeSpanParser(), 503),
		),
	)

	md := goldmark.New(goldmark.WithParser(srvParser))

	var buf bytes.Buffer
	if err := md.Convert([]byte(bannerLineBreaks.Replace(s.BannerMarkdown)), &buf); err != nil {
		return "", fmt.Errorf("unable to render banner markdown: %w", err)
	}

	return buf.String(), nil
}
