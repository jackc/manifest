package mcphttp

import (
	"net/http"
	"strings"
)

// The SDK sets Cache-Control when it starts a stream, overwriting any value
// set during authentication. Merge the directives just before headers go out.
func noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &noStoreWriter{ResponseWriter: w}
		writer.ensureNoStore()
		defer writer.ensureNoStore() // The endpoint can return without writing.
		if _, ok := w.(http.Flusher); ok {
			next.ServeHTTP(flushingWriter{writer}, r)
		} else {
			next.ServeHTTP(writer, r)
		}
	})
}

type noStoreWriter struct {
	http.ResponseWriter
	committed bool
}

func (w *noStoreWriter) ensureNoStore() {
	if w.committed {
		return
	}
	h := w.Header()
	value := strings.Join(h.Values("Cache-Control"), ", ")
	if value == "" {
		h.Set("Cache-Control", "no-store")
	} else if !hasNoStore(value) {
		h.Set("Cache-Control", value+", no-store")
	}
}

func (w *noStoreWriter) WriteHeader(status int) {
	w.ensureNoStore()
	if status >= 200 || status == http.StatusSwitchingProtocols {
		w.committed = true
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *noStoreWriter) Write(p []byte) (int, error) {
	w.ensureNoStore()
	w.committed = true
	return w.ResponseWriter.Write(p)
}

func (w *noStoreWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *noStoreWriter) FlushError() error {
	w.ensureNoStore()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	if err == nil {
		w.committed = true
	}
	return err
}

// Only advertise http.Flusher when the wrapped writer supports it.
type flushingWriter struct{ *noStoreWriter }

func (w flushingWriter) Flush() { _ = w.FlushError() }

// A comma inside a quoted directive argument does not start a new directive.
func hasNoStore(value string) bool {
	start := 0
	quoted := false
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '"':
			quoted = !quoted
		case '\\':
			if quoted {
				i++ // Skip the escaped character.
			}
		case ',':
			if !quoted {
				if strings.EqualFold(strings.TrimSpace(value[start:i]), "no-store") {
					return true
				}
				start = i + 1
			}
		}
	}
	return strings.EqualFold(strings.TrimSpace(value[start:]), "no-store")
}
