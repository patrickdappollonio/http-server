package server

import (
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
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
		{"image whose text has other formatting", "![a *b **c*** `d & e`\n~~f~~ <https://g.h> <b>\"i\"</b> ![j](k) \\* &lt;](a.png)\n", []string{
			`<img src="a.png" alt="a b c d &amp; e` + "\n" + `f https://g.h &lt;b&gt;&quot;i&quot;&lt;/b&gt; j \* &amp;lt;">`,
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

func TestMarkdownIsShownOnTheChosenSideOfTheFiles(t *testing.T) {
	for _, before := range []bool{false, true} {
		dir := newSite(t, map[string]string{"folder/README.md": "Welcome *visitor*.\n", "folder/notes.txt": "notes"})
		addr := startSite(t, &Server{Path: dir, MarkdownBeforeDir: before})

		got := get(t, addr, "/folder/")
		page := strings.Index(got.body, "Welcome <em>visitor</em>.")
		files := strings.Index(got.body, `href="/folder/notes.txt"`)
		if got.status != http.StatusOK || page < 0 || files < 0 {
			t.Errorf("GET /folder/ with the page before the files %v = %d %q, want 200 with the page and the files", before, got.status, got.body)
			continue
		}
		if (page < files) != before {
			t.Errorf("GET /folder/ shows the page before the files = %v, want %v", page < files, before)
		}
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

// limitedPage has the two sides of a limit for turning Markdown into a page.
type limitedPage struct {
	name   string
	size   string // the largest file to render, if not the default
	within string // content that still becomes a page
	page   string // part of that page
	over   string // content that does not
	reason string // part of the warning about it
}

// wideTable returns a table of 25 columns with that many rows under its title.
func wideTable(rows int) string {
	return strings.Repeat("a|", 25) + "\n" + strings.Repeat("-|", 25) + "\n" + strings.Repeat("|\n", rows)
}

var limitedPages = []limitedPage{
	{
		name:   "size",
		within: "*a*" + strings.Repeat("\n", 128<<10-3),
		page:   "<em>a</em>",
		over:   "*a*" + strings.Repeat("\n", 128<<10-2),
		reason: "larger than 128 KB",
	},
	{
		name:   "table cells",
		within: wideTable(3_999),
		page:   "<th>a</th>",
		over:   wideTable(4_000),
		reason: "100000 table cells",
	},
	{
		name:   "cells of all tables together",
		within: strings.Repeat(wideTable(1_999)+"\n", 2),
		page:   "<th>a</th>",
		over:   strings.Repeat(wideTable(2_000)+"\n", 2),
		reason: "100000 table cells",
	},
	{
		name:   "lines in one paragraph",
		within: strings.Repeat("a\n", 10_000),
		page:   "<p>a\na\n",
		over:   strings.Repeat("a\n", 10_001),
		reason: "more than 10000 lines",
	},
	{
		name:   "cells of one long table",
		within: "a|b\n-|-\n" + strings.Repeat("|\n", 49_999),
		page:   "<th>b</th>",
		over:   "a|b\n-|-\n" + strings.Repeat("|\n", 50_000),
		reason: "100000 table cells",
	},
	// A link definition looks like the title of a table until it is taken out
	{
		name:   "lines under a link definition that looks like the title of a table",
		within: "[a]: b|c\n-|-\n" + strings.Repeat("|\n", 9_998),
		page:   "<p>-|-\n|\n",
		over:   "[a]: b|c\n-|-\n" + strings.Repeat("|\n", 9_999),
		reason: "more than 10000 lines",
	},
	// The parser compares each of these with all the others
	{
		name:   "escaped pipes in code inside tables",
		within: "a|b\n-|-\n" + strings.Repeat("`\\|`|\n", 2_000),
		page:   "<td><code>|</code></td>",
		over:   "a|b\n-|-\n" + strings.Repeat("`\\|`|\n", 2_001),
		reason: "more than 2000 escaped pipes in tables",
	},
	{
		name:   "references to footnotes",
		within: "[^a]: The note.\n\n" + strings.Repeat("[^a]", 10_000),
		page:   `<li id="fn:1">`,
		over:   "[^a]: The note.\n\n" + strings.Repeat("[^a]", 10_001),
		reason: "10000 references to footnotes",
	},
	{
		name:   "nested quotes",
		within: strings.Repeat("> ", 40) + "deep",
		page:   strings.Repeat("<blockquote>\n", 40) + "<p>deep</p>",
		over:   strings.Repeat("> ", 41) + "deep",
		reason: "40 levels",
	},
	{
		name:   "nested lists",
		within: strings.Repeat("- ", 40) + "deep",
		page:   "<li>deep</li>",
		over:   strings.Repeat("- ", 41) + "deep",
		reason: "40 levels",
	},
	{
		name:   "nested definitions",
		within: "term\n: " + strings.Repeat("- ", 39) + "deep",
		page:   "<li>deep</li>",
		over:   "term\n: " + strings.Repeat("- ", 40) + "deep",
		reason: "40 levels",
	},
	{
		name:   "nested callouts",
		within: strings.Repeat("> [!NOTE]\n\n", 40),
		page:   `<div class="admonition admonition-note">`,
		over:   strings.Repeat("> [!NOTE]\n\n", 41),
		reason: "40 levels",
	},
	{
		name:   "nested footnotes",
		within: "*a*\n\n" + strings.Repeat("[^a]: ", 40) + "deep",
		page:   "<em>a</em>",
		over:   "*a*\n\n" + strings.Repeat("[^a]: ", 41) + "deep",
		reason: "40 levels",
	},
	{
		name:   "quotes, lists and callouts inside each other",
		within: strings.Repeat("> - ", 20) + "deep",
		page:   "<li>deep</li>",
		over:   strings.Repeat("> - ", 20) + "> [!NOTE]\n",
		reason: "40 levels",
	},
	{
		name:   "size of the page",
		within: "[a]: " + strings.Repeat("&", 1000) + "\n\n" + strings.Repeat("[a]", 1600),
		page:   strings.Repeat("&amp;", 1000),
		over:   "[a]: " + strings.Repeat("&", 1000) + "\n\n" + strings.Repeat("[a]", 4000),
		reason: "page is larger than 8.0 MB",
	},
	// A line inside 40 lists counts 80 times, towards a limit of 500,000
	{
		name:   "lines inside nested lists",
		within: strings.Repeat("- ", 40) + "deep" + strings.Repeat("\n", 6_000),
		page:   "<li>deep</li>",
		over:   strings.Repeat("- ", 40) + "deep" + strings.Repeat("\n", 6_500),
		reason: "too many lines inside",
	},
}

// sixLevels returns a list of that many short items, each one level deeper
// than the one before it until the sixth.
func sixLevels(items int) string {
	var list strings.Builder
	for i := range items {
		list.WriteString(strings.Repeat("  ", i%6) + "- x\n")
	}
	return list.String()
}

func TestMarkdownWithinItsLimitsRenders(t *testing.T) {
	tests := append(slices.Clone(limitedPages),
		limitedPage{name: "many callouts, one after the other", within: strings.Repeat("> [!NOTE]\n> Text.\n\n", 200), page: "<p>Text.</p>"},
		limitedPage{name: "many quotes, one after the other", within: strings.Repeat("> Text.\n\n", 200), page: "<p>Text.</p>"},
		limitedPage{name: "a long list", within: strings.Repeat("- Text.\n", 2000), page: "<li>Text.</li>"},
		limitedPage{name: "a long list with items on six levels", within: sixLevels(12_000), page: "<li>x</li>"},
		limitedPage{
			name:   "an image whose text has many levels of emphasis",
			size:   "512K",
			within: "![" + strings.Repeat("*a ", 87_000) + strings.Repeat("a* ", 87_000) + "](x.png)",
			page:   `<img src="x.png" alt="a a a `,
		},
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"folder/README.md": tt.within}
			addr := startSite(t, &Server{Path: newSite(t, files), MarkdownMaxSize: tt.size})

			for _, target := range []string{"/folder/", "/folder/README.md"} {
				if got := get(t, addr, target); got.status != http.StatusOK || !strings.Contains(got.body, tt.page) {
					t.Errorf("GET %s = %d with %d bytes, want 200 with the page rendered", target, got.status, len(got.body))
				}
			}
		})
	}
}

func TestMarkdownOverALimitIsServedAsText(t *testing.T) {
	tests := append(slices.Clone(limitedPages),
		// Drawing these images takes far longer than the limit and leaves little in the page
		limitedPage{
			name:   "time",
			over:   "[a]: javascript:" + strings.Repeat("%", 60_000) + "\n\n" + strings.Repeat("![a]", 15_000),
			reason: "longer than 3s",
		},
		// Each of these looks for the end of its address in the whole file, which
		// takes a minute without a look at the time
		limitedPage{
			name:   "time, with links that never end",
			size:   "1M",
			over:   strings.Repeat("[a](", 256<<10),
			reason: "longer than 3s",
		},
		// Each mark that could end an emphasis is compared with all the ones before it
		limitedPage{
			name:   "time, with marks of emphasis that never match",
			size:   "256K",
			over:   strings.Repeat("*a_ ", 64<<10),
			reason: "longer than 3s",
		},
		// Each mark that ends nothing is dropped after a look at all the ones before it
		limitedPage{
			name:   "time, with marks of emphasis that end nothing",
			size:   "256K",
			over:   "a" + strings.Repeat(" *", 48<<10) + strings.Repeat(" a*", 48<<10),
			reason: "longer than 3s",
		},
		// Each mark that could end the first one, but for its length, is kept and
		// compared with all the ones before it
		limitedPage{
			name:   "time, with marks of emphasis of lengths that don't match",
			size:   "256K",
			over:   "a**a" + strings.Repeat(" *", 48<<10) + strings.Repeat(" a*", 48<<10),
			reason: "longer than 3s",
		},
		// Each of these has an escaped backtick, and a real one that looks for its
		// end in the rest of the paragraph
		limitedPage{
			name:   "time, with escaped backticks followed by a real one",
			size:   "256K",
			over:   strings.Repeat(strings.Repeat("\\``\n", 9_999)+"\n", 6),
			reason: "longer than 3s",
		},
		limitedPage{
			name:   "time, with escaped backticks followed by a real one on a single line",
			size:   "256K",
			over:   strings.Repeat("\\`` ", 64<<10),
			reason: "longer than 3s",
		},
		// At each of these the parser reads the rest of them
		limitedPage{
			name:   "time, with a long run of tildes",
			size:   "256K",
			over:   "a" + strings.Repeat("~", 256<<10-1),
			reason: "longer than 3s",
		},
		// Each of these could start the address of a site, which is looked for in
		// the next 260 bytes
		limitedPage{
			name:   "time, with underscores before what looks like the address of a site",
			size:   "8M",
			over:   strings.Repeat("_www.", 8<<20/5),
			reason: "longer than 3s",
		},
		limitedPage{
			name:   "time, with HTML tags that never end",
			size:   "48M",
			over:   "a" + strings.Repeat("<a b=\"", 8<<20-1),
			reason: "longer than 3s",
		},
		// Each link definition taken out of a paragraph moves all the lines under it,
		// which the parser does for the whole paragraph at once
		limitedPage{
			name:   "link definitions that fill a paragraph",
			size:   "1M",
			over:   strings.Repeat("[a]: x\n", 149_000),
			reason: "more than 10000 lines",
		},
	)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logged serverLog
			files := map[string]string{"folder/README.md": tt.over, "folder/notes.txt": "notes"}
			addr := startSite(t, &Server{Path: newSite(t, files), LogOutput: &logged, MarkdownMaxSize: tt.size})

			start := time.Now()
			got := get(t, addr, "/folder/README.md")
			if took := time.Since(start); took > 8*time.Second {
				t.Errorf("GET /folder/README.md took %s, want little more than 3s", took)
			}
			if got.status != http.StatusOK || got.body != tt.over {
				t.Errorf("GET /folder/README.md = %d with %d bytes, want 200 with the %d bytes of the file", got.status, len(got.body), len(tt.over))
			}
			if contentType := got.header.Get("Content-Type"); contentType != "text/markdown; charset=utf-8" {
				t.Errorf("GET /folder/README.md Content-Type = %q, want Markdown text", contentType)
			}
			// Only the time depends on how busy the computer is
			cacheControl := ""
			if tt.reason == "longer than 3s" {
				cacheControl = "no-store"
			}
			if got := got.header.Get("Cache-Control"); got != cacheControl {
				t.Errorf("GET /folder/README.md Cache-Control = %q, want %q", got, cacheControl)
			}
			wantLimitWarnings(t, logged.String(), tt.reason, 1)

			got = get(t, addr, "/folder/")
			if got.status != http.StatusOK || !strings.Contains(got.body, `href="/folder/notes.txt"`) || !strings.Contains(got.body, `href="/folder/README.md"`) {
				t.Errorf("GET /folder/ = %d with %d bytes, want 200 with the files listed", got.status, len(got.body))
			}
			if strings.Contains(got.body, `class="markdown-body"`) {
				t.Errorf("GET /folder/ shows the README, want only the files")
			}
			if got := got.header.Get("Cache-Control"); got != cacheControl {
				t.Errorf("GET /folder/ Cache-Control = %q, want %q", got, cacheControl)
			}
			wantLimitWarnings(t, logged.String(), tt.reason, 2)
		})
	}
}

