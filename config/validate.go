package config

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nenya/internal/netutil"
)

func closeBody(resp *http.Response) {
	if resp != nil {
		_ = resp.Body.Close()
	}
}

// ValidateConfiguration validates the entire configuration, including
// the bouncer engine health (if pingProviders is true). Returns an error
// if any validation rule fails.
func ValidateConfiguration(ctx context.Context, cfg *Config, secrets *SecretsConfig, logger *slog.Logger) error {
	return ValidateConfigurationWithPing(ctx, cfg, secrets, logger, true)
}

// ValidateConfigurationNoPing validates the configuration without
// performing health checks on providers or the bouncer engine. Useful for
// offline validation or tests that mock network calls.
//
// Precondition: ApplyDefaults must have run on cfg (config.Load always
// does) — validation depends on built-in inheritance, e.g. peak_routing's
// required windows come from the built-in provider schedule.
func ValidateConfigurationNoPing(ctx context.Context, cfg *Config, secrets *SecretsConfig, logger *slog.Logger) error {
	return ValidateConfigurationWithPing(ctx, cfg, secrets, logger, false)
}

// ValidateConfigurationWithPing is the internal implementation of
// configuration validation, optionally enabling provider health checks.
//
// Precondition: ApplyDefaults must have run on cfg (config.Load always
// does) — validation depends on built-in inheritance, e.g. peak_routing's
// required windows come from the built-in provider schedule.
func ValidateConfigurationWithPing(ctx context.Context, cfg *Config, secrets *SecretsConfig, logger *slog.Logger, pingProviders bool) error {
	logger.Info("starting configuration validation")

	providers := ResolveProviders(cfg, secrets)

	if err := validateOllamaEngine(ctx, cfg, providers, pingProviders, logger); err != nil {
		return err
	}

	if err := validateLocalEngine(ctx, cfg, pingProviders, logger); err != nil {
		return err
	}

	errors := collectValidationErrors(ctx, cfg, providers, pingProviders, logger)
	errors = append(errors, validateKeyLimits(cfg, secrets)...)
	// NENYA-490 review r2: a plan_groups account name matching no
	// providers.<name>.accounts[].id silently degrades to account-level
	// cooling (the operator's grouping intent fails open) — usually a
	// typo. WARN, do not refuse: the entry may be provisioned after boot,
	// and a cosmetic misgrouping must not turn into a load refusal.
	warnUnmappedPlanGroups(logger, cfg, secrets)
	// Issue d2e00e40: exchanged-credential config is validated here so that
	// -validate and the SIGHUP reload reject an unsafe exchange document.
	errors = append(errors, validateProviderKeyExchange(secrets)...)
	// Issue d2e00e40 (review round 1 m6): an exchanged key that also
	// configures provider accounts silently strands the accounts — reject
	// the overlap at boot/-validate/SIGHUP.
	errors = append(errors, validateExchangeAccountsOverlap(cfg, secrets)...)
	// NENYA-196: identity-referencing configuration is checked here so that
	// -validate and the SIGHUP reload reject an unsafe document; boot runs the
	// same checks via ValidateConfigReferences.
	errors = append(errors, ValidateConfigReferences(cfg, secrets, logger)...)
	if len(errors) > 0 {
		return fmt.Errorf("provider validation failed:\n  - %s", strings.Join(errors, "\n  - "))
	}

	logger.Info("configuration validation completed successfully")
	return nil
}

func validateOllamaEngine(ctx context.Context, cfg *Config, providers map[string]*Provider, pingProviders bool, logger *slog.Logger) error {
	if !pingProviders {
		return nil
	}
	if cfg.Bouncer.Enabled == nil || !*cfg.Bouncer.Enabled {
		return nil
	}
	if cfg.Bouncer.Engine.Provider != "ollama" {
		return nil
	}

	p, ok := providers[cfg.Bouncer.Engine.Provider]
	if !ok || p == nil || p.URL == "" {
		return nil
	}

	logger.Info("checking Ollama engine health", "provider", cfg.Bouncer.Engine.Provider, "url", p.URL)
	// The runtime ollama policy inherits the fleet CA bundle (extra root
	// trust on loopback is harmless) but never the fleet proxy — mirror
	// that split here so the probe matches runtime reachability.
	if !validateOllamaHealth(ctx, p.URL, p.EffectiveCABundle(cfg.Network), p.ProxyURL) {
		return fmt.Errorf("ollama engine provider %q at %s is not reachable", cfg.Bouncer.Engine.Provider, p.URL)
	}
	logger.Info("Ollama engine health check passed")
	return nil
}

func validateLocalEngine(ctx context.Context, cfg *Config, pingProviders bool, logger *slog.Logger) error {
	if !pingProviders {
		return nil
	}
	if cfg.LocalEngine == nil {
		return nil
	}

	logger.Info("checking local engine health", "url", cfg.LocalEngine.BaseURL)
	if !validateOllamaHealth(ctx, cfg.LocalEngine.BaseURL, cfg.Network.GetCABundle(), "") {
		return fmt.Errorf("local engine at %s is not reachable", cfg.LocalEngine.BaseURL)
	}
	logger.Info("local engine health check passed")
	return nil
}

func collectValidationErrors(ctx context.Context, cfg *Config, providers map[string]*Provider, pingProviders bool, logger *slog.Logger) []string {
	errors := []string{}

	errors = append(errors, ValidateConfigCredentialsStrength(cfg)...)
	errors = append(errors, validateTFIDFQuerySource(cfg.Context.TFIDFQuerySource)...)
	errors = append(errors, validatePatternsToList("bouncer.patterns", cfg.Bouncer.RedactPatterns, logger)...)
	errors = append(errors, validatePatternsToList("governance.blocked_execution_patterns", cfg.Governance.BlockedExecutionPatterns, logger)...)
	errors = append(errors, validateInjectionConfig(cfg, logger)...)
	errors = append(errors, validateSpotlightConfig(cfg)...)
	errors = append(errors, validateJudgmentsConfig(cfg)...)
	errors = append(errors, validateTfidfRerankConfig(cfg)...)
	errors = append(errors, validateSpotlightRiskTiersConfig(cfg)...)
	errors = append(errors, validateParamCompatConfig(cfg)...)
	errors = append(errors, validateToolSchemaCompatConfig(cfg)...)
	errors = append(errors, validateAutoCacheBreakpointsConfig(cfg, logger)...)
	errors = append(errors, validateBYOKConfig(cfg, logger)...)
	errors = append(errors, validateMCPToolSurfaces(cfg)...)
	if cfg.Governance.SecretResolutionTimeoutSeconds != nil {
		t := *cfg.Governance.SecretResolutionTimeoutSeconds
		if t < 0 {
			errors = append(errors, fmt.Sprintf("governance.secret_resolution_timeout_seconds %d: must not be negative", t))
		} else if t > MaxSecretResolutionTimeoutSeconds {
			errors = append(errors, fmt.Sprintf("governance.secret_resolution_timeout_seconds %d: capped at %d", t, MaxSecretResolutionTimeoutSeconds))
		}
	}
	if cfg.Governance.ReloadDrainTimeoutSeconds != nil {
		t := *cfg.Governance.ReloadDrainTimeoutSeconds
		if t < 0 {
			errors = append(errors, fmt.Sprintf("governance.reload_drain_timeout_seconds %d: must not be negative", t))
		} else if t > MaxReloadDrainTimeoutSeconds {
			errors = append(errors, fmt.Sprintf("governance.reload_drain_timeout_seconds %d: capped at %d", t, MaxReloadDrainTimeoutSeconds))
		}
	}
	errors = append(errors, validateSelfLoopGuard(cfg)...)
	errors = append(errors, validateTelemetryExposure(cfg, logger)...)
	errors = append(errors, validateNetworkPolicy(cfg)...)
	errors = append(errors, validateExfilGuardConfig(cfg)...)
	errors = append(errors, validatePseudonymConfig(cfg)...)
	errors = append(errors, validateToolEgressConfig(cfg)...)
	errors = append(errors, validateInvisibleTextConfig(cfg)...)
	errors = append(errors, validateRedactionAuditConfig(cfg)...)
	errors = append(errors, validateDispatchVerifyConfig(cfg)...)
	errors = append(errors, validateRequestFrameConfig(cfg)...)
	errors = append(errors, validateCanaryConfig(cfg)...)
	errors = append(errors, validateMCPGuardConfig(cfg)...)
	errors = append(errors, validateModelRegistryErrors(logger)...)
	errors = append(errors, validateEntropyConfig(cfg.Bouncer)...)
	errors = append(errors, validateModelsHiddenConfig(cfg)...)
	errors = append(errors, validateProviderRateLimits(cfg)...)
	errors = append(errors, validateProviderOptions(cfg)...)
	errors = append(errors, validateBillingConfig(cfg)...)
	errors = append(errors, validateUpstreamTimeoutSeconds(cfg.Governance.UpstreamTimeoutSeconds)...)
	errors = append(errors, validateReasoningHeaderWaitSeconds(cfg.Governance.ReasoningHeaderWaitSeconds)...)
	errors = append(errors, validateStreamStallTimeoutSeconds(cfg.Server.StreamStallTimeoutSeconds)...)
	errors = append(errors, validateStreamKeepaliveIntervalSeconds(cfg.Server.StreamKeepaliveIntervalSeconds)...)
	errors = append(errors, validateStreamIdleTimeoutSeconds(cfg.Governance.StreamIdleTimeoutSeconds)...)
	errors = append(errors, validateThinkingStreamIdleTimeoutSeconds(cfg.Governance.ThinkingStreamIdleTimeoutSeconds)...)
	errors = append(errors, validateBootstrapBufferBytes(cfg.Governance.StreamBootstrapBufferBytes)...)
	if cfg.Server.MaxBodyBytes < 0 {
		errors = append(errors, fmt.Sprintf("server.max_body_bytes must be >= 0, got %d", cfg.Server.MaxBodyBytes))
	}
	// Upper sanity bound (f52630ed round 3): a cap above ~1 PiB would
	// overflow the decode-budget arithmetic (cap x 4) into negatives,
	// silently 503'ing every gzip request. No legitimate body cap
	// approaches a pebibyte.
	if cfg.Server.MaxBodyBytes > maxSaneMaxBodyBytes {
		errors = append(errors, fmt.Sprintf("server.max_body_bytes must be <= %d (%d PiB), got %d", maxSaneMaxBodyBytes, maxSaneMaxBodyBytes>>50, cfg.Server.MaxBodyBytes))
	}
	if v := cfg.Governance.StreamBootstrapMaxHoldSeconds; v < 0 || v > MaxTimeoutSeconds {
		errors = append(errors, fmt.Sprintf("governance.stream_bootstrap_max_hold_seconds must be between 0 and %d seconds, got %d", MaxTimeoutSeconds, v))
	}
	errors = append(errors, validateSlowCallThresholdSeconds(cfg.Governance.SlowCallThresholdSeconds, "governance.slow_call_threshold_seconds")...)
	errors = append(errors, validateWarmCacheKnobs(cfg)...)
	errors = append(errors, validateAgentStrategies(cfg.Agents)...)
	errors = append(errors, validateTokenCalibration(cfg.Governance.TokenCalibration)...)

	if pingProviders {
		errors = append(errors, validateProviders(ctx, providers, cfg.Network, logger)...)
	}

	return errors
}

// judgmentNameRe constrains judgment names: they flow into metric
// labels and resolution error labels.
var judgmentNameRe = regexp.MustCompile(`^[a-z0-9_]+$`)

// validateSpotlightRiskTiersConfig checks the advisory spotlight
// risk-tier surface. Must run after ApplyDefaults so inheritance has
// applied.
func validateSpotlightRiskTiersConfig(cfg *Config) []string {
	rt := cfg.Governance.SpotlightRiskTiers()
	if rt == nil {
		return nil
	}
	var errs []string
	if rt.MaxBytes < 0 {
		errs = append(errs, "governance.spotlight.risk_tiers.max_bytes must be >= 0")
	}
	if rt.MaxBytes > 0 && rt.MaxBytes < 64 {
		errs = append(errs, "governance.spotlight.risk_tiers.max_bytes must be >= 64 when set (smaller budgets cannot fit the judgment framing)")
	}
	if rt.TimeoutSeconds < 0 {
		errs = append(errs, "governance.spotlight.risk_tiers.timeout_seconds must be >= 0")
	}
	if v := rt.EscalateBelowConfidence; v < 0 || v > 1 {
		errs = append(errs, "governance.spotlight.risk_tiers.escalate_below_confidence must be in (0, 1] when set (0 disables the cascade)")
	}
	if rt.Engine != nil && rt.Engine.AgentName == "" && rt.Engine.Provider == "" {
		errs = append(errs, "governance.spotlight.risk_tiers.engine: empty engine reference (omit the key to inherit, or set provider/model or agent)")
	}
	if rt.Enabled != nil && *rt.Enabled && (rt.Engine == nil || len(rt.Engine.ResolvedTargets) == 0) {
		errs = append(errs, "governance.spotlight.risk_tiers: enabled but engine missing or unresolved")
	}
	return errs
}

// validateTfidfRerankConfig checks the advisory TF-IDF rerank surface.
// Must run after ApplyDefaults so the engine inheritance has applied.
func validateTfidfRerankConfig(cfg *Config) []string {
	r := cfg.Governance.TfidfRerank
	if r == nil {
		return nil
	}
	var errs []string
	// Band and MaxBlocks are coerced to defaults for <= 0 in
	// applyTfidfRerankDefaults, so only byte/timeout bounds are checked.
	if r.MaxBytes < 0 {
		errs = append(errs, "governance.tfidf_rerank.max_bytes must be >= 0")
	}
	if r.MaxBytes > 0 && r.MaxBytes < 64 {
		errs = append(errs, "governance.tfidf_rerank.max_bytes must be >= 64 when set (smaller budgets cannot fit the judgment framing)")
	}
	if r.Engine != nil && r.Engine.AgentName == "" && r.Engine.Provider == "" {
		errs = append(errs, "governance.tfidf_rerank.engine: empty engine reference (omit the key to inherit, or set provider/model or agent)")
	}
	if r.TimeoutSeconds < 0 {
		errs = append(errs, "governance.tfidf_rerank.timeout_seconds must be >= 0")
	}
	if r.Enabled != nil && *r.Enabled && (r.Engine == nil || len(r.Engine.ResolvedTargets) == 0) {
		errs = append(errs, "governance.tfidf_rerank: enabled but engine missing or unresolved")
	}
	return errs
}

