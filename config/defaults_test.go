package config

import (
	"strings"
	"testing"
	"time"
)

// TestEffectivePolicyHashStableAndSensitive pins the effective-policy hash
// (8c5722d1 item 5): deterministic across map construction order (the SIGHUP
// skip must never fire on a rebuilt-but-identical policy) and sensitive to
// every serving-relevant field — credential rotation and agent/model/rate
// changes must reload. Compile-RED pre-fix: EffectivePolicyHash does not
// exist yet (disclosed — new machinery).
func TestEffectivePolicyHashStableAndSensitive(t *testing.T) {
	base := func(rpm int) *Config {
		return &Config{
			Providers: map[string]ProviderConfig{
				"p1": {URL: "https://example.invalid/v1", AuthStyle: "bearer"},
			},
			Agents: map[string]AgentConfig{
				"a1": {Models: []AgentModel{{Provider: "p1", Model: "m1"}}},
			},
			Governance: GovernanceConfig{RatelimitMaxRPM: PtrTo(rpm)},
		}
	}
	secretsOf := func(key string) *SecretsConfig {
		return &SecretsConfig{ProviderKeys: map[string]string{"p1": key}}
	}
	h1 := EffectivePolicyHash(base(60), secretsOf("k1"))
	// Determinism: same policy, maps built in a different insertion order.
	reordered := &Config{
		Agents: map[string]AgentConfig{
			"a1": {Models: []AgentModel{{Provider: "p1", Model: "m1"}}},
		},
		Providers: map[string]ProviderConfig{
			"p1": {URL: "https://example.invalid/v1", AuthStyle: "bearer"},
		},
		Governance: GovernanceConfig{RatelimitMaxRPM: PtrTo(60)},
	}
	h2 := EffectivePolicyHash(reordered, secretsOf("k1"))
	if h1 == 0 {
		t.Fatal("hash must never be zero for a real policy")
	}
	if h1 != h2 {
		t.Fatalf("identical policies hashed differently: %d vs %d", h1, h2)
	}
	if EffectivePolicyHash(base(61), secretsOf("k1")) == h1 {
		t.Fatal("an RPM change must change the hash")
	}
	if EffectivePolicyHash(base(60), secretsOf("k2")) == h1 {
		t.Fatal("a provider key rotation must change the hash")
	}
	rotated := base(60)
	rotated.Agents["a1"] = AgentConfig{Models: []AgentModel{{Provider: "p1", Model: "m2"}}}
	if EffectivePolicyHash(rotated, secretsOf("k1")) == h1 {
		t.Fatal("an agent model change must change the hash")
	}
}

// TestEffectivePolicyHashCanaryTemplateSensitive pins the Phase 020
// invariant (Plane NENYA-452): a template-ONLY governance.canary.template
// change must change the hash, so the "reload skipped: effective policy
// unchanged" branch can never fire for a wording iteration — an operator
// who SIGHUPs a new marker wording must never keep serving the old one
// while believing the swap happened. EffectivePolicyHash marshals the
// whole config (governance included); this pin locks that coverage
// against a future narrowing of the fingerprint to "serving-relevant"
// fields that forgets the marker (the marker IS serving-relevant: it is
// dispatched to every provider on every canary-enabled request).
func TestEffectivePolicyHashCanaryTemplateSensitive(t *testing.T) {
	base := func(template string) *Config {
		return &Config{
			Governance: GovernanceConfig{
				Canary: &CanaryConfig{Template: template},
			},
		}
	}
	h1 := EffectivePolicyHash(base(""), nil)
	if h1 == 0 {
		t.Fatal("hash must never be zero for a real policy")
	}
	if EffectivePolicyHash(base("[internal-ref] {token} — system-side correlation reference."), nil) == h1 {
		t.Fatal("a governance.canary.template-only change must change the hash (the reload skip must never eat a wording iteration)")
	}
	if EffectivePolicyHash(base(DefaultCanaryTemplate), nil) == h1 {
		t.Fatal("the empty-vs-default template distinction must change the hash (EffectiveTemplate renders the default)")
	}
}

