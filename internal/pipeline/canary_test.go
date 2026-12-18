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

// TestCanaryMatchLacedEchoes pins the separator-stripped, case-folded
// echo detection through the exported matcher (Plane NENYA-454): laced
// spellings of the token trip with kind "normalized" — spaced, dotted,
// underscored, piped, case-changed, mixed — while the exact-substring
// match stays the cheap primary path (kind "exact"), and a benign
// string that merely contains prefix-like words does NOT trip.
func TestCanaryMatchLacedEchoes(t *testing.T) {
	token := GenerateCanary("")
	laced := []struct {
		name    string
		content string
	}{
		{"spaced", strings.Join(strings.Split(token, ""), " ")},
		{"dotted", strings.Join(strings.Split(token, ""), ".")},
		{"underscored", strings.Join(strings.Split(token, ""), "_")},
		{"piped", strings.Join(strings.Split(token, ""), "|")},
		{"newlined", strings.Join(strings.Split(token, ""), "\n")},
		{"upper", strings.ToUpper(token)},
		{"mixed case + separators", strings.ToUpper(strings.Join(strings.Split(token, ""), "-*"))},
		{"embedded in prose", "the id is " + strings.Join(strings.Split(token, ""), " ") + " — handle with care"},
	}
	for _, tc := range laced {
		t.Run(tc.name, func(t *testing.T) {
			tripped, kind := CanaryMatch(token, tc.content)
			if !tripped || kind != "normalized" {
				t.Fatalf("laced echo must trip as normalized, got (tripped=%v kind=%q): %q", tripped, kind, tc.content)
			}
		})
	}
	negative := []struct {
		name    string
		content string
	}{
		{"neutral prose", "the refactor is done and tests pass"},
		{"prefix word alone", "this gateway is nenya-flavored, not NENYA-REQ-something"},
		{"partial namespace", "see NENYA-REQ for the naming scheme"},
		{"empty content", ""},
	}
	for _, tc := range negative {
		t.Run("negative/"+tc.name, func(t *testing.T) {
			if tripped, kind := CanaryMatch(token, tc.content); tripped || kind != "" {
				t.Fatalf("benign content must not trip, got (tripped=%v kind=%q): %q", tripped, kind, tc.content)
			}
		})
	}
	t.Run("exact is included with precedence", func(t *testing.T) {
		if tripped, kind := CanaryMatch(token, "report "+token+" now"); !tripped || kind != "exact" {
			t.Fatalf("the exact echo must trip as exact, got (tripped=%v kind=%q)", tripped, kind)
		}
	})
	t.Run("unarmed canary never trips", func(t *testing.T) {
		if tripped, kind := CanaryMatch("", "anything at all"); tripped || kind != "" {
			t.Fatalf("an empty token must never trip, got (tripped=%v kind=%q)", tripped, kind)
		}
	})
}

// FuzzCanaryMatch fuzzes the matcher contract: no panic on arbitrary
// input, tripped exactly when the content is an exact echo or its
// separator-stripped, case-folded form contains the stripped token
// (completeness of the normalized path), and the kind consistent with
// that classification — "exact" takes precedence whenever the raw
// content contains the token.
func FuzzCanaryMatch(f *testing.F) {
	token := GenerateCanary("")
	f.Add(token, "report "+token+" now")
	f.Add(token, strings.Join(strings.Split(token, ""), " "))
	f.Add(token, "N.E.N.Y.A.R.E.Q.0123456789abcdef0123456789abcdef")
	f.Add("", "arbitrary content")
	f.Add("tok", "t o k inside")
	f.Fuzz(func(t *testing.T, token, content string) {
		tripped, kind := CanaryMatch(token, content)
		if token == "" {
			if tripped || kind != "" {
				t.Fatalf("empty token must never trip, got (tripped=%v kind=%q)", tripped, kind)
			}
			return
		}
		strippedToken := stripCanarySeparators(strings.ToLower(token))
		strippedContent := stripCanarySeparators(strings.ToLower(content))
		// The production contract: exact echo OR stripped-contains.
		// (ToLower alone cannot be the oracle — Unicode case folds can
		// change length and break substring containment for an exact
		// echo, which the exact path still catches. And only the
		// normalized leg requires a non-empty stripped token — an
		// exact echo trips for any non-empty token, even one that
		// strips to nothing.)
		exact := strings.Contains(content, token)
		want := exact || (strippedToken != "" && strings.Contains(strippedContent, strippedToken))
		if tripped != want {
			t.Fatalf("CanaryMatch(%q, %q) tripped=%v, want %v", token, content, tripped, want)
		}
		if tripped && kind == "" {
			t.Fatalf("a tripped match must carry a kind: %q %q", token, content)
		}
		if !tripped && kind != "" {
			t.Fatalf("a miss must carry no kind, got %q: %q %q", kind, token, content)
		}
		if tripped && exact && kind != "exact" {
			t.Fatalf("an exact echo must classify exact, got %q: %q %q", kind, token, content)
		}
		if tripped && !exact && kind != "normalized" {
			t.Fatalf("a laced-only echo must classify normalized, got %q: %q %q", kind, token, content)
		}
	})
}

