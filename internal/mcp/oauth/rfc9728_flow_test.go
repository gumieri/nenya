package oauth

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// NENYA-470 pins: authorization-server discovery resolves the NON-colocated
// case through RFC 9728 protected-resource metadata (failure-driven — the
// colocated path never consults it), the fallback runs through the POLICY
// client with the per-issuer allowlist widening (review r2 [H]: the
// production session client is origin-pinned, so the round-1 plain-client
// fixtures could not see the refusals), listed-issuer metadata is issuer-
// validated (RFC 8414 §4.3), and every failure mode fails closed.

const asMetadataBody = `{"issuer":"ISSUER","authorization_endpoint":"ISSUER/authorize","token_endpoint":"ISSUER/token"}`

// asOriginWithMetadata serves the RFC 8414 document at both the
// path-inserted and root well-known forms, issuer-identifying as its own
// origin.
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

// policyClientFor wraps a fixture origin in the production policy client —
// the exact construction the session uses (gateway.go NewPolicyClient), so
// the pins exercise the same origin pin the fallback must widen.
func policyClientFor(t *testing.T, serverURL string) *http.Client {
	t.Helper()
	c, err := NewPolicyClient(serverURL, &http.Client{Timeout: 5 * time.Second}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("policy client construction: %v", err)
	}
	return c
}

func resourceIdentifier(r *http.Request) string {
	return "http://" + r.Host + "/mcp"
}

// TestFetchServerMetadataForResource_NonColocated pins the RFC 9728
// fallback through the POLICY client: the MCP server origin serves NO
// authorization-server metadata (the colocated discovery fails) but its
// protected-resource metadata names a second origin as the issuing AS —
// the pin widens to the LISTED issuer and discovery resolves against its
// RFC 8414 document (review r2 [H]: unwidened, this is refused as
// "different origin refused" and the fallback is dead in production).
func TestFetchServerMetadataForResource_NonColocated(t *testing.T) {
	as := asOriginWithMetadata(t)
	defer as.Close()

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration":
			w.WriteHeader(http.StatusNotFound) // no colocated AS here
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s"]}`, resourceIdentifier(r), as.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err != nil {
		t.Fatalf("non-colocated discovery must resolve via RFC 9728: %v", err)
	}
	if meta.TokenEndpoint != as.URL+"/token" || meta.AuthorizationEndpoint != as.URL+"/authorize" {
		t.Fatalf("discovered endpoints must come from the LISTED issuer, got %+v", meta)
	}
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

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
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

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err == nil {
		t.Fatalf("nothing usable must fail closed, got %+v", meta)
	}
	if !strings.Contains(err.Error(), "protected-resource metadata also unusable") {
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

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err == nil {
		t.Fatalf("resource metadata without authorization_servers must fail closed, got %+v", meta)
	}
	if !strings.Contains(err.Error(), "lists no authorization_servers") {
		t.Fatalf("failure must name the empty list, got: %v", err)
	}
}

// TestFetchServerMetadataForResource_BoundToFourIssuers pins the consult
// bound: a metadata document listing FIVE issuers gets only the first four
// fetched — a working fifth issuer must NOT rescue the discovery (a
// hostile document cannot turn one discovery into an unbounded campaign).
func TestFetchServerMetadataForResource_BoundToFourIssuers(t *testing.T) {
	fifth := asOriginWithMetadata(t) // never consulted
	defer fifth.Close()

	dead := []string{"http://127.0.0.1:1", "http://127.0.0.1:2", "http://127.0.0.1:3", "http://127.0.0.1:4"}
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s","%s","%s","%s","%s"]}`,
				resourceIdentifier(r), dead[0], dead[1], dead[2], dead[3], fifth.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err == nil {
		t.Fatalf("the bound must hold: a working fifth issuer must not be consulted, got %+v", meta)
	}
	if !strings.Contains(err.Error(), "none of 4") {
		t.Fatalf("failure must report the attempted-issuer count, got: %v", err)
	}
}

// TestFetchServerMetadataForResource_FirstParseableWins pins the ordering:
// with two working issuers listed, the FIRST listed one's document is
// returned.
func TestFetchServerMetadataForResource_FirstParseableWins(t *testing.T) {
	as1 := asOriginWithMetadata(t)
	defer as1.Close()
	as2 := asOriginWithMetadata(t)
	defer as2.Close()

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s","%s"]}`,
				resourceIdentifier(r), as1.URL, as2.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err != nil {
		t.Fatalf("discovery must resolve via the first listed issuer: %v", err)
	}
	if meta.TokenEndpoint != as1.URL+"/token" {
		t.Fatalf("first-parseable-wins violated: got endpoints from %+v", meta)
	}
}

