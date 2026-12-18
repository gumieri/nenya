package proxy

import (
	"log/slog"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/util"
)

// applyPeakDemotion applies the peak-hour routing policy (NENYA-466): a
// target whose provider sets peak_routing and whose peak_windows contain
// "now" is flagged PeakDemoted and stably moved behind every non-demoted
// target. It must run AFTER the latency reorder (the sorter cannot undo
// the partition) and BEFORE sticky routing (the sticky router then sees
// the final order and never promotes a demoted target).
//
// Caller-funded (BYOK) requests stand down entirely, like every other
// money guard: the shared account's peak avoidance is not the caller's
// concern and the built order is used as-is (NENYA-195/208 convention).
//
// "deprioritize" and "off" both demote here — the ordering layer is
// shared; the two modes diverge only at dispatch time (the Phase 003
// guard sweeps the demoted tail for "off" before anything else). Outside
// every window the function is a no-op and returns the input slice.
func applyPeakDemotion(targets []routing.UpstreamTarget, gw *gateway.NenyaGateway, now time.Time, byok bool) []routing.UpstreamTarget {
	if byok || len(targets) == 0 {
		return targets
	}
	active := make([]routing.UpstreamTarget, 0, len(targets))
	var demoted []routing.UpstreamTarget
	var demotedProviders []string
	for _, t := range targets {
		if !targetPeakDemoted(t, gw, now) {
			active = append(active, t)
			continue
		}
		t.PeakDemoted = true
		demoted = append(demoted, t)
		demotedProviders = appendUniqueProvider(demotedProviders, t.Provider)
	}
	if len(demoted) == 0 {
		return targets
	}
	gw.Logger.Debug("peak-hour demotion reordered targets",
		"demoted", len(demoted), "active", len(active),
		"providers", util.JoinBackticks(demotedProviders))
	return append(active, demoted...)
}

// targetPeakDemoted reports whether the request instant falls inside the
// target provider's peak window while a peak_routing policy is set. A
// provider without a policy, without windows, or unknown to the provider
// map is never demoted.
func targetPeakDemoted(t routing.UpstreamTarget, gw *gateway.NenyaGateway, now time.Time) bool {
	prov := gw.Providers[t.Provider]
	if prov == nil || prov.PeakRouting == "" || len(prov.PeakWindows) == 0 {
		return false
	}
	return prov.IsPeakAt(now)
}

// appendUniqueProvider appends name when it is not already present — the
// demotion debug log names each provider once regardless of how many of
// its targets were demoted.
func appendUniqueProvider(names []string, name string) []string {
	for _, n := range names {
		if n == name {
			return names
		}
	}
	return append(names, name)
}

// peakDispatchSkip applies the dispatch-time guard for peak_routing="off"
// (NENYA-467): while "now" is inside a peak window the provider's targets
// are never dispatched — the sweep moves on to the next target. It runs in
// checkPreDispatchGuards AFTER the rate limiter (gateway capacity still
// applies) and BEFORE the max-cost guard, so a refused target never pays
// for a cost catalog lookup; running before breakerGate also means it
// never consumes a half-open probe slot (CB.Allow is not a pure
// predicate). BYOK dispatches stand down like every other money guard.
// "deprioritize" never dispatch-blocks: Phase 002 already ordered it last.
func peakDispatchSkip(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget, now time.Time) *upstreamAction {
	prov := gw.Providers[target.Provider]
	if prov == nil || prov.PeakRouting != config.PeakRoutingOff || target.BYOK || len(prov.PeakWindows) == 0 {
		return nil
	}
	if !prov.IsPeakAt(now) {
		return nil
	}
	logAttrs := []any{"provider", target.Provider}
	if end, ok := prov.PeakWindowEnd(now); ok {
		logAttrs = append(logAttrs, "window_end", end.UTC().Format(time.RFC3339))
	}
	ctxLogger.Warn("target skipped: inside a peak routing window", logAttrs...)
	gw.Metrics.RecordPeakRouting(target.Provider, "skipped")
	// Retryable stays false on purpose: handleActionResult folds a truthy
	// Retryable into upstreamReached (retry.go), which would make an
	// all-peak-skipped sweep look upstream-reached and mask the dedicated
	// exhaustion response. Skips advance the sweep by Kind alone, exactly
	// like the rate-limit and budget guards.
	return &upstreamAction{Kind: actionContinue, SkipReason: "peak_window"}
}
