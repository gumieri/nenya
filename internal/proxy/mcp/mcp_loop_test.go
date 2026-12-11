package mcpproxy

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

// TestBufferedRefusalOutcomeSkipsHealth pins the MCP buffered-path refusal
// diagnosis (f58d9c89 round 2): a credential/plan refusal advances the sweep
// (next-target outcome, the upstream action cancelled) WITHOUT charging
// provider health, and a non-refusal body returns nil so
// HandleUpstreamError's charging cascade proceeds unchanged.
func TestBufferedRefusalOutcomeSkipsHealth(t *testing.T) {
	cfg := &config.Config{}
	gw := &gateway.NenyaGateway{
		Config:     *cfg,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Stats:      infra.NewUsageTracker(),
		Metrics:    infra.NewMetrics(),
		AgentState: routing.NewAgentStateWithConfig(slog.Default(), nil, nil, nil),
	}
	target := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "agent|x|prov|test-model"}
	cancelled := false
	cancel := func() { cancelled = true }

	out := bufferedRefusalOutcome(gw, target, 403, []byte(`{"error":"Your plan does not include access to this model"}`), cancel)
	if out == nil {
		t.Fatal("a 403 plan refusal must produce a next-target outcome")
	}
	if out.Step != bufferedStepNext || !out.Waited {
		t.Fatalf("refusal outcome = %+v, want bufferedStepNext with Waited (the sibling is healthy — no pacing)", out)
	}
	if !cancelled {
		t.Fatal("the refusal path must cancel the upstream action")
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	// The LABELED series form (a bare name matches the unconditional HELP
	// line — the vacuous-assertion trap).
	if !strings.Contains(buf.String(), `nenya_refusal_health_skips_total{`) || !strings.Contains(buf.String(), `class="subscription_denied"`) {
		t.Fatalf("the refusal diagnosis is not recorded:\n%s", buf.String())
	}
	if !gw.AgentState.CB.Allow(target.CoolKey) {
		t.Fatal("a refusal must not open the circuit")
	}

	// Non-refusal body: nil outcome so HandleUpstreamError's cascade runs.
	if out := bufferedRefusalOutcome(gw, target, 500, []byte(`{"error":"upstream exploded"}`), cancel); out != nil {
		t.Fatalf("a non-refusal body must return nil, got %+v", out)
	}
}