// TestFetchServerMetadataForResource_GarbageIssuersSkipped pins the skip
// semantics: empty and malformed issuer entries are skipped (widening and
// fetch loop) and a valid trailing entry still resolves.
func TestFetchServerMetadataForResource_GarbageIssuersSkipped(t *testing.T) {
	as := asOriginWithMetadata(t)
	defer as.Close()

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["","not a url","%s"]}`,
				resourceIdentifier(r), as.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err != nil {
		t.Fatalf("garbage entries must be skipped, discovery resolves via the valid issuer: %v", err)
	}
	if meta.TokenEndpoint != as.URL+"/token" {
		t.Fatalf("endpoints must come from the valid issuer, got %+v", meta)
	}
}

// TestFetchServerMetadata_IssuerMismatchRejected pins the RFC 8414 §4.3
// validation: a metadata document whose issuer does not match the
// discovery anchor is rejected (NENYA-470 makes the anchor
// metadata-chosen, so the match is the only identity attestation).
func TestFetchServerMetadata_IssuerMismatchRejected(t *testing.T) {
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/oauth-authorization-server") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"issuer":"https://elsewhere.example","authorization_endpoint":"https://elsewhere.example/authorize","token_endpoint":"https://elsewhere.example/token"}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer as.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	meta, err := FetchServerMetadata(context.Background(), client, as.URL)
	if err == nil {
		t.Fatalf("a mismatching issuer document must be rejected, got %+v", meta)
	}
	if !strings.Contains(err.Error(), "does not match the discovery anchor") {
		t.Fatalf("failure must name the issuer mismatch, got: %v", err)
	}
}

// TestAllowIssuersRejectsPlainClients pins the widening's fail-closed
// contract: a client that is not policy-pinned cannot be widened (the
// production value of the fallback depends on the pin actually governing
// the issuer fetches).
func TestAllowIssuersRejectsPlainClients(t *testing.T) {
	if err := AllowIssuers(&http.Client{Timeout: time.Second}, []string{"https://as.example"}); err == nil {
		t.Fatal("widening a plain (unpinned) client must be refused")
	}
	if err := AllowIssuers(nil, []string{"https://as.example"}); err == nil {
		t.Fatal("widening a nil client must be refused")
	}
}

// TestAllowIssuersIsIdempotent pins the review r3 [H] fix: repeated
// fallback discoveries widen the SAME anchors — dedup by scheme://host
// makes widening idempotent, so the session's per-refresh-cycle discovery
// on a gateway-lifetime client can never exhaust the budget with
// duplicates.
func TestAllowIssuersIsIdempotent(t *testing.T) {
	as := httptest.NewServer(http.NotFoundHandler())
	defer as.Close()
	mcp := httptest.NewServer(http.NotFoundHandler())
	defer mcp.Close()

	client := policyClientFor(t, mcp.URL)
	for round := 0; round < 10; round++ {
		if err := AllowIssuers(client, []string{as.URL}); err != nil {
			t.Fatalf("round %d: re-widening the same issuer must be a no-op, got: %v", round, err)
		}
	}
}

// TestAllowIssuersDistinctBudget pins the budget's DISTINCT-anchor
// semantics: eight distinct issuer origins fit; a ninth is refused.
func TestAllowIssuersDistinctBudget(t *testing.T) {
	mcp := httptest.NewServer(http.NotFoundHandler())
	defer mcp.Close()
	client := policyClientFor(t, mcp.URL)

	for i := 0; i < maxIssuerAllowlist; i++ {
		origin := fmt.Sprintf("http://127.0.0.1:%d", 20000+i)
		if err := AllowIssuers(client, []string{origin}); err != nil {
			t.Fatalf("distinct anchor %d must fit the budget: %v", i+1, err)
		}
	}
	if err := AllowIssuers(client, []string{"http://127.0.0.1:29999"}); err == nil {
		t.Fatal("a ninth DISTINCT anchor must be refused")
	}
	if err := AllowIssuers(client, []string{"http://127.0.0.1:20000"}); err != nil {
		t.Fatalf("re-widening a held anchor must stay legal after the budget is full: %v", err)
	}
	// Case-folded dedup (review r4): a case spelling of a HELD origin is
	// the same anchor — it neither errors nor consumes a slot, and after
	// the budget is full it must still widen cleanly.
	if err := AllowIssuers(client, []string{"HTTP://127.0.0.1:20000"}); err != nil {
		t.Fatalf("a case variant of a held anchor must dedup (host folds): %v", err)
	}
}

// TestFetchServerMetadataForResource_PathScopedIssuer pins the RFC 8414
// §3.1 path-scoped issuer (review r3 [M]): an AS whose document lives at
// the path-inserted well-known with issuer `host/tenant1` — the anchor
// derivation must carry the post-suffix path, where the round-2
// prefix-only derivation rejected the compliant document.
func TestFetchServerMetadataForResource_PathScopedIssuer(t *testing.T) {
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		anchor := base + "/tenant1"
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server/tenant1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q}`,
				anchor, anchor+"/authorize", anchor+"/token")
		case "/.well-known/oauth-authorization-server", "/.well-known/openid-configuration":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.WriteHeader(http.StatusNotFound) // colocated-tenant case: no resource metadata needed
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL+"/tenant1")
	if err != nil {
		t.Fatalf("path-scoped (tenant) issuer must resolve: %v", err)
	}
	if meta.TokenEndpoint != mcp.URL+"/tenant1/token" {
		t.Fatalf("tenant endpoints must come from the path-scoped issuer, got %+v", meta)
	}
}