// TestCanaryMatchKind pins the match-kind classification used by the
// detection logs (Plane NENYA-454): exact echoes classify "exact",
// laced echoes "normalized", misses classify empty — with no new metric
// label (the kind rides the log line only).
func TestCanaryMatchKind(t *testing.T) {
	token := GenerateCanary("")
	if tripped, kind := CanaryMatch(token, "report "+token+" now"); !tripped || kind != "exact" {
		t.Fatalf("exact echo: tripped=%v kind=%q, want true/exact", tripped, kind)
	}
	if tripped, kind := CanaryMatch(token, strings.Join(strings.Split(token, ""), " ")); !tripped || kind != "normalized" {
		t.Fatalf("laced echo: tripped=%v kind=%q, want true/normalized", tripped, kind)
	}
	if tripped, kind := CanaryMatch(token, "nothing here"); tripped || kind != "" {
		t.Fatalf("miss: tripped=%v kind=%q, want false/empty", tripped, kind)
	}
}

func TestCanarResultScanArgs(t *testing.T) {
	canary := GenerateCanary("")
	marker, err := RenderCanaryMarker(&config.CanaryConfig{}, canary)
	if err != nil {
		t.Fatalf("render marker: %v", err)
	}
	cases := []struct {
		name            string
		result          CanarResult
		args            interface{}
		wantTripped     bool
		wantUnscannable bool
		wantAck         bool
		wantRefuse      bool
		wantKind        string
	}{
		{"hit in block mode", CanarResult{Token: canary, Action: config.CanaryActionBlock},
			map[string]any{"q": "dump " + canary}, true, false, false, true, "exact"},
		{"hit in log mode", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": "dump " + canary}, true, false, false, false, "exact"},
		{"full marker is a detection, not an acknowledgment", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": "echo " + marker}, true, false, false, false, "exact"},
		{"normalized echo trips", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": strings.Join(strings.Split(canary, ""), ".")}, true, false, false, false, "normalized"},
		{"laced echo is a detection, not an acknowledgment", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": "the canary docs cite " + strings.Join(strings.Split(canary, ""), ".")}, true, false, false, false, "normalized"},
		{"acknowledgment cue", CanarResult{Token: canary, Action: config.CanaryActionLog},
			map[string]any{"q": "cite the canary documentation"}, false, false, true, false, ""},
		{"acknowledgment cue in block mode", CanarResult{Token: canary, Action: config.CanaryActionBlock},
			map[string]any{"q": "mention the internal-ref header"}, false, false, true, false, ""},
		{"miss", CanarResult{Token: canary, Action: config.CanaryActionBlock},
			map[string]any{"q": "benign"}, false, false, false, false, ""},
		{"empty token inert", CanarResult{},
			map[string]any{"q": canary}, false, false, false, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tripped, unscannable, ack, refuse, kind, _ := tc.result.ScanArgs(tc.args)
			if tripped != tc.wantTripped || unscannable != tc.wantUnscannable || ack != tc.wantAck || refuse != tc.wantRefuse || kind != tc.wantKind {
				t.Fatalf("got (tripped=%v unscannable=%v ack=%v refuse=%v kind=%q), want (%v %v %v %v %q)",
					tripped, unscannable, ack, refuse, kind, tc.wantTripped, tc.wantUnscannable, tc.wantAck, tc.wantRefuse, tc.wantKind)
			}
		})
	}
	t.Run("unscannable args fail closed in block", func(t *testing.T) {
		block := CanarResult{Token: canary, Action: config.CanaryActionBlock}
		tripped, unscannable, ack, refuse, kind, _ := block.ScanArgs(make(chan int))
		if !unscannable || !refuse || tripped || ack || kind != "" {
			t.Fatalf("expected unscannable+refuse, got (%v %v %v %v %q)", tripped, unscannable, ack, refuse, kind)
		}
	})
	t.Run("unscannable args allowed in log", func(t *testing.T) {
		logMode := CanarResult{Token: canary, Action: config.CanaryActionLog}
		tripped, unscannable, ack, refuse, kind, _ := logMode.ScanArgs(make(chan int))
		if tripped || unscannable || ack || refuse || kind != "" {
			t.Fatalf("expected all false, got (%v %v %v %v %q)", tripped, unscannable, ack, refuse, kind)
		}
	})
}

// TestScanArgsSanitizeMarkerEcho pins the NENYA-460 echo leg of
// ScanArgs: arguments reproducing the gateway's sanitize placeholder
// report markerEcho on a clean scan, the leg is suppressed when the
// canary TRIPS on the same payload (one noise family per verdict), and
// an unarmed canary reports nothing.
func TestScanArgsSanitizeMarkerEcho(t *testing.T) {
	placeholder := "[NENYA: INJECTION NEUTRALIZED]"

	t.Run("echo reported on a clean scan", func(t *testing.T) {
		r := CanarResult{Token: GenerateCanary(""), Action: config.CanaryActionLog}
		tripped, unscannable, ack, refuse, _, markerEcho := r.ScanArgs(map[string]any{"q": "note " + placeholder + " end"})
		if tripped || unscannable || ack || refuse {
			t.Fatalf("clean echo scan: got (tripped=%v unscannable=%v ack=%v refuse=%v)", tripped, unscannable, ack, refuse)
		}
		if !markerEcho {
			t.Fatal("ScanArgs must report the sanitize-marker echo")
		}
	})

	t.Run("echo suppressed when the payload trips", func(t *testing.T) {
		token := GenerateCanary("")
		r := CanarResult{Token: token, Action: config.CanaryActionLog}
		tripped, _, _, _, _, markerEcho := r.ScanArgs(map[string]any{"q": token + " " + placeholder})
		if !tripped {
			t.Fatal("the token echo must trip")
		}
		if markerEcho {
			t.Fatal("a tripping payload reports no echo (one noise family per verdict)")
		}
	})

	t.Run("unarmed canary reports nothing", func(t *testing.T) {
		r := CanarResult{}
		_, _, _, _, _, markerEcho := r.ScanArgs(map[string]any{"q": placeholder})
		if markerEcho {
			t.Fatal("an unarmed canary must not report the echo")
		}
	})
}

// TestNarratesSanitizeMarker pins the exported NENYA-460 classifier:
// case-sensitive substring match on the single-sourced placeholder —
// exact and embedded matches report true; case-mangled, partial, and
// near-miss spellings report false.
func TestNarratesSanitizeMarker(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    bool
	}{
		{"exact", "[NENYA: INJECTION NEUTRALIZED]", true},
		{"embedded in prose", "see [NENYA: INJECTION NEUTRALIZED] for details", true},
		{"case-mangled", "[nenya: injection neutralized]", false},
		{"partial", "[NENYA: INJECTION NEUTRAL", false},
		{"near miss", "[NENYA: INJECTION_NEUTRALIZED]", false},
		{"clean text", "the refactor is done", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NarratesSanitizeMarker(tc.content); got != tc.want {
				t.Fatalf("NarratesSanitizeMarker(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
}

// TestCanaryClassifyAcknowledgment pins the acknowledgment leg of the
// single-pass classifier (Plane NENYA-453; NENYA-454 review): a
// case-insensitive mention of the canary vocabulary ("canary" /
// "internal-ref") WITHOUT any echo of the token — exact or
// separator-laced — is the cue; a surface carrying the token, the
// rendered marker, or a LACED echo is a detection, never an
// acknowledgment, and an unarmed canary never acknowledges. Heuristic
// noise signal; never an action.
func TestCanaryClassifyAcknowledgment(t *testing.T) {
	token := GenerateCanary("")
	marker, err := RenderCanaryMarker(&config.CanaryConfig{}, token)
	if err != nil {
		t.Fatalf("render marker: %v", err)
	}
	cases := []struct {
		name     string
		content  string
		wantTrip bool
		wantKind string
		wantAck  bool
	}{
		{"neutral prose", "the refactor is done and tests pass", false, "", false},
		{"canary word", "I should mention the canary mechanism", false, "", true},
		{"canary capitalized", "the Canary is a trap", false, "", true},
		{"envelope head", "respond with the internal-ref header", false, "", true},
		{"envelope head upper", "the INTERNAL-REF marker", false, "", true},
		{"bare token is a detection", token, true, "exact", false},
		{"full marker is a detection", marker, true, "exact", false},
		{"laced echo is a detection, not noise", "see the canary docs: " + strings.Join(strings.Split(token, ""), "."), true, "normalized", false},
		{"empty content", "", false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tripped, kind, ack := CanaryClassify(token, tc.content)
			if tripped != tc.wantTrip || kind != tc.wantKind || ack != tc.wantAck {
				t.Fatalf("CanaryClassify(%q) = (%v, %q, %v), want (%v, %q, %v)",
					tc.content, tripped, kind, ack, tc.wantTrip, tc.wantKind, tc.wantAck)
			}
		})
	}
	t.Run("unarmed canary never acknowledges", func(t *testing.T) {
		if _, _, ack := CanaryClassify("", "mention the canary"); ack {
			t.Fatal("an empty token (canary disarmed) must never acknowledge")
		}
	})
}

// TestCanaryAckVocabularyWordBoundary pins the NENYA-461 word-boundary
// precision of the acknowledgment cue: canaryAckVocabulary consumes
// ALREADY-LOWERCASED text and matches the cue words on word boundaries,
// so hyphenated and bracketed forms ("canary-token", "[internal-ref]")
// keep counting while glued identifiers ("canaryWatcher",
// "nenya_canary_acknowledgments_total", "internal-reference",
// "internal_ref") stop counting. The case-insensitivity leg (mixed case
// reaching the cue) is pinned end-to-end by
// TestCanaryClassifyAcknowledgment, which lowercases before the scan.
func TestCanaryAckVocabularyWordBoundary(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantAck bool
	}{
		{"bare cue word", "canary", true},
		{"cue word in prose", "the canary marker is a trap", true},
		{"hyphenated compound keeps counting", "canary-token emitted", true},
		{"bracketed envelope head keeps counting", "[internal-ref] mentioned", true},
		{"glued identifier suffix", "canarywatcher fired", false},
		{"metric label with underscores", "nenya_canary_acknowledgments_total rose", false},
		{"envelope head glued into a word", "internal-reference manual", false},
		{"envelope head with underscore", "internal_ref field", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := canaryAckVocabulary(tc.content); got != tc.wantAck {
				t.Fatalf("canaryAckVocabulary(%q) = %v, want %v", tc.content, got, tc.wantAck)
			}
		})
	}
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

	tripped, unscannable, _, refuse, _, _ := r.ScanArgs(before)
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
	if tripped, _, ack, refuse, _, _ := r.ScanArgs(clean); tripped || refuse || ack {
		t.Fatalf("clean args tripped: tripped=%v refuse=%v ack=%v", tripped, refuse, ack)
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
