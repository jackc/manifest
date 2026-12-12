package httpregistry

import (
	"compress/gzip"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// NoBodyLimit declares that a request body is not capped.
const NoBodyLimit int64 = -1

// RequestPolicy is what the registry enforces on a request. A zero field
// takes the registry's value. The body limit and cross-origin protection
// apply before the endpoint's stages run, rate limits after them.
type RequestPolicy struct {
	// MaxBodyBytes caps the request body: a positive byte count, or
	// NoBodyLimit. Zero takes the default.
	MaxBodyBytes int64 `json:"max_body_bytes"`
	// CrossOrigin decides whether unsafe cross-origin browser requests are
	// rejected before the endpoint's stages run.
	CrossOrigin CrossOriginMode `json:"cross_origin"`
	// RateLimits names limits from RateLimitConfig.Limits, each counting the
	// request in turn just before the handler runs. Empty takes the default;
	// NoRateLimit alone declares the endpoint unmetered.
	RateLimits []string `json:"rate_limits,omitzero"`
	// Timeout bounds the request, counted from its arrival: a positive
	// duration, or NoTimeout. Zero takes the default. At the deadline the
	// request's context ends, and the response must be written within a
	// further Timeout. It does not bound reading the body: that is the
	// server's ReadTimeout. NoTimeout also lifts the server's ReadTimeout
	// and WriteTimeout for the request. The inventory reports it as a
	// string such as "30s", or "none".
	Timeout time.Duration `json:"-"`
}

// requestPolicyJSON is RequestPolicy with Timeout as a string, since
// encoding/json/v2 has no default representation for a time.Duration.
type requestPolicyJSON struct {
	requestPolicyFields
	Timeout string `json:"timeout"`
}

type requestPolicyFields RequestPolicy

// MarshalJSONTo writes Timeout as time.Duration's string, such as "30s", or
// "none" for NoTimeout.
func (p RequestPolicy) MarshalJSONTo(enc *jsontext.Encoder) error {
	timeout := "none"
	if p.Timeout != NoTimeout {
		timeout = p.Timeout.String()
	}
	return json.MarshalEncode(enc, requestPolicyJSON{requestPolicyFields(p), timeout})
}

// UnmarshalJSONFrom reads what MarshalJSONTo writes, with the decoder's
// options. Like a plain struct, it changes only the fields present: a
// missing or empty timeout leaves Timeout as it was. A negative one is an
// error.
func (p *RequestPolicy) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	// The embedded fields start as p's, including Timeout, which the
	// outer string field shadows.
	v := requestPolicyJSON{requestPolicyFields: requestPolicyFields(*p)}
	if err := json.UnmarshalDecode(dec, &v); err != nil {
		return err
	}
	switch v.Timeout {
	case "":
	case "none":
		v.requestPolicyFields.Timeout = NoTimeout
	default:
		d, err := time.ParseDuration(v.Timeout)
		if err != nil {
			return fmt.Errorf("httpregistry: request timeout: %w", err)
		}
		if d < 0 {
			return fmt.Errorf("httpregistry: request timeout %q is negative", v.Timeout)
		}
		v.requestPolicyFields.Timeout = d
	}
	*p = RequestPolicy(v.requestPolicyFields)
	return nil
}

// MarshalJSON is MarshalJSONTo for callers of json.Marshaler.
func (p RequestPolicy) MarshalJSON() ([]byte, error) {
	return json.Marshal(p)
}

// UnmarshalJSON is UnmarshalJSONFrom for callers of json.Unmarshaler, which
// cannot pass their options on.
func (p *RequestPolicy) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, p)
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

// CompressMode decides whether a buffered response is compressed.
type CompressMode string

const (
	// CompressGzip gzips a buffered response sent whole when the client
	// accepts gzip and the body is at least 1 KiB of a compressible type.
	// When applied, it weakens strong ETags and adds a -gzip suffix on
	// every method and status, including in ETagHandler mode.
	CompressGzip CompressMode = "gzip"
	// CompressOff never compresses. Declare it for responses that carry a
	// secret next to text an attacker controls (BREACH), or when a strong
	// ETag identifies a resource independently of the response body.
	CompressOff CompressMode = "off"
)

// Compression is a compression policy, taken whole: a zero Mode takes the
// registry's Compression, and then Level must be zero too. Level is the gzip
// level, from gzip.BestSpeed (1) to gzip.BestCompression (9); zero means 6,
// gzip.DefaultCompression's level. CompressOff takes no level.
type Compression struct {
	Mode  CompressMode `json:"mode"`
	Level int          `json:"level,omitzero"`
}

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
	// Compress decides whether and how the response is compressed.
	Compress Compression `json:"compress"`
	// SecurityHeaders decides who sets the browser security headers on
	// every response, streamed or buffered.
	SecurityHeaders SecurityHeaders `json:"security_headers"`
}

// Library defaults, used for Config fields left zero.
const (
	defaultMaxBodyBytes        int64 = 1 << 20
	defaultResponseBufferBytes int64 = 1 << 20
	// defaultGzipLevel is what gzip.DefaultCompression means.
	defaultGzipLevel = 6
)

var defaultRequest = RequestPolicy{
	MaxBodyBytes: defaultMaxBodyBytes,
	CrossOrigin:  CrossOriginProtect,
	Timeout:      defaultTimeout,
	RateLimits:   []string{DefaultRateLimit},
}

var defaultResponse = ResponsePolicy{
	Buffer:          Buffered,
	CacheControl:    CacheControl{Mode: CacheDefault, Value: "private, no-cache"},
	ETag:            ETagContent,
	Compress:        Compression{Mode: CompressGzip, Level: defaultGzipLevel},
	SecurityHeaders: defaultSecurityHeaders,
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
	if p.CrossOrigin == "" {
		p.CrossOrigin = defaults.CrossOrigin
	}
	switch p.CrossOrigin {
	case CrossOriginProtect, CrossOriginAllow:
	default:
		panic(fmt.Sprintf("httpregistry: unknown cross-origin mode %q", p.CrossOrigin))
	}
	switch {
	case p.Timeout == 0:
		p.Timeout = defaults.Timeout
	case p.Timeout < 0 && p.Timeout != NoTimeout:
		panic("httpregistry: request timeout must be positive or NoTimeout")
	}
	p.RateLimits = resolveRateLimits(p.RateLimits, defaults.RateLimits)
	return p
}

func (p RequestPolicy) clone() RequestPolicy {
	p.RateLimits = slices.Clone(p.RateLimits)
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
	p.Compress = resolveCompression(p.Compress, defaults.Compress)
	p.SecurityHeaders = resolveSecurityHeaders(p.SecurityHeaders, defaults.SecurityHeaders)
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

// resolveCompression takes defaults when c is zero and validates the result.
// A Compression is taken whole, so its meaning never depends on the
// registry's.
func resolveCompression(c, defaults Compression) Compression {
	if c.Mode == "" {
		if c.Level != 0 {
			panic("httpregistry: compression level requires a mode")
		}
		c = defaults
	}
	switch c.Mode {
	case CompressGzip:
		if c.Level == 0 {
			c.Level = defaultGzipLevel
		}
		if c.Level < gzip.BestSpeed || c.Level > gzip.BestCompression {
			panic(fmt.Sprintf("httpregistry: gzip level %d is outside 1 to 9", c.Level))
		}
	case CompressOff:
		if c.Level != 0 {
			panic("httpregistry: compress mode off takes no level")
		}
	default:
		panic(fmt.Sprintf("httpregistry: unknown compress mode %q", c.Mode))
	}
	return c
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