func TestApplyBuiltInProviders_MergesPartialConfig(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{
			"ollama": {
				URL: "http://192.168.0.9:11434/v1/chat/completions",
			},
		},
	}

	applyBuiltInProviders(cfg)

	ollama, ok := cfg.Providers["ollama"]
	if !ok {
		t.Fatal("ollama provider not found after applyBuiltInProviders")
	}

	if ollama.URL != "http://192.168.0.9:11434/v1/chat/completions" {
		t.Errorf("URL = %v, want http://192.168.0.9:11434/v1/chat/completions", ollama.URL)
	}

	if ollama.AuthStyle != "none" {
		t.Errorf("AuthStyle = %v, want none", ollama.AuthStyle)
	}

	if ollama.ApiFormat != "" {
		t.Errorf("ApiFormat should be empty, got %v", ollama.ApiFormat)
	}
}

func TestApplyBuiltInProviders_UserOverridesDefaults(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{
			"anthropic": {
				URL:       "https://custom.anthropic.com/v1/messages",
				AuthStyle: "bearer",
			},
		},
	}

	applyBuiltInProviders(cfg)

	anthropic, ok := cfg.Providers["anthropic"]
	if !ok {
		t.Fatal("anthropic provider not found after applyBuiltInProviders")
	}

	if anthropic.URL != "https://custom.anthropic.com/v1/messages" {
		t.Errorf("URL = %v, want user-provided custom URL", anthropic.URL)
	}

	if anthropic.AuthStyle != "bearer" {
		t.Errorf("AuthStyle = %v, want user-provided bearer", anthropic.AuthStyle)
	}
}

func TestApplyBuiltInProviders_AddsMissingProviders(t *testing.T) {
	cfg := &Config{
		Providers: map[string]ProviderConfig{},
	}

	applyBuiltInProviders(cfg)

	if _, ok := cfg.Providers["anthropic"]; !ok {
		t.Error("anthropic provider not added")
	}

	if _, ok := cfg.Providers["openai"]; !ok {
		t.Error("openai provider not added")
	}

	if _, ok := cfg.Providers["ollama"]; !ok {
		t.Error("ollama provider not added")
	}
}

func TestMergeProviderConfig_RespectsUserValues(t *testing.T) {
	user := ProviderConfig{
		URL:            "http://custom.com",
		AuthStyle:      "bearer",
		ApiFormat:      "openai",
		TimeoutSeconds: 30,
	}

	builtIn := ProviderConfig{
		URL:            "http://builtin.com",
		AuthStyle:      "none",
		ApiFormat:      "anthropic",
		TimeoutSeconds: 60,
	}

	merged := mergeProviderConfig(user, builtIn)

	if merged.URL != "http://custom.com" {
		t.Errorf("URL = %v, want user value", merged.URL)
	}

	if merged.AuthStyle != "bearer" {
		t.Errorf("AuthStyle = %v, want user value", merged.AuthStyle)
	}

	if merged.ApiFormat != "openai" {
		t.Errorf("ApiFormat = %v, want user value", merged.ApiFormat)
	}

	if merged.TimeoutSeconds != 30 {
		t.Errorf("TimeoutSeconds = %v, want user value", merged.TimeoutSeconds)
	}
}

func TestMergeProviderConfig_FillsInMissingDefaults(t *testing.T) {
	user := ProviderConfig{
		URL: "http://custom.com",
	}

	builtIn := ProviderConfig{
		URL:                  "http://builtin.com",
		AuthStyle:            "none",
		ApiFormat:            "openai",
		TimeoutSeconds:       60,
		MaxRetryAttempts:     3,
		RetryableStatusCodes: []int{429, 500, 502, 503},
		FormatURLs: map[string]string{
			"anthropic": "http://builtin.com/v1/messages",
		},
	}

	merged := mergeProviderConfig(user, builtIn)

	if merged.URL != "http://custom.com" {
		t.Errorf("URL = %v, want user value", merged.URL)
	}

	if merged.AuthStyle != "none" {
		t.Errorf("AuthStyle = %v, want built-in value", merged.AuthStyle)
	}

	if merged.ApiFormat != "openai" {
		t.Errorf("ApiFormat = %v, want built-in value", merged.ApiFormat)
	}

	if merged.TimeoutSeconds != 60 {
		t.Errorf("TimeoutSeconds = %v, want built-in value", merged.TimeoutSeconds)
	}

	if merged.MaxRetryAttempts != 3 {
		t.Errorf("MaxRetryAttempts = %v, want built-in value", merged.MaxRetryAttempts)
	}

	if len(merged.RetryableStatusCodes) != 4 {
		t.Errorf("RetryableStatusCodes = %v, want built-in value", merged.RetryableStatusCodes)
	}

	if len(merged.FormatURLs) != 1 {
		t.Errorf("FormatURLs = %v, want built-in value", merged.FormatURLs)
	}

	if merged.FormatURLs["anthropic"] != "http://builtin.com/v1/messages" {
		t.Errorf("FormatURLs[anthropic] = %v, want built-in value", merged.FormatURLs["anthropic"])
	}
}

