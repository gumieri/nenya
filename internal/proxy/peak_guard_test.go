package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

// peakWindowAroundNow returns an always-current window [now-1h, now+2h):
// the minute resolution is wide enough for the guard's own time.Now() to
// stay strictly inside for the duration of a test, including across
// midnight (a crossing formats as a wrap window, which Contains supports).
func peakWindowAroundNow() []config.PeakWindow {
	now := time.Now().UTC()
	return []config.PeakWindow{{
		Start: now.Add(-time.Hour).Format("15:04"),
		End:   now.Add(2 * time.Hour).Format("15:04"),
	}}
}

// peakGuardGateway builds a gateway for direct checkPreDispatchGuards
// calls: disabled rate limiter, no max-cost, no agent budget, live breaker.
func peakGuardGateway(t *testing.T, policy string, windows []config.PeakWindow) *gateway.NenyaGateway {
	t.Helper()
	return &gateway.NenyaGateway{
		Logger:      testLog(t),
		Providers:   map[string]*config.Provider{"p": {PeakRouting: policy, PeakWindows: windows}},
		RateLimiter: infra.NewRateLimiter(0, 0),
		Config:      config.Config{Governance: config.GovernanceConfig{}},
		AgentState:  routing.NewAgentStateWithConfig(testLog(t), nil, nil, nil),
	}
}

// TestPeakDispatchSkip_PolicyMatrix pins the guard predicate (RED-first):
// ONLY peak_routing="off" at an in-window instant blocks a dispatch —
// "deprioritize" stays ordering-only (Phase 002), BYOK targets stand down
// (money-guard convention), and a policy without windows never blocks.
func TestPeakDispatchSkip_PolicyMatrix(t *testing.T) {
	now := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC) // Thursday, inside 06:00-10:00
	full := []config.PeakWindow{{Start: "06:00", End: "10:00", WeekdaysOnly: true}}
	target := func(byok bool) routing.UpstreamTarget {
		return routing.UpstreamTarget{Provider: "p", Model: "m", BYOK: byok, CoolKey: "a:p:m"}
	}

	t.Run("off mode in-window target is skipped, not upstream-reached", func(t *testing.T) {
		action := peakDispatchSkip(peakGuardGateway(t, "off", full), testLog(t), target(false), now)
		if action == nil || action.Kind != actionContinue || action.SkipReason != "peak_window" {
			t.Fatalf("off + in-window must yield a peak_window skip, got %+v", action)
		}
		if action.Retryable {
			// handleActionResult folds a truthy Retryable into
			// upstreamReached — a guard skip must never claim one.
			t.Fatalf("a guard skip must carry Retryable=false, got %+v", action)
		}
	})
	t.Run("off mode outside the window dispatches", func(t *testing.T) {
		if action := peakDispatchSkip(peakGuardGateway(t, "off", full), testLog(t), target(false), now.Add(5*time.Hour)); action != nil {
			t.Fatalf("off-peak target must dispatch, got %+v", action)
		}
	})
	t.Run("deprioritize mode never dispatch-blocks", func(t *testing.T) {
		if action := peakDispatchSkip(peakGuardGateway(t, "deprioritize", full), testLog(t), target(false), now); action != nil {
			t.Fatalf("deprioritize is ordering-only, got %+v", action)
		}
	})
	t.Run("BYOK targets stand down", func(t *testing.T) {
		if action := peakDispatchSkip(peakGuardGateway(t, "off", full), testLog(t), target(true), now); action != nil {
			t.Fatalf("BYOK must stand down, got %+v", action)
		}
	})
	t.Run("a policy without windows never blocks", func(t *testing.T) {
		if action := peakDispatchSkip(peakGuardGateway(t, "off", nil), testLog(t), target(false), now); action != nil {
			t.Fatalf("no windows means never peak, got %+v", action)
		}
	})
	t.Run("unknown providers dispatch", func(t *testing.T) {
		if action := peakDispatchSkip(peakGuardGateway(t, "off", full), testLog(t), routing.UpstreamTarget{Provider: "missing"}, now); action != nil {
			t.Fatalf("unknown provider must dispatch, got %+v", action)
		}
	})
}

// TestCheckPreDispatchGuards_PeakWindowSkip pins the guard wiring through
// the REAL pre-dispatch chain (clock-anchored window): the skip must be
// visible at the same entry point every other dispatch guard uses.
func TestCheckPreDispatchGuards_PeakWindowSkip(t *testing.T) {
	gw := peakGuardGateway(t, "off", peakWindowAroundNow())
	action := (&Proxy{}).checkPreDispatchGuards(gw, testLog(t), routing.UpstreamTarget{Provider: "p", Model: "m"}, 100, "agent-a", nil)
	if action == nil || action.SkipReason != "peak_window" {
		t.Fatalf("the off-mode in-window target must be skipped as peak_window, got %+v", action)
	}
}

