package routing

import (
	"context"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/util"
)

const (
	DefaultFreeOnlyInputPriceThreshold = 0.0001
)

// DefaultAgentCooldownSec is the default cooldown between requests to the
// same agent+provider+model combination when not explicitly configured.
const DefaultAgentCooldownSec = 60

// DefaultFailureThreshold is the default number of consecutive failures
// before a circuit breaker trips open.
const DefaultFailureThreshold = 5

// DefaultSuccessThreshold is the default number of consecutive successes
// required to close a half-open circuit breaker.
const DefaultSuccessThreshold = 1

// DefaultHalfOpenMaxRequests is the default maximum number of probe
// requests allowed while a circuit is in half-open state.
const DefaultHalfOpenMaxRequests = 3

// LocalEngineCheck provides an interface for checking local model availability
// without creating a circular dependency on the gateway package.
type LocalEngineCheck interface {
	IsLoaded(modelID string) bool
}

// AccountSelector selects a credential and account ID for a provider/model
// pair. SelectCredentialForModel is called at target-build time once per
// request to ensure consistent billing and exhaustion tracking across retries.
type AccountSelector interface {
	SelectCredentialForModel(ctx context.Context, provider, model string) (credential, accountID string, ok bool)
}

// AccountPreference carries a sticky session's pinned account into target
// building. When set, the matching provider/model target prefers this account
// over LRU selection, keeping a session on the credential it was previously
// served by. A zero pointer means no preference.
type AccountPreference struct {
	Provider  string
	Model     string
	AccountID string
}

// matches reports whether the preference applies to the given provider/model
// target entry.
func (p *AccountPreference) matches(provider, model string) bool {
	return p != nil && p.Provider == provider && p.Model == model
}

// PreferredAccountSelector is an optional AccountSelector extension for
// sticky-session account pinning. Implementations resolve the credential of a
// specific previously-pinned account; buildTarget falls back to LRU selection
// when the implementation is missing or the account is unavailable.
type PreferredAccountSelector interface {
	AccountSelector
	// SelectCredentialForPreferredAccount returns the credential for the
	// specific pinned account when it is present, healthy, and not
	// billing-exhausted.
	SelectCredentialForPreferredAccount(ctx context.Context, provider, model, preferredAccountID string) (credential, accountID string, ok bool)
}

// AgentState tracks per-agent request counters, circuit breaker state,
// and cached selector resolution results.
type AgentState struct {
	Counters         map[string]uint64
	CB               *resilience.CircuitBreaker
	Metrics          *infra.Metrics
	LocalEngineCheck LocalEngineCheck
	SessionRouter    *SessionRouter
	// Affinity detects conversations that share an opening turn but diverge
	// afterwards (NENYA-39): a bounded flat KV of leading-turn fingerprint
	// chains consulted when resolving the session identity.
	Affinity        *AffinityStore
	mu              sync.Mutex
	selectorCache   map[string]selectorCacheEntry
	selectorCacheMu sync.RWMutex
}

type selectorCacheEntry struct {
	timestamp time.Time
	models    []config.AgentModel
	hash      string // hash of dynamic model entries for change detection
}

// NewAgentStateWithConfig creates an AgentState with a circuit breaker using
// governance configuration for halfOpenMaxRequests and the agents config
// for per-agent breaker thresholds (NENYA-204): agents.<name>.failure_threshold
// and success_threshold resolve per circuit key (agent:provider:model);
// 0/omitted inherits the defaults.
func NewAgentStateWithConfig(logger *slog.Logger, metrics *infra.Metrics, govConfig *config.GovernanceConfig, agents map[string]config.AgentConfig) *AgentState {
	onChange := func(key string, from, to resilience.State) {
		switch to {
		case resilience.StateOpen:
			logger.Warn("[CIRCUIT BREAKER] "+key+" is DOWN/RATE-LIMITED. Tripping circuit. Skipping for 60s.",
				"from", from, "to", to)
		case resilience.StateHalfOpen:
			logger.Info("[CIRCUIT BREAKER] "+key+" probing upstream (HALF_OPEN).",
				"from", from, "to", to)
		case resilience.StateClosed:
			logger.Info("[CIRCUIT BREAKER] "+key+" recovered — circuit CLOSED.",
				"from", from, "to", to)
		}
	}

	// Default halfOpenMaxRequests is 3, but can be overridden by governance config
	halfOpenMaxRequests := uint32(3)
	if govConfig != nil && govConfig.HalfOpenMaxRequests > 0 {
		halfOpenMaxRequests = uint32(govConfig.HalfOpenMaxRequests)
	}

	as := &AgentState{
		Counters:      make(map[string]uint64),
		Metrics:       metrics,
		SessionRouter: NewSessionRouter(DefaultSessionCap, DefaultSessionTTL, metrics, logger),
		Affinity:      NewAffinityStore(DefaultAffinityCap, DefaultAffinityTTL),
		selectorCache: make(map[string]selectorCacheEntry),
		CB: resilience.NewCircuitBreaker(
			DefaultFailureThreshold,
			DefaultSuccessThreshold,
			halfOpenMaxRequests,
			time.Duration(DefaultAgentCooldownSec)*time.Second,
			onChange,
		),
	}

	// Per-agent breaker thresholds (NENYA-204): the agent is the first
	// colon-separated field of the circuit key.
	if len(agents) > 0 {
		as.CB.SetThresholdLookup(func(key string) (int, int) {
			// The agent is the first colon-separated field of the key;
			// IndexByte avoids a per-request allocation on the hot path.
			agentName := key
			if idx := strings.IndexByte(key, ':'); idx >= 0 {
				agentName = key[:idx]
			}
			if agent, ok := agents[agentName]; ok {
				return agent.FailureThreshold, agent.SuccessThreshold
			}
			return 0, 0
		})
	}

	// Quota-class cooldown floor (NENYA-41): built-in default 10s (matches
	// GovernanceConfig.EffectiveMinQuotaCooldown); a negative governance
	// value disables the floor.
	if govConfig != nil {
		as.CB.SetMinQuotaCooldown(govConfig.EffectiveMinQuotaCooldown())
	} else {
		as.CB.SetMinQuotaCooldown(10 * time.Second)
	}

	if metrics != nil {
		as.CB.SetStateChangeMetricCallback(func(key, from, to string) {
			metrics.RecordCBStateTransition(key, from, to)
		})
		as.CB.SetBackoffIncrementCallback(func(key string, level int) {
			if key == "" {
				return
			}
			parts := strings.SplitN(key, ":", 3)
			agent := "unknown"
			provider := "unknown"
			model := key
			switch len(parts) {
			case 3:
				agent = parts[0]
				provider = parts[1]
				model = parts[2]
			case 2:
				provider = parts[0]
				model = parts[1]
			}
			metrics.RecordBackoffIncrement(agent, provider, model, level)
		})
	}

	return as
}

