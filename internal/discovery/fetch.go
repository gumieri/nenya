package discovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/adapter"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/util"
)

const (
	fetchTimeout    = 10 * time.Second
	maxModelsBody   = 10 << 20 // 10 MB — models list responses are small
	maxModelsPerSrc = 5000
	maxIdleConns    = 20
)

// StatusError reports a model-catalog fetch that failed at the HTTP layer:
// the endpoint answered but did not deliver a usable catalog (401/403 auth
// rejection, 404 missing endpoint, non-JSON body behind a misconfigured
// proxy, ...). Before this type existed, every non-200 response was logged
// at Debug and swallowed as (nil, nil), making an authentication failure
// indistinguishable from a successful but empty catalog.
type StatusError struct {
	// Status is the HTTP status code the catalog endpoint returned.
	Status int
	// Reason optionally describes why the response was rejected when the
	// status alone is not the story (e.g. a 200 carrying a non-JSON body).
	Reason string
}

// Error implements the error interface.
func (e *StatusError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("model catalog endpoint returned %s (status %d)", e.Reason, e.Status)
	}
	return fmt.Sprintf("model catalog endpoint returned status %d", e.Status)
}

// StatusCode exposes the HTTP status so metrics and logs can classify the
// failure without importing this package (structural interface).
func (e *StatusError) StatusCode() int { return e.Status }

// IsAuthFailure reports whether the catalog request was rejected by
// authentication or authorization (401/403) — the operator-actionable case
// of a bad, expired, or under-scoped API key.
func (e *StatusError) IsAuthFailure() bool {
	return e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden
}

// DiscoveryFetcher fetches model catalogs from upstream providers.
type DiscoveryFetcher struct {
	// ollamaClient, when set, is used for the ollama provider's discovery
	// fetches: its policy is explicit-only (loopback-safe), unlike the
	// fleet-default client which may carry a corporate egress proxy
	// (NENYA-137).
	ollamaClient *http.Client
	client       *http.Client
	metrics      *infra.Metrics
	maxAttempts  int
	keyProvider  ProviderKeyProvider
	// exchangeConfigured, when set, reports whether a provider's credential
	// is exchange-managed (issue d2e00e40): injectAuth must then serve the
	// exchanged token or REFUSE — provider.APIKey is the subject credential
	// and is never a fallback (GHSA-vjv9).
	exchangeConfigured func(providerName string) bool
}

// ProviderKeyProvider is a callback to retrieve provider API keys.
// This allows the fetcher to obtain keys from secure memory without
// depending on the gateway directly.
type ProviderKeyProvider func(providerName string) ([]byte, bool)

// NewDiscoveryFetcher creates a DiscoveryFetcher that fetches model catalogs
// from upstream providers. maxAttempts must be >= 1 (use EffectiveMaxRetryAttempts
// from GovernanceConfig to ensure a minimum fallback of 3). client is the
// HTTP client used for catalog fetches — pass the gateway's global-policy
// client so discovery traverses the same CA bundle / egress proxy as chat
// dispatches (NENYA-137); nil falls back to a plain TLS-floored client.
func NewDiscoveryFetcher(maxAttempts int, client *http.Client) *DiscoveryFetcher {
	if client == nil {
		transport := &http.Transport{
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 5 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: fetchTimeout,
			IdleConnTimeout:       10 * time.Second,
			MaxIdleConns:          maxIdleConns,
			MaxIdleConnsPerHost:   2,
			Proxy:                 http.ProxyFromEnvironment,
		}
		netutil.ApplyTransportSecurity(transport)
		client = &http.Client{Transport: transport}
	}
	return &DiscoveryFetcher{
		maxAttempts: maxAttempts,
		client:      client,
	}
}

// WithOllamaClient sets the client used for the ollama provider's
// discovery fetches: its network policy is explicit-only (loopback-safe),
// unlike the fleet-default client which may carry a corporate egress proxy.
func (df *DiscoveryFetcher) WithOllamaClient(client *http.Client) *DiscoveryFetcher {
	df.ollamaClient = client
	return df
}

func (df *DiscoveryFetcher) WithMetrics(m *infra.Metrics) *DiscoveryFetcher {
	df.metrics = m
	return df
}

func (df *DiscoveryFetcher) WithKeyProvider(kp ProviderKeyProvider) *DiscoveryFetcher {
	df.keyProvider = kp
	return df
}

