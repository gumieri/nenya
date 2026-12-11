package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/billing"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

// TestPricingUsagePeakWindow verifies the peak flag resolves from the
// provider's peak window at the recording instant (UTC), and that a missing
// provider is never peak.
func TestPricingUsagePeakWindow(t *testing.T) {
	provider := &config.Provider{
		Name:        "deepseek",
		PeakWindows: []config.PeakWindow{{Start: "01:00", End: "04:00", WeekdaysOnly: true}, {Start: "06:00", End: "10:00", WeekdaysOnly: true}},
	}
	gw := &gateway.NenyaGateway{Providers: map[string]*config.Provider{"deepseek": provider}}
	target := routing.UpstreamTarget{Provider: "deepseek", Model: "deepseek-flash"}

	peakTime := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)
	offPeakTime := time.Date(2026, 10, 2, 20, 0, 0, 0, time.UTC)

	if u := pricingUsage(gw, target, 1000, 400, 0, 0, 200, peakTime); !u.Peak {
		t.Error("08:00 UTC must resolve peak")
	}
	if u := pricingUsage(gw, target, 1000, 400, 0, 0, 200, offPeakTime); u.Peak {
		t.Error("20:00 UTC must be off-peak")
	}
	u := pricingUsage(gw, target, 1000, 400, 0, 0, 200, peakTime)
	if u.Input != 1000 || u.CachedInput != 400 || u.Output != 200 {
		t.Errorf("usage fields = %+v", u)
	}

	// Missing provider entry: never peak, usage still carried.
	missing := routing.UpstreamTarget{Provider: "unknown", Model: "m"}
	if u := pricingUsage(gw, missing, 10, 0, 0, 0, 5, peakTime); u.Peak {
		t.Error("missing provider must never be peak")
	}
}

// TestRecordCostAndBilling_PeakAndCached exercises the full buffered path:
// window selection (always-peak provider vs window-less provider) and the
// cached-input discount on the DeepSeek-style usage decomposition.
func TestRecordCostAndBilling_PeakAndCached(t *testing.T) {
	deepseekPricing := &discovery.PricingEntry{
		InputCostPer1M:       0.15,
		OutputCostPer1M:      0.60,
		PeakInputCostPer1M:   0.30,
		PeakOutputCostPer1M:  1.20,
		CachedInputCostPer1M: 0.05,
	}
	newGW := func(window []config.PeakWindow) *gateway.NenyaGateway {
		catalog := discovery.NewModelCatalog()
		catalog.Add(discovery.DiscoveredModel{ID: "deepseek-flash", Provider: "deepseek", Pricing: deepseekPricing})
		return &gateway.NenyaGateway{
			Providers:    map[string]*config.Provider{"deepseek": {Name: "deepseek", PeakWindows: window}},
			ModelCatalog: catalog,
			CostTracker:  infra.NewCostTracker(),
		}
	}
	target := routing.UpstreamTarget{Provider: "deepseek", Model: "deepseek-flash"}
	ctx := context.Background()

	// Peak: 1M input (no cache) at the peak input rate.
	gwPeak := newGW([]config.PeakWindow{{Start: "00:00", End: "23:59"}})
	recordCostAndBilling(ctx, gwPeak, target, "", 1_000_000, 0, 0, 0, 0)
	if got := gwPeak.CostTracker.GetCostMicroUSD("deepseek-flash"); got != 300_000 {
		t.Errorf("peak cost = %d microUSD, want 300000", got)
	}

	// Off-peak (window-less provider): same load at the standard rate — 2x cheaper.
	gwOff := newGW(nil)
	recordCostAndBilling(ctx, gwOff, target, "", 1_000_000, 0, 0, 0, 0)
	if got := gwOff.CostTracker.GetCostMicroUSD("deepseek-flash"); got != 150_000 {
		t.Errorf("off-peak cost = %d microUSD, want 150000", got)
	}

	// Cached half the input off-peak: cheaper than the same uncached load.
	gwCached := newGW(nil)
	recordCostAndBilling(ctx, gwCached, target, "", 1_000_000, 500_000, 0, 0, 1_000_000)
	if got := gwCached.CostTracker.GetCostMicroUSD("deepseek-flash"); got != 700_000 {
		t.Errorf("cached cost = %d microUSD, want 700000", got)
	}
	gwUncached := newGW(nil)
	recordCostAndBilling(ctx, gwUncached, target, "", 1_000_000, 0, 0, 0, 1_000_000)
	if got := gwUncached.CostTracker.GetCostMicroUSD("deepseek-flash"); got != 750_000 {
		t.Errorf("uncached cost = %d microUSD, want 750000", got)
	}
}

