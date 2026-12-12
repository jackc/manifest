package httpregistry

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
)

// responseWriter is the one writer every stage and handler receives. A
// buffered response is held until the handler returns, then sent whole; a
// streaming one is sent as it is written. Sending applies the response policy
// in force at that moment, which an endpoint sets when it is entered.
//
// It implements Flush, FlushError, Hijack, and ReadFrom itself and Unwrap so
// http.ResponseController reaches the wrapped writer's other methods.
type responseWriter struct {
	http.ResponseWriter
	req    *http.Request
	st     *requestState
	limit  int64
	status int // the status the handler chose, 0 until it chooses one
	buf    bytes.Buffer
	// sent is set once the status line and headers have been written to the
	// wrapped writer; streamed when that happened before the handler
	// returned.
	sent     bool
	streamed bool
	hijacked bool
	bytes    int64 // body bytes written to the wrapped writer
	// encoding is the Content-Encoding the registry applied, and
	// uncompressed the body's size before it.
	encoding     string
	uncompressed int64
}

var errHijackBuffered = errors.New("httpregistry: cannot hijack after writing a buffered response")

func (w *responseWriter) policy() ResponsePolicy {
	w.st.mu.Lock()
	defer w.st.mu.Unlock()
	return w.st.policy
}

func (w *responseWriter) WriteHeader(code int) {
	if w.sent || w.hijacked {
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.status != 0 {
		return // net/http also ignores a second status
	}
	// Check the same range as net/http while the handler is still inside
	// panic recovery, before buffering the status or marking it sent.
	if code < 100 || code > 999 {
		panic("invalid WriteHeader code " + strconv.Itoa(code))
	}
	if code < 200 && code != http.StatusSwitchingProtocols {
		// Informational responses go out at once and do not choose the
		// status. They carry the current headers, so the security headers
		// are fixed for them: a browser may act on a 103's preload links
		// before the final response arrives. The header map is shared with
		// the final response, which may be sent under another policy once
		// routing has chosen an endpoint, so it is restored afterwards.
		h := w.Header()
		saved := securityHeaderKeys(h)
		w.policy().SecurityHeaders.apply(h)
		w.ResponseWriter.WriteHeader(code)
		restoreSecurityHeaders(h, saved)
		return
	}
	w.status = code
	if code == http.StatusSwitchingProtocols || w.policy().Buffer == Streaming {
		w.send(false)
	}
}

func (w *responseWriter) Write(p []byte) (int, error) {
	if w.hijacked {
		return w.ResponseWriter.Write(p)
	}
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if w.sent {
		n, err := w.ResponseWriter.Write(p)
		w.count(int64(n))
		return n, err
	}
	// Report what net/http would, rather than failing when the buffer is
	// sent after the handler has returned.
	if !bodyAllowed(w.status) {
		return 0, http.ErrBodyNotAllowed
	}
	if cl, err := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64); err == nil && int64(w.buf.Len()+len(p)) > cl {
		return 0, http.ErrContentLength
	}
	if int64(w.buf.Len()+len(p)) > w.limit {
		// Send what is buffered and write p through, rather than copying
		// a large write into the buffer first.
		if err := w.send(false); err != nil {
			return 0, err
		}
		n, err := w.ResponseWriter.Write(p)
		w.count(int64(n))
		return n, err
	}
	w.buf.Write(p)
	return len(p), nil
}

// count adds n to the body bytes sent. A HEAD response's body is never
// transmitted, so it counts none.
func (w *responseWriter) count(n int64) {
	if w.req.Method != http.MethodHead {
		w.bytes += n
	}
}

// ReadFrom leaves the status open until the source provides data.
func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	var first int64
	if !w.sent && !w.hijacked {
		_, hasReadFrom := w.ResponseWriter.(io.ReaderFrom)
		if !hasReadFrom || w.status != 0 || w.policy().Buffer != Streaming {
			return io.Copy(writerOnly{w}, r)
		}
		// Send the first byte through Write to apply the response policy,
		// then let the wrapped writer use sendfile for the rest. CopyN
		// would drop an error returned together with the first byte.
		var err error
		first, err = io.Copy(writerOnly{w}, io.LimitReader(r, 1))
		if err != nil || first == 0 {
			return first, err
		}
	}
	n, err := io.Copy(w.ResponseWriter, r)
	w.count(n)
	return first + n, err
}

// writerOnly hides ReadFrom so io.Copy calls Write.
type writerOnly struct{ io.Writer }

// Flush sends a buffered response early: a handler that flushes wants the
// client to see what it has written.
func (w *responseWriter) Flush() { _ = w.FlushError() }

