package httpregistry

import (
	"bytes"
	"compress/gzip"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// minCompressBytes is the smallest body worth compressing.
const minCompressBytes = 1024

// compressible reports whether the buffered response should be gzipped. It
// may set Content-Type from the body, as net/http would have, so the type
// describes the uncompressed body.
func (w *responseWriter) compressible(h http.Header) bool {
	if !bodyAllowed(w.status) || w.status == http.StatusPartialContent || h.Get("Content-Range") != "" ||
		h.Get("Content-Encoding") != "" || w.buf.Len() < minCompressBytes || !acceptsGzip(w.req) {
		return false
	}
	_, typed := h["Content-Type"]
	ct := h.Get("Content-Type")
	if !typed {
		ct = http.DetectContentType(w.buf.Bytes())
	}
	if !compressibleType(ct) {
		return false
	}
	if !typed {
		h.Set("Content-Type", ct)
	}
	return true
}

// compressibleType reports whether a media type is text that gzip shrinks.
func compressibleType(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch {
	case strings.HasPrefix(mt, "text/"),
		strings.HasSuffix(mt, "+json"), strings.HasSuffix(mt, "+xml"):
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/javascript",
		"application/x-javascript", "application/ecmascript", "application/wasm":
		return true
	}
	return false
}

// acceptsGzip reports whether the request's Accept-Encoding allows gzip,
// named directly (or as x-gzip) or through "*", with a q-value above zero.
func acceptsGzip(r *http.Request) bool {
	named, star := -1.0, -1.0
	for _, field := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(field, ",") {
			coding, params, _ := strings.Cut(item, ";")
			q := 1.0
			for param := range strings.SplitSeq(params, ";") {
				k, v, _ := strings.Cut(strings.TrimSpace(param), "=")
				if strings.EqualFold(k, "q") {
					var err error
					if q, err = strconv.ParseFloat(v, 64); err != nil {
						q = 0
					}
				}
			}
			switch strings.ToLower(strings.TrimSpace(coding)) {
			case "gzip", "x-gzip":
				named = max(named, q)
			case "*":
				star = max(star, q)
			}
		}
	}
	if named >= 0 {
		return named > 0
	}
	return star > 0
}

// gzipWriters holds a pool of writers for each level, indexed by level - 1.
// Only the levels in use allocate writers.
var gzipWriters [gzip.BestCompression]sync.Pool

func gzipWriter(level int) *gzip.Writer {
	if gz, ok := gzipWriters[level-1].Get().(*gzip.Writer); ok {
		return gz
	}
	gz, err := gzip.NewWriterLevel(nil, level)
	if err != nil {
		panic(err) // the level was validated at registration
	}
	return gz
}

// gzip replaces the buffered body with its gzipped form and sets the
// headers that describe it.
func (w *responseWriter) gzip(h http.Header, level int, trailers bool) {
	var out bytes.Buffer
	gz := gzipWriter(level)
	gz.Reset(&out)
	_, _ = gz.Write(w.buf.Bytes())
	_ = gz.Close()
	gzipWriters[level-1].Put(gz)

	if w.req.Method != http.MethodHead {
		w.uncompressed = int64(w.buf.Len())
	}
	w.encoding = "gzip"
	w.buf = out
	h.Set("Content-Encoding", "gzip")
	if trailers {
		h.Del("Content-Length") // the handler's described the uncompressed body
	} else {
		h.Set("Content-Length", strconv.Itoa(out.Len()))
	}
	h.Del("Accept-Ranges") // ranges of the uncompressed body no longer apply
}

// addVary adds field to h's Vary unless it is already listed or Vary is
// "*".
func addVary(h http.Header, field string) {
	for _, line := range h.Values("Vary") {
		for v := range strings.SplitSeq(line, ",") {
			v = strings.TrimSpace(v)
			if v == "*" || strings.EqualFold(v, field) {
				return
			}
		}
	}
	h.Add("Vary", field)
}