// WithExchangeConfigured sets the predicate injectAuth consults to forbid
// the static-key fallback for exchange-managed credentials (issue d2e00e40):
// for a configured provider the injected value must be the exchanged token
// or the fetch must refuse — never the provider_keys subject.
func (df *DiscoveryFetcher) WithExchangeConfigured(f func(providerName string) bool) *DiscoveryFetcher {
	df.exchangeConfigured = f
	return df
}

// clientFor selects the HTTP client for a provider's discovery fetch: the
// ollama client (explicit-only policy, loopback-safe) for Ollama engines —
// matched by registry name or api_format like the runtime transport policy —
// and the fleet-policy client for everything else.
func (df *DiscoveryFetcher) clientFor(providerName string, provider *config.Provider) *http.Client {
	if df.ollamaClient != nil && (strings.EqualFold(providerName, "ollama") || strings.EqualFold(provider.ApiFormat, "ollama")) {
		return df.ollamaClient
	}
	return df.client
}

func (df *DiscoveryFetcher) FetchAll(ctx context.Context, providers map[string]*config.Provider, logger *slog.Logger) *ModelCatalog {
	catalog := NewModelCatalog()

	type fetchResult struct {
		provider string
		models   []DiscoveredModel
		err      error
	}

	results := make(chan fetchResult, len(providers))

	var wg sync.WaitGroup
	for name, p := range providers {
		if p == nil {
			continue
		}
		hasKey := false
		if df.keyProvider != nil {
			if keyBytes, ok := df.keyProvider(name); ok {
				hasKey = len(keyBytes) > 0
			}
		}
		// Exchange-configured keys are ATTEMPTED even when the token has
		// not seeded yet (review round 2, MAJOR-1): the seed may land
		// mid-run, and an absent token surfaces as a visible injectAuth
		// refusal — never a silent skip of a configured provider.
		exchangeKey := df.exchangeConfigured != nil && df.exchangeConfigured(name)
		if !hasKey && !exchangeKey && p.AuthStyle != config.AuthStyleNone {
			logger.Debug("skipping model discovery: no API key", "provider", name)
			continue
		}
		wg.Add(1)
		go func(providerName string, provider *config.Provider, client *http.Client) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in model discovery goroutine", "provider", providerName, "err", r)
				}
			}()
			models, err := df.fetchProviderModels(ctx, providerName, provider, client, logger)
			results <- fetchResult{
				provider: providerName,
				models:   models,
				err:      err,
			}
		}(name, p, df.clientFor(name, p))
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	for result := range results {
		if result.err != nil {
			logger.Warn("model discovery failed", "provider", result.provider, "err", result.err)
		}
		if df.metrics != nil {
			df.metrics.RecordModelDiscovery(result.provider, result.err)
		}
		if result.err != nil {
			continue
		}
		for _, m := range result.models {
			catalog.Add(m)
		}
		logger.Info("discovered models", "provider", result.provider, "count", len(result.models))
	}

	logDiscoveredModels(ctx, logger, catalog)

	catalog.UpdateFetchedAt(time.Now())
	return catalog
}

func logDiscoveredModels(ctx context.Context, logger *slog.Logger, catalog *ModelCatalog) {
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	var providerSummary []string
	for provider, ids := range catalog.providers {
		providerSummary = append(providerSummary, fmt.Sprintf("%s:%d", provider, len(ids)))
	}
	sort.Strings(providerSummary)

	var allModels []string
	for _, m := range catalog.AllModels() {
		meta := buildCapabilityMetadata(m.Metadata)
		pricing := "false"
		if m.Pricing != nil {
			pricing = fmt.Sprintf("%.2f/%.2f", m.Pricing.InputCostPer1M, m.Pricing.OutputCostPer1M)
			if m.Pricing.HasPeak() {
				pricing += fmt.Sprintf(" peak=%.2f/%.2f", m.Pricing.PeakInputCostPer1M, m.Pricing.PeakOutputCostPer1M)
			}
			if m.Pricing.CachedInputCostPer1M != 0 {
				pricing += fmt.Sprintf(" cached_in=%.2f", m.Pricing.CachedInputCostPer1M)
			}
		}
		allModels = append(allModels, fmt.Sprintf("%s/%s ctx=%d out=%d caps=%s pricing=%s",
			m.Provider, m.ID, m.MaxContext, m.MaxOutput, meta, pricing))
	}
	sort.Strings(allModels)
	logger.Debug("discovery catalog", "providers", providerSummary, "models", allModels)
}

