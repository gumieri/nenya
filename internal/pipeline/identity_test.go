package pipeline

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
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
			// An UNLABELED ses token: only the ses_ pattern captures it —
			// the ses-mutation must turn this pin red (round 2 [L]).
			map[string]interface{}{"role": "assistant", "content": "the token ses_5a4b3c2d1e0f9g8h7i6j appeared in the logs"},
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
		"ses_5a4b3c2d1e0f9g8h7i6j",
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

// TestCollectIdentityMarkersWordFPs pins the round-1 FP fixes: a word
// ENDING in ses_ (phrases_generator2…) is not a session token, and a
// plain word after "session id:" is not an identity value (no digit, no
// separator shape, too short to be an opaque id).
func TestCollectIdentityMarkersWordFPs(t *testing.T) {
	cfg := identityTestCfg(true, "strip")
	payload := map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "phrases_generator2abc1234567 broke; session id: password; session id: ses_1a2b3c4d5e6f7g8h9h0i"},
			// Separator shape is INTENDED acceptance (round 2 [C]): a
			// hyphenated opaque value is a plausible id — pin it so a
			// future FP fix cannot silently remove it.
			map[string]interface{}{"role": "user", "content": "session id: well-known"},
		},
	}
	markers := CollectIdentityMarkers(cfg, payload)
	joined := strings.Join(markers, "\n")
	if !strings.Contains(joined, "ses_1a2b3c4d5e6f7g8h9h0i") {
		t.Fatalf("the ses_ token is missing:\n%s", joined)
	}
	if !strings.Contains(joined, "well-known") {
		t.Fatalf("the separator-shape acceptance was removed (round 2 [C] pinned it):\n%s", joined)
	}
	if strings.Contains(joined, "password") || strings.Contains(joined, "phrases_generator2") {
		t.Fatalf("the word-FP patterns cataloged a plain word:\n%s", joined)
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

// TestWindowCompactionStripsSummaryIdentity pins the compaction-level
// wiring (round 1 [M]): the covered history discloses a session id, the
// engine echoes it into the summary, and the compacted head carries the
// placeholder with the disclosure counted under action="summary". The
// leaf-level pin (TestStripSummaryIdentity) cannot catch a deleted
// production call site — this pin can.
func TestWindowCompactionStripsSummaryIdentity(t *testing.T) {
	marker := "ses_7a6b5c4d3e2f1a0b9c8d"
	var calls atomicCounter
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// The engine ECHOES the disclosed marker into its summary — a
		// fixed summary body would make this pin pass vacuously. The text
		// is validator-passing prose (terminal punctuation, not fenced —
		// a rejected summary falls back to a deterministic head, which is
		// exempt from the strip by the NENYA-148 contract).
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"The user disclosed ` +
			marker + ` and asked to proceed with the task."}}]}`))
	}))
	t.Cleanup(up.Close)

	provider := &config.Provider{URL: up.URL}
	deps := WindowDeps{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Providers:    map[string]*config.Provider{"engine-provider": provider},
		ClientFor:    func(string, string) *http.Client { return up.Client() },
		InjectAPIKey: func(string, http.Header) error { return nil },
		CountTokens:  func(string) int { return 1 },
		SummaryCache: NewSummaryCache(16),
		Metrics:      infra.NewMetrics(),
	}
	deps.IdentityScreen = identityTestCfg(true, "strip")
	cfg := config.WindowConfig{
		Enabled:         true,
		Mode:            "summarize",
		TriggerRatio:    0.1,
		MaxContext:      100,
		ActiveMessages:  2,
		SummaryMaxRunes: 5000,
		Engine: config.EngineRef{
			ResolvedTargets: []config.EngineTarget{{Provider: provider}},
		},
	}

	messages := []interface{}{
		msg("system", "be helpful"),
		msg("user", "my session id is "+marker+" and the task is X"),
		msg("assistant", "understood"),
		msg("user", "proceed"),
	}
	payload := map[string]interface{}{"messages": messages}
	changed, err := ApplyWindowCompaction(context.Background(), deps, payload, messages, 500, cfg, 100, func(p map[string]interface{}) int { return 10 })
	if err != nil {
		t.Fatalf("compaction: %v", err)
	}
	if !changed {
		t.Fatal("compaction must apply (the trigger ratio is exceeded)")
	}
	if calls.Load() == 0 {
		t.Fatal("the engine must have been called (an engine-generated summary is the strip's subject)")
	}
	for i, m := range payload["messages"].([]interface{}) {
		mm, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		if c, _ := mm["content"].(string); strings.Contains(c, marker) {
			t.Fatalf("message %d carries the disclosed marker verbatim after compaction:\n%s", i, c)
		}
	}
	var buf bytes.Buffer
	deps.Metrics.WritePrometheus(&buf)
	// The LABELED series form (a bare name matches the unconditional HELP
	// line — the vacuous-assertion trap).
	if !strings.Contains(buf.String(), `action="summary"`) {
		t.Fatalf("the summary disclosure is not counted:\n%s", buf.String())
	}
}