// TestPeakSkipPrecedesBreakerGate pins the guard ORDER: an off-mode
// in-window target is skipped as peak_window even with its breaker OPEN —
// the peak guard must decide before breakerGate so CB.Allow never consumes
// a half-open probe slot for a target the policy would refuse anyway.
func TestPeakSkipPrecedesBreakerGate(t *testing.T) {
	gw := peakGuardGateway(t, "off", peakWindowAroundNow())
	key := "agent-a:p:m"
	target := routing.UpstreamTarget{Provider: "p", Model: "m", CoolKey: key}
	for i := 0; i < 20 && gw.AgentState.CB.State(key) != resilience.StateOpen; i++ {
		gw.AgentState.CB.RecordFailure(key, time.Hour)
	}
	if gw.AgentState.CB.State(key) != resilience.StateOpen {
		t.Fatal("setup: the breaker must be open")
	}
	action := (&Proxy{}).checkPreDispatchGuards(gw, testLog(t), target, 100, "agent-a", nil)
	if action == nil || action.SkipReason != "peak_window" {
		t.Fatalf("the peak guard must run before the breaker gate (reason peak_window, not breaker_open), got %+v", action)
	}
}

// markPeakOff flips an existing bootstrap provider to peak_routing=off
// with an always-current window.
func markPeakOff(t *testing.T, p *Proxy, name string) {
	t.Helper()
	prov := p.Gateway().Providers[name]
	if prov == nil {
		t.Fatalf("provider %q missing", name)
	}
	prov.PeakRouting = config.PeakRoutingOff
	prov.PeakWindows = peakWindowAroundNow()
}

func countingUpstream(calls *atomic.Int32, status int, body string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
}

const servedBody = `{"choices":[{"message":{"role":"assistant","content":"served"},"finish_reason":"stop"}]}`

// TestPeakOffTargetSkippedForNormalUpstream pins the sweep behavior
// end-to-end: an off-mode in-window head target is never called — the
// normal fallback serves the whole request.
func TestPeakOffTargetSkippedForNormalUpstream(t *testing.T) {
	var peakCalls, normalCalls atomic.Int32
	peakUp := countingUpstream(&peakCalls, http.StatusOK, servedBody)
	defer peakUp.Close()
	normalUp := countingUpstream(&normalCalls, http.StatusOK, servedBody)
	defer normalUp.Close()

	p := newBootstrapProxy(t, []string{peakUp.URL, normalUp.URL}, 0)
	markPeakOff(t, p, "test-provider-0")
	rec := runRequest(t, p)

	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	if !strings.Contains(rec.Body.String(), "served") {
		t.Fatalf("expected the normal target's answer, got: %s", rec.Body.String())
	}
	if peakCalls.Load() != 0 {
		t.Fatalf("the off-mode peak target must never be called, got %d", peakCalls.Load())
	}
	if normalCalls.Load() != 1 {
		t.Fatalf("expected the normal target to serve, got %d", normalCalls.Load())
	}
}

// TestPeakOffOnlyTargetExhaustsWithRetryAfter pins the exhaustion
// response (RED-first): when EVERY target was skipped for its peak
// window, the client gets a structured 503 quota_exhausted with
// Retry-After pointing at the window end — and zero upstream calls.
func TestPeakOffOnlyTargetExhaustsWithRetryAfter(t *testing.T) {
	var upstreamCalls atomic.Int32
	up := countingUpstream(&upstreamCalls, http.StatusOK, servedBody)
	defer up.Close()

	p := newBootstrapProxy(t, []string{up.URL}, 0)
	markPeakOff(t, p, "test-provider-0")
	rec := runRequest(t, p)

	testutil.AssertResponseStatusCode(t, rec, http.StatusServiceUnavailable)
	if upstreamCalls.Load() != 0 {
		t.Fatalf("zero upstream calls expected, got %d", upstreamCalls.Load())
	}
	secs, err := strconv.Atoi(rec.Header().Get("Retry-After"))
	if err != nil || secs <= 0 || secs > 3*3600 {
		t.Fatalf("Retry-After = %q, want seconds within the test window", rec.Header().Get("Retry-After"))
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body must be structured JSON: %v (%s)", err, rec.Body.String())
	}
	if body["error_kind"] != "quota_exhausted" {
		t.Fatalf("error_kind = %v, want quota_exhausted", body["error_kind"])
	}
	inner, _ := body["error"].(map[string]any)
	if inner == nil {
		t.Fatalf("missing error body: %v", body)
	}
	if ra, _ := inner["retry_after_seconds"].(float64); ra != float64(secs) {
		t.Fatalf("body retry_after_seconds = %v, header %d", inner["retry_after_seconds"], secs)
	}
	if _, err := time.Parse(time.RFC3339, inner["recover_at"].(string)); err != nil {
		t.Fatalf("recover_at must be RFC3339, got %v: %v", inner["recover_at"], err)
	}
}

