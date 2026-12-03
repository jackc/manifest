package httpregistry

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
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
	if code < 200 && code != http.StatusSwitchingProtocols {
		// Informational responses go out at once and do not choose the
		// status.
		w.ResponseWriter.WriteHeader(code)
		return
	}
	if w.status != 0 {
		return // net/http also ignores a second status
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
		w.bytes += int64(n)
		return n, err
	}
	w.buf.Write(p)
	if int64(w.buf.Len()) > w.limit {
		if err := w.send(false); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

// ReadFrom keeps sendfile for streaming responses: io.Copy uses the wrapped
// writer's ReadFrom when it has one.
func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	if w.status == 0 && !w.hijacked {
		w.WriteHeader(http.StatusOK)
	}
	if w.sent || w.hijacked {
		n, err := io.Copy(w.ResponseWriter, r)
		w.bytes += n
		return n, err
	}
	return io.Copy(writerOnly{w}, r)
}

// writerOnly hides ReadFrom, so io.Copy into a buffered response calls Write.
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
	policy := w.policy()
	policy.applyCacheControl(h)
	mayCompress := policy.Compress.Mode == CompressGzip && policy.Buffer == Buffered
	if mayCompress {
		// Every response of an endpoint that compresses varies on
		// Accept-Encoding, including those it happens not to compress.
		addVary(h, "Accept-Encoding")
	}
	if final {
		// A handler may write nothing for HEAD, leaving the length and
		// content of the GET response unknown.
		headEmpty := w.req.Method == http.MethodHead && w.buf.Len() == 0
		gzipped := mayCompress && w.compressible(h)
		if w.status == http.StatusOK && (w.req.Method == http.MethodGet || w.req.Method == http.MethodHead) {
			if policy.ETag == ETagContent && !headEmpty && h.Get("ETag") == "" {
				h.Set("ETag", contentETag(w.buf.Bytes()))
			}
			etag := h.Get("ETag")
			if gzipped && etag != "" {
				// A strong ETag names exact bytes, so the gzipped body
				// gets its own.
				h.Set("ETag", gzipETag(etag))
			}
			if inm := w.req.Header.Values("If-None-Match"); len(inm) > 0 && noneMatchFails(inm, etag, mayCompress) {
				w.status = http.StatusNotModified
				w.buf = bytes.Buffer{}
				notModifiedHeaders(h)
				gzipped = false
			}
		}
		if gzipped {
			w.gzip(h, policy.Compress.Level)
		} else if h.Get("Content-Length") == "" && bodyAllowed(w.status) && !headEmpty {
			h.Set("Content-Length", strconv.Itoa(w.buf.Len()))
		}
	} else {
		w.streamed = true
	}
	w.sent = true
	w.ResponseWriter.WriteHeader(w.status)
	if w.buf.Len() == 0 {
		return nil
	}
	n, err := w.ResponseWriter.Write(w.buf.Bytes())
	w.bytes += int64(n)
	w.buf = bytes.Buffer{}
	return err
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
