package config_test

import (
	"math"
	"testing"

	"github.com/nenya/config"
)

// TestRegistryGLMCachedInputPricing pins the GLM-5.3 cached-input rates
// (RED-first): without them, cached input bills at the miss rate — ≈5x the
// real spend at a 97% hit ratio — silently overstating /statsz totals and
// nenya_cost_micro_usd_total. Rates verified against docs.z.ai pricing on
// 2026-12-17: glm-5.3-flash input $0.15/M, cached $0.03/M, output $0.50/M;
// glm-5.3 input $1.40/M, cached $0.26/M, output $4.40/M; cache writes free.
// These are API prices — on a Coding Plan subscription they proxy quota
// share, not a bill (docs/COST_MODEL.md).
func TestRegistryGLMCachedInputPricing(t *testing.T) {
	const eps = 1e-9
	cases := []struct {
		model  string
		cached float64
	}{
		{"glm-5.3-flash", 0.03},
		{"glm-5.3", 0.26},
	}
	for _, tc := range cases {
		entry, ok := config.ModelRegistry[tc.model]
		if !ok {
			t.Fatalf("%s missing from ModelRegistry", tc.model)
		}
		if entry.Pricing.InputCostPer1M == 0 || entry.Pricing.OutputCostPer1M == 0 {
			t.Errorf("%s must keep its standard baseline rates", tc.model)
		}
		if math.Abs(entry.Pricing.CachedInputCostPer1M-tc.cached) > eps {
			t.Errorf("%s CachedInputCostPer1M = %v, want %v", tc.model, entry.Pricing.CachedInputCostPer1M, tc.cached)
		}
	}
}