// selfLoopSurfaces lists every resolved engine target set with its
// config-surface label for the self-loop guard.
func selfLoopSurfaces(cfg *Config) []struct {
	label   string
	targets []EngineTarget
} {
	surfaces := []struct {
		label   string
		targets []EngineTarget
	}{
		{"bouncer_engine", cfg.Bouncer.Engine.ResolvedTargets},
		{"window_engine", cfg.Window.Engine.ResolvedTargets},
	}
	if cfg.Governance.Injection != nil {
		if esc := cfg.Governance.Injection.GetEscalation(); esc != nil && esc.Engine != nil {
			surfaces = append(surfaces, struct {
				label   string
				targets []EngineTarget
			}{"injection_escalation_engine", esc.Engine.ResolvedTargets})
		}
	}
	for name, judgment := range cfg.Governance.Judgments {
		if judgment == nil || judgment.Engine == nil {
			continue
		}
		surfaces = append(surfaces, struct {
			label   string
			targets []EngineTarget
		}{"judgment_" + name, judgment.Engine.ResolvedTargets})
	}
	if cfg.Governance.TfidfRerank != nil && cfg.Governance.TfidfRerank.Engine != nil {
		surfaces = append(surfaces, struct {
			label   string
			targets []EngineTarget
		}{"tfidf_rerank_engine", cfg.Governance.TfidfRerank.Engine.ResolvedTargets})
	}
	if rt := cfg.Governance.SpotlightRiskTiers(); rt != nil && rt.Engine != nil {
		surfaces = append(surfaces, struct {
			label   string
			targets []EngineTarget
		}{"spotlight_tier_engine", rt.Engine.ResolvedTargets})
	}
	return surfaces
}

// splitListenAddr splits a configured listen address into host and
// port. Returns ok=false for empty or unparseable addresses — the HTTP
// server will reject those at startup, so the guard stays silent.
func splitListenAddr(addr string) (host, port string, ok bool) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", "", false
	}
	h, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", "", false
	}
	return h, p, true
}

// listenHostMatchesSelfHost reports whether a target URL host can be
// the gateway itself given the configured listen host. Wildcard binds
// ("", "0.0.0.0", "::") match any loopback target host; a concrete
// listen host matches itself. Documented limitation: with a wildcard
// bind, non-loopback local interface addresses are not enumerated.
func listenHostMatchesSelfHost(targetHost, listenHost string) bool {
	norm := func(h string) string {
		h = strings.ToLower(strings.TrimSpace(h))
		switch h {
		case "localhost", "127.0.0.1", "::1":
			return "loopback"
		}
		return h
	}
	t, l := norm(targetHost), norm(listenHost)
	switch l {
	case "", "0.0.0.0", "::", "*":
		return t == "loopback"
	}
	return t == l
}

// isGatewayPath reports whether a URL path hits the gateway's own
// proxying endpoints (/v1/* or /proxy/*): routing an engine or
// judgment call through them would make the gateway proxy to itself.
func isGatewayPath(p string) bool {
	return p == "/v1" || p == "/proxy" ||
		strings.HasPrefix(p, "/v1/") || strings.HasPrefix(p, "/proxy/")
}

// WarnTelemetryExposure re-checks the NENYA-131 telemetry exposure warning
// against the effective listen address. HOST/PORT override server.listen_addr
// after config validation runs, so callers that apply the override must call
// this afterwards.
//
// Limitation: on SIGHUP reload the check evaluates the reloaded config's
// listen_addr, not the address bound at startup — an env override
// (HOST/PORT) is not visible to the reload path. Operators overriding the
// listener via env should keep the config file consistent, or rely on the
// startup warning.
func WarnTelemetryExposure(cfg *Config, logger *slog.Logger) {
	validateTelemetryExposure(cfg, logger)
}

// validateNetworkPolicy validates the NENYA-137 outbound network settings:
// CA bundles must be readable PEM files and proxy URLs must use a supported
// scheme — checked for the network section and for every provider override,
// so a bad path or scheme fails at startup instead of at first dispatch.
func validateNetworkPolicy(cfg *Config) []string {
	var errs []string
	check := func(what, caBundle, proxyURL string) {
		if caBundle != "" {
			// Read per start (also read again by the transport builders): the
			// duplicate open is startup-only cost, kept for locality.
			if _, err := netutil.LoadCABundle(caBundle); err != nil {
				errs = append(errs, fmt.Sprintf("%s.ca_bundle: %v", what, err))
			}
		}
		if proxyURL != "" {
			if err := netutil.ValidateProxyURL(proxyURL); err != nil {
				errs = append(errs, fmt.Sprintf("%s.proxy_url: %v", what, err))
			}
		}
	}

	if cfg.Network != nil {
		check("network", cfg.Network.CABundle, cfg.Network.ProxyURL)
	}
	for name, p := range cfg.Providers {
		check(fmt.Sprintf("providers[%q]", name), p.CABundle, p.ProxyURL)
	}
	return errs
}

// ValidateNetworkPolicy validates the NENYA-137 outbound network settings
// (CA bundle paths readable PEM, proxy URLs with a supported scheme) across
// the network section and every provider override. Exported for the startup
// path, where the ping-free validation subset runs before the gateway is
// constructed — an invalid policy must fail startup, not degrade silently.
func ValidateNetworkPolicy(cfg *Config) []string {
	return validateNetworkPolicy(cfg)
}

// validateTelemetryExposure warns (never errors) when
// server.telemetry_unauthenticated is combined with a non-loopback listener
// (NENYA-131): the unauthenticated /statsz and /metrics surfaces would be
// reachable from the network. A warning, not an error, because the operator
// may legitimately front the port with a firewall or network policy.
func validateTelemetryExposure(cfg *Config, logger *slog.Logger) []string {
	if !cfg.Server.TelemetryUnauthenticated {
		return nil
	}
	host, port, ok := splitListenAddr(cfg.Server.ListenAddr)
	if !ok {
		return nil
	}
	// Malformed ports are rejected at startup; stay silent like the
	// self-loop guard does for unparseable addresses.
	if _, err := strconv.Atoi(port); err != nil {
		return nil
	}
	loopback := false
	switch strings.ToLower(host) {
	case "localhost":
		loopback = true
	default:
		if ip := net.ParseIP(host); ip != nil {
			loopback = ip.IsLoopback()
		}
	}
	if loopback {
		return nil
	}
	logger.Warn("telemetry_unauthenticated exposes /statsz and /metrics without authentication on a non-loopback listener",
		"listen_addr", cfg.Server.ListenAddr,
		"hint", "bind 127.0.0.1 or rely on an external network policy")
	return nil
}

// validateSelfLoopGuard rejects engine and judgment targets whose URL
// points at the gateway's own /v1/* or /proxy/ endpoints on the
// configured listen address: such a target makes the gateway proxy to
// itself, deadlocking under load. Same host on a different port,
// non-gateway paths, and third-party hosts remain allowed. Must run
// after ApplyDefaults so engine references are resolved.
func validateSelfLoopGuard(cfg *Config) []string {
	listenHost, listenPort, ok := splitListenAddr(cfg.Server.ListenAddr)
	if !ok {
		return nil
	}
	var errs []string
	for _, surface := range selfLoopSurfaces(cfg) {
		for _, target := range surface.targets {
			if target.Provider == nil {
				continue
			}
			// Check the primary URL and every format-specific override
			// (e.g. format_urls.systemone): any of them can be the
			// actual dispatch target.
			urls := append([]string{target.Provider.URL}, formatURLValues(target.Provider.FormatURLs)...)
			for _, raw := range urls {
				u, err := url.Parse(raw)
				if err != nil || u.Port() != listenPort {
					continue
				}
				if !listenHostMatchesSelfHost(u.Hostname(), listenHost) {
					continue
				}
				if isGatewayPath(u.EscapedPath()) {
					errs = append(errs, fmt.Sprintf(
						"%s: engine target for provider %q (%s) points at the gateway's own endpoint — engines and judgment targets must not route through the gateway itself (self-proxying deadlock)",
						surface.label, target.Provider.Name, raw))
				}
			}
		}
	}
	return errs
}

// formatURLValues returns the values of a format-URL map sorted for
// deterministic error ordering.
func formatURLValues(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// validateJudgmentsConfig checks the shape and budget fields of every
// advisory judgment entry. Contracts are code-owned, so only the
// user-visible surface (name, engine presence, budgets) is validated
// here; engine references resolve during ApplyDefaults.
func validateJudgmentsConfig(cfg *Config) []string {
	var errs []string
	for name, judgment := range cfg.Governance.Judgments {
		errs = append(errs, validateJudgmentEntry(name, judgment)...)
	}
	return errs
}

// validateJudgmentEntry checks one advisory judgment entry. Contracts
// are code-owned, so only the user-visible surface (name, engine
// presence, budgets) is validated here; engine references resolve
// during ApplyDefaults.
func validateJudgmentEntry(name string, judgment *JudgmentConfig) []string {
	var errs []string
	if judgment == nil {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s: entry must not be null", name))
		return errs
	}
	if !judgmentNameRe.MatchString(name) {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s: name must match %s", name, judgmentNameRe.String()))
	}
	if judgment.MaxBytes < 0 {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s.max_bytes must be >= 0", name))
	}
	if judgment.MaxBytes > 0 && judgment.MaxBytes < 64 {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s.max_bytes must be >= 64 when set (smaller budgets cannot fit the judgment framing)", name))
	}
	if judgment.TimeoutSeconds < 0 {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s.timeout_seconds must be >= 0", name))
	}
	if v := judgment.EscalateBelowConfidence; v < 0 || v > 1 {
		errs = append(errs, fmt.Sprintf("governance.judgments.%s.escalate_below_confidence must be in (0, 1] when set (0 disables the cascade)", name))
	}
	switch judgment.Action {
	case "", "log", "strict":
	default:
		errs = append(errs, fmt.Sprintf("governance.judgments.%s.action: invalid value %q, must be empty, \"log\", or \"strict\"", name, judgment.Action))
	}
	return append(errs, validateJudgmentEngineRef(name, judgment)...)
}

// validateJudgmentEngineRef checks the engine reference surface of one
// advisory judgment entry (AGENTS.md §11 decomposition).
func validateJudgmentEngineRef(name string, judgment *JudgmentConfig) []string {
	// An explicitly empty engine object ("engine": {}) would otherwise
	// skip inheritance and resolution silently and fail only at first
	// judgment construction — reject it at load. Same for an enabled
	// site whose engine resolved to nothing.
	if judgment.Engine != nil && judgment.Engine.AgentName == "" && judgment.Engine.Provider == "" {
		return []string{fmt.Sprintf("governance.judgments.%s.engine: empty engine reference (omit the key to inherit, or set provider/model or agent)", name)}
	}
	if judgment.Enabled != nil && *judgment.Enabled && judgment.Engine != nil && len(judgment.Engine.ResolvedTargets) == 0 {
		return []string{fmt.Sprintf("governance.judgments.%s: enabled but engine missing or unresolved", name)}
	}
	return nil
}

// validateSpotlightConfig checks the spotlight mode value and rejects
// per-agent mode/byte-cap fields (only enabled/history-enabled are
// configurable per agent; history-enabled is validated by ApplyDefaults
// semantics — unset inherits the global enabled flag). The global
// enabled=false + history_enabled=true combination is intentionally legal
// (proxy surfaces off, history on); the per-agent combo is rejected
// because resolveSettings force-disables history on an explicit per-agent
// disable, making that combination unreachable.
func validateSpotlightConfig(cfg *Config) []string {
	var errs []string
	if cfg.Governance.Spotlight != nil {
		mode := cfg.Governance.Spotlight.Mode
		if mode != SpotlightModeDelimiters && mode != SpotlightModeDatamarking {
			errs = append(errs, fmt.Sprintf("governance.spotlight.mode %q is not one of: %s, %s", mode, SpotlightModeDelimiters, SpotlightModeDatamarking))
		}
		if cfg.Governance.Spotlight.MaxToolResultBytes < 0 {
			errs = append(errs, "governance.spotlight.max_tool_result_bytes must be >= 0")
		}
	}
	for name, agent := range cfg.Agents {
		if agent.Spotlight == nil {
			continue
		}
		if agent.Spotlight.Mode != "" {
			errs = append(errs, fmt.Sprintf("agents.%s.spotlight.mode is global-only; configure governance.spotlight.mode", name))
		}
		if agent.Spotlight.MaxToolResultBytes != 0 {
			errs = append(errs, fmt.Sprintf("agents.%s.spotlight.max_tool_result_bytes is global-only; configure governance.spotlight.max_tool_result_bytes", name))
		}
		if agent.Spotlight.Enabled != nil && !*agent.Spotlight.Enabled && agent.Spotlight.HistoryEnabled != nil && *agent.Spotlight.HistoryEnabled {
			errs = append(errs, fmt.Sprintf("agents.%s.spotlight has contradictory enabled=false with history_enabled=true", name))
		}
	}
	return errs
}

// validateInjectionConfig compiles the injection detector's extra/ignore
// patterns (global) so malformed regexes fail at startup rather than at
// first request, and rejects per-agent pattern fields (only enabled/strict
// are configurable per agent).
func validateInjectionConfig(cfg *Config, logger *slog.Logger) []string {
	var errs []string
	if cfg.Governance.Injection != nil {
		errs = append(errs, validatePatternsToList("governance.injection.extra_patterns", cfg.Governance.Injection.ExtraPatterns, logger)...)
		errs = append(errs, validatePatternsToList("governance.injection.ignore_patterns", cfg.Governance.Injection.IgnorePatterns, logger)...)
	}
	for name, agent := range cfg.Agents {
		if agent.Injection == nil {
			continue
		}
		if len(agent.Injection.ExtraPatterns) > 0 {
			errs = append(errs, fmt.Sprintf("agents.%s.injection.extra_patterns is global-only; configure governance.injection.extra_patterns", name))
		}
		if len(agent.Injection.IgnorePatterns) > 0 {
			errs = append(errs, fmt.Sprintf("agents.%s.injection.ignore_patterns is global-only; configure governance.injection.ignore_patterns", name))
		}
		if agent.Injection.Escalation != nil {
			errs = append(errs, fmt.Sprintf("agents.%s.injection.escalation is global-only; configure governance.injection.escalation", name))
		}
	}
	errs = append(errs, validateInjectionEscalation(cfg)...)
	return errs
}

// validateMCPToolStability checks the NENYA-396 tool_stability_ttl_seconds
// surface: negative values are rejected, and stability requires relevance
// selection (tool_search > 0) — mirroring the tool_search_floor rules.
func validateMCPToolStability(name string, mcpCfg *AgentMCPConfig) []string {
	var errors []string
	if mcpCfg.ToolStabilityTTLSeconds < 0 {
		errors = append(errors, fmt.Sprintf("agents.%s.mcp.tool_stability_ttl_seconds %d: must not be negative (0 disables stability)", name, mcpCfg.ToolStabilityTTLSeconds))
	}
	if mcpCfg.ToolStabilityTTLSeconds > 0 && mcpCfg.ToolSearch <= 0 {
		errors = append(errors, fmt.Sprintf("agents.%s.mcp.tool_stability_ttl_seconds set but tool_search is off: stability requires selection enabled", name))
	}
	return errors
}

// validateMCPToolSurfaces validates the MCP tool-injection policy knobs
// (NENYA-162): tool_search is non-negative, include/exclude entries are
// non-empty printable-ASCII names or globs, and tool_search_floor entries are
// EXACT names (the floor matches by equality, so a glob would silently never
// match), and tool_stability_ttl_seconds is validated by
// validateMCPToolStability below.
func validateMCPToolSurfaces(cfg *Config) []string {
	var errors []string
	for name, agent := range cfg.Agents {
		if agent.MCP == nil {
			continue
		}
		if agent.MCP.ToolSearch < 0 {
			errors = append(errors, fmt.Sprintf("agents.%s.mcp.tool_search %d: must not be negative (0 disables selection)", name, agent.MCP.ToolSearch))
		}
		if agent.MCP.ToolSearch == 0 && len(agent.MCP.ToolSearchFloor) > 0 {
			errors = append(errors, fmt.Sprintf("agents.%s.mcp.tool_search_floor set but tool_search is off: the floor only applies with selection enabled", name))
		}
		for _, pat := range agent.MCP.ToolSearchFloor {
			if !validToolName(pat) {
				errors = append(errors, fmt.Sprintf("agents.%s.mcp.tool_search_floor %q: must be an exact non-empty tool name without glob metacharacters or control characters", name, pat))
			}
		}
		errors = append(errors, validateMCPToolStability(name, agent.MCP)...)
	}
	for name, server := range cfg.MCPServers {
		if server.OAuth != nil {
			errors = append(errors, validateMCPOAuth(name, server.OAuth)...)
		}
		for _, list := range [][]string{server.ToolInclude, server.ToolExclude} {
			for _, pat := range list {
				if !validToolPattern(pat) {
					errors = append(errors, fmt.Sprintf("mcp_servers.%s pattern %q: must be a non-empty name/glob without control characters", name, pat))
				}
			}
		}
		errors = append(errors, validateMCPDigests(name, server)...)
	}
	return errors
}

// validateMCPDigests checks one server's tool-integrity config (NENYA-487):
// a digest must be 64-char lowercase hex under a non-empty tool name, and
// the action spelling is closed — an operator typo would otherwise silently
// fall back to "drop" when "drop_all" was meant.
func validateMCPDigests(name string, server MCPServerConfig) []string {
	var errs []string
	for tool, digest := range server.ToolDigests {
		if tool == "" {
			errs = append(errs, fmt.Sprintf("mcp_servers.%s tool_digests: tool name must be non-empty", name))
		}
		if !validDigestHex(digest) {
			errs = append(errs, fmt.Sprintf("mcp_servers.%s tool_digests.%s: must be 64-char lowercase hex (mcp.ToolDigest output)", name, tool))
		}
	}
	switch server.DigestAction {
	case "", "drop", "drop_all":
	default:
		errs = append(errs, fmt.Sprintf("mcp_servers.%s digest_action %q: must be \"drop\" or \"drop_all\"", name, server.DigestAction))
	}
	return errs
}

// validDigestHex reports whether s is exactly 64 lowercase hex characters.
func validDigestHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validateMCPOAuth checks one server's OAuth config (b5288a01 part 1):
// reference and pairing checks run whenever the block EXISTS (flipping
// enabled on later must not detonate on a config that never validated);
// the enabled-gated requirements (store path, redirect) apply only to
// armed servers.
func validateMCPOAuth(name string, o *MCPOAuthConfig) []string {
	var errs []string
	if o.ClientSecret != "" {
		if !IsSecretReference(o.ClientSecret) {
			errs = append(errs, fmt.Sprintf("mcp_servers.%s oauth: client_secret must be a secret reference (env:/file:)", name))
		}
		if o.ClientID == "" {
			errs = append(errs, fmt.Sprintf("mcp_servers.%s oauth: client_secret requires client_id", name))
		}
	}
	if !o.Enabled {
		return errs
	}
	if o.TokenStorePath == "" {
		errs = append(errs, fmt.Sprintf("mcp_servers.%s oauth: enabled requires token_store_path", name))
	}
	if !IsSecretReference(o.SealKey) {
		errs = append(errs, fmt.Sprintf("mcp_servers.%s oauth: seal_key must be a secret reference (env:/file:) — an inline key would sit beside the tokens it seals", name))
	}
	if o.RedirectURI == "" {
		errs = append(errs, fmt.Sprintf("mcp_servers.%s oauth: enabled requires redirect_uri", name))
		return errs
	}
	if msg := validateRedirectURI(name, o.RedirectURI); msg != "" {
		errs = append(errs, msg)
	}
	return errs
}

// validateRedirectURI enforces the RFC 8252 redirect contract: absolute
// http(s), with http restricted to loopback hosts (part 2 binds a
// listener to this string; an authorization code riding plaintext to a
// LAN host is a code-interception surface). Empty string = no complaint
// (the caller reports the missing field).
func validateRedirectURI(name, redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil || !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Sprintf("mcp_servers.%s oauth: redirect_uri must be an absolute http(s) URL (loopback http per RFC 8252), got %q", name, redirectURI)
	}
	if u.Scheme == "http" {
		if host := u.Hostname(); host != "127.0.0.1" && host != "::1" && host != "localhost" {
			return fmt.Sprintf("mcp_servers.%s oauth: http redirect_uri must target loopback (127.0.0.1, ::1, localhost), got %q", name, host)
		}
	}
	return ""
}

