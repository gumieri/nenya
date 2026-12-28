package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/adapter"
	"github.com/nenya/internal/auth"
	"github.com/nenya/internal/billing"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/local"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/mcp/oauth"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/pseudonym"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/security"
	"github.com/nenya/internal/tiktoken"
	"github.com/nenya/internal/util"
)

var _ routing.AccountSelector = (*NenyaGateway)(nil)
var _ billing.AccountLister = (*NenyaGateway)(nil)

// warnModelsMissingMaxContext logs warnings for providers with models that lack MaxContext.
// When MaxContext is unknown, proactive truncation is disabled. The full payload is
// sent upstream; if the provider returns context_length_exceeded, Nenya will
// automatically retry with summarization (if AutoRetryOnContextLimitEnabled).
func warnModelsMissingMaxContext(logger *slog.Logger, providers map[string]*config.Provider, catalog *discovery.ModelCatalog) {
	providersMissingMaxContext := make(map[string][]string)

	for _, m := range catalog.AllModels() {
		if m.MaxContext <= 0 {
			providersMissingMaxContext[m.Provider] = append(providersMissingMaxContext[m.Provider], m.ID)
		}
	}

	for provider, models := range providersMissingMaxContext {
		if provider == "" {
			provider = "static config"
		}
		modelList := util.JoinBackticks(models)
		logger.Warn("provider has models without max_context configured — proactive truncation disabled; upstream may return context_length_exceeded (retries with summarization will be attempted)",
			"provider", provider,
			"models", modelList,
			"count", len(models))
	}
}

// NenyaGateway is the top-level container that holds all gateway components:
// configuration, HTTP clients, provider registry, MCP clients, metrics,
// rate limiter, caches, and the token counter.
type NenyaGateway struct {
	Config       config.Config
	Client       *http.Client
	OllamaClient *http.Client
	// PolicyHash fingerprints the serving policy — merged config plus
	// resolved credentials (8c5722d1 item 5). A SIGHUP whose freshly loaded
	// policy hashes equal skips the rebuild entirely.
	PolicyHash uint64
	// drain gates request admission against disposal (AUD-07 / NENYA-215):
	// in-flight requests hold the gateway alive across a reload until the
	// swapped-out instance's CloseWhenDrained finishes. Zero value ready.
	drain drainGate
	// ProviderClients maps provider name to a dedicated HTTP client with a
	// non-default response-header timeout (transport-level TTFB bound).
	// Populated in New; providers absent here share Client via ClientFor.
	ProviderClients map[string]*http.Client
	// ReasoningClient carries the reasoning-class header-wait headroom
	// (Gateway Hardening II): a base-transport clone whose
	// ResponseHeaderTimeout is governance.reasoning_header_wait_seconds
	// (default 600s) instead of the fleet 30s, selected by ClientForTarget
	// for reasoning-capable models when the provider declares no explicit
	// transport overrides. Nil when the knob is 0 (headroom disabled).
	// Ollama-format providers dispatch via OllamaClient and are outside
	// the knob (use their timeout_seconds).
	ReasoningClient *http.Client
	Secrets         *config.SecretsConfig
	Providers       map[string]*config.Provider
	RateLimiter     *infra.RateLimiter
	// KeyUsage enforces per-API-key rate limits and token budgets, plus
	// per-provider daily budget tiers (NENYA-20). In-memory by design.
	KeyUsage           *auth.KeyUsageTracker
	ConcurrencyLimiter *infra.ConcurrencyLimiter
	SecretPatterns     []*regexp.Regexp
	BlockedPatterns    []*regexp.Regexp
	EntropyFilter      *pipeline.EntropyFilter
	// PseudonymTable/PseudonymSalt/PseudonymRestoreMap carry the
	// reversible pseudonymization state (NENYA-357); all nil/empty when
	// governance.pseudonym is disabled. The table and salt feed the
	// request-side interceptor; the restore map is DERIVED from them (the
	// pseudonym -> canonical-term map the response path arms the egress
	// guard's hold-back with) — the mapping is never persisted, never
	// logged, and shares the salt's lifetime (a rotated salt derives a
	// disjoint pseudonym space).
	PseudonymTable      *pseudonym.Table
	PseudonymSalt       []byte
	PseudonymRestoreMap map[string]string
	// StemCloaker is the C050 Go identifier-stem cloak state (NENYA-360);
	// nil when governance.pseudonym.code is disabled. It keys on
	// PseudonymSalt and emits the request-scoped renderings the response
	// path merges with PseudonymRestoreMap.
	StemCloaker *pipeline.StemCloaker
	// RedactionAudit receives structure-only redaction events for the
	// tamper-evident audit log (NENYA-362); nil when disabled. The
	// concrete writer is opened once by the process entrypoint and
	// carried across reloads — the file handle and chain state outlive
	// any single configuration.
	RedactionAudit pipeline.RedactionAuditSink
	Stats          *infra.UsageTracker
	// Calibration learns per-model cl100k drift ratios from real upstream
	// usage (NENYA-135); nil means the loop is disabled and estimates are
	// raw cl100k. Nil-safe methods everywhere.
	Calibration *infra.CalibrationTracker
	Metrics     *infra.Metrics
	Logger      *slog.Logger
	// tokenFallbackWarn gates the single warning emitted when the embedded
	// BPE vocabulary cannot be loaded (NENYA-157).
	tokenFallbackWarn sync.Once
	AgentState        *routing.AgentState
	ThoughtSigCache   *infra.ThoughtSignatureCache
	// WindowSummaries caches window-compaction engine summaries so the
	// compacted head stays stable across turns (NENYA-24).
	WindowSummaries *pipeline.SummaryCache
	// WindowHeads caches the deterministic window "tfidf" head by
	// conversation lineage so the compacted prefix stays byte-identical
	// across appended turns.
	WindowHeads *pipeline.WindowHeadCache
	// TfidfSelections freezes the TF-IDF interceptor's block selections so a
	// message's keep/drop decision is stable across turns even as the
	// prior-messages query evolves.
	TfidfSelections *pipeline.TfidfSelectionCache
	// WindowFidelityGate optionally judges freshly generated window
	// summaries (governance.judgments.summary_fidelity.enabled); built
	// at chain-build time, nil disables the gate. Consumed by
	// buildWindowDeps in the proxy layer.
	WindowFidelityGate *pipeline.Judge
	// EgressScreenJudge optionally adjudicates flagged egress content
	// (governance.judgments.egress_screen.enabled); built at chain-build
	// time, nil disables the screen. Consumed by egressScreenFor in the
	// proxy layer.
	EgressScreenJudge *pipeline.Judge
	ResponseCache     *infra.ResponseCache
	Embedder          infra.EmbeddingProvider
	MCPClients        map[string]*mcp.Client
	MCPToolIndex      *mcp.ToolRegistry
	// ToolSelectionMemo carries the NENYA-396 TTL-preservation state for
	// cache-stable MCP tool declarations, keyed per (agent, conversation,
	// server). Survives gateway reloads: stale entries decay by TTL.
	ToolSelectionMemo *infra.ToolSelectionMemo
	// mcpUnavailable records configured MCP servers that are NOT usable,
	// keyed by server name, with the reason (NENYA-183): a server missing a
	// declared required header (recorded at construction) or one that refused
	// the configured credential (401/403, recorded at construction or at
	// runtime when a call is rejected). A request whose agent selects such a
	// server fails closed instead of silently running without its tools. A
	// successful call clears the entry, so a recovered credential re-enables
	// the server without a reload.
	mcpUnavailableMu sync.RWMutex
	mcpUnavailable   map[string]mcpUnavailableEntry

	// mcpStatusMu / mcpStatus track the per-server connection outcome of the
	// last discovery attempt (NENYA-152): ok | discovering | failed, with the
	// last error and the time the status was set, surfaced in /statsz so a
	// dead server is visible without grepping logs.
	mcpStatusMu sync.RWMutex
	mcpStatus   map[string]MCPServerStatusEntry

	// mcpGrantMu / mcpGrantCancels track the pending out-of-band OAuth
	// grants (review round 2, finding 4): Close cancels them so their
	// loopback listeners die with the gateway instead of outliving it.
	mcpGrantMu      sync.Mutex
	mcpGrantCancels []context.CancelFunc
	ModelCatalog    *discovery.ModelCatalog
	HealthRegistry  *discovery.HealthRegistry
	LatencyTracker  *infra.LatencyTracker
	// CacheState observes per-(model, provider) cache warmth at the usage
	// sites, so reorder decisions and /statsz can account for cache warmth
	// (NENYA-190).
	CacheState        *infra.CacheStateTracker
	CostTracker       *infra.CostTracker
	BillingTracker    *billing.BillingTracker
	QuotaFetcher      *billing.QuotaFetcher
	AccountManager    *auth.AccountManager
	SecureMem         *security.SecureMem
	ClientTokenRef    security.SecureToken
	ProviderKeyTokens map[string]security.SecureToken
	// exchangeReg owns THIS gateway's exchanged/short-lived credentials
	// (issue d2e00e40): every gateway builds a fresh registry (reload
	// hands ownership to the new gateway's instance — the old one keeps
	// serving its own view until drained), and Close stops it.
	exchangeReg *exchangeRegistry
	// exchangeClient is the client this gateway's registry exchanges with
	// (fleet transport clone + 30s timeout rebuilt PER GATEWAY in
	// production so network-policy changes reach new STS calls — m4).
	exchangeClient *http.Client
	// exchangeClientOverride is the test-injected client carried across
	// reloads (httptest certs are unknown to the fleet transport); nil in
	// production (review round 2, MINOR-1).
	exchangeClientOverride *http.Client
	LocalEngineManager     *local.EngineManager
	InterceptorChain       *pipeline.InterceptorChain
	// MCPSecurityChain is the deterministic security subset of
	// InterceptorChain (redact/entropy/injection tier-1): re-run by the MCP
	// multi-turn loop on tool results appended mid-conversation, which never
	// pass through the request-time chain (NENYA-136). Nil when the main
	// chain was never built.
	MCPSecurityChain *pipeline.InterceptorChain
	SessionRouter    *routing.SessionRouter
	tokMu            sync.RWMutex
	// lockSweeper removes expired model locks for the gateway's lifetime
	// (AUD-44 / NENYA-230); stopped in Close.
	lockSweeper *auth.LockSweeper
}

// New creates a new NenyaGateway with the given configuration, secrets,
// and logger. It initializes HTTP clients, provider registry, rate limiter,
// metrics, MCP clients, and starts dynamic model discovery plus the
// service-lifetime quota poller.
func New(ctx context.Context, cfg config.Config, secrets *config.SecretsConfig, logger *slog.Logger) *NenyaGateway {
	return newGateway(ctx, cfg, secrets, logger, true, nil, nil)
}

// newGateway is New with control over the quota poller start (AUD-08 /
// NENYA-216): the poller captures the gw.BillingTracker passed to Start,
// and Reload replaces that field with the CARRIED tracker after building
// the gateway — a poller started by New on the reload path would feed the
// orphaned fresh tracker while the live one loses its poller the moment
// the old gateway drains (polled quota exhaustion goes dead). Reload
// starts the poller itself, after the carry.
func newGateway(ctx context.Context, cfg config.Config, secrets *config.SecretsConfig, logger *slog.Logger, startQuota bool, carriedMetrics *infra.Metrics, exchangeClientOverride *http.Client) *NenyaGateway {
	cfg = mergeBuiltInProviders(cfg)
	// The fleet network policy is resolved (and its CA bundle read) once
	// per start and threaded to every transport construction site.
	global, policyErr := globalNetworkPolicy(cfg.Network)
	if policyErr != nil {
		logger.Error("fleet network policy invalid — transports fall back to fleet defaults (per-provider overrides still honored)", "err", policyErr)
		global = networkPolicy{}
	}
	secureClient, ollamaClient, baseTransport := createHTTPClients(cfg, global, logger)

	// Reasoning-class header-wait headroom (Gateway Hardening II): a
	// base-transport clone whose ResponseHeaderTimeout carries the
	// reasoning default (600s). Post-header behavior is identical —
	// streaming contexts stay unbounded (stall reader governs) and
	// non-streaming contexts keep the provider/governance deadline.
	var reasoningClient *http.Client
	if wait := cfg.Governance.EffectiveReasoningHeaderWait(); wait > 0 {
		rt := baseTransport.Clone()
		rt.ResponseHeaderTimeout = wait
		reasoningClient = &http.Client{Transport: rt}
	}

	timeout := cfg.Governance.EffectiveUpstreamTimeout()
	if timeout == 0 {
		idle := cfg.Governance.EffectiveStreamIdleTimeout()
		if idle == 0 {
			logger.Warn("upstream timeout and stream idle timeout are both unlimited (0) — no stall detection")
		} else {
			logger.Warn("upstream client timeout is unlimited (governance.upstream_timeout_seconds=0), relying on stream idle timeout", "idle_timeout", idle)
		}
	} else {
		logger.Info("upstream client timeout configured", "timeout", timeout, "timeout_h", timeout.Hours(), "config_field", "governance.upstream_timeout_seconds")
	}

	providers := config.ResolveProviders(&cfg, secrets)

	// AUD-17 (NENYA-217 sibling): a reload carries the process-wide Metrics
	// instance, so the components constructed below (ResponseCache, MCP
	// transports, discovery) must be wired to the CARRIED instance from the
	// start — building them against a fresh one and re-pointing only
	// gw.Metrics afterwards orphans their metrics (cache hit/miss counters
	// and MCP transport gauges silently vanish into a discarded instance).
	metrics := carriedMetrics
	if metrics == nil {
		metrics = infra.NewMetrics()
	}
	// NENYA-131: with telemetry_unauthenticated the /metrics scrape is
	// unauthenticated too, so auth metrics must not carry API key names.
	metrics.SetAuthLabelRedaction(cfg.Server.TelemetryUnauthenticated)

	sm, clientTokenRef := initSecureMem(secrets, logger, cfg.Server.SecureMemoryRequired, metrics)
	providerKeyTokens := initProviderKeyTokens(sm, secrets, logger, metrics)

	sealSecureMem(sm, logger, metrics)

	// Exchanged/short-lived credentials (issue d2e00e40): EVERY gateway
	// owns a FRESH registry (review round 1, B1/M1/M2 — a shared instance
	// let the old gateway's Close kill the new lifecycle, let reconcile
	// mutate serving state pre-swap, and leaked the subject during the
	// drain window). The old gateway keeps serving its own view until it
	// drains and closes; the new gateway's registry seeds ASYNCHRONOUSLY
	// on its own context, so boot and reload never block on STS round-
	// trips and a slow or failing STS cannot stall them (a key stays
	// configured-but-absent and dispatch refuses — never an ambient
	// fallback, GHSA-vjv9). The exchange client keeps the fleet transport
	// policy with a tight, non-default 30s timeout and is REBUILT per
	// gateway, so network-policy changes apply to new STS calls
	// (review round 1, m4). Tests inject a trusted client via the
	// override (httptest certs are unknown to the fleet transport).
	// Keep the ORIGINAL param untouched (review round 2, MINOR-1): prod
	// passes nil and must store nil so Reload rebuilds the client per
	// gateway; tests pass the injected client so it is carried.
	exchangeClient := exchangeClientOverride
	if exchangeClient == nil {
		exchangeClient = &http.Client{Transport: baseTransport.Clone(), Timeout: 30 * time.Second}
	}
	exchangeReg := buildExchangeRegistry(ctx, exchangeClient, secrets, sm, providerKeyTokens, logger, metrics)
	keyProvider := buildKeyProvider(sm, providerKeyTokens, providers, exchangeReg)

	// Discovery fetches keep the fetcher's tight timeouts (5s dial/TLS,
	// 10s response header) instead of the dispatch defaults: a stalled
	// provider endpoint must not hang its discovery goroutine for the full
	// dispatch window. The fleet policy (CA/proxy/TLS floor) is preserved
	// by cloning the policy-applied base transport.
	discoveryTransport := baseTransport.Clone()
	discoveryTransport.DialContext = (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 5 * time.Second,
	}).DialContext
	discoveryTransport.TLSHandshakeTimeout = 5 * time.Second
	discoveryTransport.ResponseHeaderTimeout = 10 * time.Second
	discoveryTransport.IdleConnTimeout = 10 * time.Second
	discoveryClient := &http.Client{Transport: discoveryTransport}
	// Bounded seed wait (review round 2, MAJOR-1): discovery runs
	// synchronously right after the registry build — without this, an
	// async seed that loses the race leaves exchange-configured providers
	// silently undiscovered until the next SIGHUP. Bounded (5s cap, only
	// when exchange keys are configured; terminal failures settle
	// immediately); stragglers surface as visible injectAuth refusals via
	// the discovery gate.
	exchangeReg.waitForSeeds(5 * time.Second)
	mergedCatalog, healthRegistry := performModelDiscovery(ctx, &cfg, providers, discoveryDeps{
		discoveryClient:    discoveryClient,
		ollamaClient:       ollamaClient,
		metrics:            metrics,
		keyProvider:        keyProvider,
		exchangeConfigured: exchangeReg.configured,
		logger:             logger,
	})

	secretPatterns, blockedPatterns := compilePatterns(cfg, logger)
	secretPatterns = append(secretPatterns, compileSecretValuePatterns(secrets, logger)...)
	entropyFilter := createEntropyFilter(cfg, logger)
	pseudonymTable, pseudonymSalt, pseudonymRestoreMap, pseudonymCloaker := buildPseudonymState(cfg)

	gw := buildGateway(gatewayBuildOptions{
		Config: cfg, Secrets: secrets,
		SecureClient: secureClient, ReasoningClient: reasoningClient, OllamaClient: ollamaClient,
		Providers: providers, SecretPatterns: secretPatterns, BlockedPatterns: blockedPatterns,
		EntropyFilter: entropyFilter, MergedCatalog: mergedCatalog, HealthRegistry: healthRegistry,
		Logger: logger, SecureMem: sm, ClientTokenRef: clientTokenRef, ProviderKeyTokens: providerKeyTokens,
		Metrics: metrics, PseudonymTable: pseudonymTable, PseudonymSalt: pseudonymSalt,
		PseudonymRestoreMap: pseudonymRestoreMap, PseudonymCloaker: pseudonymCloaker,
	})
	gw.exchangeReg = exchangeReg
	gw.exchangeClient = exchangeClient
	gw.exchangeClientOverride = exchangeClientOverride
	gw.ProviderClients = buildProviderClients(baseTransport, providers, global, cfg.Network, logger)

	gw.Metrics = metrics
	gw.Metrics.RateLimits = gw.RateLimiter.Snapshot
	gw.Metrics.Cooldowns = gw.AgentState.ActiveCooldowns
	gw.Metrics.CBStates = gw.AgentState.CBSnapshot
	gw.Metrics.SessionActive = gw.AgentState.SessionRouter.Active

	// Service-lifetime context: New() often receives a bounded startup
	// context (main passes a 60s budget), but quota polling must run for
	// the whole process lifetime. WithoutCancel detaches cancellation
	// while keeping context values; QuotaFetcher.Stop (via Close during
	// Shutdown) is the only thing that ends polling.
	if startQuota {
		gw.QuotaFetcher.Start(context.WithoutCancel(ctx), gw.BillingTracker, cfg.Providers, secrets, gw)
	}

	if gw.ResponseCache != nil {
		gw.Embedder = gw.ResponseCache.GetEmbedder()
	}

	gw.buildMCPToolIndex(ctx, logger)

	debugLogAgentModels(ctx, logger, cfg, mergedCatalog, providers)

	adapter.InitWithDeps(logger, gw.ThoughtSigCache, ExtractContentText)

	// 8c5722d1 item 5: fingerprint the EFFECTIVE policy (post
	// mergeBuiltInProviders, with resolved credentials) so a SIGHUP carrying
	// a policy-identical document can skip the rebuild. A hash of 0 (marshal
	// failure) disables the skip.
	gw.PolicyHash = config.EffectivePolicyHash(&cfg, secrets)

	return gw
}