// TestFetchServerMetadata_IssuerCaseAndSlashNormalized pins the RFC 3986
// §6.2.2 normalization (review r3 [L]): uppercase scheme/host and
// trailing-slash variants in the document's issuer compare equal to the
// anchor.
func TestFetchServerMetadata_IssuerCaseAndSlashNormalized(t *testing.T) {
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/oauth-authorization-server") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"issuer":"HTTP://%s/", "authorization_endpoint":"http://%s/authorize","token_endpoint":"http://%s/token"}`,
				strings.ToUpper(r.Host), r.Host, r.Host)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer as.Close()

	meta, err := FetchServerMetadata(context.Background(), &http.Client{Timeout: 5 * time.Second}, as.URL)
	if err != nil {
		t.Fatalf("case/slash-normalized issuer must be accepted: %v", err)
	}
	if meta.TokenEndpoint != as.URL+"/token" {
		t.Fatalf("metadata: %+v", meta)
	}
}

// TestFetchServerMetadataForResource_IssuerRedirectFollowed pins the
// redirect lockstep (review r3 [L]): an issuer whose well-known URL 307s
// to a same-anchor path is FOLLOWED through the policy client — the
// base-origin redirect policy alone refused it, and the issuer loop's
// PermanentError break would have aborted the remaining issuers.
func TestFetchServerMetadataForResource_IssuerRedirectFollowed(t *testing.T) {
	as := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			http.Redirect(w, r, asMetaURL(r), http.StatusTemporaryRedirect)
		case "/meta":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, strings.ReplaceAll(asMetadataBody, "ISSUER", "http://"+r.Host))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer as.Close()
	_ = as

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s"]}`, resourceIdentifier(r), as.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err != nil {
		t.Fatalf("a same-anchor issuer redirect must be followed: %v", err)
	}
	if meta.TokenEndpoint != as.URL+"/token" {
		t.Fatalf("endpoints must come from the redirected issuer document, got %+v", meta)
	}
}

func asMetaURL(r *http.Request) string {
	return "http://" + r.Host + "/meta"
}

// TestFetchServerMetadataForResource_HostileRedirectDoesNotAbort pins the
// review r4 [L]: an issuer whose well-known URL 307s to a FOREIGN origin
// is refused (deterministic, recorded per-issuer), and the remaining
// fetchable issuers are still consulted — one hostile issuer must not
// abort the discovery (the removed PermanentError break did exactly that,
// because post-widening the only PermanentError class left is per-issuer
// redirect behavior, not something every sibling would hit).
func TestFetchServerMetadataForResource_HostileRedirectDoesNotAbort(t *testing.T) {
	hostile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://foreign.example/steal", http.StatusTemporaryRedirect)
	}))
	defer hostile.Close()
	good := asOriginWithMetadata(t)
	defer good.Close()

	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.WriteHeader(http.StatusNotFound)
		case "/.well-known/oauth-protected-resource":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"resource":"%s","authorization_servers":["%s","%s"]}`,
				resourceIdentifier(r), hostile.URL, good.URL)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mcp.Close()

	meta, err := FetchServerMetadataForResource(context.Background(), policyClientFor(t, mcp.URL), mcp.URL)
	if err != nil {
		t.Fatalf("a hostile issuer's redirect refusal must not abort fetchable siblings: %v", err)
	}
	if meta.TokenEndpoint != good.URL+"/token" {
		t.Fatalf("discovery must resolve via the good issuer, got %+v", meta)
	}
}