// A client can close its sending side as soon as it has sent its request, and
// the server can't tell it from one that left.
func TestVisitorsWhoStopSendingGetTheirPage(t *testing.T) {
	// Drawing this page takes longer than it takes to notice
	files := map[string]string{"folder/README.md": strings.Repeat("#\n", 60_000)}
	addr := startSite(t, &Server{Path: newSite(t, files)})

	for _, target := range []string{"/folder/", "/folder/README.md"} {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(30 * time.Second))

		if _, err := io.WriteString(conn, "GET "+target+" HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}

		answer, err := io.ReadAll(conn)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") || !strings.Contains(string(answer), `id="heading-59999"`) {
			t.Errorf("GET %s from a client that stopped sending = %d bytes that start with %.40q, want the page", target, len(answer), answer)
		}
	}
}

func TestMarkdownPageIsNeverOutOfDate(t *testing.T) {
	dir := newSite(t, map[string]string{"README.md": "one *day* <b>x</b>\n"})
	addr := startSite(t, &Server{Path: dir})
	withHTML := startSite(t, &Server{Path: dir, MarkdownAllowHTML: true})
	smaller := startSite(t, &Server{Path: dir, MarkdownMaxSize: "10"})

	location := filepath.Join(dir, "README.md")
	info, err := os.Stat(location)
	if err != nil {
		t.Fatal(err)
	}

	for _, word := range []string{"one", "two", "one"} {
		// Neither the size nor the time of the file tells the versions apart
		if err := os.WriteFile(location, []byte(word+" *day* <b>x</b>\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(location, info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}

		for range 2 {
			for _, target := range []string{"/", "/README.md"} {
				want := word + " <em>day</em> <!-- raw HTML omitted -->x"
				if got := get(t, addr, target); !strings.Contains(got.body, want) {
					t.Errorf("GET %s after the file changed to %q = %d without %q", target, word, got.status, want)
				}
				want = word + " <em>day</em> <b>x</b>"
				if got := get(t, withHTML, target); !strings.Contains(got.body, want) {
					t.Errorf("GET %s from a server that allows HTML = %d without %q", target, got.status, want)
				}
			}
			wantBody(t, smaller, "/README.md", word+" *day* <b>x</b>\n")
		}
	}
}

// The clock of this test jumps ahead when it sleeps.
func TestMarkdownPageLeavesTheMemoryAMinuteAfterItsVisit(t *testing.T) {
	s := &Server{Path: newSite(t, map[string]string{"README.md": strings.Repeat("#\n", 60_000)})} // 7 MB
	startSite(t, s)
	site := s.router()

	memory := func() uint64 {
		// Pools let go of what they hold the second time
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}

	synctest.Test(t, func(t *testing.T) {
		answer := httptest.NewRecorder()
		site.ServeHTTP(answer, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil))
		if answer.Code != http.StatusOK || !strings.Contains(answer.Body.String(), `id="heading-59999"`) {
			t.Fatalf("GET / = %d with %d bytes, want 200 with the page", answer.Code, answer.Body.Len())
		}
		answer = nil

		kept := memory()
		time.Sleep(time.Minute + time.Second)
		if left := memory(); left+5<<20 > kept {
			t.Errorf("the memory in use went from %d to %d kB a minute after the visit, want 7 MB less", kept>>10, left>>10)
		}
	})
}

func TestLargeMarkdownPagesHaveAnETagUpToItsLimit(t *testing.T) {
	files := map[string]string{
		"tagged/README.md":   strings.Repeat("#\n", 20_000), // 2 MB
		"untagged/README.md": strings.Repeat("#\n", 60_000), // 7 MB, over the 5 MB that get one
	}

	for _, disabled := range []bool{false, true} {
		addr := startSite(t, &Server{Path: newSite(t, files), ETagDisabled: disabled, GzipEnabled: true})

		for _, target := range []string{"/tagged/", "/tagged/README.md", "/untagged/", "/untagged/README.md"} {
			page := get(t, addr, target)
			// Git can give the templates the line ends of Windows.
			whole := strings.HasSuffix(page.body, "</html>\n") || strings.HasSuffix(page.body, "</html>\r\n")
			if page.status != http.StatusOK || !strings.Contains(page.body, `id="heading-19999"`) || !whole {
				t.Fatalf("GET %s = %d with %d bytes, want 200 with the whole page", target, page.status, len(page.body))
			}

			var want []string
			if !disabled && strings.HasPrefix(target, "/tagged/") {
				want = []string{fmt.Sprintf(`"%x"`, sha1.Sum([]byte(page.body)))}
			}
			if got := page.header.Values("ETag"); !slices.Equal(got, want) {
				t.Errorf("GET %s with ETags disabled %v has the ETags %q, want %q", target, disabled, got, want)
			}
			if got := request(t, addr, http.MethodHead, target); got.status != http.StatusOK || !slices.Equal(got.header.Values("ETag"), want) || got.body != "" {
				t.Errorf("HEAD %s = %d with the ETags %q and %d bytes, want 200 with %q alone", target, got.status, got.header.Values("ETag"), len(got.body), want)
			}
			for _, etag := range want {
				if got := get(t, addr, target, "If-None-Match: "+etag); got.status != http.StatusNotModified || got.body != "" || got.header.Get("ETag") != etag {
					t.Errorf("GET %s with its ETag = %d with %d bytes, want 304 alone", target, got.status, len(got.body))
				}
			}
		}
	}
}

func TestReadmeOfAnySizeIsReadOnlyUpToTheLimit(t *testing.T) {
	dir := newSite(t, map[string]string{"folder/README.md": "", "folder/notes.txt": "notes"})
	// The file takes no space on the disk where the file system allows that
	if err := os.Truncate(filepath.Join(dir, "folder", "README.md"), 512<<20); err != nil {
		t.Fatal(err)
	}
	addr := startSite(t, &Server{Path: dir})

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got := get(t, addr, "/folder/")
	runtime.ReadMemStats(&after)

	if got.status != http.StatusOK || !strings.Contains(got.body, `href="/folder/notes.txt"`) {
		t.Errorf("GET /folder/ = %d with %d bytes, want 200 with the files listed", got.status, len(got.body))
	}
	if used := after.TotalAlloc - before.TotalAlloc; used > 32<<20 {
		t.Errorf("GET /folder/ took %d MB of memory for a README of 512 MB, want less than 32 MB", used>>20)
	}
}

// wantLimitWarnings checks that the log has this many warnings, and that each
// one names the file and the limit.
func wantLimitWarnings(t *testing.T, logged, reason string, want int) {
	t.Helper()

	var warnings []string
	for line := range strings.Lines(logged) {
		if strings.HasPrefix(line, "[WARNING]") {
			warnings = append(warnings, line)
		}
	}

	if len(warnings) != want {
		t.Errorf("the log has %d warnings, want %d: %q", len(warnings), want, warnings)
	}
	quoted := strconv.Quote(filepath.Join("folder", "README.md"))
	wantPath := quoted[1 : len(quoted)-1]
	for _, line := range warnings {
		if !strings.Contains(line, wantPath) || !strings.Contains(line, reason) || strings.Contains(line, "/proc/self/fd/") {
			t.Errorf("the log says %q, want %q and %q without /proc/self/fd/ in it", line, wantPath, reason)
		}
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

func TestBannerLineBreaksSeparateWords(t *testing.T) {
	tests := []struct {
		name   string
		banner string
		want   string
	}{
		{
			name:   "unix newline",
			banner: "Hello\nWorld",
			want:   "<p>Hello World</p>",
		},
		{
			name:   "windows newline",
			banner: "Hello\r\nWorld",
			want:   "<p>Hello World</p>",
		},
		{
			name:   "carriage return",
			banner: "Hello\rWorld",
			want:   "<p>Hello World</p>",
		},
		{
			name:   "inline markdown across line break",
			banner: "See [docs](https://example.com)\nand *more*",
			want:   `<p>See <a href="https://example.com">docs</a> and <em>more</em></p>`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr := startSite(t, &Server{
				Path:           newSite(t, map[string]string{"notes.txt": "notes"}),
				BannerMarkdown: tt.banner,
			})

			got := get(t, addr, "/")
			if got.status != http.StatusOK {
				t.Fatalf("GET / = %d, want 200", got.status)
			}
			_, afterSection, ok := strings.Cut(got.body, `<section id="banner">`)
			if !ok {
				t.Fatalf("GET / body missing banner section\nbody: %s", got.body)
			}
			section, _, ok := strings.Cut(afterSection, "</section>")
			if !ok {
				t.Fatalf("GET / body missing closing banner section\nbody: %s", got.body)
			}
			_, afterContainer, ok := strings.Cut(section, `<div class="container">`)
			if !ok {
				t.Fatalf("GET / banner section missing container div: %q", section)
			}
			container, _, ok := strings.Cut(afterContainer, "</div>")
			if !ok {
				t.Fatalf("GET / banner section missing closing container div: %q", section)
			}
			renderedBanner := strings.TrimSpace(container)
			if renderedBanner != tt.want {
				t.Errorf("GET / banner = %q, want %q", renderedBanner, tt.want)
			}
			if strings.Contains(renderedBanner, "\r") {
				t.Errorf("GET / banner still contains carriage return: %q", renderedBanner)
			}
		})
	}
}

func TestMarkdownBusyErrorIsNotReusedByOverlappingRequests(t *testing.T) {
	t.Run("turn wait timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			oldQuickTurns := quickTurns
			quickTurns = make(chan struct{}, 1)
			quickTurns <- struct{}{}
			defer func() { quickTurns = oldQuickTurns }()

			source := []byte("# busy turn wait\n")
			settings := markdownSettings{maxBytes: 128 << 10}
			version := versionOf(source, settings)
			defer deleteVersion(version)

			firstErr := make(chan error, 1)
			go func() {
				_, release, err := markdownPageOf(source, settings)
				release()
				firstErr <- err
			}()
			synctest.Wait()

			drawnPages.Lock()
			firstPage := drawnPages.byVersion[version]
			if firstPage != nil {
				// Simulate an overlapping request still holding firstPage across keep returning.
				firstPage.users++
			}
			drawnPages.Unlock()
			if firstPage == nil {
				t.Fatal("first request did not register a page while waiting for a turn")
			}

			time.Sleep(maxTurnWait)
			synctest.Wait()
			if err := <-firstErr; !errors.Is(err, errServerBusy) {
				t.Fatalf("first markdownPageOf error = %v, want %v", err, errServerBusy)
			}

			<-quickTurns
			content, release, err := markdownPageOf(source, settings)
			if err != nil {
				t.Errorf("overlapping markdownPageOf after errServerBusy = %v, want nil", err)
			} else if !strings.Contains(string(content), "busy turn wait") {
				t.Errorf("rendered page = %q, want heading text", content)
			}

			drawnPages.Lock()
			secondPage := drawnPages.byVersion[version]
			firstPage.users--
			firstPage.drop(version)
			afterDrop := drawnPages.byVersion[version]
			drawnPages.Unlock()

			if err == nil && secondPage != nil && afterDrop != secondPage {
				t.Errorf("dropping old busy page removed replacement entry: got %p, want %p", afterDrop, secondPage)
			}
			release()
			time.Sleep(pageLife + time.Second)
		})
	})

	t.Run("oversized page while cache is full", func(t *testing.T) {
		source := []byte("# busy cache full\n")
		settings := markdownSettings{maxBytes: 128 << 10}
		version := versionOf(source, settings)
		blockerVersion := versionOf([]byte("# blocker\n"), settings)
		defer deleteVersion(version)
		defer deleteVersion(blockerVersion)

		blockerSize := int64(maxHeldInFiles+1) * settings.maxBytes
		firstPage := &markdownPage{
			draw:  func() ([]byte, error) { return nil, errServerBusy },
			users: 1,
		}
		drawnPages.Lock()
		drawnPages.byVersion[blockerVersion] = &markdownPage{size: blockerSize, users: 1}
		drawnPages.size += blockerSize
		drawnPages.byVersion[version] = firstPage
		drawnPages.Unlock()

		keepErr := firstPage.keep(version, ordinaryPage+1, nil)
		if !errors.Is(keepErr, errServerBusy) {
			t.Fatalf("keep error = %v, want %v", keepErr, errServerBusy)
		}

		drawnPages.Lock()
		if blocker := drawnPages.byVersion[blockerVersion]; blocker != nil {
			blocker.users--
			blocker.drop(blockerVersion)
		}
		drawnPages.Unlock()

		content, release, err := markdownPageOf(source, settings)
		defer release()
		if err != nil {
			t.Errorf("overlapping markdownPageOf after full-cache errServerBusy = %v, want nil", err)
		} else if !strings.Contains(string(content), "busy cache full") {
			t.Errorf("rendered page = %q, want heading text", content)
		}

		drawnPages.Lock()
		firstPage.users--
		firstPage.drop(version)
		drawnPages.Unlock()
	})
}

