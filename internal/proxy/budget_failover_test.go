package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/auth"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/testutil"
)

// budgetChainProxy builds a proxy whose agent chain is the given providers (in
// order) and whose key carries the given daily budget/tier. The upstreams are
// supplied per provider so a test can assert which target served.
func budgetChainProxy(t *testing.T, providers []config.ProviderConfig, key config.ApiKey, maxRPM, maxTPM int) (*Proxy, *gateway.NenyaGateway) {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(maxRPM)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(maxTPM)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	// One same-target retry keeps the failover tests fast (the retry loop
	// sleeps between same-target attempts).
	cfg.Governance.MaxRetryAttempts = 1
	cfg.Providers = map[string]config.ProviderConfig{}
	models := make([]config.AgentModel, 0, len(providers))
	for i, p := range providers {
		name := fmt.Sprintf("p%d", i+1)
		cfg.Providers[name] = p
		models = append(models, config.AgentModel{Provider: name, Model: "test-model"})
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {Strategy: "fallback", Models: models},
	}
	key.Name = "budget-key"
	key.Token = "budget-key-token-1234567890"
	key.Roles = []string{"user"}
	key.Enabled = true
	secrets := &config.SecretsConfig{
		ClientToken: "primary-token-1234567890",
		ApiKeys:     map[string]config.ApiKey{"budget-key": key},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Proxy{}
	p.StoreGateway(gw)
	return p, gw
}

func okUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	t.Cleanup(up.Close)
	return up, &calls
}

// sseUpstream serves an SSE chat completion with no tool call, so the MCP loop
// runs exactly one iteration and then replays the buffered response.
func sseUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(up.Close)
	return up, &calls
}

