package server

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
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
		{"admonition starting with an accented letter", "> [!Élan]\n> Text.\n", []string{`<div class="admonition admonition-élan">`, "<strong>Élan</strong>"}},
		{"admonition in a script without capitals", "> [!注意]\n> Text.\n", []string{"<strong>注意</strong>"}},
		{"admonition in a script that capitalizes no first letters", "> [!შენიშვნა]\n> Text.\n", []string{"<strong>შენიშვნა</strong>"}},
		{"diagram", "```mermaid\ngraph TD; A-->B;\n```\n", []string{`<pre class="mermaid">graph TD; A--&gt;B;`, `/mermaid-11.17.2.min.js"></script>`, "mermaid.initialize("}},
		{"heading anchor", "## Some title\n", []string{`<h2 class="content-header" id="some-title">Some title<a href="#some-title"`}},
		{"image aligned to the right", "![photo](a.png#align-right)\n", []string{`<img src="a.png" align="right" alt="photo">`}},
		{"image aligned to the center", "![photo](a.png#align-center)\n", []string{`<img src="a.png" align="center" alt="photo">`}},
		{"image aligned to the left", "![photo](a.png#align-left)\n", []string{`<img src="a.png" align="left" alt="photo">`}},
		{"image address with an entity", "![photo](a.png?x=1&amp;y=2)\n", []string{`<img src="a.png?x=1&amp;y=2" alt="photo">`}},
		{"image with a title", "![logo](a.png \"Logo\")\n", []string{`<img src="a.png" alt="logo" title="Logo">`}},
		{"image with a title that has HTML", "![logo](a.png#align-left '<b class=\"x\"> & more')\n", []string{
			`<img src="a.png" align="left" alt="logo" title="&lt;b class=&quot;x&quot;&gt; &amp; more">`,
		}},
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

