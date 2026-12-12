package mcp

// Pin for the part-2a Initialize gate (7915dcf5 slice 2, updated review
// round 1): an armed client authorizes BEFORE the transport connects —
// with the split contract, the boot fast path is EnsureAuthorized, so a
// client whose session holds no tokens fails with ErrNeedsAuth and the
// MCP endpoint sees ZERO requests (never an unauthenticated dispatch,
// NENYA-183; no network is touched at all). The interactive completion
// lives in AuthorizeInteractive (the wiring's out-of-band grant). The
// binding proof is the mutation: drop the Initialize gate and this pin
// goes red (the transport would hit the endpoint without a credential).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/internal/mcp/oauth"
)

func TestClientInitializeAuthorizesBeforeConnecting(t *testing.T) {
	var mcpHits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpHits.Add(1)
		http.Error(w, "the transport must not reach the endpoint before authorization", http.StatusInternalServerError)
	}))
	defer up.Close()

	t.Setenv("NENYA_TEST_CLIENT_SEAL_KEY", "12345678901234567890123456789012")
	key, err := oauth.ResolveSealKey(context.Background(), "env:NENYA_TEST_CLIENT_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := oauth.OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	session, err := oauth.NewSession(oauth.SessionConfig{
		ServerURL:   up.URL + "/mcp",
		RedirectURI: "http://127.0.0.1:0/callback",
		Store:       store,
		HTTPClient:  &http.Client{Timeout: 5 * time.Second},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("session: %v", err)
	}

	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    up.URL + "/mcp",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		OAuth:  session,
	})
	err = client.Initialize(context.Background())
	if err == nil {
		t.Fatal("a session without tokens must fail Initialize")
	}
	if !errors.Is(err, oauth.ErrNeedsAuth) {
		t.Fatalf("the failure must classify as ErrNeedsAuth, got %v", err)
	}
	if hits := mcpHits.Load(); hits != 0 {
		t.Fatalf("the transport must see zero requests before authorization, got %d", hits)
	}
}

// stubRefreshAuthServer serves discovery and a refresh-only token
// endpoint for the client-level refresh-retry pins (409): the refresh
// grant rotates to at-rotated-789/rt-rotated-012; invalid_grant mode
// fences. The refresh-call counter backs the single-flight and
// no-burn assertions.
type stubRefreshAuthServer struct {
	mu    sync.Mutex
	mode  string // "" (rotate) | "invalid_grant"
	calls int
	ts    *httptest.Server
}

func newStubRefreshAuthServer(t *testing.T) *stubRefreshAuthServer {
	t.Helper()
	a := &stubRefreshAuthServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 a.ts.URL,
			"authorization_endpoint": a.ts.URL + "/authorize",
			"token_endpoint":         a.ts.URL + "/token",
			"registration_endpoint":  a.ts.URL + "/register",
			"grant_types_supported":  []string{"authorization_code", "refresh_token"},
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") != "refresh_token" {
			http.Error(w, "refresh-only stub", http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		a.calls++
		mode := a.mode
		a.mu.Unlock()
		if r.PostForm.Get("refresh_token") != "rt-stale-999" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"unknown refresh token"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "invalid_grant":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"grant revoked"}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "at-rotated-789",
				"refresh_token": "rt-rotated-012",
				"token_type":    "bearer",
				"expires_in":    3600,
			})
		}
	})
	a.ts = httptest.NewServer(mux)
	t.Cleanup(a.ts.Close)
	return a
}

func (a *stubRefreshAuthServer) callsMade() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls
}