func budgetRequest() *http.Request {
	// A long prompt so the token estimate comfortably exceeds a 1-token
	// provider budget (the budget guard compares the request estimate).
	body := `{"model":"test-agent","stream":false,"messages":[{"role":"user","content":"please tell me a fairly long story about dragons and castles and the many adventures of their keepers in the high mountains"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer budget-key-token-1234567890")
	return req
}

// TestProviderBudgetExhaustedTargetIsSkipped pins NENYA-188's failover rule: a
// target whose provider daily budget is exhausted (for a "fill"-tier key) is
// skipped so the sweep can serve from a later target with headroom, instead of
// failing the whole request.
func TestProviderBudgetExhaustedTargetIsSkipped(t *testing.T) {
	first, firstCalls := okUpstream(t)
	second, secondCalls := okUpstream(t)

	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: second.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusOK {
		t.Fatalf("expected the request to be served by the second target, got %d: %s", rec.Code, rec.Body.String())
	}
	if firstCalls.Load() != 0 {
		t.Errorf("budget-exhausted target was dispatched %d times, want 0", firstCalls.Load())
	}
	if secondCalls.Load() != 1 {
		t.Errorf("second target dispatched %d times, want 1", secondCalls.Load())
	}
	// The skipped provider must not have consumed any budget.
	providers, _ := gw.KeyUsage.Snapshot()["providers"].(map[string]interface{})
	if entry, ok := providers["p1"].(map[string]int); ok && entry["day_tokens"] != 0 {
		t.Errorf("skipped provider p1 day_tokens = %d, want 0", entry["day_tokens"])
	}
}

// TestProviderBudgetExhaustedEverywhereReportsBudget pins the terminal case: if
// every target's provider budget is exhausted, the client gets the budget
// reason (429 rate_limited with provider_budget) rather than a generic
// exhaustion.
func TestProviderBudgetExhaustedEverywhereReportsBudget(t *testing.T) {
	first, firstCalls := okUpstream(t)
	second, secondCalls := okUpstream(t)

	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: second.URL, AuthStyle: "none", TokenBudgetDaily: 1},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "provider_budget") {
		t.Errorf("expected the provider_budget reason, got %s", rec.Body.String())
	}
	if firstCalls.Load()+secondCalls.Load() != 0 {
		t.Errorf("budget-exhausted targets were dispatched (%d + %d), want 0", firstCalls.Load(), secondCalls.Load())
	}
	var buf strings.Builder
	gw.Metrics.WritePrometheus(&buf)
	assertDenialMetric(t, buf.String(), "provider_budget")
}

// TestKeyBudgetChargedOnceAcrossFailover pins NENYA-188's single-reservation
// rule: a multi-target sweep charges the key's daily budget exactly once for the
// logical request, even though each target is budget-checked separately.
func TestKeyBudgetChargedOnceAcrossFailover(t *testing.T) {
	// The first target fails (5xx) so the sweep advances to the second.
	var firstCalls atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	t.Cleanup(failing.Close)
	second, secondCalls := okUpstream(t)

	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: failing.URL, AuthStyle: "none"},
		{URL: second.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 10_000_000}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the failover target to serve, got %d: %s", rec.Code, rec.Body.String())
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
		t.Fatalf("dispatches = %d/%d, want 1/1", firstCalls.Load(), secondCalls.Load())
	}

	keys, ok := gw.KeyUsage.Snapshot()["keys"].(map[string]interface{})
	if !ok {
		t.Fatalf("unexpected key usage snapshot: %v", gw.KeyUsage.Snapshot())
	}
	entry, ok := keys["budget-key"].(map[string]int)
	if !ok {
		t.Fatalf("no usage recorded for budget-key: %v", keys)
	}
	// The charge is the request's token estimate once, not once per dispatch.
	if entry["day_tokens"] <= 0 {
		t.Errorf("day_tokens = %d, want a single positive charge", entry["day_tokens"])
	}
	estimate := gw.CountRequestTokens(map[string]interface{}{
		"model": "test-agent",
		"messages": []interface{}{map[string]interface{}{
			"role":    "user",
			"content": "please tell me a fairly long story about dragons and castles and the many adventures of their keepers in the high mountains",
		}},
	})
	if estimate <= 0 {
		t.Fatalf("estimate = %d, want > 0", estimate)
	}
	// Two dispatches would have charged twice the estimate; a single logical
	// request charges once.
	if entry["day_tokens"] != estimate {
		t.Errorf("day_tokens = %d, want exactly one estimate (%d) — not one per dispatch", entry["day_tokens"], estimate)
	}
}

// TestKeyBudgetDenialIsTerminal pins that the caller's own daily budget fails
// the request without dispatching (a failover cannot help), while the provider
// budget skip is per target.
func TestKeyBudgetDenialIsTerminal(t *testing.T) {
	first, firstCalls := okUpstream(t)
	second, secondCalls := okUpstream(t)

	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none"},
		{URL: second.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 1}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "key_budget") {
		t.Errorf("expected the key_budget reason, got %s", rec.Body.String())
	}
	if firstCalls.Load()+secondCalls.Load() != 0 {
		t.Errorf("a key-budget denial must not dispatch anything (%d + %d)", firstCalls.Load(), secondCalls.Load())
	}
	var buf strings.Builder
	gw.Metrics.WritePrometheus(&buf)
	assertDenialMetric(t, buf.String(), "key_budget")
}

// TestMCPLoopChargesKeyBudget pins NENYA-188's coverage of the MCP path: the
// MCP loop dispatches upstream calls without going through the chat retry
// loop's key-budget charge, so it reserves the caller's daily budget itself —
// once per logical request, before the first dispatch, and a denial is terminal
// (429 key_budget with nothing dispatched).
func TestMCPLoopChargesKeyBudget(t *testing.T) {
	upstream, calls := sseUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: upstream.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 1}, 600, 10_000_000)
	attachTestMCPClient(t, gw)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 from the MCP loop budget charge, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "key_budget") {
		t.Errorf("expected the key_budget reason, got %s", rec.Body.String())
	}
	if calls.Load() != 0 {
		t.Errorf("upstream dispatched %d times, want 0 (the budget charge precedes the first dispatch)", calls.Load())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content type = %q, want text/event-stream (the MCP loop's wire shape)", ct)
	}
}

// TestMCPLoopServesWithinKeyBudget pins that a budgeted key whose estimate fits
// the daily budget is still served by the MCP loop (the charge is not a
// rejection path for normal traffic).
func TestMCPLoopServesWithinKeyBudget(t *testing.T) {
	upstream, calls := sseUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: upstream.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 1_000_000}, 600, 10_000_000)
	attachTestMCPClient(t, gw)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 1 {
		t.Errorf("upstream dispatched %d times, want 1", calls.Load())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("content type = %q, want text/event-stream (the MCP loop replayed SSE)", ct)
	}
	keys, _ := gw.KeyUsage.Snapshot()["keys"].(map[string]interface{})
	entry, _ := keys["budget-key"].(map[string]int)
	if entry["day_tokens"] <= 0 {
		t.Errorf("the MCP loop must charge the key once: %v", keys)
	}
}

// attachTestMCPClient wires a mock MCP server's client and tool registry into
// the gateway so the MCP multi-turn loop runs for the agent.
func attachTestMCPClient(t *testing.T, gw *gateway.NenyaGateway) {
	t.Helper()
	mock := newTestMCPServer(t)
	client := mcp.NewClient(mcp.ClientConfig{
		Name:   "nenya-test",
		URL:    mock.server.URL + "/sse",
		Logger: newTestLogger(),
	})
	if err := client.Initialize(t.Context()); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.RefreshTools(t.Context()); err != nil {
		t.Fatalf("RefreshTools failed: %v", err)
	}
	toolIndex := mcp.NewToolRegistry()
	toolIndex.Register("memory", client.ListTools())
	gw.MCPClients = map[string]*mcp.Client{"memory": client}
	gw.MCPToolIndex = toolIndex
	gw.Config.MCPServers = map[string]config.MCPServerConfig{"memory": {URL: mock.server.URL + "/sse"}}
	for name, agent := range gw.Config.Agents {
		agent.MCP = &config.AgentMCPConfig{Servers: []string{"memory"}}
		gw.Config.Agents[name] = agent
	}
}

// TestReserveKeyBudget pins the reservation helper: it charges the key's daily
// budget with the request estimate, is a no-op without a budgeted key, and
// reports the denial reason when the charge is refused (NENYA-188).
func TestReserveKeyBudget(t *testing.T) {
	gw := &gateway.NenyaGateway{KeyUsage: auth.NewKeyUsageTracker(nil)}

	if reason, denied := reserveKeyBudget(gw, nil, 100); denied || reason != "" {
		t.Fatalf("nil key: reason=%q denied=%v, want a no-op", reason, denied)
	}
	if reason, denied := reserveKeyBudget(gw, &config.ApiKey{Name: "unbudgeted"}, 100); denied {
		t.Fatalf("unbudgeted key: reason=%q, want a no-op", reason)
	}
	key := &config.ApiKey{Name: "k", TokenBudgetDaily: 100}
	if reason, denied := reserveKeyBudget(gw, key, 40); denied {
		t.Fatalf("first charge denied: %q", reason)
	}
	keys, _ := gw.KeyUsage.Snapshot()["keys"].(map[string]interface{})
	entry, _ := keys["k"].(map[string]int)
	if entry["day_tokens"] != 40 {
		t.Fatalf("day_tokens = %d, want 40", entry["day_tokens"])
	}
	// The reservation is non-refundable and cumulative.
	if reason, denied := reserveKeyBudget(gw, key, 40); denied {
		t.Fatalf("second charge denied: %q", reason)
	}
	if reason, denied := reserveKeyBudget(gw, key, 40); !denied || reason != "key_budget" {
		t.Fatalf("over-budget charge: reason=%q denied=%v, want key_budget/true", reason, denied)
	}
	// A refused charge does not consume budget.
	keys, _ = gw.KeyUsage.Snapshot()["keys"].(map[string]interface{})
	entry, _ = keys["k"].(map[string]int)
	if entry["day_tokens"] != 80 {
		t.Fatalf("day_tokens after a refused charge = %d, want 80", entry["day_tokens"])
	}
}

// assertDenialMetric asserts the denial counter carries the key name and reason
// (tolerant of label rendering order).
func assertDenialMetric(t *testing.T, metrics, reason string) {
	t.Helper()
	for _, line := range strings.Split(metrics, "\n") {
		if !strings.HasPrefix(line, "nenya_auth_denials_total{") {
			continue
		}
		if strings.Contains(line, `key_name="budget-key"`) && strings.Contains(line, `reason="`+reason+`"`) {
			return
		}
	}
	t.Errorf("expected nenya_auth_denials_total{key_name=\"budget-key\", reason=%q}, got:\n%s", reason, metrics)
}

// TestBudgetSkipDoesNotMaskALaterFailure pins the NENYA-188 reporting rule: a
// budget-skipped target must not turn a later target's real failure into a
// budget 429. The client keeps the provider error, and the budget skip only
// changes which target served.
func TestBudgetSkipDoesNotMaskALaterFailure(t *testing.T) {
	first, firstCalls := okUpstream(t)
	var secondCalls atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded"}}`))
	}))
	t.Cleanup(failing.Close)

	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: failing.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 10_000_000, BudgetTier: "fill"}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("a later target reached the provider and failed: got a budget 429 (%s) instead of its own error", rec.Body.String())
	}
	// 88839603: the skip IS named — but only as attribution in
	// targets_skipped, never as the outcome. The error object itself stays
	// the later target's real provider failure.
	var env struct {
		Error struct {
			Type      string `json:"type"`
			ErrorKind string `json:"error_kind"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode exhaustion body: %v — %s", err, rec.Body.String())
	}
	if env.Error.Type != "provider_error" || env.Error.ErrorKind != "provider_error" {
		t.Errorf("the outcome must stay the real provider error, got type=%q kind=%q: %s", env.Error.Type, env.Error.ErrorKind, rec.Body.String())
	}
	if firstCalls.Load() != 0 {
		t.Errorf("budget-exhausted target was dispatched %d times, want 0", firstCalls.Load())
	}
	if secondCalls.Load() == 0 {
		t.Error("expected the second target to be dispatched")
	}
}

// TestBudgetSkipDoesNotMaskAnHTMLFailure pins the structural masking rule for
// the HTML-rejection path: an upstream that answered 200 with text/html was
// reached, so its skip must not be reported as a budget exhaustion.
func TestBudgetSkipDoesNotMaskAnHTMLFailure(t *testing.T) {
	first, firstCalls := okUpstream(t)
	var secondCalls atomic.Int32
	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCalls.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>proxy interstitial</body></html>"))
	}))
	t.Cleanup(html.Close)

	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: html.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 10_000_000, BudgetTier: "fill"}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())

	if rec.Code == http.StatusTooManyRequests {
		t.Fatalf("an HTML response reached a provider: got a budget 429 (%s)", rec.Body.String())
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("code = %d, want the generic exhaustion 503 for the reached HTML target", rec.Code)
	}
	// 88839603: the skip IS named — but only as attribution in
	// targets_skipped, never as the outcome. The error object itself stays
	// the generic provider exhaustion for the reached HTML target.
	var env struct {
		Error struct {
			Type      string `json:"type"`
			ErrorKind string `json:"error_kind"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode exhaustion body: %v — %s", err, rec.Body.String())
	}
	if env.Error.Type != "provider_error" || env.Error.ErrorKind != "provider_error" {
		t.Errorf("the outcome must stay the generic provider exhaustion, got type=%q kind=%q: %s", env.Error.Type, env.Error.ErrorKind, rec.Body.String())
	}
	if firstCalls.Load() != 0 {
		t.Errorf("budget-exhausted target was dispatched %d times, want 0", firstCalls.Load())
	}
	if secondCalls.Load() == 0 {
		t.Error("expected the second target to be dispatched")
	}
}

