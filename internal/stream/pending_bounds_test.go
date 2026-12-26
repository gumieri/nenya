package stream

import (
	"context"
	"encoding/json"
	"io"
	"strconv"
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
	if err != nil {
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
	tc := `"index":` + strconv.Itoa(idx) + `,"function":{"arguments":"` + args + `"}`
	if id != "" {
		tc = `"id":"` + id + `",` + tc
	}
	return `data: {"choices":[{"delta":{"tool_calls":[{` + tc + `}]}}]}`
}

func nameChunk(idx int, id, name, args string) string {
	tc := `"index":` + strconv.Itoa(idx) + `,"function":{"name":"` + name + `","arguments":"` + args + `"}`
	if id != "" {
		tc = `"id":"` + id + `",` + tc
	}
	return `data: {"choices":[{"delta":{"tool_calls":[{` + tc + `}]}}]}`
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

// TestPendingToolCallArgsBoundTakeoverByteAccounting pins the round-2
// exactness fix: a new valid id taking over an index whose pending entry
// carries a synthetic id (the shape dropReusedIndexState deliberately
// keeps) discards the old entry's BYTE ACCOUNTING when the create
// overwrites it — repeated takeovers must not pump the stream-total budget
// with ghost bytes.
func TestPendingToolCallArgsBoundTakeoverByteAccounting(t *testing.T) {
	r := newBoundedReader(t, 1<<20, 1<<20, 256, []string{
		argsFragment(0, "", strings.Repeat("x", 64)),
		argsFragment(0, "up_a", strings.Repeat("y", 64)),
		argsFragment(0, "up_b", strings.Repeat("z", 64)),
	})
	forwardedChunks(t, r)
	r.tcState.mu.RLock()
	got := r.tcState.pendingTotalBytes()
	r.tcState.mu.RUnlock()
	// Only the LAST identity's fragment is buffered: each takeover
	// overwrites the accumulator wholesale.
	if got != 64 {
		t.Fatalf("pendingTotalBytes() = %d, want 64 (ghost bytes from overwritten entries must not accumulate)", got)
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

// TestPendingToolCallOverflowTelemetryMatrix covers the full bound label
// vocabulary (per_entry | total | entries) plus the end-of-stream loss
// telemetry: every poisoned identity is counted by overflowedToolCallCount
// after the drain (NENYA-498 review round 1, finding 4).
func TestPendingToolCallOverflowTelemetryMatrix(t *testing.T) {
	cases := []struct {
		name       string
		maxEntry   int
		maxTotal   int
		maxEntries int
		lines      []string
		wantBound  string
		wantCount  int
	}{
		{
			name:     "per_entry via a single oversized fragment",
			maxEntry: 16, maxTotal: 1 << 20, maxEntries: 256,
			lines: []string{
				argsFragment(0, "up_a", strings.Repeat("x", 40)),
				nameChunk(0, "", "a", ""),
			},
			wantBound: "per_entry", wantCount: 1,
		},
		{
			name:     "total via a second identity",
			maxEntry: 1 << 20, maxTotal: 64, maxEntries: 256,
			lines: []string{
				argsFragment(0, "up_a", strings.Repeat("x", 40)),
				argsFragment(1, "up_b", strings.Repeat("y", 40)),
			},
			wantBound: "total", wantCount: 1,
		},
		{
			name:     "entries via a saturated table",
			maxEntry: 1 << 20, maxTotal: 1 << 20, maxEntries: 1,
			lines: []string{
				argsFragment(0, "up_a", "aaaa"),
				argsFragment(1, "up_b", "bbbb"),
			},
			wantBound: "entries", wantCount: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newBoundedReader(t, tc.maxEntry, tc.maxTotal, tc.maxEntries, tc.lines)
			var bounds []string
			r.SetToolCallOverflowCallback(func(bound string) { bounds = append(bounds, bound) })
			forwardedChunks(t, r)
			if len(bounds) != 1 || bounds[0] != tc.wantBound {
				t.Fatalf("callback bounds = %v, want [%s]", bounds, tc.wantBound)
			}
			if got := r.overflowedToolCallCount(); got != tc.wantCount {
				t.Fatalf("overflowedToolCallCount() = %d, want %d (end-of-stream telemetry)", got, tc.wantCount)
			}
		})
	}
}

// TestPendingToolCallOverflowResetWithCounters pins the pooled-reader reset
// contract (NENYA-498 review round 1, finding 1): ResetCounters clears the
// poison map (and the byte accounting) so a reused reader never inherits the
// prior stream's poisoned indexes — and the overflow hook follows the
// one-shot convention (cleared; the stream build site re-registers it).
func TestPendingToolCallOverflowResetWithCounters(t *testing.T) {
	r := newBoundedReader(t, 16, 1<<20, 256, []string{
		argsFragment(0, "up_a", strings.Repeat("x", 40)),
		nameChunk(0, "", "a", ""),
	})
	forwardedChunks(t, r)
	if got := r.overflowedToolCallCount(); got != 1 {
		t.Fatalf("pre-reset overflowedToolCallCount() = %d, want 1", got)
	}
	r.ResetCounters()
	if got := r.overflowedToolCallCount(); got != 0 {
		t.Fatalf("post-reset overflowedToolCallCount() = %d, want 0 (pooled reader must not inherit poison)", got)
	}
	r.tcState.mu.RLock()
	cleared := r.tcState.onOverflow == nil && r.tcState.pendingBytes == 0
	r.tcState.mu.RUnlock()
	if !cleared {
		t.Fatal("post-reset onOverflow must be cleared (re-register convention) and pendingBytes zeroed")
	}
}
