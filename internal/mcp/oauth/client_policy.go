package oauth

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/url"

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
// (colocated authorization server, discovery.go's WellKnownURLs); when
// RFC 9728 protected-resource discovery lands (b5288a01 part 2) the pin
// widens into a per-issuer allowlist, not a blanket second origin.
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
}

func (t *originPinnedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.allow(req.URL); err != nil {
		if t.logger != nil {
			t.logger.Warn("oauth origin policy refused request",
				"origin", t.origin,
				"target", netutil.RedactURLQueryCredentials(netutil.RedactURLUserinfo(req.URL.String())),
				"err", err)
		}
		// Deterministic refusal: stop the caller's retry budget at the
		// first answer instead of burning tokenExchangeAttempts on it.
		return nil, &util.PermanentError{Err: fmt.Errorf("origin policy: %w", err)}
	}
	return t.inner.RoundTrip(req)
}
