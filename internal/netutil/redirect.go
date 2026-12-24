// Package netutil holds small network-shape helpers shared across the
// gateway's outbound surfaces.
package netutil

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// DefaultMaxRedirects bounds a same-origin redirect chain for policies
// built by OriginRedirectPolicy. It matches the bound the MCP transports
// used before the policy was extracted here (NENYA-475).
const DefaultMaxRedirects = 5

// SameOriginSecure reports whether target may be reached from an origin
// pinned at base: same host (case-insensitive; ports compare exact, so
// the implicit default — https://example.com vs :443 — is refused; this
// asymmetry is inherited from the MCP transports' NENYA-183 policy and
// is deliberately fail-closed) and no plaintext downgrade off a https
// base. A same-host upgrade (http base → https target) is allowed — only
// the downgrade leaks what the transport was promised to keep
// confidential. Either side with an empty Host is refused (fail closed).
// Error text carries no prefix; callers wrap it with their own context.
func SameOriginSecure(base, target *url.URL) error {
	if base == nil || target == nil || base.Host == "" || target.Host == "" {
		return errors.New("unparseable origin")
	}
	if !strings.EqualFold(target.Host, base.Host) {
		return fmt.Errorf("different origin (%s) refused", target.Host)
	}
	if base.Scheme == "https" && target.Scheme != "https" {
		return fmt.Errorf("plaintext %s refused", target.Scheme)
	}
	return nil
}

// OriginRedirectPolicy builds an http.Client CheckRedirect policy bound
// to baseURL's origin: redirects refuse cross-origin hops and plaintext
// downgrades, bounded by DefaultMaxRedirects. These are the semantics
// the MCP transports enforce for their own sockets (NENYA-183); the
// helper was extracted here so the OAuth surface can share them
// (NENYA-475 — server-supplied metadata must not be able to walk
// credentials to another host on a 307/308 re-POST). A baseURL with no
// parseable origin refuses every redirect rather than falling back to
// net/http's permissive default.
func OriginRedirectPolicy(baseURL string) func(req *http.Request, via []*http.Request) error {
	base, err := url.Parse(baseURL)
	if err != nil || base.Host == "" {
		return func(req *http.Request, via []*http.Request) error {
			return errors.New("redirect refused: the origin is not parseable")
		}
	}
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= DefaultMaxRedirects {
			return fmt.Errorf("stopped after %d redirects", DefaultMaxRedirects)
		}
		return SameOriginSecure(base, req.URL)
	}
}
