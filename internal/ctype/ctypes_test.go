package ctype

import "testing"

func Test_getContentTypeForExtension(t *testing.T) {
	tests := []struct {
		filename string
		want     string
	}{
		{
			filename: ".css",
			want:     "text/css",
		},
		{
			filename: ".html",
			want:     "text/html",
		},
		{
			filename: ".js",
			want:     "text/javascript",
		},
		{
			filename: ".json",
			want:     "application/json",
		},
		{
			filename: ".jpg",
			want:     "image/jpeg",
		},
		{
			filename: ".jpeg",
			want:     "image/jpeg",
		},
		{
			filename: ".png",
			want:     "image/png",
		},
		{
			filename: ".svg",
			want:     "image/svg+xml",
		},
		{
			filename: ".gif",
			want:     "image/gif",
		},
		{
			filename: ".webp",
			want:     "image/webp",
		},
		{
			filename: "Makefile",
			want:     "text/x-makefile",
		},
		{
			filename: ".wasm",
			want:     "application/wasm",
		},
		{
			filename: "STYLE.CSS",
			want:     "text/css",
		},
		{
			filename: "Photo.JPG",
			want:     "image/jpeg",
		},
	}
	for _, tt := range tests {
		t.Run(tt.filename, func(t *testing.T) {
			if got := GetContentTypeForFilename(tt.filename); got != tt.want {
				t.Errorf("getContentTypeForFilename() filename: %q -- got: %q, want %q", tt.filename, got, tt.want)
			}
		})
	}
}

func Test_findNoDuplicatesInContentTypes(t *testing.T) {
	seenExt := map[string]bool{}
	seenFilenames := map[string]bool{}

	for _, ct := range ctypes {
		for _, ext := range ct.Extension {
			if seenExt[ext] {
				t.Errorf("duplicate extension: %s", ext)
			}
			seenExt[ext] = true
		}

		for _, name := range ct.ExactNames {
			if seenFilenames[name] {
				t.Errorf("duplicate filename: %s", name)
			}
			seenFilenames[name] = true
		}
	}
}

func TestIsText(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		contentType string
		want        bool
	}{
		{name: "plain text", contentType: "text/plain", want: true},
		{name: "text with charset parameter", contentType: "text/html; charset=utf-8", want: true},
		{name: "uppercase text with spaces", contentType: "  TEXT/CSS ; charset=UTF-8 ", want: true},
		{name: "svg plus xml", contentType: "image/svg+xml", want: true},
		{name: "xhtml plus xml", contentType: "application/xhtml+xml; charset=utf-8", want: true},
		{name: "ld plus json", contentType: "application/ld+json", want: true},
		{name: "json", contentType: "application/json", want: true},
		{name: "json5", contentType: "application/json5", want: true},
		{name: "xml", contentType: "application/xml", want: true},
		{name: "xml dtd", contentType: "application/xml-dtd", want: true},
		{name: "javascript", contentType: "application/javascript", want: true},
		{name: "x-javascript", contentType: "application/x-javascript", want: true},
		{name: "ecmascript", contentType: "application/ecmascript", want: true},
		{name: "yaml", contentType: "application/yaml", want: true},
		{name: "x-yaml", contentType: "application/x-yaml", want: true},
		{name: "toml", contentType: "application/toml", want: true},
		{name: "sql", contentType: "application/sql", want: true},
		{name: "sh", contentType: "application/x-sh", want: true},
		{name: "shellscript", contentType: "application/x-shellscript", want: true},
		{name: "perl", contentType: "application/x-perl", want: true},
		{name: "ruby", contentType: "application/x-ruby", want: true},
		{name: "dart", contentType: "application/dart", want: true},
		{name: "tex", contentType: "application/x-tex", want: true},
		{name: "bibtex", contentType: "application/x-bibtex", want: true},
		{name: "subrip", contentType: "application/x-subrip", want: true},
		{name: "pem file", contentType: "application/x-pem-file", want: true},
		{name: "png binary", contentType: "image/png", want: false},
		{name: "pdf binary", contentType: "application/pdf", want: false},
		{name: "octet stream", contentType: "application/octet-stream", want: false},
		{name: "woff2 font", contentType: "font/woff2", want: false},
		{name: "wasm binary", contentType: "application/wasm", want: false},
		{name: "zip binary", contentType: "application/zip", want: false},
		{name: "x509 cert", contentType: "application/x-x509-ca-cert", want: false},
		{name: "empty string", contentType: "", want: false},
		{name: "missing subtype", contentType: "text", want: false},
		{name: "missing subtype after slash", contentType: "text/", want: false},
		{name: "trailing semicolon", contentType: "text/plain;", want: true},
		{name: "invalid media parameter", contentType: "text/plain; badparam", want: false},
		{name: "duplicate differing parameter", contentType: "text/plain; charset=utf-8; charset=latin1", want: false},
		{name: "unterminated quoted parameter", contentType: `text/plain; charset="utf-8`, want: false},
		{name: "extra slash", contentType: "text/plain/extra", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsText(tt.contentType); got != tt.want {
				t.Errorf("IsText(%q) = %v, want %v", tt.contentType, got, tt.want)
			}
		})
	}
}
