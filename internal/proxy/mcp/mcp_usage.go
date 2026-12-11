package mcpproxy

import (
	"context"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/tracing"
)

// MCPCalibrationModel returns the model key for the calibration tracker:
// the response-reported model when it matches one of the chain's targets
// (the key the serving dispatch estimate was recorded under — failover
// chains may serve a different target than [0]), else the primary target's
// model, else the raw response string. A mismatched key would split each
// estimate/actual pair across two models and silently pin the ratio at 1.0.
func MCPCalibrationModel(targets []routing.UpstreamTarget, buf *bufferedSSE) string {
	if buf != nil && buf.CalibrationModel != "" {
		// Exact key: the serving target the dispatch estimate was
		// recorded under (failover chains may serve any target).
		return buf.CalibrationModel
	}
	responseModel := ""
	if buf != nil {
		responseModel = buf.Model
	}
	if responseModel != "" {
		for _, t := range targets {
			if t.Model == responseModel {
				return responseModel
			}
		}
	}
	if len(targets) > 0 && targets[0].Model != "" {
		return targets[0].Model
	}
	return responseModel
}

// UsageTotals returns the per-dimension high-water merge of every usage object
// in the buffer (NENYA-167). An Anthropic-native stream reports the input side
// on message_start and the output side on message_delta, so taking the last
// usage-bearing chunk alone would lose the input (and the calibration actual);
// for the OpenAI shape, whose usage object is cumulative, the merge is a no-op.
func (b *BufferedSSE) UsageTotals() (stream.UsageTotals, bool) {
	for _, chunk := range b.UsageChunks() {
		usage, ok := stream.UsageMapFromChunk(chunk)
		if !ok {
			continue
		}
		b.usageMerged = mergeUsageTotals(b.usageMerged, stream.NormalizeUsageTotals(usage))
		b.usageMergedSeen = true
	}
	return b.usageMerged, b.usageMergedSeen
}

// mergeUsageTotals keeps the per-dimension high-water mark, mirroring the
// streaming reader's cumulative accounting so no dimension is counted twice.
func mergeUsageTotals(acc, next stream.UsageTotals) stream.UsageTotals {
	acc.Prompt = max(acc.Prompt, next.Prompt)
	acc.Completion = max(acc.Completion, next.Completion)
	acc.CacheHit = max(acc.CacheHit, next.CacheHit)
	acc.CacheMiss = max(acc.CacheMiss, next.CacheMiss)
	acc.CacheCreation = max(acc.CacheCreation, next.CacheCreation)
	acc.CacheCreation5m = max(acc.CacheCreation5m, next.CacheCreation5m)
	acc.CacheCreation1h = max(acc.CacheCreation1h, next.CacheCreation1h)
	acc.Reasoning = max(acc.Reasoning, next.Reasoning)
	acc.Total = max(acc.Total, next.Total)
	acc.TotalReported = acc.TotalReported || next.TotalReported
	if !acc.TotalReported {
		acc.Total = acc.Prompt + acc.Completion
	}
	return acc
}

// RecordCalibrationFromBuffer feeds the NENYA-135 tracker from a buffered
// response without touching Stats (per-iteration pairing; terminal paths
// own the Stats side via recordMCPUsage).
func RecordCalibrationFromBuffer(gw *gateway.NenyaGateway, model string, buf *bufferedSSE) {
	if gw == nil || buf == nil || model == "" {
		return
	}
	totals, ok := buf.UsageTotals()
	if !ok {
		return
	}
	gw.Calibration.RecordActual(model, totals.Prompt)
}