// TestAlwaysTierIgnoresExhaustedProviderBudget pins the tier rule: an `always`
// key (the default) is served even when the provider budget is exhausted, and
// the skip path does not charge provider budget for a target it skipped.
func TestAlwaysTierIgnoresExhaustedProviderBudget(t *testing.T) {
	first, firstCalls := okUpstream(t)
	second, secondCalls := okUpstream(t)

	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: first.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: second.URL, AuthStyle: "none", TokenBudgetDaily: 1},
	}, config.ApiKey{TokenBudgetDaily: 10_000_000}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("always-tier key must be served, got %d: %s", rec.Code, rec.Body.String())
	}
	if firstCalls.Load() != 1 || secondCalls.Load() != 0 {
		t.Errorf("dispatches = %d/%d, want the first target only", firstCalls.Load(), secondCalls.Load())
	}
	// The `always` tier charges the provider budget for the target it serves;
	// the never-guarded second provider keeps no usage entry at all (the
	// skipped-provider-at-zero case is asserted in
	// TestProviderBudgetExhaustedTargetIsSkipped).
	providers, _ := gw.KeyUsage.Snapshot()["providers"].(map[string]interface{})
	if entry, ok := providers["p2"].(map[string]int); ok && entry["day_tokens"] != 0 {
		t.Errorf("provider p2 day_tokens = %d, want 0 (never dispatched)", entry["day_tokens"])
	}
}

