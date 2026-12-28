package routing

import (
	"log/slog"
	"strings"

	"github.com/nenya/config"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/netutil"
	"github.com/nenya/internal/util"
)

// UpstreamTarget represents a concrete routing target with all necessary
// fields to forward a request to a specific provider/model combination.
type UpstreamTarget struct {
	URL         string
	Model       string
	Format      string
	CoolKey     string
	Provider    string
	MaxOutput   int
	MaxContext  int
	AccountName string
	Credential  string
	// Cooling indicates the target is in the cooling/cooldown section of the
	// built list: present but not eligible for promotion to targets[0] by the
	// sticky router. Sticky pin validation must exclude cooling targets.
	Cooling bool
	// PeakDemoted marks a target whose provider sets peak_routing and whose
	// peak window contains the request instant (NENYA-466). It is pure
	// ordering policy — unlike Cooling it carries no health charge and no
	// bench semantics: the sticky router never promotes a demoted target,
	// and a pinned-but-demoted target follows the lost-pin path (migrate
	// and stay) — unless the provider+model is concurrently model-locked,
	// which still holds the pin until the lock lifts. The flag is applied
	// after the latency reorder and before sticky routing.
	PeakDemoted bool
	// ReasoningEffort is the default reasoning intensity (low, medium, high, xhigh, max)
	// from agent config, used if the client didn't specify one.
	ReasoningEffort string
	// BYOK marks a target whose credential is the CALLER's own (NENYA-195),
	// not the gateway's shared account key. Such a request must never write
	// the shared account's rotation or breaker state: the account did not
	// serve it, so charging it would let a caller's failures cool down (or a
	// caller's successes close) a circuit that has nothing to do with them.
	BYOK bool
	// AccountCoolKey is the precomputed NENYA-490 sibling stand-down key
	// ("account:<provider>:<hash16>", AccountCoolKeyFor at target build
	// time — NENYA-177 hot-path discipline: breakerGate consults it per
	// target per attempt). Empty when the target carries no credential;
	// consumers derive lazily when empty (pre-490 literal-built targets).
	AccountCoolKey string
	// PlanCoolKey is the precomputed plan-group stand-down key
	// ("plan:<provider>:<group>", PlanCoolKeyFor at build time). Empty when
	// the account is not a member of an operator-declared plan group.
	PlanCoolKey string
}

// LogValue implements slog.LogValuer to redact the Credential field when
// UpstreamTarget is passed to any slog logging call.
func (t UpstreamTarget) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("provider", t.Provider),
		slog.String("model", t.Model),
		slog.String("format", t.Format),
		slog.String("url", netutil.SafeURL(t.URL)),
		slog.Int("max_context", t.MaxContext),
		slog.Int("max_output", t.MaxOutput),
		slog.String("account", t.AccountName),
		slog.Bool("cooling", t.Cooling),
		slog.Bool("peak_demoted", t.PeakDemoted),
		slog.String("reasoning_effort", t.ReasoningEffort),
	)
}

// ProviderMatch holds the resolved provider details for a model,
// including format, context limits, and the provider name.
type ProviderMatch struct {
	Provider   string
	Model      string
	Format     string
	MaxContext int
	MaxOutput  int
}

// ResolveProviders returns all matching providers for a model name,
// checking the dynamic discovery catalog first, then falling back to the
// static ModelRegistry. Returns an empty slice for unknown models.
func ResolveProviders(modelName string, providers map[string]*config.Provider, catalog *discovery.ModelCatalog) []ProviderMatch {
	if providers == nil {
		return nil
	}

	if catalog != nil {
		if matches := resolveFromCatalog(modelName, providers, catalog); len(matches) > 0 {
			return matches
		}
	}

	return resolveFromRegistry(modelName, providers)
}

func resolveFromCatalog(modelName string, providers map[string]*config.Provider, catalog *discovery.ModelCatalog) []ProviderMatch {
	entries := catalog.LookupAll(modelName)
	if len(entries) == 0 {
		return nil
	}
	matches := make([]ProviderMatch, 0, len(entries))
	for _, e := range entries {
		p, ok := providers[e.Provider]
		if !ok {
			continue
		}
		if p.APIKey == "" && p.AuthStyle != config.AuthStyleNone {
			continue
		}
		matches = append(matches, ProviderMatch{
			Provider:   e.Provider,
			Model:      modelName,
			Format:     e.Format,
			MaxContext: e.MaxContext,
			MaxOutput:  e.MaxOutput,
		})
	}
	return matches
}

func resolveFromRegistry(modelName string, providers map[string]*config.Provider) []ProviderMatch {
	// Opaque IDs resolve exactly (NENYA-146): a case-folded registry hit
	// would dispatch a differently-spelled ID verbatim into a likely-400
	// instead of failing resolution.
	registryKey := modelName
	if !util.OpaqueModelID(modelName) {
		registryKey = strings.ToLower(modelName)
	}
	entry, ok := config.ModelRegistry[registryKey]
	if !ok {
		return nil
	}
	p, ok := providers[entry.Provider]
	if !ok {
		return nil
	}
	if p.APIKey == "" && p.AuthStyle != config.AuthStyleNone {
		return nil
	}
	if !p.AllowsModel(modelName) {
		return nil
	}
	return []ProviderMatch{{
		Provider:   p.Name,
		Model:      modelName,
		Format:     entry.Format,
		MaxContext: entry.MaxContext,
		MaxOutput:  entry.MaxOutput,
	}}
}

// ProviderURL selects the final endpoint URL for a given provider/model/format
// combination. Priority: agent URL > format-specific URL > provider default URL.
func ProviderURL(provider, agentURL, format string, formatURLs map[string]string, providers map[string]*config.Provider) string {
	if agentURL != "" {
		return agentURL
	}
	if format != "" && formatURLs != nil {
		if u, ok := formatURLs[format]; ok {
			return u
		}
	}
	if p, ok := providers[provider]; ok {
		return p.URL
	}
	return ""
}

// registryLimitsKey returns the key under which modelID can be found in
// config.ModelRegistry for LIMIT lookups: case-folded for plain IDs, exact
// for opaque ones (NENYA-146) — an ARN or slashed ID must not match a
// differently-cased variant, because the dispatch keeps the client's
// spelling verbatim.
func registryLimitsKey(modelID string) string {
	if util.OpaqueModelID(modelID) {
		return modelID
	}
	return strings.ToLower(modelID)
}
