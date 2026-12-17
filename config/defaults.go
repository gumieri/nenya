package config

import (
	"fmt"
	"log/slog"
)

// ParseLogLevel maps a log level string to a slog level, reporting whether
// the value was a recognized level name ("debug", "info", "warn", "error").
// Single source of truth for level parsing, shared by strict (config
// validation) and lenient (logger setup) call sites.
func ParseLogLevel(level string) (slog.Level, bool) {
	switch level {
	case "debug":
		return slog.LevelDebug, true
	case "info":
		return slog.LevelInfo, true
	case "warn":
		return slog.LevelWarn, true
	case "error":
		return slog.LevelError, true
	default:
		return slog.LevelInfo, false
	}
}

func applyEngineRefDefaults(e *EngineRef) {
	if e.AgentName == "" {
		if e.Provider == "" {
			e.Provider = "ollama"
		}
		if e.Model == "" {
			e.Model = "qwen2.5-coder:7b"
		}
		if e.TimeoutSeconds == 0 {
			e.TimeoutSeconds = 60
		}
	}
}

func applyResolvedEngineDefaults(targets []EngineTarget) {
	for i := range targets {
		if targets[i].Engine.Provider == "" {
			targets[i].Engine.Provider = "ollama"
		}
		if targets[i].Engine.Model == "" {
			targets[i].Engine.Model = "qwen2.5-coder:7b"
		}
		if targets[i].Engine.TimeoutSeconds == 0 {
			targets[i].Engine.TimeoutSeconds = 60
		}
	}
}

// applyJudgmentDefaults gives judgment entries without an engine the
// injection-escalation engine when configured, else the bouncer engine.
// The pointer is shared so one resolution serves every inheriting entry.
func applyJudgmentDefaults(cfg *Config) {
	if len(cfg.Governance.Judgments) == 0 {
		return
	}
	fallback := judgmentEngineFallback(cfg)
	for _, judgment := range cfg.Governance.Judgments {
		if judgment != nil && judgment.Engine == nil {
			judgment.Engine = fallback
		}
	}
}

// applyTfidfRerankDefaults applies the advisory TF-IDF rerank defaults:
// band, block cap, and engine inheritance (same fallback as the
// judgments map entries).
func applyTfidfRerankDefaults(cfg *Config) {
	r := cfg.Governance.TfidfRerank
	if r == nil {
		return
	}
	if r.Band <= 0 {
		r.Band = DefaultTfidfRerankBand
	}
	if r.MaxBlocks <= 0 {
		r.MaxBlocks = DefaultTfidfRerankMaxBlocks
	}
	if r.Engine == nil {
		r.Engine = judgmentEngineFallback(cfg)
	}
}

// judgmentEngineFallback returns the shared judgment engine fallback:
// the enabled injection-escalation engine when present, else the
// bouncer engine.
func judgmentEngineFallback(cfg *Config) *EngineRef {
	if cfg.Governance.Injection != nil {
		if esc := cfg.Governance.Injection.GetEscalation(); esc != nil && esc.Engine != nil {
			return esc.Engine
		}
	}
	return &cfg.Bouncer.Engine
}

// applySpotlightRiskTierDefaults applies the advisory spotlight risk-tier
// defaults: the size threshold and engine inheritance (same fallback as
// the judgments map entries).
func applySpotlightRiskTierDefaults(cfg *Config) {
	rt := cfg.Governance.SpotlightRiskTiers()
	if rt == nil {
		return
	}
	if rt.SizeThresholdBytes <= 0 {
		rt.SizeThresholdBytes = DefaultSpotlightTierSizeBytes
	}
	if rt.Engine == nil {
		rt.Engine = judgmentEngineFallback(cfg)
	}
}

// ApplyDefaults populates all unset configuration fields with sensible
// defaults, resolves engine references, and applies built-in providers.
func ApplyDefaults(cfg *Config) error {
	applyServerDefaults(cfg)
	applyContextDefaults(cfg)
	applyGovernanceDefaults(cfg)
	applyBouncerDefaults(cfg)
	applyInjectionDefaults(cfg)
	applySpotlightDefaults(cfg)
	applyExfilGuardDefaults(cfg)
	applyMCPGuardDefaults(cfg)
	applyEngineRefDefaults(&cfg.Bouncer.Engine)
	applyEngineRefDefaults(&cfg.Window.Engine)
	if err := applyPrefixCacheDefaults(cfg); err != nil {
		return err
	}
	applyCompactionDefaults(cfg)
	applyResponseCacheDefaults(cfg)
	applyProviderMapDefaults(cfg)
	applyLocalEngineDefaults(cfg)
	if err := applyAgentDefaults(cfg); err != nil {
		return err
	}
	if err := applyProviderModelsDefaults(cfg); err != nil {
		return err
	}
	applyBuiltInProviders(cfg)
	ApplyNonChatDefaults(cfg)
	applyWindowDefaults(cfg)
	applyJudgmentDefaults(cfg)
	applyTfidfRerankDefaults(cfg)
	applySpotlightRiskTierDefaults(cfg)
	if err := resolveEngineRefs(cfg); err != nil {
		return err
	}
	applyResolvedEngineDefaults(cfg.Bouncer.Engine.ResolvedTargets)
	applyResolvedEngineDefaults(cfg.Window.Engine.ResolvedTargets)
	return nil
}

