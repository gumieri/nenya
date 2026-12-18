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
