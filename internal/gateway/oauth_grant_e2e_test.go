package gateway

// Pin for the review round 1 finding 1 fix (7915dcf5): an OAuth-armed
// server with NO stored tokens cannot complete a browser grant inside the
// boot context (New runs under the 60s startup budget). The boot must
// therefore (a) NOT fail the server, (b) NOT block on the operator, and
// (c) complete the grant OUT of the boot-critical path with a dedicated
// window: the authorize page is visited automatically here (the fixture
// AS consents and follows the code redirect itself), and the client ends
// up connected with its tools live — injection reads the client per
// request, so a late-authorized server serves tools without any gateway
// mutation. Mutations that make this pin red: treating ErrNeedsAuth as a
// plain boot failure (status failed, tools never arrive), or dropping the
// out-of-band spawn.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nenya/config"
	mcp "github.com/nenya/internal/mcp"
	"github.com/nenya/internal/mcp/oauth"
)

// grantFixture is one server wearing two hats: the OAuth authorization
// server (discovery, DCR, auto-consenting authorize, PKCE-verified token
// endpoint) and the MCP endpoint (legacy SSE handshake + JSON-RPC POSTs).
// It records authorize visits so the pin can prove the out-of-band grant
// actually ran.
type grantFixture struct {
	server *httptest.Server

	mu          sync.Mutex
	authHits    int
	challenge   string
	registrBody map[string]any

	// conns routes each legacy-SSE connection's JSON-RPC responses to its
	// own channel: two armed servers sharing this fixture (the shared-
	// store pin) hold two concurrent streams, and one shared channel lets
	// a parked reader steal the other connection's initialize response —
	// the exact hang this pin once reproduced.
	connsMu sync.Mutex
	conns   map[string]chan mcp.Response
	connSeq int
}