// buildCapabilityMetadata constructs a comma-separated string of model capabilities
// from the metadata. Returns empty string if metadata is nil.
func buildCapabilityMetadata(meta *ModelMetadata) string {
	if meta == nil {
		return ""
	}
	var caps []string
	if meta.SupportsVision {
		caps = append(caps, "vision")
	}
	if meta.SupportsToolCalls {
		caps = append(caps, "tools")
	}
	if meta.SupportsReasoning {
		caps = append(caps, "reasoning")
	}
	if meta.SupportsContentArrays {
		caps = append(caps, "content_arrays")
	}
	if meta.SupportsStreamOptions {
		caps = append(caps, "stream_options")
	}
	if meta.SupportsAutoToolChoice {
		caps = append(caps, "auto_tool_choice")
	}
	if meta.SupportsAudio {
		caps = append(caps, "audio")
	}
	return strings.Join(caps, ",")
}

func (df *DiscoveryFetcher) enrichOllama(ctx context.Context, baseURL string, models []DiscoveredModel, client *http.Client, logger *slog.Logger) []DiscoveredModel {
	start := time.Now()
	enriched, err := enrichOllamaModels(ctx, baseURL, models, client, logger)
	if err != nil {
		if df.metrics != nil {
			df.metrics.RecordOllamaEnrichment("failed")
		}
		logger.Warn("Ollama model enrichment failed, using basic model list", "err", err)
		return models
	}
	if df.metrics != nil {
		df.metrics.RecordOllamaEnrichment("success")
		df.metrics.RecordOllamaEnrichmentDuration(time.Since(start))
	}
	return enriched
}

