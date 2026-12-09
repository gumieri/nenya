package stream

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// Gateway Hardening II: the streaming transformer degrades Anthropic's
// server-side tool-search blocks to visible OpenAI content markers instead
// of consuming them silently. The input_json_delta stream of a
// server_tool_use block stays consumed (its payload is server-internal), but
// the action itself surfaces.

func feedTransformerEvent(t *testing.T, tr *AnthropicTransformer, event map[string]interface{}) string {
	t.Helper()
	data, _ := json.Marshal(event)
	out, err := tr.TransformSSEChunk(context.Background(), data)
	if err != nil && err != ErrEventConsumed {
		t.Fatalf("TransformSSEChunk: %v", err)
	}
	return string(out)
}

func TestAnthropicTransformerServerToolUseDegradesToMarker(t *testing.T) {
	tr := NewAnthropicTransformer()
	start := map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(1),
		"content_block": map[string]interface{}{
			"type": "server_tool_use",
			"id":   "srvtoolu_1",
			"name": "web_search",
		},
	}
	out := feedTransformerEvent(t, tr, start)
	if !strings.Contains(out, "[tool search") || !strings.Contains(out, "web_search") {
		t.Fatalf("marker chunk = %q, want a [tool search: ...] degradation naming the tool", out)
	}

	// The server-internal input stream stays consumed.
	delta := map[string]interface{}{
		"type":  "content_block_delta",
		"index": float64(1),
		"delta": map[string]interface{}{
			"type":         "input_json_delta",
			"partial_json": `{"query":"nenya"}`,
		},
	}
	if out := feedTransformerEvent(t, tr, delta); strings.Contains(out, "nenya") {
		t.Fatalf("input_json_delta leaked to the client: %q", out)
	}
}

func TestAnthropicTransformerToolSearchResultDegradesToMarker(t *testing.T) {
	tr := NewAnthropicTransformer()
	start := map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(2),
		"content_block": map[string]interface{}{
			"type": "tool_search_tool_result",
			"id":   "srvtoolu_r1",
			"content": []interface{}{
				map[string]interface{}{"type": "tool_reference", "tool_name": "Read"},
				map[string]interface{}{"type": "tool_reference", "tool_name": "Bash"},
			},
		},
	}
	out := feedTransformerEvent(t, tr, start)
	if !strings.Contains(out, "[deferred tools") || !strings.Contains(out, "Read") || !strings.Contains(out, "Bash") {
		t.Fatalf("marker chunk = %q, want the referenced tool names surfaced", out)
	}
}