// validToolPattern reports whether an include/exclude pattern is sane: a
// non-empty, printable-ASCII name or '*'/'?' glob.
func validToolPattern(pat string) bool {
	if pat == "" {
		return false
	}
	for i := 0; i < len(pat); i++ {
		if pat[i] < 0x21 || pat[i] > 0x7e {
			return false
		}
	}
	return true
}

// validToolName reports whether an exact tool name (the tool_search floor) is
// sane: printable ASCII with no glob metacharacters, which the exact-match
// floor would silently never match.
func validToolName(pat string) bool {
	if !validToolPattern(pat) {
		return false
	}
	return !strings.ContainsAny(pat, "*?")
}

// validateBYOKConfig validates the bring-your-own-key surface (NENYA-195):
// the credential header must be a canonical, gateway-unowned HTTP header name,
// and a global enable with no provider opted in is a warning (it can never
// take effect, which is almost always a mistake).
func validateBYOKConfig(cfg *Config, logger *slog.Logger) []string {
	b := cfg.Governance.BYOK
	if b == nil {
		return nil
	}
	var errors []string
	if b.Header != "" {
		switch {
		case !isValidHeaderToken(b.Header):
			errors = append(errors, fmt.Sprintf("governance.byok.header %q is not a valid HTTP header name", b.Header))
		case textproto.CanonicalMIMEHeaderKey(b.Header) != b.Header:
			errors = append(errors, fmt.Sprintf("governance.byok.header %q: use the canonical header name %q", b.Header, textproto.CanonicalMIMEHeaderKey(b.Header)))
		case strings.EqualFold(b.Header, "Authorization"):
			errors = append(errors, "governance.byok.header must not be Authorization: the caller's gateway token rides there, and an upstream credential must not be able to masquerade as it")
		case reservedProviderHeaders[strings.ToLower(b.Header)]:
			errors = append(errors, fmt.Sprintf("governance.byok.header %q is a header the gateway sets or forwards itself; the credential would ride upstream as metadata and leak into provider logs", b.Header))
		}
	}
	if !b.Enabled {
		return errors
	}
	optedIn := 0
	for _, p := range cfg.Providers {
		if p.AllowBYOK != nil && *p.AllowBYOK {
			optedIn++
		}
	}
	if optedIn == 0 && logger != nil {
		logger.Warn("governance.byok is enabled but no provider declares allow_byok: a caller-supplied credential can never be used")
	}
	return errors
}

// validateAutoCacheBreakpointsConfig WARNS (never fails the load) when an
// agent opts into automatic cache-breakpoint anchoring while the prefix cache
// is disabled: every dispatch would record a skipped_disabled outcome, which is
// almost certainly a configuration mistake rather than an intent, but it is a
// legal one (the prefix cache can be enabled later without touching the agent
// config) — NENYA-185.
func validateAutoCacheBreakpointsConfig(cfg *Config, logger *slog.Logger) []string {
	if cfg.PrefixCache.Enabled || logger == nil {
		return nil
	}
	for name, agent := range cfg.Agents {
		if agent.AutoCacheBreakpoints != nil && *agent.AutoCacheBreakpoints {
			logger.Warn("auto_cache_breakpoints is enabled while prefix_cache is disabled: anchoring can never happen (every dispatch records skipped_disabled)",
				"agent", name)
		}
	}
	return nil
}

// validateParamCompatConfig validates the target axis of the param-compat
// rules (NENYA-179): token_field names the token-cap spelling a target
// requires, and a typo would rename the payload's only cap to a junk key —
// the cap would be lost with no error, only an unknown-field report.
func validateParamCompatConfig(cfg *Config) []string {
	var errors []string
	for i, rule := range cfg.Governance.ParamCompat {
		if rule.ModelPrefix == "" && (rule.TokenField != "" || len(rule.IntTypedParams) > 0) {
			errors = append(errors, fmt.Sprintf(
				"governance.param_compat[%d] declares the target axis (token_field/int_typed_params) with no model_prefix, so it can never match a target",
				i))
		}
		switch strings.TrimSpace(rule.TokenField) {
		case "", "max_tokens", "max_completion_tokens":
		default:
			errors = append(errors, fmt.Sprintf(
				"governance.param_compat[%d].token_field must be one of max_tokens, max_completion_tokens, got %q",
				i, rule.TokenField))
		}
		for _, param := range rule.IntTypedParams {
			switch strings.TrimSpace(param) {
			case "max_tokens", "max_completion_tokens":
			default:
				errors = append(errors, fmt.Sprintf(
					"governance.param_compat[%d].int_typed_params contains %q, which no target-aware coercion applies to",
					i, param))
			}
		}
	}
	return errors
}

// validateToolSchemaCompatConfig checks the tool-schema dialect rules
// (4a01f289): a rule that can never match a target (no prefix) or can
// never transform a schema (no dialect axis) is dead config — a typo
// would silently leave a strict target failing its schema contract.
func validateToolSchemaCompatConfig(cfg *Config) []string {
	var errors []string
	for i, rule := range cfg.Governance.ToolSchemaCompat {
		if rule.ModelPrefix == "" {
			errors = append(errors, fmt.Sprintf(
				"governance.tool_schema_compat[%d] declares no model_prefix, so it can never match a target",
				i))
		}
		if !rule.StrictOpenAI {
			errors = append(errors, fmt.Sprintf(
				"governance.tool_schema_compat[%d] declares no dialect axis (strict_openai), so it can never transform a schema",
				i))
		}
	}
	return errors
}

// validateInjectionEscalation checks the tier-2 classifier config: band
// ordering, budget, and the engine reference (presence here; concrete
// target resolution happens in resolveEngineRefs during ApplyDefaults).
func validateInjectionEscalation(cfg *Config) []string {
	esc := cfg.Governance.Injection.GetEscalation()
	if esc == nil {
		return nil
	}
	var errs []string
	// GetEscalation guarantees Enabled; an empty engine reference would
	// silently no-op at runtime, breaking the fail-closed contract.
	if esc.Engine == nil || (esc.Engine.AgentName == "" && esc.Engine.Provider == "") {
		errs = append(errs, "governance.injection.escalation.enabled requires engine (agent reference, provider/model shorthand, or inline object)")
	}
	if esc.MinScore < 1 {
		errs = append(errs, "governance.injection.escalation.min_score must be >= 1")
	}
	if esc.MaxScore < 0 {
		errs = append(errs, "governance.injection.escalation.max_score must be >= 0")
	}
	if esc.MaxScore > 0 && esc.MaxScore <= esc.MinScore {
		errs = append(errs, "governance.injection.escalation.max_score must be greater than min_score")
	}
	if esc.PerRequestLimit < 0 {
		errs = append(errs, "governance.injection.escalation.per_request_limit must be >= 0")
	}
	if esc.MaxBytes < 0 {
		errs = append(errs, "governance.injection.escalation.max_bytes must be >= 0")
	}
	return errs
}

func validateTFIDFQuerySource(source string) []string {
	switch source {
	case "", "prior_messages", "self":
		return nil
	default:
		return []string{fmt.Sprintf("governance.tfidf_query_source: invalid value %q, must be empty, \"prior_messages\", or \"self\"", source)}
	}
}

var validAgentStrategies = map[string]bool{
	"":            true,
	"round-robin": true,
	"fallback":    true,
	"sticky":      true,
}

func validateAgentStrategies(agents map[string]AgentConfig) []string {
	var errs []string
	for name, agent := range agents {
		if !validAgentStrategies[agent.Strategy] {
			errs = append(errs, fmt.Sprintf("agents[%q].strategy: invalid value %q, must be one of round-robin, fallback, sticky", name, agent.Strategy))
		}
		switch agent.StickyProvider {
		case "", "off", "lenient", "strict":
		default:
			errs = append(errs, fmt.Sprintf("agents[%q].sticky_provider: invalid value %q, must be one of off, lenient, strict", name, agent.StickyProvider))
		}
		switch agent.CacheAware {
		case "", CacheAwareOff, CacheAwareAuto, CacheAwareForce:
		default:
			errs = append(errs, fmt.Sprintf("agents[%q].cache_aware: invalid value %q, must be one of off, auto, force", name, agent.CacheAware))
		}
	}
	return errs
}

// validateTokenCalibration validates the NENYA-135 cl100k drift-correction
// knobs: the decay must be a strict per-record retain factor in (0, 1) and
// the clamps must stay ordered and non-negative.
func validateTokenCalibration(cfg *TokenCalibrationConfig) []string {
	if cfg == nil {
		return nil
	}
	var errs []string
	if cfg.MinObservations < 0 {
		errs = append(errs, fmt.Sprintf("governance.token_calibration.min_observations must be non-negative (0 uses the default), got %d", cfg.MinObservations))
	}
	if cfg.Decay != 0 && (math.IsNaN(cfg.Decay) || cfg.Decay <= 0 || cfg.Decay >= 1) {
		errs = append(errs, fmt.Sprintf("governance.token_calibration.decay must be in (0, 1), got %v", cfg.Decay))
	}
	if cfg.RatioClampMin < 0 {
		errs = append(errs, fmt.Sprintf("governance.token_calibration.ratio_clamp_min must be non-negative, got %v", cfg.RatioClampMin))
	}
	if math.IsNaN(cfg.RatioClampMax) || (cfg.RatioClampMax != 0 && cfg.RatioClampMax < cfg.RatioClampMin) {
		errs = append(errs, fmt.Sprintf("governance.token_calibration.ratio_clamp_max (%v) must be >= ratio_clamp_min (%v)", cfg.RatioClampMax, cfg.RatioClampMin))
	}
	// A max below the default min with min unset would be silently dropped
	// by resolution (clamped to defaults) — reject it explicitly.
	if cfg.RatioClampMax > 0 && cfg.RatioClampMin == 0 && cfg.RatioClampMax < DefaultTokenCalibrationClampMin {
		errs = append(errs, fmt.Sprintf("governance.token_calibration.ratio_clamp_max (%v) is below the default ratio_clamp_min (%v); set ratio_clamp_min too", cfg.RatioClampMax, DefaultTokenCalibrationClampMin))
	}
	return errs
}

// maxSlowCallThresholdSeconds caps governance/agents slow_call_threshold_seconds
// (24 hours). A longer threshold would make the slow-call breaker unreachable by
// design, which is what "disabled" is for.
const maxSlowCallThresholdSeconds = 86400

// maxGovernanceSecondsCap is the 24-hour ceiling for second-valued
// governance knobs that clamp in their Effective methods (currently the
// reasoning-class header wait; same value as the slow-call cap by design —
// migrate the remaining 86400 literals here if more knobs adopt clamping).
const maxGovernanceSecondsCap = maxSlowCallThresholdSeconds

// MaxStickySessionTTLSeconds caps agents[].sticky_session_ttl_seconds (24
// hours). Exported so the proxy's runtime clamp uses the same value.
const MaxStickySessionTTLSeconds = 86400

