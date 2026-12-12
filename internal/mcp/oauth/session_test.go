package oauth

// Pins for the part-2a transport wiring (7915dcf5 slice 2). RED against the
// pre-wiring tree at compile level — the Session API and the exported seal
// key resolver do not exist yet (the slice-1 precedent for new-API pins);
// after GREEN every pin gets its mutation (drop the behavior, watch the pin
// go red, byte-identical restore).

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testAuthServer is a minimal authorization server: RFC 8414 metadata on
// every well-known candidate path, dynamic client registration, an
// auto-approving authorize endpoint, and a token endpoint that enforces the
// PKCE binding (the verifier must hash to the authorize-time challenge).
type testAuthServer struct {
	ts *httptest.Server

	mu               sync.Mutex
	registrations    int
	authorizeQueries []url.Values
	challenge        string
	tokenBodies      int
}

func newTestAuthServer(t *testing.T) *testAuthServer {
	t.Helper()
	a := &testAuthServer{}
	a.ts = httptest.NewServer(http.HandlerFunc(a.handle))
	t.Cleanup(a.ts.Close)
	return a
}

func (a *testAuthServer) registrationCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.registrations
}

func (a *testAuthServer) handle(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasPrefix(r.URL.Path, "/.well-known/"):
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 a.ts.URL,
			"authorization_endpoint": a.ts.URL + "/authorize",
			"token_endpoint":         a.ts.URL + "/token",
			"registration_endpoint":  a.ts.URL + "/register",
			"scopes_supported":       []string{"mcp", "profile"},
			"grant_types_supported":  []string{"authorization_code", "refresh_token"},
		})
	case r.URL.Path == "/register":
		a.mu.Lock()
		a.registrations++
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":     "dyn-client-id",
			"client_secret": "dyn-client-secret",
		})
	case r.URL.Path == "/authorize":
		q := r.URL.Query()
		a.mu.Lock()
		a.authorizeQueries = append(a.authorizeQueries, q)
		a.challenge = q.Get("code_challenge")
		a.mu.Unlock()
		if q.Get("response_type") != "code" || q.Get("client_id") == "" ||
			q.Get("code_challenge") == "" || q.Get("state") == "" ||
			q.Get("redirect_uri") == "" {
			http.Error(w, "bad authorize request", http.StatusBadRequest)
			return
		}
		dest := q.Get("redirect_uri") + "?code=pin-code&state=" + url.QueryEscape(q.Get("state"))
		http.Redirect(w, r, dest, http.StatusFound)
	case r.URL.Path == "/token":
		_ = r.ParseForm()
		a.mu.Lock()
		a.tokenBodies++
		challenge := a.challenge
		a.mu.Unlock()
		if r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("code") != "pin-code" {
			http.Error(w, "bad token request", http.StatusBadRequest)
			return
		}
		// PKCE binding: the exchanged verifier must hash to the challenge
		// the authorize step carried — a plain code replay cannot mint tokens.
		if ChallengeS256(r.PostForm.Get("code_verifier")) != challenge {
			http.Error(w, "pkce mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at-pin-123",
			"refresh_token": "rt-pin-456",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

// newTestSession builds a session over the fixture AS with a fresh sealed
// store under a resolved env seal key.
func newTestSession(t *testing.T, as *testAuthServer, mutate func(*SessionConfig)) (*Session, string) {
	t.Helper()
	t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	storePath := filepath.Join(t.TempDir(), "tokens.enc")
	store, err := OpenSealedTokenStore(storePath, key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	cfg := SessionConfig{
		ServerURL:      as.ts.URL + "/mcp",
		RedirectURI:    "http://127.0.0.1:0/callback",
		Store:          store,
		HTTPClient:     as.ts.Client(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnAuthorizeURL: func(string) {},
	}
	if mutate != nil {
		mutate(&cfg)
	}
	sess, err := NewSession(cfg)
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	return sess, storePath
}

// playOperator visits the authorize URL like the operator's browser: no
// redirect follow — the 302's Location carries the code to the loopback
// listener, and visiting it completes AwaitCode.
func playOperator(t *testing.T, authorizeURL string) {
	t.Helper()
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := browser.Get(authorizeURL)
	if err != nil {
		t.Fatalf("authorize visit: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	loc := resp.Header.Get("Location")
	if !strings.Contains(loc, "code=pin-code") {
		t.Fatalf("authorize redirect missing the code: %q", loc)
	}
	cb, err := browser.Get(loc)
	if err == nil {
		_ = cb.Body.Close()
	}
}

// TestSessionEndToEndAuthorize pins the flow wiring end to end: discovery →
// DCR (empty ClientID) → loopback authorize with PKCE S256 + anti-CSRF
// state → code exchange (the fixture rejects a verifier/challenge mismatch)
// → sealed-store persistence → bearer available for injection.
func TestSessionEndToEndAuthorize(t *testing.T) {
	as := newTestAuthServer(t)
	urlCh := make(chan string, 1)
	sess, storePath := newTestSession(t, as, func(c *SessionConfig) {
		c.OnAuthorizeURL = func(u string) { urlCh <- u }
	})
	errCh := make(chan error, 1)
	go func() { errCh <- sess.EnsureAuthorized(context.Background()) }()

	var authorizeURL string
	select {
	case authorizeURL = <-urlCh:
	case <-time.After(5 * time.Second):
		t.Fatal("no authorize URL surfaced to the operator hook")
	}
	if !strings.HasPrefix(authorizeURL, as.ts.URL+"/authorize") {
		t.Fatalf("authorize URL should target the AS: %s", authorizeURL)
	}
	playOperator(t, authorizeURL)

	if err := <-errCh; err != nil {
		t.Fatalf("EnsureAuthorized: %v", err)
	}
	bearer, ok := sess.Bearer()
	if !ok || bearer != "at-pin-123" {
		t.Fatalf("bearer for injection: %q ok=%v", bearer, ok)
	}
	if as.registrationCount() != 1 {
		t.Fatalf("an empty ClientID must register dynamically, DCR calls: %d", as.registrationCount())
	}
	// Persistence: a fresh store instance over the same file returns the
	// tokens under the session's server key.
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store2, err := OpenSealedTokenStore(storePath, key)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, err := store2.Load(as.ts.URL + "/mcp")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.AccessToken != "at-pin-123" {
		t.Fatalf("persisted access token: %q", got.AccessToken)
	}
}

// TestSessionPreRegisteredClientSkipsDCR pins the ClientID split: a
// pre-registered client authorizes without touching the registration
// endpoint, and its client_id reaches the authorize request.
func TestSessionPreRegisteredClientSkipsDCR(t *testing.T) {
	as := newTestAuthServer(t)
	urlCh := make(chan string, 1)
	sess, _ := newTestSession(t, as, func(c *SessionConfig) {
		c.ClientID = "pre-registered-client"
		c.ClientSecret = "pre-registered-secret"
		c.OnAuthorizeURL = func(u string) { urlCh <- u }
	})
	errCh := make(chan error, 1)
	go func() { errCh <- sess.EnsureAuthorized(context.Background()) }()
	select {
	case u := <-urlCh:
		playOperator(t, u)
	case <-time.After(5 * time.Second):
		t.Fatal("no authorize URL surfaced")
	}
	if err := <-errCh; err != nil {
		t.Fatalf("EnsureAuthorized: %v", err)
	}
	if _, ok := sess.Bearer(); !ok {
		t.Fatal("a pre-registered client must complete the flow and expose the bearer")
	}
	if as.registrationCount() != 0 {
		t.Fatalf("a pre-registered ClientID must skip DCR, registration calls: %d", as.registrationCount())
	}
	as.mu.Lock()
	q := len(as.authorizeQueries) > 0 && as.authorizeQueries[0].Get("client_id") == "pre-registered-client"
	as.mu.Unlock()
	if !q {
		t.Fatal("the authorize request must carry the pre-registered client_id")
	}
}

// TestSessionFailClosedWithoutInteraction pins the no-degradation contract:
// an armed session whose authorize URL is never visited completes with an
// explicit error and NO bearer — never a silent unauthenticated shape.
func TestSessionFailClosedWithoutInteraction(t *testing.T) {
	as := newTestAuthServer(t)
	sess, _ := newTestSession(t, as, func(c *SessionConfig) {
		c.ClientID = "pre-registered-client"
		c.OnAuthorizeURL = func(string) {} // the operator never visits
	})
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	if err := sess.EnsureAuthorized(ctx); err == nil {
		t.Fatal("an unvisited authorize flow must fail closed, not succeed")
	}
	if b, ok := sess.Bearer(); ok {
		t.Fatalf("no bearer may exist without authorization, got %q", b)
	}
}

// TestResolveSealKey pins the exported bounded resolver (part 2's NENYA-166
// semantics for the OAuth seal key): env:/file: only — an inline value is
// refused outright (it would sit in the config file beside the tokens it
// seals) — resolved non-empty, bounded by ctx, fail-closed below 32 bytes.
func TestResolveSealKey(t *testing.T) {
	ctx := context.Background()

	t.Setenv("NENYA_TEST_SEAL_KEY_OK", strings.Repeat("k", 32))
	key, err := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_OK")
	if err != nil || len(key) != 32 {
		t.Fatalf("env reference: len=%d err=%v", len(key), err)
	}

	if _, err := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_MISSING"); err == nil {
		t.Fatal("a missing env resolution must fail closed")
	}

	t.Setenv("NENYA_TEST_SEAL_KEY_SHORT", strings.Repeat("s", 16))
	if _, err := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_SHORT"); err == nil {
		t.Fatal("a sub-32-byte seal key must fail closed")
	}

	path := filepath.Join(t.TempDir(), "seal.key")
	if err := os.WriteFile(path, []byte(strings.Repeat("f", 32)), 0600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if key, err := ResolveSealKey(ctx, "file:"+path); err != nil || len(key) != 32 {
		t.Fatalf("file reference: len=%d err=%v", len(key), err)
	}

	if _, err := ResolveSealKey(ctx, "definitely-not-a-reference"); err == nil {
		t.Fatal("an inline seal key must be refused outright")
	}

	if _, err := ResolveSealKey(ctx, ""); err == nil {
		t.Fatal("an empty reference must fail closed")
	}
}