// TestIdentityOutputCeilingClampsDispatch pins the per-identity output
// ceilings at the dispatch seam (issue 72939dae slice 2, RED-first
// behavioral): (1) a client cap above the key's max_output_tokens_per_request
// is clamped in the dispatched payload (smaller-cap-wins, NENYA-179); (2) a
// payload without a usable cap is NOT injected with one — the ceiling binds
// via the reservation and daily charge instead, the gateway never invents a
// cap the client did not send; (3) a key whose max_output_tokens_per_day
// cannot admit the reserved output gets the typed key_budget 429 with the
// upstream never contacted.
func TestIdentityOutputCeilingClampsDispatch(t *testing.T) {
	captureUpstream := func(t *testing.T) (*httptest.Server, func() string, *atomic.Int32) {
		t.Helper()
		var mu sync.Mutex
		var lastBody []byte
		var calls atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			lastBody = b
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
		}))
		t.Cleanup(up.Close)
		return up, func() string {
			mu.Lock()
			defer mu.Unlock()
			return string(lastBody)
		}, &calls
	}

	send := func(t *testing.T, p *Proxy, reqBody string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer budget-key-token-1234567890")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}
	reqBody := func(maxTokens string) string {
		body := `{"model":"test-agent","stream":false,` + maxTokens + `"messages":[{"role":"user","content":"please tell me a fairly long story about dragons and castles and the many adventures of their keepers in the high mountains"}]}`
		return body
	}

	t.Run("client cap clamped to identity ceiling", func(t *testing.T) {
		up, body, calls := captureUpstream(t)
		p, _ := budgetChainProxy(t, []config.ProviderConfig{
			{URL: up.URL, AuthStyle: "none"},
		}, config.ApiKey{
			Token:                     "budget-key-token-1234567890",
			MaxOutputTokensPerRequest: 100,
		}, 600, 10_000_000)

		rec := send(t, p, reqBody(`"max_tokens":5000,`))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var dispatched map[string]any
		if err := json.Unmarshal([]byte(body()), &dispatched); err != nil {
			t.Fatalf("upstream body not JSON: %v (%q)", err, body())
		}
		if got := dispatched["max_tokens"]; got != float64(100) {
			t.Errorf("dispatched max_tokens = %v, want the identity ceiling 100 (client asked 5000)", got)
		}
		if calls.Load() != 1 {
			t.Errorf("upstream dispatched %d times, want 1", calls.Load())
		}
	})

	t.Run("absent cap is not injected", func(t *testing.T) {
		up, body, calls := captureUpstream(t)
		p, _ := budgetChainProxy(t, []config.ProviderConfig{
			{URL: up.URL, AuthStyle: "none"},
		}, config.ApiKey{
			Token:                     "budget-key-token-1234567890",
			MaxOutputTokensPerRequest: 100,
		}, 600, 10_000_000)

		rec := send(t, p, reqBody(""))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		if strings.Contains(body(), "max_tokens") {
			t.Errorf("gateway must not invent a cap the client did not send, dispatched: %s", body())
		}
		if calls.Load() != 1 {
			t.Errorf("upstream dispatched %d times, want 1", calls.Load())
		}
	})

	t.Run("daily output ceiling denies with key_budget", func(t *testing.T) {
		up, _, calls := captureUpstream(t)
		p, _ := budgetChainProxy(t, []config.ProviderConfig{
			{URL: up.URL, AuthStyle: "none"},
		}, config.ApiKey{
			Token:                 "budget-key-token-1234567890",
			MaxOutputTokensPerDay: 1,
		}, 600, 10_000_000)

		rec := send(t, p, reqBody(`"max_tokens":5000,`))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429 key_budget, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "key_budget") {
			t.Errorf("denial must name the closed key_budget vocabulary: %s", rec.Body.String())
		}
		if calls.Load() != 0 {
			t.Errorf("upstream must never see a budget-denied request, dispatched %d times", calls.Load())
		}
	})

	// Round-1 MINOR-3, premise corrected by the pin's own RED evidence:
	// the dispatched body carries NO newer spelling at all — the gateway's
	// harness payload normalization (NENYA-186) dedups duplicate cap
	// spellings to the canonical max_tokens before dispatch, closing the
	// "executor honors the newer spelling" escape structurally. The pin
	// guards that canonical outcome.
	t.Run("both spellings normalize to the canonical clamp", func(t *testing.T) {
		up, body, calls := captureUpstream(t)
		p, _ := budgetChainProxy(t, []config.ProviderConfig{
			{URL: up.URL, AuthStyle: "none"},
		}, config.ApiKey{
			Token:                     "budget-key-token-1234567890",
			MaxOutputTokensPerRequest: 100,
		}, 600, 10_000_000)

		rec := send(t, p, reqBody(`"max_tokens":5000,"max_completion_tokens":3000,`))
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var dispatched map[string]any
		if err := json.Unmarshal([]byte(body()), &dispatched); err != nil {
			t.Fatalf("upstream body not JSON: %v (%q)", err, body())
		}
		// Disclosed premise correction (round-1 MINOR-3): the RED run showed
		// dispatched max_completion_tokens = <nil> — the gateway's own
		// harness payload normalization (NENYA-186) dedups duplicate cap
		// spellings to the canonical max_tokens BEFORE dispatch, so the
		// "executor honors the newer spelling" escape cannot arise through
		// this gateway. The pin asserts the canonical outcome.
		if got := dispatched["max_tokens"]; got != float64(100) {
			t.Errorf("dispatched max_tokens = %v, want the identity ceiling 100", got)
		}
		if _, present := dispatched["max_completion_tokens"]; present {
			t.Errorf("duplicate cap spellings must normalize to the canonical max_tokens (NENYA-186), dispatched max_completion_tokens = %v", dispatched["max_completion_tokens"])
		}
		if calls.Load() != 1 {
			t.Errorf("upstream dispatched %d times, want 1", calls.Load())
		}
	})

	// Round-1 MINOR-2: the reservation must reflect the ACTUAL output bound
	// — for an absent-cap client the wire bound is the target's declared
	// max (the gateway never invents a cap, so the ceiling cannot bind),
	// NOT the ceiling. RED behavioral: the reservation wrongly min-chains
	// the ceiling pre-fix, so daily 1500 admits a declared-2000 bound.
	t.Run("absent cap reserves the declared bound", func(t *testing.T) {
		up, _, calls := captureUpstream(t)
		p, _ := identityChainProxy(t, up.URL, config.ApiKey{
			Token:                     "budget-key-token-1234567890",
			MaxOutputTokensPerRequest: 1000,
			MaxOutputTokensPerDay:     1500,
		}, 2000)

		rec := send(t, p, reqBody(""))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("absent cap on a declared-2000 target must reserve 2000 and deny at daily 1500, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "key_budget") {
			t.Errorf("denial must name the closed key_budget vocabulary: %s", rec.Body.String())
		}
		if calls.Load() != 0 {
			t.Errorf("upstream must never see a budget-denied request, dispatched %d times", calls.Load())
		}
	})

	t.Run("absent cap within declared bound is served", func(t *testing.T) {
		up, _, calls := captureUpstream(t)
		p, _ := identityChainProxy(t, up.URL, config.ApiKey{
			Token:                     "budget-key-token-1234567890",
			MaxOutputTokensPerRequest: 1000,
			MaxOutputTokensPerDay:     2500,
		}, 2000)

		rec := send(t, p, reqBody(""))
		if rec.Code != http.StatusOK {
			t.Fatalf("reservation 2000 fits daily 2500, got %d: %s", rec.Code, rec.Body.String())
		}
		if calls.Load() != 1 {
			t.Errorf("upstream dispatched %d times, want 1", calls.Load())
		}
	})
}

