package stream

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/nenya/internal/util"
)

// normalizeChunks feeds SSE data lines through a passthrough reader and
// returns the forwarded JSON chunks.
func normalizeChunks(t *testing.T, lines []string) []map[string]interface{} {
	t.Helper()
	input := strings.Join(lines, "\n\n") + "\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	out, err := io.ReadAll(reader)
	if err != nil && err != io.EOF {
		t.Fatalf("unexpected read error: %v", err)
	}
	var chunks []map[string]interface{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || line == "data: [DONE]" {
			continue
		}
		var c map[string]interface{}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &c); err != nil {
			t.Fatalf("forwarded non-JSON data line: %q (%v)", line, err)
		}
		chunks = append(chunks, c)
	}
	return chunks
}

func toolCallsFrom(chunks []map[string]interface{}, choiceIdx int) []interface{} {
	var out []interface{}
	for _, c := range chunks {
		choices, _ := c["choices"].([]interface{})
		if len(choices) <= choiceIdx {
			continue
		}
		choice, _ := choices[choiceIdx].(map[string]interface{})
		delta, _ := choice["delta"].(map[string]interface{})
		if tcs, ok := delta["tool_calls"].([]interface{}); ok {
			out = append(out, tcs...)
		}
	}
	return out
}

// TestToolCallIdentity_OmittedIndexFallsBackToArrayPosition pins the
// be1763e5 rule: two calls in one delta without index fields get distinct
// deterministic IDs from their array positions — never 0-for-all.
func TestToolCallIdentity_OmittedIndexFallsBackToArrayPosition(t *testing.T) {
	chunks := normalizeChunks(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[` +
			`{"id":"","function":{"name":"read_file","arguments":"{}"}},` +
			`{"id":"","function":{"name":"write_file","arguments":"{}"}}]}}]}`,
	})
	tcs := toolCallsFrom(chunks, 0)
	if len(tcs) != 2 {
		t.Fatalf("expected both tool calls forwarded, got %d", len(tcs))
	}
	id0, _ := tcs[0].(map[string]interface{})["id"].(string)
	id1, _ := tcs[1].(map[string]interface{})["id"].(string)
	if id0 != util.SyntheticToolCallID(0) {
		t.Errorf("first call should take call_0, got %q", id0)
	}
	if id1 != util.SyntheticToolCallID(1) {
		t.Errorf("second call must fall back to array position (call_1), got %q", id1)
	}
}

// TestToolCallIdentity_DuplicateUpstreamIDDeconflicted pins db143aeb: an
// upstream ID already claimed by another index is deterministically
// re-keyed — first claimant keeps it, the later one gets the synthetic ID.
func TestToolCallIdentity_DuplicateUpstreamIDDeconflicted(t *testing.T) {
	chunks := normalizeChunks(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[` +
			`{"index":0,"id":"upstream_x","function":{"name":"a","arguments":"{}"}},` +
			`{"index":1,"id":"upstream_x","function":{"name":"b","arguments":"{}"}}]}}]}`,
	})
	tcs := toolCallsFrom(chunks, 0)
	if len(tcs) != 2 {
		t.Fatalf("expected both tool calls forwarded, got %d", len(tcs))
	}
	id0, _ := tcs[0].(map[string]interface{})["id"].(string)
	id1, _ := tcs[1].(map[string]interface{})["id"].(string)
	if id0 != "upstream_x" {
		t.Errorf("first claimant must keep the upstream ID, got %q", id0)
	}
	if id1 != util.SyntheticToolCallID(1) {
		t.Errorf("duplicate must be re-keyed deterministically, got %q", id1)
	}
}

