package middlewares

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// redacted stands in log lines for the values they hide.
const redacted = "REDACTED"

type logResponseWriter struct {
	rw           http.ResponseWriter
	statusCode   int
	bytesWritten int64
}

func (lrw *logResponseWriter) Header() http.Header {
	return lrw.rw.Header()
}

func (lrw *logResponseWriter) Write(p []byte) (int, error) {
	n, err := lrw.rw.Write(p)
	if err != nil {
		return n, fmt.Errorf("failed to write response: %w", err)
	}

	lrw.bytesWritten += int64(n)
	return n, nil
}

func (lrw *logResponseWriter) WriteHeader(statusCode int) {
	lrw.rw.WriteHeader(statusCode)
	lrw.statusCode = statusCode
}

// EscapeLogText returns text with invalid UTF-8 bytes and every character that
// is not visible written as escape sequences such as \n, \u202e or \xff.
// Spaces, visible text in any script, and backslashes stay as they are.
func EscapeLogText(text string) string {
	var b strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, `\x%02x`, text[i])
		case isInvisible(r):
			quoted := strconv.QuoteRuneToASCII(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		default:
			b.WriteRune(r)
		}

		i += size
	}

	return b.String()
}

// isInvisible reports whether r has no visible form of its own. Unicode files
// some of these, such as variation selectors, under marks and letters.
func isInvisible(r rune) bool {
	return !unicode.IsGraphic(r) ||
		unicode.In(r, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector)
}

// Tokens are the JWT tokens a request carries. A search for them reads the
// text once, however many tokens there are.
type Tokens struct {
	values []string
	nodes  []tokenNode // trie of values, built by the first search
}

// tokenNode is a node of the trie that a search walks one byte at a time.
type tokenNode struct {
	char           byte
	child, sibling int32 // first child and next sibling, 0 for none
	fallback       int32 // node of the longest proper suffix of this node's text in the trie
	longest        int32 // length of the longest token that ends here, 0 for none
}

// In reports whether text holds one of the tokens, encoded or not.
func (t *Tokens) In(text string) bool {
	return len(t.spans(text)) > 0
}

// HideIn returns rawURL with the values of its token parameters, every copy of
// one of the tokens, and what HideInPath hides in its path replaced by REDACTED.
func (t *Tokens) HideIn(rawURL string) string {
	path, _, hasQuery := strings.Cut(rawURL, "?")
	if !hasQuery {
		return t.HideInPath(rawURL)
	}

	query := rawURL[len(path):]
	return t.HideInPath(path) + hide(query, append(tokenParamSpans(query), t.spans(query)...))
}

// HideInPath returns path with every copy of one of the tokens, and every
// signed token after "token=", encoded or not, replaced by REDACTED.
func (t *Tokens) HideInPath(path string) string {
	return hide(path, append(namedTokenSpans(path), t.spans(path)...))
}

// hide returns text with each of spans replaced by REDACTED.
func hide(text string, spans []span) string {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })

	var b strings.Builder
	shown := 0
	for _, hidden := range spans {
		if hidden.start >= shown {
			b.WriteString(text[shown:hidden.start])
			b.WriteString(redacted)
		}
		shown = max(shown, hidden.end)
	}
	b.WriteString(text[shown:])

	return b.String()
}

// spans returns the parts of text that are a token, encoded or not.
func (t *Tokens) spans(text string) []span {
	if len(t.values) == 0 {
		return nil
	}
	if t.nodes == nil {
		t.build()
	}

	spans := t.find(text)
	if decoded, positions := decodeFully(text); decoded != text {
		for _, found := range t.find(decoded) {
			spans = append(spans, span{int(positions[found.start]), int(positions[found.end])})
		}
	}

	return spans
}

// find returns, for each place in text where a token ends, the longest token
// that ends there.
func (t *Tokens) find(text string) []span {
	var spans []span
	at := int32(0)
	for i := range len(text) {
		at = t.step(at, text[i])
		if length := int(t.nodes[at].longest); length > 0 {
			spans = append(spans, span{i + 1 - length, i + 1})
		}
	}

	return spans
}

// step returns the node that char leads to from node at: the one of the
// longest suffix of the text read so far that the trie holds.
func (t *Tokens) step(at int32, char byte) int32 {
	for {
		if next := t.childOf(at, char); next != 0 || at == 0 {
			return next
		}
		at = t.nodes[at].fallback
	}
}

func (t *Tokens) childOf(at int32, char byte) int32 {
	for next := t.nodes[at].child; next != 0; next = t.nodes[next].sibling {
		if t.nodes[next].char == char {
			return next
		}
	}

	return 0
}