// buildKeyProvider creates a callback for retrieving provider API keys.
// The callback first checks secure memory (ProviderKeyTokens), then falls back
// to Provider.APIKey from config. This fallback is intentional: if a provider key
// cannot be stored securely (e.g., SecureMem not available), the gateway continues
// with reduced security rather than failing entirely. Operators should ensure
// secure_memory_required=true in production to enforce secure storage.
// exchangedCredential is one exchanged provider key's runtime state (issue
// d2e00e40): the exchange spec, the short-lived token (rotation buffer —
// wiped on rotate, NEVER in SecureMem which seals read-only at boot), the
// expiry, and the pre-rotation refresh timer.
type exchangedCredential struct {
	cfg           config.ProviderKeyExchangeConfig
	sm            *security.SecureMem  // table-subject keys: subject lives in SecureMem
	subjectRef    security.SecureToken // SecureMem ref for table-subject keys
	subjectStatic []byte               // explicit-subject keys: the load-resolved env:/file: value
	current       []byte               // the short-lived exchanged token
	expiresAt     time.Time
	timer         *time.Timer
}

// subjectCredential resolves the subject credential for one exchange: the
// SecureMem-resident provider_keys entry for table-subject keys, or the
// load-resolved explicit reference for explicit-subject keys. It is read
// per exchange call and never copied into the registry.
func (ec *exchangedCredential) subjectCredential() ([]byte, bool) {
	if ec.sm != nil {
		tok, ok := ec.sm.GetToken(ec.subjectRef)
		if !ok || len(tok) == 0 {
			return nil, false
		}
		return tok, true
	}
	return ec.subjectStatic, true
}

// exchangeRegistry owns the exchanged-credential runtime (issue d2e00e40):
// one exchanger per exchanged provider key, ONE REGISTRY PER GATEWAY.
// Every gateway builds a fresh registry on its own context; reload hands
// ownership to the new gateway's instance — the old gateway keeps serving
// its own view until it drains, and its Close cancels only its own
// context. (A shared or carried registry was review round 1 BLOCKING B1:
// the old gateway's Close killed the new lifecycle, pre-swap reconcile
// leaked the subject, and no-op SIGHUPs blocked reload on STS I/O.)
type exchangeRegistry struct {
	mu             sync.Mutex
	entries        map[string]*exchangedCredential
	configuredKeys map[string]bool // names the fresh document declares exchanged
	// seedSettled marks configured keys whose initial seed terminated —
	// landed OR failed terminally (review round 2, MAJOR-1): the bounded
	// pre-discovery wait must not burn its cap on a permanently failing
	// seed.
	seedSettled map[string]bool
	ctx         context.Context
	cancel      context.CancelFunc
	client      *http.Client
	logger      *slog.Logger
	// metrics reports exchange operations/outcomes (review round 1 m5);
	// nil = no reporting. *infra.Metrics implements exchangeMetrics.
	metrics exchangeMetrics
}

// exchangeMetrics is the narrow metrics surface the exchange registry
// reports through (issue d2e00e40, review round 1 m5): *infra.Metrics
// implements it; tests record with a fake. The concrete method is
// nil-receiver-safe, so a typed-nil *infra.Metrics is fine.
type exchangeMetrics interface {
	RecordExchange(operation, outcome string)
}

func newExchangeRegistry(ctx context.Context, client *http.Client, logger *slog.Logger) *exchangeRegistry {
	if ctx == nil {
		ctx = context.Background()
	}
	regCtx, cancel := context.WithCancel(ctx)
	return &exchangeRegistry{
		entries:        make(map[string]*exchangedCredential),
		configuredKeys: make(map[string]bool),
		seedSettled:    make(map[string]bool),
		ctx:            regCtx,
		cancel:         cancel,
		client:         client,
		logger:         logger,
	}
}

// pendingSeeds reports how many configured exchange keys have neither a
// live entry nor a terminally settled seed (landed or permanently
// failed) — the outstanding work the pre-discovery seed wait covers
// (review round 2, MAJOR-1).
func (r *exchangeRegistry) pendingSeeds() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := 0
	for name := range r.configuredKeys {
		if _, settled := r.seedSettled[name]; settled {
			continue
		}
		if _, ok := r.entries[name]; !ok {
			pending++
		}
	}
	return pending
}