// TargetBuildOpts groups the inputs for building an agent's upstream target
// list, keeping the BuildTargetList signature small and extensible.
type TargetBuildOpts struct {
	// Logger receives structured build diagnostics (required).
	Logger *slog.Logger
	// AgentName is the agent identifier, used in CoolKeys and start rotation.
	AgentName string
	// Agent is the agent configuration supplying the model chain.
	Agent config.AgentConfig
	// TokenCount is the request token estimate used for context-fit skips.
	TokenCount int
	// Providers is the resolved provider map used for URL/key/capability checks.
	Providers map[string]*config.Provider
	// Catalog is the merged model catalog (optional; nil skips catalog checks).
	Catalog *discovery.ModelCatalog
	// AutoContextSkip drops models with too little context headroom.
	AutoContextSkip bool
	// AccountSelector resolves per-target credentials (optional).
	AccountSelector AccountSelector
	// Preferred steers credential selection to the sticky session's pinned
	// account for the matching provider/model entry (optional).
	Preferred *AccountPreference
}

// BuildTargetList expands the agent's model chain and builds one upstream
// target per usable entry, active targets first followed by cooling ones.
// Note: repeated provider+model entries in the chain are intentional —
// they are the operator-configured failover-within-provider mechanism the
// forward-only retry sweep relies on, so they must not be deduplicated.
func (a *AgentState) BuildTargetList(ctx context.Context, opts TargetBuildOpts) []UpstreamTarget {
	models := a.expandModels(opts.AgentName, opts.Agent, opts.Catalog, opts.Providers, opts.Logger)
	if len(models) == 0 {
		return nil
	}

	n := len(models)
	start := a.selectStart(opts.Agent, opts.AgentName, n)

	active := make([]UpstreamTarget, 0, n)
	cooling := make([]UpstreamTarget, 0, n)

	freeOnlyProviders := collectFreeOnlyProviders(opts.Providers)

	for i := 0; i < n; i++ {
		m := models[(start+i)%n]
		if isPaidModelOnFreeOnlyProvider(m, freeOnlyProviders, opts.Catalog, opts.Providers) {
			opts.Logger.Debug("free_only provider skipping paid model", "provider", m.Provider, "model", m.Model)
			continue
		}
		t, ok := a.buildTarget(ctx, opts, m)
		if !ok {
			continue
		}

		if a.CB.IsModelLocked(t.CoolKey) {
			opts.Logger.Debug("model locked due to backoff, skipping", "model", t.Model, "provider", t.Provider)
			continue
		}

		if a.CB.Peek(t.CoolKey) {
			active = append(active, *t)
		} else {
			t.Cooling = true
			cooling = append(cooling, *t)
		}
	}
	return append(active, cooling...)
}

func collectFreeOnlyProviders(providers map[string]*config.Provider) map[string]bool {
	result := make(map[string]bool)
	for name, p := range providers {
		if p.Billing != nil && p.Billing.FreeOnly {
			result[name] = true
		}
	}
	return result
}

func isPaidModelOnFreeOnlyProvider(m config.AgentModel, freeOnlyProviders map[string]bool, catalog *discovery.ModelCatalog, providers map[string]*config.Provider) bool {
	if !freeOnlyProviders[m.Provider] {
		return false
	}

	provider, ok := providers[m.Provider]
	if ok && provider.Billing != nil && len(provider.Billing.FreeModels) > 0 {
		for _, fm := range provider.Billing.FreeModels {
			if fm == m.Model {
				return false
			}
		}
	}

	if catalog == nil {
		return true
	}
	dm, ok := catalog.Lookup(m.Model)
	if !ok {
		return true
	}
	if dm.Pricing == nil || !dm.Pricing.HasStandardRate() {
		return false
	}
	if dm.Pricing.InputCostPer1M > DefaultFreeOnlyInputPriceThreshold {
		return true
	}
	if dm.Pricing.OutputCostPer1M > DefaultFreeOnlyInputPriceThreshold {
		return true
	}
	if isFreeModelName(m.Model) {
		return false
	}
	return true
}

func isFreeModelName(id string) bool {
	lower := strings.ToLower(id)
	if strings.HasSuffix(lower, "-free") {
		return true
	}
	if strings.HasSuffix(lower, ":free") {
		return true
	}
	if strings.Contains(lower, "/free") {
		return true
	}
	return false
}

type modelFlags struct {
	hasDynamic      bool
	hasDeferred     bool
	hasProviderOnly bool
}

func detectModelFlags(models []config.AgentModel) modelFlags {
	var flags modelFlags
	for _, m := range models {
		if m.ProviderRgx != "" || m.ModelRgx != "" {
			flags.hasDynamic = true
		}
		if m.Provider == "" && m.Model != "" {
			flags.hasDeferred = true
		}
		if m.Provider != "" && m.Model == "" && m.ProviderRgx == "" && m.ModelRgx == "" {
			flags.hasProviderOnly = true
		}
	}
	return flags
}

