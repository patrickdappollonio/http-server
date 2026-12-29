package middlewares

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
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
	wroteHeader  bool
	isHead       bool
}

func (lrw *logResponseWriter) Header() http.Header {
	return lrw.rw.Header()
}

func (lrw *logResponseWriter) Write(p []byte) (int, error) {
	if !lrw.wroteHeader {
		lrw.wroteHeader = true
		lrw.statusCode = http.StatusOK
	}

	n, err := lrw.rw.Write(p)
	if err != nil {
		return n, fmt.Errorf("failed to write response: %w", err)
	}

	if !lrw.isHead {
		lrw.bytesWritten += int64(n)
	}
	return n, nil
}

func (lrw *logResponseWriter) WriteHeader(statusCode int) {
	if lrw.wroteHeader {
		return
	}
	if statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		lrw.rw.WriteHeader(statusCode)
		return
	}

	lrw.wroteHeader = true
	lrw.statusCode = statusCode
	lrw.rw.WriteHeader(statusCode)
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

// Tokens are the JWT tokens a request carries. A search for them needs little
// memory besides the text and the tokens, which can be as long as a URL.
type Tokens struct {
	values        []string
	path          string // see AlsoFrom
	pathNamed     []string
	pathNamedDone bool

	// The first search sorts values and fills in the rest.
	indexed     bool
	shorter     []int32 // for each value, the place of the longest other one it starts with, or -1
	headLengths []int   // lengths of the first parts of values, shortest first
}

// In reports whether text holds one of the tokens, encoded or not.
func (t *Tokens) In(text string) bool {
	return len(t.spans(text)) > 0
}

// AlsoFrom makes t hide the signed tokens after "token=" in path, the one of the
// request, wherever they appear. It does not change what In finds.
func (t *Tokens) AlsoFrom(path string) *Tokens {
	if t.path != path {
		t.path = path
		t.pathNamed = nil
		t.pathNamedDone = false
	}
	return t
}

func (t *Tokens) namedFromPath() []string {
	if !t.pathNamedDone {
		t.pathNamed = namedTokens(t.path)
		t.pathNamedDone = true
	}
	return t.pathNamed
}

// HideIn returns rawURL with the values of its token parameters, and what
// HideInPath hides, replaced by REDACTED.
func (t *Tokens) HideIn(rawURL string) string {
	path, _, hasQuery := strings.Cut(rawURL, "?")
	if !hasQuery {
		return t.HideInPath(rawURL)
	}

	hiddenPath := ""
	if path != "" {
		hiddenPath = t.HideInPath(path)
	}
	query := rawURL[len(path):]
	return hiddenPath + hide(query, append(tokenParamSpans(query), t.with(t.namedFromPath()).spans(query)...))
}

// HideInPath returns path with every copy of one of the tokens, and of every
// signed token after "token=" in it or in the path given to AlsoFrom, encoded
// or not, replaced by REDACTED.
func (t *Tokens) HideInPath(path string) string {
	var named []string
	if path == t.path {
		named = t.namedFromPath()
	} else {
		named = namedTokens(path)
		if !strings.Contains(path, t.path) {
			named = append(named, t.namedFromPath()...)
		}
	}

	return hide(path, t.with(named).spans(path))
}

// with returns the tokens together with others.
func (t *Tokens) with(others []string) *Tokens {
	if len(others) == 0 {
		return t
	}

	return &Tokens{values: slices.Concat(others, t.values)}
}

// hide returns text with each of spans replaced by REDACTED.
func hide(text string, spans []span) string {
	var b strings.Builder
	shown := 0
	for _, hidden := range joined(spans) {
		b.WriteString(text[shown:hidden.start])
		b.WriteString(redacted)
		shown = hidden.end
	}
	if shown == 0 {
		return text
	}
	b.WriteString(text[shown:])

	return b.String()
}

// joined returns spans in order, each group that overlaps as a single one.
func joined(spans []span) []span {
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })

	kept := spans[:0]
	for _, next := range spans {
		if last := len(kept) - 1; last >= 0 && next.start < kept[last].end {
			kept[last].end = max(kept[last].end, next.end)
			continue
		}
		kept = append(kept, next)
	}

	return kept
}

