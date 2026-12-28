package middlewares

import (
	"net/http"

	"github.com/klauspost/compress/gzhttp"
	"github.com/klauspost/compress/gzip"
)

// Gzip is a middleware that compresses answers for the visitors who accept it.
func Gzip(next http.Handler) http.Handler {
	return compress(next)
}

// compress uses the fastest gzip level, whose compressors need less memory than
// the default: a slow visitor occupies one for the whole download.
var compress = mustCompress(gzhttp.NewWrapper(gzhttp.CompressionLevel(gzip.BestSpeed)))

func mustCompress(wrap func(http.Handler) http.HandlerFunc, err error) func(http.Handler) http.HandlerFunc {
	if err != nil {
		panic(err)
	}
	return wrap
}
