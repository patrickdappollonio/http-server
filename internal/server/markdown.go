package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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
	// Every file gets a short turn first, so that ordinary ones don't wait
	// behind those that need a long one.
	shortTurn = 50 * time.Millisecond

	// maxTurnWait is how long a visitor waits for a turn of either kind.
	maxTurnWait = 5 * time.Second

	// Pages over ordinaryPage bytes count towards what visitors can hold at
	// once: this many times the largest file, or two of the largest pages.
	ordinaryPage   = 256 << 10
	maxHeldInFiles = 128
)

// Turning a file into a page can take 100 MB, so few of them are at it at once.
var (
	shortTurns = make(chan struct{}, 2)
	longTurns  = make(chan struct{}, 1)
)

// heldPages is the size of the large pages being sent.
var heldPages atomic.Int64

var (
	errServerBusy    = errors.New("the server is busy with other markdown files")
	errShortTurnOver = errors.New("the short turn is over")
)

// takeTurn calls render once there is room in turns, or fails with errServerBusy.
func takeTurn(ctx context.Context, turns chan struct{}, render func() error) error {
	select {
	case turns <- struct{}{}:
	case <-time.After(maxTurnWait):
		return errServerBusy
	case <-ctx.Done():
		return context.Cause(ctx) //nolint:wrapcheck // the caller names the file
	}
	defer func() { <-turns }()

	return render()
}

// holdPage counts a page of that size until the request of ctx is answered in
// full. It returns false if visitors already hold too much.
func (s *Server) holdPage(ctx context.Context, size int64) bool {
	if size <= ordinaryPage {
		return true
	}

	if heldPages.Add(size)/maxHeldInFiles > s.markdownMaxBytes {
		heldPages.Add(-size)
		return false
	}

	context.AfterFunc(ctx, func() { heldPages.Add(-size) })
	return true
}

// renderMarkdownFile renders an open markdown file for the request of ctx, and
// stops when ctx ends. It fails with mdrendering.ErrOverLimit for a file that
// takes too much to render, and with errServerBusy if others leave no room.
func (s *Server) renderMarkdownFile(ctx context.Context, f *os.File, v *bytes.Buffer) error {
	limits := mdrendering.LimitsFor(s.markdownMaxBytes)

	source, err := io.ReadAll(io.LimitReader(f, limits.Size+1))
	if err != nil {
		return fmt.Errorf("unable to read markdown file %q: %w", f.Name(), err)
	}

	rendererOptions := []renderer.Option{
		renderer.WithNodeRenderers(
			util.Prioritized(&mdrendering.HTTPServerRendering{Config: html.NewConfig()}, 500),
		),
	}
	if s.MarkdownAllowHTML {
		rendererOptions = append(rendererOptions, html.WithUnsafe())
	}

	render := func(ctx context.Context) error {
		return mdrendering.Convert(ctx, source, v, limits,
			goldmark.WithExtensions(
				extension.GFM, // enables Table, Strikethrough, Linkify and TaskList
				extension.Footnote,
				extension.DefinitionList,
				&mermaid.Extender{
					RenderMode: mermaid.RenderModeClient,
					MermaidURL: s.assetpath("mermaid-11.17.2.min.js"),
				},
				&mdrendering.AdmonitionExtension{},
			),
			goldmark.WithParserOptions(
				parser.WithAutoHeadingID(),
			),
			goldmark.WithRendererOptions(rendererOptions...),
		)
	}

	err = takeTurn(ctx, shortTurns, func() error {
		short, cancel := context.WithTimeoutCause(ctx, shortTurn, errShortTurnOver)
		defer cancel()
		return render(short)
	})
	if errors.Is(err, errShortTurnOver) {
		err = takeTurn(ctx, longTurns, func() error { return render(ctx) })
	}
	if err == nil && !s.holdPage(ctx, int64(v.Len())) {
		v.Reset()
		err = errServerBusy
	}
	if err != nil {
		return fmt.Errorf("unable to render markdown file %q: %w", f.Name(), err)
	}

	return nil
}

// generateMarkdown generates the markdown needed to render the content
// in the directory listing page
func (s *Server) findAndGenerateMarkdown(ctx context.Context, pathLocation string, files []os.FileInfo, placeholder *bytes.Buffer) error {
	// Check if markdown is enabled or not, if not, don't bother running
	// the rest of the code
	if s.DisableMarkdown {
		return nil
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
		return nil
	}

	// Open the found file and render it
	f, err := s.openPublic(filepath.Join(pathLocation, foundFilename))
	if err != nil {
		return fmt.Errorf("unable to open markdown file %q: %w", foundFilename, err)
	}
	defer f.Close()

	return s.renderMarkdownFile(ctx, f, placeholder)
}

// generateBannerMarkdown generates the markdown needed to render the banner
// in the directory listing page.
func (s *Server) generateBannerMarkdown() (string, error) {
	if s.cachedBannerMarkdown != "" {
		return s.cachedBannerMarkdown, nil
	}

	if s.BannerMarkdown == "" {
		return "", nil
	}

	s.BannerMarkdown = strings.ReplaceAll(s.BannerMarkdown, "\n", "")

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
	if err := md.Convert([]byte(s.BannerMarkdown), &buf); err != nil {
		return "", fmt.Errorf("unable to render banner markdown: %w", err)
	}

	s.cachedBannerMarkdown = buf.String()
	return s.cachedBannerMarkdown, nil
}
