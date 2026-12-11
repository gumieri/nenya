package pipeline

import (
	"strings"
	"testing"

	"github.com/nenya/config"
)

func identityTestCfg(enabled bool, action string) *config.IdentityScreenConfig {
	return &config.IdentityScreenConfig{Enabled: &enabled, Action: action}
}

// TestCollectIdentityMarkers pins the detector's pattern coverage: ses_
// session tokens, labeled session/conversation ids, W3C traceparent trace
// ids, and canonical UUIDs near an identity keyword — across string and
// content-array message forms.
func TestCollectIdentityMarkers(t *testing.T) {
	cfg := identityTestCfg(true, "log")
	payload := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "session id: ses_1a2b3c4d5e6f7g8h9h0i"},
			map[string]interface{}{"role": "user", "content": []interface{}{
				map[string]interface{}{"type": "text", "text": "traceparent: 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"},
			}},
			map[string]interface{}{"role": "user", "content": "conversation_id = conv_9f8e7d6c5b and my session uuid is 3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		},
	}
	markers := CollectIdentityMarkers(cfg, payload)
	if len(markers) == 0 {
		t.Fatal("the detector found no identity markers in a disclosure-heavy prompt")
	}
	joined := strings.Join(markers, "\n")
	for _, want := range []string{
		"ses_1a2b3c4d5e6f7g8h9h0i",
		"4bf92f3577b34da6a3ce929d0e0e4736",
		"conv_9f8e7d6c5b",
		"3f2504e0-4f89-11d3-9a0c-0305e82c3301",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("markers missing %q:\n%s", want, joined)
		}
	}
}

// TestCollectIdentityMarkersDisabled pins the opt-in contract: a disabled
// or nil screen catalogs nothing (the scan cost is not paid).
func TestCollectIdentityMarkersDisabled(t *testing.T) {
	payload := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "session id: ses_1a2b3c4d5e6f7g8h9h0i"},
		},
	}
	if got := CollectIdentityMarkers(identityTestCfg(false, "log"), payload); got != nil {
		t.Fatalf("a disabled screen must catalog nothing, got %v", got)
	}
	if got := CollectIdentityMarkers(nil, payload); got != nil {
		t.Fatalf("a nil screen must catalog nothing, got %v", got)
	}
}

// TestCollectIdentityMarkersBounds pins the bounds: the set caps at
// maxIdentityMarkers entries and over-long values are skipped.
func TestCollectIdentityMarkersBounds(t *testing.T) {
	cfg := identityTestCfg(true, "log")
	var msgs []interface{}
	for i := 0; i < 12; i++ {
		msgs = append(msgs, map[string]interface{}{"role": "user", "content": "session id: ses_marker000" + string(rune('a'+i)) + "00"})
	}
	long := "session id: ses_" + strings.Repeat("x", 200)
	msgs = append(msgs, map[string]interface{}{"role": "user", "content": long})
	markers := CollectIdentityMarkers(cfg, map[string]interface{}{"messages": msgs})
	if len(markers) != maxIdentityMarkers {
		t.Fatalf("marker set = %d, want capped at %d", len(markers), maxIdentityMarkers)
	}
	for _, m := range markers {
		if len(m) > maxIdentityMarkerLen {
			t.Fatalf("marker exceeds the length cap: %d", len(m))
		}
	}
}

// TestStripSummaryIdentity pins the summary hygiene: a summary carrying a
// cataloged marker is rewritten with the placeholder and reports the
// change; a disabled screen or a clean summary returns untouched.
func TestStripSummaryIdentity(t *testing.T) {
	cfg := identityTestCfg(true, "strip")
	history := []interface{}{
		map[string]interface{}{"role": "user", "content": "my session id is ses_1a2b3c4d5e6f7g8h9h0i"},
	}
	summary := "The user works on task X (session ses_1a2b3c4d5e6f7g8h9h0i) and asked for Y."
	stripped, changed := StripSummaryIdentity(cfg, summary, history)
	if !changed {
		t.Fatal("a summary carrying a cataloged marker must report a change")
	}
	if strings.Contains(stripped, "ses_1a2b3c4d5e6f7g8h9h0i") {
		t.Fatalf("the stripped summary still carries the marker:\n%s", stripped)
	}
	if !strings.Contains(stripped, IdentityRedactedPlaceholder) {
		t.Fatalf("the stripped summary lacks the placeholder:\n%s", stripped)
	}
	if again, changed := StripSummaryIdentity(cfg, stripped, history); changed || again != stripped {
		t.Fatal("an already-stripped summary must be returned untouched")
	}
	if untouched, changed := StripSummaryIdentity(identityTestCfg(false, "strip"), summary, history); changed || untouched != summary {
		t.Fatal("a disabled screen must leave the summary untouched")
	}
	if untouched, changed := StripSummaryIdentity(cfg, "A clean summary about tests.", history); changed || untouched != "A clean summary about tests." {
		t.Fatal("a clean summary must be returned untouched")
	}
}
