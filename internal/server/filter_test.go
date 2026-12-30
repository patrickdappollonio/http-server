package server

import (
	"sync"
	"testing"
)

func Test_isFiltered(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		filename     string
		configPrefix string
		prefix       []string
		suffix       []string
		match        []string
		want         bool
	}{
		{
			name:     "match prefix",
			filename: "test.txt",
			prefix:   []string{"test"},
			want:     true,
		},
		{
			name:     "match suffix",
			filename: "test.txt",
			suffix:   []string{".txt"},
			want:     true,
		},
		{
			name:     "exact match",
			filename: "test.txt",
			match:    []string{"test.txt"},
			want:     true,
		},
		{
			name:     "no exact nor partial match",
			filename: "test.txt",
			prefix:   []string{"test2"},
			suffix:   []string{".txt2"},
			match:    []string{"test.txt2"},
			want:     false,
		},
		{
			name:         "config prefix matches case-insensitively",
			filename:     ".HTTP-SERVER.yaml",
			configPrefix: ".http-server",
			want:         true,
		},
		{
			name:     "built-in redirections file matches case-insensitively",
			filename: "_REDIRECTIONS",
			want:     true,
		},
		{
			name:     "unicode long s folds to s",
			filename: "_redirect\u017f",
			want:     true,
		},
		{
			name:     "zero-value server allows ordinary file",
			filename: "index.html",
			want:     false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			s := &Server{
				ConfigFilePrefix:  tt.configPrefix,
				forbiddenPrefixes: tt.prefix,
				forbiddenSuffixes: tt.suffix,
				forbiddenMatches:  tt.match,
			}
			if got := s.isFiltered(tt.filename); got != tt.want {
				t.Errorf("isFiltered(%q) = %v, want %v", tt.filename, got, tt.want)
			}
		})
	}
}

func TestIsFilteredDoesNotMutateBackingSlices(t *testing.T) {
	t.Parallel()

	prefixBacking := []string{"secret-", "sentinel-prefix"}
	suffixBacking := []string{".secret", "sentinel-suffix"}
	matchBacking := []string{"private.txt", "sentinel-match", "sentinel-match-2"}

	s := &Server{
		ConfigFilePrefix:  ".http-server",
		forbiddenPrefixes: prefixBacking[:1],
		forbiddenSuffixes: suffixBacking[:1],
		forbiddenMatches:  matchBacking[:1],
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				if s.isFiltered("public.txt") {
					t.Errorf("isFiltered(%q) = true, want false", "public.txt")
					return
				}
			}
		})
	}
	wg.Wait()

	if prefixBacking[1] != "sentinel-prefix" {
		t.Errorf("forbiddenPrefixes backing[1] = %q, want %q", prefixBacking[1], "sentinel-prefix")
	}
	if suffixBacking[1] != "sentinel-suffix" {
		t.Errorf("forbiddenSuffixes backing[1] = %q, want %q", suffixBacking[1], "sentinel-suffix")
	}
	if matchBacking[1] != "sentinel-match" || matchBacking[2] != "sentinel-match-2" {
		t.Errorf("forbiddenMatches backing[1:] = %q, want [%q %q]", matchBacking[1:], "sentinel-match", "sentinel-match-2")
	}
}
