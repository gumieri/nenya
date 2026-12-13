package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mcpproxy "github.com/nenya/internal/proxy/mcp"

	"github.com/nenya/config"
	"github.com/nenya/internal/auth"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

// NENYA-153 — a call slower than the agent's threshold counts as a
// circuit-breaker failure while the client is still served, so a provider that
// answers but takes minutes stops pooling traffic on a degraded target.

// newSlowCallProxy wires an agent whose slow-call threshold is
// `thresholdSeconds`, pointing at upstreamURL. The gateway's breaker uses the
// package default consecutive-failure threshold (see newBreakerGateway for the
// threshold-1 breaker used to assert the open transition).
func newSlowCallProxy(t *testing.T, upstreamURL string, thresholdSeconds int) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(60)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.SlowCallThresholdSeconds = config.PtrTo(thresholdSeconds)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider": {
			URL:       upstreamURL + "/v1/chat/completions",
			AuthStyle: "none",
		},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:                 "fallback",
			SlowCallThresholdSeconds: config.PtrTo(thresholdSeconds),
			Models: []config.AgentModel{
				{Provider: "test-provider", Model: "test-model"},
			},
		},
	}
	gw := gateway.New(context.Background(), *cfg, &config.SecretsConfig{ClientToken: "test-token"}, slog.Default())
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

func TestSlowCallSignal(t *testing.T) {
	if newSlowCallSignal(0) != nil {
		t.Error("a disabled threshold must not allocate a signal")
	}
	if newSlowCallSignal(-time.Second) != nil {
		t.Error("a negative threshold must not allocate a signal")
	}

	var nilSignal *slowCallSignal
	nilSignal.observe(time.Hour)
	if nilSignal.slow() {
		t.Error("a nil signal must never report slow")
	}

	s := newSlowCallSignal(2 * time.Second)
	if s.slow() {
		t.Error("an unobserved signal must not report slow")
	}
	s.observe(3 * time.Second)
	if !s.slow() {
		t.Error("an over-threshold first output must report slow")
	}
	// Only the first observation counts: a continuation re-dispatch must not
	// overwrite the logical request's first token.
	s.observe(100 * time.Millisecond)
	if !s.slow() || s.elapsed != 3*time.Second {
		t.Fatalf("a later observation overwrote the first: elapsed=%v slow=%v", s.elapsed, s.slow())
	}

	fast := newSlowCallSignal(2 * time.Second)
	fast.observe(2 * time.Second)
	if fast.slow() {
		t.Error("a call exactly at the threshold is not slow (strictly greater)")
	}
}

// TestSlowCallTripsBreakerWithoutFailingTheClient pins the core contract: a
// stream whose first token exceeds the threshold opens the breaker while the
// client still receives the full answer.
func TestSlowCallTripsBreakerWithoutFailingTheClient(t *testing.T) {
	const firstTokenDelay = 1100 * time.Millisecond
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(firstTokenDelay)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 1)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))

	// The client is served in full: the slow call is not an error.
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello") {
		t.Fatalf("client did not receive the answer: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "gateway_error") {
		t.Fatalf("a slow call must not surface as an error: %s", rec.Body.String())
	}

	// The breaker saw a failure. The gateway's breaker uses the package default
	// consecutive-failure threshold, so assert the charged failure rather than
	// the open state (TestSlowCallTripsBreakerOpenState covers the transition).
	gw := p.Gateway()
	if got := getFailureCountFromSnapshot(gw.AgentState.CBDetailedSnapshot(), "test-agent:test-provider:test-model"); got != 1 {
		t.Fatalf("breaker consecutive failures = %d, want 1", got)
	}

	var metrics strings.Builder
	gw.Metrics.WritePrometheus(&metrics)
	if !strings.Contains(metrics.String(), `nenya_slow_calls_total{agent="test-agent", model="test-model", provider="test-provider"} 1`) {
		t.Fatalf("slow-call metric missing: %s", metrics.String())
	}
}

// newBreakerGateway builds a minimal gateway whose breaker opens on a single
// failure, so the slow-call rules can be asserted without five slow calls (the
// gateway's own breaker uses the package default threshold).
func newBreakerGateway(t *testing.T, thresholdSeconds int, cooldown time.Duration) (*gateway.NenyaGateway, routing.UpstreamTarget) {
	t.Helper()
	cfg := *testutil.MinimalConfig()
	cfg.Governance.SlowCallThresholdSeconds = config.PtrTo(thresholdSeconds)
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {SlowCallThresholdSeconds: config.PtrTo(thresholdSeconds)},
	}
	gw := &gateway.NenyaGateway{
		Config: cfg,
		AgentState: &routing.AgentState{
			Counters: make(map[string]uint64),
			CB:       resilience.NewCircuitBreaker(1, 1, 1, cooldown, nil),
		},
		Logger: slog.Default(),
	}
	return gw, routing.UpstreamTarget{
		CoolKey: "test-agent:test-provider:test-model", Model: "test-model", Provider: "test-provider",
	}
}

