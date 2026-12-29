package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/util"
)

// Well-known path suffixes: the RFC 8414 §3 authorization-server
// metadata endpoint and the OIDC discovery fallback many authorization
// servers serve instead. The path-inserted form is tried first when the
// MCP server URL carries a path; the trailing slash is trimmed
// cosmetically (RFC 8414 would carry it verbatim — harmless here).
const (
	wellKnownRoot = "/.well-known/oauth-authorization-server"
	oidcWellKnown = "/.well-known/openid-configuration"
)

// WellKnownURLs derives the metadata candidate URLs for an MCP server
// at serverURL: the RFC 8414 path-inserted form, the RFC 8414 root
// form, then the OIDC discovery fallback (several authorization
// servers serve only openid-configuration). The MCP server URL is the
// PROTECTED RESOURCE — its scheme and host are the authorization-server
// issuer candidates. NENYA-470: the NON-colocated case is covered by
// FetchServerMetadataForResource — on colocated-discovery failure it
// consults the RFC 9728 protected-resource metadata (the challenge-
// header resource_metadata URI pointer is not parsed; the §5 well-known
// paths are derivable and cover the same document).
func WellKnownURLs(serverURL string) ([]string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("parsing MCP server URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("MCP server URL must be http(s), got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("MCP server URL requires a host, got %q", serverURL)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("MCP server URL must not carry a query or fragment")
	}
	base := u.Scheme + "://" + u.Host
	path := strings.TrimSuffix(u.Path, "/")
	out := []string{}
	if path != "" {
		out = append(out, base+wellKnownRoot+path)
	}
	out = append(out, base+wellKnownRoot, base+oidcWellKnown)
	return out, nil
}

// ParseServerMetadata decodes RFC 8414 §2 metadata, requiring the two
// endpoints the authorization-code flow cannot proceed without
// (authorization_endpoint, token_endpoint). The registration endpoint is
// optional (a pre-registered client_id skips DCR).
func ParseServerMetadata(body []byte) (*ServerMetadata, error) {
	var m ServerMetadata
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("decoding authorization-server metadata: %w", err)
	}
	if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" {
		return nil, fmt.Errorf("authorization-server metadata missing required endpoints (authorization_endpoint, token_endpoint)")
	}
	return &m, nil
}

// metadataFetchTimeout bounds each well-known probe: discovery happens
// at gateway build/reload, and a slow authorization server must not
// wedge the start-up path.
const metadataFetchTimeout = 10 * time.Second

// FetchServerMetadata probes the candidate well-known URLs in order and
// returns the first valid metadata document. Non-200 and undecodable
// responses fall through to the next candidate; the LAST error is
// returned when every candidate fails. A nil client is refused — the
// caller owns explicit timeouts (AGENTS §4), matching
// FetchResourceMetadata and tokenPOST; production builds its client
// through NewPolicyClient (NENYA-475). Transient transport failures
// retry the whole candidate pass once on ANY failure (transport errors,
// non-200s,
// undecodable bodies — the classification split is a part-2 refinement;
// AGENTS §8 puts this fetch class under transient retry, and the local
// bounded pass-retry satisfies it — a util.DoWithRetry refactor here is a
// deferred cleanup, NOT something the util import already did).
func FetchServerMetadata(ctx context.Context, client *http.Client, serverURL string) (*ServerMetadata, error) {
	if client == nil {
		return nil, fmt.Errorf("discovery requires an HTTP client with explicit timeouts")
	}
	urls, err := WellKnownURLs(serverURL)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(250 * time.Millisecond):
			}
		}
		m, perr := probeCandidates(ctx, client, urls)
		if perr == nil {
			return m, nil
		}
		var pe *util.PermanentError
		if errors.As(perr, &pe) {
			// Deterministic refusal (the origin policy): a second pass
			// would burn the budget for the identical answer (review r2 —
			// this loop sits on the NENYA-470 fallback's hot path).
			return nil, fmt.Errorf("authorization-server discovery failed for %q: %w", serverURL, perr)
		}
		lastErr = perr
	}
	return nil, fmt.Errorf("authorization-server discovery failed for %q: %w", serverURL, lastErr)
}

// resourceMetadataIssuers is the bound on authorization_servers entries
// consulted per discovery (NENYA-470): a hostile metadata document must
// not turn one discovery into an unbounded fetch campaign.
const resourceMetadataIssuers = 4

