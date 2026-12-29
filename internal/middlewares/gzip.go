package middlewares

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/gzhttp"
	"github.com/klauspost/compress/gzhttp/writer"
	"github.com/klauspost/compress/gzhttp/writer/gzkp"
	"github.com/klauspost/compress/gzhttp/writer/zstdkp"
	"github.com/klauspost/compress/gzip"
)

// Gzip is a middleware that compresses answers for the visitors who accept it.
// The ETag of a compressed answer is the one next gives it with the name of the
// compression at its end, such as "abc-gzip". Next only sees its own ETags.
// An answer that ends short of its Content-Length breaks the connection.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		known := r.Header.Get("If-None-Match")
		if strings.Contains(known, `-gzip"`) || strings.Contains(known, `-zstd"`) {
			// The name of another compression stays: that copy is not the one
			// this visitor would get.
			if name := compressionFor(r); name != "" {
				r = r.Clone(r.Context())
				r.Header.Set("If-None-Match", strings.ReplaceAll(known, "-"+name+`"`, `"`))
				w = &notModifiedWriter{ResponseWriter: w, known: known, ending: "-" + name + `"`}
			}
		}

		if r.Method == http.MethodHead {
			answer := &headAnswer{ResponseWriter: w}
			compressHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				next.ServeHTTP(&headWriter{ResponseWriter: w}, r)
			}))(answer, asGet(r))
			answer.finish()
			return
		}

		var short bool
		compress(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			answer := &lengthWriter{ResponseWriter: w}
			next.ServeHTTP(answer, r)
			if short = answer.missing > 0; short && r.ProtoAtLeast(1, 1) {
				cutOff(w)
			}
		}))(w, r)

		// An HTTP/1.0 answer can end where the connection closes, so only a reset
		// tells that it is short. It comes once gzhttp has written all it has.
		if short && !r.ProtoAtLeast(1, 1) {
			reset(w)
		}
	})
}

var (
	// compress uses the fastest gzip level, whose compressors need less memory
	// than the default: a slow visitor occupies one for the whole download.
	compress = mustCompress(gzhttp.NewWrapper(
		gzhttp.SuffixETag("-gzip"), // gzhttp makes it "-zstd" for zstd
		gzhttp.CompressionLevel(gzip.BestSpeed),
		gzhttp.ContentTypeFilter(shouldCompress),
	))

	// compressHeaders gives an answer the headers that compress gives it, and
	// drops the body.
	compressHeaders = mustCompress(gzhttp.NewWrapper(
		gzhttp.SuffixETag("-gzip"),
		gzhttp.ContentTypeFilter(shouldCompress),
		gzhttp.Implementation(writer.GzipWriterFactory{
			Levels: gzkp.Levels,
			New:    func(io.Writer, int) writer.GzipWriter { return discarder{} },
		}),
		gzhttp.ZstdImplementation(writer.ZstdWriterFactory{
			Levels: zstdkp.Levels,
			New:    func(io.Writer, int) writer.ZstdWriter { return discarder{} },
		}),
	))
)

func shouldCompress(ct string) bool {
	if !gzhttp.DefaultContentTypeFilter(ct) {
		return false
	}

	mediaType, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(ct)), ";")
	mediaType = strings.TrimSpace(mediaType)

	switch mediaType {
	case "image/png", "image/gif", "image/webp", "image/avif", "image/heic", "image/heif", "image/heic-sequence", "image/heif-sequence", "image/apng", "font/woff", "font/woff2":
		return false
	default:
		return true
	}
}

func mustCompress(wrap func(http.Handler) http.HandlerFunc, err error) func(http.Handler) http.HandlerFunc {
	if err != nil {
		panic(err)
	}
	return wrap
}

// compressionFor returns the name of the compression that r asks for, or an
// empty string if it accepts none.
func compressionFor(r *http.Request) string {
	answer := headerRecorder{}
	compressHeaders(compressible)(answer, asGet(r))
	return http.Header(answer).Get("Content-Encoding")
}

// asGet returns r as a GET request: gzhttp never compresses the answer to a HEAD
// request, nor sets the headers that go with it.
func asGet(r *http.Request) *http.Request {
	get := r.WithContext(r.Context())
	get.Method = http.MethodGet
	return get
}

// compressible answers every request with text that is long enough to compress.
var compressible = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain")
	w.Write(make([]byte, gzhttp.DefaultMinSize))
})

// headerRecorder is an http.ResponseWriter that keeps only the headers.
type headerRecorder http.Header

func (h headerRecorder) Header() http.Header       { return http.Header(h) }
func (headerRecorder) Write(p []byte) (int, error) { return len(p), nil }
func (headerRecorder) WriteHeader(int)             {}

// discarder is a compressor without output.
type discarder struct{}

func (discarder) Write(p []byte) (int, error) { return len(p), nil }
func (discarder) Flush() error                { return nil }
func (discarder) Close() error                { return nil }