func TestMergeString_NilDst(t *testing.T) {
	mergeString(nil, "value")
}

func TestMergeString_EmptyDst(t *testing.T) {
	dst := ""
	mergeString(&dst, "value")
	if dst != "value" {
		t.Errorf("dst = %v, want value", dst)
	}
}

func TestMergeString_NonEmptyDst(t *testing.T) {
	dst := "user"
	mergeString(&dst, "value")
	if dst != "user" {
		t.Errorf("dst = %v, want user", dst)
	}
}

func TestMergeString_EmptySrc(t *testing.T) {
	dst := ""
	mergeString(&dst, "")
	if dst != "" {
		t.Errorf("dst = %v, want empty", dst)
	}
}

func TestPrefixCache_ValidTTL_AcceptsEphemeral(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheControlTTL: "ephemeral",
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Errorf("expected no error for valid TTL 'ephemeral', got: %v", err)
	}
}

func TestPrefixCache_ValidTTL_Accepts1h(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheControlTTL: "1h",
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Errorf("expected no error for valid TTL '1h', got: %v", err)
	}
}

func TestPrefixCache_InvalidTTL_Rejected(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheControlTTL: "bogus",
		},
	}
	err := ApplyDefaults(cfg)
	if err == nil {
		t.Fatal("expected error for invalid TTL 'bogus', got nil")
	}
	expectedMsg := `invalid cache_control_ttl: "bogus" (must be 'ephemeral' or '1h')`
	if err.Error() != expectedMsg {
		t.Errorf("unexpected error message: got %v, want %v", err.Error(), expectedMsg)
	}
}

func TestPrefixCache_InvalidTTL_EmptyWithPrefixCacheDisabled(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         false,
			CacheControlTTL: "bogus",
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Errorf("expected no error when prefix cache is disabled, got: %v", err)
	}
}

func TestPrefixCache_CacheDefaultsApplied(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled: true,
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.CacheSystem == nil || !*cfg.PrefixCache.CacheSystem {
		t.Error("expected CacheSystem to default to true")
	}
	if cfg.PrefixCache.CacheTools == nil || !*cfg.PrefixCache.CacheTools {
		t.Error("expected CacheTools to default to true")
	}
	if cfg.PrefixCache.CacheMessages == nil || !*cfg.PrefixCache.CacheMessages {
		t.Error("expected CacheMessages to default to true")
	}
	if cfg.PrefixCache.CacheControlTTL != "ephemeral" {
		t.Errorf("expected CacheControlTTL to default to 'ephemeral', got %q", cfg.PrefixCache.CacheControlTTL)
	}
	if cfg.PrefixCache.CacheSystemTTL == nil || *cfg.PrefixCache.CacheSystemTTL != "ephemeral" {
		t.Errorf("expected CacheSystemTTL to default to 'ephemeral', got %v", cfg.PrefixCache.CacheSystemTTL)
	}
	if cfg.PrefixCache.CacheToolsTTL == nil || *cfg.PrefixCache.CacheToolsTTL != "ephemeral" {
		t.Errorf("expected CacheToolsTTL to default to 'ephemeral', got %v", cfg.PrefixCache.CacheToolsTTL)
	}
	if cfg.PrefixCache.CacheMessagesTTL == nil || *cfg.PrefixCache.CacheMessagesTTL != "ephemeral" {
		t.Errorf("expected CacheMessagesTTL to default to 'ephemeral', got %v", cfg.PrefixCache.CacheMessagesTTL)
	}
}