func applyServerDefaults(cfg *Config) {
	if cfg.Server.ListenAddr == "" {
		// Loopback by default (NENYA-131): the unauthenticated /healthz
		// surface and (opt-out) telemetry endpoints must not be reachable
		// from the network unless the operator explicitly binds wider.
		cfg.Server.ListenAddr = "127.0.0.1:8080"
	}
	if cfg.Server.MaxBodyBytes == 0 {
		cfg.Server.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.Server.StreamStallTimeoutSeconds == nil {
		// GoModel parity (#921): a stuck reader must not pin the handler
		// goroutine and the upstream connection forever. An explicit 0
		// disables; wasSet distinguishes the two.
		cfg.Server.StreamStallTimeoutSeconds = PtrTo(60)
	}
	if cfg.Server.UserAgent == "" {
		cfg.Server.UserAgent = "github.com/nenya/1.0"
	}
	if (cfg.Server.SecureMemoryRequired == nil || !*cfg.Server.SecureMemoryRequired) && !cfg.Server.SecureMemoryRequiredWasSet() {
		cfg.Server.SecureMemoryRequired = PtrTo(true)
	}
}

func applyContextDefaults(cfg *Config) {
	if cfg.Context.TruncationStrategy == "" {
		cfg.Context.TruncationStrategy = "middle-out"
	}
	if cfg.Context.TruncationKeepFirstPct == 0 {
		cfg.Context.TruncationKeepFirstPct = 15.0
	}
	if cfg.Context.TruncationKeepLastPct == 0 {
		cfg.Context.TruncationKeepLastPct = 25.0
	}
	// HardLimitTokens defaults to 0 (auto): the hard limit is derived per
	// model from the context window and the request's effective output room
	// (see util.DeriveInputTokenBudget). A negative value is clamped to 0.
	if cfg.Context.HardLimitTokens < 0 {
		cfg.Context.HardLimitTokens = 0
	}
	// SoftLimitTokens defaults to 0 (derived from MaxContext/8). If 0 or
	// unset, the bouncer threshold is derived per model; a positive value is
	// an absolute override, clamped to the hard limit at derivation time so
	// soft never exceeds hard. A negative value is clamped to 0.
	if cfg.Context.SoftLimitTokens < 0 {
		cfg.Context.SoftLimitTokens = 0
	}
}

func applyGovernanceDefaults(cfg *Config) {
	// Note: server.log_level validity is enforced by cmd/nenya via
	// ParseLogLevel; ApplyDefaults stays level-agnostic so an invalid
	// level can never skip governance defaults.
	if !cfg.Governance.TPMSet() && cfg.Governance.RatelimitMaxTPM == nil {
		cfg.Governance.RatelimitMaxTPM = PtrTo(250000)
	}
	if !cfg.Governance.RPMSet() && cfg.Governance.RatelimitMaxRPM == nil {
		cfg.Governance.RatelimitMaxRPM = PtrTo(15)
	}
	if len(cfg.Governance.BlockedExecutionPatterns) == 0 {
		cfg.Governance.BlockedExecutionPatterns = []string{
			`(?i)\brm\s+-[a-zA-Z]*[rR][a-zA-Z]*\s+.*(/|\*)`,
			`(?i)\bchmod\s+(?:-R\s+)?777\b`,
			`(?i)\bmkfs\.`,
			`(?i)\bterraform\s+destroy\b`,
			`(?i)\bterragrunt\s+destroy\b`,
			`(?i)\baws\s+s3\s+rb\s+.*--force`,
			`(?i)\baws\s+ec2\s+terminate-instances\b`,
			`(?i)\bkubectl\s+delete\s+(namespace|ns|pv|pvc|crd)\b`,
			`(?i)\bhelm\s+(uninstall|delete)\b`,
			`(?i)\b(DROP|TRUNCATE)\s+(TABLE|DATABASE|SCHEMA)\b`,
			`(?i)\b(shutdown|reboot|poweroff|halt|init\s+0)\b`,
		}
	}
	applyStreamHeadDefaults(&cfg.Governance)
	if cfg.Governance.CostMode == "" {
		cfg.Governance.CostMode = "balanced"
	}
	if cfg.Governance.BillingEconomyScale == 0 {
		cfg.Governance.BillingEconomyScale = 1.5
	}
	if cfg.Governance.BillingQualityScale == 0 {
		cfg.Governance.BillingQualityScale = 0.0
	}
	if cfg.Governance.StreamContinuation == nil {
		cfg.Governance.StreamContinuation = &StreamContinuationConfig{}
	}
	if cfg.Governance.StreamContinuation.Enabled == nil {
		cfg.Governance.StreamContinuation.Enabled = PtrTo(true)
	}
	if cfg.Governance.StreamContinuation.MaxAttempts <= 0 {
		cfg.Governance.StreamContinuation.MaxAttempts = 2
	}
	if cfg.Governance.StreamContinuation.SameModelOnly == nil {
		cfg.Governance.StreamContinuation.SameModelOnly = PtrTo(true)
	}
	if cfg.Governance.RetryOpaque4xx == nil {
		// Same source of truth as Opaque4xxRetryEnabled(): an unset field
		// means enabled, so a config that never mentions it behaves the
		// same in tests as it does through ApplyDefaults.
		cfg.Governance.RetryOpaque4xx = PtrTo(true)
	}
}

// applyStreamHeadDefaults ensures the stream-head detection flags used by the
// proxy's pre-header probe (empty-stream detection and early error failover)
// default to enabled.
func applyStreamHeadDefaults(gc *GovernanceConfig) {
	if !gc.EmptyStreamAsErrorSet() {
		gc.EmptyStreamAsError = PtrTo(true)
	}
	if !gc.EarlyStreamErrorFailoverSet() {
		gc.EarlyStreamErrorFailover = PtrTo(true)
	}
}

// Financial-identifier regex sources are exported so the pipeline package
// can attach checksum validators (checksum.go) keyed to exactly these
// sources — re.String() round-trips the pattern source, so any edit to a
// constant here must keep the validator mapping in sync. All patterns are
// anchored at word boundaries: identifiers embedded in adjacent word
// characters (e.g. "x4111111111111111") are not matched — an accepted
// Tier-0 regex redaction limitation.
// DefaultMaxBodyBytes is the request/response body ceiling applied when the
// operator sets no max_body_bytes (config/defaults.go); the responses
// pipeline reuses it as its buffered scan bound (NENYA-346) so the two
// defaults cannot drift.
const DefaultMaxBodyBytes int64 = 10 << 20

const (
	// FinancialCardPattern matches 13-19 digit card-shaped numbers with
	// optional space/dash separators; gated by Luhn validation.
	FinancialCardPattern = `\b\d(?:[ -]?\d){12,18}\b`
	// FinancialIBANPattern matches contiguous and single-space-separated
	// IBANs (case-insensitive); gated by ISO 13616 mod-97 validation.
	FinancialIBANPattern = `(?i)\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,4})?\b`
	// FinancialCPFPattern matches formatted Brazilian CPF numbers; gated
	// by check-digit validation.
	FinancialCPFPattern = `\b\d{3}\.\d{3}\.\d{3}-\d{2}\b`
	// FinancialCNPJPattern matches formatted Brazilian CNPJ numbers; gated
	// by check-digit validation.
	FinancialCNPJPattern = `\b\d{2}\.\d{3}\.\d{3}/\d{4}-\d{2}\b`
	// RegionalPIIPatterns (NENYA-355, Module B Phase 060): checksum-gated
	// national-identifier shapes. All gated by validators in
	// internal/pipeline/checksum.go — a shape match without a valid
	// check digit is NOT redacted.
	// AadhaarPattern matches the Indian 12-digit resident identifier
	// (starts 2-9, optional space/dash separators); gated by Verhoeff.
	AadhaarPattern = `\b[2-9]\d{3}[ -]?\d{4}[ -]?\d{4}\b`
	// ChinaIDPattern matches the Chinese resident identity card number
	// (18 chars: 6-digit region, 19/20-century birth date, sequence,
	// check digit X|d); gated by ISO 7064 MOD 11-2.
	ChinaIDPattern = `\b\d{6}(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx]\b`
	// MyNumberPattern matches the Japanese 12-digit personal number
	// (optional space/dash separators); gated by MOD 11 weights.
	MyNumberPattern = `\b\d{4}[ -]?\d{4}[ -]?\d{4}\b`
)

// RedactPresetRegionalPII returns the regional national-identifier
// patterns (NENYA-355): the three checksum-gated packs, one per region.
func RedactPresetRegionalPII() []string {
	return []string{
		AadhaarPattern,
		ChinaIDPattern,
		MyNumberPattern,
	}
}

// RedactPresetFinancial returns the financial preset source list. It
// returns a fresh copy so callers cannot mutate the package-level preset
// backing redactPresets.
func RedactPresetFinancial() []string {
	return []string{
		FinancialIBANPattern,
		FinancialCardPattern,
		FinancialCPFPattern,
		FinancialCNPJPattern,
	}
}

var redactPresets = map[string][]string{
	"credentials": {
		`(?i)AKIA[0-9A-Z]{16}`,
		`(?i)gh(p|o|s)_[a-zA-Z0-9]{36,255}`,
		`(?i)ya29\.[0-9A-Za-z\-_]+`,
		`(?i)sk-[a-zA-Z0-9]{48}`,
		`(?i)-----BEGIN\s+(RSA\s+)?(DSA\s+)?(EC\s+)?PRIVATE\s+KEY\s*-----`,
		`(?i)(aws_access_key_id|aws_secret_access_key)\s*=\s*['"][^'"]{10,}['"]`,
		`(?i)(password|passwd|pwd|secret|token)[\s:=]+['"][^'"]{6,}['"]`,
		`[a-f0-9]{32}:`,
		`(?i)SG\.[a-zA-Z0-9\-_]{22}\.[a-zA-Z0-9\-_]{43}`,
		`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]*`,
	},
	"financial": RedactPresetFinancial(),
	// NENYA-355 (Module B Phase 060): the regional PII pack — one
	// checksum-gated national-identifier pattern per region (India
	// Aadhaar/Verhoeff, China resident ID/ISO 7064, Japan My Number).
	"pii-regional": RedactPresetRegionalPII(),
	"pii": {
		`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Z|a-z]{2,}\b`,
		`\b\d{3}-\d{2}-\d{4}\b`,
		`\b(?:\d{4}[ -]?){3}\d{4}\b`,
		`\+\d{1,3}\s?\(?\d{3}\)?[\s.-]?\d{3}[\s.-]?\d{4}`,
	},
}

func expandRedactPreset(cfg *BouncerConfig) {
	if cfg.RedactPreset != "" && cfg.RedactPatterns == nil {
		patterns, ok := redactPresets[cfg.RedactPreset]
		if ok {
			// Copy so callers mutating their RedactPatterns cannot corrupt
			// the package-level preset backing array.
			cfg.RedactPatterns = append([]string(nil), patterns...)
			return
		}
		slog.Warn("unknown bouncer.redact_preset, falling back to credentials patterns", "preset", cfg.RedactPreset)
	}
}

func applyBouncerDefaults(cfg *Config) {
	expandRedactPreset(&cfg.Bouncer)
	if cfg.Bouncer.RedactPatterns == nil {
		if !cfg.Bouncer.EnabledWasSet() {
			cfg.Bouncer.Enabled = PtrTo(true)
		}
		// Copy so callers mutating their RedactPatterns cannot corrupt
		// the package-level preset backing array.
		cfg.Bouncer.RedactPatterns = append([]string(nil), redactPresets["credentials"]...)
	} else if !cfg.Bouncer.EnabledWasSet() {
		cfg.Bouncer.Enabled = PtrTo(true)
	}
	if cfg.Bouncer.RedactionLabel == "" {
		cfg.Bouncer.RedactionLabel = "[REDACTED]"
	}
	if cfg.Bouncer.RedactOutputWindow == 0 {
		cfg.Bouncer.RedactOutputWindow = 4096
	}
	if !cfg.Bouncer.FailOpenWasSet() {
		cfg.Bouncer.FailOpen = PtrTo(true)
	}
	if cfg.Bouncer.EntropyThreshold == 0 {
		cfg.Bouncer.EntropyThreshold = 4.5
	}
	if cfg.Bouncer.EntropyMinToken == 0 {
		cfg.Bouncer.EntropyMinToken = 20
	}
}

// applyInjectionDefaults sets the injection detector's tristate defaults:
// disabled and warn+sanitize unless explicitly enabled. Per-agent blocks
// inherit unset fields from the global config at request time, so they
// need no defaults here.
func applyInjectionDefaults(cfg *Config) {
	if cfg.Governance.Injection == nil {
		return
	}
	if cfg.Governance.Injection.Enabled == nil {
		cfg.Governance.Injection.Enabled = PtrTo(false)
	}
	if cfg.Governance.Injection.Strict == nil {
		cfg.Governance.Injection.Strict = PtrTo(false)
	}
	applyInjectionEscalationDefaults(cfg.Governance.Injection.Escalation)
}

// applyInjectionEscalationDefaults sets the tier-2 classifier defaults:
// band [1,3), 8KiB excerpt cap, one escalation per request.
func applyInjectionEscalationDefaults(esc *InjectionEscalationConfig) {
	if esc == nil {
		return
	}
	if esc.Enabled == nil {
		esc.Enabled = PtrTo(false)
	}
	if esc.MinScore == 0 {
		esc.MinScore = 1
	}
	if esc.MaxScore == 0 {
		esc.MaxScore = 3
	}
	if esc.MaxBytes == 0 {
		esc.MaxBytes = DefaultEscalationMaxBytes
	}
	if esc.PerRequestLimit == 0 {
		esc.PerRequestLimit = 1
	}
}

// applySpotlightDefaults sets spotlight tristate defaults: disabled,
// delimiters mode, history following the enabled flag, 512KiB tool-result
// cap. Per-agent blocks inherit unset fields at request time.
func applySpotlightDefaults(cfg *Config) {
	if cfg.Governance.Spotlight == nil {
		return
	}
	if cfg.Governance.Spotlight.Enabled == nil {
		cfg.Governance.Spotlight.Enabled = PtrTo(false)
	}
	if cfg.Governance.Spotlight.Mode == "" {
		cfg.Governance.Spotlight.Mode = SpotlightModeDelimiters
	}
	if cfg.Governance.Spotlight.HistoryEnabled == nil {
		cfg.Governance.Spotlight.HistoryEnabled = PtrTo(*cfg.Governance.Spotlight.Enabled)
	}
	if cfg.Governance.Spotlight.MaxToolResultBytes == 0 {
		cfg.Governance.Spotlight.MaxToolResultBytes = DefaultMaxToolResultBytes
	}
}

func applyPrefixCacheDefaults(cfg *Config) error {
	if !cfg.PrefixCache.Enabled {
		cfg.PrefixCache.Enabled = anyCacheFeatureSet(cfg)
	}
	if (cfg.PrefixCache.PinSystemFirst == nil || !*cfg.PrefixCache.PinSystemFirst) && !cfg.PrefixCache.PinWasSet() {
		cfg.PrefixCache.PinSystemFirst = PtrTo(true)
	}
	if (cfg.PrefixCache.StableTools == nil || !*cfg.PrefixCache.StableTools) && !cfg.PrefixCache.StableWasSet() {
		cfg.PrefixCache.StableTools = PtrTo(true)
	}
	return applyCacheControlDefaults(cfg)
}

func applyCacheControlDefaults(cfg *Config) error {
	if !cfg.PrefixCache.Enabled {
		return nil
	}
	if err := applyCacheModeDefaults(cfg); err != nil {
		return err
	}
	if cfg.PrefixCache.CacheControlTTL == "" {
		cfg.PrefixCache.CacheControlTTL = "ephemeral"
	}
	// Unset per-breakpoint TTLs intentionally alias the global CacheControlTTL
	// field so they always reflect the effective global value (no copy drift).
	if !cfg.PrefixCache.CacheSystemTTLWasSet() {
		cfg.PrefixCache.CacheSystemTTL = &cfg.PrefixCache.CacheControlTTL
	}
	if !cfg.PrefixCache.CacheToolsTTLWasSet() {
		cfg.PrefixCache.CacheToolsTTL = &cfg.PrefixCache.CacheControlTTL
	}
	if !cfg.PrefixCache.CacheMessagesTTLWasSet() {
		cfg.PrefixCache.CacheMessagesTTL = &cfg.PrefixCache.CacheControlTTL
	}

	if err := validateCacheTTLs(cfg); err != nil {
		return err
	}
	if err := validateCacheTTLOrdering(cfg); err != nil {
		return err
	}
	return applyOpenAICacheDefaults(cfg)
}

func applyCacheModeDefaults(cfg *Config) error {
	if !cfg.PrefixCache.CacheModeWasSet() {
		cfg.PrefixCache.CacheMode = PtrTo(CacheModeExplicit)
	}
	if cfg.PrefixCache.CacheMode == nil {
		return fmt.Errorf("cache_mode is nil after WasSet check")
	}
	if *cfg.PrefixCache.CacheMode != CacheModeExplicit && *cfg.PrefixCache.CacheMode != CacheModeAutomatic {
		return fmt.Errorf("invalid cache_mode: %q (must be `%s` or `%s`)", *cfg.PrefixCache.CacheMode, CacheModeExplicit, CacheModeAutomatic)
	}
	if *cfg.PrefixCache.CacheMode == CacheModeAutomatic {
		// Automatic mode uses a single top-level breakpoint, so block-level
		// markers are unused and forced off regardless of explicit config.
		cfg.PrefixCache.CacheSystem = PtrTo(false)
		cfg.PrefixCache.CacheTools = PtrTo(false)
		cfg.PrefixCache.CacheMessages = PtrTo(false)
		return nil
	}
	if !cfg.PrefixCache.CacheSystemWasSet() {
		cfg.PrefixCache.CacheSystem = PtrTo(true)
	}
	if !cfg.PrefixCache.CacheToolsWasSet() {
		cfg.PrefixCache.CacheTools = PtrTo(true)
	}
	if !cfg.PrefixCache.CacheMessagesWasSet() {
		cfg.PrefixCache.CacheMessages = PtrTo(true)
	}
	return nil
}

func applyOpenAICacheDefaults(cfg *Config) error {
	if !cfg.PrefixCache.Enabled {
		return nil
	}
	if !cfg.PrefixCache.OpenAIBreakpointWasSet() {
		cfg.PrefixCache.OpenAIBreakpoint = PtrTo(true)
	}
	if !cfg.PrefixCache.OpenAIModeWasSet() {
		cfg.PrefixCache.OpenAIMode = PtrTo(OpenAIModeImplicit)
	}
	if cfg.PrefixCache.OpenAIMode == nil {
		return nil
	}
	if *cfg.PrefixCache.OpenAIMode != OpenAIModeImplicit && *cfg.PrefixCache.OpenAIMode != OpenAIModeExplicit {
		return fmt.Errorf("invalid openai_mode: %q (must be `%s` or `%s`)", *cfg.PrefixCache.OpenAIMode, OpenAIModeImplicit, OpenAIModeExplicit)
	}
	return nil
}

func validateCacheTTLs(cfg *Config) error {
	validTTLs := map[string]bool{"ephemeral": true, "1h": true}
	all := []struct {
		field string
		val   *string
	}{
		{"cache_control_ttl", &cfg.PrefixCache.CacheControlTTL},
		{"cache_system_ttl", cfg.PrefixCache.CacheSystemTTL},
		{"cache_tools_ttl", cfg.PrefixCache.CacheToolsTTL},
		{"cache_messages_ttl", cfg.PrefixCache.CacheMessagesTTL},
	}
	for _, ttl := range all {
		if ttl.val != nil && *ttl.val != "" && !validTTLs[*ttl.val] {
			return fmt.Errorf("invalid %s: %q (must be 'ephemeral' or '1h')", ttl.field, *ttl.val)
		}
	}
	return nil
}

// validateCacheTTLOrdering ensures TTL values follow a non-increasing pattern:
// longer TTLs ("1h") must precede shorter ones ("ephemeral").
func validateCacheTTLOrdering(cfg *Config) error {
	perBreakpoint := []*string{
		cfg.PrefixCache.CacheSystemTTL,
		cfg.PrefixCache.CacheToolsTTL,
		cfg.PrefixCache.CacheMessagesTTL,
	}
	for i := 1; i < len(perBreakpoint); i++ {
		prev := perBreakpoint[i-1]
		cur := perBreakpoint[i]
		// Skip if either is nil (falls back to global TTL)
		if prev == nil || cur == nil {
			continue
		}
		if *prev == "ephemeral" && *cur == "1h" {
			return fmt.Errorf("invalid TTL ordering: per-breakpoint TTL %q must not follow %q (longer TTLs must precede shorter)", *cur, *prev)
		}
	}
	if cfg.PrefixCache.CacheControlTTL == "1h" && (perBreakpoint[0] != nil && *perBreakpoint[0] == "ephemeral") {
		return fmt.Errorf("invalid TTL ordering: global TTL %q requires all per-breakpoint TTLs to be %q", cfg.PrefixCache.CacheControlTTL, cfg.PrefixCache.CacheControlTTL)
	}
	return nil
}

func anyCacheFeatureSet(cfg *Config) bool {
	if cfg.PrefixCache.PinSystemFirst != nil && *cfg.PrefixCache.PinSystemFirst {
		return true
	}
	if cfg.PrefixCache.StableTools != nil && *cfg.PrefixCache.StableTools {
		return true
	}
	if cfg.PrefixCache.CacheSystem != nil && *cfg.PrefixCache.CacheSystem {
		return true
	}
	if cfg.PrefixCache.CacheTools != nil && *cfg.PrefixCache.CacheTools {
		return true
	}
	if cfg.PrefixCache.CacheMessages != nil && *cfg.PrefixCache.CacheMessages {
		return true
	}
	return false
}

var compactionPresets = map[CompactionPreset]struct {
	JSONMinify             bool
	CollapseBlankLines     bool
	TrimTrailingWhitespace bool
	NormalizeLineEndings   bool
	PruneStaleTools        bool
	PruneThoughts          bool
}{
	CompactionPresetAggressive: {
		JSONMinify:             true,
		CollapseBlankLines:     true,
		TrimTrailingWhitespace: true,
		NormalizeLineEndings:   true,
		PruneStaleTools:        true,
		PruneThoughts:          true,
	},
	CompactionPresetBalanced: {
		JSONMinify:             true,
		CollapseBlankLines:     true,
		TrimTrailingWhitespace: true,
		NormalizeLineEndings:   true,
		PruneStaleTools:        false,
		PruneThoughts:          false,
	},
	CompactionPresetMinimal: {
		JSONMinify:             false,
		CollapseBlankLines:     false,
		TrimTrailingWhitespace: false,
		NormalizeLineEndings:   false,
		PruneStaleTools:        false,
		PruneThoughts:          false,
	},
}

func applyCompactionDefaults(cfg *Config) {
	resolveCompactionPreset(cfg)
	applyJSONMinifyDefaults(cfg)
	applyCollapseDefaults(cfg)
	applyTrimDefaults(cfg)
	applyNormalizeDefaults(cfg)
	applyPruneToolsDefaults(cfg)
	applyPruneThoughtsDefaults(cfg)
	applyMutationWindowDefaults(cfg)
	applyCompactionEnabledDefaults(cfg)
}

func resolveCompactionPreset(cfg *Config) {
	if cfg.Compaction.Preset == "" {
		return
	}
	preset, ok := compactionPresets[cfg.Compaction.Preset]
	if !ok {
		slog.Warn("unknown compaction_preset, falling back to individual defaults",
			"preset", cfg.Compaction.Preset,
			"valid", []CompactionPreset{CompactionPresetAggressive, CompactionPresetBalanced, CompactionPresetMinimal},
		)
		return
	}
	// Preset values are set only for fields not explicitly configured by the user.
	// The WasSet() check ensures explicit values survive, and the preset acts as a
	// group default. Individual apply*Defaults functions then skip fields already
	// set by the preset (since WasSet() now returns true).
	if !cfg.Compaction.MinifyWasSet() {
		cfg.Compaction.JSONMinify = PtrTo(preset.JSONMinify)
	}
	if !cfg.Compaction.CollapseWasSet() {
		cfg.Compaction.CollapseBlankLines = PtrTo(preset.CollapseBlankLines)
	}
	if !cfg.Compaction.TrimWasSet() {
		cfg.Compaction.TrimTrailingWhitespace = PtrTo(preset.TrimTrailingWhitespace)
	}
	if !cfg.Compaction.NormWasSet() {
		cfg.Compaction.NormalizeLineEndings = PtrTo(preset.NormalizeLineEndings)
	}
	if !cfg.Compaction.PruneWasSet() {
		cfg.Compaction.PruneStaleTools = PtrTo(preset.PruneStaleTools)
	}
	if !cfg.Compaction.PruneThoughtsWasSet() {
		cfg.Compaction.PruneThoughts = PtrTo(preset.PruneThoughts)
	}
}

func applyJSONMinifyDefaults(cfg *Config) {
	if (cfg.Compaction.JSONMinify == nil || !*cfg.Compaction.JSONMinify) && !cfg.Compaction.MinifyWasSet() {
		cfg.Compaction.JSONMinify = PtrTo(true)
	}
}

func applyCollapseDefaults(cfg *Config) {
	if (cfg.Compaction.CollapseBlankLines == nil || !*cfg.Compaction.CollapseBlankLines) && !cfg.Compaction.CollapseWasSet() {
		cfg.Compaction.CollapseBlankLines = PtrTo(true)
	}
}

func applyTrimDefaults(cfg *Config) {
	if (cfg.Compaction.TrimTrailingWhitespace == nil || !*cfg.Compaction.TrimTrailingWhitespace) && !cfg.Compaction.TrimWasSet() {
		cfg.Compaction.TrimTrailingWhitespace = PtrTo(true)
	}
}

func applyNormalizeDefaults(cfg *Config) {
	if (cfg.Compaction.NormalizeLineEndings == nil || !*cfg.Compaction.NormalizeLineEndings) && !cfg.Compaction.NormWasSet() {
		cfg.Compaction.NormalizeLineEndings = PtrTo(true)
	}
}

// DefaultMutationWindow is the default number of trailing messages eligible
// for history mutations (stale-tool pruning and thought pruning). Messages
// older than the window are left byte-identical so the provider prompt-cache
// prefix survives as the conversation grows. A non-positive configured
// mutation_window selects this value.
const DefaultMutationWindow = 64

func applyPruneToolsDefaults(cfg *Config) {
	if (cfg.Compaction.PruneStaleTools == nil || !*cfg.Compaction.PruneStaleTools) && !cfg.Compaction.PruneWasSet() {
		cfg.Compaction.PruneStaleTools = PtrTo(false)
	}
	if cfg.Compaction.ToolProtectionWindow == 0 {
		cfg.Compaction.ToolProtectionWindow = 4
	}
}

// applyMutationWindowDefaults bounds the history mutations (tool and thought
// pruning) to the most recent messages so the stable prefix survives across
// turns. A non-positive value selects DefaultMutationWindow.
func applyMutationWindowDefaults(cfg *Config) {
	if cfg.Compaction.MutationWindow <= 0 {
		cfg.Compaction.MutationWindow = DefaultMutationWindow
	}
}

func applyPruneThoughtsDefaults(cfg *Config) {
	if (cfg.Compaction.PruneThoughts == nil || !*cfg.Compaction.PruneThoughts) && !cfg.Compaction.PruneThoughtsWasSet() {
		cfg.Compaction.PruneThoughts = PtrTo(false)
	}
}

func applyCompactionEnabledDefaults(cfg *Config) {
	hasAnyFeature := cfg.Compaction.JSONMinify != nil && *cfg.Compaction.JSONMinify || cfg.Compaction.CollapseBlankLines != nil && *cfg.Compaction.CollapseBlankLines || cfg.Compaction.TrimTrailingWhitespace != nil && *cfg.Compaction.TrimTrailingWhitespace || cfg.Compaction.NormalizeLineEndings != nil && *cfg.Compaction.NormalizeLineEndings
	if (cfg.Compaction.Enabled == nil || !*cfg.Compaction.Enabled) && !cfg.Compaction.EnabledWasSet() && hasAnyFeature {
		cfg.Compaction.Enabled = PtrTo(true)
	}
}

func applyResponseCacheDefaults(cfg *Config) {
	if (cfg.ResponseCache.Enabled == nil || !*cfg.ResponseCache.Enabled) && !cfg.ResponseCache.EnabledWasSet() && cfg.ResponseCache.MaxEntries > 0 {
		cfg.ResponseCache.Enabled = PtrTo(true)
	}
	if cfg.ResponseCache.Enabled == nil || !*cfg.ResponseCache.Enabled {
		return
	}
	if cfg.ResponseCache.MaxEntries <= 0 {
		cfg.ResponseCache.MaxEntries = 256
	}
	if cfg.ResponseCache.MaxEntryBytes <= 0 {
		cfg.ResponseCache.MaxEntryBytes = 1 << 20
	}
	if cfg.ResponseCache.TTLSeconds <= 0 {
		cfg.ResponseCache.TTLSeconds = 3600
	}
	if cfg.ResponseCache.EvictEverySeconds <= 0 {
		cfg.ResponseCache.EvictEverySeconds = 300
	}
	if cfg.ResponseCache.ForceRefreshHeader == "" {
		cfg.ResponseCache.ForceRefreshHeader = "x-nenya-cache-force-refresh"
	}
	applyResponseCacheSemanticDefaults(cfg)
}

func applyResponseCacheSemanticDefaults(cfg *Config) {
	if !cfg.ResponseCache.EnableSemantic {
		return
	}
	if cfg.ResponseCache.SimilarityThreshold <= 0 {
		cfg.ResponseCache.SimilarityThreshold = 0.9
	}
	if cfg.ResponseCache.EmbeddingModel == "" {
		cfg.ResponseCache.EmbeddingModel = "mxbai-embed-large"
	}
	if cfg.ResponseCache.EmbeddingURL == "" {
		cfg.ResponseCache.EmbeddingURL = "http://localhost:11434"
	}
}

func applyProviderMapDefaults(cfg *Config) {
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]ProviderConfig)
	}
}

