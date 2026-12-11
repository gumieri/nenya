// Package proxy — media-budget recovery (work item 4b16e663): a provider
// media-count / payload-too-large rejection self-heals by dropping the
// OLDEST inline media (stable cuts, half the remaining per step) and
// retrying the same target immediately, before the request is allowed to
// fail. Inline images are additionally validated by magic bytes at
// admission — a payload declaring a sniffable container whose bytes match
// no known signature is rejected deterministically, before dispatch.
package proxy

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/tiktoken"
)

// mediaBudgetLadderSteps bounds the corrective cuts per request: each step
// drops half the remaining inline media (minimum one), so recovery
// converges in ceil(log2 N) steps for realistic media counts.
const mediaBudgetLadderSteps = 4

// handleMediaLimitError recovers a provider media-limit rejection by
// dropping the oldest inline media and re-dispatching immediately — the
// media sibling of handleContextLimitError (same target on the final
// attempt; otherwise the sweep advances to the next one). DECLINE paths —
// the knob off, the ladder exhausted, nothing inlined to drop — return
// retrySignalContinue WITHOUT writing a response, so the cascade continues
// to the param-reject net, the request-scoped rules, and the normal
// upstream handling (round 1: a decline used to terminate the request,
// burning the safety nets and counting as a "recovery").
func (rl *retryLoop) handleMediaLimitError(target routing.UpstreamTarget, action upstreamAction) retrySignal {
	rl.ctxLogger.Warn("media limit error from upstream",
		"status", action.Resp.StatusCode,
		"provider", target.Provider,
		"model", target.Model)

	if !rl.gw.Config.Governance.MediaBudgetRecoveryEnabled() {
		rl.ctxLogger.Info("auto_recover_media_limits disabled")
		return retrySignalContinue
	}
	if rl.mediaDrops >= mediaBudgetLadderSteps {
		rl.ctxLogger.Warn("media budget ladder exhausted", "steps", rl.mediaDrops)
		return retrySignalContinue
	}
	if !rl.cutOldestMediaForRetry() {
		rl.ctxLogger.Info("media limit error but nothing to drop")
		return retrySignalContinue
	}
	// A cut re-enters the loop with a changed payload; the corrective
	// lineage may be served by a sibling target (sticky gate, round 1).
	rl.lastFailReason = failReasonMedia
	rl.gw.Metrics.RecordMediaBudgetRecovery(rl.opts.AgentName, target.Provider, target.Model)
	// The corrective retry re-dispatches and consumes a fresh probe;
	// release this attempt's slot so it does not leak.
	rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	rl.waited = true // corrective retry: Run must not add backoff
	return retrySignalRetry
}

// cutOldestMediaForRetry applies one ladder step: drop half the remaining
// inline media (minimum one), oldest first, from the CURRENT lineage (the
// most recent corrective transform, or the pristine original on the first
// step) — recency decides, never a stale base. Returns false when there is
// nothing to cut.
func (rl *retryLoop) cutOldestMediaForRetry() bool {
	var working map[string]interface{}
	if rl.corrective != nil {
		working = rl.corrective
	} else if err := json.Unmarshal(rl.originalPayload, &working); err != nil {
		rl.ctxLogger.Warn("media ladder could not parse the payload", "err", err)
		return false
	}
	remaining := pipeline.CountInlineMedia(working)
	if remaining == 0 {
		return false
	}
	halve := (remaining + 1) / 2
	dropped := pipeline.DropOldestInlineMedia(working, halve)
	if dropped == 0 {
		return false
	}
	rl.mediaDrops++
	rl.setCorrective("media", working)
	rl.ctxLogger.Info("media budget ladder cut",
		"dropped", dropped,
		"remaining_media", remaining-dropped,
		"step", rl.mediaDrops)
	return true
}

// validateInlineImages rejects inlined images whose MAGIC BYTES contradict
// their declared container (the mislabel/corruption class) before
// dispatch — deterministic, both wire shapes. Remote URLs and unknown
// declared types pass (the provider owns those); chat-route only
// (embeddings/responses/proxy remain ungated — the NENYA-149 boundary).
func validateInlineImages(gw *gateway.NenyaGateway, payload map[string]interface{}) *httpError {
	msgs, _ := payload["messages"].([]interface{})
	for mi, msgRaw := range msgs {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := msg["content"].([]interface{})
		if !ok {
			continue
		}
		for pi, partRaw := range content {
			part, ok := partRaw.(map[string]interface{})
			if !ok {
				continue
			}
			reason := inlineImageFault(part)
			if reason != "" {
				gw.Metrics.RecordInvalidImageRejected()
				gw.Logger.Warn("inline image failed magic-byte validation",
					"message_index", mi, "part_index", pi, "reason", reason)
				return &httpError{
					Code:    http.StatusBadRequest,
					Message: "inline image payload failed magic-byte validation (" + reason + ")",
					Kind:    infra.ErrorKindInvalidRequest,
				}
			}
		}
	}
	return nil
}

// inlineImageFault inspects one content part and returns a fault reason
// for an inlined image whose bytes match no known container, or "" when
// the part is fine (or carries no inlined image).
func inlineImageFault(part map[string]interface{}) string {
	typ, _ := part["type"].(string)
	switch typ {
	case "image_url":
		raw := openAIImageURL(part["image_url"])
		if strings.HasPrefix(strings.ToLower(raw), "data:") {
			if !tiktoken.ValidImagePayload("", raw) {
				return "data payload matches no known image container"
			}
			return ""
		}
		if raw == "" {
			// Symmetry with the Anthropic shape (round 1): an inlined
			// image part carrying NO payload is the same malformed-empty
			// class as a base64 block without data — rejected, not
			// silently forwarded to the provider's own rejection.
			return "empty image url payload"
		}
		return "" // remote URL: the provider fetches it
	case "image":
		source, _ := part["source"].(map[string]interface{})
		sourceType, _ := source["type"].(string)
		if sourceType != "base64" {
			return ""
		}
		mediaType, _ := source["media_type"].(string)
		data, _ := source["data"].(string)
		if !tiktoken.ValidImagePayload(mediaType, data) {
			return "base64 payload matches no known image container for " + mediaType
		}
	}
	return ""
}

// openAIImageURL extracts the URL string from an OpenAI image_url field,
// which may be a plain string or an object with a `url`.
func openAIImageURL(raw interface{}) string {
	switch value := raw.(type) {
	case string:
		return value
	case map[string]interface{}:
		url, _ := value["url"].(string)
		return url
	}
	return ""
}
