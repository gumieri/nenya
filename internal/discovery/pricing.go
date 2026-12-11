package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/nenya/internal/netutil"
)

// PricingEntry is the effective pricing for a model in the discovery catalog.
//
// InputCostPer1M/OutputCostPer1M are the standard (off-peak) baseline rates.
// PeakInputCostPer1M/PeakOutputCostPer1M are the peak-window rates; zero means
// no peak window. CachedInputCostPer1M is the discounted cache-read input rate;
// zero means cache reads bill at the window input rate. See docs/COST_MODEL.md.
type PricingEntry struct {
	InputCostPer1M       float64 `json:"input_cost_per_1m"`
	OutputCostPer1M      float64 `json:"output_cost_per_1m"`
	PeakInputCostPer1M   float64 `json:"peak_input_cost_per_1m,omitempty"`
	PeakOutputCostPer1M  float64 `json:"peak_output_cost_per_1m,omitempty"`
	CachedInputCostPer1M float64 `json:"cached_input_cost_per_1m,omitempty"`
	// CacheWriteCostPer1M is the premium rate for tokens WRITTEN to the
	// provider cache (Anthropic cache_creation: ~1.25x base input for the
	// 5m TTL, 2x for 1h; DeepSeek bills writes at the miss price). When 0
	// (unset), writes bill at the standard input rate — the documented
	// fallback (NENYA-163).
	CacheWriteCostPer1M float64 `json:"cache_write_cost_per_1m,omitempty"`
	// CacheWrite1hCostPer1M is the 1h-TTL cache-write rate (47a3eff0;
	// Anthropic publishes the 1h TTL at 2x base input — 1.6x the 5m
	// write rate, which sits at 1.25x). When 0 (unset), 1h writes derive:
	// 1.6x a DECLARED write rate, or 2x the input rate when the card
	// declared no write rate.
	CacheWrite1hCostPer1M float64 `json:"cache_write_1h_cost_per_1m,omitempty"`
	Currency              string  `json:"currency"`
}

// IsZero reports whether no rate is set (a peak-only/cached-only entry is not
// zero).
func (p PricingEntry) IsZero() bool {
	return p.InputCostPer1M == 0 && p.OutputCostPer1M == 0 &&
		p.PeakInputCostPer1M == 0 && p.PeakOutputCostPer1M == 0 &&
		p.CachedInputCostPer1M == 0 && p.CacheWriteCostPer1M == 0 &&
		p.CacheWrite1hCostPer1M == 0
}

// HasPeak reports whether the entry declares a peak-window rate.
func (p PricingEntry) HasPeak() bool {
	return p.PeakInputCostPer1M != 0 || p.PeakOutputCostPer1M != 0
}

// HasStandardRate reports whether a usable standard (off-peak) baseline rate is
// set. Peak-only entries are non-zero but have no standard rate, so callers
// that price with the standard pair (Peak unset) must gate on this —
// otherwise a peak-only entry would silently price at $0.
func (p PricingEntry) HasStandardRate() bool {
	return p.InputCostPer1M != 0 || p.OutputCostPer1M != 0
}

// PricingUsage describes the token counts and rate window for one cost
// computation. Peak selects the peak pair when the entry declares one;
// CachedInput is the subset of Input billed at the cached-input rate.
type PricingUsage struct {
	Input       int64
	CachedInput int64
	// CacheWriteInput counts tokens written to the provider cache this
	// request (a subset of Input, disjoint from CachedInput reads). Priced
	// at CacheWriteCostPer1M when the card declares one, else the input
	// rate (NENYA-163). When the provider reports the per-TTL breakdown,
	// this is the 5m-TTL subset and CacheWrite1hInput carries the rest;
	// without a breakdown it is the whole write (legacy: all writes at
	// the 5m rate).
	CacheWriteInput int64
	// CacheWrite1hInput is the 1h-TTL subset of the write tokens (the
	// Anthropic ephemeral_1h bucket, NENYA-310). Priced at
	// CacheWrite1hCostPer1M (explicit, or derived per resolveRates:
	// 1.6x a declared write rate, else 2x input).
	CacheWrite1hInput int64
	Output            int64
	Peak              bool
}