// TestSlowCallTripsBreakerOpenState pins the transition the issue names: a
// sustained slow target opens the breaker.
func TestSlowCallTripsBreakerOpenState(t *testing.T) {
	gw, target := newBreakerGateway(t, 2, time.Minute)

	// A call at the threshold is not slow, so the breaker stays closed.
	if recordSlowCall(gw, target, "test-agent", 2*time.Second, time.Minute) {
		t.Fatal("a call at the threshold must not be charged")
	}
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got == "open" {
		t.Fatalf("a fast call opened the breaker: %v", got)
	}

	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, time.Minute) {
		t.Fatal("an over-threshold call was not charged to the breaker")
	}
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "open" {
		t.Fatalf("circuit state = %q, want open", got)
	}
}

// TestFastCallDoesNotTripBreaker is the negative control: a prompt first token
// leaves the breaker closed and records no slow call.
func TestFastCallDoesNotTripBreaker(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 5)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	gw := p.Gateway()
	if states := gw.AgentState.CBSnapshot(); states["test-agent:test-provider:test-model"] == "open" {
		t.Fatalf("a fast call opened the breaker: %v", states)
	}
	var metrics strings.Builder
	gw.Metrics.WritePrometheus(&metrics)
	// The counter's HELP/TYPE lines are always emitted; only a sample line means
	// a slow call was actually counted.
	if strings.Contains(metrics.String(), `nenya_slow_calls_total{model=`) {
		t.Fatalf("a fast call recorded a slow call: %s", metrics.String())
	}
}

// TestDisabledThresholdNeverCountsSlowCalls pins the off switch.
func TestDisabledThresholdNeverCountsSlowCalls(t *testing.T) {
	// The upstream is genuinely slow: only the disabled threshold can explain
	// the absence of a charge.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(1100 * time.Millisecond)
		_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 0)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	gw := p.Gateway()
	if got := getFailureCountFromSnapshot(gw.AgentState.CBDetailedSnapshot(), "test-agent:test-provider:test-model"); got != 0 {
		t.Fatalf("a disabled threshold charged %d failures, want 0", got)
	}
	var metrics strings.Builder
	gw.Metrics.WritePrometheus(&metrics)
	if strings.Contains(metrics.String(), `nenya_slow_calls_total{model=`) {
		t.Fatalf("a disabled threshold recorded a slow call: %s", metrics.String())
	}
}

// TestSlowCallDoesNotCloseHalfOpenCircuit pins the half-open rule: a slow probe
// counts as a failure, so the circuit re-opens instead of closing on it.
func TestSlowCallDoesNotCloseHalfOpenCircuit(t *testing.T) {
	// Long enough that the circuit cannot expire between the charge and the
	// snapshot (CBSnapshot reports an expired Open circuit as half_open).
	const cooldown = 2 * time.Second
	gw, target := newBreakerGateway(t, 2, cooldown)

	// Open the circuit with a slow call, then let the cooldown lapse so the next
	// Allow takes the half-open probe slot.
	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, cooldown) {
		t.Fatal("recordSlowCall did not count an over-threshold call")
	}
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "open" {
		t.Fatalf("circuit state = %q, want open", got)
	}
	time.Sleep(cooldown + 50*time.Millisecond)
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("expected the half-open probe to be allowed after the cooldown lapsed")
	}

	// The probe is slow: it must re-open, never close.
	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, cooldown) {
		t.Fatal("a slow half-open probe was not charged")
	}
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "open" {
		t.Fatalf("a slow half-open probe left the circuit %q, want open", got)
	}
}