// FetchServerMetadataForResource resolves the authorization-server
// metadata for an MCP server (NENYA-470): the colocated-authorization-
// server assumption first (RFC 8414 against the server's own scheme+host),
// and on failure the RFC 9728 §5 protected-resource metadata — its
// authorization_servers list names the issuer(s) that can issue tokens
// for the resource when the AS is NOT colocated. Each listed issuer
// (bounded) gets an RFC 8414 fetch, and the first parseable document wins;
// per-issuer errors are carried into the summary so a policy refusal
// never masquerades as a 404. Before any cross-origin fetch the client's
// origin pin is widened to the listed issuers (AllowIssuers — per-issuer
// allowlist, never a blanket second origin); a client that cannot widen
// fails closed.
//
// Latency composition (review r2): the failure path is bounded only by
// the caller's context — colocated probes + resource-metadata retries +
// up to resourceMetadataIssuers issuer fetches (each with its own pass
// retries) can sum to minutes. Callers with a tight deadline (the 30s
// refresh window) time out on the non-colocated path: fail-closed, never
// a partial answer. A nil client is rejected — the caller owns its
// timeouts.
func FetchServerMetadataForResource(ctx context.Context, client *http.Client, serverURL string) (*ServerMetadata, error) {
	if client == nil {
		return nil, fmt.Errorf("discovery requires an HTTP client with explicit timeouts")
	}
	m, err := FetchServerMetadata(ctx, client, serverURL)
	if err == nil {
		return m, nil
	}
	rmeta, rerr := FetchResourceMetadata(ctx, client, serverURL)
	if rerr != nil {
		return nil, fmt.Errorf("authorization-server discovery failed for %q (RFC 9728 protected-resource metadata also unusable: %v): %w", serverURL, rerr, err)
	}
	if len(rmeta.AuthorizationServers) == 0 {
		return nil, fmt.Errorf("protected-resource metadata for %q lists no authorization_servers: %w", serverURL, err)
	}
	issuers := rmeta.AuthorizationServers
	return resolveViaIssuers(ctx, client, serverURL, issuers, err)
}

// resolveViaIssuers runs the RFC 9728 issuer phase (NENYA-470): bound the
// listed issuers, filter to fetchable anchors (pre-network failures are
// not attempts — review r3 [C]), widen the client's pin to them, and probe
// each until one serves a §4.3-valid document. colocatedErr is carried
// into every failure summary so the operator sees both axes.
func resolveViaIssuers(ctx context.Context, client *http.Client, serverURL string, listed []string, colocatedErr error) (*ServerMetadata, error) {
	issuers := listed
	if len(issuers) > resourceMetadataIssuers {
		issuers = issuers[:resourceMetadataIssuers]
	}
	// Filter to FETCHABLE anchors first so the widening and the fetch loop
	// agree on the attempted set (review r3 [C]: an entry that fails
	// pre-network — unparseable, host-less, non-http(s) — is not an
	// attempt and must not inflate "none of %d").
	fetchable := make([]string, 0, len(issuers))
	for _, issuer := range issuers {
		if issuer == "" {
			continue
		}
		if u, perr := url.Parse(issuer); perr != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		fetchable = append(fetchable, issuer)
	}
	if len(fetchable) == 0 {
		return nil, fmt.Errorf("protected-resource metadata for %q listed no usable authorization servers: %w", serverURL, colocatedErr)
	}
	// Widen BEFORE the first cross-origin fetch: without this the pinned
	// client refuses every issuer probe and the fallback is dead in
	// production (review r2 [H]).
	if aerr := AllowIssuers(client, fetchable); aerr != nil {
		return nil, fmt.Errorf("issuer allowlist widening refused for %q: %v (colocated discovery error: %w)", serverURL, aerr, colocatedErr)
	}
	var issuerErrs []string
	attempted := 0
	for _, issuer := range fetchable {
		attempted++
		im, aerr := FetchServerMetadata(ctx, client, issuer)
		if aerr == nil {
			return im, nil
		}
		issuerErrs = append(issuerErrs, fmt.Sprintf("%s: %v", netutil.SafeURL(issuer), aerr))
		// No break on PermanentError (review r4): post-widening a direct
		// issuer fetch cannot hit a transport-level policy refusal
		// (allowExtra admits every looped anchor) — the remaining class is
		// CheckRedirect refusing a redirect to an origin OUTSIDE the
		// anchors, which is PER-ISSUER behavior. One hostile issuer that
		// 307s to a foreign origin must not abort fetchable siblings.
	}
	if len(issuerErrs) > 0 {
		return nil, fmt.Errorf("none of %d RFC 9728-listed authorization servers serves usable metadata for %q (colocated error: %v; per-issuer: %s)",
			attempted, serverURL, colocatedErr, strings.Join(issuerErrs, "; "))
	}
	return nil, fmt.Errorf("protected-resource metadata for %q listed no usable authorization servers: %w", serverURL, colocatedErr)
}