func validateStickySessionTTL(agents map[string]AgentConfig) []string {
	var errs []string
	for name, agent := range agents {
		// Pins and affinity resolve for EVERY strategy (NENYA-29): non-sticky
		// agents still use the pin for credential-only affinity, so the TTL is
		// validated regardless of strategy (NENYA-196).
		if agent.StickySessionTTLSeconds < 0 {
			errs = append(errs, fmt.Sprintf("agents[%q].sticky_session_ttl_seconds must be non-negative, got %d", name, agent.StickySessionTTLSeconds))
		}
		if agent.StickySessionTTLSeconds > MaxStickySessionTTLSeconds {
			errs = append(errs, fmt.Sprintf("agents[%q].sticky_session_ttl_seconds exceeds maximum allowed value (%d seconds / 24 hours), got %d", name, MaxStickySessionTTLSeconds, agent.StickySessionTTLSeconds))
		}
	}
	return errs
}

// validateAgentMCPReferences rejects agents that reference MCP servers which
// do not exist (NENYA-196): a dangling name disables the agent's tools at
// request time (the client lookup misses, with only a per-request warning),
// which is exactly the kind of unsafe state that must be unrepresentable at
// load.
func validateAgentMCPReferences(cfg *Config) []string {
	var errs []string
	for name, agent := range cfg.Agents {
		if agent.MCP == nil {
			continue
		}
		for i, server := range agent.MCP.Servers {
			if server == "" {
				errs = append(errs, fmt.Sprintf("agents[%q].mcp.servers[%d]: empty server name", name, i))
				continue
			}
			if _, ok := cfg.MCPServers[server]; !ok {
				errs = append(errs, fmt.Sprintf("agents[%q].mcp.servers[%d]: unknown mcp_servers[%q]", name, i, server))
			}
		}
	}
	// Deliberately not validated: a model entry may set provider_rgx, which
	// supersedes provider, so a reference check on provider would reject valid
	// configurations; a genuinely unknown provider is reported at target-build
	// time.
	return errs
}

// validateSecretAgentScopes rejects API keys whose allowed_agents list
// references an agent that does not exist (NENYA-196): the key would be
// denied that agent at request time, and a typo is indistinguishable from an
// intentional restriction. Admin keys are exempt (AuthorizeAgent returns true
// for admin before consulting the list, so the field is inert for them).
// Auto-generated agents (discovery enabled with auto_agents) are created after
// validation, so the reference check is skipped in that mode; an empty list is
// the documented backward-compatible "all agents" grant and only warrants a
// warning for keys that can reach the chat routes.
func validateSecretAgentScopes(cfg *Config, secrets *SecretsConfig, logger *slog.Logger) []string {
	if secrets == nil {
		return nil
	}
	autoAgents := cfg.Discovery.Enabled != nil && *cfg.Discovery.Enabled &&
		cfg.Discovery.AutoAgents != nil && *cfg.Discovery.AutoAgents
	var errs []string
	for name, key := range secrets.ApiKeys {
		if !key.Enabled || authKeyIsAdmin(key) {
			continue
		}
		if len(key.AllowedAgents) == 0 {
			if authKeyCanChat(key) && logger != nil {
				logger.Warn("api key grants access to every agent wherever agent scoping applies (empty allowed_agents)",
					"key", name,
					"note", "set allowed_agents to restrict the chat routes; admin keys are unaffected")
			}
			continue
		}
		if autoAgents {
			continue
		}
		for _, allowed := range key.AllowedAgents {
			if allowed == "" {
				errs = append(errs, fmt.Sprintf("api_keys[%q].allowed_agents: empty agent name", name))
				continue
			}
			if _, ok := cfg.Agents[allowed]; !ok {
				errs = append(errs, fmt.Sprintf("api_keys[%q].allowed_agents: unknown agent %q", name, allowed))
			}
		}
	}
	return errs
}

// authKeyIsAdmin reports whether the key carries the admin role.
func authKeyIsAdmin(key ApiKey) bool {
	for _, role := range key.Roles {
		if role == RoleAdmin {
			return true
		}
	}
	return false
}

// authKeyCanChat reports whether the key can reach the agent-scoped chat
// routes: a user role can (unless an endpoint allowlist excludes them), and
// read-only keys cannot. An endpoint allowlist overrides role defaults, so a
// read-only key explicitly allowed onto the chat routes is treated as
// chat-capable too. Admin keys never reach this helper (they are exempt from
// the scope check).
func authKeyCanChat(key ApiKey) bool {
	// An endpoint allowlist overrides role defaults, so it decides on its own:
	// chat-capable only when it names one of the chat routes.
	if len(key.AllowedEndpoints) > 0 {
		for _, endpoint := range key.AllowedEndpoints {
			if endpoint == "POST /v1/chat/completions" || endpoint == "POST /v1/messages" {
				return true
			}
		}
		return false
	}
	// Read-only narrows the key to GET monitoring surfaces (AuthorizeEndpoint),
	// so a read-only role denies the POST chat routes regardless of any other
	// role on the key.
	for _, role := range key.Roles {
		if role == RoleReadOnly {
			return false
		}
	}
	for _, role := range key.Roles {
		if role == RoleUser {
			return true
		}
	}
	return false
}

// validateMCPServerConfigs validates each configured MCP server (NENYA-183):
// the URL must be an absolute http(s) URL with a host and no embedded
// credentials, plaintext http is refused for non-local hosts, required
// header names must be well-formed, and the timeouts must be non-negative.
func validateMCPServerConfigs(cfg *Config, logger *slog.Logger) []string {
	var errs []string
	names := make([]string, 0, len(cfg.MCPServers))
	for name := range cfg.MCPServers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		server := cfg.MCPServers[name]
		if server.URL == "" {
			errs = append(errs, fmt.Sprintf("mcp_servers[%q].url is required", name))
		} else {
			errs = append(errs, validateMCPServerURL(name, server.URL)...)
		}
		if server.Timeout < 0 {
			errs = append(errs, fmt.Sprintf("mcp_servers[%q].timeout must be non-negative, got %d", name, server.Timeout))
		}
		if server.KeepAliveInterval < 0 {
			errs = append(errs, fmt.Sprintf("mcp_servers[%q].keep_alive_interval must be non-negative, got %d", name, server.KeepAliveInterval))
		}
		switch server.Transport {
		case "", "sse", "streamable", "auto":
			// Valid: "" and "sse" are the legacy default spelling.
		default:
			errs = append(errs, fmt.Sprintf("mcp_servers[%q].transport: invalid value %q (must be empty, \"sse\", \"streamable\", or \"auto\")", name, server.Transport))
		}
		for i, header := range server.RequiredHeaders {
			if strings.TrimSpace(header) == "" {
				errs = append(errs, fmt.Sprintf("mcp_servers[%q].required_headers[%d]: empty header name", name, i))
				continue
			}
			// AUD-19 (NENYA-223): names match case-insensitively at runtime,
			// so a spelling mismatch is no longer fatal — but a header that is
			// declared required and NOT configured at all still fails closed
			// with 503 on every request selecting the server. Surface it at
			// load (Warn, not an error: a header may legitimately arrive from
			// an environment-specific deployment overlay).
			if !serverHasHeader(server.Headers, header) {
				logger.Warn("mcp server declares a required header that is not configured; requests selecting it will fail closed",
					"server", name, "header", header)
			}
		}
		// NENYA-372: a malformed {secret:...} reference is an operator typo
		// (unclosed, empty path, nested braces) — fail the load loudly.
		// Well-formed references pass here; whether they RESOLVE is decided
		// at transport construction, fail-closed per server.
		headerNames := make([]string, 0, len(server.Headers))
		for header := range server.Headers {
			headerNames = append(headerNames, header)
		}
		slices.Sort(headerNames)
		for _, header := range headerNames {
			if err := ValidateHeaderSecretRefs(header, server.Headers[header]); err != nil {
				errs = append(errs, fmt.Sprintf("mcp_servers[%q].headers: malformed secret reference: %v", name, err))
			}
		}
	}
	return errs
}

// validateMCPServerURL enforces the MCP server origin policy: absolute
// http(s), a host, no userinfo (credentials must live in headers, never in a
// URL that diagnostics may print), and no plaintext http for a non-local host
// — a remote tool server reached over cleartext exposes both the credential
// and the tool traffic.
func validateMCPServerURL(name, raw string) []string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return []string{fmt.Sprintf("mcp_servers[%q].url is not a valid URL: %v", name, err)}
	}
	var errs []string
	switch parsed.Scheme {
	case "http", "https":
	default:
		errs = append(errs, fmt.Sprintf("mcp_servers[%q].url: unsupported scheme %q (must be http or https)", name, parsed.Scheme))
	}
	if parsed.Hostname() == "" {
		errs = append(errs, fmt.Sprintf("mcp_servers[%q].url: missing host", name))
	}
	if parsed.User != nil {
		errs = append(errs, fmt.Sprintf("mcp_servers[%q].url must not embed credentials; put them in headers", name))
	}
	if parsed.Scheme == "http" && parsed.Hostname() != "" && !isLocalMCPHost(parsed.Hostname()) {
		errs = append(errs, fmt.Sprintf("mcp_servers[%q].url: plaintext http is only allowed for local hosts (loopback/private); use https for %q", name, parsed.Hostname()))
	}
	return errs
}

// isLocalMCPHost reports whether a host is loopback, private, or a local
// name, i.e. a host for which plaintext http does not leave the machine or
// the private network.
func isLocalMCPHost(host string) bool {
	lower := strings.ToLower(strings.TrimSuffix(host, "."))
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return true
	}
	ip := net.ParseIP(lower)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() {
		// IsUnspecified covers 0.0.0.0/::, the conventional "bind every local
		// interface" address, which dials as loopback on Linux.
		return true
	}
	// Link-local unicast (169.254.0.0/16, fe80::/10) is NOT treated as local:
	// the cloud metadata endpoint lives there and the tool-argument guard
	// denies it explicitly, so blessing it here would contradict that policy.
	return false
}

// validateAPIKeyToolGrants validates api_keys[].allowed_tools syntax and
// server references (NENYA-183): entries must be non-empty, and a namespaced
// entry ("server__tool" / "server__*") must name a configured MCP server, so a
// typo cannot silently produce a key that can invoke nothing (or, worse, a
// grant the operator believes is narrower than it is).
func validateAPIKeyToolGrants(cfg *Config, secrets *SecretsConfig) []string {
	if secrets == nil {
		return nil
	}
	names := make([]string, 0, len(secrets.ApiKeys))
	for name := range secrets.ApiKeys {
		names = append(names, name)
	}
	slices.Sort(names)
	var errs []string
	for _, name := range names {
		key := secrets.ApiKeys[name]
		if !key.Enabled {
			continue
		}
		for i, tool := range key.AllowedTools {
			if strings.TrimSpace(tool) == "" {
				errs = append(errs, fmt.Sprintf("api_keys[%q].allowed_tools[%d]: empty tool name", name, i))
				continue
			}
			server, _, found := strings.Cut(tool, "__")
			if !found {
				// Bare tool name: matched against the tool's own name on any
				// server, so there is no server reference to validate.
				continue
			}
			if server == "" {
				errs = append(errs, fmt.Sprintf("api_keys[%q].allowed_tools[%d]: missing server prefix in %q", name, i, tool))
				continue
			}
			if _, ok := cfg.MCPServers[server]; !ok {
				errs = append(errs, fmt.Sprintf("api_keys[%q].allowed_tools[%d]: unknown mcp_servers[%q]", name, i, server))
			}
		}
	}
	return errs
}

// ValidateConfigReferences runs the reference/identity cross-checks that must
// hold at boot, on -validate, and on SIGHUP reload (NENYA-196): identity-
// referencing configuration (API-key agent scopes, agent MCP server
// references) must name sources that exist, and session-affinity settings must
// be in range. It takes both documents because the API-key scopes live in
// secrets while the referenced agents live in the config.
func ValidateConfigReferences(cfg *Config, secrets *SecretsConfig, logger *slog.Logger) []string {
	if cfg == nil {
		return nil
	}
	var errs []string
	errs = append(errs, validateStickySessionTTL(cfg.Agents)...)
	errs = append(errs, validateAgentNames(cfg.Agents)...)
	errs = append(errs, validateAgentBreakerThresholds(cfg.Agents)...)
	errs = append(errs, validateAgentSlowCallThresholds(cfg.Agents)...)
	errs = append(errs, validateAgentMCPReferences(cfg)...)
	errs = append(errs, validateSecretAgentScopes(cfg, secrets, logger)...)
	errs = append(errs, validateSecretValues(secrets)...)
	errs = append(errs, validateMCPServerConfigs(cfg, logger)...)
	errs = append(errs, validateAPIKeyToolGrants(cfg, secrets)...)
	return errs
}

func validateModelRegistryErrors(logger *slog.Logger) []string {
	errors := []string{}
	for modelID, entry := range ModelRegistry {
		if err := entry.Validate(); err != nil {
			errors = append(errors, fmt.Sprintf("model_registry[%q]: %v", modelID, err))
		}
	}
	return errors
}

func validateEntropyConfig(sf BouncerConfig) []string {
	if !sf.EntropyEnabled {
		return nil
	}

	errors := []string{}
	if sf.EntropyThreshold <= 0 || sf.EntropyThreshold > 8.0 {
		errors = append(errors, "bouncer.entropy_threshold must be between 0 and 8.0")
	}
	if sf.EntropyMinToken < 8 {
		errors = append(errors, "bouncer.entropy_min_token must be >= 8")
	}
	return errors
}

// validateModelsHiddenConfig rejects invalid models_hidden patterns at the
// RAW config level (NENYA-200): ResolveProviders skips a provider whose
// patterns fail to compile, so the resolved-map check never sees it — the
// raw pass is the real gate.
func validateModelsHiddenConfig(cfg *Config) []string {
	errors := []string{}
	for name, pc := range cfg.Providers {
		if _, err := CompileModelsHidden(pc.ModelsHidden); err != nil {
			errors = append(errors, fmt.Sprintf("providers[%q]: %v", name, err))
		}
	}
	return errors
}

// validateHeaderFilters rejects empty header names, non-canonical header
// names, and empty filter patterns in providers.<name>.header_filters
// (NENYA-201): an empty pattern would match every value (never what the
// operator meant), and a non-canonical name would never match a dispatch
// header (the rejection also rules out case-variant duplicates, since only
// one spelling per header is canonical).
func validateHeaderFilters(provider string, filters map[string]HeaderFilter) []string {
	errors := []string{}
	for header, filter := range filters {
		if header == "" {
			errors = append(errors, fmt.Sprintf("providers[%q].header_filters: header name must not be empty", provider))
			continue
		}
		if canonical := textproto.CanonicalMIMEHeaderKey(header); canonical != header {
			errors = append(errors, fmt.Sprintf("providers[%q].header_filters[%q]: use the canonical header name %q", provider, header, canonical))
		}
		for _, patterns := range [][]string{filter.Allow, filter.Deny} {
			for _, p := range patterns {
				if p == "" {
					errors = append(errors, fmt.Sprintf("providers[%q].header_filters[%q]: patterns must not be empty", provider, header))
				}
			}
		}
	}
	return errors
}

// headerTokenExtra are the non-alphanumeric characters an HTTP header field
// name may contain (RFC 9110 tchar).
const headerTokenExtra = "!#$%&'*+-.^_`|~"