// identityChainProxy mirrors budgetChainProxy but declares the agent model's
// max_output, so the reservation's declared-cap path is exercisable.
func identityChainProxy(t *testing.T, upstreamURL string, key config.ApiKey, maxOutput int) (*Proxy, *gateway.NenyaGateway) {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(600)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(10_000_000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.MaxRetryAttempts = 1
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {URL: upstreamURL, AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {Strategy: "fallback", Models: []config.AgentModel{{Provider: "p1", Model: "test-model", MaxOutput: maxOutput}}},
	}
	key.Name = "budget-key"
	key.Roles = []string{"user"}
	key.Enabled = true
	secrets := &config.SecretsConfig{
		ClientToken: "identity-pin-client-token-0123456789",
		ApiKeys:     map[string]config.ApiKey{"budget-key": key},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	p := &Proxy{}
	p.StoreGateway(gw)
	return p, gw
}

// TestAdmitMCPIdentityCeilings pins the MCP-route admission (round 1
// MAJOR-1): the MCP branch returns before newRetryLoop, so both ceilings
// must be applied at the branch — the payload is CLAMPED (visible even on
// the denial path, since the clamp precedes the charge), the daily output
// charge denies in the loop's own SSE 429 shape (NENYA-188 parity), and an
// admitted request carries the clamped cap into the loop's shared payload
// map (the loop re-marshals it per iteration). RED as symbol-absent
// (disclosed compile RED): the admission function does not exist pre-fix.
func TestAdmitMCPIdentityCeilings(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(up.Close)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: up.URL, AuthStyle: "none"}}, config.ApiKey{
		Token:                     "budget-key-token-1234567890",
		MaxOutputTokensPerRequest: 100,
		MaxOutputTokensPerDay:     1,
	}, 600, 10_000_000)
	key := &config.ApiKey{
		Name:                      "budget-key",
		Token:                     "budget-key-token-1234567890",
		Roles:                     []string{"user"},
		Enabled:                   true,
		MaxOutputTokensPerRequest: 100,
		MaxOutputTokensPerDay:     1,
	}
	_ = p

	t.Run("denial clamps then refuses in SSE 429", func(t *testing.T) {
		req := &chatRequest{
			Payload:     map[string]any{"model": "test-agent", "max_tokens": float64(5000), "messages": []any{map[string]any{"role": "user", "content": "tell me a fairly long story about dragons and castles and their keepers"}}},
			ModelName:   "test-agent",
			HasMCPTools: true,
		}
		rec := httptest.NewRecorder()
		allowed := admitMCPIdentityCeilings(gw, rec, req, key)
		if allowed {
			t.Fatal("daily output 1 cannot admit a 100-token reservation")
		}
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("expected 429, got %d: %s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "key_budget") {
			t.Errorf("denial must name the closed key_budget vocabulary: %s", rec.Body.String())
		}
		if got := req.Payload["max_tokens"]; got != 100 {
			t.Errorf("the clamp must precede the charge (reservation reads the clamped payload), payload max_tokens = %v", got)
		}
	})

	t.Run("admitted request carries the clamped cap", func(t *testing.T) {
		key2 := *key
		key2.MaxOutputTokensPerDay = 10_000
		req := &chatRequest{
			Payload:     map[string]any{"model": "test-agent", "max_tokens": float64(5000), "messages": []any{map[string]any{"role": "user", "content": "tell me a fairly long story about dragons and castles and their keepers"}}},
			ModelName:   "test-agent",
			HasMCPTools: true,
		}
		rec := httptest.NewRecorder()
		if !admitMCPIdentityCeilings(gw, rec, req, &key2) {
			t.Fatalf("daily 10000 must admit a 100-token reservation: %d %s", rec.Code, rec.Body.String())
		}
		if got := req.Payload["max_tokens"]; got != 100 {
			t.Errorf("admitted request must carry the clamped cap into the loop's shared payload, max_tokens = %v", got)
		}
	})
}