func (a *AgentState) expandModels(agentName string, agent config.AgentConfig, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) []config.AgentModel {
	flags := detectModelFlags(agent.Models)
	if !flags.hasDynamic && !flags.hasDeferred && !flags.hasProviderOnly {
		return agent.Models
	}

	models := agent.Models
	if flags.hasProviderOnly {
		models = a.expandProviderOnly(models, catalog, providers, logger)
	}

	if flags.hasDynamic {
		models = a.expandDynamicWithCache(agentName, models, catalog, providers, logger)
	}

	if flags.hasDeferred {
		models = a.expandDeferredProviders(models, catalog, providers, logger)
	}

	return models
}

func (a *AgentState) expandDynamicWithCache(agentName string, models []config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) []config.AgentModel {
	hash := hashDynamicModels(models)
	catTs := catalog.FetchedAt()

	a.selectorCacheMu.RLock()
	cached, hit := a.selectorCache[agentName]
	a.selectorCacheMu.RUnlock()
	if hit && cached.hash == hash && cached.timestamp.Equal(catTs) {
		return cached.models
	}

	models = expandDynamicModels(models, catalog, providers, logger)

	a.selectorCacheMu.Lock()
	a.selectorCache[agentName] = selectorCacheEntry{
		timestamp: catTs,
		models:    models,
		hash:      hash,
	}
	a.selectorCacheMu.Unlock()
	return models
}

// buildAgentModelWithFallback constructs an AgentModel for a discovered model,
// using fallback values from the discovery entry when agent model fields are zero.
func buildAgentModelWithFallback(modelName string, base config.AgentModel, disc discovery.DiscoveredModel) config.AgentModel {
	am := config.AgentModel{
		Provider:        disc.Provider,
		Model:           modelName,
		MaxContext:      base.MaxContext,
		MaxOutput:       base.MaxOutput,
		ReasoningEffort: base.ReasoningEffort,
	}
	if am.MaxContext <= 0 {
		am.MaxContext = disc.MaxContext
	}
	if am.MaxOutput <= 0 {
		am.MaxOutput = disc.MaxOutput
	}
	return am
}

// resolveModelIntField resolves an integer field (max_context or max_output) for
// a model using the three-tier priority: agent model > catalog > registry.
func resolveModelIntField(m config.AgentModel, catalog *discovery.ModelCatalog,
	getAgent func(config.AgentModel) int,
	getCatalog func(discovery.DiscoveredModel) int,
	getRegistry func(config.ModelEntry) int) int {
	if v := getAgent(m); v > 0 {
		return v
	}
	if catalog != nil {
		if dm, ok := catalog.Lookup(m.Model); ok {
			if v := getCatalog(dm); v > 0 {
				return v
			}
		}
	}
	if entry, ok := config.ModelRegistry[m.Model]; ok {
		if v := getRegistry(entry); v > 0 {
			return v
		}
	}
	return 0
}

// resolveMaxContext returns the max context window for a model, checking
// agent model entry, then discovery catalog, then static registry.
func resolveMaxContext(m config.AgentModel, catalog *discovery.ModelCatalog) int {
	return resolveModelIntField(m, catalog,
		func(am config.AgentModel) int { return am.MaxContext },
		func(dm discovery.DiscoveredModel) int { return dm.MaxContext },
		func(re config.ModelEntry) int { return re.MaxContext })
}

// resolveMaxOutput returns the max output tokens for a model, checking
// agent model entry, then discovery catalog, then static registry.
func resolveMaxOutput(m config.AgentModel, catalog *discovery.ModelCatalog) int {
	return resolveModelIntField(m, catalog,
		func(am config.AgentModel) int { return am.MaxOutput },
		func(dm discovery.DiscoveredModel) int { return dm.MaxOutput },
		func(re config.ModelEntry) int { return re.MaxOutput })
}

func expandDeferredFromCatalog(m config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) ([]config.AgentModel, bool) {
	if catalog == nil {
		return nil, false
	}
	entries := catalog.LookupAll(m.Model)
	if len(entries) == 0 {
		return nil, false
	}
	expanded := make([]config.AgentModel, 0, len(entries))
	for _, e := range entries {
		if _, ok := providers[e.Provider]; !ok {
			continue
		}
		am := buildAgentModelWithFallback(m.Model, m, e)
		logger.Debug("expanded deferred provider",
			"model", m.Model, "provider", e.Provider,
			"max_context", am.MaxContext, "max_output", am.MaxOutput)
		expanded = append(expanded, am)
	}
	return expanded, true
}

func expandDeferredFromRegistry(m config.AgentModel, providers map[string]*config.Provider, logger *slog.Logger) (config.AgentModel, bool) {
	entry, ok := config.ModelRegistry[m.Model]
	if !ok {
		return config.AgentModel{}, false
	}
	p, ok := providers[entry.Provider]
	if !ok {
		return config.AgentModel{}, false
	}
	am := config.AgentModel{
		Provider:        p.Name,
		Model:           m.Model,
		MaxContext:      m.MaxContext,
		MaxOutput:       m.MaxOutput,
		ReasoningEffort: m.ReasoningEffort,
	}
	if am.MaxContext <= 0 {
		am.MaxContext = entry.MaxContext
	}
	if am.MaxOutput <= 0 {
		am.MaxOutput = entry.MaxOutput
	}
	logger.Debug("deferred provider fallback to ModelRegistry",
		"model", m.Model, "provider", p.Name)
	return am, true
}