// isValidHeaderToken reports whether name is a syntactically valid HTTP
// header field name (RFC 9110 token): the provider's idempotency_header is
// written straight onto an outbound request, so a malformed value must be
// rejected at startup rather than making every dispatch fail (NENYA-165).
func isValidHeaderToken(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !isAlnum && !strings.ContainsRune(headerTokenExtra, rune(c)) {
			return false
		}
	}
	return true
}

// reservedProviderHeaders are the outbound headers the gateway populates
// itself at dispatch. A provider declaring one of these as its idempotency
// header would have the key overwrite the gateway's own value (NENYA-165), so
// they are rejected at load. KEEP IN SYNC with the dispatch sets: the auth
// injectors (internal/adapter/*.InjectAuth — Authorization, x-api-key, api-key,
// x-goog-api-key, anthropic-version, HTTP-Referer/X-Title on OpenRouter),
// buildUpstreamRequest's transport/tracing/session-identity headers, its
// client passthrough allowlist, and this repository's own binding header.
// config cannot import internal/adapter, so the list is a mirror: a name
// missing here would clobber the gateway's value on every dispatch.
var reservedProviderHeaders = map[string]bool{
	"authorization":                true,
	"x-api-key":                    true,
	"api-key":                      true,
	"x-goog-api-key":               true,
	"anthropic-version":            true,
	"http-referer":                 true,
	"x-title":                      true,
	"content-type":                 true,
	"content-length":               true,
	"host":                         true,
	"user-agent":                   true,
	"accept-encoding":              true,
	"connection":                   true,
	"traceparent":                  true,
	"tracestate":                   true,
	"session-id":                   true,
	"session_id":                   true,
	"anthropic-beta":               true,
	"x-opencode-session":           true,
	"x-opencode-session-id":        true,
	"x-opencode-parent-session-id": true,
	"x-request-id":                 true,
	"x-correlation-id":             true,
	"x-trace-id":                   true,
	"x-nenya-idempotency-body":     true,
}

// validateProviderOptions validates the per-provider enum- and name-valued
// option fields on the RAW config, so it also runs for the paths that do not
// resolve providers (a `-validate` without ping, and the SIGHUP reload).
func validateProviderOptions(cfg *Config) []string {
	errors := []string{}
	for name, provider := range cfg.Providers {
		errors = append(errors, validateProviderOptionFields(name, &provider)...)
	}
	return errors
}

// validateProviderOptionFields validates one provider's option fields.
func validateProviderOptionFields(name string, provider *ProviderConfig) []string {
	var errors []string
	switch provider.CacheAffinity {
	case "", "body", "header":
		// valid (NENYA-158)
	default:
		errors = append(errors, fmt.Sprintf("providers[%q].cache_affinity must be body or header, got %q", name, provider.CacheAffinity))
	}
	if header := derefString(provider.IdempotencyHeader); header != "" {
		switch {
		case !isValidHeaderToken(header):
			errors = append(errors, fmt.Sprintf("providers[%q].idempotency_header %q is not a valid HTTP header name", name, header))
		case textproto.CanonicalMIMEHeaderKey(header) != header:
			errors = append(errors, fmt.Sprintf("providers[%q].idempotency_header %q: use the canonical header name %q", name, header, textproto.CanonicalMIMEHeaderKey(header)))
		case reservedProviderHeaders[strings.ToLower(header)]:
			errors = append(errors, fmt.Sprintf("providers[%q].idempotency_header %q is a header the gateway sets itself; the idempotency key would overwrite it", name, header))
		}
	}
	switch policy := derefString(provider.ThoughtSignaturePolicy); policy {
	case "", "strip", "placeholder", "passthrough":
		// valid (NENYA-50)
	default:
		errors = append(errors, fmt.Sprintf("providers[%q].thought_signature_policy must be one of strip, placeholder, passthrough, got %q", name, policy))
	}
	return errors
}

// validateProviderTransportKnobs checks the transport-level timeout and
// pool-floor knobs for one provider (754306f6 added the H2 liveness windows
// and the pool floor): negatives would poison the transport's duration
// arithmetic, and values beyond the caps would defeat the bounded-estimate
// doctrine.
func validateProviderTransportKnobs(name string, provider *Provider) []string {
	var errors []string
	if provider.ResponseHeaderTimeoutSeconds < 0 {
		errors = append(errors, fmt.Sprintf("providers[%q].response_header_timeout_seconds must be non-negative (set to 0 to fall back to timeout_seconds or the 30s default), got %d", name, provider.ResponseHeaderTimeoutSeconds))
	}
	if provider.ResponseHeaderTimeoutSeconds > MaxTimeoutSeconds {
		errors = append(errors, fmt.Sprintf("providers[%q].response_header_timeout_seconds exceeds maximum allowed value (%d seconds / 24 hours), got %d", name, MaxTimeoutSeconds, provider.ResponseHeaderTimeoutSeconds))
	}
	if provider.H2PingTimeoutSeconds < 0 {
		errors = append(errors, fmt.Sprintf("providers[%q].h2_ping_timeout_seconds must be non-negative (0 = Go default), got %d", name, provider.H2PingTimeoutSeconds))
	}
	if provider.H2PingTimeoutSeconds > MaxH2PingTimeoutSeconds {
		errors = append(errors, fmt.Sprintf("providers[%q].h2_ping_timeout_seconds exceeds maximum allowed value (%d seconds / 1 hour), got %d", name, MaxH2PingTimeoutSeconds, provider.H2PingTimeoutSeconds))
	}
	if provider.MaxIdleConnsPerHost < 0 {
		errors = append(errors, fmt.Sprintf("providers[%q].max_idle_conns_per_host must be non-negative (0 = fleet default 10), got %d", name, provider.MaxIdleConnsPerHost))
	}
	if provider.MaxIdleConnsPerHost > 1000 {
		errors = append(errors, fmt.Sprintf("providers[%q].max_idle_conns_per_host exceeds maximum allowed value (1000), got %d", name, provider.MaxIdleConnsPerHost))
	}
	return errors
}

func validateProviders(ctx context.Context, providers map[string]*Provider, network *NetworkConfig, logger *slog.Logger) []string {
	errors := []string{}
	for name, provider := range providers {
		errors = append(errors, validateProviderTransportKnobs(name, provider)...)
		if _, err := CompileNonChatModels(provider.NonChatModels); err != nil {
			errors = append(errors, fmt.Sprintf("providers[%q]: %v", name, err))
		}

		errors = append(errors, validateHeaderFilters(name, provider.HeaderFilters)...)
		if provider.StreamIdleTimeoutSeconds < 0 {
			errors = append(errors, fmt.Sprintf("providers[%q].stream_idle_timeout_seconds must be non-negative (set to 0 to use global default), got %d", name, provider.StreamIdleTimeoutSeconds))
		}
		if provider.StreamIdleTimeoutSeconds > 86400 {
			errors = append(errors, fmt.Sprintf("providers[%q].stream_idle_timeout_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got %d", name, provider.StreamIdleTimeoutSeconds))
		}
		if b := provider.StreamBootstrapBufferBytes; b != nil {
			if *b < 0 {
				errors = append(errors, fmt.Sprintf("providers[%q].stream_bootstrap_buffer_bytes must be non-negative (nil = inherit global, 0 = off), got %d", name, *b))
			}
			if *b > MaxBootstrapBufferBytes {
				errors = append(errors, fmt.Sprintf("providers[%q].stream_bootstrap_buffer_bytes exceeds maximum allowed value (%d bytes), got %d", name, MaxBootstrapBufferBytes, *b))
			}
		}
		if provider.APIKey == "" {
			logger.Warn("provider has no API key configured", "provider", name)
			continue
		}

		logger.Info("validating provider", "provider", name, "url", provider.URL)
		if err := validateProvider(ctx, name, provider, network, logger); err != nil {
			errors = append(errors, fmt.Sprintf("%s: %v", name, err))
			logger.Error("provider validation failed", "provider", name, "err", err)
		} else {
			logger.Info("provider validation passed", "provider", name)
		}
	}
	return errors
}

// validationClientFor builds an HTTP client honoring a provider's effective
// CA bundle and egress proxy (NENYA-137): validation pings must traverse the
// same network path as runtime dispatches. The Ollama engine probe passes
// the provider's explicit overrides; the local-engine probe passes empty
// (environment default; loopback is never proxied). The transport carries
// the explicit TLS floor.
func validationClientFor(caBundle, proxyURL string) (*http.Client, error) {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if proxy, proxyErr := netutil.ProxyOrDefault(proxyURL); proxyErr == nil {
		transport.Proxy = proxy
	} // invalid explicit proxy: env default (startup validation rejects it first)
	if caBundle != "" {
		pool, err := netutil.LoadCABundle(caBundle)
		if err != nil {
			return nil, err
		}
		transport.TLSClientConfig = &tls.Config{MinVersion: netutil.MinTLSVersion, RootCAs: pool}
	}
	netutil.ApplyTransportSecurity(transport)
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}, nil
}

func validateProvider(ctx context.Context, name string, provider *Provider, network *NetworkConfig, logger *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	return validateWithMinimalRequest(ctx, provider, network, logger)
}

func validateWithMinimalRequest(ctx context.Context, provider *Provider, network *NetworkConfig, logger *slog.Logger) error {
	// Mirror the runtime proxy split: ollama-format providers are
	// explicit-only on the proxy (loopback-safe), everything else inherits
	// the fleet proxy; the fleet CA is inherited by both.
	proxyURL := provider.EffectiveProxyURL(network)
	if strings.EqualFold(provider.ApiFormat, "ollama") || strings.EqualFold(provider.Name, "ollama") {
		proxyURL = provider.ProxyURL
	}
	client, err := validationClientFor(provider.EffectiveCABundle(network), proxyURL)
	if err != nil {
		return fmt.Errorf("build validation client: %w", err)
	}
	defer client.CloseIdleConnections()

	buildRequest := func() (*http.Request, error) {
		// A fresh request per attempt: retries after a body-consuming
		// failure would otherwise send a 0-byte body against the original
		// ContentLength.
		payload := `{"model":"test","messages":[{"role":"user","content":"hello"}],"stream":false,"max_tokens":1}`
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, provider.URL, strings.NewReader(payload))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %v", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		if authErr := applyAuthHeader(req, provider); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		return req, nil
	}

	resp, err := doWithRetryResp(ctx, 3, func() (*http.Response, error) {
		req, reqErr := buildRequest()
		if reqErr != nil {
			return nil, reqErr
		}
		r, doErr := client.Do(req)
		if doErr != nil {
			if r != nil {
				_ = r.Body.Close()
			}
			return nil, doErr
		}
		if r.StatusCode >= 500 {
			_ = r.Body.Close()
			return nil, fmt.Errorf("upstream error: %d", r.StatusCode)
		}
		return r, nil
	})
	if err != nil {
		return fmt.Errorf("request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("API key rejected (HTTP 401)")
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
}

func applyAuthHeader(req *http.Request, provider *Provider) error {
	switch provider.AuthStyle {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
	case "bearer+x-goog":
		req.Header.Set("Authorization", "Bearer "+provider.APIKey)
		req.Header.Set("X-Goog-Api-Key", provider.APIKey)
	case "none":
	default:
		return fmt.Errorf("unsupported auth style: %s", provider.AuthStyle)
	}
	return nil
}

func validatePatternsToList(label string, patterns []string, logger *slog.Logger) []string {
	var errs []string
	for i, p := range patterns {
		if _, err := regexp.Compile(p); err != nil {
			msg := fmt.Sprintf("%s[%d]: %v", label, i, err)
			errs = append(errs, msg)
			logger.Error("pattern compile failed", "label", label, "index", i, "pattern", p, "err", err)
		}
	}
	return errs
}

// OllamaHealthURL derives the health check URL (/api/tags) from an
// Ollama engine URL by stripping common suffixes (e.g., /v1/chat/completions,
// /api/generate).
func OllamaHealthURL(engineURL string) string {
	const nativeSuffix = "/api/generate"
	const openaiSuffix = "/v1/chat/completions"
	if strings.HasSuffix(engineURL, nativeSuffix) {
		return engineURL[:len(engineURL)-len(nativeSuffix)] + "/api/tags"
	}
	if strings.HasSuffix(engineURL, openaiSuffix) {
		return engineURL[:len(engineURL)-len(openaiSuffix)] + "/api/tags"
	}
	return engineURL
}

func validateOllamaHealth(ctx context.Context, ollamaURL, caBundle, proxyURL string) bool {
	healthURL := OllamaHealthURL(ollamaURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, http.NoBody)
	if err != nil {
		return false
	}
	validationHTTPClient, clientErr := validationClientFor(caBundle, proxyURL)
	if clientErr != nil {
		return false
	}
	defer validationHTTPClient.CloseIdleConnections()
	resp, err := validationHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer closeBody(resp)
	return resp.StatusCode == http.StatusOK
}

func doWithRetryResp(ctx context.Context, maxAttempts int, fn func() (*http.Response, error)) (*http.Response, error) {
	if maxAttempts <= 1 {
		return fn()
	}

	var lastErr error
	for attempt := range maxAttempts {
		resp, err := fn()
		if err != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			lastErr = err
			if attempt == maxAttempts-1 {
				return nil, lastErr
			}
			backoff := calculateBackoff(attempt)
			timer := time.NewTimer(backoff)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
			continue
		}
		return resp, nil
	}
	return nil, lastErr
}

func calculateBackoff(attempt int) time.Duration {
	base := 500 * time.Millisecond
	maxDelay := 8 * time.Second
	delay := base
	for range attempt {
		delay *= 2
		if delay >= maxDelay {
			return maxDelay
		}
	}
	jitter := time.Duration(rand.Int63n(int64(delay / 10)))
	return delay + jitter
}

func validateProviderRateLimits(cfg *Config) []string {
	var errs []string
	for name, p := range cfg.Providers {
		if p.RatelimitMaxRPM != nil && *p.RatelimitMaxRPM < 0 {
			errs = append(errs, fmt.Sprintf("providers[%q].ratelimit_max_rpm must be non-negative, got %d", name, *p.RatelimitMaxRPM))
		}
		if p.RatelimitMaxTPM != nil && *p.RatelimitMaxTPM < 0 {
			errs = append(errs, fmt.Sprintf("providers[%q].ratelimit_max_tpm must be non-negative, got %d", name, *p.RatelimitMaxTPM))
		}
		if p.MaxConcurrentRequests < 0 {
			errs = append(errs, fmt.Sprintf("providers[%q].max_concurrent_requests must be non-negative, got %d", name, p.MaxConcurrentRequests))
		}
		for model, limit := range p.ModelConcurrency {
			if model == "" {
				errs = append(errs, fmt.Sprintf("providers[%q].model_concurrency contains an empty model key", name))
			}
			if limit < 0 {
				errs = append(errs, fmt.Sprintf("providers[%q].model_concurrency[%q] must be non-negative, got %d", name, model, limit))
			}
		}
	}
	errs = append(errs, validateProviderModelAliases(cfg.Providers)...)
	if cfg.Governance.MaxConcurrentRequests < 0 {
		errs = append(errs, fmt.Sprintf("governance.max_concurrent_requests must be non-negative, got %d", cfg.Governance.MaxConcurrentRequests))
	}
	return errs
}