// TestSlowCallIgnoresUnmeasuredAndUnknownTargets pins the no-op cases.
func TestSlowCallIgnoresUnmeasuredAndUnknownTargets(t *testing.T) {
	p := newSlowCallProxy(t, "http://127.0.0.1:1", 1)
	gw := p.Gateway()
	target := routing.UpstreamTarget{CoolKey: "test-agent:test-provider:test-model", Model: "test-model", Provider: "test-provider"}

	if recordSlowCall(gw, target, "test-agent", 0, time.Minute) {
		t.Error("an unmeasured (zero) elapsed time must not count")
	}
	if recordSlowCall(gw, target, "test-agent", time.Second, time.Minute) {
		t.Error("a call exactly at the threshold must not count")
	}
	noKey := routing.UpstreamTarget{Model: "m", Provider: "p"}
	if recordSlowCall(gw, noKey, "test-agent", time.Hour, time.Minute) {
		t.Error("a target without a breaker key must not count")
	}
	if recordSlowCall(nil, target, "test-agent", time.Hour, time.Minute) {
		t.Error("a nil gateway must not count")
	}
	if states := gw.AgentState.CBSnapshot(); states[target.CoolKey] == "open" {
		t.Fatalf("a no-op opened the breaker: %v", states)
	}
}

// TestBufferedSlowCallChargesFailureAndServesClient pins the buffered path: the
// whole call (dispatch to body read) is the clock, the client still gets the
// answer, and the breaker is charged.
func TestBufferedSlowCallChargesFailureAndServesClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		time.Sleep(1100 * time.Millisecond)
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 1)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hi") {
		t.Fatalf("client did not receive the answer: %s", rec.Body.String())
	}
	gw := p.Gateway()
	if got := getFailureCountFromSnapshot(gw.AgentState.CBDetailedSnapshot(), "test-agent:test-provider:test-model"); got != 1 {
		t.Fatalf("breaker consecutive failures = %d, want 1", got)
	}
}

// TestBufferedFastCallRecordsSuccess pins the recovery half of the buffered
// path: a served fast call must count as a breaker success, or a half-open
// circuit would burn its probe slots on buffered-only traffic and never close.
func TestBufferedFastCallRecordsSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 5)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	detail := p.Gateway().AgentState.CBDetailedSnapshot()
	if got := getFailureCountFromSnapshot(detail, "test-agent:test-provider:test-model"); got != 0 {
		t.Fatalf("a fast buffered call charged %d failures, want 0", got)
	}
	circuits, _ := detail["circuits"].(map[string]interface{})
	entry, _ := circuits["test-agent:test-provider:test-model"].(map[string]interface{})
	if count, _ := entry["success_count"].(uint32); count != 1 {
		t.Fatalf("a fast buffered call recorded %v successes, want 1", entry["success_count"])
	}
}

// TestHalfOpenRecoveryViaBufferedSuccess pins the ticket's recovery requirement
// end to end at the breaker level: a slow call opens the circuit, and a fast
// buffered probe closes it again.
func TestHalfOpenRecoveryViaBufferedSuccess(t *testing.T) {
	const cooldown = 2 * time.Second
	gw, target := newBreakerGateway(t, 2, cooldown)

	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, cooldown) {
		t.Fatal("the slow call was not charged")
	}
	time.Sleep(cooldown + 50*time.Millisecond)
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("expected the half-open probe to be allowed")
	}

	// A fast buffered probe closes the circuit. The dispatch instant is
	// FRESH (post-admission): under the dispatch-age guard (8c5722d1
	// item 4) a probe's success must postdate the admission transition —
	// real dispatches capture the instant at dispatch time.
	recordBufferedOutcome(gw, target, "test-agent", time.Now(), time.Now(), cooldown)
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "closed" {
		t.Fatalf("circuit state = %q, want closed after a fast probe", got)
	}
}

// TestSlowBufferedProbeReopensHalfOpenCircuit is the mirror: a slow probe on the
// buffered path must re-open, never close (the decision precedes the success).
func TestSlowBufferedProbeReopensHalfOpenCircuit(t *testing.T) {
	const cooldown = 2 * time.Second
	gw, target := newBreakerGateway(t, 2, cooldown)

	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, cooldown) {
		t.Fatal("the slow call was not charged")
	}
	time.Sleep(cooldown + 50*time.Millisecond)
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("expected the half-open probe to be allowed")
	}

	recordBufferedOutcome(gw, target, "test-agent", time.Now().Add(-3*time.Second), time.Now(), cooldown)
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "open" {
		t.Fatalf("circuit state = %q, want open after a slow probe", got)
	}
}

