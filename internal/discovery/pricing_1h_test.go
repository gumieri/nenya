package discovery

import "testing"

// TestPricingEntry_CalculateCostCacheWrite1h pins the 1h-TTL write rate
// (47a3eff0): the 1h write subset prices at the 1h rate while the 5m
// subset prices at the write rate. Explicit rates are peak-independent
// (mirroring the 5m write rate); the derived fallback is not (it keys
// off the window-selected input rate — see TestCacheWrite1hDerivedRate).
func TestPricingEntry_CalculateCostCacheWrite1h(t *testing.T) {
	entry := PricingEntry{
		InputCostPer1M:        3.0,
		OutputCostPer1M:       15.0,
		CacheWriteCostPer1M:   3.75,
		CacheWrite1hCostPer1M: 6.0,
	}
	// input 1000 = cached 200 + write-5m 300 + write-1h 100 + uncached 400;
	// output 50. The 1h rate is the published Anthropic tier (2x base
	// input). Expected: (200*3 + 300*3.75 + 100*6 + 400*3 + 50*15)/1M.
	want := (200*3.0 + 300*3.75 + 100*6.0 + 400*3.0 + 50*15.0) / 1_000_000
	got := entry.CalculateCost(PricingUsage{
		Input:             1000,
		CachedInput:       200,
		CacheWriteInput:   300,
		CacheWrite1hInput: 100,
		Output:            50,
	})
	if got != want {
		t.Fatalf("cost = %v, want %v (the 1h subset must price at the 1h rate)", got, want)
	}
	// A mutation guard by arithmetic: pricing the 1h subset at the write
	// rate yields a different total (the 1h-as-5m mutation is visible).
	legacy := (200*3.0 + 400*3.75 + 100*3.0 + 400*3.0 + 50*15.0) / 1_000_000
	if legacy == want {
		t.Fatal("fixture: the 1h-rate distinction is invisible (rates equal)")
	}
}

// TestCacheWrite1hDerivedRate pins the derived fallback: a card with a
// DECLARED 5m write rate bills 1h writes at 1.6x that rate (published
// Anthropic pricing: 5m write = 1.25x input, 1h = 2x input, so
// 1h = 1.6x the declared 5m rate), and a card without a write rate
// bills 1h writes at 2x the input rate.
func TestCacheWrite1hDerivedRate(t *testing.T) {
	entry := PricingEntry{InputCostPer1M: 4.0, CacheWriteCostPer1M: 5.0}
	// 1h 100 at the derived 1.6x-write rate (8) vs at the write rate (5):
	// input 200 = write 100 + 1h 100.
	got := entry.CalculateCost(PricingUsage{Input: 200, CacheWriteInput: 100, CacheWrite1hInput: 100})
	want := (100*5.0 + 100*8.0) / 1_000_000
	if got != want {
		t.Fatalf("derived 1h rate cost = %v, want %v (1.6x the declared write rate)", got, want)
	}
	noWrite := PricingEntry{InputCostPer1M: 4.0}
	got = noWrite.CalculateCost(PricingUsage{Input: 200, CacheWriteInput: 100, CacheWrite1hInput: 100})
	want = (100*4.0 + 100*8.0) / 1_000_000
	if got != want {
		t.Fatalf("no-write-rate card 1h cost = %v, want %v (2x input)", got, want)
	}
}

// TestCacheWrite1hDisjointClamps pins the disjoint subset clamps: the
// 1h subset caps at the input remaining after reads and 5m writes, and
// negative counts clamp to zero — the TTL split can never double-bill.
func TestCacheWrite1hDisjointClamps(t *testing.T) {
	entry := PricingEntry{InputCostPer1M: 1.0, CacheWriteCostPer1M: 2.0, CacheWrite1hCostPer1M: 4.0}
	// 1h demands 500 but only 100 remain after reads and 5m writes.
	got := entry.CalculateCost(PricingUsage{Input: 300, CachedInput: 100, CacheWriteInput: 100, CacheWrite1hInput: 500})
	// (100*1 + 100*2 + 100*4 + 0*1)/1M — the 1h excess contributes nothing.
	want := (100*1.0 + 100*2.0 + 100*4.0) / 1_000_000
	if got != want {
		t.Fatalf("clamped cost = %v, want %v (the 1h subset must cap at the remainder)", got, want)
	}
	got = entry.CalculateCost(PricingUsage{Input: 100, CacheWriteInput: -50, CacheWrite1hInput: -25})
	want = (100 * 1.0) / 1_000_000
	if got != want {
		t.Fatalf("negative clamps cost = %v, want %v", got, want)
	}
}
