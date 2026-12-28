package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/nenya/internal/util"
)

// resourceWellKnownRoot is the RFC 9728 §5 well-known path.
const resourceWellKnownRoot = "/.well-known/oauth-protected-resource"

// maxResourceMetadataBytes bounds the metadata body read.
const maxResourceMetadataBytes = 1 << 20

// resourceMetadataAttempts is the transient-error retry budget for the
// candidate probe (AGENTS §8's discovery-fetch mandate).
const resourceMetadataAttempts = 3

// ResourceMetadata is the RFC 9728 §3 protected-resource metadata
// subset the upstream MCP client consumes: the resource identifier
// (REQUIRED) and the authorization servers that can issue tokens for
// it (the colocated case has one entry — the MCP server's own issuer).
type ResourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers,omitempty"`
	ScopesSupported      []string `json:"scopes_supported,omitempty"`
}

// ResourceWellKnownURLs derives the RFC 9728 §5 protected-resource
// metadata candidates for an MCP server URL: the path-inserted form,
// then the root form (the protected resource is the MCP server — its
// scheme and host are the discovery anchors, mirroring WellKnownURLs).
func ResourceWellKnownURLs(serverURL string) ([]string, error) {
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
		out = append(out, base+resourceWellKnownRoot+path)
	}
	out = append(out, base+resourceWellKnownRoot)
	return out, nil
}

// ParseResourceMetadata decodes RFC 9728 §3 metadata, requiring the
// resource field (§3.3 REQUIRED). The resource identifier is NOT validated
// against the serverURL by design (review r2 [L], documented tradeoff):
// the document is fetched from the SERVER'S OWN origin under the origin
// policy, so the origin already attests the identity binding; a stricter
// resource≈serverURL comparison would reject legitimate deployments that
// publish their resource under a different but alias-URI spelling.
func ParseResourceMetadata(body []byte) (*ResourceMetadata, error) {
	var m ResourceMetadata
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("decoding protected-resource metadata: %w", err)
	}
	if m.Resource == "" {
		return nil, fmt.Errorf("protected-resource metadata carries no resource")
	}
	return &m, nil
}

// FetchResourceMetadata probes the well-known candidates in order (the
// first 200 response carrying a parseable document wins). A nil client
// is rejected — the caller owns its timeouts. Transport blips retry the
// whole probe (AGENTS §8's discovery-fetch mandate).
func FetchResourceMetadata(ctx context.Context, client *http.Client, serverURL string) (*ResourceMetadata, error) {
	if client == nil {
		return nil, fmt.Errorf("resource-metadata fetch requires an HTTP client with explicit timeouts")
	}
	urls, err := ResourceWellKnownURLs(serverURL)
	if err != nil {
		return nil, err
	}
	var meta *ResourceMetadata
	rerr := util.DoWithRetry(ctx, resourceMetadataAttempts, func() error {
		m, ferr := probeResourceCandidates(ctx, client, urls)
		if ferr != nil {
			return ferr
		}
		meta = m
		return nil
	})
	if rerr != nil {
		return nil, fmt.Errorf("fetching protected-resource metadata: %w", rerr)
	}
	return meta, nil
}

// probeResourceCandidates walks the candidate URLs once.
func probeResourceCandidates(ctx context.Context, client *http.Client, urls []string) (*ResourceMetadata, error) {
	var lastErr error
	for _, u := range urls {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxResourceMetadataBytes))
		_ = resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("resource metadata %d at %s", resp.StatusCode, u)
			continue
		}
		m, perr := ParseResourceMetadata(body)
		if perr != nil {
			// A 200 with an unparseable body (a foreign app answering at
			// the well-known path) falls through to the NEXT candidate —
			// it does not abort the pass (round-2 M regression).
			lastErr = perr
			continue
		}
		return m, nil
	}
	return nil, lastErr
}