// TestSlowCallThresholdFor pins the resolution the proxy actually uses: the
// per-agent override wins over the global value, an unknown agent falls back to
// the global, and an unconfigured governance section is off.
func TestSlowCallThresholdFor(t *testing.T) {
	cfg := *testutil.MinimalConfig()
	cfg.Governance.SlowCallThresholdSeconds = config.PtrTo(5)
	cfg.Agents = map[string]config.AgentConfig{
		"overridden": {SlowCallThresholdSeconds: config.PtrTo(1)},
		"disabled":   {SlowCallThresholdSeconds: config.PtrTo(0)},
	}
	gw := &gateway.NenyaGateway{Config: cfg}

	tests := []struct {
		name  string
		agent string
		want  time.Duration
	}{
		{name: "agent override wins", agent: "overridden", want: time.Second},
		{name: "agent zero disables the global", agent: "disabled", want: 0},
		{name: "unknown agent inherits the global", agent: "absent", want: 5 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := slowCallThresholdFor(gw, tt.agent); got != tt.want {
				t.Fatalf("slowCallThresholdFor(%q) = %v, want %v", tt.agent, got, tt.want)
			}
		})
	}

	off := *testutil.MinimalConfig()
	off.Governance.SlowCallThresholdSeconds = nil
	if got := slowCallThresholdFor(&gateway.NenyaGateway{Config: off}, "absent"); got != 0 {
		t.Fatalf("unconfigured threshold = %v, want off", got)
	}
	if got := slowCallThresholdFor(nil, "absent"); got != 0 {
		t.Fatalf("nil gateway threshold = %v, want off", got)
	}
}

// TestSlowCancelDoesNotCloseHalfOpenCircuit pins NENYA-42 against NENYA-153: a
// client cancel is connection-scoped (no state write), but it must not become a
// success that closes a half-open circuit on a call whose first token was
// already judged slow.
func TestSlowCancelDoesNotCloseHalfOpenCircuit(t *testing.T) {
	const cooldown = 2 * time.Second
	gw, target := newBreakerGateway(t, 2, cooldown)
	if !recordSlowCall(gw, target, "test-agent", 3*time.Second, cooldown) {
		t.Fatal("the slow call was not charged")
	}
	time.Sleep(cooldown + 50*time.Millisecond)
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("expected the half-open probe to be allowed")
	}

	sig := newSlowCallSignal(2 * time.Second)
	sig.observe(3 * time.Second)
	recordStreamResult(gw, streamOutcome{
		target:      target,
		agentName:   "test-agent",
		copyErr:     context.Canceled,
		slowCall:    sig,
		upstreamErr: &upstreamErrorState{},
	})
	if got := gw.AgentState.CBSnapshot()[target.CoolKey]; got != "half_open" {
		t.Fatalf("circuit state = %q, want half_open (a cancel releases the probe, it records no outcome)", got)
	}
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("the released probe slot must be usable again")
	}
}

// TestUpstreamErrorEventVerdictPreventsSuccess pins the in-stream error verdict:
// the observer charges the failure while the frame is parsed, and the terminal
// outcome must not clear it with a success (which would also close a half-open
// circuit on a stream the client saw fail).
func TestUpstreamErrorEventVerdictPreventsSuccess(t *testing.T) {
	gw, target := newBreakerGateway(t, 5, time.Minute)
	recordStreamResult(gw, streamOutcome{
		target:      target,
		agentName:   "test-agent",
		upstreamErr: &upstreamErrorState{seen: true},
	})
	detail := gw.AgentState.CBDetailedSnapshot()
	circuits, _ := detail["circuits"].(map[string]interface{})
	if _, present := circuits[target.CoolKey]; present {
		t.Fatalf("a stream with an upstream error event recorded a terminal outcome: %v", circuits[target.CoolKey])
	}
}

// TestStreamWithUpstreamErrorEventDoesNotRecordSuccess is the end-to-end pin: a
// 200 stream carrying an error frame is a failed attempt, not a success.
func TestStreamWithUpstreamErrorEventDoesNotRecordSuccess(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"error\",\"code\":\"server_is_overloaded\"}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()

	p := newSlowCallProxy(t, upstream.URL, 0)
	body := `{"model":"test-agent","messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, testutil.NewTestRequest(t, http.MethodPost, "/v1/chat/completions", body))

	gw := p.Gateway()
	if got := getFailureCountFromSnapshot(gw.AgentState.CBDetailedSnapshot(), "test-agent:test-provider:test-model"); got != 1 {
		t.Fatalf("breaker consecutive failures = %d, want 1 (the in-stream error must survive the terminal outcome)", got)
	}
}

// TestBufferStreamResponseFlagsInStreamError pins the buffered MCP predicate
// (NENYA-153): the same rejection shapes the bootstrap head probe rejects must
// flag the buffer, and a normal content frame must not.
func TestBufferStreamResponseFlagsInStreamError(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "nested error object", payload: `{"error":{"message":"server_is_overloaded"}}`, want: true},
		{name: "typed error event", payload: `{"type":"error","code":"server_is_overloaded"}`, want: true},
		{name: "response.failed", payload: `{"type":"response.failed"}`, want: true},
		{name: "content delta", payload: `{"choices":[{"delta":{"content":"hi"}}]}`},
		{name: "finish chunk", payload: `{"choices":[{"delta":{},"finish_reason":"stop"}]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := "data: " + tt.payload + "\n\ndata: [DONE]\n\n"
			buf, err := mcpproxy.BufferStreamResponse(context.Background(), strings.NewReader(body), slog.Default(), "test-model", routing.UpstreamTarget{})
			if err != nil {
				t.Fatalf("bufferStreamResponse: %v", err)
			}
			if buf.StreamError != tt.want {
				t.Fatalf("streamError = %v, want %v for %s", buf.StreamError, tt.want, tt.payload)
			}
		})
	}
}