// waitForSeeds blocks, bounded by timeout, until every configured exchange
// key has settled its initial seed. Called by the gateway before
// synchronous discovery so exchanged providers are not silently
// undiscovered (review round 2, MAJOR-1). No-op on a nil registry.
func (r *exchangeRegistry) waitForSeeds(timeout time.Duration) {
	if r == nil {
		return
	}
	deadline := time.Now().Add(timeout)
	for r.pendingSeeds() > 0 {
		if time.Now().After(deadline) || r.ctx.Err() != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// configured reports whether the fresh document names providerName as an
// exchanged key. For a configured key the lookup paths must serve the
// exchanged token or REFUSE — the static-table subject is never a fallback.
func (r *exchangeRegistry) configured(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.configuredKeys[name]
}

// lookup returns a COPY of the current short-lived token for an exchanged
// key — callers get an immutable snapshot so a concurrent refresh's
// wipe-on-swap can never race a reader over the handed-out buffer.
func (r *exchangeRegistry) lookup(name string) ([]byte, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ec, ok := r.entries[name]
	if !ok {
		return nil, false
	}
	out := make([]byte, len(ec.current))
	copy(out, ec.current)
	return out, true
}

// exchangeTokenFor resolves the injected credential for an exchanged key
// (the single guarded seam, review round 1 n1): (token, true, true) when
// the key is exchange-configured and seeded; (nil, false, true) when
// configured-but-absent (seed in flight, dropped, refused — callers MUST
// refuse and never fall to the subject, GHSA-vjv9); (nil, false, false)
// when the key is not exchange-configured (the caller's own fallback
// chain applies). Nil-receiver safe.
func (r *exchangeRegistry) exchangeTokenFor(name string) ([]byte, bool, bool) {
	if !r.configured(name) {
		return nil, false, false
	}
	tok, ok := r.lookup(name)
	return tok, ok, true
}

// owned reports whether name still maps to ec — called with r.mu held. A
// refresh that raced a teardown (dropEntry or stopAll) must not mutate,
// delete, or re-arm against an entry that is no longer its own.
func (r *exchangeRegistry) owned(name string, ec *exchangedCredential) bool {
	return r.entries[name] == ec
}

// stopAll cancels the registry context and stops every refresh timer —
// called from the OWNING gateway's Close (every gateway owns a fresh
// registry; a reload hands ownership to the new gateway's instance, so
// stopping this one never touches the new lifecycle).
func (r *exchangeRegistry) stopAll() {
	if r == nil {
		return
	}
	r.mu.Lock()
	for _, ec := range r.entries {
		if ec.timer != nil {
			ec.timer.Stop()
		}
		// Wipe-on-destroy (review round 1, m2): the short-lived token and
		// an explicit subject must not survive teardown in heap memory.
		for i := range ec.current {
			ec.current[i] = 0
		}
		for i := range ec.subjectStatic {
			ec.subjectStatic[i] = 0
		}
	}
	r.mu.Unlock()
	r.cancel()
}

// register performs the initial exchange for one key and arms the
// pre-rotation refresh timer, marking the key exchange-configured (the
// shadowing guarantee holds BY CONSTRUCTION, review round 1 n1: an entry
// exists only for an exchange-configured key, so the single
// exchangeTokenFor seam is total). On failure the key is simply absent
// from the registry — the key provider lookup falls through to the
// fail-closed refusal (never an ambient fallback, GHSA-vjv9).
func (r *exchangeRegistry) register(name string, ec *exchangedCredential) error {
	subject, ok := ec.subjectCredential()
	if !ok || len(subject) == 0 {
		if r.metrics != nil {
			r.metrics.RecordExchange("initial_exchange", "exchange_failed")
		}
		return fmt.Errorf("no subject credential available for exchange")
	}
	tok, expiresIn, err := r.exchange(ec.cfg, subject)
	if err != nil {
		if r.metrics != nil {
			r.metrics.RecordExchange("initial_exchange", "exchange_failed")
		}
		return err
	}
	r.mu.Lock()
	if r.ctx.Err() != nil {
		// The registry stopped while this exchange was in flight (review
		// round 2, NIT-2): never insert a live token into a torn-down
		// registry.
		r.mu.Unlock()
		for i := range tok {
			tok[i] = 0
		}
		return fmt.Errorf("registry stopped before the seed landed")
	}
	r.configuredKeys[name] = true
	ec.current = tok
	ec.expiresAt = time.Now().Add(expiresIn)
	r.entries[name] = ec
	r.mu.Unlock()
	if r.metrics != nil {
		r.metrics.RecordExchange("initial_exchange", "success")
	}
	r.armRefresh(name, ec)
	return nil
}

// exchange performs one RFC-8693 token-exchange request and returns the
// access token with its lifetime. A non-2xx, non-JSON, tokenless, or
// expiryless response fails the exchange — the key stays absent (or the
// previous token stays served), never a failure sentinel.
func (r *exchangeRegistry) exchange(cfg config.ProviderKeyExchangeConfig, subject []byte) ([]byte, time.Duration, error) {
	if !strings.HasPrefix(cfg.TokenEndpoint, "https://") {
		return nil, 0, fmt.Errorf("token endpoint must be https")
	}
	grantType := cfg.GrantType
	if grantType == "" {
		grantType = "urn:ietf:params:oauth:grant-type:token-exchange"
	}
	form := url.Values{}
	form.Set("grant_type", grantType)
	form.Set("subject_token", string(subject))
	// subject_token_type asserts the presented subject's type (n3): the
	// configured RFC-8693 URN wins; unset keeps the access_token default.
	form.Set("subject_token_type", subjectTokenTypeFormValue(cfg.SubjectTokenType))
	if cfg.Scopes != "" {
		form.Set("scope", cfg.Scopes)
	}
	if cfg.Audience != "" {
		form.Set("audience", cfg.Audience)
	}
	if cfg.RequestedTokenType != "" {
		form.Set("requested_token_type", cfg.RequestedTokenType)
	}
	reqCtx, cancel := context.WithTimeout(r.ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, cfg.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, 0, fmt.Errorf("build exchange request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("token exchange request: %w", err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, 0, fmt.Errorf("token exchange response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, 0, classifyExchangeError(resp.StatusCode, body)
	}
	var payload struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, 0, fmt.Errorf("token endpoint response is not valid JSON: %w", err)
	}
	if payload.AccessToken == "" {
		return nil, 0, fmt.Errorf("token endpoint returned no access_token")
	}
	if payload.ExpiresIn <= 0 {
		return nil, 0, fmt.Errorf("token endpoint returned no positive expires_in")
	}
	// Overflow guard (review round 1, m1): see clampExpiresIn — a hostile
	// expires_in must not wrap time.Duration into a 1 Hz refresh loop.
	expiresIn := clampExpiresIn(payload.ExpiresIn)
	return []byte(payload.AccessToken), time.Duration(expiresIn) * time.Second, nil
}

// clampExpiresIn bounds a token-endpoint lifetime to MaxInt64/time.Second
// seconds (~292y): a hostile expires_in (~9.2e18) would wrap
// time.Duration into a negative value — expiresAt in the past,
// armRefresh's 1s floor, a 1 Hz re-exchange loop for process life
// (review round 1, m1; repo overflow-prevention guideline §7).
func clampExpiresIn(seconds int64) int64 {
	if seconds > int64(math.MaxInt64)/int64(time.Second) {
		return int64(math.MaxInt64) / int64(time.Second)
	}
	return seconds
}

// subjectTokenTypeFormValue resolves the RFC-8693 subject_token_type form
// value: the configured URN wins; unset keeps the access_token default
// (review round 1, n3).
func subjectTokenTypeFormValue(configured string) string {
	if configured != "" {
		return configured
	}
	return "urn:ietf:params:oauth:token-type:access_token"
}

// exchangeErrorKind classifies a token-exchange failure for the refresh
// policy: request-scoped faults are configuration/identity-level (the STS
// refused THIS client/subject/request) and must not be retried, while
// retryable faults may recover.
type exchangeErrorKind string

const (
	exchangeErrRequestScoped exchangeErrorKind = "request_scoped"
	exchangeErrRetryable     exchangeErrorKind = "retryable"
)

// exchangeError is a classified token-exchange failure (issue d2e00e40,
// RFC 6749 §5.2 / RFC 8693 §3.3). Exchange failures are identity/config
// level: they NEVER touch provider health, cooldown, or breaker state —
// the registry holds no references to any of them.
type exchangeError struct {
	Kind exchangeErrorKind
	Code string // the OAuth error code, or "" for transport/HTTP-level
	err  error
}

func (e *exchangeError) Error() string {
	return fmt.Sprintf("token exchange (%s, code=%q): %v", e.Kind, e.Code, e.err)
}

func (e *exchangeError) Unwrap() error { return e.err }

// requestScopedOAuthErrors are the RFC 6749 §5.2 / RFC 8693 §3.3 codes that
// identify a client/subject/request fault: retrying cannot recover.
var requestScopedOAuthErrors = map[string]bool{
	"invalid_request":       true,
	"invalid_target":        true,
	"invalid_client":        true,
	"unauthorized_client":   true,
	"access_denied":         true,
	"invalid_subject_token": true,
	"invalid_actor_token":   true,
	"invalid_resource":      true,
}

// classifyExchangeError maps a non-2xx token-endpoint response to its
// failure class: an OAuth error object with a request-scoped code (RFC 6749
// §5.2 / RFC 8693 §3.3) is request-scoped; every other non-2xx — including
// unrecognized codes, 5xx, and bodies without an error field — is
// retryable.
func classifyExchangeError(status int, body []byte) *exchangeError {
	var payload struct {
		Error string `json:"error"`
	}
	code := ""
	if err := json.Unmarshal(body, &payload); err == nil {
		code = payload.Error
	}
	kind := exchangeErrRetryable
	if requestScopedOAuthErrors[code] {
		kind = exchangeErrRequestScoped
	}
	return &exchangeError{Kind: kind, Code: code, err: fmt.Errorf("token endpoint returned %d", status)}
}

// armRefresh schedules the pre-rotation re-exchange at expires_in −
// pre_rotation (default 60s; floor 1s). The timer runs on the registry's
// own long-lived context: each gateway owns a FRESH registry (reload
// re-seeds and re-arms timers for the new generation), only its own
// stopAll cancels it (the #2723 trap).
func (r *exchangeRegistry) armRefresh(name string, ec *exchangedCredential) {
	pre := time.Duration(ec.cfg.PreRotationSeconds) * time.Second
	if pre == 0 {
		pre = 60 * time.Second
	}
	r.mu.Lock()
	if !r.owned(name, ec) {
		// Detached (replaced or torn down mid-flight): never re-arm.
		r.mu.Unlock()
		return
	}
	delay := refreshDelay(time.Until(ec.expiresAt), pre)
	ec.timer = time.AfterFunc(delay, func() { r.refresh(name, ec) })
	r.mu.Unlock()
}

// refreshDelay computes the next pre-rotation refresh delay for a token
// with the given remaining lifetime and pre-rotation window. The window is
// capped at half the observed lifetime so a token whose lifetime is
// shorter than the configured window cannot drive a 1 Hz re-exchange
// loop (review round 1, m3). A non-positive delay floors at 1s.
func refreshDelay(lifetime, pre time.Duration) time.Duration {
	if pre > lifetime/2 {
		pre = lifetime / 2
	}
	delay := lifetime - pre
	if delay <= 0 {
		delay = time.Second
	}
	return delay
}

// refresh re-exchanges one key before expiry: a failure logs and arms a
// 30s retry while the previously served token stays in place — a failed
// refresh never blanks the key mid-request. The replaced token buffer is
// wiped on swap.
func (r *exchangeRegistry) refresh(name string, ec *exchangedCredential) {
	if r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	if !r.owned(name, ec) {
		// Detached (dropped or torn down) before this refresh started:
		// never exchange for a credential that is no longer ours.
		r.mu.Unlock()
		return
	}
	subject, ok := ec.subjectCredential()
	if !ok || len(subject) == 0 {
		r.mu.Unlock()
		r.logger.Warn("exchanged token refresh has no subject credential; retrying", "key", name)
		if r.metrics != nil {
			r.metrics.RecordExchange("refresh", "retryable_failure")
		}
		r.retryRefresh(name, ec)
		return
	}
	// Snapshot the subject under the lock (review round 2, MINOR-3):
	// stopAll's wipe is serialized against this read, so a concurrent
	// Close can never race the subject bytes into the exchange form.
	subjectSnapshot := append([]byte(nil), subject...)
	r.mu.Unlock()
	tok, expiresIn, err := r.exchange(ec.cfg, subjectSnapshot)
	for i := range subjectSnapshot {
		subjectSnapshot[i] = 0
	}
	if err != nil {
		r.handleRefreshFailure(name, ec, err)
		return
	}
	r.mu.Lock()
	if !r.owned(name, ec) {
		// The entry was detached (dropped or torn down) while this
		// refresh was in flight: discard the fetched token — the live
		// entry manages its own lifecycle.
		r.mu.Unlock()
		for i := range tok {
			tok[i] = 0
		}
		return
	}
	old := ec.current
	ec.current = tok
	ec.expiresAt = time.Now().Add(expiresIn)
	r.mu.Unlock()
	for i := range old {
		old[i] = 0
	}
	if r.metrics != nil {
		r.metrics.RecordExchange("refresh", "success")
	}
	r.armRefresh(name, ec)
}

// dropEntry removes an entry with the detached-identity guard: a no-op when
// the entry was replaced mid-flight (the live entry is not ours to drop).
// The token and subject buffers are wiped. Called from the request-scoped
// refresh-failure path.
func (r *exchangeRegistry) dropEntry(name string, ec *exchangedCredential) {
	r.mu.Lock()
	if !r.owned(name, ec) {
		// Detached: the live entry (if any) is not ours to drop.
		r.mu.Unlock()
		return
	}
	if ec.timer != nil {
		ec.timer.Stop()
	}
	old := ec.current
	subject := ec.subjectStatic
	delete(r.entries, name)
	r.mu.Unlock()
	for i := range old {
		old[i] = 0
	}
	for i := range subject {
		subject[i] = 0
	}
}

// handleRefreshFailure applies the refresh failure policy (issue
// d2e00e40): request-scoped STS refusals drop the entry so dispatch
// refuses (identity-level fault — no retry, never provider
// health/cooldown/breaker state); retryable failures keep the last token
// served and arm the 30s backoff. Outcomes report to the metrics surface
// with the closed vocabulary (review round 1, m5).
func (r *exchangeRegistry) handleRefreshFailure(name string, ec *exchangedCredential, err error) {
	var xerr *exchangeError
	if errors.As(err, &xerr) && xerr.Kind == exchangeErrRequestScoped {
		// The STS refused THIS client/subject: retrying cannot recover.
		// Drop the entry so dispatch refuses (configured-but-absent).
		r.logger.Error("exchanged token refresh refused request-scoped; dropping the key so dispatch fails closed", "key", name, "code", xerr.Code, "err", err)
		if r.metrics != nil {
			r.metrics.RecordExchange("refresh", "request_scoped_drop")
		}
		r.dropEntry(name, ec)
		return
	}
	r.logger.Warn("exchanged token refresh failed; retrying", "key", name, "err", err)
	if r.metrics != nil {
		r.metrics.RecordExchange("refresh", "retryable_failure")
	}
	r.retryRefresh(name, ec)
}

// retryRefresh arms a bounded backoff re-attempt on the registry context.
func (r *exchangeRegistry) retryRefresh(name string, ec *exchangedCredential) {
	r.mu.Lock()
	if !r.owned(name, ec) {
		// Detached: never re-arm a dead credential.
		r.mu.Unlock()
		return
	}
	ec.timer = time.AfterFunc(30*time.Second, func() { r.refresh(name, ec) })
	r.mu.Unlock()
}

// buildExchangeRegistry constructs the exchanged-credential registry for
// ONE gateway (issue d2e00e40): entries are validated synchronously
// (credential source only — no I/O), then each initial exchange runs
// ASYNCHRONOUSLY on the registry's own context so boot and reload never
// block on STS round-trips (review round 1, M2/M4). A key stays
// configured-but-absent until its exchange lands; a failed source or
// exchange is logged and the key refuses dispatch (fail-closed, never an
// ambient fallback). One goroutine per key, terminated by stopAll (context
// cancellation aborts the in-flight exchange). Returns nil when nothing is
// configured.
func buildExchangeRegistry(ctx context.Context, client *http.Client, secrets *config.SecretsConfig, sm *security.SecureMem, providerKeyTokens map[string]security.SecureToken, logger *slog.Logger, metrics *infra.Metrics) *exchangeRegistry {
	if secrets == nil || len(secrets.ProviderKeyExchange) == 0 {
		return nil
	}
	reg := newExchangeRegistry(ctx, client, logger)
	reg.metrics = metrics
	for name, xc := range secrets.ProviderKeyExchange {
		reg.mu.Lock()
		reg.configuredKeys[name] = true
		reg.mu.Unlock()
		ec, err := exchangeCredentialFromConfig(xc, name, secrets, sm, providerKeyTokens)
		if err != nil {
			logger.Warn("exchanged credential unusable, dispatch refuses for this key (fail-closed)", "key", name, "err", err)
			if metrics != nil {
				metrics.RecordExchange("initial_exchange", "refused_source")
			}
			reg.mu.Lock()
			reg.seedSettled[name] = true
			reg.mu.Unlock()
			continue
		}
		go func(name string, ec *exchangedCredential) {
			if err := reg.register(name, ec); err != nil {
				reg.mu.Lock()
				reg.seedSettled[name] = true
				reg.mu.Unlock()
				reg.logger.Warn("initial token exchange failed, dispatch refuses for this key (fail-closed)", "key", name, "err", err)
			}
		}(name, ec)
	}
	return reg
}

// exchangeCredentialFromConfig resolves one exchange entry into a runtime
// credential: the explicit subject's load-resolved env:/file: value, or the
// table-subject key's SecureMem reference. Shared by first boot and reload
// reconcile so both paths apply identical fail-closed rules.
func exchangeCredentialFromConfig(xc config.ProviderKeyExchangeConfig, name string, secrets *config.SecretsConfig, sm *security.SecureMem, providerKeyTokens map[string]security.SecureToken) (*exchangedCredential, error) {
	ec := &exchangedCredential{cfg: xc}
	if xc.Subject != "" {
		resolved := secrets.ProviderKeyExchangeSubjects[name]
		if resolved == "" {
			return nil, fmt.Errorf("explicit subject reference not resolved at load")
		}
		ec.subjectStatic = []byte(resolved)
		return ec, nil
	}
	if ref, ok := providerKeyTokens[name]; ok && sm != nil {
		ec.sm, ec.subjectRef = sm, ref
		return ec, nil
	}
	return nil, fmt.Errorf("no provider_keys subject entry")
}

func buildKeyProvider(sm *security.SecureMem, providerKeyTokens map[string]security.SecureToken, providers map[string]*config.Provider, registry *exchangeRegistry) func(providerName string) ([]byte, bool) {
	return func(providerName string) ([]byte, bool) {
		if registry != nil {
			if tok, found, configured := registry.exchangeTokenFor(providerName); configured {
				// A configured exchanged key NEVER falls back to its
				// static-table subject: serve the exchanged token or
				// refuse (GHSA-vjv9 — the subject is never injected).
				return tok, found
			}
		}
		if sm != nil && providerKeyTokens != nil {
			if ref, ok := providerKeyTokens[providerName]; ok {
				return sm.GetToken(ref)
			}
		}
		if provider, ok := providers[providerName]; ok {
			if provider.APIKey != "" {
				return []byte(provider.APIKey), true
			}
		}
		return nil, false
	}
}

func mergeBuiltInProviders(cfg config.Config) config.Config {
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]config.ProviderConfig)
	}
	for name, builtIn := range config.BuiltInProviders() {
		if _, exists := cfg.Providers[name]; !exists {
			cfg.Providers[name] = builtIn
		}
	}
	// The provider-agnostic non_chat_models defaults are a semantic default,
	// not a file-loading detail: apply them here too so a Config built in code
	// (not passed through config.ApplyDefaults) still classifies decision-only
	// models as non-chat (NENYA-180). Idempotent.
	config.ApplyNonChatDefaults(&cfg)
	return cfg
}

// createHTTPClients returns the shared secure upstream client, the Ollama
// client, and the base upstream transport (used to derive per-provider
// transports in buildProviderClients). The base and Ollama transports carry
// the fleet-wide network policy (NENYA-137): explicit TLS floor, the global
// CA bundle, and the egress proxy (explicit or environment). An invalid
// policy is a startup-contract violation caught by config validation before
// this runs — New logs and degrades to system defaults + proxy environment
// rather than aborting a direct-built construction.
func createHTTPClients(cfg config.Config, global networkPolicy, logger *slog.Logger) (*http.Client, *http.Client, *http.Transport) {
	transport := newUpstreamTransport(config.DefaultResponseHeaderTimeoutSeconds * time.Second)
	global.apply(transport)

	secureClient := &http.Client{
		Transport: transport,
		// No client-level Timeout. ResponseHeaderTimeout bounds header reading,
		// and stream idle timeout (stall reader) bounds streaming stalls.
		// Non-streaming dispatches use per-request ctx deadlines.
	}

	ollamaResponseHeaderTimeout := 30 * time.Second
	var ollamaProviderConfig *config.ProviderConfig
	if ollamaCfg, ok := cfg.Providers["ollama"]; ok {
		ollamaProviderConfig = &ollamaCfg
		if ollamaCfg.TimeoutSeconds > 0 {
			ollamaResponseHeaderTimeout = time.Duration(ollamaCfg.TimeoutSeconds) * time.Second
		}
	}

	ollamaTransport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: ollamaResponseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          10,
		MaxIdleConnsPerHost:   2,
	}
	// Ollama is typically loopback: the fleet-wide proxy is NOT inherited
	// (it would route local engines through the corporate egress). Explicit
	// providers.ollama.ca_bundle/proxy_url overrides still apply, and the
	// TLS floor always does. The ollama CA bundle is loaded here (the
	// fleet-level pool was loaded for the global policy).
	ollamaPolicy := networkPolicy{}
	if ollamaProviderConfig != nil {
		ollamaPolicy = networkPolicy{caBundlePath: ollamaProviderConfig.CABundle, proxyURL: ollamaProviderConfig.ProxyURL}
		if ollamaPolicy.caBundlePath == "" {
			// Fleet-wide CA inheritance is loopback-safe (extra root trust);
			// only the proxy is explicit-only for ollama.
			ollamaPolicy.caBundlePath = global.caBundlePath
			ollamaPolicy.pool = global.pool
		}
	}
	ollamaPolicy = ollamaPolicy.loadPool(logger)
	ollamaPolicy.apply(ollamaTransport)
	ollamaClient := &http.Client{
		Transport: ollamaTransport,
	}

	return secureClient, ollamaClient, transport
}

// newUpstreamTransport builds the shared upstream HTTP transport with the
// given response-header timeout (time-to-first-byte bound).
func newUpstreamTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   config.DefaultMaxIdleConnsPerHost,
	}
}

// EvictIdleConnections drops the named provider's pooled idle connections
// and the fleet-wide reasoning-class pool (ReasoningClient serves every
// provider without a dedicated client, so an exhausted provider's
// reasoning-class idle connections must evict with the rest). Called on
// quota exhaustion (429-class failures): an exhausted account's pooled
// connections are dead weight and providers frequently RST them at their
// keep-alive horizons anyway (NENYA-47). Safe to call on the shared base
// client — idle connections are cheap to re-establish. CloseIdleConnections
// is invoked without the gateway lock held (the caller must not hold locks
// that the transport's connection cleanup could interact with).
func (g *NenyaGateway) EvictIdleConnections(providerName string) {
	if client := g.ClientFor(providerName); client != nil {
		client.CloseIdleConnections()
	}
	// The reasoning-class client shares the fleet transport's pool
	// semantics but is a distinct instance — an exhausted provider's
	// reasoning-class idle connections must evict with the rest.
	if g.ReasoningClient != nil {
		g.ReasoningClient.CloseIdleConnections()
	}
}

// ClientFor returns the HTTP client for dispatching requests to the named
// provider: a dedicated per-provider client (built when the provider's
// effective response-header timeout, idle-connection timeout, network
// policy, or http_version protocol pin (NENYA-493) differs from the fleet
// defaults, or it declares explicit ca_bundle/proxy_url) takes precedence;
// ollama-format providers without a dedicated client fall back to the
// shared OllamaClient; everything else shares the fleet client. Never nil.
func (g *NenyaGateway) ClientFor(providerName string) *http.Client {
	// Dedicated per-provider clients (timeout or network-policy overrides,
	// NENYA-137) take precedence — including for ollama-format providers,
	// whose dedicated client carries their explicit-only CA/proxy policy.
	if client, ok := g.ProviderClients[providerName]; ok {
		return client
	}
	if provider, ok := g.Providers[providerName]; ok && isOllamaProvider(providerName, provider) {
		return g.OllamaClient
	}
	return g.Client
}

// ClientForTarget resolves the HTTP client for dispatching to an upstream
// target, applying the reasoning-class header-wait headroom (Gateway
// Hardening II): when the target's model carries a reasoning capability
// signal (dynamic catalog metadata, then the static registry's thinking
// config with NENYA-146 case-folding, then InferCapabilities' model-ID
// rules) and the provider has no dedicated
// client, the dispatch rides ReasoningClient, whose ResponseHeaderTimeout
// defaults to 600s (governance.reasoning_header_wait_seconds) instead of the
// fleet's 30s. Reasoning models legitimately sit silent for minutes before
// the first byte; the fleet wait cannot govern them. Post-header behavior is
// unchanged: streaming contexts stay unbounded (the stall reader governs)
// and non-streaming contexts keep their provider/governance deadline.
// Dedicated per-provider clients always win — an explicit operator value is
// never silently overridden by a model-class default. Dedicated clients
// arise from ANY explicit transport override (response_header_timeout_seconds,
// timeout_seconds, idle_conn_timeout_seconds, ca_bundle, proxy_url,
// http_version — see buildProviderClients), so such providers keep their
// operator value even for reasoning models. Ollama-format providers dispatch via the ollama
// transport and are likewise outside the knob — use
// providers.<name>.timeout_seconds there.
func (g *NenyaGateway) ClientForTarget(target routing.UpstreamTarget) *http.Client {
	client := g.ClientFor(target.Provider)
	if client != g.Client {
		return client
	}
	if g.ReasoningClient != nil && g.reasoningCapable(target.Model) {
		return g.ReasoningClient
	}
	return g.Client
}

