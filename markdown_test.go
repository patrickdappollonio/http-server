package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMarkdownHTMLNeedsItsSetting(t *testing.T) {
	const (
		page = "Welcome <kbd>visitor</kbd>.\n\n> [!NOTE]\n> Read *this*.\n"
		html = "Welcome <kbd>visitor</kbd>."
	)

	bin := settingsBuild(t)

	tests := []struct {
		name    string
		file    string
		env     []string
		args    []string
		allowed bool
	}{
		{name: "nothing set"},
		{name: "the flag", args: []string{"--markdown-allow-html"}, allowed: true},
		{name: "the environment", env: []string{"MARKDOWN_ALLOW_HTML=true"}, allowed: true},
		{name: "the prefixed environment", env: []string{"FILE_SERVER_MARKDOWN_ALLOW_HTML=yes"}, allowed: true},
		{name: "the settings file", file: "markdown-allow-html: true\n", allowed: true},
		{name: "the flag turning off the settings file", file: "markdown-allow-html: true\n", args: []string{"--markdown-allow-html=false"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := settingsRun{
				Files: map[string]string{
					"README.md":         page,
					"notes.md":          page,
					".http-server.yaml": "render-all-markdown: true\n" + tt.file,
				},
				Env:  tt.env,
				Args: tt.args,
			}.start(t, bin)
			s.serving(t)

			for _, target := range []string{"/", "/README.md", "/notes.md"} {
				got := s.get(t, target, "", "", "")
				if got.Status != http.StatusOK || !strings.Contains(got.Body, "Read <em>this</em>.") {
					t.Fatalf("GET %s = %d %q, want the page rendered", target, got.Status, got.Body)
				}
				if has := strings.Contains(got.Body, html); has != tt.allowed {
					t.Errorf("GET %s contains the raw HTML = %v, want %v", target, has, tt.allowed)
				}
			}
		})
	}
}

func TestStartupSaysWhenMarkdownRenders(t *testing.T) {
	bin := settingsBuild(t)

	const (
		rendered = "Welcome <em>visitor</em>."
		all      = "All markdown file rendering enabled"
		off      = "Markdown rendering disabled"
		named    = "README.md, README.markdown, readme.md, readme.markdown, index.md, index.markdown"
		first    = "Markdown rendering before directory listing enabled"
		html     = "Raw HTML in rendered markdown enabled"
	)

	tests := []struct {
		name   string
		args   []string
		says   []string
		silent []string
		readme bool
		notes  bool
	}{
		{name: "defaults", says: []string{named}, silent: []string{all, off, first, html}, readme: true},
		{name: "directory listing disabled", args: []string{"--disable-directory-listing"}, says: []string{"Directory listing disabled\n", named}, silent: []string{off}, readme: true},
		{name: "every page", args: []string{"--disable-directory-listing", "--render-all-markdown"}, says: []string{"Directory listing disabled\n", all}, silent: []string{named, off}, readme: true, notes: true},
		{name: "raw HTML", args: []string{"--markdown-allow-html"}, says: []string{named, html}, silent: []string{off}, readme: true},
		{
			name:   "markdown disabled over everything else",
			args:   []string{"--disable-markdown", "--render-all-markdown", "--markdown-before-dir", "--markdown-allow-html"},
			says:   []string{off},
			silent: []string{all, named, first, html},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := settingsRun{
				Files: map[string]string{"README.md": "Welcome *visitor*.\n", "notes.md": "Welcome *visitor*.\n"},
				Args:  tt.args,
			}.start(t, bin)
			s.serving(t)

			for target, want := range map[string]bool{"/README.md": tt.readme, "/notes.md": tt.notes} {
				if got := strings.Contains(s.get(t, target, "", "", "").Body, rendered); got != want {
					t.Errorf("GET %s rendered = %v, want %v", target, got, want)
				}
			}

			out := s.output()
			settingsExpectContains(t, out, tt.says...)
			settingsExpectAbsent(t, out, tt.silent...)
		})
	}
}

func TestLoadedSettingsFileStaysHiddenUnderOtherNames(t *testing.T) {
	const secret = "# keep private"

	s := settingsRun{
		Files: map[string]string{
			".http-server.yaml": "render-all-markdown: true\n" + secret + "\n",
			"docs/copy.txt":     "public",
		},
		Setup: func(t *testing.T, dir string) {
			for _, name := range []string{"shared.txt", "docs/shared.yaml", "docs/README.md"} {
				if err := os.Link(filepath.Join(dir, ".http-server.yaml"), filepath.Join(dir, filepath.FromSlash(name))); err != nil {
					t.Skipf("hard links are not available: %v", err)
				}
			}
		},
	}.start(t, settingsBuild(t))
	s.serving(t)

	for _, target := range []string{"/.http-server.yaml", "/shared.txt", "/docs/shared.yaml", "/docs/README.md"} {
		if got := s.get(t, target, "", "", ""); got.Status != http.StatusNotFound || strings.Contains(got.Body, "keep private") {
			t.Errorf("GET %s = %d %q, want 404", target, got.Status, got.Body)
		}
	}

	for target, want := range map[string]string{
		"/?output=plain-list":      "docs/\nhello.txt\n",
		"/docs/?output=plain-list": "copy.txt\n",
	} {
		if got := s.get(t, target, "", "", ""); got.Body != want {
			t.Errorf("GET %s lists %q, want %q", target, got.Body, want)
		}
	}
	if got := s.get(t, "/docs/", "", "", ""); got.Status != http.StatusOK || strings.Contains(got.Body, "keep private") {
		t.Errorf("GET /docs/ = %d %q, want a listing without the settings", got.Status, got.Body)
	}
}