// TestToolCallIdentity_InvalidIDsReplaced covers empty, non-string, and
// oversized upstream IDs — all replaced with the deterministic synthetic ID.
func TestToolCallIdentity_InvalidIDsReplaced(t *testing.T) {
	oversized := strings.Repeat("x", 200)
	chunks := normalizeChunks(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[` +
			`{"index":0,"id":"","function":{"name":"a","arguments":"{}"}},` +
			`{"index":1,"id":` + mustJSON(t, oversized) + `,"function":{"name":"b","arguments":"{}"}}]}}]}`,
	})
	tcs := toolCallsFrom(chunks, 0)
	if len(tcs) != 2 {
		t.Fatalf("expected both tool calls forwarded, got %d", len(tcs))
	}
	for i, want := range []string{
		util.SyntheticToolCallID(0),
		util.SyntheticToolCallID(1),
	} {
		got, _ := tcs[i].(map[string]interface{})["id"].(string)
		if got != want {
			t.Errorf("call %d: expected %q, got %q", i, want, got)
		}
	}
}

// TestToolCallIdentity_ValidIDsPreserved checks round-trip stability: valid
// upstream IDs pass through untouched — ThoughtSigCache replay keys on them.
func TestToolCallIdentity_ValidIDsPreserved(t *testing.T) {
	chunks := normalizeChunks(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_abc123","function":{"name":"a","arguments":"{}"}}]}}]}`,
	})
	tcs := toolCallsFrom(chunks, 0)
	if len(tcs) != 1 {
		t.Fatalf("expected the call forwarded, got %d", len(tcs))
	}
	if id, _ := tcs[0].(map[string]interface{})["id"].(string); id != "call_abc123" {
		t.Errorf("valid upstream ID must be preserved, got %q", id)
	}
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestBufferPendingToolCall_ConcatenatesArgsBeforeName pins NENYA-496:
// argument-only fragments arriving BEFORE the name for one identity must
// concatenate — the pre-fix overwrite kept only the last chunk and shipped
// broken JSON to the tool. A fragment carrying a DIFFERENT valid id is the
// NENYA-479 takeover shape: it replaces (starts a new call), never merges
// across identities.
func TestBufferPendingToolCall_ConcatenatesArgsBeforeName(t *testing.T) {
	t.Run("args-only fragments before the name concatenate", func(t *testing.T) {
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_c","function":{"arguments":"{\"a\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1,\"b\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"c","arguments":"2}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 1 {
			t.Fatalf("expected exactly 1 complete tool call, got %d: %v", len(tcs), tcs)
		}
		first, _ := tcs[0].(map[string]interface{})
		if id, _ := first["id"].(string); id != "up_c" {
			t.Fatalf("call id = %q, want up_c (first id wins)", id)
		}
		fn, _ := first["function"].(map[string]interface{})
		if name, _ := fn["name"].(string); name != "c" {
			t.Fatalf("call name = %v, want c", fn["name"])
		}
		if args, _ := fn["arguments"].(string); args != `{"a":1,"b":2}` {
			t.Fatalf("call arguments = %q, want the concatenation {\"a\":1,\"b\":2}", args)
		}
	})

	t.Run("a different valid id still replaces (NENYA-479 takeover)", func(t *testing.T) {
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"arguments":"{\"old\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_b","function":{"arguments":"{\"new\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"b","arguments":"1}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 1 {
			t.Fatalf("expected exactly 1 complete tool call, got %d: %v", len(tcs), tcs)
		}
		first, _ := tcs[0].(map[string]interface{})
		if id, _ := first["id"].(string); id != "up_b" {
			t.Fatalf("call id = %q, want up_b (the new identity replaces, not merges)", id)
		}
		fn, _ := first["function"].(map[string]interface{})
		if args, _ := fn["arguments"].(string); args != `{"new":1}` {
			t.Fatalf("call arguments = %q, want the NEW identity's {\"new\":1} — no cross-identity merge", args)
		}
	})
}