// TestPeakOffOnlyTargetExhausts503Stream pins the SSE variant: a streaming
// request that exhausts on peak skips gets the stream-error frame with the
// same status, error_kind and Retry-After header.
func TestPeakOffOnlyTargetExhausts503Stream(t *testing.T) {
	var upstreamCalls atomic.Int32
	up := countingUpstream(&upstreamCalls, http.StatusOK, servedBody)
	defer up.Close()

	p := newBootstrapProxy(t, []string{up.URL}, 0)
	markPeakOff(t, p, "test-provider-0")
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	req := testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	testutil.AssertResponseStatusCode(t, rec, http.StatusServiceUnavailable)
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatal("streaming exhaustion must carry the Retry-After header")
	}
	if !strings.Contains(rec.Body.String(), "quota_exhausted") {
		t.Fatalf("stream error frame must carry error_kind=quota_exhausted, got: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("stream error must terminate the SSE stream, got: %s", rec.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("zero upstream calls expected, got %d", upstreamCalls.Load())
	}
}

// TestMixedSweepPeakSkipKeepsGenericExhaustion pins the mask-prevention
// rule: a sweep that REALLY reached an upstream (which failed) plus a peak
// skip must surface the generic exhaustion — the window response is only
// for sweeps that never touched an upstream, so a real provider fault is
// never misattributed to the clock.
func TestMixedSweepPeakSkipKeepsGenericExhaustion(t *testing.T) {
	var failCalls, offCalls atomic.Int32
	failUp := countingUpstream(&failCalls, http.StatusInternalServerError, `{"error":{"message":"boom"}}`)
	defer failUp.Close()
	offUp := countingUpstream(&offCalls, http.StatusOK, servedBody)
	defer offUp.Close()

	p := newBootstrapProxy(t, []string{failUp.URL, offUp.URL}, 0)
	markPeakOff(t, p, "test-provider-1")
	rec := runRequest(t, p)

	testutil.AssertResponseStatusCode(t, rec, http.StatusServiceUnavailable)
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body must be structured JSON: %v (%s)", err, rec.Body.String())
	}
	inner, _ := body["error"].(map[string]any)
	if inner == nil || inner["error_kind"] != "provider_error" {
		t.Fatalf("a real failure plus a peak skip must keep the generic exhaustion, got %v", body)
	}
	if ra := rec.Header().Get("Retry-After"); ra != "" {
		t.Fatalf("generic exhaustion must not invent a Retry-After, got %q", ra)
	}
	if offCalls.Load() != 0 {
		t.Fatalf("the off-mode target must never be called, got %d", offCalls.Load())
	}
	if failCalls.Load() < 1 {
		t.Fatalf("the failing target must have been attempted, got %d", failCalls.Load())
	}
}

// TestCostModelStats_PeakRoutingEntries pins the /statsz cost_model
// surfacing: every provider entry in peak_windows carries peak_routing
// and now_peak (both output forms render this snapshot), and providers
// that set a policy WITHOUT windows are listed too.
func TestCostModelStats_PeakRoutingEntries(t *testing.T) {
	gw := &gateway.NenyaGateway{Providers: map[string]*config.Provider{
		"win":         {PeakRouting: "off", PeakWindows: peakWindowAroundNow()},
		"policy-only": {PeakRouting: "deprioritize"},
		"plain":       {},
	}}
	out := costModelStats(gw)
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("snapshot must marshal: %v", err)
	}
	var round map[string]any
	if err := json.Unmarshal(raw, &round); err != nil {
		t.Fatalf("snapshot must round-trip: %v", err)
	}
	pw, _ := round["peak_windows"].(map[string]any)

	entry, ok := pw["win"].(map[string]any)
	if !ok {
		t.Fatalf("the windowed provider entry must be an object with peak-routing fields, got %+v", pw["win"])
	}
	if entry["peak_routing"] != "off" {
		t.Fatalf("peak_routing = %v, want off", entry["peak_routing"])
	}
	if entry["now_peak"] != true {
		t.Fatalf("now_peak = %v, want true (window contains now)", entry["now_peak"])
	}
	if ws, okW := entry["windows"].([]any); !okW || len(ws) != 1 {
		t.Fatalf("windows = %v, want the single configured window", entry["windows"])
	}

	po, ok := pw["policy-only"].(map[string]any)
	if !ok {
		t.Fatalf("a provider with peak_routing but no windows must still be listed, got %+v", pw["policy-only"])
	}
	if po["peak_routing"] != "deprioritize" || po["now_peak"] != false {
		t.Fatalf("policy-only entry = %+v, want deprioritize/false", po)
	}

	if _, listed := pw["plain"]; listed {
		t.Fatal("providers without a policy and without windows stay unlisted")
	}
}