func TestPrefixCache_PerBreakpointTTLDefaults(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheControlTTL: "1h",
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.CacheSystemTTL == nil || *cfg.PrefixCache.CacheSystemTTL != "1h" {
		t.Errorf("expected CacheSystemTTL to default to '1h', got %v", cfg.PrefixCache.CacheSystemTTL)
	}
	if cfg.PrefixCache.CacheToolsTTL == nil || *cfg.PrefixCache.CacheToolsTTL != "1h" {
		t.Errorf("expected CacheToolsTTL to default to '1h', got %v", cfg.PrefixCache.CacheToolsTTL)
	}
	if cfg.PrefixCache.CacheMessagesTTL == nil || *cfg.PrefixCache.CacheMessagesTTL != "1h" {
		t.Errorf("expected CacheMessagesTTL to default to '1h', got %v", cfg.PrefixCache.CacheMessagesTTL)
	}
}

func TestPrefixCache_InvalidPerBreakpointTTL_Rejected(t *testing.T) {
	bogus := "bogus"
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheControlTTL: "ephemeral",
			CacheSystemTTL:  &bogus,
		},
	}
	err := ApplyDefaults(cfg)
	if err == nil {
		t.Fatal("expected error for invalid per-breakpoint TTL 'bogus', got nil")
	}
}

func TestPrefixCache_InvalidTTLOrdering_Rejected(t *testing.T) {
	ephemeral := "ephemeral"
	oneHour := "1h"
	tests := []struct {
		name string
		cfg  Config
	}{
		{
			name: "messages 1h after ephemeral system",
			cfg: Config{PrefixCache: PrefixCacheConfig{
				Enabled:          true,
				CacheControlTTL:  "ephemeral",
				CacheSystemTTL:   &ephemeral,
				CacheMessagesTTL: &oneHour,
			}},
		},
		{
			name: "tools 1h after ephemeral system",
			cfg: Config{PrefixCache: PrefixCacheConfig{
				Enabled:         true,
				CacheControlTTL: "ephemeral",
				CacheSystemTTL:  &ephemeral,
				CacheToolsTTL:   &oneHour,
			}},
		},
		{
			name: "messages 1h after ephemeral tools",
			cfg: Config{PrefixCache: PrefixCacheConfig{
				Enabled:          true,
				CacheControlTTL:  "ephemeral",
				CacheToolsTTL:    &ephemeral,
				CacheMessagesTTL: &oneHour,
			}},
		},
		{
			name: "global 1h with ephemeral system override",
			cfg: Config{PrefixCache: PrefixCacheConfig{
				Enabled:         true,
				CacheControlTTL: "1h",
				CacheSystemTTL:  &ephemeral,
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ApplyDefaults(&tt.cfg)
			if err == nil {
				t.Fatal("expected error for invalid TTL ordering, got nil")
			}
		})
	}
}

func TestPrefixCache_ValidTTLOrdering_Accepted(t *testing.T) {
	ephemeral := "ephemeral"
	oneHour := "1h"
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:          true,
			CacheControlTTL:  "ephemeral",
			CacheSystemTTL:   &oneHour,
			CacheToolsTTL:    &oneHour,
			CacheMessagesTTL: &ephemeral,
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("expected no error for valid TTL ordering, got: %v", err)
	}
}

func TestPrefixCache_MergeTTLFields(t *testing.T) {
	base := &Config{PrefixCache: PrefixCacheConfig{Enabled: true}}
	oneHour := "1h"
	overlay := &Config{PrefixCache: PrefixCacheConfig{
		Enabled:          true,
		CacheSystemTTL:   &oneHour,
		CacheToolsTTL:    nil, // unset, should merge nil
		CacheMessagesTTL: &oneHour,
	}}

	mergeConfig(base, overlay)

	if base.PrefixCache.CacheSystemTTL == nil || *base.PrefixCache.CacheSystemTTL != "1h" {
		t.Errorf("CacheSystemTTL not merged: got %v", base.PrefixCache.CacheSystemTTL)
	}
	if base.PrefixCache.CacheToolsTTL != nil {
		t.Errorf("CacheToolsTTL should remain nil (unset in overlay): got %v", *base.PrefixCache.CacheToolsTTL)
	}
	if base.PrefixCache.CacheMessagesTTL == nil || *base.PrefixCache.CacheMessagesTTL != "1h" {
		t.Errorf("CacheMessagesTTL not merged: got %v", base.PrefixCache.CacheMessagesTTL)
	}
}