// TestToolCallIdentity_ReusedIndexStartsNewAccumulator pins NENYA-479: a
// valid, not-yet-claimed ID arriving at an index whose accumulator belongs
// to a different call marks a NEW tool call on a reused index — its
// fragments are neither leaked through the seen-index passthrough nor
// merged with the previous call's buffered arguments.
func TestToolCallIdentity_ReusedIndexStartsNewAccumulator(t *testing.T) {
	t.Run("new identity fragments are buffered and merged, not leaked", func(t *testing.T) {
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"name":"a","arguments":"{}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_b","function":{"arguments":"{\"x\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_b","function":{"name":"b","arguments":"1}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 2 {
			t.Fatalf("expected exactly 2 complete tool calls (old + new), got %d: %v", len(tcs), tcs)
		}
		second, _ := tcs[1].(map[string]interface{})
		if id, _ := second["id"].(string); id != "up_b" {
			t.Fatalf("second call id = %q, want up_b", id)
		}
		fn, _ := second["function"].(map[string]interface{})
		if name, _ := fn["name"].(string); name != "b" {
			t.Fatalf("second call name = %v, want b", fn["name"])
		}
		if args, _ := fn["arguments"].(string); args != `{"x":1}` {
			t.Fatalf("second call arguments = %q, want merged {\"x\":1}", args)
		}
	})

	t.Run("abandoned pending arguments do not bleed into the new identity", func(t *testing.T) {
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"arguments":"{\"leak\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_b","function":{"name":"b","arguments":"1}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 1 {
			t.Fatalf("expected exactly 1 tool call (the new identity), got %d", len(tcs))
		}
		first, _ := tcs[0].(map[string]interface{})
		if id, _ := first["id"].(string); id != "up_b" {
			t.Fatalf("call id = %q, want up_b", id)
		}
		fn, _ := first["function"].(map[string]interface{})
		if args, _ := fn["arguments"].(string); args != "1}" {
			t.Fatalf("new call arguments = %q, want exactly 1} with no bleed of {\"leak\":", args)
		}
	})

	t.Run("same-identity continuations still pass through unglued", func(t *testing.T) {
		// Regression guard for the normal split-arguments flow: later
		// chunks with no id, or the same claimed id, are continuations —
		// never mistaken for a new identity.
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"name":"a","arguments":"{\"a\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1,\"b\":2}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"arguments":""}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 3 {
			t.Fatalf("continuation chunks must pass through: got %d tcs, want 3", len(tcs))
		}
	})

	t.Run("args-first fragment without an id keeps its prefix through the late id", func(t *testing.T) {
		// Regression pin for the round-1 blocker: fragment 1 has no id and
		// buffers under the SYNTHESIZED id for the index; fragment 2 brings
		// the late claimed id — the takeover must not drop the synthetic-id
		// pending (it may be the same call's own prefix), or the prefix is
		// silently lost and broken JSON ships to the tool.
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"cmd\":"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_b","function":{"name":"b","arguments":"1}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 1 {
			t.Fatalf("expected exactly 1 merged tool call, got %d: %v", len(tcs), tcs)
		}
		only, _ := tcs[0].(map[string]interface{})
		if id, _ := only["id"].(string); id != "up_b" {
			t.Fatalf("call id = %q, want up_b (authoritative, no synthetic inheritance)", id)
		}
		fn, _ := only["function"].(map[string]interface{})
		if args, _ := fn["arguments"].(string); args != `{"cmd":1}` {
			t.Fatalf("call arguments = %q, want merged {\"cmd\":1} (prefix must survive the takeover)", args)
		}
	})

	t.Run("new identity claims the index from a synthetic-id owner", func(t *testing.T) {
		// Documentation pin: GREEN on both sides of the fix — complete
		// id+name+args fragments forward identically pre/post takeover —
		// but it fixes the expected synthetic-owner + claimed-new-identity
		// outcome so a passthrough regression here cannot hide.
		chunks := normalizeChunks(t, []string{
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"","function":{"name":"a","arguments":"{}"}}]}}]}`,
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_z","function":{"name":"z","arguments":"{}"}}]}}]}`,
		})
		tcs := toolCallsFrom(chunks, 0)
		if len(tcs) != 2 {
			t.Fatalf("expected both calls forwarded, got %d", len(tcs))
		}
		first, _ := tcs[0].(map[string]interface{})
		if id, _ := first["id"].(string); id != util.SyntheticToolCallID(0) {
			t.Fatalf("first call id = %q, want synthetic", id)
		}
		second, _ := tcs[1].(map[string]interface{})
		if id, _ := second["id"].(string); id != "call_z" {
			t.Fatalf("second call id = %q, want call_z", id)
		}
	})
}
