package middlewares

import (
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/gzhttp"
	"github.com/klauspost/compress/gzhttp/writer"
	"github.com/klauspost/compress/gzhttp/writer/gzkp"
	"github.com/klauspost/compress/gzhttp/writer/zstdkp"
	"github.com/klauspost/compress/gzip"
)

// Gzip is a middleware that compresses answers for the visitors who accept it.
// The ETag of a compressed answer is the one next gives it with the name of the
// compression at its end, such as "abc-gzip". Next only sees its own ETags.
func Gzip(next http.Handler) http.Handler {
	compressed := compress(next)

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
			compressHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				next.ServeHTTP(&headWriter{ResponseWriter: w}, r)
			}))(w, asGet(r))
			return
		}
		compressed(w, r)
	})
}

var (
	// compress uses the fastest gzip level, whose compressors need less memory
	// than the default: a slow visitor occupies one for the whole download.
	compress = mustCompress(gzhttp.NewWrapper(
		gzhttp.SuffixETag("-gzip"), // gzhttp makes it "-zstd" for zstd
		gzhttp.CompressionLevel(gzip.BestSpeed),
	))

	// compressHeaders gives an answer the headers that compress gives it, and
	// drops the body.
	compressHeaders = mustCompress(gzhttp.NewWrapper(
		gzhttp.SuffixETag("-gzip"),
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
		w.ResponseWriter.Write([]byte{0})
	}
}

// notModifiedWriter names in a 304 answer the compressed copy that the visitor
// has, whose ETag has ending where the one of the handler has its last quote.
type notModifiedWriter struct {
	http.ResponseWriter
	known  string // the If-None-Match header
	ending string
}

// WriteHeader implements the http.ResponseWriter interface.
func (w *notModifiedWriter) WriteHeader(statusCode int) {
	if statusCode == http.StatusNotModified {
		compressed := strings.TrimSuffix(w.Header().Get("ETag"), `"`) + w.ending
		if strings.Contains(w.known, compressed) {
			w.Header().Set("ETag", compressed)
		}
	}
	w.ResponseWriter.WriteHeader(statusCode)
}
