package proxy

import (
	"strings"
	"testing"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/stream"
)

// NENYA-357 pin: buffered responses restore pseudonyms through the same
// walk the egress policies use. The restore runs FIRST in
// applyBufferedEgressPolicies (after invisible-text normalization, before
// the exfil/canary screens) so the screens evaluate the text the client
// will actually receive.
func TestRestoreResponseTexts(t *testing.T) {
	mapping := map[string]string{
		"PER-5827eb0510d6":         "Maria Silva",
		"ORG-51bc27ec6bd3":         "Acme Corp",
		"DOM-34d41aafcd3f.invalid": "acme.com",
	}
	body := map[string]interface{}{
		"choices": []interface{}{map[string]interface{}{
			"message": map[string]interface{}{
				"role":    "assistant",
				"content": "Maria Silva asked about billing. Ping ORG-51bc27ec6bd3 at DOM-34d41aafcd3f.invalid.",
			},
		}},
	}
	n := restoreResponseTexts(body, mapping)
	if n != 2 {
		t.Fatalf("restored %d occurrences, want 2", n)
	}
	got := body["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})["content"].(string)
	if strings.Contains(got, "PER-") || strings.Contains(got, "ORG-") || strings.Contains(got, "DOM-") {
		t.Fatalf("pseudonyms survived the restore: %q", got)
	}
	if !strings.Contains(got, "Maria Silva asked about billing. Ping Acme Corp at acme.com.") {
		t.Fatalf("restored text wrong: %q", got)
	}
}

// Pseudonym-free bodies are untouched and report zero.
func TestRestoreResponseTextsNoop(t *testing.T) {
	body := map[string]interface{}{
		"choices": []interface{}{map[string]interface{}{
			"message": map[string]interface{}{"role": "assistant", "content": "plain text"},
		}},
	}
	if n := restoreResponseTexts(body, nil); n != 0 {
		t.Fatalf("nil mapping restored %d occurrences, want 0", n)
	}
	if got := body["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})["content"].(string); got != "plain text" {
		t.Fatalf("nil mapping mutated the body: %q", got)
	}
	if n := restoreResponseTexts(body, map[string]string{"PER-5827eb0510d6": "Maria Silva"}); n != 0 {
		t.Fatalf("absent pseudonyms restored %d occurrences, want 0", n)
	}
}

// NENYA-357/C030: Anthropic tool_use INPUT objects restore through the
// dedicated walk (the shared walkResponseText deliberately excludes them)
// — a model-produced input echoing pseudonyms must reach the executing
// client restored.
func TestRestoreAnthropicToolUseInput(t *testing.T) {
	body := map[string]interface{}{
		"content": []interface{}{
			map[string]interface{}{"type": "text", "text": "Calling lookup."},
			map[string]interface{}{
				"type": "tool_use",
				"id":   "toolu_1",
				"name": "lookup",
				"input": map[string]interface{}{
					"user":  "PER-5827eb0510d6",
					"org":   "ORG-51bc27ec6bd3",
					"flags": []interface{}{"x", "PER-5827eb0510d6"},
					"meta":  map[string]interface{}{"note": "for PER-5827eb0510d6"},
					"count": 7,
				},
			},
		},
	}
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva", "ORG-51bc27ec6bd3": "Acme Corp"}
	n := restoreResponseTexts(body, mapping)
	if n != 4 {
		t.Fatalf("restored %d occurrences, want 4", n)
	}
	block := body["content"].([]interface{})[1].(map[string]interface{})
	input := block["input"].(map[string]interface{})
	if input["user"] != "Maria Silva" || input["org"] != "Acme Corp" {
		t.Fatalf("tool_use input not restored: %v", input)
	}
	if fl := input["flags"].([]interface{}); fl[1] != "Maria Silva" {
		t.Fatalf("nested array value not restored: %v", fl)
	}
	if meta := input["meta"].(map[string]interface{}); meta["note"] != "for Maria Silva" {
		t.Fatalf("nested object value not restored: %v", meta)
	}
	if input["count"] != 7 {
		t.Fatalf("non-string value mutated: %v", input["count"])
	}
}

// NENYA-360: the request-scoped stem map merges with the gateway's
// derived declared-term map at the restore arming sites — either side
// alone arms, both merge, and the declared map is never mutated.
func TestMergedRestoreMap(t *testing.T) {
	derived := map[string]string{"ORG-111111111111": "Acme Corp"}
	stems := map[string]string{"Zz7f3a9c1d2e4b": "Patcher", "zz7f3a9c1d2e4b": "patcher"}
	gw := &gateway.NenyaGateway{PseudonymRestoreMap: derived}

	merged := mergedRestoreMap(gw, stems)
	if len(merged) != 3 {
		t.Fatalf("merged map must carry both sides: %v", merged)
	}
	if merged["ORG-111111111111"] != "Acme Corp" || merged["Zz7f3a9c1d2e4b"] != "Patcher" {
		t.Fatalf("merged map lost entries: %v", merged)
	}
	if len(derived) != 1 {
		t.Fatalf("the derived map must not be mutated by the merge: %v", derived)
	}

	// Stems alone (declared map empty) still arm.
	gwEmpty := &gateway.NenyaGateway{}
	if got := mergedRestoreMap(gwEmpty, stems); len(got) != 2 {
		t.Fatalf("stem-only map must arm the restore: %v", got)
	}
	// Neither: nil.
	if got := mergedRestoreMap(gwEmpty, nil); got != nil {
		t.Fatalf("no maps must arm nothing, got %v", got)
	}
	// Derived alone: passthrough unchanged (the C020 shape).
	if got := mergedRestoreMap(gw, nil); len(got) != 1 {
		t.Fatalf("derived-only map passthrough: %v", got)
	}
}

// Stem renderings restore through the buffered response walk with the
// merged map (the declared machinery consumes them unchanged).
func TestRestoreResponseTextsWithStemRenderings(t *testing.T) {
	mapping := map[string]string{
		"ORG-111111111111": "Acme Corp",
		"Zz7f3a9c1d2e4b":   "Patcher",
		"zz7f3a9c1d2e4b":   "patcher",
	}
	body := map[string]interface{}{
		"choices": []interface{}{map[string]interface{}{
			"message": map[string]interface{}{
				"content": "```go\np := zz7f3a9c1d2e4b\nNewZz7f3a9c1d2e4b(p)\n// ORG-111111111111\n```",
			},
		}},
	}
	// NewZz... is a PREFIXED rendering: it must ride its own mapping entry.
	mapping["NewZz7f3a9c1d2e4b"] = "NewPatcher"
	// The count is occurrence-skewed upward (the counting walk counts
	// "Zz7f3a9c1d2e4b" inside "NewZz7f3a9c1d2e4b" too — the same accepted
	// label-delta skew the C020 counting documents); the byte assertions
	// below are the contract.
	n := restoreResponseTexts(body, mapping)
	if n != 4 {
		t.Fatalf("restorations = %d, want 4 (count skew included): %v", n, body)
	}
	out := body["choices"].([]interface{})[0].(map[string]interface{})["message"].(map[string]interface{})["content"].(string)
	for _, want := range []string{"p := patcher", "NewPatcher(p)", "// Acme Corp"} {
		if !strings.Contains(out, want) {
			t.Errorf("restored text missing %q: %q", want, out)
		}
	}
}

// The streamed args restorer consumes stem renderings through the same
// hold-back mechanism (a rendering split across deltas restores whole).
func TestArgsRestorerRestoresStemRenderings(t *testing.T) {
	ar := stream.NewArgsRestorer(map[string]string{"Zz7f3a9c1d2e4b": "Patcher"})
	frag1, mut1 := ar.RestoreDelta("c0t0", `{"code":"func New`)
	frag2, mut2 := ar.RestoreDelta("c0t0", `Zz7f3a9c1d2e4b() {}"}`)
	tail, flushed := ar.FlushKey("c0t0")
	_ = flushed
	composed := frag1 + frag2 + tail
	if !mut1 && !mut2 && composed == `{"code":"func NewZz7f3a9c1d2e4b() {}"}` {
		t.Fatal("nothing restored")
	}
	if !strings.Contains(composed, "NewPatcher()") {
		t.Fatalf("split stem rendering did not restore whole: %q", composed)
	}
}
