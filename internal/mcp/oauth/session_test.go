package oauth

// Pins for the part-2a transport wiring (7915dcf5 slice 2), updated in
// review round 1: the boot/reload fast path (EnsureAuthorized) is
// NON-interactive and fails with ErrNeedsAuth; the interactive grant lives
// in Authorize — the wiring runs it out of the boot-critical path with a
// dedicated AuthorizeWaitTimeout window. Additional round-1 pins: DCR
// registers the BOUND redirect, never retries a definitive 4xx, declares
// the public-client auth method and honors the AS's negotiated one; a nil
// HTTP client is refused; secret references resolve TrimSpace'd.

import (
	"context"
	"encoding/json"
	"errors"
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

	"github.com/nenya/internal/util"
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
	// Round-1 knobs: registration override (status/body/response shape),
	// the last registration REQUEST body, and the token endpoint's
	// observed client authentication.
	registerStatus   int
	registerBody     string
	registerResponse map[string]any
	lastRegistration map[string]any
	tokenHadBasic    bool
	tokenBasicUser   string
	// 409 knobs: the refresh grant's mode (ok default | invalid_grant |
	// server_error) and the refresh-endpoint call counter (separate from
	// tokenBodies so code exchanges don't blur the single-flight counts).
	refreshMode  string
	refreshCalls int
	// onInvalidGrant fires inside the invalid_grant branch (the
	// stale-generation clobber pin uses it to land a sibling's fresh
	// grant deterministically mid-round-trip).
	onInvalidGrant func()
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
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.lastRegistration = body
		status, rawBody, override := a.registerStatus, a.registerBody, a.registerResponse
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(rawBody))
			return
		}
		if override != nil {
			_ = json.NewEncoder(w).Encode(override)
			return
		}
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
		user, _, basic := r.BasicAuth()
		a.mu.Lock()
		a.tokenBodies++
		a.tokenHadBasic = basic
		a.tokenBasicUser = user
		challenge := a.challenge
		a.mu.Unlock()
		if r.PostForm.Get("grant_type") == "refresh_token" {
			// RFC 6749 §6: the refresh grant returns ROTATED tokens (a
			// response without refresh_token means keep the stored one —
			// the pins exercise the rotated spelling).
			a.mu.Lock()
			a.refreshCalls++
			mode := a.refreshMode
			a.mu.Unlock()
			if r.PostForm.Get("refresh_token") != "rt-pin-456" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"unknown refresh token"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch mode {
			case "invalid_grant":
				if a.onInvalidGrant != nil {
					a.onInvalidGrant()
				}
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"grant revoked"}`))
			case "server_error":
				http.Error(w, "token endpoint exploded", http.StatusInternalServerError)
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "at-rotated-789",
					"refresh_token": "rt-rotated-012",
					"token_type":    "bearer",
					"expires_in":    3600,
				})
			}
			return
		}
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

// runInteractive drives one full Authorize against the fixture AS: the
// authorize URL surfaces through the operator hook, the browser visit
// completes the loopback wait, and the grant settles.
func runInteractive(t *testing.T, sess *Session) {
	t.Helper()
	urlCh := make(chan string, 1)
	sess.cfg.OnAuthorizeURL = func(u string) { urlCh <- u }
	errCh := make(chan error, 1)
	go func() { errCh <- sess.Authorize(context.Background()) }()
	select {
	case u := <-urlCh:
		playOperator(t, u)
	case <-time.After(5 * time.Second):
		t.Fatal("no authorize URL surfaced")
	}
	if err := <-errCh; err != nil {
		t.Fatalf("Authorize: %v", err)
	}
}

// TestSessionEndToEndAuthorize pins the flow wiring end to end: discovery →
// DCR (empty ClientID) → loopback authorize with PKCE S256 + anti-CSRF
// state → code exchange (the fixture rejects a verifier/challenge mismatch)
// → sealed-store persistence → bearer available for injection. Round 1:
// the interactive grant is Authorize — EnsureAuthorized is the
// non-interactive fast path pinned separately.
func TestSessionEndToEndAuthorize(t *testing.T) {
	as := newTestAuthServer(t)
	sess, storePath := newTestSession(t, as, nil)
	runInteractive(t, sess)
	if bearer, ok := sess.Bearer(); !ok || bearer != "at-pin-123" {
		t.Fatalf("bearer for injection: %q ok=%v", bearer, ok)
	}
	if as.registrationCount() != 1 {
		t.Fatalf("an empty ClientID must register dynamically, DCR calls: %d", as.registrationCount())
	}
	// Finding 7: the registered redirect is the BOUND one — same host and
	// path as the configured loopback redirect, but with the resolved
	// listener port (never :0).
	as.mu.Lock()
	reg, ok := as.lastRegistration["redirect_uris"].([]any)
	as.mu.Unlock()
	if !ok || len(reg) != 1 {
		t.Fatalf("registration must carry exactly one redirect_uri, got %v", reg)
	}
	registered, _ := reg[0].(string)
	if !strings.HasPrefix(registered, "http://127.0.0.1:") || strings.Contains(registered, ":0/") ||
		!strings.HasSuffix(registered, "/callback") {
		t.Fatalf("the registered redirect must be the BOUND loopback URI, got %q", registered)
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
	sess, _ := newTestSession(t, as, func(c *SessionConfig) {
		c.ClientID = "pre-registered-client"
		c.ClientSecret = "pre-registered-secret"
	})
	runInteractive(t, sess)
	if _, ok := sess.Bearer(); !ok {
		t.Fatal("a pre-registered client must complete the flow and expose the bearer")
	}
	if as.registrationCount() != 0 {
		t.Fatalf("a pre-registered ClientID must skip DCR, registration calls: %d", as.registrationCount())
	}
	as.mu.Lock()
	q := len(as.authorizeQueries) > 0 && as.authorizeQueries[0].Get("client_id") == "pre-registered-client"
	basic := as.tokenHadBasic
	as.mu.Unlock()
	if !q {
		t.Fatal("the authorize request must carry the pre-registered client_id")
	}
	// Pre-registered + configured secret → client_secret_basic at the
	// token endpoint (the operator-owned pair; DCR clients are pinned in
	// TestDCRHonorsTokenEndpointAuthMethod).
	if !basic {
		t.Fatal("a pre-registered client with a secret must authenticate at the token endpoint")
	}
}

// TestSessionFailClosedWithoutInteraction pins the no-degradation contract:
// an armed session whose store is empty and whose authorize URL is never
// visited fails with ErrNeedsAuth on the fast path and exposes NO bearer —
// never a silent unauthenticated shape.
func TestSessionFailClosedWithoutInteraction(t *testing.T) {
	as := newTestAuthServer(t)
	sess, _ := newTestSession(t, as, func(c *SessionConfig) {
		c.ClientID = "pre-registered-client"
		c.OnAuthorizeURL = func(string) {} // the operator never visits
	})
	if err := sess.EnsureAuthorized(context.Background()); !errors.Is(err, ErrNeedsAuth) {
		t.Fatalf("an unvisited session must fail with ErrNeedsAuth, got %v", err)
	}
	if b, ok := sess.Bearer(); ok {
		t.Fatalf("no bearer may exist without authorization, got %q", b)
	}
}

// TestEnsureAuthorizedIsNonInteractive pins the boot/reload fast path
// (review round 1, finding 1): with no stored tokens, EnsureAuthorized
// fails with ErrNeedsAuth WITHOUT touching the network — no authorize page,
// no listener — and Authorize carries the interactive completion; after the
// grant, the fast path is a pure hit.
func TestEnsureAuthorizedIsNonInteractive(t *testing.T) {
	as := newTestAuthServer(t)
	sess, _ := newTestSession(t, as, nil)
	if err := sess.EnsureAuthorized(context.Background()); !errors.Is(err, ErrNeedsAuth) {
		t.Fatalf("a bare session must fail with ErrNeedsAuth, got %v", err)
	}
	as.mu.Lock()
	hits := len(as.authorizeQueries)
	as.mu.Unlock()
	if hits != 0 {
		t.Fatalf("the fast path must be network-free, authorize hits: %d", hits)
	}

	sess2, _ := newTestSession(t, as, nil)
	runInteractive(t, sess2)
	if err := sess2.EnsureAuthorized(context.Background()); err != nil {
		t.Fatalf("post-grant fast path must succeed: %v", err)
	}
	if b, ok := sess2.Bearer(); !ok || b != "at-pin-123" {
		t.Fatalf("bearer after the grant: %q ok=%v", b, ok)
	}
}

// TestAuthorizeSingleFlightPerServer pins the process-wide grant
// single-flight (review round 2, finding 1): a second session over the
// SAME server URL — a new gateway generation re-arming the same server —
// cannot run a second concurrent grant; it fails fast with
// ErrGrantPending, and once the sibling grant settles, its own Authorize
// store-hits (no second consent, no second DCR).
func TestAuthorizeSingleFlightPerServer(t *testing.T) {
	as := newTestAuthServer(t)
	t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	mk := func() *Session {
		sess, serr := NewSession(SessionConfig{
			ServerURL:      as.ts.URL + "/mcp",
			RedirectURI:    "http://127.0.0.1:0/callback",
			Store:          store,
			HTTPClient:     as.ts.Client(),
			Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
			OnAuthorizeURL: func(string) {},
		})
		if serr != nil {
			t.Fatalf("session: %v", serr)
		}
		return sess
	}
	sessA, sessB := mk(), mk()

	urlCh := make(chan string, 1)
	sessA.cfg.OnAuthorizeURL = func(u string) { urlCh <- u }
	errCh := make(chan error, 1)
	go func() { errCh <- sessA.Authorize(context.Background()) }()
	var authorizeURL string
	select {
	case authorizeURL = <-urlCh:
	case <-time.After(5 * time.Second):
		t.Fatal("no authorize URL surfaced")
	}

	// The grant is IN FLIGHT (the operator has not visited): a second
	// session over the same server URL must be refused, not re-granted.
	if err := sessB.Authorize(context.Background()); !errors.Is(err, ErrGrantPending) {
		t.Fatalf("a concurrent grant for the same server must fail with ErrGrantPending, got %v", err)
	}

	playOperator(t, authorizeURL)
	if err := <-errCh; err != nil {
		t.Fatalf("sibling grant: %v", err)
	}
	// The second session needs no consent of its own: the store fast path
	// sees the sibling's tokens, and the AS saw exactly ONE registration.
	if err := sessB.Authorize(context.Background()); err != nil {
		t.Fatalf("post-grant Authorize must store-hit: %v", err)
	}
	if as.registrationCount() != 1 {
		t.Fatalf("the sibling must not have re-registered, DCR calls: %d", as.registrationCount())
	}
	if b, ok := sessB.Bearer(); !ok || b != "at-pin-123" {
		t.Fatalf("the second session must serve the granted bearer, got %q ok=%v", b, ok)
	}
}

// seedStore builds a session whose sealed store ALREADY carries tokens
// for the fixture server (the refresh pins' starting state): the fast
// path serves them without any grant, exactly as a post-2a boot with a
// warm store does. The store is returned for pins that need to share
// the path across sessions (restart / stale-generation pins).
func seedStore(t *testing.T, as *testAuthServer, tokens StoredTokens) (*Session, *SealedTokenStore) {
	t.Helper()
	t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	err = store.Save(as.ts.URL+"/mcp", tokens)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	sess, err := NewSession(SessionConfig{
		ServerURL:      as.ts.URL + "/mcp",
		RedirectURI:    "http://127.0.0.1:0/callback",
		Store:          store,
		HTTPClient:     as.ts.Client(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnAuthorizeURL: func(string) {},
	})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	// The wiring reaches warm-store tokens through the fast path, and
	// Refresh reads the session's in-memory tokens (loaded by it) — so
	// the seeded session takes the same path instead of poking s.tokens.
	if err := sess.EnsureAuthorized(context.Background()); err != nil {
		t.Fatalf("seed EnsureAuthorized: %v", err)
	}
	return sess, store
}

// TestRefreshSingleFlightServesStale pins 409's coordination contract:
// N concurrent Refresh calls make exactly ONE token-endpoint call, and
// Bearer keeps serving the STALE access token while the refresh runs —
// the refresh coordinates under its own lock, never the session mutex,
// so a request-scoped Bearer never blocks on the token endpoint (the
// reviewer constraint carried from 2a: the mu-held EnsureAuthorized
// shape is for the first grant only).
func TestRefreshSingleFlightServesStale(t *testing.T) {
	as := newTestAuthServer(t)
	sess, _ := seedStore(t, as, StoredTokens{AccessToken: "at-stale-1", RefreshToken: "rt-pin-456", ClientID: "dyn-client-id"})
	if b, ok := sess.Bearer(); !ok || b != "at-stale-1" {
		t.Fatalf("seeded bearer: %q ok=%v", b, ok)
	}
	const n = 8
	start := make(chan struct{})
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			<-start
			errCh <- sess.Refresh(context.Background())
		}()
	}
	close(start)
	for i := 0; i < n; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	as.mu.Lock()
	calls := as.refreshCalls
	as.mu.Unlock()
	if calls != 1 {
		t.Fatalf("N concurrent refreshes must hit the token endpoint ONCE, got %d", calls)
	}
	if b, ok := sess.Bearer(); !ok || b != "at-rotated-789" {
		t.Fatalf("post-refresh bearer must be the rotated token, got %q ok=%v", b, ok)
	}
}

// TestRefreshInvalidGrantFences pins dead-grant fencing: a DEFINITIVE
// invalid_grant from the refresh clears the REFRESH token (a fenced
// grant is never re-posted — no loop) while KEEPING the still-valid
// access token, and the fence is queryable so the wiring can surface
// needs_auth instead of retrying.
func TestRefreshInvalidGrantFences(t *testing.T) {
	as := newTestAuthServer(t)
	as.mu.Lock()
	as.refreshMode = "invalid_grant"
	as.mu.Unlock()
	sess, _ := seedStore(t, as, StoredTokens{AccessToken: "at-still-valid", RefreshToken: "rt-pin-456", ClientID: "dyn-client-id"})
	if err := sess.Refresh(context.Background()); !errors.Is(err, ErrGrantFenced) {
		t.Fatalf("invalid_grant must fence with ErrGrantFenced, got %v", err)
	}
	if b, ok := sess.Bearer(); !ok || b != "at-still-valid" {
		t.Fatalf("a fenced grant must KEEP the still-valid access token, got %q ok=%v", b, ok)
	}
	as.mu.Lock()
	calls := as.refreshCalls
	as.mu.Unlock()
	if err := sess.Refresh(context.Background()); !errors.Is(err, ErrGrantFenced) {
		t.Fatalf("a fenced grant must refuse re-refresh, got %v", err)
	}
	as.mu.Lock()
	calls2 := as.refreshCalls
	as.mu.Unlock()
	if calls != 1 || calls2 != 1 {
		t.Fatalf("fencing must not loop the token endpoint: %d then %d", calls, calls2)
	}
}

// TestRefreshTransientFailureKeepsCredential pins keep-credential: a
// TRANSIENT refresh failure (5xx) leaves the credential intact and
// unfenced — a later refresh re-attempts and succeeds with the rotation.
func TestRefreshTransientFailureKeepsCredential(t *testing.T) {
	as := newTestAuthServer(t)
	as.mu.Lock()
	as.refreshMode = "server_error"
	as.mu.Unlock()
	sess, _ := seedStore(t, as, StoredTokens{AccessToken: "at-keep-1", RefreshToken: "rt-pin-456", ClientID: "dyn-client-id"})
	if err := sess.Refresh(context.Background()); err == nil || errors.Is(err, ErrGrantFenced) {
		t.Fatalf("a transient refresh failure must not fence, got %v", err)
	}
	if b, ok := sess.Bearer(); !ok || b != "at-keep-1" {
		t.Fatalf("the credential must survive a transient refresh failure, got %q ok=%v", b, ok)
	}
	as.mu.Lock()
	as.refreshMode = "ok"
	as.mu.Unlock()
	if err := sess.Refresh(context.Background()); err != nil {
		t.Fatalf("a healed server must allow the retry: %v", err)
	}
	if b, ok := sess.Bearer(); !ok || b != "at-rotated-789" {
		t.Fatalf("post-retry bearer: %q ok=%v", b, ok)
	}
}

// TestFencePersistsAcrossRestart pins review-round-1 finding 2: the
// persisted fence (an access-token-only store record) must RE-CLASSIFY
// as the fence after a restart — a fresh session over the same store
// refuses Refresh with ErrGrantFenced and ZERO endpoint calls, so the
// gateway surfaces needs_auth instead of a doomed cooldown cycle.
func TestFencePersistsAcrossRestart(t *testing.T) {
	as := newTestAuthServer(t)
	as.mu.Lock()
	as.refreshMode = "invalid_grant"
	as.mu.Unlock()
	sessA, store := seedStore(t, as, StoredTokens{AccessToken: "at-gen-1", RefreshToken: "rt-pin-456", ClientID: "dyn-client-id"})
	if err := sessA.Refresh(context.Background()); !errors.Is(err, ErrGrantFenced) {
		t.Fatalf("gen-1 fence: %v", err)
	}
	// A fresh session (the restarted process) adopts the access-only
	// record through the fast path. The store is interned by path, so
	// the same instance serves generation 2 — no re-opening.
	sessB, err := NewSession(SessionConfig{
		ServerURL:      as.ts.URL + "/mcp",
		RedirectURI:    "http://127.0.0.1:0/callback",
		Store:          store,
		HTTPClient:     as.ts.Client(),
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnAuthorizeURL: func(string) {},
	})
	if err != nil {
		t.Fatalf("gen-2 session: %v", err)
	}
	if err := sessB.EnsureAuthorized(context.Background()); err != nil {
		t.Fatalf("gen-2 fast path: %v", err)
	}
	if err := sessB.Refresh(context.Background()); !errors.Is(err, ErrGrantFenced) {
		t.Fatalf("the persisted fence must re-classify after restart, got %v", err)
	}
	as.mu.Lock()
	calls := as.refreshCalls
	as.mu.Unlock()
	if calls != 1 {
		t.Fatalf("gen-2 must refuse without a round-trip (gen-1 spent the one call), got %d", calls)
	}
}

// TestStaleGenerationCannotClobberFreshGrant pins review-round-1
// finding 3: a draining generation whose refresh lands invalid_grant
// AFTER a sibling stored a fresh grant must NOT fence-and-persist over
// it — the store keeps the fresh grant, and the stale rejection stays
// unclassified (the fresh grant is authoritative).
func TestStaleGenerationCannotClobberFreshGrant(t *testing.T) {
	as := newTestAuthServer(t)
	sess, store := seedStore(t, as, StoredTokens{AccessToken: "at-old", RefreshToken: "rt-pin-456", ClientID: "dyn-client-id"})
	as.mu.Lock()
	as.refreshMode = "invalid_grant"
	as.onInvalidGrant = func() {
		// The sibling generation's fresh consent lands while this
		// refresh round-trip is in flight (deterministic: the stub's
		// token handler runs it before returning the rejection).
		_ = store.Save(as.ts.URL+"/mcp", StoredTokens{
			AccessToken:  "at-fresh",
			RefreshToken: "rt-fresh-345",
			ClientID:     "dyn-client-id",
		})
	}
	as.mu.Unlock()
	err := sess.Refresh(context.Background())
	if errors.Is(err, ErrGrantFenced) {
		t.Fatal("a superseded stale grant must NOT latch the fence")
	}
	if err == nil {
		t.Fatal("the stale refresh must still fail")
	}
	tok, lerr := store.Load(as.ts.URL + "/mcp")
	if lerr != nil {
		t.Fatalf("store: %v", lerr)
	}
	if tok.RefreshToken != "rt-fresh-345" || tok.AccessToken != "at-fresh" {
		t.Fatalf("the fresh grant must survive the stale generation: %+v", tok)
	}
}

// dcrStubServer is a discovery+registration stub for the retry-class and
// auth-method pins: /register behaves per the given knobs, everything else
// 404s (the flow never gets past registration in the 4xx/5xx cases).
type dcrStubServer struct {
	ts   *httptest.Server
	mu   sync.Mutex
	hits int
}

func newDCRStub(t *testing.T, status int, body string, response map[string]any) *dcrStubServer {
	t.Helper()
	s := &dcrStubServer{}
	var addr string
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 addr,
			"authorization_endpoint": addr + "/authorize",
			"token_endpoint":         addr + "/token",
			"registration_endpoint":  addr + "/register",
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits++
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		_ = json.NewEncoder(w).Encode(response)
	})
	s.ts = httptest.NewServer(mux)
	addr = s.ts.URL
	t.Cleanup(s.ts.Close)
	return s
}

func (s *dcrStubServer) hitCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits
}

// newStubSession arms a session against an arbitrary server URL (used by
// the DCR pins, whose stub is not a testAuthServer).
func newStubSession(t *testing.T, serverURL string, client *http.Client) *Session {
	t.Helper()
	t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	sess, err := NewSession(SessionConfig{
		ServerURL:      serverURL + "/mcp",
		RedirectURI:    "http://127.0.0.1:0/callback",
		Store:          store,
		HTTPClient:     client,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnAuthorizeURL: func(string) {},
	})
	if err != nil {
		t.Fatalf("session: %v", err)
	}
	return sess
}

// TestDCRDefinitive4xxNotRetried pins the retry classification (review
// round 1, finding 6): a definitive 4xx from the registration endpoint
// surfaces the RFC 7591 error body and NEVER retries (PermanentError); a
// 5xx stays transient and exhausts the standard retry budget.
func TestDCRDefinitive4xxNotRetried(t *testing.T) {
	stub := newDCRStub(t, http.StatusBadRequest,
		`{"error":"invalid_redirect_uri","error_description":"loopback ports vary"}`, nil)
	sess := newStubSession(t, stub.ts.URL, stub.ts.Client())
	err := sess.Authorize(context.Background())
	if err == nil {
		t.Fatal("a 400 registration must fail the grant")
	}
	var pe *util.PermanentError
	if !errors.As(err, &pe) {
		t.Fatalf("a definitive 4xx must be permanent (never retried), got %v", err)
	}
	if !strings.Contains(err.Error(), "invalid_redirect_uri") {
		t.Fatalf("the RFC 7591 error body must reach the operator, got %v", err)
	}
	if got := stub.hitCount(); got != 1 {
		t.Fatalf("a definitive 4xx must not retry, registration attempts: %d", got)
	}

	stub503 := newDCRStub(t, http.StatusServiceUnavailable, "upstream overloaded", nil)
	sess2 := newStubSession(t, stub503.ts.URL, stub503.ts.Client())
	err2 := sess2.Authorize(context.Background())
	if err2 == nil {
		t.Fatal("a 503 registration must fail after the retry budget")
	}
	var pe2 *util.PermanentError
	if errors.As(err2, &pe2) {
		t.Fatalf("a 5xx stays transient (retryable), got %v", err2)
	}
	if got := stub503.hitCount(); got != 3 {
		t.Fatalf("a transient 5xx must ride the standard retry budget, attempts: %d", got)
	}
}

// TestDCRHonorsTokenEndpointAuthMethod pins the negotiated-method honor
// (review round 1 finding 8, extended round 2): the DCR request declares
// the public-client method; an AS that registers method none while issuing
// a secret gets an exchange WITHOUT basic auth — case- and
// whitespace-tolerantly; an omitted response method defaults to
// client_secret_basic per RFC 7591 §4 and the issued secret IS presented;
// an unsupported negotiated method (client_secret_post) fails the grant
// EXPLICITLY with no token request at all.
func TestDCRHonorsTokenEndpointAuthMethod(t *testing.T) {
	run := func(t *testing.T, respMethod string, wantBasic bool, wantErr string) {
		resp := map[string]any{
			"client_id":     "dyn-client-id",
			"client_secret": "dyn-client-secret",
		}
		if respMethod != "" {
			resp["token_endpoint_auth_method"] = respMethod
		}
		as := newTestAuthServer(t)
		as.mu.Lock()
		as.registerResponse = resp
		as.mu.Unlock()
		sess, _ := newTestSession(t, as, nil)
		if wantErr != "" {
			err := sess.Authorize(context.Background())
			if err == nil || !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("negotiated %q must fail explicitly naming the method, got %v", respMethod, err)
			}
			as.mu.Lock()
			bodies := as.tokenBodies
			as.mu.Unlock()
			if bodies != 0 {
				t.Fatalf("an unsupported method must fail before any token request, bodies: %d", bodies)
			}
			return
		}
		runInteractive(t, sess)

		as.mu.Lock()
		reqMethod, _ := as.lastRegistration["token_endpoint_auth_method"].(string)
		hadBasic, basicUser := as.tokenHadBasic, as.tokenBasicUser
		as.mu.Unlock()
		if reqMethod != "none" {
			t.Fatalf("the DCR request must declare the public-client method, got %q", reqMethod)
		}
		if hadBasic != wantBasic {
			t.Fatalf("token-endpoint basic auth = %v, want %v", hadBasic, wantBasic)
		}
		if wantBasic && basicUser != "dyn-client-id" {
			t.Fatalf("basic auth must carry the registered client_id, got %q", basicUser)
		}
	}
	t.Run("none-strips-the-issued-secret", func(t *testing.T) { run(t, "none", false, "") })
	t.Run("omitted-defaults-to-basic", func(t *testing.T) { run(t, "", true, "") })
	t.Run("None-capitalized-normalized", func(t *testing.T) { run(t, "None", false, "") })
	t.Run("none-padded-normalized", func(t *testing.T) { run(t, "none ", false, "") })
	t.Run("client_secret_post-fails-explicitly", func(t *testing.T) {
		run(t, "client_secret_post", false, "unsupported token endpoint auth method")
	})
}

// TestNewSessionRejectsNilHTTPClient pins the AGENTS §4 stance (review
// round 1, finding 5): discovery, DCR and the exchange ride caller-owned
// timeouts — there is no http.DefaultClient fallback.
func TestNewSessionRejectsNilHTTPClient(t *testing.T) {
	t.Setenv("NENYA_TEST_SEAL_KEY", strings.Repeat("s", 32))
	key, err := ResolveSealKey(context.Background(), "env:NENYA_TEST_SEAL_KEY")
	if err != nil {
		t.Fatalf("seal key: %v", err)
	}
	store, err := OpenSealedTokenStore(filepath.Join(t.TempDir(), "tokens.enc"), key)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	if _, err := NewSession(SessionConfig{
		ServerURL:   "http://mcp.example/mcp",
		RedirectURI: "http://127.0.0.1:0/callback",
		Store:       store,
		HTTPClient:  nil,
	}); err == nil {
		t.Fatal("a nil HTTPClient must be refused (caller-owned timeouts)")
	}
}

// TestResolveSealKey pins the exported bounded resolver (part 2's NENYA-166
// semantics for the OAuth seal key): env:/file: only — an inline value is
// refused outright (it would sit in the config file beside the tokens it
// seals) — resolved non-empty and TrimSpace'd (round 1, non-blocking:
// identical semantics to the config package's provider_keys resolver),
// bounded by ctx, fail-closed below 32 bytes.
func TestResolveSealKey(t *testing.T) {
	ctx := context.Background()

	t.Setenv("NENYA_TEST_SEAL_KEY_OK", strings.Repeat("k", 32))
	key, err := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_OK")
	if err != nil || len(key) != 32 {
		t.Fatalf("env reference: len=%d err=%v", len(key), err)
	}

	if _, serr := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_MISSING"); serr == nil {
		t.Fatal("a missing env resolution must fail closed")
	}

	t.Setenv("NENYA_TEST_SEAL_KEY_SHORT", strings.Repeat("s", 16))
	if _, serr := ResolveSealKey(ctx, "env:NENYA_TEST_SEAL_KEY_SHORT"); serr == nil {
		t.Fatal("a sub-32-byte seal key must fail closed")
	}

	// TrimSpace alignment: a padded env value AND a padded reference name
	// resolve identically to the bare spelling.
	t.Setenv("NENYA_TEST_SEAL_KEY_PADDED", "  "+strings.Repeat("p", 32)+"  ")
	key, err = ResolveSealKey(ctx, "env: NENYA_TEST_SEAL_KEY_PADDED ")
	if err != nil || len(key) != 32 {
		t.Fatalf("padded env reference: len=%d err=%v", len(key), err)
	}

	path := filepath.Join(t.TempDir(), "seal.key")
	if werr := os.WriteFile(path, []byte(strings.Repeat("f", 32)), 0600); werr != nil {
		t.Fatalf("write: %v", werr)
	}
	key, err = ResolveSealKey(ctx, "file:"+path)
	if err != nil || len(key) != 32 {
		t.Fatalf("file reference: len=%d err=%v", len(key), err)
	}

	// TrimSpace alignment: a file with surrounding whitespace resolves to
	// the trimmed key, matching provider_keys semantics.
	path2 := filepath.Join(t.TempDir(), "seal2.key")
	if werr := os.WriteFile(path2, []byte("\n "+strings.Repeat("g", 32)+" \n"), 0600); werr != nil {
		t.Fatalf("write: %v", werr)
	}
	key, err = ResolveSealKey(ctx, "file:"+path2)
	if err != nil || len(key) != 32 {
		t.Fatalf("padded file reference: len=%d err=%v", len(key), err)
	}

	if _, err := ResolveSealKey(ctx, "definitely-not-a-reference"); err == nil {
		t.Fatal("an inline seal key must be refused outright")
	}

	if _, err := ResolveSealKey(ctx, ""); err == nil {
		t.Fatal("an empty reference must fail closed")
	}
}