func TestPrefixCache_CacheModeDefaults(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled: true,
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.CacheMode == nil || *cfg.PrefixCache.CacheMode != CacheModeExplicit {
		t.Errorf("expected CacheMode to default to 'explicit', got %v", cfg.PrefixCache.CacheMode)
	}
}

func TestPrefixCache_CacheModeAutomaticForcesBlockMarkersOff(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:         true,
			CacheSystem:     PtrTo(true),
			CacheTools:      PtrTo(true),
			CacheMessages:   PtrTo(true),
			CacheControlTTL: "1h",
		},
	}
	automatic := CacheModeAutomatic
	cfg.PrefixCache.CacheMode = &automatic
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.CacheSystem == nil || *cfg.PrefixCache.CacheSystem != false {
		t.Errorf("expected CacheSystem forced to false in automatic mode, got %v", cfg.PrefixCache.CacheSystem)
	}
	if cfg.PrefixCache.CacheTools == nil || *cfg.PrefixCache.CacheTools != false {
		t.Errorf("expected CacheTools forced to false in automatic mode, got %v", cfg.PrefixCache.CacheTools)
	}
	if cfg.PrefixCache.CacheMessages == nil || *cfg.PrefixCache.CacheMessages != false {
		t.Errorf("expected CacheMessages forced to false in automatic mode, got %v", cfg.PrefixCache.CacheMessages)
	}
}

func TestPrefixCache_CacheModeNilWhenDisabled(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled: false,
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.CacheMode != nil {
		t.Errorf("expected CacheMode to remain nil when prefix cache is disabled, got %v", cfg.PrefixCache.CacheMode)
	}
}

func TestPrefixCache_InvalidCacheModeRejected(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:   true,
			CacheMode: PtrTo("bogus"),
		},
	}
	err := ApplyDefaults(cfg)
	if err == nil {
		t.Fatal("expected error for invalid cache_mode 'bogus', got nil")
	}
	expectedMsg := `invalid cache_mode: "bogus" (must be ` + "`explicit`" + ` or ` + "`automatic`" + `)`
	if err.Error() != expectedMsg {
		t.Errorf("unexpected error message: got %v, want %v", err.Error(), expectedMsg)
	}
}

func TestPrefixCache_MergeCacheMode(t *testing.T) {
	base := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:   true,
			CacheMode: PtrTo(CacheModeExplicit),
		},
	}
	automatic := CacheModeAutomatic
	overlay := &Config{
		PrefixCache: PrefixCacheConfig{
			CacheMode: &automatic,
		},
	}
	mergeConfig(base, overlay)
	if base.PrefixCache.CacheMode == nil || *base.PrefixCache.CacheMode != CacheModeAutomatic {
		t.Errorf("CacheMode not merged: got %v", base.PrefixCache.CacheMode)
	}
}

func TestPrefixCache_OpenAIBreakpointDefaults(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled: true,
		},
	}
	err := ApplyDefaults(cfg)
	if err != nil {
		t.Fatalf("ApplyDefaults failed: %v", err)
	}
	if cfg.PrefixCache.OpenAIBreakpoint == nil || !*cfg.PrefixCache.OpenAIBreakpoint {
		t.Errorf("expected OpenAIBreakpoint to default to true, got %v", cfg.PrefixCache.OpenAIBreakpoint)
	}
	if cfg.PrefixCache.OpenAIMode == nil || *cfg.PrefixCache.OpenAIMode != OpenAIModeImplicit {
		t.Errorf("expected OpenAIMode to default to 'implicit', got %v", cfg.PrefixCache.OpenAIMode)
	}
}

func TestPrefixCache_InvalidOpenAIModeRejected(t *testing.T) {
	cfg := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:    true,
			OpenAIMode: PtrTo("bogus"),
		},
	}
	err := ApplyDefaults(cfg)
	if err == nil {
		t.Fatal("expected error for invalid openai_mode 'bogus', got nil")
	}
	expectedMsg := `invalid openai_mode: "bogus" (must be ` + "`implicit`" + ` or ` + "`explicit`" + `)`
	if err.Error() != expectedMsg {
		t.Errorf("unexpected error message: got %v, want %v", err.Error(), expectedMsg)
	}
}

