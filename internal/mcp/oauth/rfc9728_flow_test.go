package oauth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// NENYA-470 pins: authorization-server discovery resolves the NON-colocated
// case through RFC 9728 protected-resource metadata (failure-driven — the
// colocated path never consults it), and fails closed when neither axis
// yields a usable document.

const asMetadataBody = `{"issuer":"ISSUER","authorization_endpoint":"ISSUER/authorize","token_endpoint":"ISSUER/token"}`

// asOriginWithMetadata serves the RFC 8414 document at both the
// path-inserted and root well-known forms.
func asOriginWithMetadata(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/oauth-authorization-server") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, strings.ReplaceAll(asMetadataBody, "ISSUER", "http://"+r.Host))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
}

// TestFetchServerMetadataForResource_NonColocated pins the RFC 9728
// fallback: the MCP server origin serves NO authorization-server metadata
// (the colocated discovery fails) but its protected-resource metadata
// names a second origin as the issuing AS — discovery must resolve against
// the LISTED issuer's RFC 8414 document.
func TestFetchServerMetadataForResource_NonColocated(t *testing.T) {
	as := asOriginWithMetadata(t)
	defer as.Close()

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration":
			w.WriteHeader(http.StatusNotFound) // no colocated AS here
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s"]}`, mcpURL(t, r), as.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	meta, err := FetchServerMetadataForResource(context.Background(), client, mcp.URL)
	if err != nil {
		t.Fatalf("non-colocated discovery must resolve via RFC 9728: %v", err)
	}
	if meta.TokenEndpoint != as.URL+"/token" || meta.AuthorizationEndpoint != as.URL+"/authorize" {
		t.Fatalf("discovered endpoints must come from the LISTED issuer, got %+v", meta)
	}
}

func mcpURL(t *testing.T, r *http.Request) string {
	t.Helper()
	return "http://" + r.Host + "/mcp"
}

// TestFetchServerMetadataForResource_ColocatedNeverProbes pins the
// failure-driven ordering: when the colocated discovery succeeds, the
// protected-resource metadata endpoint is never fetched.
func TestFetchServerMetadataForResource_ColocatedNeverProbes(t *testing.T) {
	var resourceProbes int
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/oauth-authorization-server") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, strings.ReplaceAll(asMetadataBody, "ISSUER", "http://"+r.Host))
			return
		}
		if r.URL.Path == "/.well-known/oauth-protected-resource" {
			resourceProbes++
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mcp.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	meta, err := FetchServerMetadataForResource(context.Background(), client, mcp.URL)
	if err != nil {
		t.Fatalf("colocated discovery must succeed unchanged: %v", err)
	}
	if meta.TokenEndpoint != mcp.URL+"/token" {
		t.Fatalf("colocated endpoints must come from the server origin, got %+v", meta)
	}
	if resourceProbes != 0 {
		t.Fatalf("colocated success must never probe the RFC 9728 metadata, got %d probes", resourceProbes)
	}
}

// TestFetchServerMetadataForResource_NothingUsableFailsClosed pins the
// fail-closed summary: when neither the colocated discovery nor the RFC
// 9728 metadata yields a usable document, the error names BOTH axes (the
// operator sees the whole picture) and no endpoints are fabricated.
func TestFetchServerMetadataForResource_NothingUsableFailsClosed(t *testing.T) {
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mcp.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	meta, err := FetchServerMetadataForResource(context.Background(), client, mcp.URL)
	if err == nil {
		t.Fatalf("nothing usable must fail closed, got %+v", meta)
	}
	joined := err.Error()
	if !strings.Contains(joined, "protected-resource metadata also unusable") {
		t.Fatalf("failure must name the RFC 9728 axis too, got: %v", err)
	}
}

// TestFetchServerMetadataForResource_ListsNoIssuersFailsClosed pins the
// empty-list case: usable resource metadata WITHOUT authorization_servers
// cannot satisfy discovery — fail closed with the reason.
func TestFetchServerMetadataForResource_ListsNoIssuersFailsClosed(t *testing.T) {
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"resource":"https://mcp.example/mcp"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	meta, err := FetchServerMetadataForResource(context.Background(), client, mcp.URL)
	if err == nil {
		t.Fatalf("resource metadata without authorization_servers must fail closed, got %+v", meta)
	}
	if !strings.Contains(err.Error(), "lists no authorization_servers") {
		t.Fatalf("failure must name the empty list, got: %v", err)
	}
}