// warnUnmappedPlanGroups logs a load-time WARN for providers.<name>.
// plan_groups entries whose name matches no resolvable account
// (NENYA-490 review r2/r3): the resolvable namespace is
// providers.<name>.accounts[].id PLUS the implicit "default"
// pseudo-account that a provider-level key fabricates when the provider
// declares no accounts[] (ToProviderAccounts builds the
// {ID: "default", Credential: p.APIKey} pool, so
// plan_groups: {"default": …} DOES engage). Anything else — usually a
// typo — silently degrades to account-level cooling. A warning, not a
// validation error — the account may be provisioned after boot, and a
// cosmetic misgrouping must not become a load refusal.
func warnUnmappedPlanGroups(logger *slog.Logger, cfg *Config, secrets *SecretsConfig) {
	if logger == nil || cfg == nil {
		return
	}
	for name, p := range cfg.Providers {
		if len(p.PlanGroups) == 0 {
			continue
		}
		known := make(map[string]bool, len(p.Accounts)+1)
		for _, acct := range p.Accounts {
			if acct.ID != "" {
				known[acct.ID] = true
			}
		}
		// The implicit "default" pseudo-account exists when the provider
		// has a NON-EMPTY provider-level key and declares no accounts[]
		// entries (review r4: ToProviderAccounts fabricates the pool entry
		// only when p.APIKey != "" — an empty provider key is a legal
		// keyless upstream, where "default" never resolves and the WARN
		// must stay on).
		if len(p.Accounts) == 0 && secrets != nil {
			if v, ok := secrets.ProviderKeys[name]; ok && v != "" {
				known["default"] = true
			}
		}
		for account := range p.PlanGroups {
			if !known[account] {
				logger.Warn("plan_groups account name matches no resolvable account (plan grouping will not engage for it)",
					"provider", name, "account", account)
			}
		}
	}
}

// validateProviderModelAliases checks the per-provider model alias maps:
// canonical keys and physical IDs must be non-empty.
func validateProviderModelAliases(providers map[string]ProviderConfig) []string {
	var errs []string
	for name, p := range providers {
		for canonical, physical := range p.ModelAliases {
			if canonical == "" {
				errs = append(errs, fmt.Sprintf("providers[%q].model_aliases contains an empty canonical key", name))
			}
			if physical == "" {
				errs = append(errs, fmt.Sprintf("providers[%q].model_aliases[%q] has an empty physical model ID", name, canonical))
			}
		}
	}
	return errs
}

// validateKeyLimits checks per-key rate-limit/budget fields and per-provider
// budget fields (NENYA-20), plus the peak pricing window shapes and the
// peak_routing policy vocabulary (closed set; a policy requires effective
// windows — declared or built-in-inherited).
func validateKeyLimits(cfg *Config, secrets *SecretsConfig) []string {
	var errs []string
	if secrets != nil {
		for name, k := range secrets.ApiKeys {
			errs = append(errs, validateApiKeyLimits(name, k)...)
		}
	}
	for name, p := range cfg.Providers {
		if p.TokenBudgetDaily < 0 {
			errs = append(errs, fmt.Sprintf("providers[%q].token_budget_daily must be non-negative, got %d", name, p.TokenBudgetDaily))
		}
		for _, w := range p.PeakWindows {
			if err := w.Validate(); err != nil {
				errs = append(errs, fmt.Sprintf("providers[%q].peak_windows: %v", name, err))
			}
		}
		if !ValidPeakRouting(p.PeakRouting) {
			errs = append(errs, fmt.Sprintf("providers[%q].peak_routing must be %q, %q or empty, got %q", name, PeakRoutingDeprioritize, PeakRoutingOff, p.PeakRouting))
		}
		// NENYA-493: the transport protocol pin is a closed set — a typo
		// would silently keep HTTP/2 (fail-open) where the operator wanted
		// HTTP/1.1; refuse the load instead.
		if !ValidHTTPVersion(p.HTTPVersion) {
			errs = append(errs, fmt.Sprintf("providers[%q].http_version must be %q, %q or empty, got %q", name, HTTPVersionAuto, HTTPVersionHTTP1, p.HTTPVersion))
		}
		// A policy without effective windows can never trigger: that is a
		// misconfiguration, not a default — refuse the load. The built-in
		// window inheritance in applyBuiltInProviders has already run by
		// the time validation executes, so zai-coding-plan passes here
		// without explicit windows.
		if p.PeakRouting != "" && len(p.PeakWindows) == 0 {
			errs = append(errs, fmt.Sprintf("providers[%q].peak_routing %q requires peak_windows (none declared and none inherited)", name, p.PeakRouting))
		}
		// NENYA-490: plan_groups maps account names to billing plan group
		// ids for the account-level cooldown axis. Fail closed on shapes
		// that would silently never match (empty account or group) or that
		// would pollute the cooldown key space (group ids outside the
		// bounded grammar), or that could grow without bound.
		if len(p.PlanGroups) > 64 {
			errs = append(errs, fmt.Sprintf("providers[%q].plan_groups has %d entries, at most 64 are allowed", name, len(p.PlanGroups)))
		}
		for account, group := range p.PlanGroups {
			if account == "" {
				errs = append(errs, fmt.Sprintf("providers[%q].plan_groups has an empty account name", name))
			}
			if !validPlanGroupID(group) {
				errs = append(errs, fmt.Sprintf("providers[%q].plan_groups[%q]: group id must match [A-Za-z0-9_.-]{1,64}, got %q", name, account, group))
			}
		}
	}
	return errs
}

// validateApiKeyLimits checks one key's rate-limit/budget fields for load
// rejection — negative ceilings would poison reservation arithmetic or
// silently deny every request (72939dae added the two output ceilings).
func validateApiKeyLimits(name string, k ApiKey) []string {
	var errs []string
	if k.RatelimitMaxRPM < 0 {
		errs = append(errs, fmt.Sprintf("api_keys[%q].ratelimit_max_rpm must be non-negative, got %d", name, k.RatelimitMaxRPM))
	}
	if k.TokenBudgetDaily < 0 {
		errs = append(errs, fmt.Sprintf("api_keys[%q].token_budget_daily must be non-negative, got %d", name, k.TokenBudgetDaily))
	}
	if k.MaxOutputTokensPerRequest < 0 {
		errs = append(errs, fmt.Sprintf("api_keys[%q].max_output_tokens_per_request must be non-negative, got %d", name, k.MaxOutputTokensPerRequest))
	}
	if k.MaxOutputTokensPerDay < 0 {
		errs = append(errs, fmt.Sprintf("api_keys[%q].max_output_tokens_per_day must be non-negative, got %d", name, k.MaxOutputTokensPerDay))
	}
	switch k.BudgetTier {
	case "", "always", "fill":
	default:
		errs = append(errs, fmt.Sprintf("api_keys[%q].budget_tier: invalid value %q, must be one of always, fill", name, k.BudgetTier))
	}
	return errs
}

func validateBillingConfig(cfg *Config) []string {
	var errs []string

	validModes := map[string]bool{
		"economy":  true,
		"balanced": true,
		"quality":  true,
	}

	if cfg.Governance.CostMode != "" {
		if !validModes[cfg.Governance.CostMode] {
			errs = append(errs, fmt.Sprintf("governance.cost_mode: invalid value %q, must be one of economy, balanced, quality", cfg.Governance.CostMode))
		}
	}

	if cfg.Governance.BillingEconomyScale < 0 {
		errs = append(errs, fmt.Sprintf("governance.billing_economy_scale must be non-negative, got %f", cfg.Governance.BillingEconomyScale))
	}

	if cfg.Governance.BillingQualityScale < 0 {
		errs = append(errs, fmt.Sprintf("governance.billing_quality_scale must be non-negative, got %f", cfg.Governance.BillingQualityScale))
	}

	for name, provider := range cfg.Providers {
		if provider.Billing == nil {
			continue
		}
		if provider.Billing.Model == "" {
			errs = append(errs, fmt.Sprintf("providers[%q].billing.model: billing model must be set", name))
		}

		validModels := map[string]bool{
			"subscription": true,
			"credit":       true,
			"free":         true,
			"mixed":        true,
		}
		if provider.Billing.Model != "" && !validModels[string(provider.Billing.Model)] {
			errs = append(errs, fmt.Sprintf("providers[%q].billing.model: invalid value %q, must be one of subscription, credit, free, mixed", name, provider.Billing.Model))
		}

		if provider.Billing.FreeOnly && provider.Billing.Model != "mixed" {
			errs = append(errs, fmt.Sprintf("providers[%q].billing.free_only requires billing.model to be \"mixed\"", name))
		}

		validateProviderBillingConfig(name, provider, &errs)
	}

	return errs
}

func validateUpstreamTimeoutSeconds(v *int) []string {
	if v != nil && *v < 0 {
		return []string{fmt.Sprintf("governance.upstream_timeout_seconds must be non-negative (set to 0 for unlimited), got %d", *v)}
	}
	return nil
}

// validateReasoningHeaderWaitSeconds rejects negative reasoning header-wait
// values (Gateway Hardening II): 0 is the documented "fleet timeout applies"
// off-switch, negatives are configuration mistakes. Capped at 86400 by the
// Effective method, mirroring upstream_timeout_seconds.
func validateReasoningHeaderWaitSeconds(v *int) []string {
	if v != nil && *v < 0 {
		return []string{fmt.Sprintf("governance.reasoning_header_wait_seconds must be non-negative (0 disables the reasoning headroom), got %d", *v)}
	}
	return nil
}

// validateWarmCacheKnobs rejects out-of-range warm-cache tie-break knobs
// (NENYA-202 follow-up) instead of silently clamping: a negative band or
// floor is a configuration mistake (0 is the documented "off"), and a band
// above 100% would let warmth reorder against any latency difference,
// silently inverting latency-aware routing.
func validateWarmCacheKnobs(cfg *Config) []string {
	var errs []string
	if v := cfg.Governance.AutoReorderWarmCacheBandPct; v != nil {
		if *v < 0 || *v > 100 {
			errs = append(errs, fmt.Sprintf("governance.auto_reorder_warm_cache_band_pct must be between 0 and 100 percent (0 disables the near-tie reorder), got %v", *v))
		}
	}
	if v := cfg.Governance.AutoReorderWarmCacheMinTokens; v != nil && *v < 0 {
		errs = append(errs, fmt.Sprintf("governance.auto_reorder_warm_cache_min_tokens must be non-negative (set to 0 to disable the floor), got %d", *v))
	}
	return errs
}

// validateSlowCallThresholdSeconds rejects a negative or over-long slow-call
// threshold (NENYA-153) instead of silently reinterpreting it: 0 disables the
// feature, so a negative value is a configuration mistake, and an unbounded
// threshold would make the breaker unreachable by design.
func validateSlowCallThresholdSeconds(v *int, field string) []string {
	if v == nil {
		return nil
	}
	if *v < 0 {
		return []string{fmt.Sprintf("%s must be non-negative (set to 0 to disable slow-call breaking), got %d", field, *v)}
	}
	if *v > maxSlowCallThresholdSeconds {
		return []string{fmt.Sprintf("%s exceeds maximum allowed value (%d seconds / 24 hours), got %d", field, maxSlowCallThresholdSeconds, *v)}
	}
	return nil
}

// MaxBreakerThreshold caps agents.<name>.failure_threshold/success_threshold:
// beyond uint32 range the breaker's counter arithmetic would wrap (CWE-190),
// and anything near it is a configuration mistake rather than an intent.
const MaxBreakerThreshold = 1 << 30

// validateAgentBreakerThresholds rejects negative or over-range per-agent
// breaker thresholds (NENYA-204) instead of silently reinterpreting them:
// 0/omitted inherits the defaults, so a negative value is a configuration
// mistake, and an out-of-range value would wrap the uint32 conversion.
func validateAgentBreakerThresholds(agents map[string]AgentConfig) []string {
	var errs []string
	for name, agent := range agents {
		for field, value := range map[string]int{
			"failure_threshold": agent.FailureThreshold,
			"success_threshold": agent.SuccessThreshold,
		} {
			if value < 0 {
				errs = append(errs, fmt.Sprintf("agents[%q].%s must be non-negative (0 inherits the default), got %d", name, field, value))
			}
			if value > MaxBreakerThreshold {
				errs = append(errs, fmt.Sprintf("agents[%q].%s exceeds the maximum allowed value (%d), got %d", name, field, MaxBreakerThreshold, value))
			}
		}
	}
	return errs
}

// validateAgentSlowCallThresholds applies the slow-call threshold rules to every
// agent override (NENYA-153).
func validateAgentSlowCallThresholds(agents map[string]AgentConfig) []string {
	var errs []string
	for name, agent := range agents {
		errs = append(errs, validateSlowCallThresholdSeconds(
			agent.SlowCallThresholdSeconds,
			fmt.Sprintf("agents[%q].slow_call_threshold_seconds", name),
		)...)
	}
	return errs
}

// validateProviderKeyExchange pins the exchanged-credential config (issue
// d2e00e40): an exchange entry must reference an existing provider key (or
// carry an explicit env:/file: subject), the token endpoint must be https,
// and the pre-rotation window must be sane.
func validateProviderKeyExchange(secrets *SecretsConfig) []string {
	if secrets == nil || len(secrets.ProviderKeyExchange) == 0 {
		return nil
	}
	var errs []string
	// subject_token_type is restricted to the five RFC-8693 token-type
	// URNs (n3 — JWT-subject STS exchanges stay configurable, junk is
	// rejected at boot).
	validSubjectTokenTypes := map[string]bool{
		"urn:ietf:params:oauth:token-type:access_token": true,
		"urn:ietf:params:oauth:token-type:jwt":          true,
		"urn:ietf:params:oauth:token-type:id_token":     true,
		"urn:ietf:params:oauth:token-type:saml1":        true,
		"urn:ietf:params:oauth:token-type:saml2":        true,
	}
	for name, xc := range secrets.ProviderKeyExchange {
		if _, hasKey := secrets.ProviderKeys[name]; !hasKey && xc.Subject == "" {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: no provider_keys entry and no explicit subject — the subject credential source is unknown", name))
		}
		if xc.Subject != "" && !IsSecretReference(xc.Subject) {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: subject must be an env:/file: reference (NENYA-166), got an inline value", name))
		}
		if !strings.HasPrefix(xc.TokenEndpoint, "https://") {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: token_endpoint must be https (got %q)", name, xc.TokenEndpoint))
		}
		if xc.PreRotationSeconds < 0 {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: pre_rotation_seconds must be non-negative, got %d", name, xc.PreRotationSeconds))
		}
		if xc.PreRotationSeconds > 3600 {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: pre_rotation_seconds exceeds the 3600 cap — refresh would fire over an hour early", name))
		}
		if xc.SubjectTokenType != "" && !validSubjectTokenTypes[xc.SubjectTokenType] {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s: subject_token_type must be an RFC-8693 token-type URN, got %q", name, xc.SubjectTokenType))
		}
	}
	return errs
}