func TestMarkdownPanicDoesNotPoisonVersion(t *testing.T) {
	source := []byte("# panic recovery\n")
	settings := markdownSettings{maxBytes: 128 << 10}
	version := versionOf(source, settings)
	defer deleteVersion(version)

	panicked := make(chan any, 1)
	drawnPages.Lock()
	drawnPages.byVersion[version] = &markdownPage{
		draw: func() ([]byte, error) { panic("boom") },
	}
	drawnPages.Unlock()

	func() {
		defer func() { panicked <- recover() }()
		_, release, _ := markdownPageOf(source, settings)
		release()
	}()
	if got := <-panicked; got != "boom" {
		t.Fatalf("first call recovered %v, want %q", got, "boom")
	}

	var (
		content []byte
		release func()
		err     error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("second markdownPageOf after panic panicked again: %v", r)
			}
		}()
		content, release, err = markdownPageOf(source, settings)
	}()
	if release != nil {
		defer release()
	}
	if err != nil {
		t.Fatalf("second markdownPageOf after panic error = %v, want nil", err)
	}
	if !strings.Contains(string(content), "panic recovery") {
		t.Errorf("second markdownPageOf content = %q, want heading text", content)
	}
	t.Run("unrecovered panic in OnceValues closure evicts before waiters unwind", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			oldQuickTurns := quickTurns
			quickTurns = make(chan struct{}, 1)
			quickTurns <- struct{}{}
			defer func() { quickTurns = oldQuickTurns }()

			source := []byte("# panic recovery closure\n")
			settings := markdownSettings{maxBytes: 128 << 10}
			version := versionOf(source, settings)
			blockerVersion := versionOf([]byte("# panic blocker\n"), settings)
			defer deleteVersion(version)
			defer func() {
				drawnPages.Lock()
				if b := drawnPages.byVersion[blockerVersion]; b != nil {
					b.timer = nil
				}
				drawnPages.Unlock()
				deleteVersion(blockerVersion)
			}()

			// An uninitialized timer causes page.keep's cache-eviction drop to panic inside OnceValues.
			blockerSize := int64(maxHeldInFiles+1) * settings.maxBytes
			drawnPages.Lock()
			drawnPages.byVersion[blockerVersion] = &markdownPage{size: blockerSize, timer: new(time.Timer)}
			drawnPages.size += blockerSize
			drawnPages.Unlock()

			firstPanic := make(chan any, 1)
			go func() {
				defer func() { firstPanic <- recover() }()
				_, release, _ := markdownPageOf(source, settings)
				release()
			}()
			synctest.Wait()

			drawnPages.Lock()
			firstPage := drawnPages.byVersion[version]
			if firstPage != nil {
				// Simulate a concurrent waiter still holding firstPage while unwinding.
				firstPage.users++
			}
			drawnPages.Unlock()
			if firstPage == nil {
				t.Fatal("first request did not register a page while waiting for a turn")
			}

			<-quickTurns
			synctest.Wait()
			if got := <-firstPanic; got == nil {
				t.Fatal("first markdownPageOf did not panic inside OnceValues closure")
			}

			drawnPages.Lock()
			afterPanic := drawnPages.byVersion[version]
			if b := drawnPages.byVersion[blockerVersion]; b != nil {
				b.timer = nil
			}
			drawnPages.Unlock()
			deleteVersion(blockerVersion)

			if afterPanic == firstPage {
				t.Errorf("poisoned page %p remained in drawnPages.byVersion while waiter still held a reference", firstPage)
			}

			var (
				content []byte
				release func()
				err     error
			)
			func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("concurrent markdownPageOf after panic panicked again: %v", r)
					}
				}()
				content, release, err = markdownPageOf(source, settings)
			}()
			if release != nil {
				defer release()
			}
			if err != nil {
				t.Errorf("concurrent markdownPageOf after panic error = %v, want nil", err)
			} else if !strings.Contains(string(content), "panic recovery closure") {
				t.Errorf("concurrent markdownPageOf content = %q, want heading text", content)
			}

			drawnPages.Lock()
			firstPage.users--
			firstPage.drop(version)
			drawnPages.Unlock()
		})
	})
}