func applyAgentDefaults(cfg *Config) error {
	for name, agent := range cfg.Agents {
		applyAgentMCPDefaults(&agent)
		for i, m := range agent.Models {
			if err := applyAgentModelRegexDefaults(cfg, name, i, &m); err != nil {
				return err
			}
			agent.Models[i] = m
		}
		cfg.Agents[name] = agent
	}
	return nil
}

func applyAgentMCPDefaults(agent *AgentConfig) {
	if agent.MCP != nil && agent.MCP.MaxIterations <= 0 {
		agent.MCP.MaxIterations = 10
	}
}

func applyAgentModelRegexDefaults(cfg *Config, name string, i int, m *AgentModel) error {
	if m.ProviderRgx == "" && m.ModelRgx == "" {
		if looksLikeRegex(m.Model) {
			slog.Warn("agent model looks like a regex pattern but uses the 'model' field (literal); did you mean to use 'model_rgx' for regex matching?", "agent", name, "model_index", i, "model", m.Model)
		}
		return nil
	}

	if m.Provider != "" && m.ProviderRgx != "" {
		slog.Warn("agent model has both provider and provider_rgx set; provider_rgx takes precedence", "agent", name, "model_index", i)
	}
	if m.Model != "" && m.ModelRgx != "" {
		slog.Warn("agent model has both model and model_rgx set; model_rgx takes precedence", "agent", name, "model_index", i)
	}
	if cfg.Discovery.Enabled == nil || !*cfg.Discovery.Enabled {
		slog.Warn("agent model_rgx requires discovery to expand into concrete models; only static registry entries will match", "agent", name, "model_index", i)
	}
	if err := m.CompileRegex(); err != nil {
		return fmt.Errorf("agent %q model %d: %w", name, i, err)
	}
	return nil
}