// validateExchangeAccountsOverlap rejects an exchanged provider key that
// ALSO configures provider accounts (issue d2e00e40, review round 1 m6):
// the exchange branch shadows account routing entirely — accounts hold
// only the subject credential, which is never injected — so the overlap
// silently strands the accounts. Fail-closed at boot/-validate/SIGHUP.
func validateExchangeAccountsOverlap(cfg *Config, secrets *SecretsConfig) []string {
	if cfg == nil || secrets == nil || len(secrets.ProviderKeyExchange) == 0 {
		return nil
	}
	var errs []string
	for name := range secrets.ProviderKeyExchange {
		if pc, ok := cfg.Providers[name]; ok && len(pc.Accounts) > 0 {
			errs = append(errs, fmt.Sprintf("provider_key_exchange.%s also configures %d provider accounts — the exchange branch shadows account routing entirely (accounts hold only the subject credential, which is never injected); remove the accounts or the exchange entry", name, len(pc.Accounts)))
		}
	}
	return errs
}

// validateStreamStallTimeoutSeconds pins the NENYA-155 knob: nil = the 60s
// default, an explicit 0 disables (the server-wide WriteTimeout stays 0),
// 86400 (24h) is the cap.
func validateStreamStallTimeoutSeconds(v *int) []string {
	if v == nil {
		return nil
	}
	if *v < 0 {
		return []string{fmt.Sprintf("server.stream_stall_timeout_seconds must be non-negative (set to 0 to disable the per-write deadline), got %d", *v)}
	}
	if *v > 86400 {
		return []string{fmt.Sprintf("server.stream_stall_timeout_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got %d", *v)}
	}
	return nil
}

// validateStreamKeepaliveIntervalSeconds pins the client-facing SSE
// keepalive knob (issue 9ded4c57): nil/0 = off, negative rejected, capped
// at 86400 (24h) — the time.Duration conversion at request time would
// overflow int64 nanoseconds above that scale and silently disable the
// knob instead of failing validation (review round 1, finding 5).
func validateStreamKeepaliveIntervalSeconds(v *int) []string {
	if v == nil {
		return nil
	}
	if *v < 0 {
		return []string{fmt.Sprintf("server.stream_keepalive_interval_seconds must be non-negative (set to 0 to disable the keepalive), got %d", *v)}
	}
	if *v > 86400 {
		return []string{fmt.Sprintf("server.stream_keepalive_interval_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got %d", *v)}
	}
	return nil
}

func validateStreamIdleTimeoutSeconds(v *int) []string {
	if v == nil {
		return nil
	}
	if *v < 0 {
		return []string{fmt.Sprintf("governance.stream_idle_timeout_seconds must be non-negative (set to 0 to disable stall detection), got %d", *v)}
	}
	if *v > 86400 {
		return []string{fmt.Sprintf("governance.stream_idle_timeout_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got %d", *v)}
	}
	return nil
}

func validateThinkingStreamIdleTimeoutSeconds(v *int) []string {
	if v == nil {
		return nil
	}
	if *v < 0 {
		return []string{fmt.Sprintf("governance.thinking_stream_idle_timeout_seconds must be non-negative (set to 0 to disable thinking-aware extension), got %d", *v)}
	}
	if *v > 86400 {
		return []string{fmt.Sprintf("governance.thinking_stream_idle_timeout_seconds exceeds maximum allowed value (86400 seconds / 24 hours), got %d", *v)}
	}
	return nil
}

// MaxBootstrapBufferBytes caps the stream bootstrap buffering budget so a
// misconfigured value cannot pin unbounded memory per streaming request.
const MaxBootstrapBufferBytes = 1 << 20

func validateBootstrapBufferBytes(v int) []string {
	if v < 0 {
		return []string{fmt.Sprintf("governance.stream_bootstrap_buffer_bytes must be non-negative (0 disables bootstrap buffering), got %d", v)}
	}
	if v > MaxBootstrapBufferBytes {
		return []string{fmt.Sprintf("governance.stream_bootstrap_buffer_bytes exceeds maximum allowed value (%d bytes), got %d", MaxBootstrapBufferBytes, v)}
	}
	return nil
}

func validateProviderBillingConfig(name string, provider ProviderConfig, errs *[]string) {
	if provider.Billing == nil {
		return
	}
	bc := provider.Billing
	if bc.Model == "" {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.model: billing model must be set", name))
	}

	validModels := map[string]bool{
		"subscription": true,
		"credit":       true,
		"free":         true,
		"mixed":        true,
	}
	if bc.Model != "" && !validModels[string(bc.Model)] {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.model: invalid value %q, must be one of subscription, credit, free, mixed", name, bc.Model))
	}

	if bc.FreeOnly && bc.Model != "mixed" {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.free_only requires billing.model to be \"mixed\"", name))
	}

	validateQuotaSource(name, bc, errs)
	validateQuotaExtractionConfig(name, bc, errs)
	validateQuotaTimeoutSeconds(name, bc, errs)
	validateQuotaBackoffMaxSeconds(name, bc, errs)
}

func validateQuotaSource(name string, billingCfg *BillingConfig, errs *[]string) {
	switch billingCfg.QuotaSource {
	case "api":
		if billingCfg.QuotaURL == "" {
			*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_url: required when quota_source is \"api\"", name))
		}
		if billingCfg.QuotaExtraction == nil {
			*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_extraction: required when quota_source is \"api\"", name))
		}
	case "headers":
		if billingCfg.QuotaExtraction == nil {
			*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_extraction: required when quota_source is \"headers\"", name))
		}
	case "none", "":
	default:
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_source: invalid value %q, must be one of none, api, headers", name, billingCfg.QuotaSource))
	}
}

func validateQuotaExtractionConfig(name string, billingCfg *BillingConfig, errs *[]string) {
	if billingCfg.QuotaExtraction == nil {
		return
	}
	validModes := map[string]bool{
		"simple_json":    true,
		"max_from_array": true,
		"headers":        true,
	}
	if !validModes[string(billingCfg.QuotaExtraction.Mode)] {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_extraction.mode: invalid value %q, must be one of simple_json, max_from_array, headers", name, billingCfg.QuotaExtraction.Mode))
	}
}

func validateQuotaTimeoutSeconds(name string, billingCfg *BillingConfig, errs *[]string) {
	if billingCfg.QuotaTimeoutSeconds < 0 {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_timeout_seconds must be non-negative, got %d", name, billingCfg.QuotaTimeoutSeconds))
	}
}

func validateQuotaBackoffMaxSeconds(name string, billingCfg *BillingConfig, errs *[]string) {
	if billingCfg.QuotaBackoffMaxSeconds < 0 {
		*errs = append(*errs, fmt.Sprintf("providers[%q].billing.quota_backoff_max_seconds must be non-negative, got %d", name, billingCfg.QuotaBackoffMaxSeconds))
	}
}

// validateExfilGuardConfig checks the egress-guard action value, budget
// floor, and per-agent override surface (only enabled/action are
// per-agent; the host list, query cap, and IP-literal policy are
// global-only).
func validateExfilGuardConfig(cfg *Config) []string {
	var errs []string
	if g := cfg.Governance.ExfilGuard; g != nil {
		switch g.Action {
		case "", ExfilActionLog, ExfilActionStrip, ExfilActionBlock:
		default:
			errs = append(errs, fmt.Sprintf("governance.exfil_guard.action: invalid value %q, must be empty, \"log\", \"strip\", or \"block\"", g.Action))
		}
		if g.MaxQueryChars < 0 {
			errs = append(errs, "governance.exfil_guard.max_query_chars must be >= 0")
		}
		if d := g.DNSCheck; d != nil && d.TimeoutMs != 0 && (d.TimeoutMs < 1 || d.TimeoutMs > MaxExfilDNSTimeoutMs) {
			errs = append(errs, fmt.Sprintf("governance.exfil_guard.dns_check.timeout_ms must be between 1 and %d (0 applies the default %d)", MaxExfilDNSTimeoutMs, DefaultExfilDNSTimeoutMs))
		}
		for i, host := range g.AllowedHosts {
			if strings.ContainsAny(host, "/ :") {
				errs = append(errs, fmt.Sprintf("governance.exfil_guard.allowed_hosts[%d]: %q is not a bare hostname (scheme, path, port, or space)", i, host))
			}
		}
	}
	for name, agent := range cfg.Agents {
		if agent.ExfilGuard == nil {
			continue
		}
		if cfg.Governance.ExfilGuard == nil {
			errs = append(errs, fmt.Sprintf("agents.%s.exfil_guard requires governance.exfil_guard to be configured (the per-agent surface is an override)", name))
		}
		switch agent.ExfilGuard.Action {
		case "", ExfilActionLog, ExfilActionStrip, ExfilActionBlock:
		default:
			errs = append(errs, fmt.Sprintf("agents.%s.exfil_guard.action: invalid value %q", name, agent.ExfilGuard.Action))
		}
	}
	return errs
}

// MaxSecretValues caps the secrets.secret_values literal list (a list
// beyond this size is a misconfiguration — literal scans cost O(list ×
// text)).
const MaxSecretValues = 256

// MinSecretValueLength is the shortest literal secret_values entry that
// compiles into a redaction pattern (shorter values redact noise, not
// secrets).
const MinSecretValueLength = 8

// validateSecretValues checks the literal-value redaction list
// (NENYA-350): bounded count, no empty entries, and a minimum length —
// the list feeds verbatim-pattern matching on every redacted surface,
// so a junk entry is config error territory (fail closed), unlike a
// weak PROVIDER key which the strength validator handles separately.
// It runs TWICE: on the raw document (where env:/file: REFERENCES are
// exempt from the length check — a short REF name is not a short
// secret) and post-resolution inside validateSecretsResult, where the
// resolved — actually serving — values are length-gated (NENYA-350
// round-1 review).
func validateSecretValues(secrets *SecretsConfig) []string {
	if secrets == nil || len(secrets.SecretValues) == 0 {
		return nil
	}
	var errs []string
	if len(secrets.SecretValues) > MaxSecretValues {
		errs = append(errs, fmt.Sprintf("secrets.secret_values: %d entries exceeds the %d cap", len(secrets.SecretValues), MaxSecretValues))
	}
	for i, v := range secrets.SecretValues {
		switch {
		case strings.TrimSpace(v) == "":
			errs = append(errs, fmt.Sprintf("secrets.secret_values[%d]: empty entry", i))
		case len(v) < MinSecretValueLength && !IsSecretReference(v):
			errs = append(errs, fmt.Sprintf("secrets.secret_values[%d]: shorter than the %d-byte minimum (a short literal redacts noise, not secrets)", i, MinSecretValueLength))
		}
	}
	return errs
}

// validateToolEgressConfig checks the tool-capability egress policy knob
// (NENYA-353): the action must be a known verb, and a pattern list that
// is present must contain only non-empty globs (an empty ENTRY would
// silently match nothing and read as a misconfiguration).
func validateToolEgressConfig(cfg *Config) []string {
	var errs []string
	g := cfg.Governance.ToolEgress
	if g == nil {
		return nil
	}
	switch strings.ToLower(g.Action) {
	case "", DefaultToolEgressAction, ExfilActionStrip, ExfilActionBlock:
	default:
		errs = append(errs, fmt.Sprintf("governance.tool_egress.action: invalid value %q, must be empty, \"log\", \"strip\", or \"block\"", g.Action))
	}
	for i, pat := range g.NetworkedPatterns {
		if strings.TrimSpace(pat) == "" {
			errs = append(errs, fmt.Sprintf("governance.tool_egress.networked_patterns[%d]: empty pattern", i))
		}
	}
	return errs
}

// validateInvisibleTextConfig checks the outbound invisible-text guard
// knob (NENYA-351): the action must be log|strip and the set
// narrow|extended.
func validateInvisibleTextConfig(cfg *Config) []string {
	g := cfg.Governance.InvisibleText
	if g == nil {
		return nil
	}
	var errs []string
	switch strings.ToLower(g.Action) {
	case "", InvisibleActionLog, InvisibleActionStrip:
	default:
		errs = append(errs, fmt.Sprintf("governance.invisible_text.action: invalid value %q, must be empty, \"log\", or \"strip\"", g.Action))
	}
	switch strings.ToLower(g.Set) {
	case "", InvisibleSetNarrow, InvisibleSetExtended:
	default:
		errs = append(errs, fmt.Sprintf("governance.invisible_text.set: invalid value %q, must be empty, \"narrow\", or \"extended\"", g.Set))
	}
	return errs
}

// validateRedactionAuditConfig checks the tamper-evident audit log
// config (NENYA-362): enabling requires an explicit file path — the
// writer refuses to guess a location for a tamper-evidence artifact,
// and a silent no-op would hide a security-observability surface the
// operator believed was armed.
func validateRedactionAuditConfig(cfg *Config) []string {
	g := cfg.Governance.RedactionAudit
	if g == nil {
		return nil
	}
	var errs []string
	if g.EffectiveEnabled() && strings.TrimSpace(g.Path) == "" {
		errs = append(errs, "governance.redaction_audit.path: must be set when enabled")
	}
	return errs
}

// pseudonymMinSaltChars is the minimum salt length when pseudonymization
// is enabled: the salt is the pseudonym space's key material (with it,
// pseudonyms map back to every declared value), so a too-short value is
// brute-forceable term-guessing protection.
const pseudonymMinSaltChars = 16

// pseudonymKinds is the closed kind vocabulary the pseudonym renderer
// knows (mirrors internal/pseudonym's Kind constants; config cannot import
// internal packages — it is the shared foundation they all sit right of).
var pseudonymKinds = map[string]bool{
	"company":    true,
	"person":     true,
	"domain":     true,
	"identifier": true,
	"custom":     true,
}

// validatePseudonymConfig checks the pseudonymization config (NENYA-357):
// enabling requires declared terms, a stable salt of usable length, and
// kinds the pseudonym renderer knows. The C050 code cloak (NENYA-360)
// requires the section's salt, waives the declared-terms requirement for
// code-only operators, and bounds its budget.
func validatePseudonymConfig(cfg *Config) []string {
	g := cfg.Governance.Pseudonym
	if g == nil {
		return nil
	}
	var errs []string
	if !g.EffectiveEnabled() {
		// Diagnose a code-only misconfiguration at load: the cloak keys
		// on the section's salt, so it cannot run without the section.
		if g.EffectiveCodeEnabled() {
			return []string{"governance.pseudonym.code.enabled: requires governance.pseudonym.enabled (the salt scopes the cloak space)"}
		}
		return validatePseudonymCode(g)
	}
	codeEnabled := g.EffectiveCodeEnabled()
	if len(g.Terms) == 0 && !codeEnabled {
		errs = append(errs, "governance.pseudonym.terms: must declare at least one term when enabled")
	}
	errs = append(errs, validatePseudonymTerms(g)...)
	// The code sub-section validates whenever present, enabled or not —
	// inert-at-runtime is no excuse for loading an invalid budget.
	errs = append(errs, validatePseudonymCode(g)...)
	if strings.TrimSpace(g.Salt) == "" {
		errs = append(errs, "governance.pseudonym.salt: must be set when enabled (it scopes the pseudonym space; rotation re-keys every pseudonym)")
	} else if len(g.Salt) < pseudonymMinSaltChars {
		errs = append(errs, fmt.Sprintf("governance.pseudonym.salt: must be at least %d characters when enabled (it is key material — treat it like a credential)", pseudonymMinSaltChars))
	}
	return errs
}

