package gateway

// NENYA-396 round-1 remediation pin (review finding 2, ses_d94de7b35ffeIF6jet6GmVsRkL):
// the ToolSelectionMemo is content-keyed state exactly like TfidfSelections
// and WindowHeads — a SIGHUP must CARRY it, not reset it. A reset silently
// drops every retention window (one-time injected-set shrink + provider
// prefix-cache re-miss) while the field comment and the sitting record
// claim survival. RED before the carry line lands in Reload.

import (
	"context"
	"testing"
	"time"
)

func TestReload_CarriesToolSelectionMemo(t *testing.T) {
	gw := New(context.Background(), testConfig(), testSecrets(), testLogger())

	catalogNames := []string{"alpha_tool", "beta_tool"}
	memo := gw.ToolSelectionMemo
	out := memo.Stabilize("agent\x00conv\x00srv", []string{"beta_tool"}, catalogNames, 10*time.Minute)
	if len(out) != 1 {
		t.Fatalf("pre-reload selection sanity: got %v", out)
	}

	newGW := gw.Reload(context.Background(), testConfig(), testSecrets())

	if newGW.ToolSelectionMemo != memo {
		t.Fatal("Reload must carry the NENYA-396 ToolSelectionMemo (content-keyed state, like TfidfSelections/WindowHeads) — a reset silently drops every retention window")
	}
	// Retention survives the carry: a selection within the TTL on the NEW
	// gateway still retains the pre-reload fresh selection.
	out2 := newGW.ToolSelectionMemo.Stabilize("agent\x00conv\x00srv", []string{"alpha_tool"}, catalogNames, 10*time.Minute)
	if len(out2) != 2 {
		t.Fatalf("retention must survive the reload: got %v", out2)
	}
}