// spans returns the parts of text that are a token, as it is or fully decoded.
func (t *Tokens) spans(text string) []span {
	spans := t.find(text)
	if !strings.ContainsAny(text, "%+") {
		return spans
	}

	decoded, _ := decodeFully(make([]byte, 0, len(text)), text, nil)
	inDecoded := joined(t.find(string(decoded)))
	if len(inDecoded) == 0 {
		return spans
	}

	edges := make([]int, 0, 2*len(inDecoded))
	for _, found := range inDecoded {
		edges = append(edges, found.start, found.end)
	}

	_, places := decodeFully(decoded, text, edges)
	for i := 0; i < len(places); i += 2 {
		spans = append(spans, span{places[i], places[i+1]})
	}

	return spans
}

// find returns the parts of text that are a token. A token has two dots, so
// one can only be around two dots that follow each other.
func (t *Tokens) find(text string) []span {
	if len(t.values) == 0 {
		return nil
	}
	if !t.indexed {
		t.index()
	}

	var spans []span
	start, first := 0, nextDot(text, 0)
	for first < len(text) {
		second := nextDot(text, first+1)
		if second == len(text) {
			break
		}

		if found := t.around(text[:nextDot(text, second+1)], start, first); found.end > 0 {
			spans = append(spans, found)
		}
		start, first = first+1, second
	}

	return spans
}

// around returns the part of text covered by the tokens that begin at start or
// later and have their first dot at dot, or an empty span if there are none.
func (t *Tokens) around(text string, start, dot int) span {
	var covered span
	for _, length := range t.headLengths {
		begin := dot - length
		if begin < start {
			break
		}
		if size := t.longestStart(text[begin:]); size > 0 {
			covered = span{begin, max(covered.end, begin+size)}
		}
	}

	return covered
}

// nextDot returns the place of the first dot in text at from or later, or the
// length of text.
func nextDot(text string, from int) int {
	if at := strings.IndexByte(text[from:], '.'); at >= 0 {
		return from + at
	}

	return len(text)
}

// longestStart returns the length of the longest token text starts with, or 0.
func (t *Tokens) longestStart(text string) int {
	next, exact := slices.BinarySearch(t.values, text)
	if exact {
		return len(text)
	}

	if at := t.startOf(text, next-1); at >= 0 {
		return len(t.values[at])
	}

	return 0
}

// startOf returns the place of the longest value text starts with, or -1. The
// value at last is the last one that sorts before text.
func (t *Tokens) startOf(text string, last int) int {
	for last >= 0 && !strings.HasPrefix(text, t.values[last]) {
		last = int(t.shorter[last])
	}

	return last
}

