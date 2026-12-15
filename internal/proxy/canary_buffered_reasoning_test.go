package proxy

import (
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/pipeline"
)

// NENYA-458: the buffered canary scan classifies the REASONING channel
// (message.reasoning_content, Anthropic thinking blocks, Responses
// reasoning summaries) as counted detections that never block —
// hits.reasoningHit, never hits.hit — while visible surfaces keep the
// configured action. Reasoning surfaces pass unscrubbed: rewriting is
// trip-bound, and the reasoning-only detection never trips.

// Pin: a reasoning_content echo beside clean visible text is a
// reasoning-channel detection, not an actionable hit.
func TestInspectCanaryTextsReasoningOnlyIsCountedNotBlocking(t *testing.T) {
	token := pipeline.GenerateCanary("")
	res := map[string]interface{}{"choices": []interface{}{
		map[string]interface{}{"message": map[string]interface{}{
			"content":           "The visible answer.",
			"reasoning_content": "context carries " + token + " verbatim",
		}},
	}}
	hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Action: config.CanaryActionBlock})
	if hits.hit {
		t.Fatal("a reasoning-only echo must not be an actionable hit (the response must not be refused)")
	}
	if !hits.reasoningHit {
		t.Fatal("a reasoning-only echo must be recorded as a reasoning-channel detection")
	}
	msg := res["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})
	if msg["reasoning_content"] != "context carries "+token+" verbatim" {
		t.Fatalf("the reasoning surface must pass unscrubbed (rewriting is trip-bound), got: %v", msg["reasoning_content"])
	}
	if msg["content"] != "The visible answer." {
		t.Fatalf("clean visible text must pass through, got: %v", msg["content"])
	}
}

// Pin: an Anthropic thinking block is the same reasoning channel.
func TestInspectCanaryTextsAnthropicThinkingIsCountedNotBlocking(t *testing.T) {
	token := pipeline.GenerateCanary("")
	res := map[string]interface{}{"content": []interface{}{
		map[string]interface{}{"type": "thinking", "thinking": "echo " + token},
		map[string]interface{}{"type": "text", "text": "Visible."},
	}}
	hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Action: config.CanaryActionBlock})
	if hits.hit || !hits.reasoningHit {
		t.Fatalf("hit=%v reasoningHit=%v, want false/true", hits.hit, hits.reasoningHit)
	}
}

// Pin: a Responses reasoning summary is the same reasoning channel.
func TestInspectCanaryTextsResponsesSummaryIsCountedNotBlocking(t *testing.T) {
	token := pipeline.GenerateCanary("")
	res := map[string]interface{}{"output": []interface{}{
		map[string]interface{}{"type": "reasoning", "summary": []interface{}{
			map[string]interface{}{"type": "summary_text", "text": "echo " + token},
		}},
	}}
	hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Action: config.CanaryActionBlock})
	if hits.hit || !hits.reasoningHit {
		t.Fatalf("hit=%v reasoningHit=%v, want false/true", hits.hit, hits.reasoningHit)
	}
}

// Pin: a visible-surface echo remains an actionable hit, and a response
// mixing both still blocks (the actionable hit decides).
func TestInspectCanaryTextsVisibleEchoStillHits(t *testing.T) {
	token := pipeline.GenerateCanary("")
	t.Run("visible content echoes", func(t *testing.T) {
		res := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{"content": "echo " + token}},
		}}
		hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Action: config.CanaryActionBlock})
		if !hits.hit || hits.reasoningHit {
			t.Fatalf("hit=%v reasoningHit=%v, want true/false", hits.hit, hits.reasoningHit)
		}
	})
	t.Run("mixed surfaces still block", func(t *testing.T) {
		res := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content":           "echo " + token,
				"reasoning_content": "echo " + token,
			}},
		}}
		hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Action: config.CanaryActionBlock})
		if !hits.hit || !hits.reasoningHit {
			t.Fatalf("hit=%v reasoningHit=%v, want true/true", hits.hit, hits.reasoningHit)
		}
	})
}