// validatePseudonymTerms checks the declared-term list.
func validatePseudonymTerms(g *PseudonymConfig) []string {
	var errs []string
	for i, t := range g.Terms {
		if strings.TrimSpace(t.Value) == "" {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.terms[%d].value: must not be blank", i))
		}
		if strings.ContainsAny(t.Value, "\"\\") || strings.ContainsFunc(t.Value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.terms[%d].value: must not contain quotes, backslashes, or control characters (the canonical term splices into JSON-encoded tool-call arguments on restore — a JSON-special value would corrupt them)", i))
		}
		if t.Kind != "" && !pseudonymKinds[strings.ToLower(t.Kind)] {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.terms[%d].kind: %q is not a declared kind (company, person, domain, identifier, custom)", i, t.Kind))
		}
	}
	return errs
}

// validatePseudonymCode checks the C050 code-cloak sub-section (NENYA-360)
// whenever it is present — inert-at-runtime is no excuse for loading an
// invalid budget.
func validatePseudonymCode(g *PseudonymConfig) []string {
	if g.Code == nil {
		return nil
	}
	var errs []string
	if g.Code.MaxStems < 0 || g.Code.MaxStems > MaxPseudonymCodeStems {
		errs = append(errs, fmt.Sprintf("governance.pseudonym.code.max_stems: must be between 0 and %d (0 uses the built-in default)", MaxPseudonymCodeStems))
	}
	for i, s := range g.Code.StopList {
		if strings.TrimSpace(s) == "" {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.code.stop_list[%d]: must not be blank", i))
		}
	}
	// The language vocabulary is closed (C060): a typo must fail the load,
	// not silently degrade to go-only. Duplicates are a misconfiguration,
	// not a set union.
	seen := make(map[string]struct{}, len(g.Code.Languages))
	for i, lang := range g.Code.Languages {
		if strings.TrimSpace(lang) == "" {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.code.languages[%d]: must not be blank", i))
			continue
		}
		// Trim here too (round-2: keep the load accepting what the
		// pipeline-side constructor always accepted — whitespace-padded
		// ids normalize instead of flipping a working config to
		// refusal on upgrade).
		lang = strings.ToLower(strings.TrimSpace(lang))
		switch lang {
		case "go", "python", "javascript", "java":
		default:
			errs = append(errs, fmt.Sprintf("governance.pseudonym.code.languages[%d]: unknown language %q (must be one of: go, python, javascript, java)", i, g.Code.Languages[i]))
		}
		if _, dup := seen[lang]; dup {
			errs = append(errs, fmt.Sprintf("governance.pseudonym.code.languages[%d]: duplicate language %q", i, lang))
		}
		seen[lang] = struct{}{}
	}
	return errs
}

// validateDispatchVerifyConfig checks the dispatch verification pass
// config (NENYA-363): the action vocabulary is closed, and a redact
// action requires a redaction label that cannot break the marshaled
// JSON it is spliced into (no quote, no backslash — the replacement
// lands inside JSON string literals).
func validateDispatchVerifyConfig(cfg *Config) []string {
	g := cfg.Governance.DispatchVerify
	if g == nil {
		return nil
	}
	var errs []string
	switch strings.ToLower(g.Action) {
	case "", DispatchActionLog, DispatchActionRedact, DispatchActionBlock:
	default:
		errs = append(errs, fmt.Sprintf("governance.dispatch_verify.action: invalid value %q, must be empty, \"log\", \"redact\", or \"block\"", g.Action))
	}
	if strings.ToLower(g.Action) == DispatchActionRedact {
		if strings.ContainsAny(cfg.Bouncer.RedactionLabel, "\"\\") {
			errs = append(errs, "governance.dispatch_verify.action=redact: bouncer.redaction_label must not contain quotes or backslashes (the label is spliced into marshaled JSON)")
		}
	}
	return errs
}

// frameProtectedFields are the fields a chat request cannot dispatch
// without: denying them is a validation error, not a misconfiguration
// the operator can mean.
var frameProtectedFields = map[string]struct{}{
	"model":    {},
	"messages": {},
}

// validateRequestFrameConfig checks the request-frame field policy
// (NENYA-365): the mode vocabulary is closed, a field cannot be both
// allowed and denied, and the two fields every dispatch requires
// (model, messages) cannot be denied.
func validateRequestFrameConfig(cfg *Config) []string {
	g := cfg.Governance.RequestFrame
	if g == nil {
		return nil
	}
	var errs []string
	switch strings.ToLower(g.Mode) {
	case "", RequestFrameModeAudit, RequestFrameModeStrip, RequestFrameModeBlock:
	default:
		errs = append(errs, fmt.Sprintf("governance.request_frame.mode: invalid value %q, must be empty, \"audit\", \"strip\", or \"block\"", g.Mode))
	}
	allow := map[string]bool{}
	for _, f := range g.Allow {
		allow[f] = true
	}
	for _, f := range g.Deny {
		if allow[f] {
			errs = append(errs, fmt.Sprintf("governance.request_frame: field %q is both allowed and denied", f))
		}
		if _, protected := frameProtectedFields[f]; protected {
			errs = append(errs, fmt.Sprintf("governance.request_frame.deny: %q cannot be denied (every dispatch requires it)", f))
		}
	}
	return errs
}

// validateMCPGuardConfig checks the tool-argument guard surface: URL
// policy vocabulary and a positive size cap, plus per-server allowlist
// entry shapes (hostname or "*.suffix").
func validateMCPGuardConfig(cfg *Config) []string {
	var errs []string
	if g := cfg.Governance.MCPGuard; g != nil {
		switch g.URLPolicy {
		case "", "deny_private", "log", "off":
		default:
			errs = append(errs, fmt.Sprintf("governance.mcp_guard.url_policy: invalid value %q, must be empty, \"deny_private\", \"log\", or \"off\"", g.URLPolicy))
		}
		if g.MaxArgBytes < 0 {
			errs = append(errs, "governance.mcp_guard.max_arg_bytes: must be >= 0")
		}
	}
	for name, server := range cfg.MCPServers {
		for _, entry := range server.AllowedHosts {
			host := strings.ToLower(strings.TrimSpace(entry))
			if host == "" {
				errs = append(errs, fmt.Sprintf("mcp_servers.%s.allowed_hosts: empty entry", name))
				continue
			}
			wildcard := strings.HasPrefix(host, "*.")
			host = strings.TrimPrefix(host, "*.")
			if host == "" {
				errs = append(errs, fmt.Sprintf("mcp_servers.%s.allowed_hosts: entry %q has an empty wildcard suffix", name, entry))
				continue
			}
			if strings.Contains(host, "*") || strings.Contains(host, "/") || strings.Contains(host, " ") || strings.Contains(host, ":") {
				errs = append(errs, fmt.Sprintf("mcp_servers.%s.allowed_hosts: entry %q must be a hostname or \"*.suffix\"", name, entry))
				continue
			}
			if wildcard && (net.ParseIP(host) != nil || isNumericHost(host)) {
				errs = append(errs, fmt.Sprintf("mcp_servers.%s.allowed_hosts: entry %q must not be an IP or all-numeric suffix", name, entry))
				continue
			}
		}
	}
	return errs
}

// canaryPrefixRe constrains governance.canary.prefix to an uppercase
// namespace ending in a dash (the full token is Prefix + 32 lowercase
// hex chars).
var canaryPrefixRe = regexp.MustCompile(`^[A-Z][A-Z0-9-]{2,23}-$`)

// canaryNegationRe rejects prohibition wording in
// governance.canary.template: negations prime the model to report the
// marker instead of ignoring it (the acknowledgment failure the
// positive-conditional default replaces). The lexicon includes the
// common bypass spellings: typographic apostrophes (don’t/won’t),
// hyphenated do-not, and the formal register (shall not, prohibited,
// disallowed) — a template smuggling any of these re-creates the
// acknowledgment noise this key exists to iterate away.
var canaryNegationRe = regexp.MustCompile(`(?i)\b(?:never|do[-\s]?not|don['’]t|won['’]t|must\s+not|shall\s+not|cannot|can['’]t|forbidden|prohibited|disallowed)\b`)

// canaryControlRe rejects control characters (C0, DEL) and the Unicode
// line/paragraph separators in governance.canary.template: a newline
// breaks the whole-text harness matcher, and other control bytes would
// ship literally inside the marker to providers (render and matcher stay
// consistent either way — detection is unaffected — but the marker must
// be a single clean line).
var canaryControlRe = regexp.MustCompile(`[\x00-\x1f\x7f\x{2028}\x{2029}]`)

// canaryTemplateHead is the required envelope head of
// governance.canary.template: shared by the stable-history census, the
// Anthropic adapter's trailing-marker exclusion and the NENYA-186
// gateway-marker matcher.
const canaryTemplateHead = CanaryEnvelopePrefix + "{token}"

// canaryTemplateMaxLen bounds governance.canary.template.
const canaryTemplateMaxLen = 240

// CanaryTemplateShapeIssues returns the shape-invariant violations of a
// canary template as UNPREFIXED reasons: envelope head, exactly one
// {token} placeholder, no stray braces, no control characters, byte
// cap, negation lexicon, security keyword. This is the single source of
// the shape rules — validateCanaryTemplate prefixes each reason with
// the config key, and the pipeline's matcher derivation
// (pipeline.CanaryMarkerMatcher) refuses any template this function
// flags — so the validator and the derived matcher can never disagree
// about what a valid template is. Trim basis: the head check tolerates
// edge whitespace (the harness matcher matches the whole TRIMMED text);
// every other check applies to the RAW value, because the template
// ships verbatim into the marker — a template padded past the byte cap
// is rejected even when its trimmed core would fit.
func CanaryTemplateShapeIssues(template string) []string {
	var issues []string
	trimmed := strings.TrimSpace(template)
	if !strings.HasPrefix(trimmed, canaryTemplateHead) {
		issues = append(issues, fmt.Sprintf("must start with %q — the envelope is shared by the trailing-marker census, the Anthropic adapter and the NENYA-186 harness matcher (see DefaultCanaryTemplate)", canaryTemplateHead))
	}
	if n := strings.Count(template, "{token}"); n != 1 {
		issues = append(issues, fmt.Sprintf("must carry exactly one {token} placeholder, found %d", n))
	} else if idx := strings.Index(template, "{token}"); idx >= 0 {
		rest := template[:idx] + template[idx+len("{token}"):]
		if strings.ContainsAny(rest, "{}") {
			issues = append(issues, "{token} is the only placeholder — other braces would be rendered literally")
		}
	}
	if strings.ContainsAny(template, "\n\r") || canaryControlRe.MatchString(template) {
		issues = append(issues, "must be a single line without control characters (the harness matcher matches whole trimmed text)")
	}
	if len(template) > canaryTemplateMaxLen {
		issues = append(issues, fmt.Sprintf("%d bytes exceeds the %d-byte cap", len(template), canaryTemplateMaxLen))
	}
	if hit := canaryNegationRe.FindString(template); hit != "" {
		issues = append(issues, fmt.Sprintf("prohibition wording %q — negations prime the model to report the marker; phrase the disclosure condition positively (see DefaultCanaryTemplate)", hit))
	}
	if strings.Contains(strings.ToLower(template), "canary") {
		issues = append(issues, `must not contain the word "canary" — models recognize the term and acknowledge the marker in output`)
	}
	return issues
}

// validateCanaryTemplate checks one governance.canary.template value
// against the shape invariants the derived matchers rely on (shared
// rule set in CanaryTemplateShapeIssues). Every rule exists because
// violating it has a live failure mode: a missing envelope head
// desynchronizes the census/adapter/harness matchers; a second
// placeholder renders garbage; a newline breaks the whole-text harness
// matcher; negation wording and the word "canary" prime acknowledgment
// (the exact noise this config surface exists to iterate away).
func validateCanaryTemplate(template string) []string {
	var errs []string
	for _, issue := range CanaryTemplateShapeIssues(template) {
		errs = append(errs, "governance.canary.template: "+issue)
	}
	return errs
}

// validateCanaryConfig checks the tripwire action value (a typo would
// silently degrade block to log at runtime) and the optional
// prefix/template overrides (fail-closed on load AND reload: a
// malformed template would desynchronize the derived matchers).
func validateCanaryConfig(cfg *Config) []string {
	canary := cfg.Governance.Canary
	if canary == nil {
		return nil
	}
	var errs []string
	switch canary.Action {
	case "", CanaryActionLog, CanaryActionBlock:
	default:
		errs = append(errs, fmt.Sprintf("governance.canary.action: invalid value %q, must be empty, \"log\", or \"block\"", canary.Action))
	}
	if prefix := canary.Prefix; prefix != "" {
		if !canaryPrefixRe.MatchString(prefix) {
			errs = append(errs, fmt.Sprintf("governance.canary.prefix: %q must be an uppercase namespace ending in a dash (^[A-Z][A-Z0-9-]{2,23}-$), e.g. %q", prefix, DefaultCanaryPrefix))
		}
		if strings.Contains(strings.ToLower(prefix), "canary") {
			errs = append(errs, `governance.canary.prefix: must not contain the word "canary" — models recognize the term and acknowledge the marker in output`)
		}
	}
	if canary.Template != "" {
		errs = append(errs, validateCanaryTemplate(canary.Template)...)
	}
	return errs
}

// isNumericHost reports whether every dot-separated label parses as a
// number in the inet_aton vocabularies (decimal, 0x-hex, 0-octal).
func isNumericHost(host string) bool {
	if host == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !isNumericHostLabel(label) {
			return false
		}
	}
	return true
}

// isNumericHostLabel reports whether one label parses as a number:
// decimal, 0x-hex, or 0-octal. It deliberately rejects MORE broadly
// than internal/mcp's parseNumericIPv4 (which additionally applies
// byte-range normalization): config validation only needs "could this
// suffix spell an IP literal", and over-rejection is the safe
// direction. A shared helper is not possible without an import cycle
// (config is a leaf that internal/util already depends on).
func isNumericHostLabel(label string) bool {
	if label == "" {
		return false
	}
	base, digits := 10, label
	switch {
	case strings.HasPrefix(label, "0x") || strings.HasPrefix(label, "0X"):
		base, digits = 16, label[2:]
	case label[0] == '0' && len(label) > 1:
		base, digits = 8, label[1:]
	}
	if digits == "" {
		return false
	}
	_, err := strconv.ParseUint(digits, base, 32)
	return err == nil
}

// serverHasHeader reports whether headers carries name in any spelling
// (HTTP header names are case-insensitive, RFC 9110 §5.1).
func serverHasHeader(headers map[string]string, name string) bool {
	for k, v := range headers {
		if strings.EqualFold(k, name) && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// validateAgentNames rejects agent names that cannot round-trip through the
// circuit key `agent:provider:model` (AUD-40 / NENYA-238): a colon in the
// agent name made both positional key parsers misread the key — the
// per-agent breaker threshold lookup (first field) missed the agent and
// silently fell back to the defaults, and the backoff metric labels
// (SplitN 3) scrambled agent/provider/model. Empty names are rejected for
// the same reason: they cannot be distinguished from the unset case.
func validateAgentNames(agents map[string]AgentConfig) []string {
	var errs []string
	for name := range agents {
		if name == "" {
			errs = append(errs, "agent name must not be empty")
			continue
		}
		if strings.Contains(name, ":") {
			errs = append(errs, fmt.Sprintf("agents[%q]: agent name must not contain %q — the circuit key agent:provider:model uses colons as separators, so per-agent breaker thresholds and backoff metrics would silently misattribute (rename the agent)", name, ":"))
		}
	}
	return errs
}
