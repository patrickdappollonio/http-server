package server

import (
	"html"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

func TestGetCustomCSSURL(t *testing.T) {
	tests := []struct {
		name      string
		prefix    string
		path      string
		customCSS string
		want      string
	}{
		{
			name:      "no prefix relative path",
			prefix:    "/",
			customCSS: "style.css",
			want:      "/style.css",
		},
		{
			name:      "prefix relative path",
			prefix:    "/blog/",
			customCSS: "style.css",
			want:      "/blog/style.css",
		},
		{
			name:      "prefix absolute path",
			prefix:    "/blog/",
			path:      "/",
			customCSS: "/style.css",
			want:      "/blog/style.css",
		},
		{
			name:      "root absolute path",
			prefix:    "/",
			path:      "/",
			customCSS: "/style.css",
			want:      "/style.css",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{PathPrefix: tt.prefix, Path: tt.path, CustomCSS: tt.customCSS}
			if got := s.getCustomCSSURL(); got != tt.want {
				t.Errorf("getCustomCSSURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

// reCustomStylesheet finds the link to the custom stylesheet, the last one in
// the head of a page.
var reCustomStylesheet = regexp.MustCompile(`<link rel="stylesheet" href="([^"]*)">\s*</head>`)

func TestPagesLinkToTheCustomStylesheet(t *testing.T) {
	const sheet = "body { color: teal }"

	// Windows can spell the working folder without the short names of its path,
	// so the served folder has none either.
	served, err := filepath.EvalSymlinks(newSite(t, map[string]string{
		"theme.css":          sheet,
		"assets/theme.css":   sheet,
		"assets/my page.css": sheet,
		"assets/a&b's.css":   sheet,
		"assets/50%.css":     sheet,
		"assets/a%20b.css":   sheet,
		"assets/one#1.css":   sheet,
		"assets/thème.css":   sheet,
		"README.md":          "Welcome.",
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(served))
	site := filepath.Base(served)

	tests := []struct {
		name   string
		path   string
		css    string
		prefix string
		want   string
	}{
		// A stylesheet given like these always had a working link
		{"from inside the served folder", ".", "theme.css", "/", "/theme.css"},
		{"from inside the served folder, with a dot", "./", "./assets/theme.css", "/", "/assets/theme.css"},
		{"from inside the served folder, with a path prefix", ".", "theme.css", "/blog/", "/blog/theme.css"},
		{"with a space in its name", ".", "assets/my page.css", "/", "/assets/my%20page.css"},
		{"with an ampersand and a quote in its name", ".", "assets/a&b's.css", "/", "/assets/a&b%27s.css"},
		{"with an accent in its name", ".", "assets/thème.css", "/", "/assets/th%c3%a8me.css"},
		{"with a percent sign in its name", ".", "assets/50%.css", "/", "/assets/50%25.css"},

		{"under a relative path", site, site + "/theme.css", "/", "/theme.css"},
		{"under a relative path that starts with a dot", "./" + site, "./" + site + "/theme.css", "/", "/theme.css"},
		{"under a path with a slash at its end", "./" + site + "/", site + "/theme.css", "/", "/theme.css"},
		{"under an absolute path", served, served + "/theme.css", "/", "/theme.css"},
		{"relative under an absolute path", served, site + "/assets/theme.css", "/", "/assets/theme.css"},
		{"absolute under a relative path", site, served + "/assets/theme.css", "/", "/assets/theme.css"},
		{"with steps back in its path", site, site + "/assets/..//theme.css", "/", "/theme.css"},
		{"under a relative path, with a path prefix", site, site + "/theme.css", "/blog/", "/blog/theme.css"},
		{"with a number sign in its name", site, site + "/assets/one#1.css", "/", "/assets/one%231.css"},
		{"with an encoded space in its name", site, site + "/assets/a%20b.css", "/", "/assets/a%2520b.css"},
	}

	if runtime.GOOS != "windows" {
		writeFiles(t, served, map[string]string{"assets/what?.css": sheet})
		tests = append(tests, struct{ name, path, css, prefix, want string }{
			"with a question mark in its name", site, site + "/assets/what?.css", "/", "/assets/what%3F.css",
		})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.path == "." || tt.path == "./" {
				t.Chdir(served)
			}

			addr := startSite(t, &Server{Path: tt.path, CustomCSS: tt.css, PathPrefix: tt.prefix})

			for _, page := range []string{tt.prefix, tt.prefix + "README.md"} {
				got := get(t, addr, page)
				link := reCustomStylesheet.FindStringSubmatch(got.body)
				if link == nil {
					t.Fatalf("GET %s = %d without a link to the stylesheet", page, got.status)
				}

				target := html.UnescapeString(link[1])
				if target != tt.want {
					t.Errorf("GET %s links to %q, want %q", page, target, tt.want)
				}
				if got := get(t, addr, target); got.status != http.StatusOK || got.body != sheet {
					t.Errorf("GET %s, which %s links to, = %d %q, want 200 %q", target, page, got.status, got.body, sheet)
				}
			}
		})
	}
}

func TestStylesheetOfAWholeFilesystemKeepsItsLink(t *testing.T) {
	location := filepath.ToSlash(filepath.Join(newSite(t, map[string]string{"theme.css": "body {}"}), "theme.css"))
	if runtime.GOOS == "windows" {
		t.Skip("a link can't start with the letter of a drive")
	}
	if _, err := os.ReadDir("/"); err != nil {
		t.Skipf("this user can't read the root folder: %v", err)
	}

	addr := startSite(t, &Server{Path: "/", CustomCSS: location})
	link := reCustomStylesheet.FindStringSubmatch(get(t, addr, location[:len(location)-len("theme.css")]).body)
	if link == nil || link[1] != location {
		t.Fatalf("a page links to %q, want %q", link, location)
	}
	if got := get(t, addr, location); got.status != http.StatusOK || got.body != "body {}" {
		t.Errorf("GET %s = %d %q, want 200 %q", location, got.status, got.body, "body {}")
	}
}