// seededRefreshSession builds an armed session whose store carries a
// STALE access token plus a live refresh token, loaded through the
// EnsureAuthorized fast path exactly as the wiring does.
func seededRefreshSession(t *testing.T, a *stubRefreshAuthServer, expiresIn time.Duration) *oauth.Session {
	t.Helper()
	t.Setenv("NENYA_TEST_CLIENT_SEAL_KEY", "12345678901234567890123456789012")
	key, err := oauth.ResolveSealKey(context.Background(), "env:NENYA_TEST_CLIENT_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := oauth.OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	tokens := oauth.StoredTokens{
		AccessToken:  "at-stale-000",
		RefreshToken: "rt-stale-999",
		ClientID:     "dyn-client",
	}
	if expiresIn > 0 {
		tokens.ExpiresAt = time.Now().Add(expiresIn)
	}
	err = store.Save(a.ts.URL+"/mcp", tokens)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	session, err := oauth.NewSession(oauth.SessionConfig{
		ServerURL:   a.ts.URL + "/mcp",
		RedirectURI: "http://127.0.0.1:0/callback",
		Store:       store,
		HTTPClient:  &http.Client{Timeout: 5 * time.Second},
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := session.EnsureAuthorized(context.Background()); err != nil {
		t.Fatalf("seed EnsureAuthorized: %v", err)
	}
	return session
}

// TestClientRetriesAfterRefreshOn401 pins the client-level 401 heal
// (409): a stale bearer rejected upstream drives exactly ONE token
// refresh and ONE handshake retry inside the normal recovery path —
// the call heals without any surface change — and a NON-auth failure
// never burns the refresh (the mutation dropping the ErrAuthRejected
// gate turns that phase red).
func TestClientRetriesAfterRefreshOn401(t *testing.T) {
	as := newStubRefreshAuthServer(t)
	mock := newMockMCPServer(t)
	mock.RequireBearer("Bearer at-rotated-789")

	session := seededRefreshSession(t, as, 0)
	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
		OAuth:  session,
	})
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping"})
	if err != nil {
		t.Fatalf("CallTool must heal the stale bearer via refresh+retry, got: %v", err)
	}
	if len(result.Content) == 0 || result.Content[0].Text != "result for: ping" {
		t.Fatalf("unexpected healed result: %+v", result)
	}
	if b, ok := session.Bearer(); !ok || b != "at-rotated-789" {
		t.Fatalf("the session must serve the rotated bearer, got %q ok=%v", b, ok)
	}
	if got := as.callsMade(); got != 1 {
		t.Fatalf("exactly ONE refresh must be burned to heal, got %d", got)
	}

	// A NON-auth failure (500 on the handshake, reached through the
	// normal recovery) must surface WITHOUT touching the token endpoint.
	mock.BreakInitialize()
	mock.BreakToolCalls()
	if _, err = client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping2"}); err == nil {
		t.Fatal("a broken handshake must surface its failure")
	}
	if got := as.callsMade(); got != 1 {
		t.Fatalf("a non-auth failure must not burn a refresh, delta: %d", got-1)
	}
	mock.RepairInitialize()
	if _, err = client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping3"}); err != nil {
		t.Fatalf("the client must recover after the repair: %v", err)
	}
	if got := as.callsMade(); got != 1 {
		t.Fatalf("the whole run burns exactly one refresh, got %d", got)
	}
}

// TestClientAuthRejectionFencesWithoutLoop pins the fence surface
// (409): a DEFINITIVE invalid_grant during the 401 heal fences the
// grant — the call fails wrapping BOTH the original auth rejection and
// the fence — and every later attempt refuses WITHOUT another endpoint
// round-trip (no loop).
func TestClientAuthRejectionFencesWithoutLoop(t *testing.T) {
	as := newStubRefreshAuthServer(t)
	as.mu.Lock()
	as.mode = "invalid_grant"
	as.mu.Unlock()
	mock := newMockMCPServer(t)
	mock.RequireBearer("Bearer at-rotated-789") // never granted — the grant is dead

	session := seededRefreshSession(t, as, 0)
	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
		OAuth:  session,
	})
	t.Cleanup(func() { _ = client.Close() })

	_, err := client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping"})
	if err == nil {
		t.Fatal("a fenced grant must not heal the call")
	}
	if !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("the original rejection must classify, got %v", err)
	}
	if !errors.Is(err, oauth.ErrGrantFenced) {
		t.Fatalf("the fence must classify, got %v", err)
	}
	if got := as.callsMade(); got != 1 {
		t.Fatalf("the fence costs exactly one refresh call, got %d", got)
	}

	// The second attempt refuses on the fence WITHOUT an endpoint call.
	_, err = client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping"})
	if err == nil || !errors.Is(err, oauth.ErrGrantFenced) {
		t.Fatalf("the fenced retry must refuse with the fence, got %v", err)
	}
	if got := as.callsMade(); got != 1 {
		t.Fatalf("fencing must not loop the token endpoint, got %d", got)
	}
}