func TestMarkdownStaleTimerDoesNotEvictNewEntry(t *testing.T) {
	t.Run("replaced after old timer stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			source := []byte("# stale timer\n")
			settings := markdownSettings{maxBytes: 128 << 10}
			version := versionOf(source, settings)
			defer deleteVersion(version)

			_, release1, err := markdownPageOf(source, settings)
			if err != nil {
				t.Fatalf("first markdownPageOf error = %v, want nil", err)
			}
			release1()

			time.Sleep(pageLife / 2)
			drawnPages.Lock()
			firstPage := drawnPages.byVersion[version]
			if firstPage != nil {
				firstPage.drop(version)
			}
			drawnPages.Unlock()

			_, release2, err := markdownPageOf(source, settings)
			if err != nil {
				t.Fatalf("second markdownPageOf error = %v, want nil", err)
			}
			release2()

			drawnPages.Lock()
			secondPage := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if secondPage == nil || secondPage == firstPage {
				t.Fatalf("second page = %p (first = %p), want a distinct cached page", secondPage, firstPage)
			}

			// Advance past firstPage's expiration but before secondPage's expiration.
			time.Sleep(pageLife/2 + 5*time.Second)
			drawnPages.Lock()
			kept := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if kept != secondPage {
				t.Errorf("page at old timer expiry = %p, want %p", kept, secondPage)
			}

			// Advance past secondPage's expiration so its own timer still cleans it up.
			time.Sleep(pageLife / 2)
			drawnPages.Lock()
			expired := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if expired != nil {
				t.Errorf("page after new timer expiry = %p, want nil", expired)
			}
		})
	})

	t.Run("old timer callback fires after replacement", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			source := []byte("# stale timer race\n")
			settings := markdownSettings{maxBytes: 128 << 10}
			version := versionOf(source, settings)
			defer deleteVersion(version)

			_, release1, err := markdownPageOf(source, settings)
			if err != nil {
				t.Fatalf("first markdownPageOf error = %v, want nil", err)
			}
			release1()

			time.Sleep(pageLife / 2)
			// Remove firstPage from byVersion without stopping its timer so the callback
			// runs after secondPage replaces it, exercising the page.id == id guard.
			drawnPages.Lock()
			firstPage := drawnPages.byVersion[version]
			if firstPage != nil {
				drawnPages.size -= firstPage.size
				delete(drawnPages.byVersion, version)
			}
			drawnPages.Unlock()

			_, release2, err := markdownPageOf(source, settings)
			if err != nil {
				t.Fatalf("second markdownPageOf error = %v, want nil", err)
			}
			release2()

			drawnPages.Lock()
			secondPage := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if secondPage == nil || secondPage == firstPage {
				t.Fatalf("second page = %p (first = %p), want a distinct cached page", secondPage, firstPage)
			}

			time.Sleep(pageLife/2 + 5*time.Second)
			synctest.Wait()
			drawnPages.Lock()
			kept := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if kept != secondPage {
				t.Errorf("page after unstopped old timer callback fired = %p, want %p", kept, secondPage)
			}

			time.Sleep(pageLife / 2)
			synctest.Wait()
			drawnPages.Lock()
			expired := drawnPages.byVersion[version]
			drawnPages.Unlock()
			if expired != nil {
				t.Errorf("page after new timer expiry = %p, want nil", expired)
			}
		})
	})
}