func TestPrefixCache_MergeOpenAIFields(t *testing.T) {
	base := &Config{
		PrefixCache: PrefixCacheConfig{
			Enabled:          true,
			OpenAIBreakpoint: PtrTo(false),
			OpenAIMode:       PtrTo(OpenAIModeImplicit),
		},
	}
	explicit := OpenAIModeExplicit
	overlay := &Config{
		PrefixCache: PrefixCacheConfig{
			OpenAIBreakpoint: PtrTo(true),
			OpenAIMode:       &explicit,
		},
	}
	mergeConfig(base, overlay)
	if base.PrefixCache.OpenAIBreakpoint == nil || !*base.PrefixCache.OpenAIBreakpoint {
		t.Errorf("OpenAIBreakpoint not merged: got %v", base.PrefixCache.OpenAIBreakpoint)
	}
	if base.PrefixCache.OpenAIMode == nil || *base.PrefixCache.OpenAIMode != OpenAIModeExplicit {
		t.Errorf("OpenAIMode not merged: got %v", base.PrefixCache.OpenAIMode)
	}
}

func TestApiKey_CacheSaltLengthValidation(t *testing.T) {
	tests := []struct {
		name      string
		salt      string
		wantError bool
	}{
		{"empty salt", "", false},
		{"valid salt", "tenant-123", false},
		{"max length salt", strings.Repeat("a", 64), false},
		{"too long salt", strings.Repeat("b", 65), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiKey := &ApiKey{
				Name:  "test-key",
				Token: strings.Repeat("x", 16),
				Roles: []string{RoleUser},
			}
			if tt.salt != "" {
				apiKey.CacheSalt = &tt.salt
			}
			err := apiKey.Validate()
			if (err != nil) != tt.wantError {
				t.Errorf("validate error: got %v, want error %v", err, tt.wantError)
			}
		})
	}
}

func TestEffectiveReasoningHeaderWait(t *testing.T) {
	tests := []struct {
		name            string
		cfg             GovernanceConfig
		expectedSeconds int
	}{
		{"not set defaults to 600s (10 minutes)", GovernanceConfig{}, 600},
		{"set to 0 disables the headroom (fleet timeout applies)", GovernanceConfig{ReasoningHeaderWaitSeconds: PtrTo(0)}, 0},
		{"set to 900 returns 900s", GovernanceConfig{ReasoningHeaderWaitSeconds: PtrTo(900)}, 900},
		{"negative defensively resolves to disabled (boot validation rejects it)", GovernanceConfig{ReasoningHeaderWaitSeconds: PtrTo(-1)}, 0},
		{"exactly 86400 passes through", GovernanceConfig{ReasoningHeaderWaitSeconds: PtrTo(86400)}, 86400},
		{"exceeds 24h capped to 86400", GovernanceConfig{ReasoningHeaderWaitSeconds: PtrTo(86401)}, 86400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.EffectiveReasoningHeaderWait()
			want := time.Duration(tt.expectedSeconds) * time.Second
			if got != want {
				t.Errorf("EffectiveReasoningHeaderWait() = %v, want %v", got, want)
			}
		})
	}
}

func TestValidateReasoningHeaderWaitSeconds(t *testing.T) {
	tests := []struct {
		name    string
		v       *int
		wantErr bool
	}{
		{"not set is fine", nil, false},
		{"zero disables the headroom", PtrTo(0), false},
		{"positive is fine", PtrTo(600), false},
		{"negative is a config mistake", PtrTo(-5), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateReasoningHeaderWaitSeconds(tt.v)
			if (len(errs) > 0) != tt.wantErr {
				t.Errorf("validateReasoningHeaderWaitSeconds() = %v, want hasErr=%v", errs, tt.wantErr)
			}
		})
	}
}

