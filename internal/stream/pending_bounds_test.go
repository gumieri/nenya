package stream

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// NENYA-498 pins: the client-facing pending tool-call reassembly buffer
// (tcState.pending) is bounded. An identity whose buffered arguments would
// breach a bound is evicted WHOLE — never truncated — and the index is
// poisoned for that identity: every later fragment, including the
// name-arrival chunk, is dropped, so the client never receives a call
// assembled from a partial argument string.

// newBoundedReader builds a passthrough reader with the pending-buffer
// bounds lowered for testing.
func newBoundedReader(t *testing.T, maxEntry, maxTotal, maxEntries int, lines []string) *SSETransformingReader {
	t.Helper()
	input := strings.Join(lines, "\n\n") + "\n\n"
	reader := NewSSETransformingReader(strings.NewReader(input), nil, context.Background())
	reader.tcState.mu.Lock()
	reader.tcState.maxEntryBytes = maxEntry
	reader.tcState.maxTotalBytes = maxTotal
	reader.tcState.maxEntries = maxEntries
	reader.tcState.mu.Unlock()
	return reader
}

// forwardedChunks drains the reader and returns the forwarded JSON chunks.
func forwardedChunks(t *testing.T, r *SSETransformingReader) []map[string]interface{} {
	t.Helper()
	out, err := io.ReadAll(r)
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

func argsFragment(idx int, id, args string) string {
	tc := `"index":` + itoa(idx) + `,"function":{"arguments":"` + args + `"}`
	if id != "" {
		tc = `"id":"` + id + `",` + tc
	}
	return `data: {"choices":[{"delta":{"tool_calls":[{` + tc + `}]}}]}`
}

func nameChunk(idx int, id, name, args string) string {
	tc := `"index":` + itoa(idx) + `,"function":{"name":"` + name + `","arguments":"` + args + `"}`
	if id != "" {
		tc = `"id":"` + id + `",` + tc
	}
	return `data: {"choices":[{"delta":{"tool_calls":[{` + tc + `}]}}]}`
}

func itoa(n int) string {
	return json.Number(jsonInt(n)).String()
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// TestPendingToolCallArgsBoundPerEntry is the NENYA-498 pin: fragments whose
// concatenation exceeds the per-entry bound evict the buffered identity —
// the name-arrival chunk is dropped too, so NO call reaches the client
// (pre-fix: the fragments merged and forwarded an oversized argument
// string).
func TestPendingToolCallArgsBoundPerEntry(t *testing.T) {
	r := newBoundedReader(t, 64, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		argsFragment(0, "", strings.Repeat("y", 40)),
		nameChunk(0, "", "c", "2}"),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 0 {
		t.Fatalf("identity over the per-entry bound must be dropped wholesale, got %d call(s): %v", len(tcs), tcs)
	}
}

// TestPendingToolCallArgsBoundSingleOversizedFragment: a first fragment
// already over the bound poisons the identity before any byte is buffered.
func TestPendingToolCallArgsBoundSingleOversizedFragment(t *testing.T) {
	r := newBoundedReader(t, 16, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		nameChunk(0, "", "c", ""),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 0 {
		t.Fatalf("oversized first fragment must poison the identity, got %d call(s): %v", len(tcs), tcs)
	}
}

// TestPendingToolCallArgsBoundTotal: the stream-total bound covers all open
// entries — a second identity whose fragment would breach it is evicted
// while the first still completes normally.
func TestPendingToolCallArgsBoundTotal(t *testing.T) {
	r := newBoundedReader(t, 1<<20, 64, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		argsFragment(1, "up_b", strings.Repeat("y", 40)),
		nameChunk(0, "", "a", ""),
		nameChunk(1, "", "b", ""),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 1 {
		t.Fatalf("exactly the under-bound identity must survive, got %d call(s): %v", len(tcs), tcs)
	}
	first, _ := tcs[0].(map[string]interface{})
	if id, _ := first["id"].(string); id != "up_a" {
		t.Fatalf("surviving call id = %q, want up_a", id)
	}
}

// TestPendingToolCallArgsBoundEntries: a saturated entry table poisons the
// NEW identity (a mid-stream buffer start would assemble broken JSON) while
// the already-buffered identity still completes.
func TestPendingToolCallArgsBoundEntries(t *testing.T) {
	r := newBoundedReader(t, 1<<20, 1<<20, 1, []string{
		argsFragment(0, "up_a", "aaaa"),
		argsFragment(1, "up_b", "bbbb"),
		nameChunk(0, "", "a", ""),
		nameChunk(1, "", "b", ""),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 1 {
		t.Fatalf("exactly the buffered identity must survive saturation, got %d call(s): %v", len(tcs), tcs)
	}
	first, _ := tcs[0].(map[string]interface{})
	if id, _ := first["id"].(string); id != "up_a" {
		t.Fatalf("surviving call id = %q, want up_a", id)
	}
}

// TestPendingToolCallArgsBoundAtCapBoundary: at-cap (not over) still merges
// intact — the bound is an upper limit, not an off-by-one.
func TestPendingToolCallArgsBoundAtCapBoundary(t *testing.T) {
	r := newBoundedReader(t, 16, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 16)),
		nameChunk(0, "", "c", ""),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 1 {
		t.Fatalf("at-cap identity must be forwarded, got %d call(s): %v", len(tcs), tcs)
	}
	fn, _ := tcs[0].(map[string]interface{})["function"].(map[string]interface{})
	if args, _ := fn["arguments"].(string); args != strings.Repeat("x", 16) {
		t.Fatalf("at-cap arguments drifted: %q", args)
	}
}

// TestPendingToolCallArgsBoundNewIDClearsPoison: a NEW valid identity
// claiming a poisoned index starts fresh (NENYA-479 takeover semantics) —
// the poison is per-identity, never per-index forever.
func TestPendingToolCallArgsBoundNewIDClearsPoison(t *testing.T) {
	r := newBoundedReader(t, 16, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		argsFragment(0, "up_b", "kkkk"),
		nameChunk(0, "", "b", ""),
	})
	tcs := toolCallsFrom(forwardedChunks(t, r), 0)
	if len(tcs) != 1 {
		t.Fatalf("the takeover identity must be forwarded, got %d call(s): %v", len(tcs), tcs)
	}
	first, _ := tcs[0].(map[string]interface{})
	if id, _ := first["id"].(string); id != "up_b" {
		t.Fatalf("takeover call id = %q, want up_b", id)
	}
	fn, _ := first["function"].(map[string]interface{})
	if args, _ := fn["arguments"].(string); args != "kkkk" {
		t.Fatalf("takeover call must assemble only its own identity's fragments, got %q", args)
	}
}

// TestPendingToolCallOverflowCallback: each bound breach fires the overflow
// callback with the breached bound's name — the counter's wiring path.
func TestPendingToolCallOverflowCallback(t *testing.T) {
	r := newBoundedReader(t, 16, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		argsFragment(1, "up_b", strings.Repeat("y", 40)),
	})
	var got []string
	r.SetToolCallOverflowCallback(func(bound string) { got = append(got, bound) })
	forwardedChunks(t, r)
	if len(got) != 2 {
		t.Fatalf("expected 2 overflow reports (one per poisoned identity), got %v", got)
	}
	for _, bound := range got {
		if bound != "per_entry" {
			t.Fatalf("bound = %q, want per_entry", bound)
		}
	}
}