// TestRecordNonStreamingUsage_CacheReadThreading pins the third-party-gateway
// shape: an input total under the OpenAI key name together with the native
// cache field names and no cache decomposition is read with Anthropic input
// semantics, so the cache read is folded into the input total and becomes the
// cached subset. (The adapter's own conversion emits the OpenAI decomposition,
// which is not folded.)
func TestRecordNonStreamingUsage_CacheReadThreading(t *testing.T) {
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: "m", Provider: "p", Pricing: &discovery.PricingEntry{
		InputCostPer1M: 1.0, OutputCostPer1M: 0.0, CachedInputCostPer1M: 0.10,
	}})
	gw := &gateway.NenyaGateway{
		Providers:    map[string]*config.Provider{"p": {Name: "p"}},
		ModelCatalog: catalog,
		CostTracker:  infra.NewCostTracker(),
	}
	target := routing.UpstreamTarget{Provider: "p", Model: "m"}
	// Anthropic-style: input_tokens=900_000 excludes 100_000 cache reads.
	usage := map[string]interface{}{
		"prompt_tokens":           900_000.0,
		"completion_tokens":       0.0,
		"total_tokens":            900_000.0,
		"cache_read_input_tokens": 100_000.0,
	}
	recordNonStreamingUsage(context.Background(), gw, target, "agent", "", usage)
	// billed input = 1_000_000: 100k cached at 0.10 (0.01) + 900k at 1.0 (0.90) = 0.91
	if got := gw.CostTracker.GetCostMicroUSD("m"); got != 910_000 {
		t.Errorf("cost = %d microUSD, want 910000", got)
	}
}

// TestCostModelStats verifies /statsz explains a cost total: provider peak
// windows and per-model rate cards.
func TestCostModelStats(t *testing.T) {
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: "deepseek-flash", Provider: "deepseek", Pricing: &discovery.PricingEntry{
		InputCostPer1M: 0.15, OutputCostPer1M: 0.60,
		PeakInputCostPer1M: 0.30, PeakOutputCostPer1M: 1.20, CachedInputCostPer1M: 0.003, Currency: "USD",
	}})
	gw := &gateway.NenyaGateway{
		Providers: map[string]*config.Provider{"deepseek": {
			Name:        "deepseek",
			PeakWindows: []config.PeakWindow{{Start: "01:00", End: "04:00", WeekdaysOnly: true}},
		}},
		ModelCatalog: catalog,
	}
	out := costModelStats(gw)
	windows, _ := out["peak_windows"].(map[string]interface{})
	if _, ok := windows["deepseek"]; !ok {
		t.Errorf("peak windows missing: %+v", out)
	}
	models, _ := out["models"].(map[string]interface{})
	m, ok := models["deepseek-flash"].(map[string]interface{})
	if !ok {
		t.Fatalf("model rate card missing: %+v", models)
	}
	if m["cached_input_cost_per_1m"] != 0.003 {
		t.Errorf("cached rate = %v", m["cached_input_cost_per_1m"])
	}
	// Nil-safe on a gateway without a catalog.
	if got := costModelStats(&gateway.NenyaGateway{}); got == nil {
		t.Error("expected non-nil stats")
	}
}

// TestPricingUsage_CarriesTTLWriteSplit pins the buffered TTL threading
// (47a3eff0 slice 2): pricingUsage maps the disjoint per-TTL subsets onto
// the cost-model usage — the 5m subset and the 1h subset arrive disjoint
// (the caller subtracts the 1h subset from the write total).
func TestPricingUsage_CarriesTTLWriteSplit(t *testing.T) {
	provider := &config.Provider{Name: "deepseek"}
	gw := &gateway.NenyaGateway{Providers: map[string]*config.Provider{"deepseek": provider}}
	target := routing.UpstreamTarget{Provider: "deepseek", Model: "deepseek-flash"}
	u := pricingUsage(gw, target, 1000, 400, 300, 100, 200, time.Now())
	if u.CacheWriteInput != 300 || u.CacheWrite1hInput != 100 {
		t.Fatalf("TTL write split = (%d, %d), want (300, 100)", u.CacheWriteInput, u.CacheWrite1hInput)
	}
}