// TestBufferedStreamOutcomes pins the MCP buffered path's breaker outcome
// (NENYA-153): a served buffer records a success, an in-stream error frame
// records a failure, and neither is recorded twice.
func TestBufferedStreamOutcomes(t *testing.T) {
	tests := []struct {
		name        string
		sse         string
		wantFailure uint32
		wantSuccess uint32
	}{
		{
			name:        "served content records a success",
			sse:         "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n",
			wantSuccess: 1,
		},
		{
			name:        "in-stream error records a failure",
			sse:         "data: {\"type\":\"error\",\"code\":\"server_is_overloaded\"}\n\ndata: [DONE]\n\n",
			wantFailure: 1,
		},
		{
			// NENYA-168: a capacity rejection that is not shaped as an error
			// envelope is a failed attempt too.
			name:        "non-envelope capacity rejection records a failure",
			sse:         "data: {\"message\":\"model is at capacity\"}\n\ndata: [DONE]\n\n",
			wantFailure: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newSlowCallProxy(t, "http://127.0.0.1:1", 0)
			gw := p.Gateway()
			target := routing.UpstreamTarget{
				CoolKey: "test-agent:test-provider:test-model", Model: "test-model", Provider: "test-provider",
			}
			action := upstreamAction{
				Kind:       actionStream,
				Resp:       &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tt.sse))},
				DispatchAt: time.Now(),
				Cancel:     func() {},
			}

			if _, err := mcpproxy.HandleBufferedStream(p.mcpHost(), context.Background(), action, target, gw, time.Minute, "test-agent", pipeline.CanarResult{}, nil); err != nil {
				t.Fatalf("handleBufferedStream: %v", err)
			}

			detail := gw.AgentState.CBDetailedSnapshot()
			if got := getFailureCountFromSnapshot(detail, target.CoolKey); got != tt.wantFailure {
				t.Fatalf("failure count = %d, want %d", got, tt.wantFailure)
			}
			circuits, _ := detail["circuits"].(map[string]interface{})
			entry, _ := circuits[target.CoolKey].(map[string]interface{})
			if count, _ := entry["success_count"].(uint32); count != tt.wantSuccess {
				t.Fatalf("success count = %v, want %d", entry["success_count"], tt.wantSuccess)
			}
		})
	}
}

// compoundTerminalSignals builds a terminalSignals for the 2f1c80a3 pins: a
// gateway-synthesized cut terminal (injectedErr) after content, carrying the
// given upstream-error verdict.
func compoundTerminalSignals(upstream *upstreamErrorState) terminalSignals {
	return terminalSignals{injectedErr: true, sawContent: true, upstreamErr: upstream}
}

// newCompoundOutcomeGateway wires a minimal gateway whose breaker opens at
// the given consecutive-failure threshold — the streak observable makes
// "a charge happened" / "no charge happened" bind without timing.
func newCompoundOutcomeGateway(t *testing.T, threshold int) (*gateway.NenyaGateway, routing.UpstreamTarget) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := infra.NewMetrics()
	agents := map[string]config.AgentConfig{"case": {FailureThreshold: threshold}}
	gw := &gateway.NenyaGateway{
		Config:     *cfgForCompound(),
		Logger:     logger,
		Stats:      infra.NewUsageTracker(),
		Metrics:    metrics,
		AgentState: routing.NewAgentStateWithConfig(logger, metrics, nil, agents),
	}
	target := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case:stream"}
	return gw, target
}

func cfgForCompound() *config.Config { return &config.Config{} }