func (w *responseWriter) FlushError() error {
	if !w.sent && !w.hijacked {
		if w.status == 0 {
			w.WriteHeader(http.StatusOK)
		}
		if !w.sent {
			if err := w.send(false); err != nil {
				return err
			}
		}
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if !w.sent && w.buf.Len() > 0 {
		return nil, nil, errHijackBuffered
	}
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// send writes the status, headers, and anything buffered to the wrapped
// writer. final is true when the handler has returned, so the buffer holds
// the whole body and its length is known.
func (w *responseWriter) send(final bool) error {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	h := w.Header()
	trailers := hasTrailers(h)
	policy := w.policy()
	policy.applyCacheControl(h)
	policy.SecurityHeaders.apply(h)
	mayCompress := policy.Compress.Mode == CompressGzip && policy.Buffer == Buffered
	if mayCompress {
		// Every response of an endpoint that compresses varies on
		// Accept-Encoding, including those it happens not to compress.
		addVary(h, "Accept-Encoding")
	}
	if final {
		// Handle both forms of trailer ETag like an ordinary header until
		// the encoding and conditional response have been chosen.
		prefixedETag := trailers && promoteTrailerETag(h)
		// A handler may write nothing for HEAD, leaving the length and
		// content of the GET response unknown.
		headEmpty := w.req.Method == http.MethodHead && w.buf.Len() == 0
		gzipped := mayCompress && w.compressible(h)
		canRevalidate := w.status == http.StatusOK && (w.req.Method == http.MethodGet || w.req.Method == http.MethodHead)
		if canRevalidate && policy.ETag == ETagContent && !headEmpty && h.Get("ETag") == "" {
			h.Set("ETag", contentETag(w.buf.Bytes()))
		}
		if gzipped {
			// A handler can supply an ETag even when this method or status
			// is ineligible for a 304. It still needs to match the encoding.
			if etag := h.Get("ETag"); etag != "" {
				h.Set("ETag", gzipETag(etag))
			}
		}
		if canRevalidate {
			// The condition is checked against the representation chosen
			// for this request, so a 304 confirms what the client holds.
			if inm := w.req.Header.Values("If-None-Match"); len(inm) > 0 && noneMatchFails(inm, h.Get("ETag")) {
				w.status = http.StatusNotModified
				w.buf = bytes.Buffer{}
				notModifiedHeaders(h)
				gzipped = false
			}
		}
		if gzipped {
			w.gzip(h, policy.Compress.Level)
		}
		if prefixedETag && bodyAllowed(w.status) && w.req.Method != http.MethodHead {
			h.Set(http.TrailerPrefix+"ETag", h.Get("ETag"))
			h.Del("ETag")
		}
		if !trailers && (gzipped || h.Get("Content-Length") == "") && bodyAllowed(w.status) && !headEmpty {
			h.Set("Content-Length", strconv.Itoa(w.buf.Len()))
		}
	} else {
		w.streamed = true
	}
	var trailerValues http.Header
	if trailers {
		// HTTP/1.1 needs chunked framing to carry trailers, even when
		// the handler supplied a length or sent the response early.
		h.Del("Content-Length")
		if bodyAllowed(w.status) && w.req.Method != http.MethodHead {
			trailerValues = takeDeclaredTrailers(h)
		}
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(w.status)
	maps.Copy(h, trailerValues)
	if w.buf.Len() == 0 {
		return nil
	}
	n, err := w.ResponseWriter.Write(w.buf.Bytes())
	w.count(int64(n))
	w.buf = bytes.Buffer{}
	return err
}

// takeDeclaredTrailers holds back values a buffered handler has already
// set. net/http snapshots the initial headers at WriteHeader and reads
// trailer values from the same map after the handler returns.
func takeDeclaredTrailers(h http.Header) http.Header {
	var values http.Header
	for _, line := range h["Trailer"] {
		for name := range strings.SplitSeq(line, ",") {
			key := http.CanonicalHeaderKey(strings.TrimSpace(name))
			// A trailer declaration must not strip the registry's response
			// policies or the headers needed to decode the body.
			switch key {
			case RequestIDHeader, "Trailer", "Cache-Control", "Vary", "Content-Type", "Content-Encoding", "Content-Range":
				continue
			}
			if v, ok := h[key]; ok && !isSecurityHeader(key) {
				if values == nil {
					values = make(http.Header)
				}
				values[key] = v
				delete(h, key)
			}
		}
	}
	return values
}

// hasTrailers reports whether the handler declared trailers, in the Trailer
// header or with http.TrailerPrefix.
func hasTrailers(h http.Header) bool {
	if len(h["Trailer"]) > 0 {
		return true
	}
	for k := range h {
		if strings.HasPrefix(k, http.TrailerPrefix) {
			return true
		}
	}
	return false
}

func (w *responseWriter) uncompressedBytes() int64 {
	if w.encoding == "" {
		return w.bytes
	}
	return w.uncompressed
}

// finish sends a buffered response once the handler has returned.
func (w *responseWriter) finish() {
	if !w.sent && !w.hijacked {
		_ = w.send(true)
	}
}

// discard drops a response that has not been sent, for a recovered panic.
func (w *responseWriter) discard() {
	w.status = 0
	w.buf = bytes.Buffer{}
}

func bodyAllowed(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}
