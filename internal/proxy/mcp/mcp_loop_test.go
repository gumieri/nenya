package mcpproxy

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

// TestBufferedRefusalOutcomeSkipsHealth pins the MCP buffered-path refusal
// diagnosis (f58d9c89 rounds 2-3): a credential/plan refusal advances the
// sweep (next-target outcome, the upstream action canceled) WITHOUT
// charging provider health, and a non-refusal body returns nil so
// HandleUpstreamError's charging cascade proceeds unchanged. With
// FailureThreshold=1 a diagnose-and-charge mutant would open the circuit
// and emit the cooldown series (the assertion binds charging mutants, not
// just count mutants).
func TestBufferedRefusalOutcomeSkipsHealth(t *testing.T) {
	cfg := &config.Config{}
	agents := map[string]config.AgentConfig{"case": {FailureThreshold: 1}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// The cooldown series routes through the AgentState's OWN metrics
	// handle — the same instance must be wired in both places.
	metrics := infra.NewMetrics()
	gw := &gateway.NenyaGateway{
		Config:     *cfg,
		Logger:     logger,
		Stats:      infra.NewUsageTracker(),
		Metrics:    metrics,
		AgentState: routing.NewAgentStateWithConfig(logger, metrics, nil, agents),
	}
	target := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case:mcp"}
	canceled := false
	cancel := func() { canceled = true }

	out := bufferedRefusalOutcome(gw, target, 403, []byte(`{"error":"Your plan does not include access to this model"}`), cancel)
	if out == nil {
		t.Fatal("a 403 plan refusal must produce a next-target outcome")
	}
	if out.Step != BufferedStepNext {
		t.Fatalf("refusal outcome = %+v, want BufferedStepNext (the sweep advances to the healthy sibling)", out)
	}
	if !canceled {
		t.Fatal("the refusal path must cancel the upstream action")
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	// The LABELED series form (a bare name matches the unconditional HELP
	// line — the vacuous-assertion trap).
	if !strings.Contains(buf.String(), `nenya_refusal_health_skips_total{`) || !strings.Contains(buf.String(), `class="subscription_denied"`) {
		t.Fatalf("the refusal diagnosis is not recorded:\n%s", buf.String())
	}
	// The binding no-charge assertion is the circuit state below: with
	// FailureThreshold=1 a single RecordFailure would open it
	// (nenya_agent_cooldowns_total does not fire on the CB path).
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("a refusal must not open the circuit (FailureThreshold=1: a single charge would)")
	}

	// Non-refusal body: nil outcome so HandleUpstreamError's cascade runs.
	if out := bufferedRefusalOutcome(gw, target, 500, []byte(`{"error":"upstream exploded"}`), cancel); out != nil {
		t.Fatalf("a non-refusal body must return nil, got %+v", out)
	}
}

// TestTruncatedBufferedExchangeRecordsNoSuccess pins 74407b84: a
// content-then-cut buffered SSE round — data frames in hand, no
// recognized terminal — must count nenya_stream_interrupts_total and
// record NO breaker outcome (the operator's NENYA-419 decision:
// truncated = no charge), so a half-open circuit can no longer close on
// a truncated exchange. FailureThreshold=2 makes the success observable
// through the streak: failure → truncated round → failure must OPEN the
// circuit; the pre-fix success reset the streak so the second failure
// left it closed. RED note: compile-absent pre-fix — the
// recordServedBufferedOutcome helper did not exist; the two wiring
// sites are review-verified.
func TestTruncatedBufferedExchangeRecordsNoSuccess(t *testing.T) {
	cfg := &config.Config{}
	agents := map[string]config.AgentConfig{"case": {FailureThreshold: 2}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := infra.NewMetrics()
	gw := &gateway.NenyaGateway{
		Config:     *cfg,
		Logger:     logger,
		Stats:      infra.NewUsageTracker(),
		Metrics:    metrics,
		AgentState: routing.NewAgentStateWithConfig(logger, metrics, nil, agents),
	}
	target := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case:mcp"}
	cooldown := time.Minute
	truncated := &BufferedSSE{
		RawBytes:   []byte("data: {\"choices\":[{\"delta\":{\"content\":\"partial answer\"}}]}\n\n"),
		HasContent: true,
		Model:      "test-model",
	}
	gw.AgentState.RecordFailure(target, cooldown)
	recordServedBufferedOutcome(nil, gw, truncated, target, "case", time.Time{}, time.Now(), cooldown)
	gw.AgentState.RecordFailure(target, cooldown)
	if gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("a truncated buffered exchange must not record a success (a streak reset would keep the circuit closed)")
	}
	var prom bytes.Buffer
	gw.Metrics.WritePrometheus(&prom)
	if !strings.Contains(prom.String(), `nenya_stream_interrupts_total{model="test-model", provider="prov", reason="buffered_truncation"}`) {
		t.Fatalf("the truncation is not counted:\n%s", prom.String())
	}

	// Terminal evidence classes: a recognized marker means NOT interrupted.
	terminated := &BufferedSSE{RawBytes: []byte("data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\ndata: [DONE]\n\n"), HasContent: true}
	if terminated.Interrupted() {
		t.Fatal("a [DONE]-terminated buffer is not interrupted")
	}
	anthropic := &BufferedSSE{RawBytes: []byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"), HasContent: true}
	if anthropic.Interrupted() {
		t.Fatal("a message_stop-terminated buffer is not interrupted")
	}
	gemini := &BufferedSSE{RawBytes: []byte("data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\n"), HasContent: true}
	if gemini.Interrupted() {
		t.Fatal("a finishReason-terminated buffer is not interrupted")
	}
	if !truncated.Interrupted() {
		t.Fatal("a content-then-cut buffer is interrupted")
	}
	empty := &BufferedSSE{EmptyResponse: true}
	if empty.Interrupted() {
		t.Fatal("an empty buffer classifies on its own path")
	}
}
