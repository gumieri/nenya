package auth

import (
	"sync"
	"testing"
	"time"
)

// TestKeyUsageTracker_RPMWindow verifies the fixed one-minute window: N
// requests pass, the N+1th is denied, and the window resets.
func TestKeyUsageTracker_RPMWindow(t *testing.T) {
	now := time.Now()
	tr := NewKeyUsageTracker(func() time.Time { return now })

	for i := 0; i < 3; i++ {
		if !tr.AllowRequest("k", 3) {
			t.Fatalf("request %d denied within window", i+1)
		}
	}
	if tr.AllowRequest("k", 3) {
		t.Fatal("request 4 should be denied at rpm=3")
	}

	now = now.Add(61 * time.Second)
	if !tr.AllowRequest("k", 3) {
		t.Fatal("window should reset after a minute")
	}
}

// TestKeyUsageTracker_RPMDisabled verifies 0 means unlimited.
func TestKeyUsageTracker_RPMDisabled(t *testing.T) {
	tr := NewKeyUsageTracker(nil)
	for i := 0; i < 1000; i++ {
		if !tr.AllowRequest("k", 0) {
			t.Fatal("unlimited key must never be denied")
		}
	}
}

// TestKeyUsageTracker_DailyBudget verifies daily charging and UTC-day
// rollover.
func TestKeyUsageTracker_DailyBudget(t *testing.T) {
	now := time.Date(2026, 9, 17, 10, 0, 0, 0, time.UTC)
	tr := NewKeyUsageTracker(func() time.Time { return now })

	if !tr.ChargeKeyTokens("k", 1000, 600) {
		t.Fatal("first charge should fit")
	}
	if tr.ChargeKeyTokens("k", 1000, 500) {
		t.Fatal("charge exceeding budget must be denied")
	}
	// Denied charge must not consume budget: 400 still fits.
	if !tr.ChargeKeyTokens("k", 1000, 400) {
		t.Fatal("400 should fit in remaining 400")
	}
	if tr.ChargeKeyTokens("k", 1000, 1) {
		t.Fatal("budget exhausted")
	}

	now = now.Add(24 * time.Hour)
	if !tr.ChargeKeyTokens("k", 1000, 1000) {
		t.Fatal("new UTC day should reset the budget")
	}
}

// TestKeyUsageTracker_ProviderTiers verifies the NENYA-20 tier semantics:
// a provider budget denies "fill" keys once exhausted while "always" keys
// keep being served (charging into exhaustion).
func TestKeyUsageTracker_ProviderTiers(t *testing.T) {
	tr := NewKeyUsageTracker(nil)

	if !tr.AllowProviderTokens("prov", "fill", 1000, 800) {
		t.Fatal("fill within headroom should pass")
	}
	if tr.AllowProviderTokens("prov", "fill", 1000, 300) {
		t.Fatal("fill must be denied when exhausted")
	}
	if !tr.AllowProviderTokens("prov", "always", 1000, 5000) {
		t.Fatal("always tier must be served despite exhaustion")
	}
}

// TestKeyUsageTracker_Concurrent exercises concurrent access for the race
// detector (run with -race).
func TestKeyUsageTracker_Concurrent(t *testing.T) {
	tr := NewKeyUsageTracker(nil)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			tr.AllowRequest("k", 100000)
			tr.ChargeKeyTokens("k", 1<<30, 1)
			tr.AllowProviderTokens("p", "fill", 1<<30, 1)
			tr.Snapshot()
		}(i)
	}
	wg.Wait()
}

// TestKeyUsageTracker_DailyOutputBudget pins the per-identity OUTPUT daily
// ceiling (issue 72939dae slice 2): the reservation mirrors ChargeKeyTokens
// semantics — fits, denial consumes nothing, new UTC day resets, unlimited
// when the budget is unset — but against a SEPARATE counter so an identity
// total-token budget and an output ceiling cannot consume each other.
// RED recorded as symbol-absent: ChargeKeyOutputTokens did not exist when
// this pin was written (disclosed RED mode).
func TestKeyUsageTracker_DailyOutputBudget(t *testing.T) {
	now := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	tr := NewKeyUsageTracker(func() time.Time { return now })

	if !tr.ChargeKeyOutputTokens("k", 1000, 600) {
		t.Fatal("first output reservation should fit")
	}
	if tr.ChargeKeyOutputTokens("k", 1000, 500) {
		t.Fatal("output reservation exceeding the ceiling must be denied")
	}
	// Denied charge must not consume the output budget: 400 still fits.
	if !tr.ChargeKeyOutputTokens("k", 1000, 400) {
		t.Fatal("400 should fit in remaining 400")
	}
	if tr.ChargeKeyOutputTokens("k", 1000, 1) {
		t.Fatal("output ceiling exhausted")
	}
	// The output counter must be independent of the total-token counter:
	// a full total budget must not block output, and vice versa.
	if !tr.ChargeKeyTokens("k", 1000, 1000) {
		t.Fatal("total-token budget must be a separate counter")
	}
	now = now.Add(24 * time.Hour)
	if !tr.ChargeKeyOutputTokens("k", 1000, 1000) {
		t.Fatal("new UTC day should reset the output ceiling")
	}
	// Unlimited semantics: unset budget (0) and non-positive tokens allow.
	if !tr.ChargeKeyOutputTokens("k", 0, 1<<30) {
		t.Fatal("unset daily output ceiling must be unlimited")
	}
	if !tr.ChargeKeyOutputTokens("k", 1000, 0) {
		t.Fatal("non-positive reservation must be a no-op allow")
	}
	// Round-1 MINOR-1: the output counter must be operator-visible in the
	// snapshot (/statsz) — a ceiling whose denials cannot be observed
	// cannot be debugged. RED behavioral: the snapshot lacks day_output
	// pre-fix.
	snap := tr.Snapshot()
	keysSnap, ok := snap["keys"].(map[string]interface{})["k"].(map[string]int)
	if !ok {
		t.Fatal("snapshot must expose per-key entries")
	}
	if keysSnap["day_output"] != 1000 {
		t.Fatalf("snapshot day_output = %d, want 1000 (600+400 fit; the rolled day recharged 1000)", keysSnap["day_output"])
	}
}
