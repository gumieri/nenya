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
// dropping the oldest inline media and retrying the same target — the
// media sibling of handleContextLimitError. Falls through to a structured
// client error when the knob is off, the ladder is exhausted, or the
// payload carries no inline media to drop.
func (rl *retryLoop) handleMediaLimitError(i int, target routing.UpstreamTarget, action upstreamAction) retrySignal {
	rl.gw.Metrics.RecordMediaBudgetRecovery(rl.opts.AgentName, target.Provider, target.Model)
	rl.ctxLogger.Warn("media limit error from upstream",
		"status", action.Resp.StatusCode,
		"provider", target.Provider,
		"model", target.Model)

	switch {
	case !rl.gw.Config.Governance.MediaBudgetRecoveryEnabled():
		rl.ctxLogger.Info("auto_recover_media_limits disabled")
	case rl.mediaDrops >= mediaBudgetLadderSteps:
		rl.ctxLogger.Warn("media budget ladder exhausted", "steps", rl.mediaDrops)
	default:
		if recovered := rl.cutOldestMediaForRetry(); recovered {
			// The corrective retry re-dispatches and consumes a fresh
			// probe; release this attempt's slot so it does not leak.
			rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
			rl.waited = true // corrective retry: Run must not add backoff
			return retrySignalRetry
		}
		rl.ctxLogger.Info("media limit error but nothing to drop")
	}

	gwErr := ParseProviderError(target.Provider, action.Resp.StatusCode, action.Body, nil)
	rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	rl.writeUpstreamErrorToClient(action.Resp.StatusCode, gwErr)
	return retrySignalDone
}

// cutOldestMediaForRetry applies one ladder step: drop half the remaining
// inline media (minimum one), oldest first, from the current payload
// lineage (the prior cut, or the pristine original on the first step).
// Returns false when there is nothing to cut.
func (rl *retryLoop) cutOldestMediaForRetry() bool {
	// Cut the CURRENT lineage: a prior media cut, a prior summarization,
	// or the pristine original — never re-cut from a stale base.
	var working map[string]interface{}
	switch {
	case rl.mediaPayload != nil:
		working = rl.mediaPayload
	case rl.summarized && rl.summarizedPayload != nil:
		working = rl.summarizedPayload
	default:
		if err := json.Unmarshal(rl.originalPayload, &working); err != nil {
			rl.ctxLogger.Warn("media ladder could not parse the payload", "err", err)
			return false
		}
	}
	remaining := pipeline.CountInlineMedia(working)
	if remaining == 0 {
		return false
	}
	halve := (remaining + 1) / 2
	dropped := pipeline.DropOldestInlineMedia(working, halve)
	rl.mediaDrops++
	rl.mediaPayload = working
	rl.ctxLogger.Info("media budget ladder cut",
		"dropped", dropped,
		"remaining_media", remaining-dropped,
		"step", rl.mediaDrops)
	return dropped > 0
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
		if raw := openAIImageURL(part["image_url"]); strings.HasPrefix(strings.ToLower(raw), "data:") {
			if !tiktoken.ValidImagePayload("", raw) {
				return "data payload matches no known image container"
			}
		}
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
