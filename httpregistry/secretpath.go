package httpregistry

import (
	"fmt"
	"slices"
	"strings"
)

// secretPath masks an endpoint's SecretParams in request paths. Placeholders
// are whole segments and ServeMux splits the escaped path before decoding,
// so the segments of a matched path line up with the declared path's.
type secretPath struct {
	route string
	parts []string // the declared path's segments, a secret placeholder kept and others ""
	rest  bool     // the final part is a secret {name...}
}

// newSecretPath validates secrets against path's placeholders and returns
// nil when there are none.
func newSecretPath(path string, params, secrets []string) *secretPath {
	for i, s := range secrets {
		if !slices.Contains(params, s) {
			panic(fmt.Sprintf("httpregistry: secret param %q is not a placeholder in %s", s, path))
		}
		if slices.Contains(secrets[:i], s) {
			panic(fmt.Sprintf("httpregistry: repeated secret param %q", s))
		}
	}
	if len(secrets) == 0 {
		return nil
	}
	sp := &secretPath{route: path, parts: strings.Split(path, "/")}
	for i, p := range sp.parts {
		name, isRest := strings.CutSuffix(strings.TrimSuffix(strings.TrimPrefix(p, "{"), "}"), "...")
		if strings.HasPrefix(p, "{") && slices.Contains(secrets, name) {
			sp.rest = isRest
			continue
		}
		sp.parts[i] = ""
	}
	return sp
}

// mask replaces the secret segments of escaped, a path the endpoint matched,
// with their placeholders. A path that does not line up, which a stage that
// rewrote the URL could cause, is replaced by the declared path.
func (sp *secretPath) mask(escaped string) string {
	segs := strings.Split(escaped, "/")
	n := len(sp.parts)
	if len(segs) < n || !sp.rest && len(segs) != n {
		return sp.route
	}
	if sp.rest {
		segs = segs[:n]
	}
	for i, p := range sp.parts {
		if p != "" {
			segs[i] = p
		}
	}
	return strings.Join(segs, "/")
}
