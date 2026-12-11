package config

import "testing"

// TestRegistry_Anthropic1hRates pins the published 1h tier on every
// rate-carded Anthropic model (47a3eff0): the explicit 1h rate is exactly
// 1.6x the 5m write rate (published pricing: 5m = 1.25x base input,
// 1h = 2x base input). A card with a write rate but no 1h rate would
// silently fall back to the derivation — legal but no longer the
// documented tier.
func TestRegistry_Anthropic1hRates(t *testing.T) {
	n := 0
	for id, m := range ModelRegistry {
		if m.Pricing.CacheWriteCostPer1M == 0 {
			continue
		}
		n++
		want := m.Pricing.CacheWriteCostPer1M * 1.6
		got := m.Pricing.CacheWrite1hCostPer1M
		if got <= 0 {
			t.Errorf("%s: write rate %v but no explicit 1h rate (want %v)", id, m.Pricing.CacheWriteCostPer1M, want)
			continue
		}
		if diff := got - want; diff > 1e-9 || diff < -1e-9 {
			t.Errorf("%s: 1h rate %v, want 1.6x write (%v)", id, got, want)
		}
	}
	if n == 0 {
		t.Fatal("fixture: no rate-carded models in the registry")
	}
}