func (a *AgentState) expandDeferredProviders(models []config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) []config.AgentModel {
	if len(models) >= math.MaxInt/2 {
		logger.Error("model count overflow in expandDeferredProviders", "count", len(models))
		return nil
	}
	expanded := make([]config.AgentModel, 0, len(models)*2)
	for _, m := range models {
		if m.Provider != "" || m.Model == "" {
			expanded = append(expanded, m)
			continue
		}

		if result, ok := expandDeferredFromCatalog(m, catalog, providers, logger); ok {
			expanded = append(expanded, result...)
			continue
		}

		if am, ok := expandDeferredFromRegistry(m, providers, logger); ok {
			expanded = append(expanded, am)
			continue
		}

		logger.Warn("deferred provider could not be resolved",
			"model", m.Model)
	}
	return expanded
}

func hashDynamicModels(models []config.AgentModel) string {
	var parts []string
	for _, m := range models {
		if m.ProviderRgx == "" && m.ModelRgx == "" {
			continue
		}
		parts = append(parts, m.ProviderRgx, m.ModelRgx)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "|")
}

func expandWithCatalog(m config.AgentModel, providerName string, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) ([]config.AgentModel, bool) {
	if catalog == nil {
		return nil, false
	}
	discModels := catalog.ModelsForProvider(providerName)
	if len(discModels) == 0 {
		return nil, false
	}
	expanded := make([]config.AgentModel, 0, len(discModels))
	for _, dm := range discModels {
		am := buildAgentModelWithFallback(dm.ID, m, dm)
		logger.Debug("expanded provider-only entry from catalog",
			"provider", providerName, "model", dm.ID,
			"max_context", am.MaxContext, "max_output", am.MaxOutput)
		expanded = append(expanded, am)
	}
	return expanded, true
}

func expandWithRegistryFallback(providerName string, m config.AgentModel, logger *slog.Logger) ([]config.AgentModel, bool) {
	registryModels := make([]config.AgentModel, 0)
	for modelID, entry := range config.ModelRegistry {
		if entry.Provider == providerName {
			am := config.AgentModel{
				Provider:        providerName,
				Model:           modelID,
				MaxContext:      m.MaxContext,
				MaxOutput:       m.MaxOutput,
				ReasoningEffort: m.ReasoningEffort,
			}
			if am.MaxContext <= 0 {
				am.MaxContext = entry.MaxContext
			}
			if am.MaxOutput <= 0 {
				am.MaxOutput = entry.MaxOutput
			}
			registryModels = append(registryModels, am)
		}
	}
	if len(registryModels) == 0 {
		return nil, false
	}
	logger.Debug("expanded provider-only entry from ModelRegistry fallback",
		"provider", providerName, "count", len(registryModels))
	return registryModels, true
}

func (a *AgentState) expandProviderOnly(models []config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) []config.AgentModel {
	if len(models) >= math.MaxInt/2 {
		logger.Error("model count overflow in expandProviderOnly", "count", len(models))
		return nil
	}
	expanded := make([]config.AgentModel, 0, len(models)*2)
	for _, m := range models {
		if m.Provider == "" || m.Model != "" || m.ProviderRgx != "" || m.ModelRgx != "" {
			expanded = append(expanded, m)
			continue
		}

		providerName := m.Provider
		if _, ok := providers[providerName]; !ok {
			logger.Warn("provider-only entry: provider not configured", "provider", providerName)
			continue
		}

		if result, ok := expandWithCatalog(m, providerName, catalog, providers, logger); ok {
			expanded = append(expanded, result...)
			continue
		}

		if result, ok := expandWithRegistryFallback(providerName, m, logger); ok {
			expanded = append(expanded, result...)
			continue
		}

		logger.Warn("provider-only entry: no models found", "provider", providerName)
	}
	return expanded
}

func expandDynamicModels(models []config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) []config.AgentModel {
	seen := make(map[string]config.AgentModel)
	for _, m := range models {
		if !m.IsDynamic() {
			key := m.Provider + ":" + m.Model
			seen[key] = m
			continue
		}
		matchedAny := false
		for _, dm := range catalog.AllModels() {
			if !m.MatchesCatalog(dm.Provider, dm.ID) {
				continue
			}
			matchedAny = true
			if _, ok := providers[dm.Provider]; !ok {
				logger.Debug("provider from catalog not found", "provider", dm.Provider, "model", dm.ID)
				continue
			}
			key := dm.Provider + ":" + dm.ID
			seen[key] = config.AgentModel{
				Provider:        dm.Provider,
				Model:           dm.ID,
				URL:             "",
				MaxContext:      dm.MaxContext,
				MaxOutput:       dm.MaxOutput,
				ReasoningEffort: m.ReasoningEffort,
			}
		}
		if !matchedAny {
			registryModels := util.FindRegistryModels(m, providers)
			for _, rm := range registryModels {
				key := rm.Provider + ":" + rm.Model
				seen[key] = rm
			}
			if len(registryModels) > 0 {
				matchedAny = true
			}
		}
		if !matchedAny {
			logger.Warn("dynamic model entry matched no catalog or registry entries",
				"provider_rgx", m.ProviderRgx, "model_rgx", m.ModelRgx)
		}
	}

	expanded := make([]config.AgentModel, 0, len(seen))
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		expanded = append(expanded, seen[k])
	}
	return expanded
}

func (a *AgentState) selectStart(agent config.AgentConfig, agentName string, n int) int {
	a.mu.Lock()
	defer a.mu.Unlock()

	if agent.Strategy == discovery.AgentStrategyFallback {
		return 0
	}

	start := int(a.Counters[agentName]) % n
	a.Counters[agentName]++
	return start
}

func resolveTargetFormat(model string, agentModel *config.AgentModel, catalog *discovery.ModelCatalog) string {
	if agentModel != nil && agentModel.Format != "" {
		return agentModel.Format
	}
	if catalog != nil {
		if dm, ok := catalog.Lookup(model); ok {
			return dm.Format
		}
	}
	if entry, ok := config.ModelRegistry[model]; ok {
		return entry.Format
	}
	if catalog != nil && model != "" {
		return discovery.InferFormat(model)
	}
	return ""
}