// headWriter writes one byte in place of the body that a HEAD request leaves
// out: gzhttp only decides whether to compress once a body comes.
type headWriter struct {
	http.ResponseWriter
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *headWriter) WriteHeader(statusCode int) {
	w.ResponseWriter.WriteHeader(statusCode)
	if length := w.Header().Get("Content-Length"); length != "" && length != "0" {
		w.Write([]byte{0})
	}
}

const (
	// maxInferredContentLength matches bufferBeforeChunkingSize in net/http.
	maxInferredContentLength = 2048
	// maxSniffBytes is the prefix length http.DetectContentType inspects.
	maxSniffBytes = 512
)

// headAnswer discards body writes for HEAD requests while preserving the
// Content-Length and Content-Type that net/http infers for small, plain answers.
type headAnswer struct {
	http.ResponseWriter
	statusCode  int
	written     int64
	wroteHeader bool
	sniff       []byte
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *headAnswer) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	if statusCode >= 100 && statusCode <= 199 && statusCode != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	w.wroteHeader = true
	w.statusCode = statusCode
}

// Write implements the http.ResponseWriter interface.
func (w *headAnswer) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.written <= maxInferredContentLength {
		w.written += int64(len(p))
	}
	if len(w.sniff) < maxSniffBytes && len(p) > 0 {
		h := w.Header()
		if _, hasType := h["Content-Type"]; !hasType && h.Get("Content-Length") == "" {
			w.sniff = append(w.sniff, p[:min(len(p), maxSniffBytes-len(w.sniff))]...)
		}
	}
	return len(p), nil
}

func (w *headAnswer) finish() {
	if !w.wroteHeader {
		return
	}
	if w.written > 0 && w.statusCode != http.StatusNoContent && w.statusCode != http.StatusNotModified &&
		(w.statusCode < 100 || w.statusCode >= 200) {
		h := w.Header()
		if _, hasType := h["Content-Type"]; !hasType && len(w.sniff) > 0 && h.Get("Content-Encoding") == "" {
			h.Set("Content-Type", http.DetectContentType(w.sniff))
		}
		if w.written <= maxInferredContentLength &&
			h.Get("Content-Length") == "" && h.Get("Content-Encoding") == "" &&
			h.Get("Transfer-Encoding") == "" && len(h.Values("Trailer")) == 0 {
			h.Set("Content-Length", strconv.FormatInt(w.written, 10))
		}
	}
	w.ResponseWriter.WriteHeader(w.statusCode)
}

// lengthWriter counts down what an answer still owes to its Content-Length.
type lengthWriter struct {
	http.ResponseWriter
	missing     int64
	wroteHeader bool
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *lengthWriter) WriteHeader(statusCode int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if length, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil {
			w.missing = length
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

// Write implements the http.ResponseWriter interface.
func (w *lengthWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.missing -= int64(n)
	if err != nil {
		return n, fmt.Errorf("failed to write response: %w", err)
	}
	return n, nil
}

// cutOff makes the server close the connection of w where it would end the
// answer. A deadline does it, not a panic, which would skip the log line.
func cutOff(w http.ResponseWriter) {
	// net/http has already closed the connection of a visitor who left.
	err := http.NewResponseController(w).SetWriteDeadline(time.Unix(1, 0))
	if err != nil && !errors.Is(err, net.ErrClosed) {
		panic(http.ErrAbortHandler)
	}
}

// reset closes the connection of w with a reset in place of a normal end, if
// net/http hands it over. What is still to be sent is lost.
func reset(w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		tcp.SetLinger(0)
	}
	conn.Close()
}

// Unwrap returns the http.ResponseWriter that the log counts the bytes of.
//
//nolint:ireturn // http.ResponseController looks for this method
func (lrw *logResponseWriter) Unwrap() http.ResponseWriter {
	return lrw.rw
}

// notModifiedWriter names in a 304 answer the compressed copy that the visitor
// has, whose ETag has ending where the one of the handler has its last quote.
type notModifiedWriter struct {
	http.ResponseWriter
	known  string // the If-None-Match header
	ending string
}

// Unwrap returns the http.ResponseWriter that w writes to.
//
//nolint:ireturn // http.ResponseController looks for this method
func (w *notModifiedWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *notModifiedWriter) WriteHeader(statusCode int) {
	if statusCode == http.StatusNotModified {
		if etag := w.Header().Get("ETag"); etag != "" {
			compressed := strings.TrimSuffix(etag, `"`) + w.ending
			if hasETag(w.known, compressed) {
				w.Header().Set("ETag", compressed)
			}
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}

func hasETag(known, etag string) bool {
	for value := range strings.SplitSeq(known, ",") {
		if strings.TrimPrefix(strings.TrimSpace(value), "W/") == etag {
			return true
		}
	}
	return false
}