// issuerFromWellKnownURL derives the RFC 8414 §3.1 issuer identifier for a
// well-known metadata URL: the URL with the well-known suffix REMOVED —
// prefix plus any tail AFTER it, trailing slash normalized. The
// path-inserted form's issuer carries that path segment
// (`host/.well-known/oauth-authorization-server/tenant1` ⇒ `host/tenant1`,
// review r3: the prefix-only derivation rejected compliant tenant-only
// issuers); the root and OIDC-fallback forms have no tail, so the rule
// collapses to the prefix there.
func issuerFromWellKnownURL(u string) string {
	for _, suffix := range []string{wellKnownRoot, oidcWellKnown} {
		if idx := strings.Index(u, suffix); idx >= 0 {
			return strings.TrimSuffix(u[:idx]+u[idx+len(suffix):], "/")
		}
	}
	return u
}

// normalizeIssuer applies RFC 3986 §6.2.2 comparison preparation: scheme
// and host are case-insensitive (the path is NOT — it keeps its case), and
// repeated trailing slashes collapse, so legal-but-odd documents compare
// equal (review r3).
func normalizeIssuer(u string) string {
	s := u
	if idx := strings.Index(s, "://"); idx >= 0 {
		rest := s[idx+3:]
		hostEnd := len(rest)
		for i := 0; i < len(rest); i++ {
			if c := rest[i]; c == '/' || c == '?' || c == '#' {
				hostEnd = i
				break
			}
		}
		authority := rest[:hostEnd]
		// RFC 3986 §6.2.2: the host folds, userinfo does NOT — split the
		// authority at its last '@' before folding (review r4; OAuth
		// issuers must not carry userinfo, so this is strictness, not
		// exploit-prevention).
		if at := strings.LastIndex(authority, "@"); at >= 0 {
			authority = authority[:at+1] + strings.ToLower(authority[at+1:])
		} else {
			authority = strings.ToLower(authority)
		}
		s = strings.ToLower(s[:idx]) + "://" + authority + rest[hostEnd:]
	}
	for strings.HasSuffix(s, "//") {
		s = strings.TrimSuffix(s, "/")
	}
	return strings.TrimSuffix(s, "/")
}

// probeCandidates runs one pass over the well-known candidates.
func probeCandidates(ctx context.Context, client *http.Client, urls []string) (*ServerMetadata, error) {
	var lastErr error
	var mismatchErr error
	for _, u := range urls {
		cctx, cancel := context.WithTimeout(ctx, metadataFetchTimeout)
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			// Status before read: a non-200 body is never needed.
			_ = resp.Body.Close()
			cancel()
			lastErr = fmt.Errorf("metadata probe %q: HTTP %d", u, resp.StatusCode)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		m, perr := ParseServerMetadata(body)
		if perr != nil {
			lastErr = perr
			continue
		}
		// RFC 8414 §4.3: the metadata issuer MUST match the discovery
		// anchor. NENYA-470 makes the anchor metadata-chosen (the RFC 9728
		// fallback fetches from a listed issuer), so a mismatching document
		// is rejected, not trusted (review r2). Trailing-slash normalized.
		expected := issuerFromWellKnownURL(u)
		if normalizeIssuer(m.Issuer) != normalizeIssuer(expected) {
			mismatchErr = fmt.Errorf("metadata issuer %q does not match the discovery anchor %q", netutil.SafeURL(m.Issuer), netutil.SafeURL(expected))
			continue
		}
		return m, nil
	}
	if mismatchErr != nil {
		// An issuer mismatch is more diagnostic than the transport/404
		// noise of later candidates — surface it instead of letting the
		// OIDC fallback's 404 overwrite the rejection reason (review r2).
		return nil, mismatchErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no metadata candidates")
	}
	return nil, lastErr
}
