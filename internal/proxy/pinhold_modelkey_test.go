package proxy

// Pins the NENYA-395 remediation (review round 1, MAJOR): the
// sticky-session pin hold (pinHoldThroughBench) must query the SAME
// canonical key namespace the builder writes. The site hand-composed
// agent:provider:model verbatim, so a session pinned on a non-canonical
// model spelling lost its hold when a cooldown locked the model under
// the canonical key — the session migrated off the warm provider
// (pinHoldThroughBench → promoteToFirstActive) for the whole lock
// epoch. The lock key below is the SCENARIO's literal (what the
// builder now writes through the shared constructor); the pin never
// depends on the constructor itself, so it runs RED against the
// pre-fix hand composition.

import (
	"io"
	"log/slog"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
)

func TestPinHoldThroughBenchUsesCanonicalKey(t *testing.T) {
	gw := &gateway.NenyaGateway{
		AgentState: routing.NewAgentStateWithConfig(slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil, nil),
	}
	req := &chatRequest{ModelName: "agent-a"}
	agent := config.AgentConfig{CacheAware: config.CacheAwareForce}
	pin := routing.SessionState{Provider: "P", Model: "Test-Model"}

	// The builder's canonical circuit was model-locked (a scoped 429 on
	// the catalog spelling); the session is pinned on the config
	// spelling. The hold must still hold.
	gw.AgentState.RecordFailureWithStatus(routing.UpstreamTarget{CoolKey: "agent-a:P:test-model"}, 429, `rate limit exceeded for "model": "test-model"`)

	if !pinHoldThroughBench(req, gw, agent, pin, nil) {
		t.Fatalf("a model lock under the canonical key (agent-a:P:test-model) must hold a session pinned on the variant spelling (Test-Model); pre-fix the verbatim query missed and the session migrated off the warm provider")
	}

	// Guard: an unbenched model must NOT hold — the hold signals a
	// transient bench only, never invents one.
	if pinHoldThroughBench(req, gw, agent, routing.SessionState{Provider: "P", Model: "other-model"}, nil) {
		t.Fatalf("an unbenched model must not hold the pin")
	}

	// A lapsed lock must not hold either.
	gw.AgentState.CB.UnlockModel("agent-a:P:test-model")
	if pinHoldThroughBench(req, gw, agent, pin, nil) {
		t.Fatalf("a cleared model lock must not hold the pin")
	}
}
