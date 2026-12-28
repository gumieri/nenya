package oauth

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Pin-first tests for the OAuth origin-policy client (NENYA-475): every
// request the OAuth surface makes — discovery probe, token POST,
// registration POST — must stay on the configured MCP server origin, and
// redirects must refuse cross-origin hops and plaintext downgrades.
// Server-supplied metadata can otherwise aim the token POST — which
// carries Basic client credentials plus an authorization code or refresh
// token — at any host, and net/http re-POSTs bodies transparently on
// 307/308. Peer: LiteLLM #59547 (host policy + no-follow on OAuth
// discovery/token/registration requests).
// ---------------------------------------------------------------------------

func policyTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func mustPolicyClient(t *testing.T, serverURL string, base *http.Client) *http.Client {
	t.Helper()
	client, err := NewPolicyClient(serverURL, base, policyTestLogger())
	if err != nil {
		t.Fatalf("NewPolicyClient(%q): %v", serverURL, err)
	}
	return client
}

// foreignTokenServer records every hit and answers with a valid token
// body, so a policy gap (the request actually LANDING on the foreign
// host) is observable through the hit counter.
func foreignTokenServer(t *testing.T) (*httptest.Server, *int64) {
	t.Helper()
	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"leaked","token_type":"bearer"}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func metadataBody(issuer, authorizationEndpoint, tokenEndpoint string) string {
	// The issuer is EXPLICIT (RFC 8414 §4.3): probeCandidates validates it
	// against the discovery anchor, so tests whose metadata points the
	// token endpoint at ANOTHER host pass the SERVING origin here — the
	// refusal under test is the endpoint host, never the issuer.
	return `{"issuer":"` + issuer + `","authorization_endpoint":"` + authorizationEndpoint +
		`","token_endpoint":"` + tokenEndpoint + `"}`
}

// TestPolicyClientRejectsNilBase pins the fail-closed nil handling
// (review round 1, finding 3): a nil base client must be refused — the
// caller owns explicit timeouts (AGENTS §4); a silent timeout-less
// fallback would reintroduce the wedge class tokenPOST guards against.
func TestPolicyClientRejectsNilBase(t *testing.T) {
	client, err := NewPolicyClient("https://mcp.example.com", nil, nil)
	if err == nil || client != nil {
		t.Fatalf("a nil base client must be refused, got client=%v err=%v", client, err)
	}
}

// TestFetchServerMetadataRejectsNilClient pins the fail-closed nil
// handling on the discovery path (review round 2, blocking finding): no
// http.DefaultClient fallback may remain — the doc and the code must
// never disagree again (the implementer's round-1 fix changed the doc
// but not the code; this pin closes that gap).
func TestFetchServerMetadataRejectsNilClient(t *testing.T) {
	_, err := FetchServerMetadata(context.Background(), nil, "https://mcp.example.com")
	if err == nil {
		t.Fatal("a nil client must be refused on discovery (the caller owns explicit timeouts)")
	}
	if !strings.Contains(err.Error(), "explicit timeouts") {
		t.Fatalf("refusal must name the timeout contract, got: %v", err)
	}
}

// TestPolicyClientRefusesForeignTokenEndpointHost pins the host policy:
// metadata served by the configured server that points the token
// endpoint at ANOTHER host must be refused without a single request
// reaching that host.
func TestPolicyClientRefusesForeignTokenEndpointHost(t *testing.T) {
	foreign, hits := foreignTokenServer(t)
	home := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(metadataBody("http://"+r.Host, foreign.URL+"/auth", foreign.URL+"/token")))
	}))
	t.Cleanup(home.Close)

	var warnBuf bytes.Buffer
	client, cerr := NewPolicyClient(home.URL, &http.Client{Timeout: 5 * time.Second}, slog.New(slog.NewTextHandler(&warnBuf, nil)))
	if cerr != nil {
		t.Fatalf("NewPolicyClient: %v", cerr)
	}
	m, err := FetchServerMetadata(context.Background(), client, home.URL)
	if err != nil {
		t.Fatalf("same-host discovery must stay allowed: %v", err)
	}
	_, err = ExchangeCode(context.Background(), client, m, "cid", "secret", "http://localhost/cb", "verifier", "code")
	if err == nil {
		t.Fatal("a foreign-host token endpoint must be refused by the origin policy")
	}
	if !strings.Contains(err.Error(), "origin policy") {
		t.Fatalf("refusal must name the origin policy, got: %v", err)
	}
	if got := atomic.LoadInt64(hits); got != 0 {
		t.Fatalf("foreign host received %d requests; want 0 (credentials must never leave the pinned origin)", got)
	}
	// Retry-stop pin (review round 2): the PermanentError must stop the
	// token-exchange budget at the FIRST attempt — exactly one policy
	// WARN, not one per retried attempt.
	if warns := strings.Count(warnBuf.String(), "oauth origin policy refused request"); warns != 1 {
		t.Fatalf("expected exactly 1 policy WARN (first-attempt stop), got %d:\n%s", warns, warnBuf.String())
	}
}

