package server

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// forbiddenMatches is a list of filenames that are forbidden to be served.
// This list is used to prevent sensitive files from being
// served.
var forbiddenMatches = []string{
	"_redirects",
	redirectionsPath,
}

// forbiddenPrefixes and forbiddenSuffixes are a list of prefixes that are
// forbidden to be served. This list is used to prevent sensitive
// files from being served.
var (
	forbiddenPrefixes = []string{}
	forbiddenSuffixes = []string{}
)

// foldCase makes names that differ only in letter case equal. Going through
// upper case covers letters with two lower case forms, such as "s" and "ſ".
func foldCase(name string) string {
	hasUpper := false
	for i := range len(name) {
		b := name[i]
		if b >= utf8.RuneSelf {
			return strings.ToLower(strings.ToUpper(name))
		}
		if 'A' <= b && b <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return name
	}
	return strings.ToLower(name)
}

// isFiltered returns true if the filename is forbidden to be served, in any
// letter case.
func (s *Server) isFiltered(filename string) bool {
	folded := foldCase(filename)

	hasPrefix := func(p string) bool { return p != "" && strings.HasPrefix(folded, foldCase(p)) }
	if hasPrefix(s.ConfigFilePrefix) ||
		slices.ContainsFunc(s.forbiddenPrefixes, hasPrefix) ||
		slices.ContainsFunc(forbiddenPrefixes, hasPrefix) {
		return true
	}

	hasSuffix := func(suffix string) bool { return suffix != "" && strings.HasSuffix(folded, foldCase(suffix)) }
	if slices.ContainsFunc(s.forbiddenSuffixes, hasSuffix) ||
		slices.ContainsFunc(forbiddenSuffixes, hasSuffix) {
		return true
	}

	matches := func(m string) bool { return m != "" && folded == foldCase(m) }
	return slices.ContainsFunc(s.forbiddenMatches, matches) ||
		slices.ContainsFunc(forbiddenMatches, matches)
}