// CalculateCost estimates the USD cost of a request. The window (usage.Peak)
// selects the peak pair when the entry declares one — per dimension, so a
// half-declared peak pair prices the missing side at the standard rate rather
// than $0. CachedInput is billed at CachedInputCostPer1M when set, else at the
// window input rate; the remaining Input is billed at the window input rate;
// Output at the window output rate. The 1h-TTL write subset bills at the
// 1h rate (explicit, or derived per resolveRates). Token counts are clamped
// non-negative and CachedInput is clamped to Input; rates are clamped
// non-negative (a NaN rate from an unvalidated feed contributes nothing).
// See docs/COST_MODEL.md.
func (p PricingEntry) CalculateCost(usage PricingUsage) float64 {
	rates := p.resolveRates(usage.Peak)
	tokens := normalizePricingTokens(usage)
	return (float64(tokens.cached)*rates.cached +
		float64(tokens.written)*rates.write +
		float64(tokens.written1h)*rates.write1h +
		float64(tokens.uncached)*rates.input +
		float64(tokens.output)*rates.output) / 1_000_000
}

// pricingRates is the rate set for one cost computation: every dimension
// resolved (peak applied, fallbacks filled, non-positive clamped to 0).
type pricingRates struct {
	input   float64
	output  float64
	cached  float64
	write   float64
	write1h float64
}

// resolveRates applies the peak-window selection and the documented
// fallbacks: reads without a card rate bill at input; writes without a card
// rate bill at input too (NENYA-163); the 1h write rate derives (1.6x a
// declared 5m rate, else 2x input). Non-positive rates clamp to 0 (NaN
// fails the > test, so it clamps too).
func (p PricingEntry) resolveRates(peak bool) pricingRates {
	inRate, outRate := p.InputCostPer1M, p.OutputCostPer1M
	if peak && p.HasPeak() {
		if p.PeakInputCostPer1M > 0 {
			inRate = p.PeakInputCostPer1M
		}
		if p.PeakOutputCostPer1M > 0 {
			outRate = p.PeakOutputCostPer1M
		}
	}
	cachedRate := p.CachedInputCostPer1M
	if cachedRate == 0 {
		cachedRate = inRate
	}
	writeRate := p.CacheWriteCostPer1M
	writeDeclared := writeRate > 0
	if writeRate == 0 {
		// Documented fallback (NENYA-163): a card without a cache-write
		// rate bills writes at the standard input rate.
		writeRate = inRate
	}
	// The 1h rate (47a3eff0): explicit when the card declares one.
	// Derived (when not) from the published Anthropic pricing: the 1h
	// TTL bills at 2x base input, and a DECLARED 5m write rate sits at
	// 1.25x — so 1h = 1.6x the declared 5m rate, or 2x the input rate
	// when the card declared no write rate.
	write1hRate := p.CacheWrite1hCostPer1M
	if write1hRate == 0 {
		if writeDeclared {
			write1hRate = 1.6 * writeRate
		} else {
			write1hRate = 2 * writeRate
		}
	}
	if !(inRate > 0) {
		inRate = 0
	}
	if !(outRate > 0) {
		outRate = 0
	}
	if !(cachedRate > 0) {
		cachedRate = 0
	}
	if !(writeRate > 0) {
		writeRate = 0
	}
	if !(write1hRate > 0) {
		write1hRate = 0
	}
	return pricingRates{input: inRate, output: outRate, cached: cachedRate, write: writeRate, write1h: write1hRate}
}

// pricingTokens is the non-negative, disjoint token split one cost
// computation bills: reads, 5m writes, 1h writes, and the remainder
// of the input.
type pricingTokens struct {
	cached    int64
	written   int64
	written1h int64
	uncached  int64
	output    int64
}