// recordMCPIterationUsage claims one buffered MCP dispatch: every loop
// iteration is one upstream call that reached a provider, so it claims its
// Stats counters, metrics, cost and one billing request exactly once
// (NENYA-193). The per-buffer claim flag makes the terminal paths
// (recordMCPUsage) idempotent no-ops for a buffer already claimed here.
func RecordMCPIterationUsage(h Host, ctx context.Context, gw *gateway.NenyaGateway, buf *BufferedSSE, targets []routing.UpstreamTarget, agentName string) {
	if gw == nil || buf == nil || agentName == "" || buf.UsageClaimed {
		return
	}
	totals, ok := buf.UsageTotals()
	if !ok || (totals.Total <= 0 && totals.CacheCreation5m <= 0 && totals.CacheCreation1h <= 0) {
		// A TTL-only shape (no total) still claims usage (47a3eff0
		// round 1) — same boundary as the buffered/streaming gates.
		return
	}
	buf.UsageClaimed = true

	model := MCPCalibrationModel(targets, buf)
	// The serving target recorded at dispatch time is authoritative: a chain
	// can list one model under several providers/accounts, and the model string
	// alone would attribute the spend to the wrong account.
	target := buf.ServingTarget
	if target.Model == "" {
		target = mcpServingTarget(targets, model)
	}
	if gw.Logger != nil {
		gw.Logger.Debug("MCP loop usage claimed",
			"agent", agentName, "model", model, "provider", target.Provider,
			"usage", totals)
	}
	h.RecordNonStreamingStats(gw, model, totals.Completion, totals.CacheHit, totals.CacheMiss, totals.CacheCreation, totals.Reasoning)
	h.RecordNonStreamingMetrics(gw, target, agentName, totals.Completion, totals.CacheHit, totals.CacheMiss, totals.CacheCreation, totals.Reasoning)
	h.RecordCostAndBilling(ctx, gw, target, buf.Model, totals.Prompt, totals.CacheHit, totals.CacheCreation, totals.CacheCreation1h, totals.Completion)
	// NENYA-190 + Gateway Hardening II: observe the pair's cache warmth at
	// the same site that sees the normalized usage, exactly like the
	// buffered chat path (recordNonStreamingUsage) and the streaming path
	// (recordStreamUsage). Pre-fix this site skipped it, so NENYA-190's
	// warm-cache reorder tie-break was blind to every request an
	// MCP-configured agent makes (AUD-15 / NENYA-259). Prompt is the TOTAL
	// input incl. cached (NENYA-167); the per-TTL cache-write breakdown
	// threads through so a live 1h prefix keeps the pair warm past the
	// fleet window. BYOK dispatches stand down (NENYA-195).
	if gw.CacheState != nil && !target.BYOK {
		gw.CacheState.RecordWarmth(model, target.Provider, totals.CacheHit, totals.Prompt,
			stream.CacheWriteTTLSeconds(totals.CacheCreation5m, totals.CacheCreation1h))
	}
	// The MCP loop replays a buffered response to the client, so the
	// streaming usage callback never fires: the trace's GenAI-semconv
	// attributes are recorded here (NENYA-187).
	tracing.RecordUsage(ctx, tracing.UsageAttributes{
		RequestModel:  target.Model,
		ResponseModel: buf.Model,
		Provider:      target.Provider,
		InputTokens:   totals.Prompt,
		OutputTokens:  totals.Completion,
		CachedTokens:  totals.CacheHit,
		CacheCreation: totals.CacheCreation,
		Reasoning:     totals.Reasoning,
	})
}

// mcpServingTarget resolves the target a buffered MCP dispatch was served by
// (matched on the buffer's serving model), falling back to the primary target.
func mcpServingTarget(targets []routing.UpstreamTarget, model string) routing.UpstreamTarget {
	for _, t := range targets {
		if t.Model == model {
			return t
		}
	}
	if len(targets) > 0 {
		return targets[0]
	}
	return routing.UpstreamTarget{Model: model}
}

// recordMCPUsage records the Stats side of a buffered MCP response exactly
// once per dispatch: the claim flag (set by recordMCPIterationUsage, or here
// for a buffer no iteration claimed) makes the terminal paths idempotent, so
// two terminal paths observing the same buffer cannot double-count (NENYA-193).
func RecordMCPUsage(h Host, gw *gateway.NenyaGateway, buf *BufferedSSE, agentName string) {
	if buf == nil || gw == nil || agentName == "" {
		return
	}
	if buf.UsageClaimed {
		return
	}
	chunk := buf.UsageChunk()
	if chunk == nil {
		return
	}
	totals, ok := buf.UsageTotals()
	if !ok {
		return
	}
	model := buf.Model
	if model == "" {
		if m, ok := chunk["model"].(string); ok {
			model = m
		}
	}
	if model == "" {
		return
	}
	buf.UsageClaimed = true
	if gw.Logger != nil {
		gw.Logger.Debug("MCP loop usage recorded",
			"agent", agentName, "model", model,
			"usage", totals)
	}
	h.RecordChatUsageTotals(gw, model, totals)
}