func checkLocalModelAvailability(a *AgentState, m config.AgentModel, logger *slog.Logger) bool {
	if m.Provider != "ollama" || a.LocalEngineCheck == nil {
		return true
	}
	if !a.LocalEngineCheck.IsLoaded(m.Model) {
		logger.Debug("local model not loaded, skipping", "provider", m.Provider, "model", m.Model)
		return false
	}
	return true
}

func checkProviderAndLocal(a *AgentState, m config.AgentModel, providers map[string]*config.Provider, logger *slog.Logger) bool {
	if m.Provider != "" {
		provider := providers[m.Provider]
		if provider == nil || (provider.APIKey == "" && provider.AuthStyle != config.AuthStyleNone) {
			logger.Debug("provider has no API key, skipping model", "provider", m.Provider, "model", m.Model)
			return false
		}
	}
	return checkLocalModelAvailability(a, m, logger)
}

// canonicalBodyShapeFormats are the wire formats every provider's default
// URL already serves (openai canonically; anthropic via full conversion;
// gemini via the provider adapter) — they need no format_urls entry and are
// excluded from the missing-URL warn. Anything else (today:
// routing.FormatOpenAIResponses, spelled as its literal here — config sits
// left of routing in the DAG) dispatches a body the default URL cannot
// parse when the entry is missing.
var canonicalBodyShapeFormats = map[string]bool{
	"openai": true, "anthropic": true, "gemini": true,
}

// resolveTargetFormatURLs collects the provider's per-format URL overrides,
// warning loudly when a model declares a format the provider has no URL
// entry for (see canonicalBodyShapeFormats): the dispatch then silently
// falls back to the provider's default URL — for openai-responses that means
// a Responses-shaped body hits the chat-completions endpoint, a guaranteed
// upstream 400 that is baffling at request time. First target build is the
// only reliable surfacing point (load-time validation cannot know every
// provider override).
func resolveTargetFormatURLs(m config.AgentModel, providers map[string]*config.Provider, logger *slog.Logger) map[string]string {
	formatURLs := map[string]string{}
	if m.Provider == "" {
		return formatURLs
	}
	provider := providers[m.Provider]
	if provider == nil {
		return formatURLs
	}
	formatURLs = provider.FormatURLs
	if m.Format != "" && !canonicalBodyShapeFormats[m.Format] && formatURLs[m.Format] == "" && m.URL == "" && logger != nil {
		logger.Warn("model format has no provider format_urls entry; dispatching to the provider's default URL",
			"provider", m.Provider, "model", m.Model, "format", m.Format)
	}
	return formatURLs
}

// CoolKeyFor builds the circuit-breaker bookkeeping key for an
// (agent, provider, model) triple — the namespace's SINGLE construction
// site (NENYA-395 remediation): the model component is canonicalized
// (util.CanonicalModelKey) so spelling variants of one model share one
// circuit, and every consumer of the key namespace MUST build through
// this constructor rather than composing the string by hand.
func CoolKeyFor(agentName, provider, model string) string {
	return agentName + ":" + provider + ":" + util.CanonicalModelKey(model)
}

// buildTarget builds a single upstream target for the given model entry,
// reporting ok=false when the entry is skipped (context fit, capabilities,
// provider availability, unknown provider).
func (a *AgentState) buildTarget(ctx context.Context, opts TargetBuildOpts, m config.AgentModel) (*UpstreamTarget, bool) {
	catalog, providers, logger := opts.Catalog, opts.Providers, opts.Logger

	maxCtx := resolveMaxContext(m, catalog)
	if maxCtx > 0 && opts.TokenCount > maxCtx {
		logger.Info("skipping model: exceeds max_context",
			"provider", m.Provider, "model", m.Model, "max_context", maxCtx, "tokens", opts.TokenCount)
		return nil, false
	}

	if opts.AutoContextSkip && maxCtx > 0 && opts.TokenCount > 0 && maxCtx < opts.TokenCount*2 {
		logger.Info("skipping model: context headroom too small",
			"provider", m.Provider, "model", m.Model, "max_context", maxCtx, "tokens", opts.TokenCount)
		return nil, false
	}

	if !checkCapabilities(m, catalog) {
		return nil, false
	}

	if !checkProviderAndLocal(a, m, providers, logger) {
		return nil, false
	}

	maxOut := resolveMaxOutput(m, catalog)

	formatURLs := resolveTargetFormatURLs(m, providers, logger)
	p := ProviderURL(m.Provider, m.URL, m.Format, formatURLs, providers)
	if p == "" {
		logger.Warn("unknown provider, skipping model", "provider", m.Provider, "model", m.Model)
		return nil, false
	}

	t := &UpstreamTarget{
		URL:             p,
		Model:           m.Model,
		Format:          resolveTargetFormat(m.Model, &m, catalog),
		CoolKey:         CoolKeyFor(opts.AgentName, m.Provider, m.Model),
		Provider:        m.Provider,
		MaxOutput:       maxOut,
		MaxContext:      maxCtx,
		ReasoningEffort: m.ReasoningEffort,
	}

	applyAccountCredential(ctx, t, opts.AccountSelector, m, resolvePreferredAccount(opts.Preferred, providers, m.Provider))
	// NENYA-490 review r1: precompute the sibling stand-down keys at build
	// time (NENYA-177 hot-path discipline) — breakerGate consults them per
	// target per attempt, and per-check credential hashing was two
	// allocations on the dispatch hot path.
	t.AccountCoolKey = AccountCoolKeyFor(*t)
	t.PlanCoolKey = PlanCoolKeyFor(*t, providers)

	return t, true
}

