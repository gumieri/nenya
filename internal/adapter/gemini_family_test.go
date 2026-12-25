package adapter

import (
	"testing"
)

// NENYA-495 pin (round-1 MINOR fold): the ADAPTER layer's Gemini family
// predicates answer identically to the providers layer — they delegate to
// the single source in internal/util instead of carrying duplicated (and
// diverged) logic. The pre-fix adapter copy of IsGemini35OrNewer missed
// gemini-helium while the providers layer (post-alignment) included it.
func TestAdapterGeminiFamilyPredicatesAgree(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model     string
		threeOnly bool // the narrow gemini-3 prefix family (IsGemini3OrNewer)
		gemini35  bool // the ID-forwarding family (IsGemini35OrNewer)
	}{
		{"gemini-3-pro", true, false},
		{"gemini-3.5-pro", true, true},
		{"gemini-4-flash", false, true},
		{"gemini-helium", false, true}, // RED pre-fold: the adapter copy missed helium
		{"gemini-2.5-pro", false, false},
		{"gpt-4o", false, false},
	}
	for _, tc := range cases {
		if got := isGemini3OrNewer(tc.model); got != tc.threeOnly {
			t.Errorf("gemini-3-only family (%q) = %v, want %v", tc.model, got, tc.threeOnly)
		}
		if got := isGemini35OrNewer(tc.model); got != tc.gemini35 {
			t.Errorf("gemini-3.5-or-newer (%q) = %v, want %v", tc.model, got, tc.gemini35)
		}
	}
}