// compoundInterruptCounted asserts the synthesized cut counted
// nenya_stream_interrupts_total with the given reason label.
func compoundInterruptCounted(t *testing.T, gw *gateway.NenyaGateway, reason string) {
	t.Helper()
	var prom bytes.Buffer
	gw.Metrics.WritePrometheus(&prom)
	if !strings.Contains(prom.String(), `nenya_stream_interrupts_total{model="test-model", provider="prov", reason="`+reason+`"}`) {
		t.Fatalf("the cut is not counted with reason %q:\n%s", reason, prom.String())
	}
}

// TestRefusedThenSynthesizedCutChargesTheCut pins 2f1c80a3 (b): a stream that
// carried a spared policy refusal (NENYA-191 — the refusal frame itself is
// never charged) AND then received a gateway-synthesized cut terminal must
// take the NENYA-27 contract for the CUT: the failure charges and the cut is
// counted. Pre-fix, upstreamObserved() declined the contract AND the served
// path's seen-only guard fell through to RecordSuccess — a truncated
// exchange closed a half-open circuit as a success (the 74407b84 family on
// the streaming path). FailureThreshold=1: pre-fix the circuit stays closed
// (no charge) and the first assertion trips; the success the served path
// would have recorded is bound by the sub-pin below.
func TestRefusedThenSynthesizedCutChargesTheCut(t *testing.T) {
	p := &Proxy{}
	gw, target := newCompoundOutcomeGateway(t, 1)
	terminal := compoundTerminalSignals(&upstreamErrorState{refused: true})
	if !p.sanitizedStreamFailure(gw, target, time.Minute, terminal, nil) {
		t.Fatal("a synthesized cut on a spared-refusal stream must route to the NENYA-27 contract (pre-fix it declined and the served path recorded a success)")
	}
	if gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("the cut must charge (FailureThreshold=1); the refusal frame itself stays spared")
	}
	compoundInterruptCounted(t, gw, "truncated")

	// The "empty" reason branch (2f1c80a3 round-1 NIT-1): a refused stream
	// cut before any content (sawContent=false) counts under reason="empty"
	// — charge unchanged, label follows the 352a3a99 narrow-content split.
	gwE, targetE := newCompoundOutcomeGateway(t, 1)
	emptyCut := terminalSignals{injectedErr: true, sawContent: false, upstreamErr: &upstreamErrorState{refused: true}}
	if !p.sanitizedStreamFailure(gwE, targetE, time.Minute, emptyCut, nil) {
		t.Fatal("a content-free refused cut still routes to the NENYA-27 contract")
	}
	compoundInterruptCounted(t, gwE, "empty")
	if gwE.AgentState.CB.Allow(targetE.CoolKey) {
		t.Fatal("a content-free refused cut charges (FailureThreshold=1)")
	}

	// Sparing boundary unchanged (NENYA-191): a COMPLETE refused exchange —
	// the refusal frame, no synthesized terminal — still takes the served
	// path and may record the success. The streak shows it: failure →
	// success → failure must leave the circuit closed (the success reset it).
	gw2, target2 := newCompoundOutcomeGateway(t, 2)
	gw2.AgentState.RecordFailure(target2, time.Minute)
	recordStreamServedOutcome(gw2, streamOutcome{
		target: target2, cooldownDuration: time.Minute,
		upstreamErr: &upstreamErrorState{refused: true},
	})
	gw2.AgentState.RecordFailure(target2, time.Minute)
	if !gw2.AgentState.CB.Allow(target2.CoolKey) {
		t.Fatal("a complete spared-refusal exchange must keep its served-path success (NENYA-191 unchanged)")
	}
}

// TestSeenErrorFrameThenCutSingleChargeInterruptCounted pins 2f1c80a3 (a): a
// stream that carried a LIVE upstream error frame the observer charged at
// parse time (seen, NENYA-153) AND then received a synthesized cut keeps the
// single-charge contract (the NENYA-407 review rejected a second breaker
// charge) while the CUT becomes visible telemetry: the interrupt counts.
// FailureThreshold=3 with two prior failures (the observer's charge and
// history): a double-charge would open the circuit and fail Allow.
func TestSeenErrorFrameThenCutSingleChargeInterruptCounted(t *testing.T) {
	p := &Proxy{}
	gw, target := newCompoundOutcomeGateway(t, 3)
	gw.AgentState.RecordFailure(target, time.Minute) // the observer's stream-time charge
	gw.AgentState.RecordFailure(target, time.Minute) // prior history
	terminal := compoundTerminalSignals(&upstreamErrorState{seen: true})
	if !p.sanitizedStreamFailure(gw, target, time.Minute, terminal, nil) {
		t.Fatal("a synthesized cut on a seen-error stream must route to the NENYA-27 contract (telemetry-only)")
	}
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("the observer already charged the frame (NENYA-153); the cut must NOT double-charge (streak 2 < threshold 3 must stay closed)")
	}
	compoundInterruptCounted(t, gw, "truncated")

	// The deliberate served contract stands: seen only blocks CLEARING the
	// charge with a success (NENYA-153). failure → seen-served → failure
	// must OPEN (the served outcome recorded no success).
	gw3, target3 := newCompoundOutcomeGateway(t, 2)
	gw3.AgentState.RecordFailure(target3, time.Minute)
	recordStreamServedOutcome(gw3, streamOutcome{
		target: target3, cooldownDuration: time.Minute,
		upstreamErr: &upstreamErrorState{seen: true},
	})
	gw3.AgentState.RecordFailure(target3, time.Minute)
	if gw3.AgentState.CB.Allow(target3.CoolKey) {
		t.Fatal("a seen frame must block the served success (the streak must reach the threshold)")
	}
}

