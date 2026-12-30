package middlewares

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

// EtagOf returns the quoted SHA-1 ETag of content.
func EtagOf(content []byte) string {
	sum := sha1.Sum(content)
	return FormatEtag(sum[:])
}

// FormatEtag returns the ETag of the content whose SHA-1 hash is sum.
func FormatEtag(sum []byte) string {
	return fmt.Sprintf(`"%x"`, sum)
}

// Etag buffers bodies up to maxBodySize in memory to add an ETag; responses with
// Content-Length or ETag (even empty) pass through, and enabled=false is a no-op.
func Etag(enabled bool, maxBodySize int64) func(http.Handler) http.Handler {
	if !enabled {
		// Middleware is disabled; return the next handler as-is.
		return func(next http.Handler) http.Handler {
			return next
		}
	}

	bufferPool := sync.Pool{
		New: func() any {
			return new(bytes.Buffer)
		},
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Wrap the ResponseWriter.
			rw := &etagResponseWriter{
				ResponseWriter: w,
				buffers:        &bufferPool,
				maxSize:        maxBodySize,
			}
			defer rw.release()

			next.ServeHTTP(rw, r)

			if rw.headerWritten {
				return
			}

			if rw.statusCode == 0 {
				rw.statusCode = http.StatusOK
			}

			if rw.buf == nil {
				rw.writeHeader()
				return
			}

			if rw.isSuccessful() && rw.buf.Len() > 0 {
				etag := EtagOf(rw.buf.Bytes())
				rw.Header().Set("ETag", etag)

				if MatchesEtag(r.Header.Get("If-None-Match"), etag) {
					rw.statusCode = http.StatusNotModified
					rw.Header().Del("Content-Type")
					rw.writeHeader()
					return
				}
			}

			rw.writeHeader()
			_, _ = io.Copy(w, rw.buf)
		})
	}
}

// MatchesEtag reports whether known, the value of an If-None-Match header,
// names etag or accepts any version.
func MatchesEtag(known, etag string) bool {
	return matchesEtag(known, etag, true)
}

func matchesEtag(known, etag string, allowWildcard bool) bool {
	target := strings.TrimPrefix(etag, "W/")
	for value := range strings.SplitSeq(known, ",") {
		value = strings.TrimSpace(value)
		if (allowWildcard && value == "*") || (target != "" && strings.TrimPrefix(value, "W/") == target) {
			return true
		}
	}
	return false
}

type etagResponseWriter struct {
	http.ResponseWriter
	buffers       *sync.Pool
	buf           *bytes.Buffer
	maxSize       int64
	statusCode    int
	headerWritten bool
}

func (w *etagResponseWriter) isSuccessful() bool {
	return w.statusCode >= 200 && w.statusCode < 300
}

func (w *etagResponseWriter) release() {
	if w.buf != nil {
		w.buffers.Put(w.buf)
		w.buf = nil
	}
}

func (w *etagResponseWriter) WriteHeader(statusCode int) {
	if w.headerWritten || w.statusCode != 0 {
		return
	}
	if isInterimStatus(statusCode) {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	w.statusCode = statusCode

	h := w.Header()
	_, tagged := h["Etag"]
	if w.buf == nil && (!w.isSuccessful() || tagged || h.Get("Content-Length") != "") {
		w.writeHeader()
	}
}

func (w *etagResponseWriter) writeHeader() {
	w.ResponseWriter.WriteHeader(w.statusCode)
	w.headerWritten = true
}

func (w *etagResponseWriter) Write(p []byte) (int, error) {
	if w.statusCode == 0 {
		w.WriteHeader(http.StatusOK)
	}

	if !w.headerWritten {
		if w.buf == nil {
			w.buf = w.buffers.Get().(*bytes.Buffer)
			w.buf.Reset()
		}

		if int64(w.buf.Len()+len(p)) <= w.maxSize {
			return w.buf.Write(p) //nolint:wrapcheck // passes the write on as it is
		}

		w.writeHeader()
		_, err := w.ResponseWriter.Write(w.buf.Bytes())
		w.release()
		if err != nil {
			return 0, fmt.Errorf("failed to write buffered response: %w", err)
		}
	}

	// Write the current data directly.
	n, err := w.ResponseWriter.Write(p)
	if err != nil {
		return n, fmt.Errorf("failed to write response: %w", err)
	}

	return n, nil
}
