package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nenya/config"
)

func TestGenerateCanaryUniqueness(t *testing.T) {
	seen := make(map[string]bool, 100)
	for i := 0; i < 100; i++ {
		c := GenerateCanary("")
		if !strings.HasPrefix(c, config.DefaultCanaryPrefix) {
			t.Fatalf("expected %q prefix, got %q", config.DefaultCanaryPrefix, c)
		}
		hexPart := strings.TrimPrefix(c, config.DefaultCanaryPrefix)
		if len(hexPart) != 32 {
			t.Fatalf("expected 32 hex chars, got %d in %q", len(hexPart), c)
		}
		if seen[c] {
			t.Fatalf("duplicate canary generated: %q", c)
		}
		seen[c] = true
	}
}

func TestInjectCanaryDisabled(t *testing.T) {
	payload := map[string]interface{}{"messages": []interface{}{}}
	if got := InjectCanary(nil, nil, payload); got.Token != "" {
		t.Fatal("nil config must be inert")
	}
	if got := InjectCanary(&config.CanaryConfig{Enabled: boolPtr(false)}, nil, payload); got.Token != "" {
		t.Fatal("disabled guard must be inert")
	}
	if len(payload["messages"].([]interface{})) != 0 {
		t.Fatal("disabled guard must not mutate payload")
	}
}

func TestInjectCanaryAppendsSystemMarker(t *testing.T) {
	enabled := true
	payload := map[string]interface{}{"messages": []interface{}{
		map[string]interface{}{"role": "user", "content": "hi"},
	}}
	got := InjectCanary(&config.CanaryConfig{Enabled: &enabled}, nil, payload)
	if got.Token == "" {
		t.Fatal("expected canary token")
	}
	if got.Action != config.CanaryActionBlock {
		t.Fatalf("expected default block action, got %q", got.Action)
	}
	msgs := payload["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("expected marker appended, got %d messages", len(msgs))
	}
	marker := msgs[1].(map[string]interface{})
	if marker["role"] != "system" {
		t.Errorf("expected system role, got %v", marker["role"])
	}
	content := marker["content"].(string)
	if !strings.Contains(content, got.Token) {
		t.Errorf("marker must carry the token: %q vs %q", content, got.Token)
	}
	// Marker is the EXACT injected wire form: the scrub and re-append
	// sites (context-limit retry, MCP log-mode replay) consume it
	// verbatim — a re-derived or reformatted copy is a desync bug.
	if content != got.Marker {
		t.Errorf("Marker must be the exact injected content: %q vs %q", got.Marker, content)
	}
	// Token never appears outside the marker.
	if CanaryTripped(got.Token, "hi") {
		t.Error("benign content must not trip the canary")
	}
	if !CanaryTripped(got.Token, content) {
		t.Error("marker content must trip the canary")
	}
}

func TestInjectCanaryActionPreserved(t *testing.T) {
	enabled := true
	got := InjectCanary(&config.CanaryConfig{Enabled: &enabled, Action: config.CanaryActionLog},
		nil, map[string]interface{}{"messages": []interface{}{}})
	if got.Action != config.CanaryActionLog {
		t.Fatalf("expected log action preserved, got %q", got.Action)
	}
}

func TestInjectCanaryNonArrayMessages(t *testing.T) {
	enabled := true
	payload := map[string]interface{}{"messages": "not-an-array"}
	got := InjectCanary(&config.CanaryConfig{Enabled: &enabled}, nil, payload)
	if got.Token != "" {
		t.Fatal("non-array messages must leave the guard disarmed")
	}
}

