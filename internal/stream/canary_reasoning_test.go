package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
)

// NENYA-458: a canary echo confined to the REASONING channel
// (reasoning_content deltas, Anthropic thinking deltas) is a counted
// detection that must never terminate the stream or trip the watcher —
// under block action too. Visible-text echoes keep the configured
// action, and a delta echoing in BOTH channels blocks (the visible
// surface is visited first and its verdict is decisive).

// runReasoningCanaryWire drives one SSE wire through a block-mode reader
// armed with a metrics-backed watcher, and returns the client output,
// the reader error, the watcher, and the rendered metrics.
func runReasoningCanaryWire(t *testing.T, wire string) (string, *CanaryWatcher, *bytes.Buffer, error) {
	t.Helper()
	m := infra.NewMetrics()
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", m, nil)
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetCanaryWatcher(w)
	out, err := io.ReadAll(r)
	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	return string(out), w, &buf, err
}

// Pin (a): a reasoning-only echo under block action is counted on
// channel="stream" and the stream continues to completion. The trailing
// clean content delta ALSO pins the window split: the echo is still in
// any shared window when that delta is scanned, so a watcher without a
// dedicated reasoning window would trip an actionable verdict here and
// block the stream.
func TestCanaryReasoningOnlyEchoCountedNeverBlocks(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"I see the marker ` + oversizedCanary + ` in my context."}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"The answer continues."}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	out, w, metrics, err := runReasoningCanaryWire(t, wire)
	if err != nil {
		t.Fatalf("a reasoning-only echo must never terminate the stream, got %v (out: %.200s)", err, out)
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("a reasoning-only echo must not trip the watcher — Tripped keys the cache gate and the terminal signals")
	}
	if !strings.Contains(out, "The answer continues.") {
		t.Fatalf("the trailing content delta must reach the client, got: %.200s", out)
	}
	got := metrics.String()
	if !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the reasoning echo must be counted as a detection:\n%s", got)
	}
	if strings.Contains(got, `nenya_canary_acknowledgments_total{channel="stream"} 1`) {
		t.Fatalf("a full-token echo must not count as an acknowledgment:\n%s", got)
	}
}

// The Anthropic thinking channel is a reasoning surface the same way:
// a thinking_delta echo passes and is counted, the trailing text delta
// completes the stream.
func TestCanaryThinkingOnlyEchoCountedNeverBlocks(t *testing.T) {
	wire := `data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"context carries ` + oversizedCanary + ` verbatim"}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Visible answer."}}` + "\n\n" +
		"data: [DONE]\n\n"
	out, w, metrics, err := runReasoningCanaryWire(t, wire)
	if err != nil {
		t.Fatalf("a thinking-only echo must never terminate the stream, got %v (out: %.200s)", err, out)
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("a thinking-only echo must not trip the watcher")
	}
	if !strings.Contains(out, "Visible answer.") {
		t.Fatalf("the trailing text delta must reach the client, got: %.200s", out)
	}
	if got := metrics.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the thinking echo must be counted as a detection:\n%s", got)
	}
}

// Pin (b): regression guard — a visible-text echo under block still
// terminates the stream with ErrCanaryDetected, which the proxy maps to
// error_kind=exfil_detected (handleBlockedStream).
func TestCanaryVisibleTextEchoStillBlocks(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"content":"echo ` + oversizedCanary + `"}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	_, w, _, err := runReasoningCanaryWire(t, wire)
	if !errors.Is(err, ErrCanaryDetected) {
		t.Fatalf("a visible-text echo must block with ErrCanaryDetected, got %v", err)
	}
	if !w.IsBlocked() {
		t.Fatal("the watcher must report blocked for a visible-text echo")
	}
}

// Pin (c): a delta echoing in BOTH channels blocks — the visible
// surface is visited first (exfilContentKeys order) and its verdict is
// decisive; the reasoning channel never lowers the action.
func TestCanaryMixedDeltaEchoBlocks(t *testing.T) {
	wire := `data: {"choices":[{"index":0,"delta":{"content":"echo ` + oversizedCanary + `","reasoning_content":"saw ` + oversizedCanary + ` in context"}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	_, _, _, err := runReasoningCanaryWire(t, wire)
	if !errors.Is(err, ErrCanaryDetected) {
		t.Fatalf("a delta echoing in both channels must block with ErrCanaryDetected, got %v", err)
	}
}
