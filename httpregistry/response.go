package httpregistry

import (
	"bufio"
	"io"
	"net"
	"net/http"
)

// responseWriter records the status and body size. It implements Flush,
// FlushError, Hijack, and ReadFrom by delegating to the wrapped writer, and
// Unwrap so http.ResponseController reaches the writer's other methods.
type responseWriter struct {
	http.ResponseWriter
	status   int // final status sent, 0 until the response starts
	bytes    int64
	hijacked bool
}

func (w *responseWriter) WriteHeader(code int) {
	if w.status == 0 && !w.hijacked && (code >= 200 || code == http.StatusSwitchingProtocols) {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(p []byte) (int, error) {
	w.started()
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *responseWriter) ReadFrom(r io.Reader) (int64, error) {
	w.started()
	// io.Copy uses the wrapped writer's ReadFrom, such as sendfile, when it
	// has one.
	n, err := io.Copy(w.ResponseWriter, r)
	w.bytes += n
	return n, err
}

func (w *responseWriter) Flush() { _ = w.FlushError() }

func (w *responseWriter) FlushError() error {
	w.started()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.hijacked = true
	}
	return conn, rw, err
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseWriter) started() {
	if w.status == 0 && !w.hijacked {
		w.status = http.StatusOK
	}
}
