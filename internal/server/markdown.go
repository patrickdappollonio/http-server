package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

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

// renderMarkdownFile renders an open markdown file. It fails with
// mdrendering.ErrOverLimit for one that takes too much to render, and stops
// when ctx ends.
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

	// Render the markdown
	err = mdrendering.Convert(ctx, source, v, limits,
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
