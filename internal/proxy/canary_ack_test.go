package proxy

import (
	"io"
	"log/slog"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
)

// acknowledgmentTokenAndMarker renders the default sensor marker for the
// acknowledgment pins.
func acknowledgmentTokenAndMarker(t *testing.T) (string, string) {
	t.Helper()
	token := pipeline.GenerateCanary("")
	marker, err := pipeline.RenderCanaryMarker(&config.CanaryConfig{}, token)
	if err != nil {
		t.Fatalf("render marker: %v", err)
	}
	return token, marker
}

// TestInspectCanaryTextsAcknowledgment pins the buffered acknowledgment
// signal (Plane NENYA-453): a response surface carrying the canary
// vocabulary (case-insensitive) WITHOUT the exact token sets hits.ack,
// while a surface carrying the full marker is a detection (hits.hit)
// and never an acknowledgment; an unarmed canary acknowledges nothing.
// Heuristic noise signal — informational only, never an action.
func TestInspectCanaryTextsAcknowledgment(t *testing.T) {
	token, marker := acknowledgmentTokenAndMarker(t)

	t.Run("cue without token is acknowledged", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": "the canary mechanism exists in this build",
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{Token: token, Marker: marker})
		if hits.hit || !hits.ack {
			t.Fatalf("hit=%v ack=%v, want false/true", hits.hit, hits.ack)
		}
	})

	t.Run("full marker is a detection, not an acknowledgment", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": "here it is: " + marker,
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{Token: token, Marker: marker})
		if !hits.hit || hits.ack {
			t.Fatalf("hit=%v ack=%v, want true/false", hits.hit, hits.ack)
		}
	})

	t.Run("clean surface records nothing", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": "the refactor is complete",
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{Token: token, Marker: marker})
		if hits.hit || hits.ack {
			t.Fatalf("hit=%v ack=%v, want false/false", hits.hit, hits.ack)
		}
	})

	t.Run("unarmed canary acknowledges nothing", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": "mention the canary freely",
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{})
		if hits.hit || hits.ack {
			t.Fatalf("unarmed canary: hit=%v ack=%v, want false/false", hits.hit, hits.ack)
		}
	})
}

// TestInspectCanaryTextsAcknowledgmentCountedAfterReasoningDetection pins
// the buffered parity leg of NENYA-462 (mirror of the stream-side
// TestCanaryVisibleAckCountedAfterReasoningDetection): a REASONING-channel
// echo latches the reasoning detection (hits.reasoningHit, never blocking
// — NENYA-458) and a VISIBLE surface carrying the acknowledgment
// vocabulary still counts (hits.ack). The buffered path never suppressed
// this; the pin exists so the two paths are pinned to the SAME decision —
// visible cues after a reasoning latch stay live. The scan is
// action-independent by design: inspectCanaryTexts only classifies (the
// caller, bufferedCanaryScan, applies the configured action), so the pin
// runs at the classification seam.
func TestInspectCanaryTextsAcknowledgmentCountedAfterReasoningDetection(t *testing.T) {
	token, marker := acknowledgmentTokenAndMarker(t)

	t.Run("visible cue after a reasoning echo is counted", func(t *testing.T) {
		res := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content":           "the canary mechanism exists in this build",
				"reasoning_content": "context carries " + token + " verbatim",
			}},
		}}
		hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Marker: marker})
		if hits.hit {
			t.Fatal("a reasoning-only echo beside a visible cue must not be an actionable hit")
		}
		if !hits.reasoningHit {
			t.Fatal("the reasoning-channel echo must be recorded as a reasoning detection")
		}
		if !hits.ack {
			t.Fatal("a visible acknowledgment cue after a reasoning detection must still be counted")
		}
		msg := messageAt(t, res)
		if msg["reasoning_content"] != "context carries "+token+" verbatim" {
			t.Fatalf("the reasoning surface must pass unscrubbed (rewriting is trip-bound), got: %v", msg["reasoning_content"])
		}
		if msg["content"] != "the canary mechanism exists in this build" {
			t.Fatalf("a non-tripping visible cue must pass unscrubbed, got: %v", msg["content"])
		}
	})

	t.Run("reasoning echo plus visible cue scrubs nothing visible", func(t *testing.T) {
		content := "quoting the canary trailer verbatim here"
		res := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content":           content,
				"reasoning_content": "the full marker reads: " + marker,
			}},
		}}
		hits := inspectCanaryTexts(res, pipeline.CanarResult{Token: token, Marker: marker})
		if hits.hit || !hits.reasoningHit || !hits.ack {
			t.Fatalf("hit=%v reasoningHit=%v ack=%v, want false/true/true", hits.hit, hits.reasoningHit, hits.ack)
		}
		msg := messageAt(t, res)
		if msg["content"] != content {
			t.Fatalf("a cue-only visible surface must not be scrubbed, got: %v", msg["content"])
		}
		if msg["reasoning_content"] != "the full marker reads: "+marker {
			t.Fatalf("the reasoning surface must pass unscrubbed (rewriting is trip-bound), got: %v", msg["reasoning_content"])
		}
	})
}