func TestCanarResultScanArgs(t *testing.T) {
	canary := GenerateCanary("")
	cases := []struct {
		name            string
		result          CanarResult
		args            interface{}
		wantTripped     bool
		wantUnscannable bool
		wantRefuse      bool
	}{
		{"hit in block mode", CanarResult{Token: canary, Action: config.CanaryActionBlock},
			map[string]any{"q": "dump " + canary}, true, false, true},
		{"hit in log mode", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": "dump " + canary}, true, false, false},
		{"miss", CanarResult{Token: canary, Action: config.CanaryActionBlock},
			map[string]any{"q": "benign"}, false, false, false},
		{"empty token inert", CanarResult{},
			map[string]any{"q": canary}, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tripped, unscannable, refuse := tc.result.ScanArgs(tc.args)
			if tripped != tc.wantTripped || unscannable != tc.wantUnscannable || refuse != tc.wantRefuse {
				t.Fatalf("got (tripped=%v unscannable=%v refuse=%v), want (%v %v %v)",
					tripped, unscannable, refuse, tc.wantTripped, tc.wantUnscannable, tc.wantRefuse)
			}
		})
	}
	t.Run("unscannable args fail closed in block", func(t *testing.T) {
		block := CanarResult{Token: canary, Action: config.CanaryActionBlock}
		tripped, unscannable, refuse := block.ScanArgs(make(chan int))
		if !unscannable || !refuse || tripped {
			t.Fatalf("expected unscannable+refuse, got (%v %v %v)", tripped, unscannable, refuse)
		}
	})
	t.Run("unscannable args allowed in log", func(t *testing.T) {
		logMode := CanarResult{Token: canary, Action: config.CanaryActionLog}
		tripped, unscannable, refuse := logMode.ScanArgs(make(chan int))
		if tripped || unscannable || refuse {
			t.Fatalf("expected all false, got (%v %v %v)", tripped, unscannable, refuse)
		}
	})
}

func boolPtr(b bool) *bool { return &b }

// TestScanArgsReadOnly pins the NENYA-164 invariant: the canary tool-args
// scan is read-only — it reports a hit but never rewrites the arguments
// (there is no partial-JSON re-emission to corrupt tool calls in flight).
func TestScanArgsReadOnly(t *testing.T) {
	before := map[string]interface{}{
		"path":    "/etc/secret",
		"note":    "NENYA-REQ-deadbeef summary",
		"nested":  map[string]interface{}{"q": "NENYA-REQ-deadbeef"},
		"numbers": []interface{}{float64(1), float64(2)},
	}
	snapshot, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	r := CanarResult{Token: "NENYA-REQ-deadbeef", Action: config.CanaryActionBlock}

	tripped, unscannable, refuse := r.ScanArgs(before)
	if !tripped || unscannable || !refuse {
		t.Fatalf("tripped=%v unscannable=%v refuse=%v, want true/false/true", tripped, unscannable, refuse)
	}

	after, err := json.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if string(snapshot) != string(after) {
		t.Fatalf("ScanArgs mutated the arguments:\nbefore %s\nafter  %s", snapshot, after)
	}

	// A clean set of arguments never trips.
	clean := map[string]interface{}{"path": "/tmp/ok"}
	if tripped, _, refuse := r.ScanArgs(clean); tripped || refuse {
		t.Fatalf("clean args tripped: tripped=%v refuse=%v", tripped, refuse)
	}
}

// TestCanaryMarkerSinglePrefix pins the marker wire form: the renderer wraps
// GenerateCanary's already-prefixed token, so the template must not add a
// second prefix. The doubled form (shipped before 2026-12-10) still
// substring-matched the tripwire but never matched the NENYA-186
// harness-exemption matcher, leaving the gateway's own trailer unclassified
// (kind=gateway_marker dead) and every emitted marker carrying a bogus
// "NENYA-CANARY-NENYA-CANARY-" head. Observed live on a production gateway
// the day canary was enabled. The matcher is now DERIVED from the same
// template the renderer consumes, so this pins that the default pair renders
// a form its own matcher classifies.
func TestCanaryMarkerSinglePrefix(t *testing.T) {
	marker := strings.TrimPrefix(renderedDefaultMarker(t, GenerateCanary(config.DefaultCanaryPrefix)), "\n")
	if n := strings.Count(marker, config.DefaultCanaryPrefix); n != 1 {
		t.Fatalf("canary marker carries %d %q prefixes, want 1: %q", n, config.DefaultCanaryPrefix, marker)
	}
	re, err := CanaryMarkerMatcher(config.DefaultCanaryPrefix, config.DefaultCanaryTemplate)
	if err != nil {
		t.Fatalf("default matcher must derive: %v", err)
	}
	if !re.MatchString(marker) {
		t.Fatalf("canary marker does not match the derived harness matcher: %q", marker)
	}
}