// normalizePricingTokens clamps the usage to non-negative disjoint subsets:
// reads cap at the input, writes cap at what the reads left, and the 1h
// subset caps at what both left (writes, reads, and the TTL split are
// disjoint subsets of the same total input, NENYA-163 + 47a3eff0).
func normalizePricingTokens(usage PricingUsage) pricingTokens {
	input := max64(usage.Input, 0)
	cached := min64(usage.CachedInput, input)
	cached = max64(cached, 0)
	written := min64(usage.CacheWriteInput, input-cached)
	written = max64(written, 0)
	// The 1h subset caps at what the 5m writes left: the TTL split and
	// the write total must stay disjoint subsets of the same input.
	written1h := min64(usage.CacheWrite1hInput, input-cached-written)
	written1h = max64(written1h, 0)
	return pricingTokens{
		cached:    cached,
		written:   written,
		written1h: written1h,
		uncached:  input - cached - written - written1h,
		output:    max64(usage.Output, 0),
	}
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// PricingSource is an interface for pricing data sources. It is reserved for future
// use in implementing a pricing chain for more flexible pricing resolution.
// Currently not integrated into the main discovery flow, and has no
// implementations yet.
type PricingSource interface {
	GetPricing(ctx context.Context, modelID string) (PricingEntry, bool)
}

type openRouterPricing struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
}

type openRouterModel struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Pricing openRouterPricing `json:"pricing"`
}

type openRouterModelsResponse struct {
	Data []openRouterModel `json:"data"`
}

type PricingFetcher struct {
	client  *http.Client
	baseURL string
	logger  *slog.Logger
}

// NewPricingFetcher creates the OpenRouter pricing fetcher. client is the
// gateway's fleet-policy HTTP client (NENYA-137); nil falls back to a
// TLS-floored client with environment proxying.
func NewPricingFetcher(logger *slog.Logger, client *http.Client) *PricingFetcher {
	if client == nil || client.Transport == nil {
		transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
		netutil.ApplyTransportSecurity(transport)
		client = &http.Client{Timeout: 15 * time.Second, Transport: transport}
	}
	return &PricingFetcher{
		client: &http.Client{
			Timeout:   15 * time.Second,
			Transport: client.Transport,
		},
		baseURL: "https://openrouter.ai/api/v1",
		logger:  logger,
	}
}

func (pf *PricingFetcher) FetchOpenRouterPricing(ctx context.Context) (map[string]PricingEntry, error) {
	var resp *http.Response
	var fetchErr error

	maxAttempts := 3
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, pf.baseURL+"/models", nil)
		if err != nil {
			return nil, fmt.Errorf("creating request: %w", err)
		}

		resp, fetchErr = pf.client.Do(req)
		if fetchErr == nil {
			break
		}

		if attempt < maxAttempts {
			select {
			case <-time.After(time.Second):
			case <-ctx.Done():
				return nil, fmt.Errorf("fetch canceled: %w", ctx.Err())
			}
		}
	}

	if fetchErr != nil {
		return nil, fmt.Errorf("fetching models: %w", fetchErr)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("reading response body: %w", err)
	}

	var modelsResp openRouterModelsResponse
	if err := json.Unmarshal(body, &modelsResp); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}

	pricing := make(map[string]PricingEntry, len(modelsResp.Data))
	for _, m := range modelsResp.Data {
		var inputCost, outputCost float64
		if _, err := fmt.Sscanf(m.Pricing.Prompt, "%f", &inputCost); err != nil {
			continue
		}
		if _, err := fmt.Sscanf(m.Pricing.Completion, "%f", &outputCost); err != nil {
			continue
		}

		inputPer1M := inputCost * 1_000_000
		outputPer1M := outputCost * 1_000_000

		pricing[m.ID] = PricingEntry{
			InputCostPer1M:  inputPer1M,
			OutputCostPer1M: outputPer1M,
			Currency:        "USD",
		}
	}

	pf.logger.Debug("fetched openrouter pricing", "models", len(pricing))
	return pricing, nil
}
