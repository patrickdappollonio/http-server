package middlewares

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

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

// EscapeLogText returns text with every control character written as an
// escape sequence such as \n or \x1b, so text from a request cannot start a
// new log line or drive a terminal.
func EscapeLogText(text string) string {
	if !strings.ContainsFunc(text, unicode.IsControl) {
		return text
	}

	var b strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])

		if unicode.IsControl(r) {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
		} else {
			b.WriteString(text[i : i+size])
		}

		i += size
	}

	return b.String()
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
						querystrings.Set(key, "REDACTED")
					}
				}
				urlpath = r.URL.Path + "?" + querystrings.Encode()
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