// statusCodeUpstream serves a fixed HTTP status with a dispatch counter —
// the failing leg of the failover-attribution pins (88839603).
func statusCodeUpstream(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.ReadAll(r.Body)
		http.Error(w, "upstream failed", status)
	}))
	t.Cleanup(up.Close)
	return up, &calls
}

// htmlUpstream serves a 200 text/html interstitial — a dispatched exchange
// whose output is unusable (the round-1 MAJOR-1 ledger shape).
func htmlUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>proxy interstitial</body></html>"))
	}))
	t.Cleanup(up.Close)
	return up, &calls
}

// TestExhaustionLedgersHTMLFailedTargets pins 88839603 round-1 MAJOR-1: an
// upstream that answers 200 text/html WAS dispatched and failed — the
// all-HTML exhaustion 503 must name those targets in targets_failed with
// the html_response spelling, not silently omit them. Pre-fix the ledger
// declined the reason-less continue (behavioral RED).
func TestExhaustionLedgersHTMLFailedTargets(t *testing.T) {
	html1, calls1 := htmlUpstream(t)
	html2, calls2 := htmlUpstream(t)
	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: html1.URL, AuthStyle: "none"},
		{URL: html2.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected the exhaustion 503, got %d: %s", rec.Code, rec.Body.String())
	}
	if calls1.Load() < 1 || calls2.Load() < 1 {
		t.Fatalf("both HTML targets must be dispatched at least once, got %d+%d", calls1.Load(), calls2.Load())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"targets_failed"`) || !strings.Contains(body, `"target":"p1/test-model"`) || !strings.Contains(body, `"target":"p2/test-model"`) {
		t.Fatalf("dispatched-and-failed HTML targets must be named in targets_failed, got: %s", body)
	}
	if !strings.Contains(body, `"reason":"html_response"`) {
		t.Fatalf("the HTML failure entries must carry the html_response spelling, got: %s", body)
	}
}

// TestAttemptedFailoversHeaderSurvivesStreaming closes the round-1 NIT-1
// pin gap: a STREAMING response served after a failed attempt carries the
// attribution headers (CopyHeaders merges upstream headers, it does not
// wipe the gateway's). Coverage leg — passes since 252fc32 (disclosed).
func TestAttemptedFailoversHeaderSurvivesStreaming(t *testing.T) {
	failing, _ := statusCodeUpstream(t, http.StatusInternalServerError)
	served, servedCalls := sseUpstream(t)
	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: failing.URL, AuthStyle: "none"},
		{URL: served.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-agent","stream":true,"messages":[{"role":"user","content":"please tell me a fairly long story about dragons and castles and the many adventures of their keepers in the high mountains"}]}`))
	req.Header.Set("Authorization", "Bearer budget-key-token-1234567890")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the streaming success, got %d: %s", rec.Code, rec.Body.String())
	}
	if servedCalls.Load() != 1 {
		t.Fatalf("served target dispatch count = %d, want 1", servedCalls.Load())
	}
	if got := rec.Header().Get("X-Nenya-Attempted-Failovers"); got != "p1/test-model" {
		t.Fatalf("the streaming success must carry the attempted-failovers header, got %q", got)
	}
	if got := rec.Header().Get("X-Nenya-Failover-Reason"); got != "5xx" {
		t.Fatalf("the streaming success must carry the failover reason, got %q", got)
	}
}

// bodyCapture retains the last seen request body for wire assertions
// (sync/atomic has no typed string atom).
type bodyCapture struct {
	mu   sync.Mutex
	body string
}

func (b *bodyCapture) Store(s string) { b.mu.Lock(); b.body = s; b.mu.Unlock() }
func (b *bodyCapture) Load() string   { b.mu.Lock(); defer b.mu.Unlock(); return b.body }

// usageGatedSSEUpstream streams one content frame and, only when the
// dispatched body carried stream_options.include_usage, the terminal usage
// frame OpenAI-compatible upstreams emit solely on explicit request
// (agent-router #2935: without the opt-in every output token costs 0). The
// last request body is retained for wire assertions.
func usageGatedSSEUpstream(t *testing.T) (*httptest.Server, *atomic.Bool, *bodyCapture) {
	t.Helper()
	sawUsage, lastBody := &atomic.Bool{}, &bodyCapture{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody.Store(string(body))
		flusher, _ := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		flusher.Flush()
		if strings.Contains(lastBody.Load(), "\"include_usage\":true") {
			sawUsage.Store(true)
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2,\"total_tokens\":7}}\n\n")
			flusher.Flush()
		}
	}))
	t.Cleanup(up.Close)
	return up, sawUsage, lastBody
}

