package config

import "testing"

// NENYA-490 pins: plan_groups fail closed on shapes that would never match
// or pollute the cooldown key space.

func make64x() string {
	b := make([]byte, 64)
	for i := range b {
		b[i] = 'a'
	}
	return string(b)
}

func TestValidPlanGroupID(t *testing.T) {
	for _, ok := range []string{"plan-gold", "Plan_Gold.2", "a", make64x()} {
		if !validPlanGroupID(ok) {
			t.Fatalf("validPlanGroupID(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "has space", "slash/one", "colon:one", make64x() + "x"} {
		if validPlanGroupID(bad) {
			t.Fatalf("validPlanGroupID(%q) = true, want false", bad)
		}
	}
}
