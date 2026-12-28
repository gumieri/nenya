package oauth

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"

	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/util"
)

// NewPolicyClient wraps base with the OAuth origin policy (NENYA-475):
// every request this client makes — discovery probes, the token POST,
// dynamic-registration POST, protected-resource metadata — is pinned to
// the MCP server URL's origin, and redirects refuse cross-origin hops
// and plaintext downgrades (the MCP transports' NENYA-183 semantics,
// shared via netutil.OriginRedirectPolicy). Server-supplied metadata
// could otherwise aim the token POST — which carries Basic client
// credentials plus an authorization code or refresh token — at any
// host, and net/http re-POSTs bodies transparently on 307/308. Peer:
// LiteLLM #59547 (host policy + no-follow on OAuth
// discovery/token/registration requests).
//
// Fail closed: a nil base is refused (the caller owns explicit timeouts,
// AGENTS §4) and an unparseable serverURL refuses every request rather
// than falling back to net/http's permissive default. The pin is
// single-origin by design — it matches the documented support envelope
// (colocated authorization server, discovery.go's WellKnownURLs); RFC
// 9728 protected-resource discovery (NENYA-470) widens it via
// AllowIssuers into a per-issuer allowlist, never a blanket second
// origin.
//
// base's fields carry over EXCEPT Transport and CheckRedirect, which are
// replaced by the policy (a pre-set CheckRedirect is discarded); a
// cookie Jar, if set, is shared by pointer with the original client.
// Refusals of INITIAL requests WARN through logger (nil-safe) and return
// a util.PermanentError; REDIRECT refusals come back from net/http's
// CheckRedirect hook as PermanentError-wrapped errors naming the policy
// — no WARN (net/http consults CheckRedirect before the transport sees
// the hop). Both channels stop the caller's retry budget
// (util.DoWithRetry) at the first deterministic refusal and surface
// through the existing OAuth failure paths (arming failure, transport
// 401 classification).
func NewPolicyClient(serverURL string, base *http.Client, logger *slog.Logger) (*http.Client, error) {
	if base == nil {
		return nil, fmt.Errorf("origin policy client requires an explicit HTTP client with timeouts")
	}
	pin, perr := url.Parse(serverURL)
	var allow func(*url.URL) error
	if perr != nil || pin.Host == "" {
		allow = func(*url.URL) error {
			return fmt.Errorf("the pinned origin (%q) is not parseable", serverURL)
		}
	} else {
		allow = func(target *url.URL) error {
			return netutil.SameOriginSecure(pin, target)
		}
	}
	inner := http.DefaultTransport
	if base.Transport != nil {
		inner = base.Transport
	}
	out := *base
	out.Transport = &originPinnedTransport{inner: inner, allow: allow, logger: logger, origin: serverURL}
	basePolicy := netutil.OriginRedirectPolicy(serverURL)
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := basePolicy(req, via); err != nil {
			// Deterministic refusal — the redirect leg is the primary
			// 307/308 credential-walk threat, and net/http would otherwise
			// re-classify the error as retryable; stop the caller's retry
			// budget here too (review round 2).
			return &util.PermanentError{Err: fmt.Errorf("origin policy: %w", err)}
		}
		return nil
	}
	return &out, nil
}

// originPinnedTransport enforces the origin pin on EVERY request this
// client issues — a policy gap cannot slip through a caller that forgets
// CheckRedirect. Redirect HOPS normally fail closed at CheckRedirect
// before reaching here (defense in depth: this check would still refuse
// them). A refusal is logged (WARN; the target URL is userinfo- AND
// query-redacted) and returned as a PermanentError naming the policy.
type originPinnedTransport struct {
	inner  http.RoundTripper
	allow  func(*url.URL) error
	logger *slog.Logger
	origin string

	// extra is the per-issuer allowlist widening (NENYA-470, review r2):
	// origins the RFC 9728 protected-resource metadata listed as issuing
	// ASes — the widening the single-origin design note promised, never a
	// blanket second origin. Guarded by mu: widened once per discovery,
	// consulted on every request.
	mu    sync.Mutex
	extra []*url.URL
}

// maxIssuerAllowlist bounds the widening budget (NENYA-470): a hostile
// metadata document must not grow the policy surface without bound.
const maxIssuerAllowlist = 8

// AllowIssuers widens a policy-pinned client with a PER-ISSUER allowlist
// (NENYA-470 review r2): after this call the client also accepts requests
// whose origin matches one of the listed issuers, each under the same
// secure-origin rules the pin applies relative to that issuer
// (netutil.SameOriginSecure). Unparseable, host-less, or non-http(s)
// entries are skipped (the discovery loop counts real attempts). A client
// that is not policy-pinned is REJECTED — widening is only meaningful on
// the pinned transport; everything else fails closed.
func AllowIssuers(c *http.Client, issuers []string) error {
	if c == nil || c.Transport == nil {
		return fmt.Errorf("issuer widening requires a policy-pinned client")
	}
	pt, ok := c.Transport.(*originPinnedTransport)
	if !ok {
		return fmt.Errorf("issuer widening requires a policy-pinned client, transport is %T", c.Transport)
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if len(pt.extra)+len(issuers) > maxIssuerAllowlist {
		return fmt.Errorf("issuer allowlist budget exhausted (%d held + %d requested > %d)", len(pt.extra), len(issuers), maxIssuerAllowlist)
	}
	for _, issuer := range issuers {
		if issuer == "" {
			continue
		}
		u, err := url.Parse(issuer)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		pt.extra = append(pt.extra, u)
	}
	return nil
}

// allowExtra consults the widened per-issuer anchors (NENYA-470): each
// listed issuer origin admits targets under the same secure-origin rules
// the pin applies relative to that issuer. Nil when any anchor matches.
func (t *originPinnedTransport) allowExtra(target *url.URL) error {
	t.mu.Lock()
	anchors := make([]*url.URL, len(t.extra))
	copy(anchors, t.extra)
	t.mu.Unlock()
	for _, anchor := range anchors {
		if netutil.SameOriginSecure(anchor, target) == nil {
			return nil
		}
	}
	return fmt.Errorf("origin not in the pinned or issuer-allowlisted set")
}

func (t *originPinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	err := t.allow(req.URL)
	if err != nil {
		if aerr := t.allowExtra(req.URL); aerr != nil {
			if t.logger != nil {
				t.logger.Warn("oauth origin policy refused request",
					"origin", t.origin,
					"target", netutil.SafeURL(req.URL.String()),
					"err", err)
			}
			// Deterministic refusal: stop the caller's retry budget at the
			// first answer instead of burning tokenExchangeAttempts on it.
			return nil, &util.PermanentError{Err: fmt.Errorf("origin policy: %w", err)}
		}
	}
	return t.inner.RoundTrip(req)
}