func (t *Tokens) build() {
	// Each byte of the tokens adds at most one node to the root.
	size := 1
	for _, token := range t.values {
		size += len(token)
	}

	t.nodes = make([]tokenNode, 1, size)
	for _, token := range t.values {
		at := int32(0)
		for i := range len(token) {
			next := t.childOf(at, token[i])
			if next == 0 {
				next = int32(len(t.nodes)) //nolint:gosec // tokens fit in the 1 MiB request header limit
				t.nodes = append(t.nodes, tokenNode{char: token[i], sibling: t.nodes[at].child})
				t.nodes[at].child = next
			}
			at = next
		}
		t.nodes[at].longest = int32(len(token)) //nolint:gosec // tokens fit in the 1 MiB request header limit
	}

	// Breadth first: a fallback is nearer the root than its node, so it is
	// complete when the node needs it.
	for queue := []int32{0}; len(queue) > 0; queue = queue[1:] {
		at := queue[0]
		for next := t.nodes[at].child; next != 0; next = t.nodes[next].sibling {
			node := &t.nodes[next]
			if at != 0 {
				node.fallback = t.step(t.nodes[at].fallback, node.char)
			}
			node.longest = max(node.longest, t.nodes[node.fallback].longest)
			queue = append(queue, next)
		}
	}
}

// tokenParamSpans returns the values of the token parameters in the query of
// rawURL.
func tokenParamSpans(rawURL string) []span {
	start := strings.Index(rawURL, "?") + 1
	if start == 0 {
		return nil
	}

	var spans []span
	for pair := range strings.SplitSeq(rawURL[start:], "&") {
		end := start + len(pair)
		if _, value, _ := strings.Cut(pair, "="); value != "" && IsTokenParam(pair) {
			spans = append(spans, span{end - len(value), end})
		}
		start = end + 1
	}

	return spans
}

// tokenCharacters matches the characters a signed token is made of.
var tokenCharacters = regexp.MustCompile(`^[A-Za-z0-9._-]*`)

// namedTokenSpans returns the values after "token=" in path, encoded or not,
// that have the shape of a signed token.
func namedTokenSpans(path string) []span {
	const name = TokenParam + "="
	decoded, positions := decodeFully(path)

	var spans []span
	for end := 0; ; {
		at := strings.Index(decoded[end:], name)
		if at < 0 {
			return spans
		}

		start := end + at + len(name)
		value := tokenCharacters.FindString(decoded[start:])
		end = start + len(value)
		if hasTokenShape(value) {
			spans = append(spans, span{int(positions[start]), int(positions[end])})
		}
	}
}

// span is the part of a text from start up to end.
type span struct{ start, end int }

// decodeFully undoes the query encoding of text however many times it was
// applied. It also returns where in text each decoded byte starts, followed by
// the length of text.
func decodeFully(text string) (string, []int32) {
	decoded := make([]byte, 0, len(text))
	positions := make([]int32, 0, len(text)+1)

	for i := range len(text) {
		c := text[i]
		if c == '+' {
			c = ' '
		}
		decoded = append(decoded, c)
		positions = append(positions, int32(i)) //nolint:gosec // URLs fit in the 1 MiB request header limit

		// A decoded byte can complete another escape sequence.
		for n := len(decoded) - 3; n >= 0 && decoded[n] == '%'; n = len(decoded) - 3 {
			b, err := strconv.ParseUint(string(decoded[n+1:]), 16, 8)
			if err != nil {
				break
			}

			decoded = append(decoded[:n], byte(b))
			positions = positions[:n+1]
		}
	}

	return string(decoded), append(positions, int32(len(text))) //nolint:gosec // URLs fit in the 1 MiB request header limit
}

// LogRequest middleware
func LogRequest(output io.Writer, format string, redactedQuerystringFields ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Wrap the response writer
			lrw := &logResponseWriter{
				rw: w,
			}

			// Call the next middleware or handler
			next.ServeHTTP(lrw, r)

			// Log the request after all middlewares have completed
			tokens := RequestTokens(r)
			urlpath := tokens.HideInPath(r.URL.Path)
			if r.URL.Query().Encode() != "" {
				querystrings := r.URL.Query()
				for _, key := range redactedQuerystringFields {
					if _, ok := querystrings[key]; ok {
						querystrings.Set(key, redacted)
					}
				}
				urlpath += tokens.HideIn("?" + querystrings.Encode())
			}

			urlpath = EscapeLogText(urlpath)

			// Get the status code or 200
			statusCode := lrw.statusCode
			if statusCode == 0 {
				statusCode = http.StatusOK
			}

			// Log the request details
			s := strings.NewReplacer(
				"{http_method}", r.Method,
				"{url}", urlpath,
				"{proto}", r.Proto,
				"{status_code}", strconv.Itoa(statusCode),
				"{status_text}", http.StatusText(statusCode),
				"{duration}", time.Since(start).String(),
				"{bytes_written}", strconv.FormatInt(lrw.bytesWritten, 10),
			).Replace(format)

			fmt.Fprintln(output, s)
		})
	}
}