func newGrantFixture(t *testing.T) *grantFixture {
	t.Helper()
	fx := &grantFixture{conns: map[string]chan mcp.Response{}}
	mux := http.NewServeMux()

	mux.HandleFunc("/.well-known/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 fx.server.URL,
			"authorization_endpoint": fx.server.URL + "/authorize",
			"token_endpoint":         fx.server.URL + "/token",
			"registration_endpoint":  fx.server.URL + "/register",
			"scopes_supported":       []string{"mcp"},
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		fx.mu.Lock()
		fx.registrBody = body
		fx.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"client_id":     "gw-dyn-client",
			"client_secret": "gw-dyn-secret",
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		fx.mu.Lock()
		fx.authHits++
		fx.challenge = q.Get("code_challenge")
		fx.mu.Unlock()
		if q.Get("response_type") != "code" || q.Get("client_id") == "" ||
			q.Get("code_challenge") == "" || q.Get("state") == "" || q.Get("redirect_uri") == "" {
			http.Error(w, "bad authorize request", http.StatusBadRequest)
			return
		}
		// Auto-consent: the fixture operator visits the code URL itself,
		// completing the session's loopback AwaitCode.
		dest := q.Get("redirect_uri") + "?code=gw-code&state=" + url.QueryEscape(q.Get("state"))
		resp, err := http.Get(dest)
		if err == nil {
			_ = resp.Body.Close()
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		fx.mu.Lock()
		challenge := fx.challenge
		fx.mu.Unlock()
		if r.PostForm.Get("code") != "gw-code" {
			http.Error(w, "bad token request", http.StatusBadRequest)
			return
		}
		// PKCE binding: the exchange verifier must hash to the authorize
		// challenge — the grant cannot be minted from a replayed code.
		if oauthChallengeS256(r.PostForm.Get("code_verifier")) != challenge {
			http.Error(w, "pkce mismatch", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "at-gw-e2e",
			"refresh_token": "rt-gw-e2e",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	})
	mux.HandleFunc("/mcp/sse", func(w http.ResponseWriter, r *http.Request) {
		// The legacy transport appends /sse to a path base (the resource
		// URL /mcp), so the endpoint event is served here. Each connection
		// gets its own response channel and its own message endpoint
		// (?c=<id>) so concurrent streams never steal responses.
		fx.connsMu.Lock()
		fx.connSeq++
		cid := strconv.Itoa(fx.connSeq)
		ch := make(chan mcp.Response, 16)
		fx.conns[cid] = ch
		fx.connsMu.Unlock()
		defer func() {
			fx.connsMu.Lock()
			delete(fx.conns, cid)
			fx.connsMu.Unlock()
		}()
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		_, _ = fmt.Fprintf(w, "event: endpoint\ndata: {\"endpoint\":%q}\n\n", fx.server.URL+"/message?c="+cid)
		flusher.Flush()
		for {
			select {
			case resp := <-ch:
				encoded, _ := json.Marshal(resp)
				_, _ = fmt.Fprintf(w, "data:%s\n\n", encoded)
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	mux.HandleFunc("/message", func(w http.ResponseWriter, r *http.Request) {
		var req mcp.Request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		if strings.HasPrefix(req.Method, "notifications/") {
			return
		}
		fx.connsMu.Lock()
		ch := fx.conns[r.URL.Query().Get("c")]
		fx.connsMu.Unlock()
		if ch == nil {
			return // the owning stream is gone; drop the response
		}
		var resp mcp.Response
		switch req.Method {
		case "initialize":
			resp = mcp.Response{JSONRPC: mcp.JSONRPCVersion2, ID: req.ID, Result: map[string]any{
				"protocolVersion": "2025-03-26",
				"serverInfo":      map[string]any{"name": "gw-e2e", "version": "0.0.1"},
			}}
		case "tools/list":
			resp = mcp.Response{JSONRPC: mcp.JSONRPCVersion2, ID: req.ID, Result: map[string]any{
				"tools": []map[string]any{
					{"name": "ping", "inputSchema": map[string]any{"type": "object"}},
				},
			}}
		default:
			resp = mcp.Response{JSONRPC: mcp.JSONRPCVersion2, ID: req.ID, Result: map[string]any{}}
		}
		select {
		case ch <- resp:
		default:
		}
	})

	fx.server = httptest.NewServer(mux)
	t.Cleanup(fx.server.Close)
	return fx
}

func (fx *grantFixture) authorizeHits() int {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	return fx.authHits
}

// oauthChallengeS256 re-exports the PKCE binding check for the fixture; a
// thin alias so the pin reads like the flow it pins.
func oauthChallengeS256(verifier string) string {
	return oauth.ChallengeS256(verifier)
}

// TestBuildMCPToolIndexNeedsAuthGrantsOutOfBand pins the review round 1
// finding 1 fix end to end.
func TestBuildMCPToolIndexNeedsAuthGrantsOutOfBand(t *testing.T) {
	fx := newGrantFixture(t)
	t.Setenv("NENYA_TEST_GW_GRANT_KEY", strings.Repeat("z", 32))
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"srv": {
			URL:       fx.server.URL + "/mcp",
			Transport: "sse",
			OAuth: &config.MCPOAuthConfig{
				Enabled:        true,
				SealKey:        "env:NENYA_TEST_GW_GRANT_KEY",
				TokenStorePath: filepath.Join(t.TempDir(), "tokens.enc"),
				RedirectURI:    "http://127.0.0.1:0/callback",
			},
		},
	}
	logs := &captureBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	clients, unavailable := buildMCPClients(cfg, testSecrets(), logger)
	if _, ok := clients["srv"]; !ok {
		t.Fatalf("the armed server must construct, unavailable: %v", unavailable)
	}
	// LIFO teardown: the client's transport must close BEFORE the fixture
	// server's active-connection wait drains (the SSE reader only exits on
	// client disconnect — the bearer-pin cleanup lesson).
	t.Cleanup(func() { _ = clients["srv"].Close() })
	gw := &NenyaGateway{
		MCPClients:   clients,
		MCPToolIndex: mcp.NewToolRegistry(),
		Logger:       logger,
	}
	// Teardown LIFO: gw.Close cancels the pending grant and closes the
	// transport BEFORE the fixture server's active-connection wait (the
	// out-of-band goroutine must not outlive the test).
	t.Cleanup(gw.Close)

	// Boot: the fast path reports needs_auth; the server is NOT failed and
	// the grant spawns out of band.
	gw.buildMCPToolIndex(context.Background(), logger)
	if entry, seen := gw.MCPServerStatus("srv"); !seen || entry.Status != MCPServerStatusDiscovering {
		t.Fatalf("boot must leave a needs_auth server discovering (the grant is running), got %+v seen=%v", entry, seen)
	}

	// The operator reads the authorize URL from the WARN log and visits it
	// (the production loop: URL at WARN → browser → loopback code).
	var authorizeURL string
	opDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(opDeadline) {
		for _, line := range strings.Split(logs.String(), "\n") {
			if i := strings.Index(line, "authorize_url="); i >= 0 {
				// slog quotes values containing special characters —
				// strip the surrounding quotes before visiting.
				authorizeURL = strings.Trim(strings.TrimSpace(line[i+len("authorize_url="):]), `"`)
			}
		}
		if authorizeURL != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if authorizeURL == "" {
		t.Fatalf("the out-of-band grant never surfaced the authorize URL; logs: %s", logs.String())
	}
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := browser.Get(authorizeURL)
	if err != nil {
		t.Fatalf("operator visit: %v", err)
	}
	_ = resp.Body.Close()

	// The grant settles: authorized → connected → tools live.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		entry, seen := gw.MCPServerStatus("srv")
		if seen && entry.Status == MCPServerStatusOK && len(clients["srv"].ListTools()) > 0 {
			// The full chain ran: authorize page, DCR, PKCE exchange,
			// MCP handshake, tools.
			if fx.authorizeHits() == 0 {
				t.Fatal("the out-of-band grant must have visited the authorize endpoint")
			}
			if len(gw.MCPToolIndex.AllRoutes()) == 0 {
				t.Fatal("the granted server's tools must register in the tool index")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	entry, _ := gw.MCPServerStatus("srv")
	t.Fatalf("the out-of-band grant never settled: status=%+v tools=%d lastError=%q",
		entry, len(clients["srv"].ListTools()), entry.LastError)
}

// captureBuffer is a concurrency-safe log sink: the wiring's WARN stream
// doubles as the operator's terminal in this pin.
type captureBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *captureBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *captureBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// TestBuildMCPToolIndexSharedStoreGrantsSerialize pins the round-2
// finding 1 fix end to end at the wiring level: several armed servers
// pointing at ONE token_store_path (the deliberate all-servers-in-one-
// file design) grant in SINGLE-FLIGHT — exactly one consent runs, the
// sibling generation watches for its tokens — and every server ends
// connected with live tools.
func TestBuildMCPToolIndexSharedStoreGrantsSerialize(t *testing.T) {
	fx := newGrantFixture(t)
	t.Setenv("NENYA_TEST_GW_GRANT_KEY", strings.Repeat("w", 32))
	sharedStore := filepath.Join(t.TempDir(), "shared.enc")
	armed := func() *config.MCPOAuthConfig {
		return &config.MCPOAuthConfig{
			Enabled:        true,
			SealKey:        "env:NENYA_TEST_GW_GRANT_KEY",
			TokenStorePath: sharedStore,
			RedirectURI:    "http://127.0.0.1:0/callback",
		}
	}
	cfg := testConfig()
	cfg.MCPServers = map[string]config.MCPServerConfig{
		"srv1": {URL: fx.server.URL + "/mcp", Transport: "sse", OAuth: armed()},
		"srv2": {URL: fx.server.URL + "/mcp", Transport: "sse", OAuth: armed()},
	}
	logs := &captureBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	clients, unavailable := buildMCPClients(cfg, testSecrets(), logger)
	if len(clients) != 2 {
		t.Fatalf("both armed servers must construct, unavailable: %v", unavailable)
	}
	gw := &NenyaGateway{
		MCPClients:   clients,
		MCPToolIndex: mcp.NewToolRegistry(),
		Logger:       logger,
	}
	// Teardown LIFO: gw.Close cancels pending grants and closes the
	// transports BEFORE the fixture server's active-connection wait.
	t.Cleanup(gw.Close)

	gw.buildMCPToolIndex(context.Background(), logger)

	// The operator plays the single consent the single-flight allows.
	var authorizeURL string
	opDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(opDeadline) {
		for _, line := range strings.Split(logs.String(), "\n") {
			if i := strings.Index(line, "authorize_url="); i >= 0 {
				authorizeURL = strings.Trim(strings.TrimSpace(line[i+len("authorize_url="):]), `"`)
			}
		}
		if authorizeURL != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if authorizeURL == "" {
		t.Fatalf("no authorize URL surfaced; logs: %s", logs.String())
	}
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := browser.Get(authorizeURL)
	if err != nil {
		t.Fatalf("operator visit: %v", err)
	}
	_ = resp.Body.Close()

	// Both generations settle: one consent, both clients connected.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ok1, ok2 := false, false
		if e, seen := gw.MCPServerStatus("srv1"); seen && e.Status == MCPServerStatusOK && len(clients["srv1"].ListTools()) > 0 {
			ok1 = true
		}
		if e, seen := gw.MCPServerStatus("srv2"); seen && e.Status == MCPServerStatusOK && len(clients["srv2"].ListTools()) > 0 {
			ok2 = true
		}
		if ok1 && ok2 {
			if hits := fx.authorizeHits(); hits != 1 {
				t.Fatalf("single-flight must consent exactly once, authorize hits: %d", hits)
			}
			if len(gw.MCPToolIndex.AllRoutes()) == 0 {
				t.Fatal("the granted servers' tools must register in the tool index")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e1, _ := gw.MCPServerStatus("srv1")
	e2, _ := gw.MCPServerStatus("srv2")
	t.Fatalf("the shared-store grants never settled: srv1=%+v srv2=%+v logs=%s", e1, e2, logs.String())
}

// TestBuildMCPToolIndexWatcherReclaimsDeadSibling pins the round-3
// finding 4 heal END TO END: a reload generation watching a pending
// sibling grant survives the sibling's DEATH (its gateway Closed
// mid-consent, the normal post-reload drain) — the watcher observes the
// freed slot, re-claims the grant once, and a FRESH authorize URL
// surfaces through the session's own WARN callback; the operator's visit
// to the fresh URL settles this generation.
func TestBuildMCPToolIndexWatcherReclaimsDeadSibling(t *testing.T) {
	fx := newGrantFixture(t)
	t.Setenv("NENYA_TEST_GW_RECLAIM_KEY", strings.Repeat("r", 32))
	sharedStore := filepath.Join(t.TempDir(), "shared.enc")
	armed := func() *config.MCPOAuthConfig {
		return &config.MCPOAuthConfig{
			Enabled:        true,
			SealKey:        "env:NENYA_TEST_GW_RECLAIM_KEY",
			TokenStorePath: sharedStore,
			RedirectURI:    "http://127.0.0.1:0/callback",
		}
	}
	newGen := func() (*NenyaGateway, *captureBuffer, *slog.Logger) {
		cfg := testConfig()
		cfg.MCPServers = map[string]config.MCPServerConfig{
			"srv": {URL: fx.server.URL + "/mcp", Transport: "sse", OAuth: armed()},
		}
		logs := &captureBuffer{}
		logger := slog.New(slog.NewTextHandler(logs, nil))
		clients, unavailable := buildMCPClients(cfg, testSecrets(), logger)
		if len(clients) != 1 {
			t.Fatalf("the generation must construct, unavailable: %v", unavailable)
		}
		gw := &NenyaGateway{
			MCPClients:   clients,
			MCPToolIndex: mcp.NewToolRegistry(),
			Logger:       logger,
		}
		return gw, logs, logger
	}
	extractURLs := func(logs *captureBuffer) []string {
		var urls []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if i := strings.Index(line, "authorize_url="); i >= 0 {
				urls = append(urls, strings.Trim(strings.TrimSpace(line[i+len("authorize_url="):]), `"`))
			}
		}
		return urls
	}
	waitURL := func(logs *captureBuffer, within time.Duration) string {
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if urls := extractURLs(logs); len(urls) > 0 {
				return urls[len(urls)-1]
			}
			time.Sleep(20 * time.Millisecond)
		}
		return ""
	}

	gw1, logs1, logger1 := newGen()
	gw2, logs2, logger2 := newGen()
	// Teardown LIFO: the slot-holder's gateway closes FIRST (it is the
	// dead sibling the test already drained mid-test).
	t.Cleanup(gw2.Close)
	t.Cleanup(gw1.Close)

	// Generation 1 wins the slot; the operator sees its URL but never
	// visits it.
	gw1.buildMCPToolIndex(context.Background(), logger1)
	url1 := waitURL(logs1, 5*time.Second)
	if url1 == "" {
		t.Fatalf("generation 1 surfaced no URL; logs: %s", logs1.String())
	}

	// Serialize the roles (review round 4, finding 4): map iteration must
	// not decide which generation holds the slot — assert generation 1's
	// client OWNS it before generation 2 arms, so the pin heals the
	// pairing its comment claims.
	if !oauth.GrantPending(fx.server.URL + "/mcp") {
		t.Fatal("generation 1 does not hold the grant slot — the pin's roles are not serialized")
	}

	// Generation 2 (the reload) becomes a watcher — no second URL while
	// the slot holds.
	gw2.buildMCPToolIndex(context.Background(), logger2)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs2.String(), "watching for its tokens") {
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(logs2.String(), "watching for its tokens") {
		t.Fatalf("generation 2 never became a watcher; logs: %s", logs2.String())
	}

	// The sibling DIES mid-consent: the slot frees with no tokens and the
	// printed URL is dead.
	gw1.Close()

	// The watcher must notice the freed slot, re-claim, and surface a
	// FRESH URL.
	url2 := waitURL(logs2, 5*time.Second)
	if url2 == "" {
		t.Fatalf("no fresh URL after sibling death; logs: %s", logs2.String())
	}
	if url2 == url1 || !strings.HasPrefix(url2, "http://127.0.0.1:") {
		t.Fatal("the re-claim must bind a FRESH loopback URL")
	}

	// The operator visits the fresh URL; this generation settles with its
	// tools live.
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := browser.Get(url2)
	if err != nil {
		t.Fatalf("operator visit: %v", err)
	}
	_ = resp.Body.Close()
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if e, seen := gw2.MCPServerStatus("srv"); seen && e.Status == MCPServerStatusOK && len(gw2.MCPToolIndex.AllRoutes()) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e, _ := gw2.MCPServerStatus("srv")
	t.Fatalf("the re-claimed grant never settled: %+v logs=%s", e, logs2.String())
}

// TestBuildMCPToolIndexGrantSurvivesRepeatedSiblingDeaths exercises the
// recovery composition END TO END: consecutive slot-holder deaths (each
// gateway Closed mid-consent, the normal reload drain) leave a surviving
// watcher that re-claims and settles with a fresh URL and live tools.
// Which watcher wins each re-claim race is interleaving-dependent — the
// DECISION semantics (free-slot re-probe, window floor, attempt caps)
// are pinned deterministically by TestGrantWindowFloor and
// TestGrantAttemptWindow; this pin proves the machinery composes across
// real deaths. (Pre-fix this passed via a lucky interleaving — the
// budget-spent watcher never faced the second death; the unit pins and
// the flag-free re-probe are what bind the semantics.)
func TestBuildMCPToolIndexGrantSurvivesRepeatedSiblingDeaths(t *testing.T) {
	fx := newGrantFixture(t)
	t.Setenv("NENYA_TEST_GW_RECYCLE_KEY", strings.Repeat("y", 32))
	sharedStore := filepath.Join(t.TempDir(), "shared.enc")
	armed := func() *config.MCPOAuthConfig {
		return &config.MCPOAuthConfig{
			Enabled:        true,
			SealKey:        "env:NENYA_TEST_GW_RECYCLE_KEY",
			TokenStorePath: sharedStore,
			RedirectURI:    "http://127.0.0.1:0/callback",
		}
	}
	newGen := func() (*NenyaGateway, *captureBuffer, *slog.Logger) {
		cfg := testConfig()
		cfg.MCPServers = map[string]config.MCPServerConfig{
			"srv": {URL: fx.server.URL + "/mcp", Transport: "sse", OAuth: armed()},
		}
		logs := &captureBuffer{}
		logger := slog.New(slog.NewTextHandler(logs, nil))
		clients, unavailable := buildMCPClients(cfg, testSecrets(), logger)
		if len(clients) != 1 {
			t.Fatalf("the generation must construct, unavailable: %v", unavailable)
		}
		gw := &NenyaGateway{
			MCPClients:   clients,
			MCPToolIndex: mcp.NewToolRegistry(),
			Logger:       logger,
		}
		return gw, logs, logger
	}
	lastURL := func(logs *captureBuffer) string {
		var u string
		for _, line := range strings.Split(logs.String(), "\n") {
			if i := strings.Index(line, "authorize_url="); i >= 0 {
				u = strings.Trim(strings.TrimSpace(line[i+len("authorize_url="):]), `"`)
			}
		}
		return u
	}
	waitURL := func(logs *captureBuffer, within time.Duration) string {
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) {
			if u := lastURL(logs); u != "" {
				return u
			}
			time.Sleep(20 * time.Millisecond)
		}
		return ""
	}
	waitWatching := func(logs *captureBuffer, within time.Duration) {
		deadline := time.Now().Add(within)
		for time.Now().Before(deadline) && !strings.Contains(logs.String(), "watching for its tokens") {
			time.Sleep(20 * time.Millisecond)
		}
	}

	gw1, logs1, logger1 := newGen()
	gw2, logs2, logger2 := newGen()
	gw3, logs3, logger3 := newGen()
	// Teardown LIFO: first generation closes first.
	t.Cleanup(gw3.Close)
	t.Cleanup(gw2.Close)
	t.Cleanup(gw1.Close)

	// Generation 1 wins the slot (serialized by the probe below); the
	// operator never visits its URL.
	gw1.buildMCPToolIndex(context.Background(), logger1)
	url1 := waitURL(logs1, 5*time.Second)
	if url1 == "" {
		t.Fatalf("generation 1 surfaced no URL; logs: %s", logs1.String())
	}
	if !oauth.GrantPending(fx.server.URL + "/mcp") {
		t.Fatal("generation 1 does not hold the grant slot — roles not serialized")
	}

	// Generations 2 and 3 both become watchers.
	gw2.buildMCPToolIndex(context.Background(), logger2)
	waitWatching(logs2, 3*time.Second)
	if !strings.Contains(logs2.String(), "watching for its tokens") {
		t.Fatalf("generation 2 never became a watcher; logs: %s", logs2.String())
	}
	gw3.buildMCPToolIndex(context.Background(), logger3)
	waitWatching(logs3, 3*time.Second)
	if !strings.Contains(logs3.String(), "watching for its tokens") {
		t.Fatalf("generation 3 never became a watcher; logs: %s", logs3.String())
	}

	// Death #1: the slot-holder dies mid-consent. Exactly one watcher
	// re-claims and surfaces a fresh URL; the loser re-watches.
	gw1.Close()
	type gen struct {
		gw   *NenyaGateway
		logs *captureBuffer
		url  string
	}
	var winner *gen
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && winner == nil {
		for _, g := range []*gen{{gw2, logs2, ""}, {gw3, logs3, ""}} {
			if u := lastURL(g.logs); u != "" {
				winner = &gen{g.gw, g.logs, u}
				break
			}
		}
		if winner == nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if winner == nil {
		t.Fatalf("no watcher re-claimed after the first sibling death; logs2=%s logs3=%s", logs2.String(), logs3.String())
	}

	// Death #2: the re-claimer dies mid-consent too. The remaining
	// watcher must STILL recover — re-claim the genuinely-free slot and
	// settle — not spend its recovery on the first death.
	winner.gw.Close()
	var survivorLogs *captureBuffer
	var survivorGW *NenyaGateway
	if winner.gw == gw2 {
		survivorGW, survivorLogs = gw3, logs3
	} else {
		survivorGW, survivorLogs = gw2, logs2
	}
	url3 := waitURL(survivorLogs, 8*time.Second)
	if url3 == "" {
		t.Fatalf("the surviving watcher never recovered from the second sibling death; logs=%s", survivorLogs.String())
	}
	if url3 == winner.url || url3 == url1 || !strings.HasPrefix(url3, "http://127.0.0.1:") {
		t.Fatalf("the survivor must bind a FRESH loopback URL, got %q", url3)
	}
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := browser.Get(url3)
	if err != nil {
		t.Fatalf("operator visit: %v", err)
	}
	_ = resp.Body.Close()
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if e, seen := survivorGW.MCPServerStatus("srv"); seen && e.Status == MCPServerStatusOK && len(survivorGW.MCPToolIndex.AllRoutes()) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	e, _ := survivorGW.MCPServerStatus("srv")
	t.Fatalf("the survivor's grant never settled: %+v logs=%s", e, survivorLogs.String())
}
