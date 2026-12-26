package stream

import (
	"strings"
	"testing"
)

// TestPendingToolCallArgsBoundDefaultCap is the NENYA-498 behavioral pin at
// the shipped cap scale: argument-only fragments whose concatenation exceeds
// DefaultToolArgsMaxBytes must evict the buffered identity — the
// name-arrival chunk is dropped too, so NO call reaches the client. The
// pre-fix buffer was unbounded and forwarded the merged oversized string.
func TestPendingToolCallArgsBoundDefaultCap(t *testing.T) {
	half := DefaultToolArgsMaxBytes/2 + 64 // two fragments = cap + 128
	chunks := normalizeChunks(t, []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"up_a","function":{"arguments":"` + strings.Repeat("x", half) + `"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"` + strings.Repeat("y", half) + `"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"c","arguments":"2}"}}]}}]}`,
	})
	tcs := toolCallsFrom(chunks, 0)
	if len(tcs) != 0 {
		fn, _ := tcs[0].(map[string]interface{})["function"].(map[string]interface{})
		args, _ := fn["arguments"].(string)
		t.Fatalf("identity over the per-entry bound must be dropped wholesale, got %d call(s) with %d buffered bytes forwarded", len(tcs), len(args))
	}
}
