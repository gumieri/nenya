package proxy

import (
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
)

// peakTestGateway returns a gateway whose provider map carries one
// peak-routing provider (in-window Mon-Fri 06:00-10:00 UTC) and one plain
// provider, mirroring the built-in zai-coding-plan schedule.
func peakTestGateway(t *testing.T) *gateway.NenyaGateway {
	t.Helper()
	return &gateway.NenyaGateway{
		Logger: testLog(t),
		Providers: map[string]*config.Provider{
			"peak-prov": {
				PeakRouting: "deprioritize",
				PeakWindows: []config.PeakWindow{{Start: "06:00", End: "10:00", WeekdaysOnly: true}},
			},
			"norm-prov": {},
		},
	}
}

// TestApplyPeakDemotion_MovesInWindowTargetsLast pins the core ordering
// rule (RED-first): targets whose provider sets peak_routing and whose
// peak_windows contain "now" are flagged PeakDemoted and stably moved
// after every non-demoted target — relative order preserved on both
// sides. The demotion must survive the latency reorder that precedes it
// in the agent route, which is why it is a final stable partition.
func TestApplyPeakDemotion_MovesInWindowTargetsLast(t *testing.T) {
	gw := peakTestGateway(t)
	// Thursday 2026-10-08 07:00 UTC: inside the built-in-shaped window.
	now := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	targets := []routing.UpstreamTarget{
		{Provider: "norm-prov", Model: "m1"},
		{Provider: "peak-prov", Model: "p1"},
		{Provider: "norm-prov", Model: "m2"},
		{Provider: "peak-prov", Model: "p2"},
	}
	out := applyPeakDemotion(targets, gw, now, false)
	wantOrder := []struct {
		provider, model string
		demoted         bool
	}{
		{"norm-prov", "m1", false},
		{"norm-prov", "m2", false},
		{"peak-prov", "p1", true},
		{"peak-prov", "p2", true},
	}
	if len(out) != len(wantOrder) {
		t.Fatalf("demotion must preserve every target, got %d", len(out))
	}
	for i, w := range wantOrder {
		if out[i].Provider != w.provider || out[i].Model != w.model {
			t.Fatalf("out[%d] = %s/%s, want %s/%s", i, out[i].Provider, out[i].Model, w.provider, w.model)
		}
		if out[i].PeakDemoted != w.demoted {
			t.Fatalf("out[%d] (%s) PeakDemoted = %v, want %v", i, out[i].Provider, out[i].PeakDemoted, w.demoted)
		}
	}
}

// TestApplyPeakDemotion_BothModesFlagged pins that BOTH policies demote at
// the ordering layer: "deprioritize" is fallback-only ordering, and "off"
// is ordered last too — the dispatch-time skip (Phase 003) then sweeps the
// demoted tail before anything else, so an off-mode target is only ever
// tried after every alternative and the exhaustion response stays uniform.
func TestApplyPeakDemotion_BothModesFlagged(t *testing.T) {
	now := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	for _, policy := range []string{"deprioritize", "off"} {
		gw := &gateway.NenyaGateway{
			Logger: testLog(t),
			Providers: map[string]*config.Provider{
				"p": {
					PeakRouting: policy,
					PeakWindows: []config.PeakWindow{{Start: "06:00", End: "10:00", WeekdaysOnly: true}},
				},
			},
		}
		out := applyPeakDemotion([]routing.UpstreamTarget{{Provider: "p", Model: "m"}}, gw, now, false)
		if len(out) != 1 || !out[0].PeakDemoted {
			t.Fatalf("policy %q: in-window target must be flagged PeakDemoted, got %+v", policy, out)
		}
	}
}