// defaultNonChatModels are the provider-agnostic non_chat_models patterns: the
// well-known typed-decision model families (TypeSafe Jev / System One) that are
// served by a dedicated decision endpoint rather than chat-completions. They
// apply to EVERY provider whose own non_chat_models is unset, so a provider that
// starts advertising a decision-only model (OpenRouter, TypeSafe direct, another
// Jev reseller) never exposes it as chat-routable without operator action
// (NENYA-180): the model is kept out of the merged catalog and out of
// /v1/models, and a chat request naming it fails fast with a structured 400
// instead of a doomed upstream call. Coverage is the Jev/System One family
// ("^jev-"); another typed-decision family needs an explicit provider pattern.
//
// Presence semantics (JSON distinguishes these): OMITTED inherits the defaults,
// while an EXPLICIT list — including an empty one — replaces them. So
// `"non_chat_models": []` means "this provider classifies nothing" (the opt-out),
// and a provider that serves a legitimate chat model named `jev-…` sets its own
// list (or the empty one) to keep it chat-routable.
var defaultNonChatModels = []string{`^jev-`}

// defaultNonChatModelsCopy returns a copy of the provider-agnostic non_chat_models
// defaults, so a caller cannot mutate the classification for every provider.
func defaultNonChatModelsCopy() []string {
	return append([]string(nil), defaultNonChatModels...)
}

