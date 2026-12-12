package proxy

// NENYA-396 pins: cache-stable tool declarations — the canonical
// serialization anchor (name-asc, byte-identical for the same set
// regardless of relevance order) and TTL preservation (hysteresis: a tool
// injected for a conversation stays injected for the window, decays after).
// P1/P2 were RED against the behavior-preserving StabilizeSelection stub
// (fresh pass-through, relevance order, no retention); P3 is GREEN on the
// stub by construction (nothing retained ⇒ decay is vacuous) and binds the
// retain-forever mutation on the real implementation; P4 guards the
// off-path and the catalog-change edge.

import (
	"testing"
	"time"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
	mcpproxy "github.com/nenya/internal/proxy/mcp"
)

func stabilityCatalog() []mcp.Tool {
	return []mcp.Tool{
		{Name: "zeta_tool", Description: "search the web for facts"},
		{Name: "alpha_tool", Description: "list repository files"},
		{Name: "mid_tool", Description: "write a file to disk"},
	}
}

// TestToolDeclarationCanonicalOrder pins the constant anchor: the injected
// declaration set serializes name-asc regardless of the relevance order it
// arrived in, so the same set renders byte-identically across turns and the
// provider prefix cache survives.
func TestToolDeclarationCanonicalOrder(t *testing.T) {
	catalog := stabilityCatalog()
	fresh := []mcp.Tool{catalog[0], catalog[2], catalog[1]} // relevance order
	out, retained := mcpproxy.StabilizeSelection(nil, "agent", "conv", fresh, catalog, 0)
	if retained {
		t.Fatalf("ttl=0 retains nothing")
	}
	if len(out) != 3 {
		t.Fatalf("set must be preserved, got %d tools", len(out))
	}
	for i, want := range []string{"alpha_tool", "mid_tool", "zeta_tool"} {
		if out[i].Name != want {
			t.Fatalf("the injected declaration set must serialize name-asc (constant anchor), position %d = %q want %q", i, out[i].Name, want)
		}
	}
}

// TestToolStabilityRetainsWithinTTL pins TTL preservation: tools freshly
// selected in turn 1 stay injected in turn 2 (same conversation key) even
// though the fresh selection no longer picks them; the union serializes
// name-asc and retainedAny reports the retention (driving the
// selected_stable outcome).
func TestToolStabilityRetainsWithinTTL(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	memo := infra.NewToolSelectionMemo(func() time.Time { return clock })
	catalog := stabilityCatalog()

	turn1 := []mcp.Tool{catalog[0], catalog[1]} // fresh: zeta, alpha
	out1, retained1 := mcpproxy.StabilizeSelection(memo, "agent", "conv1", turn1, catalog, 10*time.Minute)
	if retained1 || len(out1) != 2 || out1[0].Name != "alpha_tool" || out1[1].Name != "zeta_tool" {
		t.Fatalf("turn 1: fresh set name-asc, no retention yet, got retained=%v out=%v", retained1, out1)
	}

	clock = clock.Add(time.Minute)
	turn2 := []mcp.Tool{catalog[2]} // fresh: mid only
	out2, retained2 := mcpproxy.StabilizeSelection(memo, "agent", "conv1", turn2, catalog, 10*time.Minute)
	if !retained2 {
		t.Fatalf("turn 2 must retain turn-1 tools within the TTL (alpha, zeta)")
	}
	if len(out2) != 3 {
		t.Fatalf("turn 2: the injected set must be the union, got %d tools: %v", len(out2), out2)
	}
	for i, want := range []string{"alpha_tool", "mid_tool", "zeta_tool"} {
		if out2[i].Name != want {
			t.Fatalf("turn 2 union must serialize name-asc, position %d = %q want %q", i, out2[i].Name, want)
		}
	}
}

// TestToolStabilityDecaysPastTTL pins decay: a tool unseen for the TTL
// drops out (deterministic clock; the boundary is strict). GREEN on the
// stub by construction (nothing retained ⇒ decay vacuous); this pin binds
// the retain-forever mutation on the real implementation.
func TestToolStabilityDecaysPastTTL(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	memo := infra.NewToolSelectionMemo(func() time.Time { return clock })
	catalog := stabilityCatalog()

	turn1 := []mcp.Tool{catalog[0], catalog[1]}
	mcpproxy.StabilizeSelection(memo, "agent", "conv1", turn1, catalog, 10*time.Minute)

	clock = clock.Add(11 * time.Minute) // past the 10m window from turn 1
	out2, retained2 := mcpproxy.StabilizeSelection(memo, "agent", "conv1", []mcp.Tool{catalog[2]}, catalog, 10*time.Minute)
	if retained2 || len(out2) != 1 || out2[0].Name != "mid_tool" {
		t.Fatalf("tools past the TTL must decay: retained=%v out=%v", retained2, out2)
	}
}

// TestToolStabilityGuards pins the off-path: the stability layer never
// stamps state when disabled, never crosses conversation keys, and never
// resurrects a name the catalog dropped.
func TestToolStabilityGuards(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0)
	memo := infra.NewToolSelectionMemo(func() time.Time { return clock })
	catalog := stabilityCatalog()

	// (a) ttl=0 performs no memo writes: a later enabled call on the same
	// key must retain nothing from it.
	mcpproxy.StabilizeSelection(memo, "agent", "convA", []mcp.Tool{catalog[0], catalog[1]}, catalog, 0)
	clock = clock.Add(time.Minute)
	if out, retained := mcpproxy.StabilizeSelection(memo, "agent", "convA", []mcp.Tool{catalog[2]}, catalog, 10*time.Minute); retained || len(out) != 1 {
		t.Fatalf("a ttl=0 selection must not stamp the memo: retained=%v out=%v", retained, out)
	}

	// (b) conversation keys are independent: a new key sees only its own
	// window.
	mcpproxy.StabilizeSelection(memo, "agent", "convB", []mcp.Tool{catalog[0]}, catalog, 10*time.Minute)
	clock = clock.Add(time.Minute)
	if out, retained := mcpproxy.StabilizeSelection(memo, "agent", "convC", []mcp.Tool{catalog[2]}, catalog, 10*time.Minute); retained || len(out) != 1 || out[0].Name != "mid_tool" {
		t.Fatalf("different conversation keys must not cross-contaminate: retained=%v out=%v", retained, out)
	}

	// (c) a retained name the catalog no longer carries decays instead of
	// resurrecting a removed declaration.
	narrow := []mcp.Tool{catalog[1], catalog[2]} // alpha, mid — zeta removed
	if out, retained := mcpproxy.StabilizeSelection(memo, "agent", "convB", []mcp.Tool{catalog[2]}, narrow, 10*time.Minute); retained || len(out) != 1 || out[0].Name != "mid_tool" {
		t.Fatalf("a removed catalog name must decay, not surface: retained=%v out=%v", retained, out)
	}
}