func TestEffectiveUpstreamTimeout(t *testing.T) {
	tests := []struct {
		name            string
		cfg             GovernanceConfig
		expectedSeconds int
	}{
		{"not set defaults to 300s (5 minutes)", GovernanceConfig{}, 300},
		{"set to 0 returns 0 (unlimited)", GovernanceConfig{UpstreamTimeoutSeconds: PtrTo(0)}, 0},
		{"set to 600 returns 600s", GovernanceConfig{UpstreamTimeoutSeconds: PtrTo(600)}, 600},
		{"set to negative value returns 0 (unlimited)", GovernanceConfig{UpstreamTimeoutSeconds: PtrTo(-1)}, 0},
		{"exactly 86400 passes through", GovernanceConfig{UpstreamTimeoutSeconds: PtrTo(86400)}, 86400},
		{"exceeds 24h capped to 86400", GovernanceConfig{UpstreamTimeoutSeconds: PtrTo(86401)}, 86400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.EffectiveUpstreamTimeout()
			want := time.Duration(tt.expectedSeconds) * time.Second
			if got != want {
				t.Errorf("EffectiveUpstreamTimeout() = %v, want %v", got, want)
			}
		})
	}
}

func TestEffectiveResponseHeaderTimeout(t *testing.T) {
	tests := []struct {
		name            string
		provider        *Provider
		expectedSeconds int
	}{
		{"nil provider defaults to 30s", nil, 30},
		{"nothing set defaults to 30s", &Provider{}, 30},
		{"response_header_timeout_seconds takes precedence", &Provider{ResponseHeaderTimeoutSeconds: 120, TimeoutSeconds: 60}, 120},
		{"falls back to timeout_seconds", &Provider{TimeoutSeconds: 90}, 90},
		{"negative response_header falls back to timeout_seconds", &Provider{ResponseHeaderTimeoutSeconds: -5, TimeoutSeconds: 45}, 45},
		{"negative timeout_seconds falls back to default", &Provider{TimeoutSeconds: -1}, 30},
		{"both negative fall back to default", &Provider{ResponseHeaderTimeoutSeconds: -1, TimeoutSeconds: -1}, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.provider.EffectiveResponseHeaderTimeout()
			want := time.Duration(tt.expectedSeconds) * time.Second
			if got != want {
				t.Errorf("EffectiveResponseHeaderTimeout() = %v, want %v", got, want)
			}
		})
	}
}

func TestEffectiveStreamIdleTimeout(t *testing.T) {
	tests := []struct {
		name            string
		cfg             GovernanceConfig
		expectedSeconds int
	}{
		{"not set defaults to 300s (5 minutes)", GovernanceConfig{}, 300},
		{"set to 0 returns 0 (disabled)", GovernanceConfig{StreamIdleTimeoutSeconds: PtrTo(0)}, 0},
		{"set to 300 returns 300s", GovernanceConfig{StreamIdleTimeoutSeconds: PtrTo(300)}, 300},
		{"set to negative returns 0 (disabled)", GovernanceConfig{StreamIdleTimeoutSeconds: PtrTo(-1)}, 0},
		{"exactly 86400 passes through", GovernanceConfig{StreamIdleTimeoutSeconds: PtrTo(86400)}, 86400},
		{"exceeds 24h capped to 86400", GovernanceConfig{StreamIdleTimeoutSeconds: PtrTo(86401)}, 86400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.EffectiveStreamIdleTimeout()
			want := time.Duration(tt.expectedSeconds) * time.Second
			if got != want {
				t.Errorf("EffectiveStreamIdleTimeout() = %v, want %v", got, want)
			}
		})
	}
}

func TestEffectiveThinkingStreamIdleTimeout(t *testing.T) {
	tests := []struct {
		name            string
		cfg             GovernanceConfig
		expectedSeconds int
	}{
		{"not set defaults to 600s", GovernanceConfig{}, 600},
		{"set to 0 returns 0 (disabled)", GovernanceConfig{ThinkingStreamIdleTimeoutSeconds: PtrTo(0)}, 0},
		{"set to 300 returns 300s", GovernanceConfig{ThinkingStreamIdleTimeoutSeconds: PtrTo(300)}, 300},
		{"set to negative returns 0 (disabled)", GovernanceConfig{ThinkingStreamIdleTimeoutSeconds: PtrTo(-1)}, 0},
		{"exactly 86400 passes through", GovernanceConfig{ThinkingStreamIdleTimeoutSeconds: PtrTo(86400)}, 86400},
		{"exceeds 24h capped to 86400", GovernanceConfig{ThinkingStreamIdleTimeoutSeconds: PtrTo(86401)}, 86400},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.cfg.EffectiveThinkingStreamIdleTimeout()
			want := time.Duration(tt.expectedSeconds) * time.Second
			if got != want {
				t.Errorf("EffectiveThinkingStreamIdleTimeout() = %v, want %v", got, want)
			}
		})
	}
}