// TestClientBearerHookKicksRefreshIfDue pins the opportunistic
// refresh-before-expiry wiring (409): the per-request bearer hook
// kicks at most ONE background refresh when the access token nears
// expiry — the hook never blocks, the stale token still serves the
// first request, and the rotation single-flights.
func TestClientBearerHookKicksRefreshIfDue(t *testing.T) {
	as := newStubRefreshAuthServer(t)
	session := seededRefreshSession(t, as, time.Minute) // inside the 5m margin
	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    "http://127.0.0.1:9/sse", // never dialed — the hook is exercised directly
		Logger: newTestLogger(),
		OAuth:  session,
	})
	hook := client.oauthBearer()
	if tok, ok := hook(); !ok || tok != "at-stale-000" {
		t.Fatalf("the hook must serve the stale token without blocking, got %q ok=%v", tok, ok)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		b, ok := session.Bearer()
		if ok && b == "at-rotated-789" && as.callsMade() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the hook must kick ONE background refresh (calls=%d bearer=%q)", as.callsMade(), b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Steady state: further hooks do not burn more refreshes.
	for i := 0; i < 5; i++ {
		hook()
	}
	time.Sleep(250 * time.Millisecond)
	if got := as.callsMade(); got != 1 {
		t.Fatalf("the rotation must single-flight, got %d calls", got)
	}
}

// TestFencedRecoveryClassifiesOnFirstCall pins review-round-1 finding
// 1: a mid-session 401 whose recovery hits the FENCE must carry the
// fence classification on the FIRST failed call (the recovery error
// wraps with %w, never %v) — the gateway's needs_auth flip must not
// wait for a second call.
func TestFencedRecoveryClassifiesOnFirstCall(t *testing.T) {
	as := newStubRefreshAuthServer(t)
	mock := newMockMCPServer(t)
	mock.RequireBearer("Bearer at-stale-000") // the stale bearer connects the session

	session := seededRefreshSession(t, as, time.Hour) // far from expiry — no opportunistic kick mid-setup
	client := NewClient(ClientConfig{
		Name:   "pin",
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
		OAuth:  session,
	})
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Initialize(context.Background()); err != nil {
		t.Fatalf("setup Initialize: %v", err)
	}
	// Populate the catalog (CallTool's known-tool check reads it).
	if _, err := client.RefreshTools(context.Background()); err != nil {
		t.Fatalf("setup RefreshTools: %v", err)
	}

	// The authorization server revokes the stale token mid-session and
	// fences the refresh grant.
	as.mu.Lock()
	as.mode = "invalid_grant"
	as.mu.Unlock()
	mock.RequireBearer("Bearer at-rotated-789")

	_, err := client.CallTool(context.Background(), "test_tool", map[string]any{"query": "ping"})
	if err == nil {
		t.Fatal("the revoked session must fail the call")
	}
	if !errors.Is(err, ErrAuthRejected) {
		t.Fatalf("the rejection must classify, got %v", err)
	}
	if !errors.Is(err, oauth.ErrGrantFenced) {
		t.Fatalf("the recovery's fence must classify ON THE FIRST CALL, got %v", err)
	}
}
