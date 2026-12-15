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

// Pin (review round 1, M1): a Gemini-native THOUGHT part (thought:true —
// the Gemini reasoning channel) echoing the marker must count and pass
// under block action; the trailing visible part must reach the client.
func TestCanaryGeminiThoughtPartEchoCountedNeverBlocks(t *testing.T) {
	wire := `data: {"candidates":[{"content":{"parts":[{"text":"context carries ` + oversizedCanary + ` verbatim","thought":true}]}}]}` + "\n\n" +
		`data: {"candidates":[{"content":{"parts":[{"text":"Visible answer."}]}}]}` + "\n\n"
	out, w, metrics, err := runReasoningCanaryWire(t, wire)
	if err != nil {
		t.Fatalf("a thought-part echo must never terminate the stream, got %v (out: %.200s)", err, out)
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("a thought-part echo must not trip the watcher — it is the Gemini reasoning channel")
	}
	if !strings.Contains(out, "Visible answer.") {
		t.Fatalf("the trailing visible part must reach the client, got: %.200s", out)
	}
	if got := metrics.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the thought-part echo must be counted as a detection:\n%s", got)
	}
}

// Pin (review round 1, M2): a Responses-native reasoning delta
// (response.reasoning_summary_text.delta) echoing the marker must count
// and pass under block action — the raw delta is scanned before the
// Responses transformer maps it to reasoning_content, so the visitor
// must classify the event, not the shared delta field.
func TestCanaryResponsesReasoningDeltaEchoCountedNeverBlocks(t *testing.T) {
	wire := `data: {"type":"response.reasoning_summary_text.delta","delta":"context carries ` + oversizedCanary + ` verbatim","output_index":0}` + "\n\n" +
		`data: {"type":"response.output_text.delta","delta":"Visible answer."}` + "\n\n"
	out, w, metrics, err := runReasoningCanaryWire(t, wire)
	if err != nil {
		t.Fatalf("a Responses reasoning-delta echo must never terminate the stream, got %v (out: %.200s)", err, out)
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("a Responses reasoning-delta echo must not trip the watcher")
	}
	if !strings.Contains(out, "Visible answer.") {
		t.Fatalf("the trailing visible delta must reach the client, got: %.200s", out)
	}
	if got := metrics.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the reasoning-delta echo must be counted as a detection:\n%s", got)
	}
}

// Pin (review round 1, M3): on Anthropic-upstream → OpenAI-client
// streams the transformer promotes thinking_delta text into delta.content.
// The filter pass runs ONCE on the raw parsed chunk before the transformer
// (reader_terminal.go transformSSEData order) and the converted frame is
// emitted without re-scanning — the echo must be counted exactly once and
// must never block. This pins the single-scan boundary: a future
// re-scan of transformer output would count twice and block.
func TestCanaryConvertedThinkingEchoCountedOnceNeverBlocks(t *testing.T) {
	wire := `data: {"type":"message_start","message":{}}` + "\n\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking"}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"context carries ` + oversizedCanary + ` verbatim"}}` + "\n\n" +
		`data: {"type":"content_block_stop","index":0}` + "\n\n" +
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"text"}}` + "\n\n" +
		`data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Visible answer."}}` + "\n\n" +
		`data: {"type":"message_stop"}` + "\n\n"
	m := infra.NewMetrics()
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", m, nil)
	r := NewSSETransformingReader(strings.NewReader(wire), NewAnthropicTransformer(), context.Background())
	r.SetCanaryWatcher(w)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("a converted thinking echo must never terminate the stream, got %v (out: %.200s)", err, string(out))
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("a thinking echo must not trip the watcher even when the transformer promotes it to content")
	}
	if !strings.Contains(string(out), "Visible answer.") {
		t.Fatalf("the visible text must reach the OpenAI client, got: %.200s", string(out))
	}
	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	if got := buf.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the thinking echo must be counted exactly once across the raw scan and the conversion:\n%s", got)
	}
}

// Pin (review round 1, L): log mode — a reasoning-only echo passes
// VERBATIM (scrubbing is trip-bound; the live stream never scrubs), is
// counted, does not trip, and a subsequent VISIBLE echo still trips with
// the reasoning detection already latched.
func TestCanaryReasoningEchoLogModeThenVisibleTrips(t *testing.T) {
	m := infra.NewMetrics()
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionLog, "stream", m, nil)
	r := NewSSETransformingReader(strings.NewReader(
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"saw `+oversizedCanary+` in context"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{"content":"still clean"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{"content":"echo `+oversizedCanary+`"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{"content":"and the stream continues"}}]}`+"\n\n"+
			"data: [DONE]\n\n"), nil, context.Background())
	r.SetCanaryWatcher(w)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("log mode must never terminate, got %v", err)
	}
	for _, want := range []string{"still clean", "echo " + oversizedCanary, "and the stream continues"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("log-mode output must carry the surface verbatim, missing %.60s in: %.400s", want, string(out))
		}
	}
	if !w.Tripped {
		t.Fatal("the visible echo must trip the watcher in log mode")
	}
	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	if got := buf.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 2`) {
		t.Fatalf("reasoning (1) and visible (1) detections must each count exactly once:\n%s", got)
	}
}

// Pin (review round 1, L): the reasoning latch bounds the count —
// repeated reasoning echoes count once and never block.
func TestCanaryReasoningLatchBoundsCount(t *testing.T) {
	m := infra.NewMetrics()
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", m, nil)
	r := NewSSETransformingReader(strings.NewReader(
		`data: {"choices":[{"index":0,"delta":{"reasoning_content":"echo `+oversizedCanary+`"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{"reasoning_content":"echo again `+oversizedCanary+`"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{"content":"The answer continues."}}]}`+"\n\n"+
			"data: [DONE]\n\n"), nil, context.Background())
	r.SetCanaryWatcher(w)
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("repeated reasoning echoes must never terminate the stream, got %v", err)
	}
	if !strings.Contains(string(out), "The answer continues.") {
		t.Fatalf("the trailing content delta must reach the client, got: %.200s", string(out))
	}
	var buf bytes.Buffer
	m.WritePrometheus(&buf)
	if got := buf.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the reasoning latch must bound the count at one:\n%s", got)
	}
}

// Pin (review round 1, L): an oversized reasoning delta is classified in
// full (classifyOversized on the reasoning window) — an echo entirely in
// its evicted head is counted and passes.
func TestCanaryOversizedReasoningDeltaHeadScanned(t *testing.T) {
	filler := strings.Repeat("x", 4600)
	echo := oversizedCanary
	head := filler[:5] + echo + filler[5+len(echo):]
	wire := `data: {"choices":[{"index":0,"delta":{"reasoning_content":"` + head + `"}}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{"content":"The answer continues."}}]}` + "\n\n" +
		"data: [DONE]\n\n"
	out, w, metrics, err := runReasoningCanaryWire(t, wire)
	if err != nil {
		t.Fatalf("an oversized reasoning delta must never terminate the stream, got %v", err)
	}
	if w.Tripped || w.IsBlocked() {
		t.Fatal("an oversized reasoning echo must not trip the watcher")
	}
	if !strings.Contains(out, "The answer continues.") {
		t.Fatalf("the trailing content delta must reach the client, got: %.200s", out)
	}
	if got := metrics.String(); !strings.Contains(got, `nenya_exfil_events_total{channel="stream"} 1`) {
		t.Fatalf("the head-embedded reasoning echo must be counted:\n%s", got)
	}
}