// TestGluedToolCallStreamFailsClosedAndFailsOver pins 1864b13b (operator
// decision: fail-closed): a protocol-violating multi-tool stream that omits
// indices glues every call's identity/args into index 0 — pre-fix the loop
// received one mangled call (name/id from the last writer, args
// concatenated) and executed the garbage. The detectable variant (distinct
// tool ids under one index) must charge the attempt and fail over: no
// buffer reaches execution.
func TestGluedToolCallStreamFailsClosedAndFailsOver(t *testing.T) {
	const sse = "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_aaa\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"{\\\"city\\\":\"}}]}}]}\n\n" +
		"data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call_bbb\",\"type\":\"function\",\"function\":{\"name\":\"get_time\",\"arguments\":\"\\\"paris\\\"}\"}}]}}]}\n\n" +
		"data: [DONE]\n\n"

	p := newSlowCallProxy(t, "http://127.0.0.1:1", 0)
	gw := p.Gateway()
	target := routing.UpstreamTarget{
		CoolKey: "test-agent:test-provider:test-model", Model: "test-model", Provider: "test-provider",
	}
	action := upstreamAction{
		Kind:       actionStream,
		Resp:       &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(sse))},
		DispatchAt: time.Now(),
		Cancel:     func() {},
	}
	targets := []routing.UpstreamTarget{target}

	buf, out := mcpproxy.HandleBufferedAction(p.mcpHost(), context.Background(), gw, 0, targets, target, time.Minute, "test-agent", action, 0, 0, 0, pipeline.CanarResult{}, nil)
	if buf != nil || out.Step != mcpproxy.BufferedStepNext {
		t.Fatalf("a glued multi-tool stream must fail closed and fail over (pre-fix the loop received the glued buffer for execution), got buf!=nil=%v step=%v", buf != nil, out.Step)
	}
	detail := gw.AgentState.CBDetailedSnapshot()
	if got := getFailureCountFromSnapshot(detail, target.CoolKey); got != 1 {
		t.Fatalf("the glued attempt must charge exactly once, got %d", got)
	}
}