// resolvePreferredAccount returns the session's account preference for a
// target, honoring the provider's session_sticky_keys opt-out (NENYA-29):
// opted-out providers always rotate via LRU instead of the pinned account.
func resolvePreferredAccount(preferred *AccountPreference, providers map[string]*config.Provider, providerName string) *AccountPreference {
	if preferred == nil {
		return nil
	}
	if pr := providers[providerName]; pr != nil && pr.SessionStickyKeys != nil && !*pr.SessionStickyKeys {
		return nil
	}
	return preferred
}

// applyAccountCredential resolves and assigns the account credential for a
// target: the sticky session's pinned account when the preference applies and
// the selector supports by-ID selection, else the LRU-selected account via
// SelectCredentialForModel. Leaves the target's credential fields empty when
// no account can be resolved.
func applyAccountCredential(ctx context.Context, t *UpstreamTarget, accountSelector AccountSelector, m config.AgentModel, preferred *AccountPreference) {
	if accountSelector == nil || m.Provider == "" {
		return
	}
	cred, acctID, ok := "", "", false
	if preferred.matches(m.Provider, m.Model) {
		if pref, canPrefer := accountSelector.(PreferredAccountSelector); canPrefer {
			cred, acctID, ok = pref.SelectCredentialForPreferredAccount(ctx, m.Provider, m.Model, preferred.AccountID)
		}
	}
	if !ok {
		cred, acctID, ok = accountSelector.SelectCredentialForModel(ctx, m.Provider, m.Model)
	}
	if ok {
		t.AccountName = acctID
		t.Credential = cred
	}
}

// ActivateCooldown forces the circuit breaker for a target into the open state
// for the specified cooldown duration.
func (a *AgentState) ActivateCooldown(target UpstreamTarget, cooldownDuration time.Duration) {
	if target.CoolKey == "" || target.BYOK {
		// A BYOK request does not represent the shared account's health
		// (NENYA-195): never cool it down on the caller's behalf.
		return
	}
	a.CB.ForceOpen(target.CoolKey, cooldownDuration)
}

// RecordFailure records a failure for a target's circuit breaker,
// potentially opening the circuit after the threshold is reached.
func (a *AgentState) RecordFailure(target UpstreamTarget, cooldownDuration time.Duration) {
	if target.CoolKey == "" || target.BYOK {
		// BYOK failures are the caller's credential's business, not the
		// shared account's (NENYA-195): no breaker/cooldown write.
		return
	}
	a.CB.RecordFailure(target.CoolKey, cooldownDuration)
}

// RecordFailureFreshAt records a failure fenced by its dispatch instant
// (NENYA-483, mirroring RecordSuccessFreshAt): evidence from a dispatch
// that predates the circuit's last transition is stale and is dropped —
// a long-queued dispatch's failure must not re-open a recovered circuit
// or extend cooldown against current-state decisions. BYOK targets and
// empty CoolKeys stand down (NENYA-195). Returns false when the evidence
// was stale-rejected or stood down.
func (a *AgentState) RecordFailureFreshAt(target UpstreamTarget, dispatchedAt time.Time, cooldownDuration time.Duration) bool {
	if target.CoolKey == "" || target.BYOK {
		return false
	}
	return a.CB.RecordFailureFreshAt(target.CoolKey, dispatchedAt, cooldownDuration)
}

// RecordFailureWithStatusFreshAt records a status-classified failure fenced
// by its dispatch instant (NENYA-483): stale in-flight evidence is dropped
// with a zero decision instead of re-opening a recovered circuit. BYOK
// targets and empty CoolKeys stand down (NENYA-195).
func (a *AgentState) RecordFailureWithStatusFreshAt(target UpstreamTarget, dispatchedAt time.Time, status int, body string) resilience.CooldownDecision {
	if target.CoolKey == "" || target.BYOK {
		return resilience.CooldownDecision{}
	}
	return a.CB.RecordFailureWithStatusFreshAt(target.CoolKey, dispatchedAt, status, body)
}

// ExtendModelLock extends a target's model lock to cover at least until
// (NENYA-398): upstream-declared windows flow into the model-lock
// namespace at bench time so bench-driven rejections surface the
// upstream budget. Monotonic inside the breaker; BYOK targets and
// empty CoolKeys stand down (NENYA-195) — a caller-funded request's
// benching never writes shared-account state.
func (a *AgentState) ExtendModelLock(target UpstreamTarget, until time.Time) {
	if target.CoolKey == "" || target.BYOK {
		return
	}
	a.CB.ExtendModelLock(target.CoolKey, until)
}

// RecordFailureWithStatus records a failure with HTTP status and body for
// error-semantic classification. Returns the CooldownDecision for observability.
func (a *AgentState) RecordFailureWithStatus(target UpstreamTarget, status int, body string) resilience.CooldownDecision {
	if target.CoolKey == "" || target.BYOK {
		// A caller-supplied credential's failure must not cool down the
		// shared account (NENYA-195).
		return resilience.CooldownDecision{}
	}
	decision := a.CB.RecordFailureWithStatus(target.CoolKey, status, body)
	if a.Metrics != nil {
		a.Metrics.RecordCBFailure(target.CoolKey)
	}
	return decision
}

// RecordSuccessFreshAt mirrors CircuitBreaker.RecordSuccessFreshAt: a
// success whose dispatch instant predates the circuit's last state
// transition is stale in-flight evidence and must not count toward recovery
// (8c5722d1 item 4). When the guard records, the CB success metric fires —
// the same telemetry channel legacy RecordSuccess drives.
func (a *AgentState) RecordSuccessFreshAt(key string, dispatchedAt time.Time) {
	if a.CB.RecordSuccessFreshAt(key, dispatchedAt) {
		if a.Metrics != nil {
			a.Metrics.RecordCBSuccess(key)
		}
	}
}

