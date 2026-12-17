package discovery

import (
	"math"
	"testing"

	"github.com/nenya/config"
)

// TestGLMCachedRateBillsCachedShare pins the billing behavior end-to-end
// through the registry's pricing override (NENYA-469, RED-first): a 97%
// cache-hit request must bill the cached share at CachedInputCostPer1M and
// only the misses at the input rate. With the cached rate missing, the
// whole input bills at the miss rate — glm-5.3-flash would overstate
// $0.1500 vs the true $0.0336 per 1M input tokens at 97% hits (≈4.5x).
func TestGLMCachedRateBillsCachedShare(t *testing.T) {
	const eps = 1e-9
	cases := []struct {
		model string
		want  float64 // USD for 1M input tokens, 970k of them cache hits
	}{
		// 0.97 * $0.03 + 0.03 * $0.15
		{"glm-5.3-flash", 0.97*0.03 + 0.03*0.15},
		// 0.97 * $0.26 + 0.03 * $1.40
		{"glm-5.3", 0.97*0.26 + 0.03*1.4},
	}
	for _, tc := range cases {
		entry, ok := config.ModelRegistry[tc.model]
		if !ok {
			t.Fatalf("%s missing from ModelRegistry", tc.model)
		}
		card := pricingEntryFromOverride(entry.Pricing)
		got := card.CalculateCost(PricingUsage{Input: 1_000_000, CachedInput: 970_000})
		if math.Abs(got-tc.want) > eps {
			t.Errorf("%s: 97%%-cached 1M input cost = %v, want %v (cached share must bill at the cached rate)", tc.model, got, tc.want)
		}
	}
}