// ClientForModel is the (provider, model) convenience form of ClientForTarget
// for dispatch sites that carry no UpstreamTarget (responses dispatch, the
// chat round-trip, and — NENYA-410 — the engine chain: pipeline.ClientResolver
// takes (provider, model), so bouncer/judgment/summarization engine calls
// select the reasoning-class headroom exactly like the chat/responses
// dispatches).
func (g *NenyaGateway) ClientForModel(providerName, model string) *http.Client {
	return g.ClientForTarget(routing.UpstreamTarget{Provider: providerName, Model: model})
}

// reasoningCapable reports whether the model carries a reasoning capability
// signal, mirroring the routing resolvers' cascade: the dynamic discovery
// catalog's metadata first; the static registry's thinking config second
// (case-folded key unless the ID is opaque — NENYA-146); InferCapabilities'
// model-ID rules last (a registry hit without thinking does not end the
// cascade — an ID-rule reasoning model still qualifies).
func (g *NenyaGateway) reasoningCapable(model string) bool {
	if g.ModelCatalog != nil {
		if dm, ok := g.ModelCatalog.Lookup(model); ok && dm.Metadata != nil {
			return dm.Metadata.SupportsReasoning
		}
	}
	registryKey := model
	if !util.OpaqueModelID(model) {
		registryKey = strings.ToLower(model)
	}
	if entry, ok := config.ModelRegistry[registryKey]; ok && entry.Thinking.HasThinking() {
		return true
	}
	if meta := discovery.InferCapabilities(model); meta != nil {
		return meta.SupportsReasoning
	}
	return false
}

// discoveryDeps groups the collaborators performModelDiscovery needs for
// its outbound fetches (NENYA-137): the fleet-policy client and the
// ollama-specific client (explicit-only policy, loopback-safe) so every
// discovery fetch traverses the same network path as runtime dispatches.
type discoveryDeps struct {
	discoveryClient *http.Client
	ollamaClient    *http.Client
	metrics         *infra.Metrics
	keyProvider     func(string) ([]byte, bool)
	// exchangeConfigured reports whether a provider's credential is
	// exchange-managed (issue d2e00e40); the fetcher's injectAuth uses it
	// to forbid the static-key subject fallback (GHSA-vjv9). Nil-safe.
	exchangeConfigured func(string) bool
	logger             *slog.Logger
}

// recordNonChatDrops logs a discovery drop report and turns it into the
// nenya_non_chat_models_dropped_total counter (NENYA-180). The metric method is
// nil-safe, so a metrics-less gateway is fine.
func recordNonChatDrops(logger *slog.Logger, metrics *infra.Metrics, drops discovery.NonChatDrops) {
	for provider, models := range drops {
		if logger != nil {
			logger.Debug("non_chat_models excluded models from the chat catalog", "provider", provider, "models", models)
		}
		metrics.RecordNonChatModelsDropped(provider, len(models))
	}
}

func performModelDiscovery(ctx context.Context, cfg *config.Config, providers map[string]*config.Provider, deps discoveryDeps) (*discovery.ModelCatalog, *discovery.HealthRegistry) {
	var mergedCatalog *discovery.ModelCatalog
	var healthRegistry *discovery.HealthRegistry

	if cfg.Discovery.Enabled == nil || !*cfg.Discovery.Enabled {
		base := discovery.NewModelCatalog()
		recordNonChatDrops(deps.logger, deps.metrics, discovery.ApplyProviderNonChatToCatalog(base, cfg.Providers))
		var drops discovery.NonChatDrops
		mergedCatalog, drops = discovery.MergeCatalogWithDrops(base, cfg)
		recordNonChatDrops(deps.logger, deps.metrics, drops)
		return mergedCatalog, nil
	}

	fetcher := discovery.NewDiscoveryFetcher(cfg.Governance.EffectiveMaxRetryAttempts(), deps.discoveryClient).
		WithMetrics(deps.metrics).
		WithKeyProvider(deps.keyProvider).
		WithExchangeConfigured(deps.exchangeConfigured).
		WithOllamaClient(deps.ollamaClient)
	catalog := fetcher.FetchAll(ctx, providers, deps.logger)
	// Belt and braces: the fetch filter above already dropped the classified
	// models, and the merge below would drop the same entries, but this
	// pre-filter keeps a catalog assembled by another component (the
	// pricing/describe personalities) consistent and gives the diagnostic a
	// place to count what it removes (NENYA-180).
	recordNonChatDrops(deps.logger, deps.metrics, discovery.ApplyProviderNonChatToCatalog(catalog, cfg.Providers))
	var drops discovery.NonChatDrops
	mergedCatalog, drops = discovery.MergeCatalogWithDrops(catalog, cfg)
	recordNonChatDrops(deps.logger, deps.metrics, drops)

	if _, hasOR := providers["openrouter"]; hasOR {
		fetchOpenRouterPricing(ctx, providers, mergedCatalog, deps.logger, deps.discoveryClient)
	}

	deps.logger.Info("model discovery completed", "total_models", len(mergedCatalog.AllModels()), "fetched_at", catalog.FetchedAt().Format(time.RFC3339))

	warnModelsMissingMaxContext(deps.logger, providers, mergedCatalog)

	healthRegistry = discovery.ValidateAllProviders(providers, mergedCatalog, deps.logger)

	generateAutoAgents(cfg, mergedCatalog, providers, deps.logger)

	return mergedCatalog, healthRegistry
}

func fetchOpenRouterPricing(ctx context.Context, providers map[string]*config.Provider, catalog *discovery.ModelCatalog, logger *slog.Logger, discoveryClient *http.Client) {
	pfCtx, pfCancel := context.WithTimeout(ctx, 20*time.Second)
	defer pfCancel()

	pf := discovery.NewPricingFetcher(logger, discoveryClient)
	if orPricing, err := pf.FetchOpenRouterPricing(pfCtx); err != nil {
		logger.Warn("failed to fetch openrouter pricing, skipping", "err", err)
	} else {
		logger.Info("fetched openrouter pricing", "models_with_pricing", len(orPricing))
		catalog.AttachPricing(orPricing)
	}
}

func generateAutoAgents(cfg *config.Config, catalog *discovery.ModelCatalog, providers map[string]*config.Provider, logger *slog.Logger) {
	enabled := cfg.Discovery.Enabled != nil && *cfg.Discovery.Enabled
	hasAutoAgents := cfg.Discovery.AutoAgents != nil && *cfg.Discovery.AutoAgents
	logger.Debug("auto-agents check", "discovery_enabled", enabled, "auto_agents", hasAutoAgents)
	if !hasAutoAgents {
		return
	}
	agents := discovery.GenerateAutoAgents(catalog, providers, cfg.Discovery.AutoAgentsConfig, logger)
	for name, agent := range agents {
		if _, exists := cfg.Agents[name]; !exists {
			cfg.Agents[name] = agent
		}
	}
}

// compilePatterns compiles security filter and blocked execution regexps.
// Pattern order matters: patterns are applied in config order, and the first
// matching pattern wins for redaction label assignment. Place more specific
// patterns before more general ones to ensure correct label attribution.
// compileSecretValuePatterns compiles the secrets.secret_values literal
// list (NENYA-350) into exact-match patterns: regexp.QuoteMeta makes
// every metacharacter inert, so the value matches VERBATIM and nothing
// else. Values below the validation minimum are skipped with a warning
// naming the index (validation rejects them at load; the skip keeps
// direct-construction callers safe). Values are never logged.
func compileSecretValuePatterns(secrets *config.SecretsConfig, logger *slog.Logger) []*regexp.Regexp {
	if secrets == nil || len(secrets.SecretValues) == 0 {
		return nil
	}
	patterns := make([]*regexp.Regexp, 0, len(secrets.SecretValues))
	for i, value := range secrets.SecretValues {
		if len(value) < config.MinSecretValueLength {
			logger.Warn("skipping short secret_values entry", "index", i)
			continue
		}
		patterns = append(patterns, regexp.MustCompile(regexp.QuoteMeta(value)))
	}
	logger.Info("compiled literal secret-value patterns", "count", len(patterns))
	return patterns
}

func compilePatterns(cfg config.Config, logger *slog.Logger) ([]*regexp.Regexp, []*regexp.Regexp) {
	var secretPatterns []*regexp.Regexp
	if cfg.Bouncer.Enabled != nil && *cfg.Bouncer.Enabled && len(cfg.Bouncer.RedactPatterns) > 0 {
		for _, pattern := range cfg.Bouncer.RedactPatterns {
			re, err := regexp.Compile(pattern)
			if err != nil {
				logger.Warn("failed to compile secret pattern, skipping", "pattern", pattern, "err", err)
				continue
			}
			secretPatterns = append(secretPatterns, re)
		}
		logger.Info("compiled secret patterns for Tier-0 filtering", "count", len(secretPatterns))
	}

	var blockedPatterns []*regexp.Regexp
	for _, pattern := range cfg.Governance.BlockedExecutionPatterns {
		re, err := regexp.Compile(pattern)
		if err != nil {
			logger.Warn("failed to compile blocked execution pattern, skipping", "pattern", pattern, "err", err)
			continue
		}
		blockedPatterns = append(blockedPatterns, re)
	}
	if len(blockedPatterns) > 0 {
		logger.Info("compiled blocked execution patterns for stream kill switch", "count", len(blockedPatterns))
	}

	return secretPatterns, blockedPatterns
}

func createEntropyFilter(cfg config.Config, logger *slog.Logger) *pipeline.EntropyFilter {
	if !cfg.Bouncer.EntropyEnabled {
		return nil
	}
	entropyFilter := pipeline.NewEntropyFilter(
		cfg.Bouncer.EntropyThreshold,
		cfg.Bouncer.EntropyMinToken,
	)
	logger.Info("entropy filter enabled", "threshold", cfg.Bouncer.EntropyThreshold, "min_token", cfg.Bouncer.EntropyMinToken)
	return entropyFilter
}

// buildPseudonymState derives the reversible-pseudonymization state from
// the config (NENYA-357): nil/empty when disabled (the default), else the
// declared-term table, the salt, and the DERIVED restore map (the C020
// mapping-store answer — the mapping is a pure function of the salt and
// the table, never persisted anywhere). The C050 code cloak (NENYA-360)
// keys on the same salt; declared terms are optional when only code
// cloaking is wanted.
func buildPseudonymState(cfg config.Config) (*pseudonym.Table, []byte, map[string]string, *pipeline.StemCloaker) {
	p := cfg.Governance.Pseudonym
	if !cfg.Governance.EffectivePseudonymEnabled() || p == nil {
		return nil, nil, nil, nil
	}
	terms := make([]pseudonym.Term, 0, len(p.Terms))
	for _, t := range p.Terms {
		terms = append(terms, pseudonym.Term{Value: t.Value, Kind: pseudonym.Kind(t.Kind)})
	}
	// C040: the identity layer derives structural alias terms (separator
	// forms, domain SLDs, name tokens) resolving to their parent's
	// canonical value — always on for the production wiring.
	terms = pseudonym.ExpandIdentities(terms)
	table := pseudonym.NewTable(terms)
	salt := []byte(p.Salt)
	restore := pseudonym.DeriveMapping(table, salt).Entries()
	var cloaker *pipeline.StemCloaker
	if cfg.Governance.EffectiveCodeEnabled() {
		cloaker = pipeline.NewStemCloaker(pipeline.StemCloakConfig{
			Salt:      salt,
			StopList:  p.Code.StopList,
			MaxStems:  p.Code.MaxStems,
			Languages: p.Code.Languages,
		})
	}
	return table, salt, restore, cloaker
}

// gatewayBuildOptions groups the dependencies buildGateway consumes
// (§11: functions with more than five parameters take an options
// struct). Fields mirror the previous parameter list in order.
type gatewayBuildOptions struct {
	Config              config.Config
	Secrets             *config.SecretsConfig
	SecureClient        *http.Client
	ReasoningClient     *http.Client
	OllamaClient        *http.Client
	Providers           map[string]*config.Provider
	SecretPatterns      []*regexp.Regexp
	BlockedPatterns     []*regexp.Regexp
	EntropyFilter       *pipeline.EntropyFilter
	MergedCatalog       *discovery.ModelCatalog
	HealthRegistry      *discovery.HealthRegistry
	Logger              *slog.Logger
	SecureMem           *security.SecureMem
	ClientTokenRef      security.SecureToken
	ProviderKeyTokens   map[string]security.SecureToken
	Metrics             *infra.Metrics
	PseudonymTable      *pseudonym.Table
	PseudonymSalt       []byte
	PseudonymRestoreMap map[string]string
	PseudonymCloaker    *pipeline.StemCloaker
}

func buildGateway(o gatewayBuildOptions) *NenyaGateway {
	var rpm, tpm int
	if o.Config.Governance.RatelimitMaxRPM != nil {
		rpm = *o.Config.Governance.RatelimitMaxRPM
	}
	if o.Config.Governance.RatelimitMaxTPM != nil {
		tpm = *o.Config.Governance.RatelimitMaxTPM
	}

	// NENYA-183: build the MCP clients and record the servers that cannot be
	// used for a credential reason (a missing declared required header, or a
	// {secret:...} header reference that does not resolve — NENYA-372), so a
	// request selecting one fails closed instead of silently dropping the
	// server's tools.
	mcpClients, unavailableReasons := buildMCPClients(o.Config, o.Secrets, o.Logger)
	mcpUnavailable := make(map[string]mcpUnavailableEntry, len(unavailableReasons))
	for name, reason := range unavailableReasons {
		// A build-time refusal is an operator misconfiguration: it lasts
		// until the next reload rather than being re-probed.
		mcpUnavailable[name] = mcpUnavailableEntry{reason: reason, markedAt: time.Now(), permanent: true}
	}

	gw := &NenyaGateway{
		Config:              o.Config,
		Client:              o.SecureClient,
		ReasoningClient:     o.ReasoningClient,
		OllamaClient:        o.OllamaClient,
		Secrets:             o.Secrets,
		Providers:           o.Providers,
		RateLimiter:         infra.NewRateLimiter(rpm, tpm),
		ConcurrencyLimiter:  infra.NewConcurrencyLimiter(),
		KeyUsage:            auth.NewKeyUsageTracker(nil),
		SecretPatterns:      o.SecretPatterns,
		BlockedPatterns:     o.BlockedPatterns,
		EntropyFilter:       o.EntropyFilter,
		PseudonymTable:      o.PseudonymTable,
		PseudonymSalt:       o.PseudonymSalt,
		PseudonymRestoreMap: o.PseudonymRestoreMap,
		StemCloaker:         o.PseudonymCloaker,
		Stats:               infra.NewUsageTracker(),
		Metrics:             nil,
		Logger:              o.Logger,
		AgentState:          nil,
		ThoughtSigCache:     infra.NewThoughtSignatureCache(1000, 30*time.Minute),
		WindowSummaries:     pipeline.NewSummaryCache(windowSummaryCacheSize(o.Config)),
		WindowHeads:         pipeline.NewWindowHeadCache(windowSummaryCacheSize(o.Config)),
		TfidfSelections:     pipeline.NewTfidfSelectionCache(pipeline.DefaultTfidfSelectionCacheSize),
		ResponseCache:       newResponseCache(o.Config, o.Logger, o.Metrics, o.OllamaClient),
		Embedder:            nil,
		MCPClients:          mcpClients,
		MCPToolIndex:        mcp.NewToolRegistry(),
		ToolSelectionMemo:   infra.NewToolSelectionMemo(nil),
		mcpUnavailable:      mcpUnavailable,
		ModelCatalog:        o.MergedCatalog,
		HealthRegistry:      o.HealthRegistry,
		LatencyTracker:      infra.NewLatencyTracker(),
		CacheState:          infra.NewCacheStateTracker(),
		CostTracker:         infra.NewCostTracker(),
		Calibration:         newCalibrationTracker(&o.Config),
		BillingTracker:      billing.NewBillingTracker(o.Logger, o.Metrics),
		QuotaFetcher:        billing.NewQuotaFetcher(o.Logger, o.SecureClient),
		SecureMem:           o.SecureMem,
		ClientTokenRef:      o.ClientTokenRef,
		ProviderKeyTokens:   o.ProviderKeyTokens,
	}
	gw.AgentState = routing.NewAgentStateWithConfig(o.Logger, o.Metrics, &o.Config.Governance, o.Config.Agents)
	gw.SessionRouter = gw.AgentState.SessionRouter
	gw.AccountManager = auth.NewAccountManager(nil)
	for name, pcfg := range o.Config.Providers {
		accounts := auth.ToProviderAccounts(&pcfg)
		if len(accounts) > 0 {
			pool := auth.NewAccountPool(name, accounts)
			gw.AccountManager.RegisterPool(name, pool)
		}
		if p, ok := o.Providers[name]; ok {
			// Per-dimension resolution: an explicit provider value wins
			// (0 disables the dimension for this provider); nil inherits
			// the governance global (rpm/tpm resolved above).
			providerRPM := rpm
			providerTPM := tpm
			if pcfg.RatelimitMaxRPM != nil {
				providerRPM = max(0, *pcfg.RatelimitMaxRPM)
			}
			if pcfg.RatelimitMaxTPM != nil {
				providerTPM = max(0, *pcfg.RatelimitMaxTPM)
			}
			gw.RateLimiter.SetProviderLimits(name, infra.ProviderRateLimits{
				MaxRPM: providerRPM,
				MaxTPM: providerTPM,
			})
			o.Logger.Debug("applied per-provider rate limits",
				"provider", name,
				"host", infra.ExtractHost(p.BaseURL),
				"rpm", providerRPM,
				"tpm", providerTPM)
		}
	}

	// AUD-44 (NENYA-230): sweep expired model locks (and their backoff
	// levels) for the gateway's lifetime. Without it, every (account, model)
	// pair that ever received a model-scoped lock stayed in memory forever.
	// The sweeper dies with the gateway: Close stops it, and the reload
	// drain path calls Close on the replaced gateway.
	gw.lockSweeper = auth.NewLockSweeper(gw.AccountManager, auth.DefaultLockSweepInterval)
	return gw
}

