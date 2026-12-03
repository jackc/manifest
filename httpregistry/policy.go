package httpregistry

import (
	"fmt"
	"net/http"
)

// NoBodyLimit declares that a request body is not capped.
const NoBodyLimit int64 = -1

// RequestPolicy is what the registry enforces on a request before the
// endpoint's stages run. A zero field takes the registry's value.
type RequestPolicy struct {
	// MaxBodyBytes caps the request body: a positive byte count, or
	// NoBodyLimit. Zero takes the default.
	MaxBodyBytes int64 `json:"max_body_bytes"`
}

// BufferMode decides when a response is sent.
type BufferMode string

const (
	// Buffered holds the response until the handler returns, so a failure
	// part-way through can still be answered with a complete error
	// response. A Flush, a hijack, or a response larger than
	// Config.ResponseBufferBytes sends it early and streams the rest.
	Buffered BufferMode = "buffered"
	// Streaming sends the response as the handler writes it.
	Streaming BufferMode = "streaming"
)

// CacheMode decides how the registry treats Cache-Control.
type CacheMode string

const (
	// CacheFixed sets the value, replacing any the handler set.
	CacheFixed CacheMode = "fixed"
	// CacheDefault sets the value only when the handler set none.
	CacheDefault CacheMode = "default"
	// CacheHandler leaves Cache-Control to the handler.
	CacheHandler CacheMode = "handler"
)

// ETagMode decides where a buffered response's ETag comes from.
type ETagMode string

const (
	// ETagContent sets a strong ETag from a SHA-256 of the body on a
	// buffered 200 response to GET or HEAD that has none.
	ETagContent ETagMode = "content"
	// ETagHandler uses only an ETag the handler set.
	ETagHandler ETagMode = "handler"
)

// CacheControl is a Cache-Control policy. Value is required for CacheFixed
// and CacheDefault and must be empty for CacheHandler.
type CacheControl struct {
	Mode  CacheMode `json:"mode"`
	Value string    `json:"value,omitempty"`
}

// ResponsePolicy is what the registry applies to a response when it is sent.
// A zero field takes the registry's value.
type ResponsePolicy struct {
	Buffer       BufferMode   `json:"buffer"`
	CacheControl CacheControl `json:"cache_control"`
	// ETag decides where the ETag comes from. In either mode, a buffered
	// 200 response to GET or HEAD whose ETag matches If-None-Match is sent
	// as 304 Not Modified.
	ETag ETagMode `json:"etag"`
}

// Library defaults, used for Config fields left zero.
const (
	defaultMaxBodyBytes        int64 = 1 << 20
	defaultResponseBufferBytes int64 = 1 << 20
)

var defaultResponse = ResponsePolicy{
	Buffer:       Buffered,
	CacheControl: CacheControl{Mode: CacheDefault, Value: "private, no-cache"},
	ETag:         ETagContent,
}

// resolveRequest fills p's zero fields from defaults and validates the
// result.
func resolveRequest(p, defaults RequestPolicy) RequestPolicy {
	switch {
	case p.MaxBodyBytes == 0:
		p.MaxBodyBytes = defaults.MaxBodyBytes
	case p.MaxBodyBytes < 0 && p.MaxBodyBytes != NoBodyLimit:
		panic("httpregistry: request body limit must be positive or NoBodyLimit")
	}
	return p
}

// resolveResponse fills p's zero fields from defaults and validates the
// result. CacheControl is taken whole: a zero Mode takes the default's mode
// and value.
func resolveResponse(p, defaults ResponsePolicy) ResponsePolicy {
	if p.Buffer == "" {
		p.Buffer = defaults.Buffer
	}
	if p.CacheControl.Mode == "" {
		if p.CacheControl.Value != "" {
			panic("httpregistry: cache control value requires a mode")
		}
		p.CacheControl = defaults.CacheControl
	}
	if p.ETag == "" {
		p.ETag = defaults.ETag
	}
	switch p.ETag {
	case ETagContent, ETagHandler:
	default:
		panic(fmt.Sprintf("httpregistry: unknown etag mode %q", p.ETag))
	}
	switch p.Buffer {
	case Buffered, Streaming:
	default:
		panic(fmt.Sprintf("httpregistry: unknown buffer mode %q", p.Buffer))
	}
	switch p.CacheControl.Mode {
	case CacheFixed, CacheDefault:
		if p.CacheControl.Value == "" {
			panic("httpregistry: cache control mode " + string(p.CacheControl.Mode) + " requires a value")
		}
	case CacheHandler:
		if p.CacheControl.Value != "" {
			panic("httpregistry: cache control mode handler takes no value")
		}
	default:
		panic(fmt.Sprintf("httpregistry: unknown cache control mode %q", p.CacheControl.Mode))
	}
	return p
}

// applyCacheControl sets Cache-Control on h as p declares.
func (p ResponsePolicy) applyCacheControl(h http.Header) {
	switch p.CacheControl.Mode {
	case CacheFixed:
		h.Set("Cache-Control", p.CacheControl.Value)
	case CacheDefault:
		if h.Get("Cache-Control") == "" {
			h.Set("Cache-Control", p.CacheControl.Value)
		}
	}
}