// TestCountTokensEndpointServesGatewayComposition pins 6e4343be: POST
// /v1/messages/count_tokens and the chat-shape variant serve the NENYA-157
// composition behind auth — the estimate equals CountRequestTokens on the
// parsed body and is monotone in message length; user-role keys are
// authorized by the default family, read-only keys denied by method.
// Pre-fix both routes 404 (behavioral RED).
func TestCountTokensEndpointServesGatewayComposition(t *testing.T) {
	p := newErrorTerminalProxy(t, "http://127.0.0.1:1", 1)
	gw := p.Gateway()

	count := func(path, body string) int {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s must serve behind auth (pre-fix 404), got %d: %s", path, rec.Code, rec.Body.String())
		}
		var out struct {
			InputTokens int `json:"input_tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v — body %s", err, rec.Body.String())
		}
		return out.InputTokens
	}

	short := `{"model":"test-model","messages":[{"role":"user","content":"hello"}],"max_tokens":16}`
	long := `{"model":"test-model","messages":[{"role":"user","content":"hello world this message is deliberately much longer so the composed estimate must grow"}],"max_tokens":16}`

	got := count("/v1/messages/count_tokens", short)
	if got == 0 {
		t.Fatal("the composition must count the message")
	}
	want := gw.CountRequestTokens(map[string]interface{}{
		"model":      "test-model",
		"messages":   []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		"max_tokens": 16,
	})
	if got != want {
		t.Fatalf("estimate must equal the gateway composition: got %d want %d", got, want)
	}
	if grew := count("/v1/messages/count_tokens", long); grew <= got {
		t.Fatalf("the estimate must be monotone in message length: short=%d long=%d", got, grew)
	}
	if chat := count("/v1/chat/completions/count_tokens", short); chat != got {
		t.Fatalf("the chat-shape variant must serve the same composition: got %d want %d", chat, got)
	}

	// RBAC: the user key (used above) passes by the default family; a
	// read-only key is denied for POST.
	if !auth.AuthorizeEndpoint(&config.ApiKey{Name: "u", Roles: []string{"user"}, Enabled: true}, http.MethodPost, "/v1/messages/count_tokens") {
		t.Fatal("user-role keys must reach count_tokens (the user-endpoint family)")
	}
	if auth.AuthorizeEndpoint(&config.ApiKey{Name: "ro", Roles: []string{"read-only"}, Enabled: true}, http.MethodPost, "/v1/messages/count_tokens") {
		t.Fatal("read-only keys must be denied for POST count_tokens")
	}
}

// TestCountTokensCalibratesSeededRatio pins 6e4343be round-1 MAJOR-1: the
// endpoint serves the NENYA-135-CALIBRATED composed estimate — a seeded
// per-model drift ratio applies; an unobserved model and a missing model
// field calibrate to exactly 1.0 (raw composed). Pre-fix the endpoint
// served the raw composition (the calibration loop's regression INPUT,
// not its corrected output).
func TestCountTokensCalibratesSeededRatio(t *testing.T) {
	p := newErrorTerminalProxy(t, "http://127.0.0.1:1", 1)
	gw := p.Gateway()

	count := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("must serve behind auth, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			InputTokens int `json:"input_tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode: %v — body %s", err, rec.Body.String())
		}
		return out.InputTokens
	}
	body := func(model string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"hello"}],"max_tokens":16}`
	}
	rawFor := func(model string) int {
		payload := map[string]interface{}{
			"messages":   []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
			"max_tokens": 16,
		}
		if model != "" {
			payload["model"] = model
		}
		return gw.CountRequestTokens(payload)
	}

	// Seed a learned ratio of 1.5 (well inside the 0.5–4.0 clamps and
	// far above the 50-unit warm-up floor).
	gw.Calibration.RecordEstimate("test-model", 100000)
	gw.Calibration.RecordActual("test-model", 150000)

	raw := rawFor("test-model")
	calibrated := count(body("test-model"))
	wantCal := int(math.Round(float64(raw) * 1.5))
	if calibrated != wantCal {
		t.Fatalf("a seeded ratio must calibrate the composed estimate: got %d want %d (raw %d)", calibrated, wantCal, raw)
	}
	if calibrated == raw {
		t.Fatal("the seeded ratio must move the estimate (the seed must clear the warm-up floor)")
	}
	if got := count(body("unobserved-model")); got != rawFor("unobserved-model") {
		t.Fatalf("an unobserved model must calibrate to exactly 1.0 (raw), got %d want %d", got, rawFor("unobserved-model"))
	}
	if got := count(body("")); got != rawFor("") {
		t.Fatalf("a missing model field must stay raw, got %d want %d", got, rawFor(""))
	}
}

// TestCountTokensRejectsNullBodyAndNonSizeReadErrors pins 6e4343be round-1
// NIT-1/NIT-3: a JSON null (decodes to a nil map without error) is rejected
// like any other non-object body (pre-fix 200/0), and a non-size read error
// (client abort mid-body) is not misclassified as an oversize body (pre-fix
// 413). The key-less 401 assertion is coverage completion — it passes
// pre-fix via chainEndpoint's auth gate.
func TestCountTokensRejectsNullBodyAndNonSizeReadErrors(t *testing.T) {
	p := newErrorTerminalProxy(t, "http://127.0.0.1:1", 1)

	post := func(bodyReader io.Reader, withKey bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", bodyReader)
		if withKey {
			req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		return rec
	}

	if rec := post(strings.NewReader("null"), true); rec.Code != http.StatusBadRequest {
		t.Fatalf("a null body must be rejected as a non-object (pre-fix 200), got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := post(abortReader{}, true); rec.Code != http.StatusBadRequest {
		t.Fatalf("a mid-body abort is not an oversize body (pre-fix 413), got %d: %s", rec.Code, rec.Body.String())
	}
	if rec := post(strings.NewReader(`{"messages":[]}`), false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a key-less request must be denied by the auth gate, got %d", rec.Code)
	}
}

// abortReader is a request body that fails mid-read with a non-size error
// (round-1 NIT-1): MaxBytesReader passes the failure through unchanged.
type abortReader struct{}

func (abortReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
