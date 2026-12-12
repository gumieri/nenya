package routing

// Pins NENYA-395's breaker-key boundary: CoolKey is built from the
// EXPANDED entry's verbatim model spelling (targets.go:
// AgentName + ":" + Provider + ":" + Model). Two entries that reach the
// same upstream through spelling variants of one model (explicit config
// spelling vs catalog/registry spelling — case/trim) split the circuit:
// a failure charged under one key neither counts toward nor cools the
// other. Post-fix the KEY's model component canonicalizes; the dispatch
// spelling (UpstreamTarget.Model, what the gateway sends upstream) must
// stay verbatim — the wire never changes.

import (
	"context"
	"testing"

	"github.com/nenya/config"
)

func TestCoolKeyCanonicalAcrossModelSpellings(t *testing.T) {
	agent := config.AgentConfig{
		Strategy: "fallback",
		Models: []config.AgentModel{
			{Provider: "openai", Model: "Test-Model"},
			{Provider: "openai", Model: "test-model"},
		},
	}
	a := NewAgentStateWithConfig(testLogger(), nil, nil, nil)
	targets := a.BuildTargetList(context.Background(), buildOpts("agent-a", agent, targetProviders()))
	if len(targets) != 2 {
		t.Fatalf("fixture: expected both entries to build, got %d targets", len(targets))
	}
	// Wire guard: the dispatch spellings stay verbatim (bookkeeping-only fix).
	if targets[0].Model != "Test-Model" || targets[1].Model != "test-model" {
		t.Fatalf("dispatch spellings must stay verbatim, got %q / %q", targets[0].Model, targets[1].Model)
	}
	// The pin: one logical upstream must share ONE circuit key.
	if targets[0].CoolKey != targets[1].CoolKey {
		t.Fatalf("spelling variants of one model must share a breaker key, got %q vs %q (the circuit split)", targets[0].CoolKey, targets[1].CoolKey)
	}
}