// EffectiveConcurrencyLimit resolves the in-flight request cap for a
// provider+model pair: per-model override first, then the provider-wide
// cap, then the governance global. An explicit model override of 0 means
// unlimited for that model. A return value of 0 means unlimited.
func (g *NenyaGateway) EffectiveConcurrencyLimit(providerName, model string) int {
	if pr, ok := g.Providers[providerName]; ok && pr != nil {
		if _, hasOverride := pr.ModelConcurrency[model]; hasOverride {
			return pr.ConcurrencyLimit(model)
		}
		if pr.MaxConcurrentRequests > 0 {
			return pr.MaxConcurrentRequests
		}
	}
	if g.Config.Governance.MaxConcurrentRequests > 0 {
		return g.Config.Governance.MaxConcurrentRequests
	}
	return 0
}

func initSecureMem(secrets *config.SecretsConfig, logger *slog.Logger, secureMemoryRequired *bool, metrics *infra.Metrics) (*security.SecureMem, security.SecureToken) {
	if secrets == nil || secrets.ClientToken == "" {
		return nil, security.SecureToken{}
	}
	numKeys := 1 + len(secrets.ApiKeys)
	numProviderKeys := len(secrets.ProviderKeys)
	sm, err := security.NewSecureMem(security.TokenSizeHint(numKeys, numProviderKeys))
	if err != nil {
		if metrics != nil {
			metrics.RecordSecureMemInitFailure()
		}
		if secureMemoryRequired != nil && *secureMemoryRequired {
			logger.Error("secure memory unavailable but secure_memory_required is set",
				"err", err,
				"hint", "see docs/SECURITY.md for platform-specific mlock configuration")
			return nil, security.SecureToken{}
		}
		logger.Warn("secure memory unavailable, falling back to heap storage", "err", err)
		return nil, security.SecureToken{}
	}
	ref, err := sm.StoreToken(secrets.ClientToken)
	if err != nil {
		logger.Warn("failed to store client token in secure memory", "err", err)
		sm.Destroy()
		return nil, security.SecureToken{}
	}
	return sm, ref
}

func sealSecureMem(sm *security.SecureMem, logger *slog.Logger, metrics *infra.Metrics) {
	if sm == nil {
		return
	}
	if err := sm.Seal(); err != nil {
		if metrics != nil {
			metrics.RecordSecureMemSealFailure()
		}
		logger.Warn("failed to seal secure memory", "err", err)
		return
	}
	logger.Debug("secure memory sealed (read-only)")
}

func initProviderKeyTokens(sm *security.SecureMem, secrets *config.SecretsConfig, logger *slog.Logger, metrics *infra.Metrics) map[string]security.SecureToken {
	if sm == nil || secrets == nil || len(secrets.ProviderKeys) == 0 {
		return nil
	}
	tokens := make(map[string]security.SecureToken, len(secrets.ProviderKeys))
	skipped := 0
	for name, key := range secrets.ProviderKeys {
		if key == "" {
			continue
		}
		ref, err := sm.StoreToken(key)
		if err != nil {
			logger.Warn("failed to store provider key in secure memory (provider skipped)", "provider", name, "err", err)
			skipped++
			continue
		}
		tokens[name] = ref
	}
	if len(tokens) > 0 {
		logger.Info("provider API keys stored in secure memory", "count", len(tokens))
	}
	if skipped > 0 {
		logger.Warn("some provider keys were not stored in secure memory", "skipped", skipped)
	}
	return tokens
}

func debugLogAgentModels(ctx context.Context, logger *slog.Logger, cfg config.Config, mergedCatalog *discovery.ModelCatalog, providers map[string]*config.Provider) {
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	for name, agent := range cfg.Agents {
		modelEntries := make([]string, 0, len(agent.Models))
		for _, m := range agent.Models {
			entries := resolveModelEntry(m, mergedCatalog, providers)
			modelEntries = append(modelEntries, entries...)
		}
		mcpSrv := []string{}
		if agent.MCP != nil {
			mcpSrv = agent.MCP.Servers
		}
		logger.Debug("agent model chain",
			"name", name,
			"strategy", agent.Strategy,
			"models", modelEntries,
			"system_prompt", agent.SystemPromptFile,
			"mcp_servers", mcpSrv,
		)
	}
}

func resolveModelEntry(m config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider) []string {
	if m.Provider != "" && m.Model != "" {
		return []string{fmt.Sprintf("%s/%s", m.Provider, m.Model)}
	}
	if m.ProviderRgx != "" || m.ModelRgx != "" {
		return resolveRegexModelEntry(m, catalog, providers)
	}
	if m.Model != "" {
		return resolveStringModelEntry(m, catalog, providers)
	}
	return []string{}
}

func resolveRegexModelEntry(m config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider) []string {
	modelEntries := make([]string, 0)
	if catalog != nil {
		for _, dm := range catalog.AllModels() {
			if !m.MatchesCatalog(dm.Provider, dm.ID) {
				continue
			}
			if !util.ProviderCanServe(providers[dm.Provider]) {
				continue
			}
			modelEntries = append(modelEntries, fmt.Sprintf("%s/%s", dm.Provider, dm.ID))
		}
		if len(modelEntries) > 0 {
			return modelEntries
		}
	}
	registryModels := util.FindRegistryModels(m, providers)
	for _, rm := range registryModels {
		modelEntries = append(modelEntries, fmt.Sprintf("%s/%s", rm.Provider, rm.Model))
	}
	if len(modelEntries) > 0 {
		return modelEntries
	}
	return []string{fmt.Sprintf("rx:%s (unresolved)", m.ModelRgx)}
}

func resolveStringModelEntry(m config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider) []string {
	if catalog != nil {
		if entries := lookupStringModelInCatalog(m, catalog, providers); entries != nil {
			return entries
		}
	}
	if entry, ok := config.ModelRegistry[m.Model]; ok && util.ProviderCanServe(providers[entry.Provider]) {
		return []string{fmt.Sprintf("%s/%s", entry.Provider, m.Model)}
	}
	return []string{m.Model + " (unresolved)"}
}

func lookupStringModelInCatalog(m config.AgentModel, catalog *discovery.ModelCatalog, providers map[string]*config.Provider) []string {
	entries := catalog.LookupAll(m.Model)
	if len(entries) == 0 {
		return nil
	}
	modelEntries := make([]string, 0, len(entries))
	for _, e := range entries {
		if util.ProviderCanServe(providers[e.Provider]) {
			modelEntries = append(modelEntries, fmt.Sprintf("%s/%s", e.Provider, m.Model))
		}
	}
	if len(modelEntries) == 0 {
		return nil
	}
	return modelEntries
}

// CountTokens estimates the number of tokens in the given text using the
// cl100k_base BPE encoding. If the embedded vocabulary cannot be loaded the
// class-weighted fallback (tiktoken.EstimateByClass) answers instead and the
// failure is logged: a zero estimate would silently unbound every budget
// derived from it (NENYA-157).
func (g *NenyaGateway) CountTokens(text string) int {
	n, err := tiktoken.CountTokens(text)
	if err != nil {
		// One warning per gateway: a broken vocabulary would otherwise log
		// once per counted declaration, per request.
		g.tokenFallbackWarn.Do(func() {
			g.Logger.Warn("tokenization failed, using the class-weighted fallback", "err", err)
		})
		return tiktoken.EstimateByClass(text)
	}
	return n
}

// applyCalibrationRatio applies the model's learned cl100k drift ratio
// (NENYA-135) to a composed estimate — the shared guard block of
// CalibratedCountTokens and CalibratedRequestTokens. A non-finite or unit
// ratio passes the raw estimate through (programmatically-built configs
// bypassing validation must not poison the conversion, §7); math.Round
// (half away from zero) keeps the calibrated estimate from silently
// shrinking on fractional ratios; a non-positive result falls back to raw.
func (g *NenyaGateway) applyCalibrationRatio(n int, model string) int {
	if n == 0 {
		return 0
	}
	ratio := g.Calibration.Ratio(model)
	if ratio == 1.0 || math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return n
	}
	calibrated := int(math.Round(float64(n) * ratio))
	if calibrated <= 0 {
		return n
	}
	return calibrated
}

// CalibratedCountTokens estimates tokens like CountTokens, then applies the
// model's learned cl100k drift ratio (NENYA-135): actual prompt tokens
// observed from the upstream usage payload divided by dispatched cl100k
// estimates, clamped and gated on a warm-up observation floor. Use this at
// budget-critical sites that know the target model (context-window
// trimming, per-target input budgets); raw CountTokens stays for
// model-agnostic call sites. Unobserved models calibrate to exactly 1.0.
func (g *NenyaGateway) CalibratedCountTokens(text string, model string) int {
	return g.applyCalibrationRatio(g.CountTokens(text), model)
}

// CalibratedRequestTokens estimates the tokens a chat request costs like
// CountRequestTokens, then applies the model's learned cl100k drift ratio
// (NENYA-135) read from the payload's "model" field: the calibrated
// counterpart of CountRequestTokens for model-aware, budget-critical sites
// that see the full request payload (the count_tokens endpoint, 6e4343be —
// the NENYA-135 loop records exactly this composed measure as its
// regression input, so the ratio corrects it directly). Unobserved models
// and a missing model field calibrate to exactly 1.0 (the raw composed
// estimate).
func (g *NenyaGateway) CalibratedRequestTokens(payload map[string]interface{}) int {
	model, _ := payload["model"].(string)
	return g.applyCalibrationRatio(g.CountRequestTokens(payload), model)
}

// newCalibrationTracker builds the calibration tracker from governance
// config; a disabled loop yields nil (nil-safe everywhere).
func newCalibrationTracker(cfg *config.Config) *infra.CalibrationTracker {
	if params := newCalibrationParams(cfg); params != nil {
		return infra.NewCalibrationTracker(*params)
	}
	return nil
}

// newCalibrationParams resolves the governance knobs into tracker params;
// nil when the loop is disabled.
func newCalibrationParams(cfg *config.Config) *infra.CalibrationParams {
	enabled, minObs, decay, clampMin, clampMax := cfg.Governance.EffectiveTokenCalibrationParams()
	if !enabled {
		return nil
	}
	return &infra.CalibrationParams{
		Enabled:         true,
		MinObservations: minObs,
		Decay:           decay,
		ClampMin:        clampMin,
		ClampMax:        clampMax,
	}
}

// Framing overhead the message text does not carry: the role/delimiter tokens
// a provider wraps every message in. Providers document 3-4 tokens per message
// (OpenAI's chat framing), so the estimate adds one constant per message
// instead of under-counting a long conversation by a few tokens per turn
// (NENYA-157).
const perMessageOverheadTokens = 4

// perDeclarationOverheadTokens is the framing of one declaration — a tool or a
// structured-output schema (the name/description/JSON skeleton the provider
// renders around it), on top of its text.
const perDeclarationOverheadTokens = 8

// CountRequestTokens estimates the tokens a chat request costs its target: the
// message text (cl100k BPE), the message framing overhead, any image blocks
// (priced by pixel area, see tiktoken.ImageTokens), and the tool/structured-
// output declarations — all of which were previously invisible to the estimate
// (NENYA-157). It is the seed for budget-critical decisions (per-target input
// budgets, trimming, the pipeline's savings accounting), so an under-count
// there is what lets an oversized payload reach an upstream 400.
func (g *NenyaGateway) CountRequestTokens(payload map[string]interface{}) int {
	msgs, ok := payload["messages"].([]interface{})
	if !ok {
		// No messages to price, but the declarations and any image they
		// carry are still forwarded upstream: returning zero here would
		// resurrect the zero-estimate hole this change closes (NENYA-157).
		return g.declarationTokens(payload)
	}
	var sb strings.Builder
	n := len(msgs)
	if n > math.MaxInt/500 {
		n = math.MaxInt / 500
	}
	sb.Grow(n * 500)
	images := 0
	framed := 0
	for _, msgRaw := range msgs {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		framed++
		sb.WriteString(textForCount(msg))
		appendToolCallText(&sb, msg)
		images += imageTokensInMessage(msg)
	}
	tokens := g.CountTokens(sb.String())
	tokens += images
	tokens += framed * perMessageOverheadTokens
	tokens += g.declarationTokens(payload)
	return tokens
}

// textForCount is ExtractContentText without the "[image]" placeholder: an
// image is priced by pixel area, so counting its placeholder text as well would
// double-count it (the placeholder stays in ExtractContentText, where it is a
// useful marker for the TF-IDF and windowing consumers).
func textForCount(msg map[string]interface{}) string {
	contentRaw, ok := msg["content"]
	if !ok {
		return ""
	}
	switch content := contentRaw.(type) {
	case string:
		return content
	case []interface{}:
		var sb strings.Builder
		for _, partRaw := range content {
			part, ok := partRaw.(map[string]interface{})
			if !ok {
				continue
			}
			switch typ, _ := part["type"].(string); typ {
			case "text":
				sb.WriteString(extractTextFromContentPart(part))
			case "input_json":
				sb.WriteString(extractInputJSONFromPart(part))
			}
		}
		return sb.String()
	default:
		return ""
	}
}

// appendToolCallText adds an assistant message's tool calls (name plus
// arguments) to the counted text: an assistant turn that called a tool carries
// a nil or empty content, so without this the MCP loop's re-dispatches — the
// exact shape the gateway itself builds — estimated as framing alone
// (NENYA-157).
func appendToolCallText(sb *strings.Builder, msg map[string]interface{}) {
	calls, ok := msg["tool_calls"].([]interface{})
	if !ok {
		return
	}
	for _, callRaw := range calls {
		call, ok := callRaw.(map[string]interface{})
		if !ok {
			continue
		}
		fn, ok := call["function"].(map[string]interface{})
		if !ok {
			continue
		}
		if name, ok := fn["name"].(string); ok {
			sb.WriteString(name)
		}
		if args, ok := fn["arguments"].(string); ok {
			sb.WriteString(args)
		}
	}
}

// imageTokensInMessage prices the image blocks of one message, in either wire
// shape: OpenAI's `image_url` (a data URL or a remote URL) and Anthropic's
// `image` block with an inlined base64 source.
func imageTokensInMessage(msg map[string]interface{}) int {
	content, ok := msg["content"].([]interface{})
	if !ok {
		return 0
	}
	total := 0
	for _, partRaw := range content {
		part, ok := partRaw.(map[string]interface{})
		if !ok {
			continue
		}
		typ, _ := part["type"].(string)
		switch typ {
		case "image_url":
			// The data URL carries its own media type; a remote URL has none.
			total += tiktoken.ImageTokens("", imageURLPayload(part["image_url"]))
		case "image":
			total += anthropicImageTokens(part)
		}
	}
	return total
}

// imageURLPayload extracts the URL string from an OpenAI image_url field, which
// may be a string or an object with a `url`.
func imageURLPayload(raw interface{}) string {
	switch value := raw.(type) {
	case string:
		return value
	case map[string]interface{}:
		url, _ := value["url"].(string)
		return url
	default:
		return ""
	}
}

// anthropicImageTokens prices an Anthropic `image` block
// (`{"source":{"type":"base64","media_type":...,"data":...}}`).
func anthropicImageTokens(part map[string]interface{}) int {
	source, ok := part["source"].(map[string]interface{})
	if !ok {
		return tiktoken.DefaultImageTokens
	}
	sourceType, _ := source["type"].(string)
	mediaType, _ := source["media_type"].(string)
	data, _ := source["data"].(string)
	switch sourceType {
	case "base64":
		return tiktoken.ImageTokens(mediaType, data)
	case "url":
		url, _ := source["url"].(string)
		return tiktoken.ImageTokens(mediaType, url)
	default:
		return tiktoken.DefaultImageTokens
	}
}

