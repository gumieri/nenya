package proxy

import (
	"strings"
	"testing"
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