func TestMarkdownBusySetsNoStore(t *testing.T) {
	for _, target := range []string{"/folder/README.md", "/folder/"} {
		t.Run(target, func(t *testing.T) {
			var logged serverLog
			s := &Server{
				Path:      newSite(t, map[string]string{"folder/README.md": "# busy " + target + "\n", "folder/notes.txt": "notes"}),
				LogOutput: &logged,
			}
			startSite(t, s)
			site := s.router()

			synctest.Test(t, func(t *testing.T) {
				oldQuickTurns := quickTurns
				quickTurns = make(chan struct{}, 1)
				quickTurns <- struct{}{}
				defer func() { quickTurns = oldQuickTurns }()

				rec := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					site.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
					close(done)
				}()
				synctest.Wait()

				time.Sleep(maxTurnWait)
				synctest.Wait()
				<-done

				if rec.Code != http.StatusOK {
					t.Errorf("GET %s status = %d, want 200", target, rec.Code)
				}
				if got := rec.Header().Get("Cache-Control"); got != "no-store" {
					t.Errorf("GET %s Cache-Control = %q, want %q", target, got, "no-store")
				}
				wantLimitWarnings(t, logged.String(), "busy", 1)
			})
		})
	}
}

func TestMarkdownReadErrorIncludesServedPath(t *testing.T) {
	var logged serverLog
	s := &Server{Path: t.TempDir(), PathPrefix: "/", LogOutput: &logged, markdownMaxBytes: 128 << 10}
	var err error
	s.templates, err = s.generateTemplates()
	if err != nil {
		t.Fatalf("generateTemplates error = %v", err)
	}

	f, err := os.CreateTemp(t.TempDir(), "fd-*.md")
	if err != nil {
		t.Fatalf("CreateTemp error = %v", err)
	}
	f.Close()

	location := filepath.Join(s.Path, "docs", "guide.md")
	rec := httptest.NewRecorder()
	s.serveMarkdown(f, location, rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/docs/guide.md", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("serveMarkdown status = %d, want 500", rec.Code)
	}
	got := logged.String()
	wantLocation := strconv.Quote(location)
	if !strings.Contains(got, wantLocation) || strings.Contains(got, "/proc/self/fd/") {
		t.Errorf("serveMarkdown logged %q, want served path %q without /proc/self/fd/", got, wantLocation)
	}
}