// ApplyNonChatDefaults fills every provider's UNSET non_chat_models with the
// provider-agnostic defaults. It is idempotent and runs after the built-in
// providers are merged, so a built-in provider's own (more specific) patterns
// win, and it covers operator-defined providers that are not in the built-in
// registry at all. ApplyDefaults calls it; gateway.New calls it too, so a Config
// built in code (not loaded from a file) gets the same classification.
//
// Ordering: it runs after applyProviderModelsDefaults, so the injected patterns
// are not re-validated on the load path — they are a package constant covered by
// TestDefaultNonChatModelsCompile, and ResolveProviders compiles them at
// resolve time (skipping a provider whose patterns are invalid).
func ApplyNonChatDefaults(cfg *Config) {
	if len(defaultNonChatModels) == 0 {
		return
	}
	for name, pc := range cfg.Providers {
		if pc.NonChatModels != nil {
			continue
		}
		pc.NonChatModels = defaultNonChatModelsCopy()
		cfg.Providers[name] = pc
	}
}

func applyProviderModelsDefaults(cfg *Config) error {
	for name, pc := range cfg.Providers {
		if len(pc.AllowedModels) == 0 && len(pc.NonChatModels) == 0 {
			continue
		}
		if _, err := CompileAllowedModels(pc.AllowedModels); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
		if _, err := CompileNonChatModels(pc.NonChatModels); err != nil {
			return fmt.Errorf("provider %q: %w", name, err)
		}
	}
	return nil
}