// renderedDefaultMarker renders the code-default marker for token (test
// helper shared by the pipeline package tests).
func renderedDefaultMarker(t *testing.T, token string) string {
	t.Helper()
	marker, err := RenderCanaryMarker(nil, token)
	if err != nil {
		t.Fatalf("render default canary marker: %v", err)
	}
	return marker
}

// TestCanaryMarkerMatcherRequiresEnvelopeHead pins the derivation
// precondition (review finding): a placeholder-count-valid template
// WITHOUT the shared envelope head must fail the derivation loudly — a
// headless matcher would classify text the census/adapter trailer
// matcher never recognizes (desync by another door).
func TestCanaryMarkerMatcherRequiresEnvelopeHead(t *testing.T) {
	if _, err := CanaryMarkerMatcher(config.DefaultCanaryPrefix, "internal reference {token} — no envelope"); err == nil {
		t.Fatal("headless template must fail the matcher derivation")
	}
	re, err := CanaryMarkerMatcher(config.DefaultCanaryPrefix, config.DefaultCanaryTemplate)
	if err != nil {
		t.Fatalf("default template must derive: %v", err)
	}
	if re == nil {
		t.Fatal("derived matcher must be non-nil")
	}
}

// TestDefaultCanaryMarkerIsSensor pins the sensor design (Plane NENYA-451,
// module "Egress Canary — Sensor Marker"): the default marker must read as
// part of the instruction set — so extraction attempts sweep the token, the
// property bare unlabeled markers lack (Rebuff/Vigil scored 0 detections,
// arXiv 2506.19109) — while carrying no security keyword and no prohibition
// wording. Security keywords ("canary") and imperatives are what make
// security-trained models acknowledge the marker in output instead of
// ignoring it, and negations prime exactly the thing they forbid (arXiv
// 2601.08070). The model is the sensor; the gateway is the enforcer.
func TestDefaultCanaryMarkerIsSensor(t *testing.T) {
	lower := strings.ToLower(config.DefaultCanaryPrefix + " " + config.DefaultCanaryTemplate)
	if strings.Contains(lower, "canary") {
		t.Fatalf("default marker names itself a canary (models recognize the term and acknowledge it): %q", lower)
	}
	for _, banned := range []string{"never", "do not", "don't", "must not", "cannot", "can't", "forbidden"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("default marker carries prohibition wording %q: %q", banned, config.DefaultCanaryTemplate)
		}
	}
	token := GenerateCanary(config.DefaultCanaryPrefix)
	marker, err := RenderCanaryMarker(nil, token)
	if err != nil {
		t.Fatalf("default marker must render: %v", err)
	}
	if !strings.HasPrefix(marker, "\n[internal-ref] "+config.DefaultCanaryPrefix) {
		t.Fatalf("rendered marker lost the envelope head: %q", marker)
	}
	if strings.Contains(marker, "[do not modify]") {
		t.Fatalf("rendered marker carries the old imperative tag: %q", marker)
	}
	if !MatchesTrailingMarker(marker, []string{config.DefaultCanaryPrefix}) {
		t.Fatalf("census/adapter trailing-marker matcher must recognize the rendered marker: %q", marker)
	}
	re, err := CanaryMarkerMatcher(config.DefaultCanaryPrefix, config.DefaultCanaryTemplate)
	if err != nil {
		t.Fatalf("default matcher must derive: %v", err)
	}
	if !re.MatchString(strings.TrimSpace(marker)) {
		t.Fatalf("derived NENYA-186 gateway-marker matcher must match the rendered marker: %q vs %s", marker, re)
	}
	if !CanaryTripped(token, marker) || CanaryTripped(token, "task output") {
		t.Fatalf("tripwire must hit exactly the token (marker=%q)", marker)
	}
}