// TestInspectCanaryTextsMarkerEcho pins the buffered NENYA-460 narration
// scan: a surface reproducing the gateway's sanitize placeholder sets
// hits.markerEcho (with the surface name for the D5 attribution log)
// and the text is NEVER rewritten; an armed canary counts the echo
// alongside a detection when both appear on one surface; an unarmed
// canary scans nothing. Informational only, never an action.
func TestInspectCanaryTextsMarkerEcho(t *testing.T) {
	placeholder := "[NENYA: INJECTION NEUTRALIZED]"
	token, marker := acknowledgmentTokenAndMarker(t)

	t.Run("placeholder echo counted, body untouched", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": "prefix " + placeholder + " suffix",
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{Token: token, Marker: marker})
		if hits.hit || hits.ack || !hits.markerEcho {
			t.Fatalf("hit=%v ack=%v markerEcho=%v, want false/false/true", hits.hit, hits.ack, hits.markerEcho)
		}
		if hits.echoSurface == "" {
			t.Fatal("the echo surface name must be recorded for the attribution log")
		}
		after := resp["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})["content"]
		if after != "prefix "+placeholder+" suffix" {
			t.Fatalf("the echo scan must never rewrite the surface: %q", after)
		}
	})

	t.Run("echo counted alongside a detection", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": marker + " and " + placeholder,
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{Token: token, Marker: marker})
		if !hits.hit {
			t.Fatal("the canary marker must remain a detection")
		}
		if !hits.markerEcho {
			t.Fatal("the placeholder echo must count even on a tripping surface")
		}
	})

	t.Run("unarmed canary records nothing", func(t *testing.T) {
		resp := map[string]interface{}{"choices": []interface{}{
			map[string]interface{}{"message": map[string]interface{}{
				"content": placeholder,
			}},
		}}
		hits := inspectCanaryTexts(resp, pipeline.CanarResult{})
		if hits.markerEcho {
			t.Fatal("an unarmed canary must not count the echo")
		}
	})
}

// messageAt reads choices[0].message with checked assertions so a walk
// regression that reshapes the response fails with the pin's message
// instead of an opaque panic.
func messageAt(t *testing.T, res map[string]interface{}) map[string]interface{} {
	t.Helper()
	choices, ok := res["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		t.Fatalf("malformed response fixture: choices=%#v", res["choices"])
	}
	choice, ok := choices[0].(map[string]interface{})
	if !ok {
		t.Fatalf("malformed response fixture: choices[0]=%#v", choices[0])
	}
	msg, ok := choice["message"].(map[string]interface{})
	if !ok {
		t.Fatalf("malformed response fixture: missing message map in %#v", choice)
	}
	return msg
}

// TestScanToolArgsCanaryAcknowledgment pins the tool-args classification
// (Plane NENYA-453): arguments carrying the canary vocabulary without the
// full token classify as acknowledged (no trip, no refusal); arguments
// carrying the full marker trip without an acknowledgment. The counter
// recording itself is the MCP loop's per-request latch.
func TestScanToolArgsCanaryAcknowledgment(t *testing.T) {
	token, marker := acknowledgmentTokenAndMarker(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("cue args acknowledge without tripping", func(t *testing.T) {
		tripped, ack, refuse, _ := scanToolArgsCanary(
			pipeline.CanarResult{Token: token},
			map[string]any{"q": "cite the canary documentation"},
			infra.NewMetrics(), logger, "tool")
		if tripped || refuse || !ack {
			t.Fatalf("tripped=%v ack=%v refuse=%v, want false/true/false", tripped, ack, refuse)
		}
	})

	t.Run("full marker trips without acknowledging", func(t *testing.T) {
		tripped, ack, refuse, _ := scanToolArgsCanary(
			pipeline.CanarResult{Token: token, Action: config.CanaryActionLog},
			map[string]any{"q": "echo " + marker},
			infra.NewMetrics(), logger, "tool")
		if !tripped || refuse || ack {
			t.Fatalf("tripped=%v ack=%v refuse=%v, want true/false/false", tripped, ack, refuse)
		}
	})

	t.Run("clean args classify neutral", func(t *testing.T) {
		tripped, ack, refuse, _ := scanToolArgsCanary(
			pipeline.CanarResult{Token: token},
			map[string]any{"q": "list files"},
			infra.NewMetrics(), logger, "tool")
		if tripped || ack || refuse {
			t.Fatalf("tripped=%v ack=%v refuse=%v, want all false", tripped, ack, refuse)
		}
	})
}