// TestPolicyClientRefusesCrossHostTokenRedirect pins the redirect
// refusal: a 307 from the (same-host) token endpoint that re-POSTs the
// credentials to a foreign host must not be followed. net/http consults
// CheckRedirect before the transport sees the hop, so the refusal comes
// from the redirect policy — it must still NAME the differing origin.
func TestPolicyClientRefusesCrossHostTokenRedirect(t *testing.T) {
	foreign, hits := foreignTokenServer(t)
	home := httptest.NewServer(http.NotFoundHandler())
	home.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(metadataBody(home.URL, home.URL+"/auth", home.URL+"/token")))
		case "/token":
			http.Redirect(w, r, foreign.URL+"/token", http.StatusTemporaryRedirect)
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(home.Close)

	client := mustPolicyClient(t, home.URL, &http.Client{Timeout: 5 * time.Second})
	m, err := FetchServerMetadata(context.Background(), client, home.URL)
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	_, err = ExchangeCode(context.Background(), client, m, "cid", "secret", "http://localhost/cb", "verifier", "code")
	if err == nil {
		t.Fatal("a cross-host 307 on the token POST must be refused")
	}
	if !strings.Contains(err.Error(), "different origin") {
		t.Fatalf("redirect refusal must name the differing origin, got: %v", err)
	}
	if got := atomic.LoadInt64(hits); got != 0 {
		t.Fatalf("foreign host received %d requests via redirect; want 0", got)
	}
}

// TestPolicyClientFollowsSameHostRedirect guards against over-refusal:
// a same-host redirect chain stays allowed and the exchange completes.
func TestPolicyClientFollowsSameHostRedirect(t *testing.T) {
	home := httptest.NewServer(http.NotFoundHandler())
	home.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(metadataBody(home.URL, home.URL+"/auth", home.URL+"/token")))
		case "/token":
			http.Redirect(w, r, home.URL+"/token2", http.StatusTemporaryRedirect)
		case "/token2":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"ok","token_type":"bearer"}`))
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(home.Close)

	client := mustPolicyClient(t, home.URL, &http.Client{Timeout: 5 * time.Second})
	m, err := FetchServerMetadata(context.Background(), client, home.URL)
	if err != nil {
		t.Fatalf("discovery: %v", err)
	}
	tokens, err := ExchangeCode(context.Background(), client, m, "cid", "secret", "http://localhost/cb", "verifier", "code")
	if err != nil {
		t.Fatalf("same-host redirect chain must stay allowed: %v", err)
	}
	if tokens == nil || tokens.AccessToken != "ok" {
		t.Fatalf("token exchange over a same-host redirect returned %+v", tokens)
	}
}

// TestPolicyClientRefusesUnparseableOrigin pins fail-closed behavior: an
// unparseable server URL refuses every request rather than falling back
// to net/http's permissive default.
func TestPolicyClientRefusesUnparseableOrigin(t *testing.T) {
	client, err := NewPolicyClient("://not-a-url", &http.Client{Timeout: 5 * time.Second}, policyTestLogger())
	if err != nil {
		t.Fatalf("constructor must succeed even with an unparseable pin (fail closed at request time): %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com/x", nil)
	if err != nil {
		t.Fatalf("request build: %v", err)
	}
	_, err = client.Do(req)
	if err == nil {
		t.Fatal("an unparseable pinned origin must refuse every request")
	}
	if !strings.Contains(err.Error(), "origin policy") {
		t.Fatalf("refusal must name the origin policy, got: %v", err)
	}
}