func (df *DiscoveryFetcher) fetchProviderModels(ctx context.Context, providerName string, provider *config.Provider, client *http.Client, logger *slog.Logger) ([]DiscoveredModel, error) {
	if client == nil {
		client = df.client
	}
	endpoint := GetModelsEndpoint(provider.URL, providerName)
	if endpoint == "" {
		logger.Debug("no models endpoint for provider", "provider", providerName)
		return nil, nil
	}

	providerCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	resp, err := df.fetchWithRetry(providerCtx, client, "GET", endpoint, provider)
	if err != nil {
		return nil, fmt.Errorf("discovery fetch: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Status: resp.StatusCode}
	}

	ct := resp.Header.Get("Content-Type")
	if ct != "" && !strings.HasPrefix(ct, "application/json") {
		return nil, &StatusError{Status: resp.StatusCode, Reason: "a non-JSON body (unexpected content type " + ct + ")"}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
	if err != nil {
		return nil, fmt.Errorf("discovery read body: %w", err)
	}

	models, err := ParseModelsResponse(body, providerName, logger)
	if err != nil {
		return nil, fmt.Errorf("discovery parse: %w", err)
	}

	models = filterDiscoveredModels(models, provider, logger)
	// Drop non-chat models (e.g. TypeSafe Jev System One decision models) as
	// early as possible so they never enter the catalog, counting each drop so
	// the classification is observable (NENYA-180).
	models = filterNonChatModels(models, provider, logger, df.metrics)
	models = backfillStaticModels(models, providerName, provider, logger)

	if strings.EqualFold(providerName, "ollama") || strings.EqualFold(provider.ApiFormat, "ollama") {
		models = df.enrichOllama(ctx, provider.URL, models, client, logger)
	}

	if len(models) > maxModelsPerSrc {
		models = models[:maxModelsPerSrc]
		logger.Warn("truncated models list", "provider", providerName, "limit", maxModelsPerSrc)
	}

	return models, nil
}

// filterDiscoveredModels drops discovered models not permitted by the
// provider's allowed_models allowlist.
func filterDiscoveredModels(models []DiscoveredModel, provider *config.Provider, logger *slog.Logger) []DiscoveredModel {
	filtered := make([]DiscoveredModel, 0, len(models))
	for _, m := range models {
		if !provider.AllowsModel(m.ID) {
			logger.Debug("discovery filtered model by allowed_models", "provider", provider.Name, "model", m.ID)
			continue
		}
		filtered = append(filtered, m)
	}
	return filtered
}

// filterNonChatModels drops models classified by the provider's
// non_chat_models patterns. Those models are served by non-chat endpoints
// (e.g. TypeSafe Jev System One decision models) and must not appear in the
// chat model catalog. Each drop is logged (Debug) and counted, so an operator
// can see the classification working — or see a decision-only model that
// reached the catalog because no provider classified it (NENYA-180). Returns
// the input slice unchanged when the provider declares no non-chat models.
func filterNonChatModels(models []DiscoveredModel, provider *config.Provider, logger *slog.Logger, metrics *infra.Metrics) []DiscoveredModel {
	if provider == nil || len(provider.NonChatModels) == 0 {
		return models
	}
	filtered := models[:0]
	dropped := 0
	for _, m := range models {
		if provider.IsNonChatModel(m.ID) {
			logger.Debug("discovery dropped a non-chat model", "provider", provider.Name, "model", m.ID)
			dropped++
			continue
		}
		filtered = append(filtered, m)
	}
	if metrics != nil {
		metrics.RecordNonChatModelsDropped(provider.Name, dropped)
	}
	return filtered
}

// backfillStaticModels re-adds statically-registered models for the provider
// that the /v1/models endpoint did not advertise, so an allowlist configured
// with trusted models still exposes them even when discovery omits them.
// Backfilled metadata comes from InferCapabilities, overlaid with the static
// entry's metadata (score bonus, explicit capabilities, pricing) and its
// thinking configuration.
func backfillStaticModels(models []DiscoveredModel, providerName string, provider *config.Provider, logger *slog.Logger) []DiscoveredModel {
	if len(provider.AllowedModels) == 0 {
		return models
	}
	fetchedIDs := make(map[string]bool, len(models))
	for _, m := range models {
		fetchedIDs[m.ID] = true
	}
	for modelID, entry := range config.ModelRegistry {
		if entry.Provider != providerName {
			continue
		}
		if fetchedIDs[modelID] {
			continue
		}
		if !provider.AllowsModel(modelID) {
			continue
		}
		if provider.IsNonChatModel(modelID) {
			// A static entry the classification marks decision-only must not
			// re-enter the catalog through the backfill: it would be dropped
			// again by the catalog merge and counted twice (NENYA-180).
			logger.Debug("discovery skipped a static non-chat model", "provider", providerName, "model", modelID)
			continue
		}
		logger.Debug("discovery backfilled static model", "provider", providerName, "model", modelID)
		metadata := InferCapabilities(modelID)
		if metadata == nil {
			metadata = &ModelMetadata{}
		}
		if entry.Thinking.HasThinking() {
			metadata.SupportsReasoning = true
		}
		metadata = applyStaticEntryMetadata(metadata, entry)
		models = append(models, DiscoveredModel{
			ID:         modelID,
			Provider:   providerName,
			Format:     entry.Format,
			MaxContext: entry.MaxContext,
			MaxOutput:  entry.MaxOutput,
			OwnedBy:    "nenya",
			Metadata:   metadata,
			Pricing:    pricingEntryFromOverride(entry.Pricing),
		})
	}
	return models
}

// fetchWithRetry executes the HTTP request with retries and records retry
// metrics. The request is REBUILT per attempt (NENYA-332): reusing one
// *http.Request is benign for bodiless GETs but latent for bodied callers —
// a transport consumes the body on attempt 1, so attempt 2 would send an
// empty body. Callers pass the method/endpoint/auth inputs; the closure
// re-injects auth on the fresh request every attempt.
func (df *DiscoveryFetcher) fetchWithRetry(ctx context.Context, client *http.Client, method, endpoint string, provider *config.Provider) (*http.Response, error) {
	maxAttempts := df.maxAttempts
	if provider.MaxRetryAttempts > 0 {
		maxAttempts = provider.MaxRetryAttempts
	}

	providerName := provider.Name
	attempt := 0
	return util.DoWithRetryResp(ctx, maxAttempts, func() (*http.Response, error) {
		attempt++
		req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
		if err != nil {
			return nil, &util.PermanentError{Err: fmt.Errorf("discovery request: %w", err)}
		}
		if err := injectAuth(req, providerName, provider, df); err != nil {
			return nil, &util.PermanentError{Err: fmt.Errorf("discovery auth: %w", err)}
		}
		resp, fetchErr := client.Do(req)
		if fetchErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			if attempt > 1 && df.metrics != nil {
				df.metrics.RecordRetry("model_discovery", providerName, fetchErr)
			}
			return nil, fetchErr
		}
		if resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			if attempt > 1 && df.metrics != nil {
				df.metrics.RecordRetry("model_discovery", providerName, fmt.Errorf("upstream error: %d", resp.StatusCode))
			}
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		return resp, nil
	})
}

func injectAuth(req *http.Request, providerName string, provider *config.Provider, df *DiscoveryFetcher) error {
	a := adapter.ForProviderWithAuth(providerName, provider.AuthStyle)
	if a == nil {
		return nil
	}
	if df != nil && df.exchangeConfigured != nil && df.exchangeConfigured(providerName) {
		// GHSA-vjv9 guard (issue d2e00e40): for an exchange-configured key
		// provider.APIKey is the SUBJECT credential — never a fallback.
		// Serve the exchanged token or refuse: fetchWithRetry wraps this
		// refusal as a PermanentError, aborting the fetch instead of
		// sending an unauthenticated or subject-bearing request.
		if df.keyProvider != nil {
			if keyBytes, ok := df.keyProvider(providerName); ok {
				return a.InjectAuth(req, string(keyBytes))
			}
		}
		return fmt.Errorf("exchanged credential unavailable for provider %q: refusing discovery auth (subject fallback forbidden)", providerName)
	}
	if df != nil && df.keyProvider != nil {
		if keyBytes, ok := df.keyProvider(providerName); ok {
			return a.InjectAuth(req, string(keyBytes))
		}
	}
	return a.InjectAuth(req, provider.APIKey)
}

const ollamaEnrichConcurrency = 5
const ollamaShowTimeout = 10 * time.Second

type ollamaShowResult struct {
	modelName    string
	maxCtx       int
	caps         []Capability
	serviceKinds []string
	err          error
}

func enrichSingleOllamaModel(ctx context.Context, modelName, showEndpoint string, client *http.Client) ollamaShowResult {
	res := ollamaShowResult{modelName: modelName}
	body, _ := json.Marshal(map[string]string{"name": modelName})
	showCtx, cancel := context.WithTimeout(ctx, ollamaShowTimeout)
	defer cancel()
	req, reqErr := http.NewRequestWithContext(showCtx, http.MethodPost, showEndpoint, bytes.NewReader(body))
	if reqErr != nil {
		res.err = reqErr
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	resp, doErr := client.Do(req)
	if doErr != nil {
		res.err = doErr
		return res
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
	_ = resp.Body.Close()
	if readErr != nil {
		res.err = readErr
		return res
	}
	if resp.StatusCode != http.StatusOK {
		res.err = fmt.Errorf("ollama /api/show returned status %d", resp.StatusCode)
		return res
	}
	var showResp OllamaShowResponse
	if jsonErr := json.Unmarshal(respBody, &showResp); jsonErr != nil {
		res.err = fmt.Errorf("ollama /api/show parse: %w", jsonErr)
		return res
	}
	res.maxCtx = extractContextLength(showResp.ModelInfo)
	res.caps = mapOllamaCaps(showResp.Capabilities)
	hasEmbeddings := extractHasEmbeddings(showResp.ModelInfo)
	res.serviceKinds = mapOllamaServiceKinds(showResp.Capabilities, hasEmbeddings)
	return res
}

func enrichOllamaModels(ctx context.Context, baseURL string, models []DiscoveredModel, client *http.Client, logger *slog.Logger) ([]DiscoveredModel, error) {
	showEndpoint := GetOllamaShowEndpoint(baseURL)
	if showEndpoint == "" {
		// NENYA-145 + NENYA-476: redact both credential axes before
		// echoing a configured URL.
		logger.Debug("cannot build /api/show endpoint", "url", netutil.SafeURL(baseURL))
		return nil, fmt.Errorf("no /api/show endpoint for Ollama URL: %s", netutil.SafeURL(baseURL))
	}

	type job struct {
		index     int
		modelName string
	}

	jobs := make(chan job, len(models))
	resultsCh := make(chan ollamaShowResult, len(models))

	var wg sync.WaitGroup
	for w := 0; w < ollamaEnrichConcurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				res := enrichSingleOllamaModel(ctx, j.modelName, showEndpoint, client)
				resultsCh <- res
			}
		}()
	}

	for i, m := range models {
		jobs <- job{index: i, modelName: m.ID}
	}
	close(jobs)

	go func() {
		wg.Wait()
		close(resultsCh)
	}()

	modelMap := make(map[string]*DiscoveredModel)
	for i := range models {
		modelMap[models[i].ID] = &models[i]
	}

	for res := range resultsCh {
		m, ok := modelMap[res.modelName]
		if !ok {
			continue
		}
		if res.err != nil {
			logger.Debug("ollama model enrichment failed, using zero values",
				"model", res.modelName, "err", res.err)
			continue
		}
		if res.maxCtx > 0 {
			m.MaxContext = res.maxCtx
		}
		if len(res.caps) > 0 {
			if m.Metadata == nil {
				m.Metadata = &ModelMetadata{}
			}
			applyCapabilities(m.Metadata, res.caps)
		}
		if len(res.serviceKinds) > 0 {
			m.ServiceKinds = res.serviceKinds
		}
		logger.Debug("ollama model enriched",
			"model", res.modelName,
			"max_context", res.maxCtx,
			"caps", res.caps,
			"service_kinds", res.serviceKinds)
	}

	return models, nil
}