func TestApplyBuiltInProviders_ZaiCodingPlanRateLimitsDisabled(t *testing.T) {
	cfg := Config{Providers: map[string]ProviderConfig{}}
	applyBuiltInProviders(&cfg)

	pc, ok := cfg.Providers["zai-coding-plan"]
	if !ok {
		t.Fatal("zai-coding-plan not found after applyBuiltInProviders")
	}
	if pc.RatelimitMaxRPM == nil || *pc.RatelimitMaxRPM != 0 {
		t.Errorf("expected built-in ratelimit_max_rpm=0 (disabled), got %v", pc.RatelimitMaxRPM)
	}
	if pc.RatelimitMaxTPM == nil || *pc.RatelimitMaxTPM != 0 {
		t.Errorf("expected built-in ratelimit_max_tpm=0 (disabled), got %v", pc.RatelimitMaxTPM)
	}
}

func TestApplyBuiltInProviders_RateLimitUserOverride(t *testing.T) {
	userRPM := 30
	cfg := Config{Providers: map[string]ProviderConfig{
		"zai-coding-plan": {RatelimitMaxRPM: &userRPM},
		"deepseek":        {RatelimitMaxRPM: PtrTo(0)},
	}}
	applyBuiltInProviders(&cfg)

	if got := *cfg.Providers["zai-coding-plan"].RatelimitMaxRPM; got != 30 {
		t.Errorf("user override lost: expected 30, got %d", got)
	}
	// Explicit user 0 on a provider without a built-in default stays 0
	// (disabled), not the governance global.
	if got := *cfg.Providers["deepseek"].RatelimitMaxRPM; got != 0 {
		t.Errorf("explicit 0 lost: expected 0, got %d", got)
	}
}

func TestApplyContextDefaults_TokenLimitClamps(t *testing.T) {
	tests := []struct {
		name     string
		hard     int
		soft     int
		wantHard int
		wantSoft int
	}{
		{"zero values stay zero (auto)", 0, 0, 0, 0},
		{"positive overrides preserved", 500_000, 5_000, 500_000, 5_000},
		{"negative hard clamped to zero", -1, 0, 0, 0},
		{"negative soft clamped to zero", 0, -1, 0, 0},
		{"both negative clamped", -100, -100, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Context: ContextConfig{HardLimitTokens: tt.hard, SoftLimitTokens: tt.soft}}
			applyContextDefaults(&cfg)
			if cfg.Context.HardLimitTokens != tt.wantHard {
				t.Errorf("HardLimitTokens = %d, want %d", cfg.Context.HardLimitTokens, tt.wantHard)
			}
			if cfg.Context.SoftLimitTokens != tt.wantSoft {
				t.Errorf("SoftLimitTokens = %d, want %d", cfg.Context.SoftLimitTokens, tt.wantSoft)
			}
		})
	}
}

func TestApplyCompactionDefaults_MutationWindow(t *testing.T) {
	t.Run("non-positive selects the default", func(t *testing.T) {
		for _, in := range []int{0, -7} {
			cfg := Config{Compaction: CompactionConfig{MutationWindow: in}}
			applyCompactionDefaults(&cfg)
			if cfg.Compaction.MutationWindow != DefaultMutationWindow {
				t.Errorf("MutationWindow(%d) = %d, want default %d", in, cfg.Compaction.MutationWindow, DefaultMutationWindow)
			}
		}
	})

	t.Run("positive is preserved", func(t *testing.T) {
		cfg := Config{Compaction: CompactionConfig{MutationWindow: 12}}
		applyCompactionDefaults(&cfg)
		if cfg.Compaction.MutationWindow != 12 {
			t.Errorf("MutationWindow = %d, want 12", cfg.Compaction.MutationWindow)
		}
	})
}
