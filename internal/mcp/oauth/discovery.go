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

// WellKnownURLs derives the RFC 8414 §3 metadata candidate URLs for an
// MCP server at serverURL: the path-inserted form first (an issuer with
// a path component carries the well-known under that path), then the
// root form. The MCP server URL is the PROTECTED RESOURCE — its scheme
// and host are the authorization-server issuer candidates.
func WellKnownURLs(serverURL string) ([]string, error) {
	u, err := url.Parse(serverURL)
	if err != nil {
		return nil, fmt.Errorf("parsing MCP server URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("MCP server URL must be http(s), got %q", u.Scheme)
	}
	base := u.Scheme + "://" + u.Host
	path := strings.TrimSuffix(u.Path, "/")
	out := []string{}
	if path != "" {
		out = append(out, base+wellKnownRoot+path)
	}
	out = append(out, base+wellKnownRoot)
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
// responses fall through to the next candidate; a failed probe is
// logged at debug by the caller — this function returns the LAST error
// when every candidate fails.
func FetchServerMetadata(ctx context.Context, client *http.Client, serverURL string) (*ServerMetadata, error) {
	urls, err := WellKnownURLs(serverURL)
	if err != nil {
		return nil, err
	}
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
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		cancel()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("metadata probe %q: HTTP %d", u, resp.StatusCode)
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
		lastErr = fmt.Errorf("no metadata candidates for %q", serverURL)
	}
	return nil, fmt.Errorf("authorization-server discovery failed for %q: %w", serverURL, lastErr)
}