// RecordSuccess records a successful request for the given circuit breaker key,
// potentially transitioning the circuit to closed state.
func (a *AgentState) RecordSuccess(key string) {
	a.CB.RecordSuccess(key)
	if a.Metrics != nil {
		a.Metrics.RecordCBSuccess(key)
	}
}

// RecordSuccessWithModel records a successful request and clears the model
// lock and backoff for the given key and model.
func (a *AgentState) RecordSuccessWithModel(key, model string) {
	a.CB.RecordSuccessWithModel(key, model)
}

// ActiveCooldowns returns the number of currently active cooldowns.
func (a *AgentState) ActiveCooldowns() int {
	return a.CB.ActiveCount()
}

// CBSnapshot returns a snapshot of all circuit breaker states as a map
// from key to state name.
func (a *AgentState) CBSnapshot() map[string]string {
	return a.CB.Snapshot()
}

// CBDetailedSnapshot returns a detailed snapshot including circuit states,
// model locks, and backoff levels. Used by the /statsz endpoint for
// observability.
func (a *AgentState) CBDetailedSnapshot() map[string]interface{} {
	return a.CB.SnapshotDetailed()
}

// CountersCopy returns a shallow copy of the per-agent request counters so
// they can be preserved across config reloads.
func (a *AgentState) CountersCopy() map[string]uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Counters == nil {
		return nil
	}
	cpy := make(map[string]uint64, len(a.Counters))
	for k, v := range a.Counters {
		cpy[k] = v
	}
	return cpy
}

// CountersMerge merges the provided counters into the AgentState, restoring
// state after a config reload.
func (a *AgentState) CountersMerge(src map[string]uint64) {
	if src == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Counters == nil {
		a.Counters = make(map[string]uint64)
	}
	for k, v := range src {
		a.Counters[k] = v
	}
}

func checkCapabilities(m config.AgentModel, catalog *discovery.ModelCatalog) bool {
	if len(m.RequiredCapabilities) == 0 {
		return true
	}

	if catalog == nil {
		return true
	}

	dm, hasMeta := catalog.Lookup(m.Model)
	if !hasMeta || dm.Metadata == nil {
		return false
	}

	return modelHasCapabilities(dm.Metadata, m.RequiredCapabilities)
}

// ResolveWindowMaxContext returns the maximum context window across all models
// configured for a given agent name. Returns 0 if the agent is not found.
func ResolveWindowMaxContext(modelName string, agents map[string]config.AgentConfig, catalog *discovery.ModelCatalog) int {
	agent, ok := agents[modelName]
	if !ok {
		return 0
	}

	maxCtx := 0
	for _, m := range agent.Models {
		mc := resolveMaxContext(m, catalog)
		if mc > maxCtx {
			maxCtx = mc
		}
	}
	return maxCtx
}

// ResolveWindowMaxOutput returns the maximum output token limit across all
// models in an agent's chain, using the three-tier resolution.
// Returns 0 if the agent is not found.
// Note: Only inspects statically configured models. Dynamic/regex-based model
// entries that expand at request time are not resolved here.
func ResolveWindowMaxOutput(agentName string, agents map[string]config.AgentConfig, catalog *discovery.ModelCatalog) int {
	agent, ok := agents[agentName]
	if !ok {
		return 0
	}
	maxOut := 0
	for _, m := range agent.Models {
		if mo := resolveMaxOutput(m, catalog); mo > maxOut {
			maxOut = mo
		}
	}
	return maxOut
}

// AgentCapabilities holds the intersection of capabilities across all models
// in an agent's chain. A capability is true only if every model supports it.
type AgentCapabilities struct {
	SupportsVision    bool
	SupportsToolCalls bool
	SupportsReasoning bool
}

// ResolveAgentCapabilities computes the intersection of capabilities across
// all models in an agent's chain. Returns all-false if the agent is not found,
// has no models, or if any model's metadata cannot be resolved (conservative:
// assume unsupported).
// Note: Only inspects statically configured models. Dynamic/regex-based model
// entries that expand at request time are not resolved and cause the function
// to fall back to inference from the model ID, which may produce less accurate
// capability data.
func ResolveAgentCapabilities(agentName string, agents map[string]config.AgentConfig, catalog *discovery.ModelCatalog) AgentCapabilities {
	agent, ok := agents[agentName]
	if !ok || len(agent.Models) == 0 {
		return AgentCapabilities{}
	}
	caps := AgentCapabilities{
		SupportsVision:    true,
		SupportsToolCalls: true,
		SupportsReasoning: true,
	}
	for _, m := range agent.Models {
		meta := resolveModelMetadata(m, catalog)
		if meta == nil {
			slog.Warn("could not resolve model metadata for agent capabilities",
				"model", m.Model, "agent", agentName,
			)
			return AgentCapabilities{}
		}
		caps.SupportsVision = caps.SupportsVision && meta.SupportsVision
		caps.SupportsToolCalls = caps.SupportsToolCalls && meta.SupportsToolCalls
		caps.SupportsReasoning = caps.SupportsReasoning && meta.SupportsReasoning
	}
	return caps
}

// resolveModelMetadata returns the ModelMetadata for a model, checking the
// discovery catalog first, then inferring from the model ID prefix patterns.
// Returns nil only if the model is absent from the catalog AND no inference
// rule matches the model ID.
func resolveModelMetadata(m config.AgentModel, catalog *discovery.ModelCatalog) *discovery.ModelMetadata {
	if catalog != nil {
		if dm, ok := catalog.Lookup(m.Model); ok && dm.Metadata != nil {
			return dm.Metadata
		}
	}
	return discovery.InferCapabilities(m.Model)
}

