package server

import (
	"net/http"
	"strings"
	"testing"
)

// markdownPages returns a site whose Markdown is content everywhere it can be
// rendered, and the address of each of those pages.
func markdownPages(content string) (files map[string]string, targets []string) {
	files = map[string]string{
		"folder/README.md":   content,
		"direct/index.md":    content,
		"other/page.md":      content,
		"other/any.markdown": content,
	}
	return files, []string{"/folder/", "/folder/README.md", "/direct/index.md", "/other/page.md", "/other/any.markdown"}
}

func TestMarkdownFeaturesRender(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wants   []string
	}{
		{"table", "| Name | Size |\n| --- | ---: |\n| one | 1 |\n", []string{"<table>", "<th>Name</th>", "<td>one</td>"}},
		{"task list", "- [x] done\n- [ ] open\n", []string{`<input checked="" disabled="" type="checkbox"> done`, `<input disabled="" type="checkbox"> open`}},
		{"footnote", "Text[^1].\n\n[^1]: The note.\n", []string{`<a href="#fn:1"`, `<li id="fn:1">`, "The note."}},
		{"admonition", "> [!WARNING]\n> Take *care*.\n", []string{`<div class="admonition admonition-warning">`, "<strong>Warning</strong>", "Take <em>care</em>."}},
		{"unknown admonition", "> [!Custom]\n> Text.\n", []string{`<div class="admonition admonition-custom">`, "<strong>Custom</strong>"}},
		{"diagram", "```mermaid\ngraph TD; A-->B;\n```\n", []string{`<pre class="mermaid">graph TD; A--&gt;B;`, `/mermaid-11.6.0.min.js"></script>`, "mermaid.initialize("}},
		{"heading anchor", "## Some title\n", []string{`<h2 class="content-header" id="some-title">Some title<a href="#some-title"`}},
		{"image aligned to the right", "![photo](a.png#align-right)\n", []string{`<img src="a.png" align="right" alt="photo">`}},
		{"image aligned to the center", "![photo](a.png#align-center)\n", []string{`<img src="a.png" align="center" alt="photo">`}},
		{"image aligned to the left", "![photo](a.png#align-left)\n", []string{`<img src="a.png" align="left" alt="photo">`}},
		{"image address with an entity", "![photo](a.png?x=1&amp;y=2)\n", []string{`<img src="a.png?x=1&amp;y=2" alt="photo">`}},
		{"embedded image", "![photo](data:image/png;base64,AAAA)\n", []string{`<img src="data:image/png;base64,AAAA" alt="photo">`}},
		{"links", "[site](https://example.com/?a=1&b=2) <https://example.org> [file](notes.txt)\n", []string{
			`<a href="https://example.com/?a=1&amp;b=2">site</a>`, `<a href="https://example.org">`, `<a href="notes.txt">file</a>`,
		}},
		{"code", "```html\n<script>shown()</script>\n```\n", []string{`<code class="language-html">&lt;script&gt;shown()&lt;/script&gt;`}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, targets := markdownPages(tt.content)
			addr := startSite(t, &Server{Path: newSite(t, files), FullMarkdownRender: true})

			for _, target := range targets {
				got := get(t, addr, target)
				if got.status != http.StatusOK {
					t.Fatalf("GET %s = %d %q, want 200", target, got.status, got.body)
				}
				for _, want := range tt.wants {
					if !strings.Contains(got.body, want) {
						t.Errorf("GET %s does not contain %q", target, want)
					}
				}
			}
		})
	}
}