func applyBuiltInProviders(cfg *Config) {
	for name, builtIn := range BuiltInProviders() {
		if userCfg, exists := cfg.Providers[name]; exists {
			cfg.Providers[name] = mergeProviderConfig(userCfg, builtIn)
		} else {
			cfg.Providers[name] = builtIn
		}
	}
}

// mergeProviderConfig merges user config over built-in defaults.
// User values take precedence; missing fields are filled from builtIn.
// MUST only be called once during initialization.
func mergeProviderConfig(user, builtIn ProviderConfig) ProviderConfig {
	merged := user
	mergeProviderIdentity(&merged, builtIn)
	mergeProviderTransport(&merged, builtIn)
	mergeProviderRouting(&merged, builtIn)
	return merged
}

// mergeProviderIdentity fills identity/format fields from builtIn.
func mergeProviderIdentity(merged *ProviderConfig, builtIn ProviderConfig) {
	mergeString(&merged.URL, builtIn.URL)
	mergeString(&merged.AuthStyle, builtIn.AuthStyle)
	mergeString(&merged.ApiFormat, builtIn.ApiFormat)
	if merged.FormatURLs == nil && builtIn.FormatURLs != nil {
		merged.FormatURLs = make(map[string]string)
		for k, v := range builtIn.FormatURLs {
			merged.FormatURLs[k] = v
		}
	}
	if merged.Thinking == nil && builtIn.Thinking != nil {
		merged.Thinking = builtIn.Thinking
	}
}