// AgentPricing holds the average cost across all models in an agent's chain
// that have pricing data.
type AgentPricing struct {
	InputCostPer1M  float64
	OutputCostPer1M float64
	// Peak/cached averages are display-only (time-of-day surcharges and
	// cache-read discounts averaged across the chain); routing decisions
	// use the standard baseline so they never oscillate with the clock.
	// Denominator: all dimensions average over the models that declare a
	// standard rate (HasStandardRate) — peak-less priced models contribute
	// 0 to the peak/cached averages, and peak-only models are excluded
	// entirely (no billing/display path prices them today).
	PeakInputCostPer1M   float64
	PeakOutputCostPer1M  float64
	CachedInputCostPer1M float64
	HasPricing           bool
}

// ResolveAgentPricing computes the average pricing across all models in an
// agent's chain. Models without pricing data are excluded from the average;
// peak/cached dimensions average over the same denominator (see AgentPricing).
// Returns HasPricing=false if the agent is not found or no models have pricing.
// Note: Only inspects statically configured models. Dynamic/regex-based model
// entries that expand at request time are not resolved here.
func ResolveAgentPricing(agentName string, agents map[string]config.AgentConfig, catalog *discovery.ModelCatalog) AgentPricing {
	agent, ok := agents[agentName]
	if !ok {
		return AgentPricing{}
	}
	var totalIn, totalOut, totalPeakIn, totalPeakOut, totalCachedIn float64
	count := 0
	for _, m := range agent.Models {
		p := resolveModelPricing(m, catalog)
		if p == nil {
			continue
		}
		totalIn += p.InputCostPer1M
		totalOut += p.OutputCostPer1M
		totalPeakIn += p.PeakInputCostPer1M
		totalPeakOut += p.PeakOutputCostPer1M
		totalCachedIn += p.CachedInputCostPer1M
		count++
	}
	if count == 0 {
		return AgentPricing{}
	}
	n := float64(count)
	return AgentPricing{
		InputCostPer1M:       totalIn / n,
		OutputCostPer1M:      totalOut / n,
		PeakInputCostPer1M:   totalPeakIn / n,
		PeakOutputCostPer1M:  totalPeakOut / n,
		CachedInputCostPer1M: totalCachedIn / n,
		HasPricing:           true,
	}
}

// resolveModelPricing returns the pricing for a model, checking the discovery
// catalog first (with static peak/cached dimensions overlaid where the
// discovered entry lacks them), then the static registry. Returns nil if no
// pricing is available.
func resolveModelPricing(m config.AgentModel, catalog *discovery.ModelCatalog) *discovery.PricingEntry {
	if catalog != nil {
		if p := catalogPricingWithStaticOverlay(m, catalog); p != nil {
			return p
		}
	}
	if entry, ok := config.ModelRegistry[m.Model]; ok && entry.Pricing.HasStandardRate() {
		return &discovery.PricingEntry{
			InputCostPer1M:       entry.Pricing.InputCostPer1M,
			OutputCostPer1M:      entry.Pricing.OutputCostPer1M,
			PeakInputCostPer1M:   entry.Pricing.PeakInputCostPer1M,
			PeakOutputCostPer1M:  entry.Pricing.PeakOutputCostPer1M,
			CachedInputCostPer1M: entry.Pricing.CachedInputCostPer1M,
			Currency:             "USD",
		}
	}
	return nil
}

// catalogPricingWithStaticOverlay returns the discovered pricing for a model
// with the static registry's peak/cached dimensions overlaid where the
// discovered entry lacks them (discovered pricing, e.g. OpenRouter, is
// baseline-only). Returns nil when the catalog has no priced entry.
func catalogPricingWithStaticOverlay(m config.AgentModel, catalog *discovery.ModelCatalog) *discovery.PricingEntry {
	dm, ok := catalog.Lookup(m.Model)
	if !ok || dm.Pricing == nil || !dm.Pricing.HasStandardRate() {
		return nil
	}
	p := *dm.Pricing
	entry, ok := config.ModelRegistry[m.Model]
	if !ok {
		return &p
	}
	if p.PeakInputCostPer1M == 0 {
		p.PeakInputCostPer1M = entry.Pricing.PeakInputCostPer1M
	}
	if p.PeakOutputCostPer1M == 0 {
		p.PeakOutputCostPer1M = entry.Pricing.PeakOutputCostPer1M
	}
	if p.CachedInputCostPer1M == 0 {
		p.CachedInputCostPer1M = entry.Pricing.CachedInputCostPer1M
	}
	return &p
}

// SortTargetsByLatencyWithWarmth orders targets by median latency using the
// provided latency tracker, with the NENYA-190 cache-warmth tie-break: when
// the warm predicate reports one of two near-tied (within warmBand, a
// fraction of the larger raw median — the configurable NENYA-202 knob)
// targets as cache-warm, it orders first. If jitterFn is non-nil, it applies
// randomization (±5%) to prevent thundering herd. Returns the original slice
// if latencyTracker is nil or the slice has ≤1 element. warm may be nil.
func SortTargetsByLatencyWithWarmth(targets []UpstreamTarget, lt *infra.LatencyTracker, jitterFn func() float64, warm func(model, provider string) bool, warmBand float64) []UpstreamTarget {
	if lt == nil || len(targets) <= 1 {
		return targets
	}

	keys := make([]infra.LatencyKey, len(targets))
	for i, t := range targets {
		keys[i] = infra.LatencyKey{Model: t.Model, Provider: t.Provider}
	}

	indices := lt.SortByLatencyWithWarmth(keys, jitterFn, warm, warmBand)

	sorted := make([]UpstreamTarget, len(targets))
	for i, idx := range indices {
		sorted[i] = targets[idx]
	}
	return sorted
}

func modelHasCapabilities(meta *discovery.ModelMetadata, required []string) bool {
	for _, cap := range required {
		parsed := discovery.Capability(cap)
		if !meta.HasCapability(parsed) {
			return false
		}
	}
	return true
}