func TestMarkdownHTMLAndScriptAddressesAreLeftOut(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wants   []string
		leaks   []string
	}{
		{
			name:    "raw HTML block",
			content: "Before.\n\n<script>visitor()</script>\n\nAfter.\n",
			wants:   []string{"Before.", "<!-- raw HTML omitted -->", "After."},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "raw HTML inside a line",
			content: "Some <img src=x onerror=\"visitor()\"> text.\n",
			wants:   []string{"Some <!-- raw HTML omitted --> text."},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "admonition name",
			content: "> [!<img src=x onerror=visitor()>]\n> Text.\n",
			wants:   []string{"Text."},
			leaks:   []string{"<img src=x"},
		},
		{
			name:    "admonition name with quotes",
			content: "> [!note\" onclick=\"visitor()]\n> Text.\n",
			wants:   []string{"Text."},
			leaks:   []string{`" onclick="`},
		},
		{
			name:    "link",
			content: "[link](javascript:visitor())\n",
			wants:   []string{`<a href="">link</a>`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "link in other capitals",
			content: "[link](JavaScript:visitor())\n",
			wants:   []string{`<a href="">link</a>`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "link with an entity",
			content: "[link](javascript&colon;visitor())\n",
			wants:   []string{`<a href="">link</a>`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "link defined elsewhere",
			content: "[link][there]\n\n[there]: vbscript:visitor()\n",
			wants:   []string{`<a href="">link</a>`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "link to a page inside the address",
			content: "[link](data:text/html,visitor())\n",
			wants:   []string{`<a href="">link</a>`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "bare address",
			content: "<javascript:visitor()>\n",
			wants:   []string{`<a href="">javascript:visitor()</a>`},
			leaks:   []string{`href="javascript:`},
		},
		{
			name:    "image",
			content: "![photo](javascript:visitor())\n",
			wants:   []string{`<img src="" alt="photo">`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "image with an entity",
			content: "![photo](javascript&colon;visitor())\n",
			wants:   []string{`<img src="" alt="photo">`},
			leaks:   []string{"visitor()"},
		},
		{
			name:    "aligned image",
			content: "![photo](javascript:visitor()#align-right)\n",
			wants:   []string{`<img src="" alt="photo">`},
			leaks:   []string{"visitor()"},
		},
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
				for _, leak := range tt.leaks {
					if strings.Contains(got.body, leak) {
						t.Errorf("GET %s contains %q", target, leak)
					}
				}
			}
		})
	}
}

func TestDisabledMarkdownIsServedAsFiles(t *testing.T) {
	const page = "Welcome *visitor*.\n"

	tests := []struct {
		name        string
		renderAll   bool
		downloads   []string
		disposition string
	}{
		{name: "on its own"},
		{name: "with every page set to render", renderAll: true},
		{name: "with a forced download", downloads: []string{"md", "markdown"}, disposition: "attachment"},
		{name: "with every page set to render and a forced download", renderAll: true, downloads: []string{"md", "markdown"}, disposition: "attachment"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, targets := markdownPages(page)
			addr := startSite(t, &Server{
				Path:                    newSite(t, files),
				DisableMarkdown:         true,
				FullMarkdownRender:      tt.renderAll,
				ForceDownloadExtensions: tt.downloads,
			})

			for _, target := range targets {
				if strings.HasSuffix(target, "/") {
					got := get(t, addr, target)
					if got.status != http.StatusOK || strings.Contains(got.body, "Welcome") {
						t.Errorf("GET %s = %d %q, want a listing without the page", target, got.status, got.body)
					}
					continue
				}

				wantBody(t, addr, target, page)
				got := get(t, addr, target)
				if contentType := got.header.Get("Content-Type"); contentType != "text/markdown; charset=utf-8" {
					t.Errorf("GET %s Content-Type = %q, want Markdown text", target, contentType)
				}
				if disposition, _, _ := strings.Cut(got.header.Get("Content-Disposition"), ";"); disposition != tt.disposition {
					t.Errorf("GET %s Content-Disposition = %q, want %q", target, disposition, tt.disposition)
				}
			}
		})
	}
}

// Mermaid 11 builds write their own version in one of these forms. Other
// libraries bundled in the same file carry a version of their own.
var mermaidVersionForms = []*regexp.Regexp{
	regexp.MustCompile(`name:"mermaid",version:"(\d+)\.(\d+)\.(\d+)"`),
	regexp.MustCompile(`\{version:"(\d+)\.(\d+)\.(\d+)"\},[\w$]+=[\w$]+\(\(\)=>[\w$]+\.version,"getVersion"\)`),
}

func TestDiagramScriptIsAtLeastTheReleaseWithoutKnownScriptProblems(t *testing.T) {
	// 11.16.1 is the first 11.x release with a fix for every published advisory.
	oldest := []int{11, 16, 1}

	files, targets := markdownPages("```mermaid\ngraph TD; A-->B;\n```\n")
	addr := startSite(t, &Server{Path: newSite(t, files), FullMarkdownRender: true})

	for _, target := range targets {
		page := get(t, addr, target)
		link := regexp.MustCompile(`<script src="([^"]+)"></script>`).FindStringSubmatch(page.body)
		if link == nil {
			t.Fatalf("GET %s = %d without a diagram script, want one", target, page.status)
		}

		script := get(t, addr, link[1])
		if script.status != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", link[1], script.status)
		}

		var found []string
		for _, form := range mermaidVersionForms {
			if match := form.FindStringSubmatch(script.body); match != nil {
				found = match[1:]
				break
			}
		}
		if found == nil {
			t.Fatalf("GET %s holds no Mermaid version, want one", link[1])
		}

		var version []int
		for _, part := range found {
			number, err := strconv.Atoi(part)
			if err != nil {
				t.Fatalf("GET %s holds Mermaid version %q, want numbers: %v", link[1], strings.Join(found, "."), err)
			}
			version = append(version, number)
		}
		if slices.Compare(version, oldest) < 0 {
			t.Errorf("GET %s is Mermaid %s, want 11.16.1 or newer", link[1], strings.Join(found, "."))
		}
	}
}
