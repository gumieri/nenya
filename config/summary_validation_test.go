package config

import "testing"

// Gateway Hardening II (work item 06d4cf8a): the summary-validation policy
// defaults (enabled, bounded retries) and the clamp envelope.

func TestSummaryValidationEffectiveDefaults(t *testing.T) {
	var nilSection *SummaryValidationConfig
	if !nilSection.EffectiveEnabled() {
		t.Fatalf("a nil section must default to enabled")
	}
	if got := nilSection.EffectiveMaxAttempts(); got != 2 {
		t.Fatalf("EffectiveMaxAttempts() = %d, want the default 2", got)
	}
	empty := &SummaryValidationConfig{}
	if !empty.EffectiveEnabled() || empty.EffectiveMaxAttempts() != 2 {
		t.Fatalf("empty section = enabled=%v attempts=%d, want enabled=true attempts=2",
			empty.EffectiveEnabled(), empty.EffectiveMaxAttempts())
	}
}

func TestSummaryValidationEffectiveClamps(t *testing.T) {
	off := &SummaryValidationConfig{Enabled: PtrTo(false)}
	if off.EffectiveEnabled() {
		t.Fatalf("explicit enabled=false must win")
	}
	if got := off.EffectiveMaxAttempts(); got != 2 {
		t.Fatalf("disabled section attempts = %d, want the default 2 (validation off, single attempt)", got)
	}
	zero := &SummaryValidationConfig{MaxAttempts: PtrTo(0)}
	if got := zero.EffectiveMaxAttempts(); got != 2 {
		t.Fatalf("max_attempts=0 → %d, want the default 2", got)
	}
	neg := &SummaryValidationConfig{MaxAttempts: PtrTo(-3)}
	if got := neg.EffectiveMaxAttempts(); got != 2 {
		t.Fatalf("max_attempts=-3 → %d, want the default 2", got)
	}
	big := &SummaryValidationConfig{MaxAttempts: PtrTo(9)}
	if got := big.EffectiveMaxAttempts(); got != 5 {
		t.Fatalf("max_attempts=9 → %d, want the clamp at 5", got)
	}
	one := &SummaryValidationConfig{MaxAttempts: PtrTo(1)}
	if got := one.EffectiveMaxAttempts(); got != 1 {
		t.Fatalf("max_attempts=1 → %d, want 1 (validation on, no retry)", got)
	}
}