func (t *Tokens) index() {
	slices.Sort(t.values)
	t.values = slices.Compact(t.values)

	t.shorter = make([]int32, len(t.values))
	t.headLengths = make([]int, 0, len(t.values))
	for i, token := range t.values {
		t.shorter[i] = int32(t.startOf(token, i-1)) //nolint:gosec // tokens fit in the 1 MiB request header limit
		t.headLengths = append(t.headLengths, nextDot(token, 0))
	}

	slices.Sort(t.headLengths)
	t.headLengths = slices.Compact(t.headLengths)
	t.indexed = true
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

// outsideTokens reports whether r is no character of a signed token.
func outsideTokens(r rune) bool {
	switch {
	case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z', '0' <= r && r <= '9', r == '-', r == '_', r == '.':
		return false
	}

	return true
}

// namedTokens returns the signed tokens after the first "token=" in path, as it
// is and fully decoded.
func namedTokens(path string) []string {
	const name = TokenParam + "="

	if !strings.Contains(path, "%") {
		_, after, _ := strings.Cut(path, name)
		return signedTokens(after)
	}

	decoded, _ := decodeFully(make([]byte, 0, len(path)), path, nil)
	at := bytes.Index(decoded, []byte(name))
	if at < 0 {
		return nil
	}
	inDecoded := signedTokens(string(decoded[at:]))

	_, places := decodeFully(decoded, path, []int{at})
	return append(inDecoded, signedTokens(path[places[0]:])...)
}

// signedTokens returns the signed tokens in text, whatever is around them, each
// with all the text that can be part of its signature.
func signedTokens(text string) []string {
	var tokens []string
	last, start := "", -1 // tokens of one site often share their first part
	for run := range strings.FieldsFuncSeq(text, outsideTokens) {
		for {
			header, rest, _ := strings.Cut(run, ".")
			payload, signature, found := strings.Cut(rest, ".")
			if !found {
				break
			}

			if header != last {
				last, start = header, headerStart(header)
			}

			// No base64 text leaves one character over after groups of four.
			if start >= 0 && len(payload)%4 != 1 {
				end := len(run) - len(signature) + nextDot(signature, 0)
				tokens = append(tokens, run[start:end])
			}
			run = rest
		}
	}

	return tokens
}

// headerStart returns the place in text where the first part of a signed token
// starts that ends where text ends, or -1.
func headerStart(text string) int {
	// Every four characters are three bytes, so the bytes depend on where the
	// first four start.
	for start := range min(4, len(text)) {
		header, err := base64.RawURLEncoding.DecodeString(text[start:])
		if err != nil {
			continue
		}

		object := objectStart(header)
		if object < 0 {
			continue
		}

		// Blank bytes before the object can be part of the token.
		blank := len(bytes.TrimRight(header[:object], " \t\r\n"))
		groups := (blank + 2) / 3
		start += 4 * groups
		if 3*groups <= object && hasTokenShape(text[start:]+"..") {
			return start
		}
	}

	return -1
}

// objectStart returns the place of the only brace that can start a JSON object
// that ends where text ends, or -1.
func objectStart(text []byte) int {
	depth, quoted := 0, false
	for i := len(text) - 1; i >= 0; i-- {
		switch text[i] {
		case '"':
			backslashes := i - len(bytes.TrimRight(text[:i], `\`))
			if backslashes%2 == 0 {
				quoted = !quoted
			}
		case '}':
			if !quoted {
				depth++
			}
		case '{':
			if quoted {
				continue
			}
			depth--
			if depth <= 0 {
				return i
			}
		}
	}

	return -1
}

// span is the part of a text from start up to end.
type span struct{ start, end int }

// FullyDecoded returns text with its query encoding undone however many times it
// was applied. What does not decode stays as it is written.
func FullyDecoded(text string) string {
	decoded, _ := decodeFully(make([]byte, 0, len(text)), text, nil)
	return string(decoded)
}

// decodeFully undoes the query encoding of text however many times it was
// applied, and writes the result over buffer. It also returns where in text
// the decoded bytes at edges, which are in order, start.
func decodeFully(buffer []byte, text string, edges []int) ([]byte, []int) {
	decoded, places := buffer[:0], make([]int, len(edges))
	placed := 0

	for i := range len(text) {
		for placed < len(edges) && edges[placed] == len(decoded) {
			places[placed] = i
			placed++
		}

		c := text[i]
		if c == '+' {
			c = ' '
		}
		decoded = append(decoded, c)

		// A decoded byte can complete another escape sequence.
		for n := len(decoded) - 3; n >= 0 && decoded[n] == '%'; n = len(decoded) - 3 {
			b, err := strconv.ParseUint(string(decoded[n+1:]), 16, 8)
			if err != nil {
				break
			}

			decoded = append(decoded[:n], byte(b))
			for placed > 0 && edges[placed-1] > n {
				placed--
			}
		}
	}

	for ; placed < len(edges); placed++ {
		places[placed] = len(text)
	}

	return decoded, places
}

// MaxQueryParams is the exclusive upper bound on query parameters accepted and logged per request.
const MaxQueryParams = 10000

// HasTooManyQueryParams reports whether rawQuery has at least MaxQueryParams
// ampersand-separated parameters.
func HasTooManyQueryParams(rawQuery string) bool {
	if len(rawQuery) < MaxQueryParams-1 {
		return false
	}
	remaining := rawQuery
	for range MaxQueryParams - 1 {
		idx := strings.IndexByte(remaining, '&')
		if idx < 0 {
			return false
		}
		remaining = remaining[idx+1:]
	}
	return true
}

// LogRequest middleware
func LogRequest(output io.Writer, format string, redactedQuerystringFields ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()

			// Wrap the response writer
			lrw := &logResponseWriter{
				rw:     w,
				isHead: r.Method == http.MethodHead,
			}

			// Call the next middleware or handler
			next.ServeHTTP(lrw, r)

			// Log the request after all middlewares have completed
			tokens := RequestTokens(r).AlsoFrom(r.URL.Path)
			urlpath := tokens.HideInPath(r.URL.Path)
			if r.URL.RawQuery != "" && !HasTooManyQueryParams(r.URL.RawQuery) {
				if querystrings := r.URL.Query(); len(querystrings) > 0 {
					for _, key := range redactedQuerystringFields {
						if _, ok := querystrings[key]; ok {
							querystrings.Set(key, redacted)
						}
					}
					urlpath += tokens.HideIn("?" + querystrings.Encode())
				}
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
