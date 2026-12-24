package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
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
// issuer candidates. NOTE: the RFC 9728 protected-resource discovery
// (401 + WWW-Authenticate → /.well-known/oauth-protected-resource) is
// NOT implemented — the colocated-authorization-server case only
// (b5288a01 part 2 tracks it).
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
		lastErr = perr
	}
	return nil, fmt.Errorf("authorization-server discovery failed for %q: %w", serverURL, lastErr)
}

// probeCandidates runs one pass over the well-known candidates.
func probeCandidates(ctx context.Context, client *http.Client, urls []string) (*ServerMetadata, error) {
	var lastErr error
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
		return m, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no metadata candidates")
	}
	return nil, lastErr
}