// seedStreamOptionsCatalog seeds the dynamic catalog with the capability
// signal for the given model id (cascade leg 1 — deterministic, no registry
// or model-ID dependence).
func seedStreamOptionsCatalog(gw *gateway.NenyaGateway, id, provider string, capable bool) {
	meta := &discovery.ModelMetadata{}
	meta.SupportsStreamOptions = capable
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: id, Provider: provider, Metadata: meta})
	gw.ModelCatalog = catalog
}

// streamingChatRequest is the streaming request shape for the usage pins
// (the client never sends stream_options — the gateway must inject it).
func streamingChatRequest() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"test-agent","stream":true,"messages":[{"role":"user","content":"please tell me a fairly long story about dragons and castles and the many adventures of their keepers in the high mountains"}]}`))
	req.Header.Set("Authorization", "Bearer budget-key-token-1234567890")
	return req
}

// TestStreamOptionsUsageInjectedForCapableTargets pins 8c5722d1 item 1: a
// streaming dispatch to a stream_options-capable target must inject
// include_usage at body-build (usage extraction no longer depends on client
// opt-in), and the upstream emits the usage frame only then. Behavioral RED
// pre-fix: the upstream never sees the field and the usage frame never comes.
func TestStreamOptionsUsageInjectedForCapableTargets(t *testing.T) {
	up, sawUsage, lastBody := usageGatedSSEUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: up.URL, AuthStyle: "none"}}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	seedStreamOptionsCatalog(gw, "test-model", "p1", true)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, streamingChatRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the streaming success, got %d: %s", rec.Code, rec.Body.String())
	}
	if !sawUsage.Load() {
		t.Fatalf("a capable streaming target must receive stream_options.include_usage=true; upstream saw: %s", lastBody.Load())
	}
}

// TestStreamOptionsStayStrippedForIncapableTargets is the control: a target
// without the capability keeps the pre-existing strip (item 1 must not widen
// the wire for models that never opted in). Coverage — passes pre-fix
// (disclosed).
func TestStreamOptionsStayStrippedForIncapableTargets(t *testing.T) {
	up, _, lastBody := usageGatedSSEUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: up.URL, AuthStyle: "none"}}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	seedStreamOptionsCatalog(gw, "test-model", "p1", false)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, streamingChatRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the streaming success, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(lastBody.Load(), "stream_options") {
		t.Fatalf("an incapable target must keep stream_options stripped; upstream saw: %s", lastBody.Load())
	}
}

// TestIdempotencyBindingCoversInjectedUsage pins the NENYA-165 invariant the
// injection relies on: idempotencyKeyForBody digests the DISPATCHED bytes,
// so a transform-injected field sits inside the bound body automatically —
// identical re-dispatches reuse the key, a changed body re-keys. Invariant
// pin — passes pre-fix (disclosed coverage).
func TestIdempotencyBindingCoversInjectedUsage(t *testing.T) {
	h := http.Header{}
	h.Set("Idempotency-Key", "client-key-123456")
	body := []byte(`{"model":"test-model","stream":true,"stream_options":{"include_usage":true},"messages":[]}`)
	key1, ok1 := idempotencyKeyForBody(h, body)
	key2, ok2 := idempotencyKeyForBody(h, body)
	if !ok1 || !ok2 || key1 == "" || key1 != key2 {
		t.Fatalf("identical dispatched bodies must bind one key: %q/%v vs %q/%v", key1, ok1, key2, ok2)
	}
}

// TestResponsesFormatTargetSkipsUsageInjection pins round-1 MINOR-2: the
// injection gate must exclude the openai-responses wire format — the
// Responses API carries usage natively in response.completed, and the
// conversion DROP-REPORTS injected stream_options as chat-only noise
// (nenya_unsendable_content_total + a per-request Warn) on every streaming
// dispatch to such a target. Behavioral RED pre-fix: the gateway reported
// its own injected field as unsendable.
func TestResponsesFormatTargetSkipsUsageInjection(t *testing.T) {
	up, _, _ := usageGatedSSEUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: up.URL, AuthStyle: "none"}}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	meta := &discovery.ModelMetadata{}
	meta.SupportsStreamOptions = true
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: "test-model", Provider: "p1", Format: "openai-responses", Metadata: meta})
	gw.ModelCatalog = catalog
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, streamingChatRequest())
	// The dispatch itself may fail on the synthetic upstream — the drop is
	// recorded at transform time, before any bytes flow. Assert on SAMPLE
	// lines only: the series' HELP/TYPE lines are serialized unconditionally.
	var prom bytes.Buffer
	gw.Metrics.WritePrometheus(&prom)
	for _, line := range strings.Split(prom.String(), "\n") {
		if strings.HasPrefix(line, "nenya_unsendable_content_total{") {
			t.Fatalf("the gateway must not DropReport its own injection on a responses-format dispatch; sample: %s", line)
		}
	}
}

// TestAttemptedFailoversHeaderRecordsFailoverChain pins 88839603's response
// metadata: a buffered response served after a failed attempt carries
// X-Nenya-Attempted-Failovers (the dispatched-and-failed targets, in sweep
// order, comma-joined provider/model) and X-Nenya-Failover-Reason (the last
// pre-serve failure reason); a first-attempt success carries neither.
// Pre-fix both headers are absent (behavioral RED).
func TestAttemptedFailoversHeaderRecordsFailoverChain(t *testing.T) {
	failing, failingCalls := statusCodeUpstream(t, http.StatusInternalServerError)
	served, servedCalls := okUpstream(t)

	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: failing.URL, AuthStyle: "none"},
		{URL: served.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusOK {
		t.Fatalf("expected the second target to serve, got %d: %s", rec.Code, rec.Body.String())
	}
	if failingCalls.Load() == 0 || servedCalls.Load() != 1 {
		t.Fatalf("failover did not run as expected: failing=%d served=%d", failingCalls.Load(), servedCalls.Load())
	}
	if got := rec.Header().Get("X-Nenya-Attempted-Failovers"); got != "p1/test-model" {
		t.Fatalf("the attempted-failovers header must name the failed target, got %q", got)
	}
	if got := rec.Header().Get("X-Nenya-Failover-Reason"); got != "5xx" {
		t.Fatalf("the failover-reason header must carry the last pre-serve failure reason, got %q", got)
	}

	solo, soloCalls := okUpstream(t)
	p2, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: solo.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	rec2 := httptest.NewRecorder()
	p2.ServeHTTP(rec2, budgetRequest())
	if rec2.Code != http.StatusOK {
		t.Fatalf("solo control must serve, got %d", rec2.Code)
	}
	if got := rec2.Header().Get("X-Nenya-Attempted-Failovers"); got != "" {
		t.Fatalf("a first-attempt success must carry no attempted-failovers header, got %q", got)
	}
	if got := rec2.Header().Get("X-Nenya-Failover-Reason"); got != "" {
		t.Fatalf("a first-attempt success must carry no failover-reason header, got %q", got)
	}
	if soloCalls.Load() != 1 {
		t.Fatalf("solo control dispatch count = %d, want 1", soloCalls.Load())
	}
}

// TestExhaustionErrorNamesFailedAndSkippedTargets pins 88839603's
// structured-exhaustion contract: the 503 names targets that FAILED
// (dispatched, with their reason) distinctly from targets SKIPPED before
// any dispatch (guard skips, with their skip reason). Pre-fix the body
// carries neither array (behavioral RED).
func TestExhaustionErrorNamesFailedAndSkippedTargets(t *testing.T) {
	// (a) every target fails: both land in targets_failed with their reason.
	failing1, _ := statusCodeUpstream(t, http.StatusInternalServerError)
	failing2, _ := statusCodeUpstream(t, http.StatusInternalServerError)
	p, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: failing1.URL, AuthStyle: "none"},
		{URL: failing2.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected the exhaustion 503, got %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"targets_failed"`) || !strings.Contains(body, `"target":"p1/test-model"`) || !strings.Contains(body, `"target":"p2/test-model"`) {
		t.Fatalf("the exhaustion error must name both failed targets, got: %s", body)
	}
	if !strings.Contains(body, `"reason":"5xx"`) {
		t.Fatalf("failed entries must carry their reason, got: %s", body)
	}
	if strings.Contains(body, `"targets_skipped"`) {
		t.Fatalf("a no-skip sweep must not carry a skipped array, got: %s", body)
	}

	// (b) a guard-skipped first target is named in targets_skipped with its
	// skip reason; the dispatched-and-failed second lands in targets_failed.
	neverDispatched, neverCalls := okUpstream(t)
	failing3, _ := statusCodeUpstream(t, http.StatusInternalServerError)
	p2, _ := budgetChainProxy(t, []config.ProviderConfig{
		{URL: neverDispatched.URL, AuthStyle: "none", TokenBudgetDaily: 1},
		{URL: failing3.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 100, BudgetTier: "fill"}, 600, 10_000_000)
	rec2 := httptest.NewRecorder()
	p2.ServeHTTP(rec2, budgetRequest())
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected the exhaustion 503, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if neverCalls.Load() != 0 {
		t.Fatalf("the budget-exhausted target must not be dispatched (%d calls)", neverCalls.Load())
	}
	body2 := rec2.Body.String()
	if !strings.Contains(body2, `"targets_skipped"`) || !strings.Contains(body2, `"target":"p1/test-model"`) || !strings.Contains(body2, `"reason":"provider_budget"`) {
		t.Fatalf("the exhaustion error must name the skipped target with its reason, got: %s", body2)
	}
	if !strings.Contains(body2, `"target":"p2/test-model"`) || !strings.Contains(body2, `"reason":"5xx"`) {
		t.Fatalf("the dispatched failure must land in targets_failed with its reason, got: %s", body2)
	}
}

// TestKeyBudgetDenialSparesProviderState pins 88839603's never-charge
// contract for caller-side quota: a key-budget denial is decided before any
// dispatch, so no provider cooldown/breaker state may move. Coverage
// completion — the request-terminal shape cannot charge today; this pin
// holds the line against regression.
func TestKeyBudgetDenialSparesProviderState(t *testing.T) {
	up, calls := okUpstream(t)
	p, gw := budgetChainProxy(t, []config.ProviderConfig{
		{URL: up.URL, AuthStyle: "none"},
	}, config.ApiKey{TokenBudgetDaily: 1, BudgetTier: "fill"}, 600, 10_000_000)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, budgetRequest())
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected the key-budget denial 429, got %d: %s", rec.Code, rec.Body.String())
	}
	if calls.Load() != 0 {
		t.Fatalf("a key-budget denial must not dispatch, got %d dispatches", calls.Load())
	}
	detail := gw.AgentState.CBDetailedSnapshot()
	for key := range detail {
		if getFailureCountFromSnapshot(detail, key) != 0 {
			t.Fatalf("provider breaker state moved on a key-budget denial: %s", key)
		}
	}
}