func TestDirectoryMarkdownWarningsIncludeServedPath(t *testing.T) {
	overLimit := "*a*" + strings.Repeat("\n", 128<<10-2)

	tests := []struct {
		name        string
		file        string
		target      string
		content     string
		permissions bool
		wantMsg     string
	}{
		{
			name:    "root over-limit render warning",
			file:    "README.md",
			target:  "/",
			content: overLimit,
			wantMsg: "unable to render markdown file",
		},
		{
			name:    "subdirectory over-limit render warning",
			file:    filepath.Join("folder", "README.md"),
			target:  "/folder/",
			content: overLimit,
			wantMsg: "unable to render markdown file",
		},
		{
			name:        "root open warning",
			file:        "README.md",
			target:      "/",
			content:     "# locked\n",
			permissions: true,
			wantMsg:     "unable to open markdown file",
		},
		{
			name:        "subdirectory open warning",
			file:        filepath.Join("folder", "README.md"),
			target:      "/folder/",
			content:     "# locked\n",
			permissions: true,
			wantMsg:     "unable to open markdown file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.permissions && (runtime.GOOS == "windows" || os.Geteuid() == 0) {
				t.Skip("file permissions are not enforced here")
			}

			var logged serverLog
			dir := newSite(t, map[string]string{tt.file: tt.content})
			fullPath := filepath.Join(dir, tt.file)
			if tt.permissions {
				if err := os.Chmod(fullPath, 0o000); err != nil {
					t.Fatalf("Chmod(%q) error = %v", fullPath, err)
				}
				t.Cleanup(func() { _ = os.Chmod(fullPath, 0o600) })
			}

			addr := startSite(t, &Server{Path: dir, LogOutput: &logged})
			get(t, addr, tt.target)

			want := tt.wantMsg + " " + strconv.Quote(fullPath)
			if got := logged.String(); !strings.Contains(got, want) {
				t.Errorf("GET %s logged %q, want %q", tt.target, got, want)
			}
		})
	}
}

func versionOf(source []byte, settings markdownSettings) markdownVersion {
	return markdownVersion{markdownSettings: settings, content: sha256.Sum256(source)}
}

func deleteVersion(version markdownVersion) {
	drawnPages.Lock()
	defer drawnPages.Unlock()
	if page := drawnPages.byVersion[version]; page != nil {
		page.users = 0
		page.drop(version)
	}
}
