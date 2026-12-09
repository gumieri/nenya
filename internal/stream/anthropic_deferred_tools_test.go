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
	if out := feedTransformerEvent(t, tr, start); out != "" {
		t.Fatalf("start chunk = %q, want the action consumed until its input stream completes", out)
	}

	// The server-internal input stream accumulates; nothing leaks per delta.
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

	// Review round 1 (M2): the marker arrives at content_block_stop with
	// the compact accumulated input — identical to the buffered marker for
	// the same block.
	stop := map[string]interface{}{"type": "content_block_stop", "index": float64(1)}
	out := feedTransformerEvent(t, tr, stop)
	if !strings.Contains(out, "[tool search: web_search") || !strings.Contains(out, "nenya") {
		t.Fatalf("stop chunk = %q, want the buffered-identical marker with compact input", out)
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

// Review round 1 (L): an empty-content tool_search_tool_result emits the
// bare marker on streaming too — consistent with the buffered surface
// (which emits it plus a report; streaming has no report channel).
func TestAnthropicTransformerToolSearchResultEmptyContentBareMarker(t *testing.T) {
	tr := NewAnthropicTransformer()
	start := map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(3),
		"content_block": map[string]interface{}{
			"type":    "tool_search_tool_result",
			"id":      "srvtoolu_r2",
			"content": []interface{}{},
		},
	}
	out := feedTransformerEvent(t, tr, start)
	if !strings.Contains(out, "[deferred tools]") {
		t.Fatalf("marker chunk = %q, want the bare marker", out)
	}
}

// Review round 4 (L7): the delta-side gate itself is pinned — the cap is
// exact (writes are sliced to the remaining room), so two half-cap frames
// fill it and one more must be dropped without growing the accumulator.
func TestAnthropicTransformerServerToolUseCapBoundary(t *testing.T) {
	tr := NewAnthropicTransformer()
	feedTransformerEvent(t, tr, map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(5),
		"content_block": map[string]interface{}{
			"type": "server_tool_use",
			"id":   "srvtoolu_5",
			"name": "web_search",
		},
	})
	half := strings.Repeat("q", deferredInputMaxBytes/2)
	feedTransformerEvent(t, tr, map[string]interface{}{
		"type": "content_block_delta", "index": float64(5),
		"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": half},
	})
	feedTransformerEvent(t, tr, map[string]interface{}{
		"type": "content_block_delta", "index": float64(5),
		"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": half},
	})
	block := tr.blockMap[5]
	if block == nil || block.inputJSON.Len() != deferredInputMaxBytes {
		t.Fatalf("accumulated %d bytes, want exactly the cap", func() int {
			if block == nil {
				return -1
			}
			return block.inputJSON.Len()
		}())
	}
	// Over-cap deltas are dropped whole (the accumulator stays capped).
	feedTransformerEvent(t, tr, map[string]interface{}{
		"type": "content_block_delta", "index": float64(5),
		"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": "zzz"},
	})
	if block.inputJSON.Len() != deferredInputMaxBytes {
		t.Fatalf("post-overrun accumulation = %d bytes, want still the cap", block.inputJSON.Len())
	}
	out := feedTransformerEvent(t, tr, map[string]interface{}{"type": "content_block_stop", "index": float64(5)})
	if !strings.Contains(out, "[tool search: web_search]") || strings.Contains(out, "qqqq") {
		t.Fatalf("stop chunk = %q, want the name-only fail-closed marker", out)
	}
}

// Review round 2 (M1/M-L5): accumulation is capped — an upstream streaming
// more than deferredInputMaxBytes of partial_json gets the name-only marker
// (fail closed), and a repeated content_block_stop cannot re-emit.
func TestAnthropicTransformerServerToolUseAccumulationBounded(t *testing.T) {
	tr := NewAnthropicTransformer()
	if out := feedTransformerEvent(t, tr, map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(4),
		"content_block": map[string]interface{}{
			"type": "server_tool_use",
			"id":   "srvtoolu_4",
			"name": "web_search",
		},
	}); out != "" {
		t.Fatalf("start chunk = %q, want consumed", out)
	}
	overflow := strings.Repeat("x", deferredInputMaxBytes+1024)
	if out := feedTransformerEvent(t, tr, map[string]interface{}{
		"type":  "content_block_delta",
		"index": float64(4),
		"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": overflow},
	}); out != "" {
		t.Fatalf("delta chunk = %q, want consumed", out)
	}
	out := feedTransformerEvent(t, tr, map[string]interface{}{"type": "content_block_stop", "index": float64(4)})
	if strings.Contains(out, "xxxx") || !strings.Contains(out, "[tool search: web_search]") {
		t.Fatalf("stop chunk = %q (len %d), want the name-only marker with no overflow payload", out, len(out))
	}

	// A repeated stop for the same index must not re-emit.
	if out := feedTransformerEvent(t, tr, map[string]interface{}{"type": "content_block_stop", "index": float64(4)}); out != "" {
		t.Fatalf("repeat stop chunk = %q, want consumed (no duplicate marker)", out)
	}
}

// Review round 2 (L5): a stop whose index is missing or malformed must not
// fall back to index 0 and emit a phantom marker for block 0.
func TestAnthropicTransformerServerToolUseStopRequiresIndex(t *testing.T) {
	tr := NewAnthropicTransformer()
	feedTransformerEvent(t, tr, map[string]interface{}{
		"type":  "content_block_start",
		"index": float64(0),
		"content_block": map[string]interface{}{
			"type": "server_tool_use",
			"id":   "srvtoolu_0",
			"name": "web_search",
		},
	})
	if out := feedTransformerEvent(t, tr, map[string]interface{}{"type": "content_block_stop"}); out != "" {
		t.Fatalf("stop without index emitted %q, want consumed", out)
	}
}
