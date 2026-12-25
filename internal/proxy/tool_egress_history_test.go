package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestStripNetworkedToolsPrunesHistory pins NENYA-481 prong 2: the egress
// strip removes the tool NAMES from declarations, but the conversation
// history still carries them — assistant tool_calls name the stripped tool
// and paired tool messages replay its results. On a sensitive request the
// strip's purpose is that the names (and their outputs) must not egress, so
// the pruning must reach the history: stripped calls vanish from assistant
// messages, their paired tool messages are removed, and an assistant message
// left with neither tool_calls nor content is dropped.
func TestStripNetworkedToolsPrunesHistory(t *testing.T) {
	msgs := []interface{}{
		map[string]any{"role": "system", "content": "sys"},
		map[string]any{
			"role": "assistant",
			"tool_calls": []interface{}{
				map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "good_tool", "arguments": "{}"}},
				map[string]any{"id": "call_2", "type": "function", "function": map[string]any{"name": "netted_tool", "arguments": "{\"q\":\"x\"}"}},
			},
		},
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "good result"},
		map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "sensitive result"},
		map[string]any{"role": "user", "content": "go on"},
	}
	payload := map[string]any{
		"messages": msgs,
		"tools": []interface{}{
			map[string]any{"type": "function", "function": map[string]any{"name": "good_tool"}},
			map[string]any{"type": "function", "function": map[string]any{"name": "netted_tool"}},
		},
		"tool_choice": "auto",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	stripped := stripNetworkedTools(decoded, []string{"netted_tool"})
	if len(stripped) != 1 || stripped[0] != "netted_tool" {
		t.Fatalf("stripped = %v, want [netted_tool]", stripped)
	}

	outMsgs, _ := decoded["messages"].([]interface{})
	joined := ""
	for _, m := range outMsgs {
		b, _ := json.Marshal(m)
		joined += string(b) + "\n"
	}

	for _, leaked := range []string{"netted_tool", "sensitive result"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("stripped tool leaked through history: %q found in\n%s", leaked, joined)
		}
	}
	if !strings.Contains(joined, "good result") {
		t.Fatalf("the surviving tool message must stay:\n%s", joined)
	}
	if !strings.Contains(joined, "call_1") {
		t.Fatalf("the surviving tool_call id must stay:\n%s", joined)
	}
}

// TestStripNetworkedToolsDropsEmptyAssistant pins the degenerate case: an
// assistant message whose ONLY tool call was stripped and that carries no
// content would be left empty (invalid on strict upstreams) — it is dropped.
func TestStripNetworkedToolsDropsEmptyAssistant(t *testing.T) {
	payload := map[string]any{
		"messages": []interface{}{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{
				"role": "assistant",
				"tool_calls": []interface{}{
					map[string]any{"id": "call_9", "type": "function", "function": map[string]any{"name": "netted_tool", "arguments": "{}"}},
				},
			},
			map[string]any{"role": "tool", "tool_call_id": "call_9", "content": "answer"},
			map[string]any{"role": "user", "content": "thanks"},
		},
		"tools": []interface{}{
			map[string]any{"type": "function", "function": map[string]any{"name": "netted_tool"}},
		},
	}
	raw, _ := json.Marshal(payload)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}

	stripNetworkedTools(decoded, []string{"netted_tool"})
	outMsgs, _ := decoded["messages"].([]interface{})
	if len(outMsgs) != 2 {
		b, _ := json.Marshal(outMsgs)
		t.Fatalf("empty assistant + orphan tool message must be dropped, got %d messages: %s", len(outMsgs), b)
	}
	joined, _ := json.Marshal(outMsgs)
	if strings.Contains(string(joined), "netted_tool") {
		t.Fatalf("stripped name leaked: %s", joined)
	}
}