// mergeProviderTransport fills transport/retry fields from builtIn.
func mergeProviderTransport(merged *ProviderConfig, builtIn ProviderConfig) {
	if merged.TimeoutSeconds == 0 && builtIn.TimeoutSeconds != 0 {
		merged.TimeoutSeconds = builtIn.TimeoutSeconds
	}
	if merged.MaxRetryAttempts == 0 && builtIn.MaxRetryAttempts != 0 {
		merged.MaxRetryAttempts = builtIn.MaxRetryAttempts
	}
	if len(merged.RetryableStatusCodes) == 0 && len(builtIn.RetryableStatusCodes) > 0 {
		merged.RetryableStatusCodes = builtIn.RetryableStatusCodes
	}
}

// mergeProviderRouting fills model-classification and rate-limit fields from
// builtIn. Rate-limit defaults are tri-state pointers: nil inherits, 0 disables.
func mergeProviderRouting(merged *ProviderConfig, builtIn ProviderConfig) {
	// An UNSET list inherits the built-in's; an explicit list (including an
	// empty one) is the operator's intent and is never overridden.
	if merged.NonChatModels == nil && len(builtIn.NonChatModels) > 0 {
		merged.NonChatModels = append([]string(nil), builtIn.NonChatModels...)
	}
	if merged.RatelimitMaxRPM == nil {
		merged.RatelimitMaxRPM = builtIn.RatelimitMaxRPM
	}
	if merged.RatelimitMaxTPM == nil {
		merged.RatelimitMaxTPM = builtIn.RatelimitMaxTPM
	}
	// The idempotency header is tri-state: nil inherits the built-in, while
	// an explicit "" declares the provider accepts none (NENYA-165), so an
	// operator can opt a provider out of the built-in default.
	if merged.IdempotencyHeader == nil {
		merged.IdempotencyHeader = builtIn.IdempotencyHeader
	}
	// Peak pricing windows inherit from the built-in when the user does
	// not declare any, so overriding e.g. the URL never silently disables
	// time-of-day cost modeling. Empty is indistinguishable from unset:
	// "peak_windows": [] cannot clear the built-in schedule (an explicit
	// window list replaces it) — with peak_routing set, the only opt-out
	// is unsetting the policy. The copy keeps user config from aliasing
	// the shared ProviderRegistry global.
	if len(merged.PeakWindows) == 0 {
		merged.PeakWindows = append([]PeakWindow(nil), builtIn.PeakWindows...)
	}
}