// TestStreamAccumulator_AdvanceCacheWrite1h pins the streaming 1h
// high-water: the UsageData TTL fields are cumulative per chunk (state,
// not delta), so the accumulator bills the maximum ever reported and a
// smaller later restatement never lowers it.
func TestStreamAccumulator_AdvanceCacheWrite1h(t *testing.T) {
	acc := &streamCostAccumulator{}
	acc.advanceCacheWrite1h(0)
	if acc.CacheWrite1h != 0 {
		t.Fatalf("zero state advanced %d", acc.CacheWrite1h)
	}
	acc.advanceCacheWrite1h(100)
	if acc.CacheWrite1h != 100 {
		t.Fatalf("first state: 1h = %d, want 100", acc.CacheWrite1h)
	}
	acc.advanceCacheWrite1h(60) // a later restatement below the high-water
	if acc.CacheWrite1h != 100 {
		t.Fatalf("high-water: 1h = %d, want 100 (restatement must not lower)", acc.CacheWrite1h)
	}
	acc.advanceCacheWrite1h(250)
	if acc.CacheWrite1h != 250 {
		t.Fatalf("growth: 1h = %d, want 250 (delta +150)", acc.CacheWrite1h)
	}
}

// TestRecordCostAndBilling_1hSplitPriced pins the buffered end-to-end
// pricing: the 1h subset bills at the card's 1h rate while the 5m subset
// bills at the write rate — the disjoint split reaches CalculateCost.
func TestRecordCostAndBilling_1hSplitPriced(t *testing.T) {
	pricing := &discovery.PricingEntry{
		InputCostPer1M:        3.0,
		OutputCostPer1M:       15.0,
		CacheWriteCostPer1M:   3.75,
		CacheWrite1hCostPer1M: 6.0,
	}
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: "m1", Provider: "p1", Pricing: pricing})
	gw := &gateway.NenyaGateway{
		Providers:    map[string]*config.Provider{"p1": {Name: "p1"}},
		ModelCatalog: catalog,
		CostTracker:  infra.NewCostTracker(),
	}
	target := routing.UpstreamTarget{Provider: "p1", Model: "m1"}
	// 1M input: 5m write 400k + 1h write 100k + 500k uncached input.
	// 3.0*0.5 + 3.75*0.4 + 6.0*0.1 = 1.5 + 1.5 + 0.6 = 3.6 USD.
	recordCostAndBilling(context.Background(), gw, target, "", 1_000_000, 0, 500_000, 100_000, 0)
	if got := gw.CostTracker.GetCostMicroUSD("m1"); got != 3_600_000 {
		t.Fatalf("1h-split cost = %d microUSD, want 3600000", got)
	}
}

// TestRecordCostAndBilling_1hOnlyClaimsBillingRequest pins the guard
// extension (47a3eff0 round 1): a pathological 1h-only shape (zero input,
// output, cached reads, and flat write; a lone 1h subset) must still claim
// the billing request — the pre-fix guard dropped it entirely.
func TestRecordCostAndBilling_1hOnlyClaimsBillingRequest(t *testing.T) {
	pricing := &discovery.PricingEntry{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6.0}
	catalog := discovery.NewModelCatalog()
	catalog.Add(discovery.DiscoveredModel{ID: "m1", Provider: "p1", Pricing: pricing})
	tracker := billing.NewBillingTracker(nil, nil)
	gw := &gateway.NenyaGateway{
		Providers:      map[string]*config.Provider{"p1": {Name: "p1"}},
		ModelCatalog:   catalog,
		CostTracker:    infra.NewCostTracker(),
		BillingTracker: tracker,
	}
	target := routing.UpstreamTarget{Provider: "p1", Model: "m1"}
	recordCostAndBilling(context.Background(), gw, target, "", 0, 0, 0, 100, 0)
	if tracker.TotalRequests.Load() != 1 {
		t.Fatalf("billing requests = %d, want 1 (the 1h-only shape must claim)", tracker.TotalRequests.Load())
	}
}