// TestApplyPeakDemotion_StandDownOnBYOK pins the money-guard stand-down
// (NENYA-195/208 convention): a caller-funded request neither benefits
// from nor pays for the shared account's peak avoidance — the built order
// is used as-is.
func TestApplyPeakDemotion_StandDownOnBYOK(t *testing.T) {
	gw := peakTestGateway(t)
	now := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC)
	targets := []routing.UpstreamTarget{
		{Provider: "peak-prov", Model: "p1"},
		{Provider: "norm-prov", Model: "m1"},
	}
	out := applyPeakDemotion(targets, gw, now, true)
	if len(out) != 2 || out[0].Provider != "peak-prov" || out[1].Provider != "norm-prov" {
		t.Fatalf("BYOK must keep the built order, got %+v", out)
	}
	for i, tg := range out {
		if tg.PeakDemoted {
			t.Fatalf("BYOK must not flag targets, out[%d] flagged", i)
		}
	}
}

// TestApplyPeakDemotion_OutsideWindowNoop pins that the policy is
// time-scoped: outside the window (and on weekends) routing is
// time-invariant again — no flags, order untouched.
func TestApplyPeakDemotion_OutsideWindowNoop(t *testing.T) {
	gw := peakTestGateway(t)
	for name, now := range map[string]time.Time{
		"between_windows": time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC),
		"before_window":   time.Date(2026, 10, 8, 5, 59, 0, 0, time.UTC),
		"window_end_edge": time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC),
		"weekend":         time.Date(2026, 10, 10, 7, 0, 0, 0, time.UTC),
	} {
		t.Run(name, func(t *testing.T) {
			targets := []routing.UpstreamTarget{
				{Provider: "peak-prov", Model: "p1"},
				{Provider: "norm-prov", Model: "m1"},
			}
			out := applyPeakDemotion(targets, gw, now, false)
			if out[0].Provider != "peak-prov" || out[0].PeakDemoted {
				t.Fatalf("%s: peak target must stay in place unflagged, got %+v", name, out[0])
			}
		})
	}
}

// TestIndexOfActiveTarget_SkipsPeakDemoted pins the sticky-safe predicate
// (RED-first): a peak-demoted target is not an ACTIVE target — the sticky
// router must never moveToFront it (never promote), mirroring the Cooling
// skip. Promoting a demoted target would undo the peak ordering.
func TestIndexOfActiveTarget_SkipsPeakDemoted(t *testing.T) {
	targets := []routing.UpstreamTarget{
		{Provider: "ds", Model: "m2"},
		{Provider: "zai", Model: "m1", PeakDemoted: true},
		{Provider: "zai", Model: "m1"},
	}
	if i := indexOfActiveTarget(targets, "zai", "m1"); i != 2 {
		t.Fatalf("expected index 2 (demoted skipped), got %d", i)
	}
	onlyDemoted := []routing.UpstreamTarget{
		{Provider: "zai", Model: "m1", PeakDemoted: true},
	}
	if i := indexOfActiveTarget(onlyDemoted, "zai", "m1"); i != -1 {
		t.Fatalf("an only-demoted match must not be active, got %d", i)
	}
}

// TestPinHoldThroughBench_PeakDemotedIsNotABench pins the hold/migrate
// boundary (RED-first): a peak demotion is an ORDERING policy, not a
// transient bench — a pinned-but-demoted target must follow the lost-pin
// path (migrate to the fallback and stay, decided 2026-12-17), not the
// present-but-benched hold. The sibling case proves a genuine bench
// (Cooling) still holds for the same cache-aware agent.
func TestPinHoldThroughBench_PeakDemotedIsNotABench(t *testing.T) {
	gw := &gateway.NenyaGateway{
		Logger:     testLog(t),
		AgentState: routing.NewAgentStateWithConfig(testLog(t), nil, nil, nil),
	}
	agent := config.AgentConfig{CacheAware: config.CacheAwareForce}
	pin := routing.SessionState{Provider: "zai", Model: "zai-free"}

	demoted := []routing.UpstreamTarget{
		{Provider: "zai", Model: "zai-free", PeakDemoted: true},
	}
	if pinHoldThroughBench(&chatRequest{}, gw, agent, pin, demoted) {
		t.Fatal("a peak-demoted pin is an ordering policy, not a transient bench — must migrate")
	}

	cooling := []routing.UpstreamTarget{
		{Provider: "zai", Model: "zai-free", Cooling: true, CoolKey: "opencode:zai:zai-free"},
	}
	if !pinHoldThroughBench(&chatRequest{}, gw, agent, pin, cooling) {
		t.Fatal("a Cooling target must still hold the pin (pre-existing behavior)")
	}
}

