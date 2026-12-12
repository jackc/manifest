package httpregistry

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
)

// contentETag is a strong ETag naming body's exact bytes.
func contentETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + base64.RawURLEncoding.EncodeToString(sum[:]) + `"`
}

// promoteTrailerETag moves a prefixed trailer into the ETag header. An
// explicit header (also used for predeclared trailers) takes precedence.
// net/http leaves the spelling after TrailerPrefix untouched.
func promoteTrailerETag(h http.Header) bool {
	promoted := false
	for k := range h {
		if name, ok := strings.CutPrefix(k, http.TrailerPrefix); ok && strings.EqualFold(name, "ETag") {
			if tag := h.Get(k); tag != "" && h.Get("ETag") == "" {
				h.Set("ETag", tag)
				promoted = true
			}
			delete(h, k)
		}
	}
	return promoted
}

// gzipETag is the ETag of etag's representation gzipped. A strong ETag
// becomes weak with a -gzip suffix: the suffix keeps the two encodings
// apart, and weak because the compressed bytes depend on the gzip level and
// the Go release, so the tag cannot promise them exactly. A weak ETag, which
// already names meaning rather than bytes, is unchanged.
func gzipETag(etag string) string {
	if tag, ok := scanETag(etag); ok && !strings.HasPrefix(etag, "W/") {
		return `W/` + tag[:len(tag)-1] + `-gzip"`
	}
	return etag
}

// noneMatchFails reports whether If-None-Match (all of its field lines)
// matches etag, so the request's condition is false and the response is 304.
// It uses RFC 9110's weak comparison: "*" matches any current
// representation, and W/ prefixes are ignored. As in net/http, reading stops
// at the first malformed element, across all field lines; tags before it
// still count.
func noneMatchFails(fields []string, etag string) bool {
	current, ok := scanETag(etag)
	for _, field := range fields {
		rest := field
		for {
			rest = strings.TrimLeft(rest, " \t,")
			if rest == "" {
				break
			}
			if rest[0] == '*' {
				return true
			}
			var tag string
			var good bool
			tag, rest, good = scanListETag(rest)
			if !good {
				return false
			}
			if ok && tag == current {
				return true
			}
		}
	}
	return false
}

// scanListETag reads one entity-tag from the start of s and returns its
// opaque tag (with quotes) and the rest of s.
func scanListETag(s string) (tag, rest string, ok bool) {
	s = strings.TrimPrefix(s, "W/")
	if len(s) < 2 || s[0] != '"' {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '"':
			return s[:i+1], s[i+1:], true
		case c == 0x21 || c >= 0x23 && c <= 0x7E || c >= 0x80:
		default:
			return "", "", false
		}
	}
	return "", "", false
}

// scanETag parses a whole ETag header value and returns its opaque tag.
func scanETag(etag string) (tag string, ok bool) {
	tag, rest, ok := scanListETag(etag)
	if !ok || strings.TrimSpace(rest) != "" {
		return "", false
	}
	return tag, true
}

// notModifiedHeaders removes the headers that describe a body from a 304,
// as net/http's ServeContent does. ETag, Cache-Control, Vary, and the rest
// stay.
func notModifiedHeaders(h http.Header) {
	h.Del("Content-Type")
	h.Del("Content-Length")
	h.Del("Content-Encoding")
	h.Del("Last-Modified")
}
