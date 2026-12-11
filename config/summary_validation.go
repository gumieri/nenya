package config

// SummaryValidationConfig is the governance knob behind engine-summary
// validation (Gateway Hardening II 06d4cf8a): locally generated summary
// output (bouncer, window compaction, context-limit retry) is validated for
// structural shape/termination/truncation before it may replace conversation
// history; a failed check retries the engine a bounded number of times and
// then fails closed at the call site.
type SummaryValidationConfig struct {
	// Enabled switches the validator on (default true). Disabled, each site
	// makes its single engine call and ships the output unvalidated.
	Enabled *bool `json:"enabled,omitempty"`
	// MaxAttempts is the total engine invocations per summarization when the
	// output keeps failing validation (default 2: one retry). Values above 5
	// are clamped; zero or negative selects the default.
	MaxAttempts *int `json:"max_attempts,omitempty"`
}

// EffectiveEnabled reports whether summary validation runs. Nil-safe.
func (c *SummaryValidationConfig) EffectiveEnabled() bool {
	if c == nil || c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

// EffectiveMaxAttempts returns the bounded engine-attempt budget, clamped to
// [1, 5] with the 2 default. Nil-safe.
func (c *SummaryValidationConfig) EffectiveMaxAttempts() int {
	if c == nil || c.MaxAttempts == nil || *c.MaxAttempts <= 0 {
		return 2
	}
	if *c.MaxAttempts > 5 {
		return 5
	}
	return *c.MaxAttempts
}