// TestApplyStickyRouting_PeakDemotedPinMigrates pins the end-to-end sticky
// rule (RED-first): a pinned target that peak-demotion moved behind the
// fallback is never promoted to the front — the pin migrates to the
// fallback and stays (both for plain sticky agents and cache-aware force
// agents; the demotion outlives any single cache window).
func TestApplyStickyRouting_PeakDemotedPinMigrates(t *testing.T) {
	req := &chatRequest{ModelName: "opencode", Payload: map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "first turn"}},
	}}
	key := routing.SessionKeyForSubject("", "opencode", "", "first turn")
	demotedTargets := func() []routing.UpstreamTarget {
		return []routing.UpstreamTarget{
			{Provider: "deepseek", Model: "deepseek-free", AccountName: "acct-b"},
			{Provider: "zai", Model: "zai-free", PeakDemoted: true},
		}
	}

	t.Run("plain sticky agent migrates", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger:     testLog(t),
			AgentState: routing.NewAgentStateWithConfig(testLog(t), nil, nil, nil),
		}
		gw.SessionRouter = gw.AgentState.SessionRouter
		gw.SessionRouter.Pin(key, "zai", "zai-free", "acct-a", 0)
		agent := config.AgentConfig{Strategy: "sticky"}

		out := applyStickyRouting(req, gw, agent, demotedTargets(), resolveStickyPin(req, gw), true)
		if out[0].Provider != "deepseek" {
			t.Fatalf("the demoted pinned target must not be promoted to front, got %+v", out[0])
		}
		state, _ := gw.SessionRouter.Lookup(key)
		if state.Provider != "deepseek" || state.Account != "acct-b" {
			t.Fatalf("a peak-demoted pin must migrate and stay, got %+v", state)
		}
	})

	t.Run("cache-aware force migrates too", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger:     testLog(t),
			AgentState: routing.NewAgentStateWithConfig(testLog(t), nil, nil, nil),
		}
		gw.SessionRouter = gw.AgentState.SessionRouter
		gw.SessionRouter.Pin(key, "zai", "zai-free", "acct-a", 0)
		agent := config.AgentConfig{Strategy: "sticky", CacheAware: config.CacheAwareForce}

		out := applyStickyRouting(req, gw, agent, demotedTargets(), resolveStickyPin(req, gw), true)
		if out[0].Provider != "deepseek" {
			t.Fatalf("force must not promote a demoted target, got %+v", out[0])
		}
		if state, _ := gw.SessionRouter.Lookup(key); state.Provider != "deepseek" {
			t.Fatalf("force must migrate a peak-demoted pin (not hold), got %+v", state)
		}
	})

	t.Run("a resolution-failed same-provider landing keeps the pin", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Logger:     testLog(t),
			AgentState: routing.NewAgentStateWithConfig(testLog(t), nil, nil, nil),
		}
		gw.SessionRouter = gw.AgentState.SessionRouter
		gw.SessionRouter.Pin(key, "zai", "zai-free", "acct-a", 0)
		agent := config.AgentConfig{Strategy: "sticky"}

		// Sole peak provider, both models demoted, and the head model's
		// account resolution failed: the pin must keep acct-a rather than
		// be wiped to "" — the session returns to the pinned account once
		// resolution recovers (promoteOnFrontDrift rule, same-provider
		// scope).
		targets := []routing.UpstreamTarget{
			{Provider: "zai", Model: "glm-4.7", PeakDemoted: true},
			{Provider: "zai", Model: "zai-free", PeakDemoted: true},
		}
		applyStickyRouting(req, gw, agent, targets, resolveStickyPin(req, gw), true)
		if state, ok := gw.SessionRouter.Lookup(key); !ok || state.Provider != "zai" || state.Model != "zai-free" || state.Account != "acct-a" {
			t.Fatalf("an empty-account same-provider landing must not wipe the pin, got %+v, %v", state, ok)
		}
	})
}
