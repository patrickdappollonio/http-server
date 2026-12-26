package middlewares

import (
	"cmp"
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

// HoldsToken reports whether text holds one of tokens, encoded or not.
func HoldsToken(text string, tokens []string) bool {
	for _, token := range tokens {
		if len(tokenSpans(text, token)) > 0 {
			return true
		}
	}

	return false
}

// HideTokens returns rawURL with the values of its token parameters, and every
// other place that holds one of tokens, encoded or not, replaced by REDACTED.
func HideTokens(rawURL string, tokens []string) string {
	spans := tokenParamSpans(rawURL)
	for _, token := range tokens {
		spans = append(spans, tokenSpans(rawURL, token)...)
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.start, b.start) })

	var b strings.Builder
	shown := 0
	for _, hidden := range spans {
		if hidden.start >= shown {
			b.WriteString(rawURL[shown:hidden.start])
			b.WriteString(redacted)
		}
		shown = max(shown, hidden.end)
	}
	b.WriteString(rawURL[shown:])

	return b.String()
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

// span is the part of a text from start up to end.
type span struct{ start, end int }

// tokenSpans returns the parts of text that are token, encoded or not.
func tokenSpans(text, token string) []span {
	if len(text) < len(token) {
		return nil
	}

	var spans []span
	for start := 0; ; {
		i := strings.Index(text[start:], token)
		if i < 0 {
			break
		}

		start += i + len(token)
		spans = append(spans, span{start - len(token), start})
	}

	decoded, positions := decodeFully(text)
	for start := 0; ; {
		i := strings.Index(decoded[start:], token)
		if i < 0 {
			break
		}

		start += i + len(token)
		spans = append(spans, span{positions[start-len(token)], positions[start]})
	}

	return spans
}

// decodeFully undoes the query encoding of text however many times it was
// applied. It also returns where in text each decoded byte starts, followed by
// the length of text.
func decodeFully(text string) (string, []int) {
	decoded := make([]byte, 0, len(text))
	positions := make([]int, 0, len(text)+1)

	for i := range len(text) {
		c := text[i]
		if c == '+' {
			c = ' '
		}
		decoded = append(decoded, c)
		positions = append(positions, i)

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

	return string(decoded), append(positions, len(text))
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
			urlpath := r.URL.Path
			if r.URL.Query().Encode() != "" {
				querystrings := r.URL.Query()
				for _, key := range redactedQuerystringFields {
					if _, ok := querystrings[key]; ok {
						querystrings.Set(key, redacted)
					}
				}
				urlpath = r.URL.Path + "?" + querystrings.Encode()
			}

			urlpath = EscapeLogText(HideTokens(urlpath, RequestTokens(r)))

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