// mergeString sets *dst to src if dst is non-nil and empty, and src is non-empty.
func mergeString(dst *string, src string) {
	if dst != nil && *dst == "" && src != "" {
		*dst = src
	}
}

func applyWindowDefaults(cfg *Config) {
	if !cfg.Window.Enabled && (cfg.Window.Mode != "" || cfg.Window.ActiveMessages != 0 || cfg.Window.TriggerRatio != 0 || cfg.Window.SummaryMaxRunes != 0 || cfg.Window.MaxContext != 0) {
		cfg.Window.Enabled = true
	}
	if cfg.Window.Mode == "" {
		cfg.Window.Mode = "summarize"
	}
	if cfg.Window.ActiveMessages == 0 {
		cfg.Window.ActiveMessages = 6
	}
	if cfg.Window.TriggerRatio == 0 {
		cfg.Window.TriggerRatio = 0.8
	}
	if cfg.Window.SummaryMaxRunes == 0 {
		cfg.Window.SummaryMaxRunes = 4000
	}
	if cfg.Window.MaxContext < 0 {
		cfg.Window.MaxContext = 0
	}
	if cfg.Window.MaxContext == 0 {
		cfg.Window.MaxContext = 128000
	}
	if cfg.Window.KeepFirstPct == 0 {
		cfg.Window.KeepFirstPct = 25.0
	}
	if cfg.Window.KeepLastPct == 0 {
		cfg.Window.KeepLastPct = 30.0
	}
}

func applyLocalEngineDefaults(cfg *Config) {
	if cfg.LocalEngine == nil {
		return
	}
	if cfg.LocalEngine.BaseURL == "" {
		cfg.LocalEngine.BaseURL = "http://127.0.0.1:11434"
	}
	if cfg.LocalEngine.TimeoutSeconds == 0 {
		cfg.LocalEngine.TimeoutSeconds = 120
	}
	if cfg.LocalEngine.MaxSessions == 0 {
		cfg.LocalEngine.MaxSessions = 3
	}
}

func looksLikeRegex(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		switch s[i] {
		case '.', '*', '+', '^', '$', '(', ')', '[', ']', '{', '}', '|', '\\', '?':
			return true
		}
	}
	return false
}

// applyMCPGuardDefaults materializes MCP tool-argument guard defaults:
// enabled, 1 MiB argument cap, private-destination denial. The section
// is created whenever MCP servers are configured, so "default enabled"
// is real rather than dependent on the section being hand-written.
func applyMCPGuardDefaults(cfg *Config) {
	if cfg.Governance.MCPGuard == nil {
		if len(cfg.MCPServers) == 0 {
			return
		}
		cfg.Governance.MCPGuard = &MCPGuardConfig{}
	}
	g := cfg.Governance.MCPGuard
	if g.Enabled == nil {
		g.Enabled = PtrTo(true)
	}
	if g.MaxArgBytes == 0 {
		g.MaxArgBytes = mcpDefaultMaxArgBytes
	}
	if g.URLPolicy == "" {
		g.URLPolicy = "deny_private"
	}
}

// mcpDefaultMaxArgBytes mirrors mcp.DefaultMaxArgBytes without a config
// dependency on internal/mcp.
const mcpDefaultMaxArgBytes = 1 << 20

// applyExfilGuardDefaults sets egress-guard tristate defaults: disabled,
// log action, 256-char query cap, IP literals denied. Per-agent blocks
// inherit unset fields at request time.
func applyExfilGuardDefaults(cfg *Config) {
	if cfg.Governance.ExfilGuard == nil {
		return
	}
	g := cfg.Governance.ExfilGuard
	if g.Enabled == nil {
		g.Enabled = PtrTo(false)
	}
	if g.Action == "" {
		g.Action = ExfilActionLog
	}
	if g.MaxQueryChars == 0 {
		g.MaxQueryChars = DefaultExfilMaxQueryChars
	}
	if g.AllowIPLiterals == nil {
		g.AllowIPLiterals = PtrTo(false)
	}
}