// declarationTokens prices the request's tool declarations and structured-output
// schema, which the message text does not cover. The serialized declaration is
// what the provider renders, so it is counted verbatim plus a framing constant;
// a declaration that cannot be marshaled still costs the framing.
func (g *NenyaGateway) declarationTokens(payload map[string]interface{}) int {
	total := 0
	if tools, ok := payload["tools"].([]interface{}); ok {
		for _, tool := range tools {
			total += perDeclarationOverheadTokens + g.CountTokens(marshalForCount(tool))
		}
	}
	if format, ok := payload["response_format"].(map[string]interface{}); ok {
		total += perDeclarationOverheadTokens + g.CountTokens(marshalForCount(format))
	}
	return total
}

// marshalForCount renders a declaration for counting. An unmarshalable value
// contributes no text (it is rejected elsewhere), never a panic.
func marshalForCount(value interface{}) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

func ExtractContentText(msg map[string]interface{}) string {
	contentRaw, ok := msg["content"]
	if !ok {
		return ""
	}
	switch content := contentRaw.(type) {
	case string:
		return content
	case []interface{}:
		var sb strings.Builder
		for _, partRaw := range content {
			if part, ok := partRaw.(map[string]interface{}); ok {
				sb.WriteString(extractContentFromPart(part))
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func extractContentFromPart(part map[string]interface{}) string {
	typ, ok := part["type"].(string)
	if !ok {
		return ""
	}
	switch typ {
	case "text":
		return extractTextFromContentPart(part)
	case "image_url":
		return "[image]"
	case "input_json":
		return extractInputJSONFromPart(part)
	default:
		return ""
	}
}

func extractTextFromContentPart(part map[string]interface{}) string {
	if text, ok := part["text"].(string); ok {
		return text
	}
	return ""
}

func extractInputJSONFromPart(part map[string]interface{}) string {
	if input, ok := part["input_json"]; ok {
		if input == nil {
			return ""
		}
		if jsonBytes, err := json.Marshal(input); err == nil {
			return string(jsonBytes)
		}
	}
	return ""
}

func newResponseCache(cfg config.Config, logger *slog.Logger, metrics *infra.Metrics, ollamaClient *http.Client) *infra.ResponseCache {
	if cfg.ResponseCache.Enabled == nil || !*cfg.ResponseCache.Enabled {
		return nil
	}
	rc := cfg.ResponseCache

	var embedder infra.EmbeddingProvider
	if rc.EnableSemantic {
		// Embedding requests go to the (usually local) Ollama endpoint —
		// reuse the gateway's Ollama transport so the TLS floor and proxy
		// policy match every other transport, with a client-level timeout
		// for the synchronous embed call (NENYA-137). Known limitation: the
		// ollama transport never inherits the fleet proxy, so a remote
		// rc.EmbeddingURL behind a corporate egress proxy needs an explicit
		// providers.ollama.proxy_url.
		embedder = infra.NewOllamaEmbedder(&http.Client{
			Timeout:   10 * time.Second,
			Transport: ollamaClient.Transport,
		}, rc.EmbeddingModel, rc.EmbeddingURL)
	}

	cache := infra.NewResponseCache(
		rc.MaxEntries,
		rc.MaxEntryBytes,
		time.Duration(rc.TTLSeconds)*time.Second,
		time.Duration(rc.EvictEverySeconds)*time.Second,
		metrics,
		logger,
		rc.EnableSemantic,
		rc.SimilarityThreshold,
		embedder,
	)
	logger.Info("response cache enabled",
		"max_entries", rc.MaxEntries,
		"max_entry_bytes", rc.MaxEntryBytes,
		"ttl_seconds", rc.TTLSeconds,
		"evict_every_seconds", rc.EvictEverySeconds,
		"semantic_enabled", rc.EnableSemantic,
		"similarity_threshold", rc.SimilarityThreshold,
		"embedding_model", rc.EmbeddingModel,
		"embedding_url", rc.EmbeddingURL)

	return cache
}

// Close cleans up gateway resources: response cache, MCP clients,
// quota fetcher, and secure memory. Callers that may race in-flight
// requests must drain first — CloseWhenDrained arms the admission gate
// and waits; Close itself never waits (AUD-07 moved that contract out).
// The closeOnce inside the drain gate makes the CloseWhenDrained path
// exactly-once; the ONE sanctioned exception is the fatal reload path
// (cmd/nenya reloadConfig): it calls Close directly and exits before any
// drain goroutine could be armed on the same instance, so the two paths
// cannot double-Close in practice — keep it that way when touching either.
func (g *NenyaGateway) Close() {
	// Pending out-of-band OAuth grants die first: their loopback
	// listeners close with the canceled contexts (review round 2,
	// finding 4), and a grant mid-Initialize loses to the client closed
	// gate below.
	g.cancelMCPGrants()
	if g.ResponseCache != nil {
		g.ResponseCache.Stop()
	}
	if g.lockSweeper != nil {
		g.lockSweeper.Stop()
	}
	if g.QuotaFetcher != nil {
		g.QuotaFetcher.Stop()
	}
	for name, client := range g.MCPClients {
		_ = client.Close()
		g.Logger.Debug("MCP client closed", "server", name)
	}
	// Exchanged credentials (issue d2e00e40): stop THIS gateway
	// generation's refresh timers — each generation owns a fresh
	// registry; only its own Close/stopAll kills it.
	g.exchangeReg.stopAll()
	if g.SecureMem != nil {
		g.SecureMem.Destroy()
		g.ProviderKeyTokens = nil
		g.ClientTokenRef = security.SecureToken{}
	}
}

// Shutdown gracefully shuts down the gateway with a context timeout.
// It unloads pinned local-engine models, waits for in-flight requests to
// finish (bounded by ctx — the HTTP server has normally already drained
// its connections by the time this runs, so the gate is empty), and
// cleans up resources.
func (g *NenyaGateway) Shutdown(ctx context.Context) error {
	g.Logger.Info("starting graceful shutdown")

	done := make(chan struct{})
	go func() {
		defer close(done)
		if g.LocalEngineManager != nil {
			// Startup models are pinned with keep_alive=-1; unload them
			// (keep_alive=0) so they do not stay resident in Ollama after
			// the process exits. Errors are logged inside, never fatal.
			g.LocalEngineManager.Shutdown(ctx)
		}
		// CloseWhenDrained (not bare Close): the drain gate makes process
		// shutdown safe even if a caller ever reaches this before the HTTP
		// server finished draining (AUD-07).
		g.CloseWhenDrained(ctx)
	}()

	select {
	case <-done:
		g.Logger.Info("graceful shutdown completed")
		return nil
	case <-ctx.Done():
		g.Logger.Warn("graceful shutdown timed out", "err", ctx.Err())
		return ctx.Err()
	}
}

func (g *NenyaGateway) Reload(ctx context.Context, cfg config.Config, secrets *config.SecretsConfig) *NenyaGateway {
	// AUD-17: build against the CARRIED metrics so the new ResponseCache and
	// MCP transports report into the process-wide instance instead of an
	// orphaned one (the field assignment below then matches what they hold).
	// Exchanged credentials: the NEW gateway builds its OWN fresh registry
	// inside newGateway (per-gateway ownership — review round 1, B1/M1/M2);
	// this gateway keeps serving its own view until it drains and closes,
	// and its Close stops only its own registry.
	newGW := newGateway(ctx, cfg, secrets, g.Logger, false, g.Metrics, g.exchangeClientOverride)

	newGW.Stats = g.Stats
	newGW.Metrics = g.Metrics
	// The carried-over Metrics instance predates this reload's config, so
	// re-apply the auth-label redaction decision (NENYA-131).
	newGW.Metrics.SetAuthLabelRedaction(cfg.Server.TelemetryUnauthenticated)
	newGW.ThoughtSigCache = g.ThoughtSigCache
	// Carry the TF-IDF selection memo across reloads: frozen selections are
	// keyed by content + selection parameters (not the judge engine identity),
	// so those unaffected by the new config keep the prompt-cache prefix stable
	// instead of re-freezing after a SIGHUP. (WindowSummaries is intentionally
	// rebuilt: engine summaries depend on the summary model, which a reload may
	// have changed.)
	newGW.TfidfSelections = g.TfidfSelections
	// WindowHeads is deterministic (lineage + covered-region keyed), so it is
	// safe to carry across reloads too: unaffected conversations keep their
	// frozen head rather than re-freezing once.
	newGW.WindowHeads = g.WindowHeads
	// ToolSelectionMemo is keyed by agent + conversation + server and holds
	// names only (no config identity), so it is carried across reloads like
	// TfidfSelections: a SIGHUP must not reset NENYA-396 retention windows —
	// a reset would shrink every injected set once and re-miss the provider
	// prefix cache.
	newGW.ToolSelectionMemo = g.ToolSelectionMemo
	newGW.BillingTracker = g.BillingTracker
	// The audit writer outlives configs: reloads must never fork the
	// hash chain by reopening the file (NENYA-362).
	newGW.RedactionAudit = g.RedactionAudit
	// AUD-08 (NENYA-216): start the quota poller only AFTER the tracker
	// carry — the poller captures the tracker argument, so starting it
	// earlier (via New) would wire it to the fresh, about-to-be-discarded
	// tracker: the carried tracker then loses its poller when the old
	// gateway drains and polled quota exhaustion goes dead. The old
	// gateway's poller keeps running until its drain closes it, so both
	// pollers briefly feed the same carried tracker — duplicate balance
	// fetches plus (once a zero balance lands) duplicate exhausted
	// transitions, which are side-effect-idempotent since the transition
	// guard in MarkExhausted. The provider set is the MERGED one (built-in
	// providers included), matching what New's start would have polled.
	newGW.QuotaFetcher.Start(context.WithoutCancel(ctx), newGW.BillingTracker, newGW.Config.Providers, secrets, newGW)
	// Calibration is per-process learned state (NENYA-135): carry the
	// learned sums across SIGHUP like Stats, but honor config — a disabled
	// loop drops the tracker, changed knobs re-parameterize it
	// (Reconfigured carries the sums under the new decay/clamps).
	if newParams := newCalibrationParams(&cfg); newParams != nil {
		newGW.Calibration = g.Calibration.Reconfigured(*newParams)
		if newGW.Calibration == nil {
			newGW.Calibration = infra.NewCalibrationTracker(*newParams)
		}
	}
	newGW.SessionRouter = g.SessionRouter
	newGW.AgentState.SessionRouter = g.SessionRouter
	newGW.AgentState.CountersMerge(g.AgentState.CountersCopy())

	newGW.Metrics.RateLimits = newGW.RateLimiter.Snapshot
	newGW.Metrics.Cooldowns = newGW.AgentState.ActiveCooldowns
	newGW.Metrics.CBStates = newGW.AgentState.CBSnapshot

	// AUD-07 (NENYA-215): Reload no longer closes the old gateway here.
	// In-flight requests still reference it (SecureMem with the provider
	// keys, MCP clients, response cache, quota fetcher), and until the
	// caller swaps the proxy's gateway pointer this instance is still
	// SERVING. Disposal is the caller's job, after the swap:
	// CloseWhenDrained refuses new admissions and waits (bounded) for the
	// in-flight requests before Close.

	return newGW
}

func buildMCPClients(cfg config.Config, secrets *config.SecretsConfig, logger *slog.Logger) (map[string]*mcp.Client, map[string]string) {
	clients := make(map[string]*mcp.Client)
	unavailable := make(map[string]string)
	for name, serverCfg := range cfg.MCPServers {
		if serverCfg.URL == "" {
			logger.Warn("MCP server has empty URL, skipping", "server", name)
			unavailable[name] = "no url configured"
			continue
		}
		// NENYA-372: resolve {secret:...} header references BEFORE the
		// required-header gate. A reference that does not resolve takes the
		// server out of service on its own — regardless of required_headers,
		// a reference the gateway cannot resolve is precisely the condition
		// required_headers exists to guard, and connecting without the header
		// would be an unauthenticated call.
		headers, err := resolveMCPServerHeaders(serverCfg.Headers, secrets)
		if err != nil {
			logger.Error("MCP server header carries an unresolvable secret reference, refusing to connect",
				"server", name, "err", err)
			unavailable[name] = "unresolved secret reference: " + err.Error()
			continue
		}
		if missing := missingRequiredHeader(serverCfg); missing != "" {
			logger.Error("MCP server missing a required credential header, refusing to connect",
				"server", name, "header", missing)
			unavailable[name] = "missing required header " + missing
			continue
		}
		var oauthSession *oauth.Session
		if serverCfg.OAuth != nil && serverCfg.OAuth.Enabled {
			// 7915dcf5 part 2a: arm the OAuth session fail-closed — the
			// same contract as the header resolution above. A seal key or
			// client secret that does not resolve takes the server out of
			// service; connecting unauthenticated is never an option.
			session, err := buildMCPOAuthSession(cfg, *serverCfg.OAuth, serverCfg.URL, logger)
			if err != nil {
				logger.Error("MCP server OAuth configuration failed to arm, refusing to connect",
					"server", name, "err", err)
				// Finding 10: /statsz is unauthenticated — the sanitized
				// reason only; the detailed chain (secret-file paths, env
				// names) stays in the gateway log.
				unavailable[name] = mcpOAuthArmingFailure
				continue
			}
			oauthSession = session
		}
		client := mcp.NewClient(mcp.ClientConfig{
			Name:              "nenya",
			URL:               serverCfg.URL,
			Headers:           headers,
			Transport:         serverCfg.Transport,
			RequestTimeout:    time.Duration(serverCfg.Timeout) * time.Second,
			KeepAliveInterval: time.Duration(serverCfg.KeepAliveInterval) * time.Second,
			Logger:            logger,
			OAuth:             oauthSession,
		})
		clients[name] = client
	}
	return clients, unavailable
}

// resolveMCPServerHeaders returns a copy of headers with every embedded
// {secret:...} reference replaced by its resolved credential (NENYA-372).
// Resolution reads the already-resolved secrets document — the same one
// LoadSecretsBounded produced for this boot or reload — so a rotated secret
// is picked up by the next reload and a vanished one lands here as a
// failure. Fail closed: any unresolvable reference fails the WHOLE header
// set (the server is skipped, never connected with a half-credentialled
// map). The input map is never modified: diagnostics keep surfacing the
// reference itself, which is not secret.
func resolveMCPServerHeaders(headers map[string]string, secrets *config.SecretsConfig) (map[string]string, error) {
	if len(headers) == 0 {
		// Nothing to resolve: the input map is returned as-is (it IS the
		// result; there are no references to keep out of it).
		return headers, nil
	}
	resolved := make(map[string]string, len(headers))
	for k, v := range headers {
		if !config.ContainsSecretRef(v) {
			resolved[k] = v
			continue
		}
		rv, err := config.ResolveHeaderSecretRefs(k, v, secrets)
		if err != nil {
			return nil, err
		}
		resolved[k] = rv
	}
	return resolved, nil
}

// MCP server status values (NENYA-152). Closed set.
const (
	MCPServerStatusOK          = "ok"
	MCPServerStatusDiscovering = "discovering"
	MCPServerStatusFailed      = "failed"
	// MCPServerStatusStale marks a server whose transport broke mid-session
	// but whose last-known catalog is still being SERVED (c255b375): the
	// surface stays alive, the next tool call lazily reconnects, and the
	// state is visible in /statsz instead of the server silently dropping
	// out of the injected set.
	MCPServerStatusStale = "stale"
	// MCPServerStatusNeedsAuth marks a server whose OAuth credential is
	// DEFINITIVELY unusable at runtime (409): a fenced refresh grant
	// (invalid_grant) or a tokenless session. The boot asymmetry
	// resolves here — an arming failure lands in unavailable[] (the
	// wiring pin), a RUNTIME dead grant lands in needs_auth (never
	// failed) — and dispatch stays fail-closed under the NENYA-183
	// credential cooldown until a fresh grant heals the server.
	MCPServerStatusNeedsAuth = "needs_auth"
)

// MCPServerStatusEntry is the last discovery outcome for one configured MCP
// server.
type MCPServerStatusEntry struct {
	Status    string `json:"status"`
	LastError string `json:"last_error,omitempty"`
	// Since is when the status was set (RFC3339 in /statsz). For the stale
	// mark it is the FIRST stale observation: the transition-only write
	// keeps it while the mark repeats (c255b375).
	Since time.Time `json:"since"`
	// RecoveryGen carries the client's session-recovery counter observed at
	// stale-mark time (c255b375 round 2): the stale→ok recovery transition
	// fires only when the live generation EXCEEDS it — a keepalive-ping
	// readiness flip without a real reconnect must not re-mask a genuinely
	// stale catalog as ok.
	RecoveryGen uint64 `json:"recovery_gen,omitempty"`
}

// SetMCPServerStatus records the outcome of one discovery attempt. Nil-safe.
func (g *NenyaGateway) SetMCPServerStatus(server, status string, lastErr error) {
	if g == nil {
		return
	}
	switch status {
	case MCPServerStatusOK, MCPServerStatusDiscovering, MCPServerStatusFailed, MCPServerStatusStale, MCPServerStatusNeedsAuth:
	default:
		return
	}
	entry := MCPServerStatusEntry{Status: status, Since: time.Now()}
	if lastErr != nil {
		entry.LastError = lastErr.Error()
	}
	g.mcpStatusMu.Lock()
	defer g.mcpStatusMu.Unlock()
	if g.mcpStatus == nil {
		g.mcpStatus = make(map[string]MCPServerStatusEntry)
	}
	// c255b375: transition-only — a same-status re-record (the per-request
	// stale mark, or repeated discovery failures) keeps the original Since
	// (the FIRST observation of the state — "failing since T"), refreshing
	// only the error detail (the LATEST error). Operators reading since
	// should not take it as the latest failure time.
	if existing, ok := g.mcpStatus[server]; ok && existing.Status == status {
		if lastErr != nil {
			existing.LastError = lastErr.Error()
			g.mcpStatus[server] = existing
		}
		return
	}
	g.mcpStatus[server] = entry
}

// MCPServerStatus returns one server's status entry (nil-safe; the bool
// reports whether any status was recorded). The targeted accessor exists
// because the stale-mark transition reads one entry per request — the
// snapshot's full-map copy would be O(servers) per request.
func (g *NenyaGateway) MCPServerStatus(server string) (MCPServerStatusEntry, bool) {
	if g == nil {
		return MCPServerStatusEntry{}, false
	}
	g.mcpStatusMu.RLock()
	defer g.mcpStatusMu.RUnlock()
	entry, ok := g.mcpStatus[server]
	return entry, ok
}

// MarkMCPServerStale records (or refreshes) the stale mark with the client's
// session-recovery generation observed at mark time, so the stale→ok
// recovery transition can require a REAL reconnect (a generation bump) — a
// keepalive-ping readiness flip without recovery must not re-mask a stale
// catalog (c255b375 round 2). Repeating the mark keeps Since (the
// transition-only rule) and refreshes the observed generation. Nil-safe.
func (g *NenyaGateway) MarkMCPServerStale(server string, recoveryGen uint64) {
	if g == nil {
		return
	}
	g.mcpStatusMu.Lock()
	defer g.mcpStatusMu.Unlock()
	if g.mcpStatus == nil {
		g.mcpStatus = make(map[string]MCPServerStatusEntry)
	}
	if existing, ok := g.mcpStatus[server]; ok && existing.Status == MCPServerStatusStale {
		existing.RecoveryGen = recoveryGen
		g.mcpStatus[server] = existing
		return
	}
	g.mcpStatus[server] = MCPServerStatusEntry{
		Status:      MCPServerStatusStale,
		Since:       time.Now(),
		RecoveryGen: recoveryGen,
	}
}

// MCPServerStatusSnapshot returns the per-server discovery outcomes (nil-safe;
// an empty map means no discovery has run).
func (g *NenyaGateway) MCPServerStatusSnapshot() map[string]MCPServerStatusEntry {
	if g == nil {
		return nil
	}
	g.mcpStatusMu.RLock()
	defer g.mcpStatusMu.RUnlock()
	out := make(map[string]MCPServerStatusEntry, len(g.mcpStatus))
	for k, v := range g.mcpStatus {
		out[k] = v
	}
	return out
}

// mcpUnavailableEntry is one unusable-server record. A permanent entry (an
// operator misconfiguration detected at build time) lasts until the next
// reload; a transient entry (a credential the server refused) expires after
// mcpCredentialRejectionCooldown so the server is re-probed instead of being
// latched out for the life of the process (NENYA-183).
type mcpUnavailableEntry struct {
	reason    string
	markedAt  time.Time
	permanent bool
}

// mcpCredentialRejectionCooldown bounds how long a runtime credential
// rejection keeps a server out of service before it is probed again. During
// the window requests that need the server fail closed. A var so tests can
// shorten the window.
var mcpCredentialRejectionCooldown = 60 * time.Second

// MarkMCPUnavailable records a permanent reason a server is unusable, so
// requests selecting it fail closed until the next reload (NENYA-183). It is
// used for conditions detected at construction (a declared required header
// that is missing, or a credential the server refused during the handshake):
// nothing re-probes a client that never became ready, so making those
// self-healing would admit requests that then run without the server's tools.
func (g *NenyaGateway) MarkMCPUnavailable(server, reason string) {
	g.markMCPUnavailable(server, reason, true)
}

// MCPCredentialRejectionCooldown reports how long a runtime credential
// rejection keeps a server out of service.
func MCPCredentialRejectionCooldown() time.Duration {
	return mcpCredentialRejectionCooldown
}

// MarkMCPCredentialRejected records that the server refused the configured
// credential at runtime. The mark expires after mcpCredentialRejectionCooldown
// so a rotated/restored credential recovers without a reload; a successful
// call clears it immediately.
func (g *NenyaGateway) MarkMCPCredentialRejected(server, reason string) {
	g.markMCPUnavailable(server, reason, false)
}

func (g *NenyaGateway) markMCPUnavailable(server, reason string, permanent bool) {
	if g == nil {
		return
	}
	g.mcpUnavailableMu.Lock()
	defer g.mcpUnavailableMu.Unlock()
	if g.mcpUnavailable == nil {
		g.mcpUnavailable = make(map[string]mcpUnavailableEntry)
	}
	if existing, ok := g.mcpUnavailable[server]; ok && existing.permanent && !permanent {
		// A runtime rejection must not downgrade an operator misconfiguration
		// into a self-healing mark.
		return
	}
	g.mcpUnavailable[server] = mcpUnavailableEntry{reason: reason, markedAt: time.Now(), permanent: permanent}
}

// ClearMCPUnavailable drops the record for a server: a successful call proves
// the credential works again, so the server is re-enabled without a reload.
func (g *NenyaGateway) ClearMCPUnavailable(server string) {
	if g == nil {
		return
	}
	g.mcpUnavailableMu.RLock()
	observed, recorded := g.mcpUnavailable[server]
	g.mcpUnavailableMu.RUnlock()
	if !recorded {
		// The common case: nothing to clear, so skip the write lock.
		return
	}
	g.mcpUnavailableMu.Lock()
	defer g.mcpUnavailableMu.Unlock()
	// Delete only the entry that was observed: a mark recorded between the
	// read and the lock (a fresh rejection) must survive, otherwise a success
	// on one call would silently re-enable a server another call just found
	// refusing the credential.
	if current, ok := g.mcpUnavailable[server]; ok && current.markedAt.Equal(observed.markedAt) {
		delete(g.mcpUnavailable, server)
	}
}

// MCPUnavailableReason returns the effective reason a server is unusable.
// Expired transient entries read as available (no write happens on this read
// path), which is what lets a recovered credential be re-probed; the stale
// entry is dropped by the next mark or clear.
func (g *NenyaGateway) MCPUnavailableReason(server string) (string, bool) {
	if g == nil {
		return "", false
	}
	g.mcpUnavailableMu.RLock()
	entry, ok := g.mcpUnavailable[server]
	g.mcpUnavailableMu.RUnlock()
	if !ok {
		return "", false
	}
	if !entry.permanent && time.Since(entry.markedAt) >= mcpCredentialRejectionCooldown {
		return "", false
	}
	return entry.reason, true
}

// MCPUnavailableSnapshot returns a copy of the effective unusable-server
// registry (expired transient entries excluded).
func (g *NenyaGateway) MCPUnavailableSnapshot() map[string]string {
	if g == nil {
		return nil
	}
	g.mcpUnavailableMu.RLock()
	names := make([]string, 0, len(g.mcpUnavailable))
	for name := range g.mcpUnavailable {
		names = append(names, name)
	}
	g.mcpUnavailableMu.RUnlock()
	var out map[string]string
	for _, name := range names {
		if reason, ok := g.MCPUnavailableReason(name); ok {
			if out == nil {
				out = make(map[string]string)
			}
			out[name] = reason
		}
	}
	return out
}

// buildMCPOAuthSession arms one server's OAuth session (7915dcf5 part 2a):
// the seal key and the pre-registered client secret resolve HERE, on every
// boot and reload — secret references (env:/file: only, never inline),
// bounded by cfg.EffectiveSecretResolutionTimeout (review round 1,
// finding 3: the config package's nil-safe default+cap helper, not a
// re-implementation), fail-closed. A vanished or undersized key takes the
// server out of service (the caller skips the client) instead of degrading
// the credential; the client secret, when configured, must ride the same
// reference discipline. The session's HTTP client carries its own
// per-request bound, so discovery, DCR and the code exchange cannot hang
// the boot on a dead authorization server; the interactive grant runs out
// of the boot-critical path with its own window (review round 1, finding 1).
func buildMCPOAuthSession(cfg config.Config, o config.MCPOAuthConfig, serverURL string, logger *slog.Logger) (*oauth.Session, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cfg.EffectiveSecretResolutionTimeout())
	defer cancel()
	if o.TokenStorePath == "" {
		return nil, fmt.Errorf("token_store_path is required when OAuth is enabled")
	}
	if o.RedirectURI == "" {
		return nil, fmt.Errorf("redirect_uri is required when OAuth is enabled")
	}
	if o.ClientSecret != "" && o.ClientID == "" {
		return nil, fmt.Errorf("client_secret requires a pre-registered client_id")
	}
	sealKey, err := oauth.ResolveSealKey(ctx, o.SealKey)
	if err != nil {
		return nil, fmt.Errorf("seal key: %w", err)
	}
	clientSecret := ""
	if o.ClientSecret != "" {
		resolved, serr := oauth.ResolveSecretRef(ctx, o.ClientSecret)
		if serr != nil {
			return nil, fmt.Errorf("client secret: %w", serr)
		}
		clientSecret = resolved
	}
	store, err := oauth.OpenSealedTokenStore(o.TokenStorePath, sealKey)
	if err != nil {
		return nil, fmt.Errorf("token store: %w", err)
	}
	oauthHTTP, perr := oauth.NewPolicyClient(serverURL, &http.Client{Timeout: 15 * time.Second}, logger)
	if perr != nil {
		return nil, fmt.Errorf("oauth origin policy client: %w", perr)
	}
	return oauth.NewSession(oauth.SessionConfig{
		ServerURL:      serverURL,
		ClientID:       o.ClientID,
		ClientSecret:   clientSecret,
		Scopes:         o.Scopes,
		RedirectURI:    o.RedirectURI,
		Store:          store,
		HTTPClient:     oauthHTTP,
		Logger:         logger,
		OnAuthorizeURL: nil, // the session logs the authorize URL at WARN
	})
}

// mcpOAuthArmingFailure is the sanitized /statsz unavailable reason for an
// OAuth-armed server whose arming failed (review round 1, finding 10):
// /statsz is unauthenticated, so the detailed chain — which carries
// secret-file paths and env variable names — stays in the gateway log.
const mcpOAuthArmingFailure = "oauth arming failed (details in the gateway log)"

// spawnOAuthInteractiveGrant completes an OAuth-armed server's first grant
// out of the boot-critical path (7915dcf5 review round 1, finding 1): the
// boot/reload context is bounded far below the operator's browser visit,
// so the grant rides a dedicated AuthorizeWaitTimeout window derived from
// context.Background — a documented fire-and-forget-with-bound goroutine.
// Lifecycle: ends on the grant, when the overall window (twice the
// operator wait — one grant plus one honest re-claim) is spent, or when
// the gateway Close cancels it (the cancel handle is registered below;
// the loopback listener closes with the canceled context). A generation
// whose slot is held by another WATCHES that holder and completes from
// its tokens; a holder that dies without tokens is re-claimed only when
// the slot is genuinely free and the window can still serve a fresh URL
// (review rounds 3-4). On success the client is connected and its tools
// populate live (per-request injection reads the client; the tool
// registry registers exactly as the boot path would). On failure the
// server's status records why.
func (g *NenyaGateway) spawnOAuthInteractiveGrant(name string, client *mcp.Client, logger *slog.Logger) {
	// The cancel handle is tracked on the gateway: Close cancels pending
	// grants (their loopback listeners close with them), and pins tear
	// down leak-free (review round 2, finding 4).
	actx, cancel := context.WithCancel(context.Background())
	g.mcpGrantMu.Lock()
	g.mcpGrantCancels = append(g.mcpGrantCancels, cancel)
	g.mcpGrantMu.Unlock()
	go func() {
		defer cancel()
		// The spawn's OVERALL budget is twice the operator window: one
		// grant plus one honest re-claim (review round 4, finding 2) —
		// Close still cancels everything immediately.
		octx, ocancel := context.WithTimeout(actx, 2*oauth.AuthorizeWaitTimeout)
		defer ocancel()
		var authErr error
		for {
			actx2, acancel2, ok := nextGrantAttempt(octx)
			if !ok {
				authErr = errGrantWindowSpent
				break
			}
			authErr = client.AuthorizeInteractive(actx2)
			if authErr == nil || !errors.Is(authErr, oauth.ErrGrantPending) {
				acancel2()
				break // granted, or a real failure — handled below
			}
			// Review round 2, finding 1: another generation holds the
			// slot — do NOT run a second consent; watch for its tokens.
			// The watch runs inside the SAME attempt window (the old
			// bctx semantics): canceling the context before the watch
			// would start it on a dead context (round-4 restructure
			// regression, caught by the composition pins).
			logger.Warn("MCP OAuth grant already in flight for this server; watching for its tokens",
				"server", name)
			authErr = g.awaitSiblingGrant(actx2, client)
			acancel2()
			if authErr == nil {
				break // the holder's tokens landed — complete below
			}
			if !errors.Is(authErr, errSiblingGrantLost) {
				break // real failure (store error, cancel, window spent)
			}
			// Review rounds 3-4: the holder died WITHOUT tokens — the
			// printed URL is dead. Re-claim only when the slot is
			// genuinely free AND the window can still serve a fresh URL;
			// a third generation re-arming the slot drives another watch
			// instead. Bounded by octx: every branch consumes an attempt
			// or a watch cycle.
			if !client.GrantPending() && grantWindowOK(octx) {
				logger.Warn("sibling OAuth grant ended without tokens; re-attempting the grant with a fresh URL",
					"server", name)
				continue
			}
			if client.GrantPending() {
				continue // a third generation holds the slot — watch again
			}
			authErr = errGrantWindowSpent
			break
		}
		if authErr != nil {
			logger.Error("MCP OAuth interactive grant failed", "server", name, "err", authErr)
			g.SetMCPServerStatus(name, MCPServerStatusFailed, authErr)
			g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
			return
		}
		_ = g.completeGrantedClient(name, client, octx, logger)
	}()
}

// errGrantWindowSpent reports that the watched grant holder ended
// without tokens and the spawn's remaining window cannot honestly serve
// a fresh URL — printing one that dies on the deadline is the round-4
// finding-2 defect. The server lands Failed with this reason and heals
// on the next reload/restart.
var errGrantWindowSpent = errors.New("sibling grant ended without tokens with too little window left to re-attempt")

// reclaimMinWindow is the least remaining overall window a re-claim may
// run in: below it, discovery + bind + DCR + a browser visit cannot fit.
const reclaimMinWindow = 30 * time.Second

// grantWindowOK reports whether octx's remaining window can still serve
// a fresh grant attempt (review round 4, finding 2's floor).
func grantWindowOK(octx context.Context) bool {
	dl, ok := octx.Deadline()
	if !ok {
		return true
	}
	return time.Until(dl) >= reclaimMinWindow
}

// nextGrantAttempt derives the next grant attempt's context: a FULL
// AuthorizeWaitTimeout when the overall budget allows, capped by the
// remaining overall window, refused outright below the floor.
func nextGrantAttempt(octx context.Context) (context.Context, context.CancelFunc, bool) {
	rem := time.Duration(-1)
	if dl, ok := octx.Deadline(); ok {
		rem = time.Until(dl)
		if rem < reclaimMinWindow {
			return nil, nil, false
		}
	}
	w := oauth.AuthorizeWaitTimeout
	if rem >= 0 && rem < w {
		w = rem
	}
	ctx, cancel := context.WithTimeout(octx, w)
	return ctx, cancel, true
}

// errSiblingGrantLost reports that the watched grant slot freed WITHOUT
// tokens: the slot-holder was canceled (gateway Close) or failed, so
// the operator's printed URL points at a dead listener and the watcher
// should re-claim while its window is open.
var errSiblingGrantLost = errors.New("oauth sibling grant ended without tokens")

// awaitSiblingGrant polls the store-backed fast path until the grant
// holding the slot lands its tokens, then lets completeGrantedClient run
// the client's SINGLE Initialize. "Sibling" means whichever generation
// currently HOLDS the slot — this generation never holds it inside the
// watch (its own claim returned ErrGrantPending), so the death signal is
// unambiguous: the probe fires only after EnsureAuthorized returned
// ErrNeedsAuth, so a holder that SETTLES (tokens land before its
// deferred slot release) completes the watch instead of reading as
// dead. Each tick runs EnsureAuthorized (its ctx parameter is reserved
// for 409's flow context — no attempt bound applies here; the wait's
// real exits are token success, explicit failure, ctx cancel, and the
// death probe). Never a handshake here: a second concurrent stream would
// race the holder's responses on shared fixtures and does no useful work
// before tokens exist.
func (g *NenyaGateway) awaitSiblingGrant(ctx context.Context, client *mcp.Client) error {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := client.EnsureAuthorized(ctx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, oauth.ErrNeedsAuth) {
			return fmt.Errorf("waiting for the sibling grant: %w", err)
		}
		// Sibling-death watch (review round 3, finding 4): a freed slot
		// with no tokens means the sibling ended without settling — the
		// operator's URL is dead; report so the caller re-claims.
		if !client.GrantPending() {
			return errSiblingGrantLost
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("sibling grant wait: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

// completeGrantedClient connects an authorized client and lands its tools:
// the same tail the boot path runs (Initialize → RefreshTools → registry
// → status OK). Every failure records status Failed with the reason.
func (g *NenyaGateway) completeGrantedClient(name string, client *mcp.Client, ctx context.Context, logger *slog.Logger) error {
	initCtx, icancel := context.WithTimeout(ctx, 15*time.Second)
	err := client.Initialize(initCtx)
	icancel()
	if err == nil {
		var tools []mcp.Tool
		toolsCtx, tcancel := context.WithTimeout(ctx, 15*time.Second)
		tools, err = client.RefreshTools(toolsCtx)
		tcancel()
		if err == nil {
			g.MCPToolIndex.Register(name, tools)
			g.SetMCPServerStatus(name, MCPServerStatusOK, nil)
			g.Metrics.RecordMCPServerStatus(name, MCPServerStatusOK)
			logger.Info("MCP server authorized interactively",
				"server", name, "tools", len(tools))
			return nil
		}
		err = fmt.Errorf("tools/list: %w", err)
	} else {
		err = fmt.Errorf("connect: %w", err)
	}
	logger.Error("MCP OAuth grant failed to complete", "server", name, "err", err)
	g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
	g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
	return err
}

// cancelMCPGrants cancels every pending out-of-band OAuth grant — their
// loopback listeners close with them. Called from Close (shutdown); pins
// use it for leak-free teardown.
func (g *NenyaGateway) cancelMCPGrants() {
	g.mcpGrantMu.Lock()
	cancels := g.mcpGrantCancels
	g.mcpGrantCancels = nil
	g.mcpGrantMu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// missingRequiredHeader reports the first declared header that carries no
// value, or "" when every one is present (NENYA-183).
//
// Header names are case-insensitive (RFC 9110 §5.1): a server declaring
// `required_headers: ["Authorization"]` while the operator configured
// `authorization` names the SAME header, and a case-sensitive map lookup made
// the mismatch permanent — the server was never connected and every request
// selecting it failed closed with 503 (AUD-19 / NENYA-223).
func missingRequiredHeader(serverCfg config.MCPServerConfig) string {
	for _, header := range serverCfg.RequiredHeaders {
		if strings.TrimSpace(headerValueFold(serverCfg.Headers, header)) == "" {
			return header
		}
	}
	return ""
}

// headerValueFold looks a header name up case-insensitively (an exact-match
// hit wins, so a configuration carrying two spellings keeps the explicit one).
func headerValueFold(headers map[string]string, name string) string {
	if v, ok := headers[name]; ok {
		return v
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func (g *NenyaGateway) buildMCPToolIndex(ctx context.Context, logger *slog.Logger) {
	// Register in a deterministic order: the first server to claim a namespaced
	// tool name keeps it, and map iteration would otherwise vary between starts
	// (NENYA-172).
	serverNames := make([]string, 0, len(g.MCPClients))
	for name := range g.MCPClients {
		serverNames = append(serverNames, name)
	}
	slices.Sort(serverNames)
	for _, name := range serverNames {
		client := g.MCPClients[name]
		if g.Metrics != nil {
			client.SetGatewayMetrics(g.Metrics)
		}

		g.SetMCPServerStatus(name, MCPServerStatusDiscovering, nil)
		g.Metrics.RecordMCPServerStatus(name, MCPServerStatusDiscovering)
		initCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := client.Initialize(initCtx)
		cancel()
		if err != nil {
			if errors.Is(err, oauth.ErrNeedsAuth) {
				// Review round 1, finding 1: the interactive grant can
				// never fit a bounded boot context (New runs under the
				// 60s startup budget). The fast path reported needs_auth,
				// so the grant runs OUT of the boot-critical path with a
				// dedicated window — the URL prints at WARN for the
				// operator, and a successful grant connects the client
				// and populates its tools live (injection reads the
				// client per request). Status stays discovering until
				// the grant settles; 409/2b adds the needs_auth state.
				logger.Warn("MCP server requires an interactive OAuth grant; running it out of band",
					"server", name)
				g.spawnOAuthInteractiveGrant(name, client, logger)
				continue
			}
			if errors.Is(err, mcp.ErrAuthRejected) {
				// A declared/expected credential was refused: record it so a
				// request selecting this server fails closed (NENYA-183)
				// rather than running without the server's tools.
				logger.Error("MCP server rejected the configured credential",
					"server", name, "err", err)
				g.MarkMCPUnavailable(name, "credential rejected")
				g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
				g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
				continue
			}
			// NENYA-152: a dead server stays skipped, but the failure is
			// visible (WARN + /statsz status + counter), never silent.
			// c255b375: a 404/410 handshake is a PROVABLY removed endpoint —
			// hard-drop it (fail selection closed) instead of the plain
			// skip a merely-down server gets.
			if errors.Is(err, mcp.ErrServerGone) || client.Gone() {
				logger.Error("MCP endpoint removed (404/410); hard-dropping the server",
					"server", name, "err", err)
				g.MarkMCPUnavailable(name, "endpoint removed (404/410)")
				g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
				g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
				continue
			}
			logger.Warn("MCP server unreachable, skipping tool discovery",
				"server", name, "err", err)
			g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
			g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
			continue
		}

		toolsCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		tools, err := client.RefreshTools(toolsCtx)
		cancel()
		if err != nil {
			if errors.Is(err, mcp.ErrServerGone) || client.Gone() {
				logger.Error("MCP endpoint removed (404/410); hard-dropping the server",
					"server", name, "err", err)
				g.MarkMCPUnavailable(name, "endpoint removed (404/410)")
				g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
				g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
				continue
			}
			logger.Warn("MCP tool list refresh failed",
				"server", name, "err", err)
			g.SetMCPServerStatus(name, MCPServerStatusFailed, err)
			g.Metrics.RecordMCPServerStatus(name, MCPServerStatusFailed)
			continue
		}

		g.MCPToolIndex.Register(name, tools)
		g.SetMCPServerStatus(name, MCPServerStatusOK, nil)
		g.Metrics.RecordMCPServerStatus(name, MCPServerStatusOK)
		logger.Info("MCP server connected",
			"server", name,
			"tools", len(tools),
			"server_version", client.ServerInfo().Version)
	}
}

// AgentMCPServers returns the MCP server names an agent's configuration lists
// (nil for an unknown agent or an agent without MCP). It is the outer bound
// for tool injection and dispatch (NENYA-183).
func (g *NenyaGateway) AgentMCPServers(agentName string) []string {
	if g == nil {
		return nil
	}
	agent, ok := g.Config.Agents[agentName]
	if !ok || agent.MCP == nil {
		return nil
	}
	return agent.MCP.Servers
}

// AgentHasMCPServer reports whether an agent's MCP configuration lists a
// server. An unknown agent (or one without MCP) has none, so callers that gate
// dispatch on it fail closed.
func (g *NenyaGateway) AgentHasMCPServer(agentName, serverName string) bool {
	return slices.Contains(g.AgentMCPServers(agentName), serverName)
}

func (g *NenyaGateway) GetProviderAPIKey(providerName string) ([]byte, bool) {
	// A configured exchanged key serves the exchanged token or REFUSES —
	// never the SecureMem subject (GHSA-vjv9); exchange state shadows the
	// static table (issue d2e00e40): the injected value is always the
	// short-lived token, never the subject.
	if tok, found, configured := g.exchangeReg.exchangeTokenFor(providerName); configured {
		return tok, found
	}
	if g.SecureMem != nil {
		g.tokMu.RLock()
		ref, ok := g.ProviderKeyTokens[providerName]
		g.tokMu.RUnlock()
		if ok {
			keyBytes, ok := g.SecureMem.GetToken(ref)
			return keyBytes, ok
		}
	}
	if provider, ok := g.Providers[providerName]; ok {
		if provider.APIKey != "" {
			return []byte(provider.APIKey), true
		}
	}
	return nil, false
}

// selectAccountKey resolves an LRU-selected account credential for a
// provider/model. The pool is billing-agnostic, so after the LRU pick the
// selection is retried with a growing exclude set while the pick is
// billing-exhausted — bounded by pool size — so a healthy sibling is served
// instead of a target that filterExhaustedTargets would drop (spurious
// provider/model failover). When no healthy sibling exists the exhausted pick
// is returned; on the chat target-build path the downstream target filter
// remains the safety net, though other consumers of this credential (e.g.
// passthrough auth injection) have no such filter. Each skipped pick has its
// LastUsed bumped by the pool — a mild, self-correcting LRU distortion
// accepted to avoid extra pool API surface.
func (g *NenyaGateway) selectAccountKey(ctx context.Context, providerName, model string) ([]byte, string, bool) {
	if g.AccountManager == nil {
		return nil, "", false
	}
	selected, err := g.AccountManager.SelectAccount(ctx, providerName, model)
	if err == nil && selected != nil {
		selected = g.skipExhaustedPick(ctx, providerName, model, selected)
	}
	if err == nil && selected != nil {
		if g.Metrics != nil {
			status := "selected"
			if g.BillingTracker != nil && g.BillingTracker.IsExhausted(providerName, selected.ID) {
				// The pick is still exhausted (no healthy sibling): the
				// chat target-build filter will drop it, so keep the metric
				// honest about usable selections.
				status = "selected_exhausted_fallback"
			}
			g.Metrics.RecordAccountSelection(providerName, status)
		}
		return []byte(selected.Credential), selected.ID, true
	}
	if g.Metrics != nil {
		if err != nil {
			g.Metrics.RecordAccountSelection(providerName, "error")
		} else {
			g.Metrics.RecordAccountSelection(providerName, "none_available")
		}
	}
	return nil, "", false
}

// skipExhaustedPick advances the LRU pick past billing-exhausted accounts by
// retrying selection with a growing exclude set — bounded by pool size, so
// no loop is possible. When no healthy sibling exists the (possibly
// exhausted) pick is returned unchanged; on the chat target-build path the
// downstream target filter remains the full-exhaustion safety net. Each
// skipped pick has its LastUsed bumped by the pool — a mild, self-correcting
// LRU distortion accepted to avoid extra pool API surface.
func (g *NenyaGateway) skipExhaustedPick(ctx context.Context, providerName, model string, selected *auth.SelectedAccount) *auth.SelectedAccount {
	if g.BillingTracker == nil {
		return selected
	}
	exclude := map[string]bool{}
	for g.BillingTracker.IsExhausted(providerName, selected.ID) {
		exclude[selected.ID] = true
		sibling, serr := g.AccountManager.SelectAccountExcluding(ctx, providerName, model, exclude)
		if serr != nil || sibling == nil {
			if g.Logger != nil {
				g.Logger.Debug("lru pick billing-exhausted, no healthy sibling; target filter will decide",
					"provider", providerName, "model", model, "account", selected.ID)
			}
			break
		}
		if g.Logger != nil {
			g.Logger.Debug("lru pick billing-exhausted, using healthy sibling",
				"provider", providerName, "model", model, "from_account", selected.ID, "to_account", sibling.ID)
		}
		selected = sibling
	}
	return selected
}

// selectPreferredAccountKey resolves a specific account pinned by a sticky
// session. The credential is returned only when the account is not
// billing-exhausted (checked before the pool touch so a rejected account does
// not get its LastUsed — and LRU position — bumped) and healthy for the model
// (present, active, not cooling, not model-locked — enforced by
// AccountPool.SelectAccountByID). Misses are logged at Debug and silently let
// the caller fall back to the LRU path; no account-selection metric is
// recorded on the miss itself so the fallback's own outcome stays accurate.
// Successful resolutions are recorded with the distinct "selected_preferred"
// status so sticky pin health is observable separately from LRU hits.
func (g *NenyaGateway) selectPreferredAccountKey(ctx context.Context, providerName, model, accountID string) (string, string, bool) {
	if g.AccountManager == nil || accountID == "" {
		return "", "", false
	}
	if g.BillingTracker != nil && g.BillingTracker.IsExhausted(providerName, accountID) {
		return "", "", false
	}
	selected, err := g.AccountManager.SelectAccountByID(ctx, providerName, model, accountID)
	if err != nil || selected == nil {
		if g.Logger != nil {
			attrs := []any{"provider", providerName, "model", model, "account", accountID}
			if err != nil {
				attrs = append(attrs, "err", err)
			}
			g.Logger.Debug("sticky preferred account unavailable, falling back to LRU", attrs...)
		}
		return "", "", false
	}
	if g.Metrics != nil {
		g.Metrics.RecordAccountSelection(providerName, "selected_preferred")
	}
	return selected.Credential, selected.ID, true
}

// GetProviderAPIKeyForModel returns an API key for the given provider and model.
// It checks the multi-account pool first (selecting the least-recently-used account),
// then falls back to the legacy single-key path.
// Returns the key, the selected account name (empty if not using multi-account), and
// whether a key was found.
func (g *NenyaGateway) GetProviderAPIKeyForModel(ctx context.Context, providerName, model string) ([]byte, string, bool) {
	// A configured exchanged key serves the exchanged token or REFUSES —
	// never an account's subject credential (GHSA-vjv9); exchange state
	// shadows account selection too (issue d2e00e40): accounts hold only
	// the subject credential, which must never be injected directly.
	if tok, found, configured := g.exchangeReg.exchangeTokenFor(providerName); configured {
		return tok, "", found
	}
	if g.AccountManager != nil {
		if key, accountID, ok := g.selectAccountKey(ctx, providerName, model); ok {
			return key, accountID, true
		}
	}
	key, ok := g.GetProviderAPIKey(providerName)
	return key, "", ok
}

func (g *NenyaGateway) GetProvidersMap() map[string]*config.Provider {
	return g.Providers
}

// SelectCredentialForModel satisfies the routing.AccountSelector interface.
func (g *NenyaGateway) SelectCredentialForModel(ctx context.Context, provider, model string) (string, string, bool) {
	key, accountID, ok := g.GetProviderAPIKeyForModel(ctx, provider, model)
	return string(key), accountID, ok
}

// SelectCredentialForPreferredAccount satisfies the
// routing.PreferredAccountSelector interface: it resolves the credential of a
// sticky session's pinned account, or reports not-ok when the account is
// absent, unhealthy, or billing-exhausted so the caller falls back to LRU.
func (g *NenyaGateway) SelectCredentialForPreferredAccount(ctx context.Context, provider, model, preferredAccountID string) (string, string, bool) {
	return g.selectPreferredAccountKey(ctx, provider, model, preferredAccountID)
}

// ListAccountIDs satisfies the billing.AccountLister interface.
func (g *NenyaGateway) ListAccountIDs(ctx context.Context, provider string) []string {
	if g.AccountManager == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	pool, err := g.AccountManager.GetPool(ctx, provider)
	if err != nil {
		return nil
	}
	return pool.ListAccountIDs(ctx)
}

func (g *NenyaGateway) ProviderHasAPIKey(providerName string) bool {
	if g.SecureMem != nil {
		g.tokMu.RLock()
		_, ok := g.ProviderKeyTokens[providerName]
		g.tokMu.RUnlock()
		if ok {
			return true
		}
	}
	if provider, ok := g.Providers[providerName]; ok {
		return provider.APIKey != "" || provider.AuthStyle == config.AuthStyleNone
	}
	return false
}

func (g *NenyaGateway) ExtractQuotaFromResponseHeaders(ctx context.Context, provider, accountName string, headers http.Header) {
	p, ok := g.Providers[provider]
	if !ok || p.Billing == nil {
		return
	}
	if p.Billing.QuotaSource != "headers" || p.Billing.QuotaExtraction == nil {
		return
	}
	info, err := billing.ExtractQuotaFromHeaders(ctx, headers, billing.QuotaExtractionConfig{
		Mode:            string(p.Billing.QuotaExtraction.Mode),
		RemainingHeader: p.Billing.QuotaExtraction.RemainingHeader,
		LimitHeader:     p.Billing.QuotaExtraction.LimitHeader,
		ResetHeader:     p.Billing.QuotaExtraction.ResetHeader,
	}, g.Logger)
	if err == nil && info != nil && info.BalanceUSD <= 0 && g.BillingTracker != nil {
		g.BillingTracker.MarkExhausted(ctx, provider, accountName, "quota exhausted via response headers")
	}
}

// windowSummaryCacheSize resolves the summary-cache bound from config,
// defaulting to 512 lineages when unset or non-positive.
func windowSummaryCacheSize(cfg config.Config) int {
	if cfg.Window.SummaryCacheSize != nil && *cfg.Window.SummaryCacheSize > 0 {
		return *cfg.Window.SummaryCacheSize
	}
	return 512
}
