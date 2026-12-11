package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// resourceWellKnownRoot is the RFC 9728 §5 well-known path.
const resourceWellKnownRoot = "/.well-known/oauth-protected-resource"

// maxResourceMetadataBytes bounds the metadata body read.
const maxResourceMetadataBytes = 1 << 20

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
// resource field (§3.3 REQUIRED).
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
// first 200 response carrying a parseable document wins); the client
// must carry explicit timeouts.
func FetchResourceMetadata(ctx context.Context, client *http.Client, serverURL string) (*ResourceMetadata, error) {
	if client == nil {
		return nil, fmt.Errorf("resource-metadata fetch requires an HTTP client with explicit timeouts")
	}
	urls, err := ResourceWellKnownURLs(serverURL)
	if err != nil {
		return nil, err
	}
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
			lastErr = perr
			continue
		}
		return m, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no candidate URLs for %q", serverURL)
	}
	return nil, fmt.Errorf("fetching protected-resource metadata: %w", lastErr)
}
