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
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/testutil"
)

// NENYA-407 review round 1: the charge routing of the injected error-terminal
// branch. 2f1c80a3 refined it: EVERY gateway-synthesized terminal routes
// through the NENYA-27 contract — a seen frame's observer charge is
// respected inside (exactly one charge, NENYA-153), and a refused frame
// stays spared (NENYA-191) while the cut's own charge applies (the exchange
// ended provider-failed; the pre-refinement contract skipped the cooldown
// and recorded a served-path success for the failed exchange).

const errorTerminalCoolKey = "test-agent:test-provider-0:test-model"

// newErrorTerminalProxy builds a single-target gateway with a breaker that
// opens at threshold, so a pin can discriminate charge counts: N charged
// failures with threshold N+1 keep the circuit closed, N+1 open it.
func newErrorTerminalProxy(t *testing.T, upstreamURL string, threshold int) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: upstreamURL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:         "fallback",
			FailureThreshold: threshold,
			Models:           []config.AgentModel{{Provider: "test-provider-0", Model: "test-model"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "client-token-1234567890abcdef",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "key-a-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

func errorTerminalChatRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

// sseUpstream is a fixed SSE body served on every dispatch.
func fixedSSEUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, body)
	}))
}

// TestUpstreamErrorTerminalChargesBreakerOnce pins the single-charge
// contract (review round 1, H1): the observer charges the upstream error at
// frame time and the terminal outcome must not charge it again. One
// error-terminal stream against a threshold-2 breaker must leave the circuit
// CLOSED — the pre-fix double charge (+2 consecutive failures) opened it.
func TestUpstreamErrorTerminalChargesBreakerOnce(t *testing.T) {
	up := fixedSSEUpstream(t, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"+
		"data: {\"error\":{\"message\":\"upstream overloaded\"}}\n\n")
	defer up.Close()

	p := newErrorTerminalProxy(t, up.URL, 2)
	rec := errorTerminalChatRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	// Bind the shape: the structured terminal the feature adds was delivered.
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"error_kind":"provider_error"`)) {
		t.Fatalf("the structured terminal must be delivered:\n%s", rec.Body.String())
	}
	gw := p.Gateway()
	if !gw.AgentState.CB.Allow(errorTerminalCoolKey) {
		t.Fatalf("one upstream-error stream must charge the breaker exactly once (threshold 2 keeps the circuit closed)")
	}
}

// TestPolicyRefusalFrameSparedSynthesizedCutCharges pins the NENYA-191
// carve-out boundary as adjudicated by 2f1c80a3: a policy-worded rejection
// frame is the model declining content — the observer spares it, and it
// contributes NO charge of its own (the exactly-one assertion below fails
// on a double charge). But the stream ends without [DONE] and without a
// finish_reason, so the reader synthesizes the structured provider_error
// terminal and the exchange IS provider-failed: the synthesized cut takes
// the NENYA-27 charge (the pre-2f1c80a3 contract skipped the cooldown AND
// recorded a served-path success for the failed exchange — the 74407b84
// family). Threshold 2 with exactly-one-failure discrimination: a charge
// count is only observable on a circuit that did NOT transition (setState
// zeroes the counters at the open transition), so the count pin runs
// closed; a double charge (refusal + cut) reads 2 and fails, zero charges
// (the pre-fix contract) reads 0 and fails. Sparing semantics are
// unchanged: a cleanly terminated refusal (finish_reason/[DONE]) never
// reaches this branch.
func TestPolicyRefusalFrameSparedSynthesizedCutCharges(t *testing.T) {
	up := fixedSSEUpstream(t, "data: {\"error\":{\"message\":\"This request was rejected by our content policy.\"}}\n\n")
	defer up.Close()

	p := newErrorTerminalProxy(t, up.URL, 2)
	rec := errorTerminalChatRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"error_kind":"provider_error"`)) {
		t.Fatalf("the structured terminal must be delivered:\n%s", rec.Body.String())
	}
	gw := p.Gateway()
	detail := gw.AgentState.CBDetailedSnapshot()
	if got := getFailureCountFromSnapshot(detail, errorTerminalCoolKey); got != 1 {
		t.Fatalf("exactly one charge (the cut) — the refusal frame itself must stay spared (NENYA-191) and the pre-fix contract charged nothing, got %d", got)
	}
	if !gw.AgentState.CB.Allow(errorTerminalCoolKey) {
		t.Fatal("one cut charge against threshold 2 keeps the circuit closed")
	}
}

// TestErrorThenDoneStreamNotCached pins the cache gate (review round 1, M5):
// a stream that carried an upstream error frame and then ended through its
// own [DONE] is a FAILED stream — caching it as a clean completion would
// replay the error on every identical request. The reader's error-terminal
// state, not the last captured line, decides.
func TestErrorThenDoneStreamNotCached(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"+
				"data: {\"error\":{\"message\":\"upstream overloaded\"}}\n\n"+
				"data: [DONE]\n\n")
			return
		}
		writeCleanChatStream(w)
	}))
	defer up.Close()

	p := newCachedStreamProxy(t, up.URL)
	rec1 := runRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec1, http.StatusOK)
	if gw := p.Gateway(); gw.ResponseCache.Len() != 0 {
		t.Errorf("an error-terminal stream must not be cached, cache len = %d", gw.ResponseCache.Len())
	}
	rec2 := runRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec2, http.StatusOK)
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 upstream calls (error+[DONE] must not poison the cache), got %d", got)
	}
}
