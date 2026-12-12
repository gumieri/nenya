package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
)

// NENYA-370 stream-through MCP tool loop: upstream frames are forwarded to
// the client as they arrive while the buffered machinery keeps accumulating
// them. The first MCP-named tool-call delta stops forwarding (the loop
// executes the tools and re-dispatches — the client sees the content prefix
// followed by the next round); a round that resolves without MCP tool calls
// streams to its natural end and the terminal replay is skipped.
//
// Eligibility is deliberately narrow: egress-guard/canary-active agents and
// non-OpenAI client formats keep the buffered loop, because their replay is
// a guard verdict or a format conversion over the FULL buffer — neither can
// happen before the first byte is on the wire. The per-round gate re-checks
// the serving target's format: a fallback chain that fails over to an
// anthropic/gemini-format target falls back to buffering mid-request (the
// conversion must happen over the whole buffer).

// maxHeldBytes bounds the held tool-call region: frames arrive held until
// the region resolves, and a still-unnamed call's argument deltas would
// otherwise grow the held slice without bound. Exceeding the cap splices
// the round: an MCP region's tools still execute; a client-only region's
// withheld tail is dropped — bounded memory over tail delivery.
const maxHeldBytes = 1 << 20 // 1 MiB

// StreamThroughEligible reports whether the request may take the
// stream-through path. Conservative by construction: every ineligible
// combination keeps the proven buffered behavior. Exported so the
// proxy-level pins exercise the real gate.
func StreamThroughEligible(h Host, gw *gateway.NenyaGateway, agent config.AgentConfig, agentName, sourceFormat, canaryToken string, stemMap map[string]string) bool {
	if !agent.MCP.EffectiveStreamThrough() {
		return false
	}
	if gw == nil || gw.MCPToolIndex == nil {
		return false
	}
	if canaryToken != "" {
		// The canary tripwire needs the full-buffer verdict before the
		// first byte reaches the client.
		return false
	}
	// The live forwarding forwards pre-conversion upstream frames: only
	// client formats whose replay is a passthrough (OpenAI family) qualify.
	// Anthropic/Gemini/Responses replays are format conversions.
	switch sourceFormat {
	case "", "openai":
	default:
		return false
	}
	// The egress guard needs the full-buffer verdict before the first byte
	// reaches the client; guarded agents keep buffering (the guard runs in
	// HandleBufferedStream exactly as before).
	if h.ExfilGuardFor(gw, agentName, stemMap) != nil {
		return false
	}
	// NENYA-360: the cloak's restore is armed per REQUEST but grows
	// mid-loop (the rescan cloaks appended tool results into the shared
	// map). A request-start snapshot cannot see that: with the cloak
	// stage armed at all (StemRestoreMap non-nil — its ForwardOptions
	// contract), keep buffering so every round's guard carries the
	// merged map and model text never forwards with unrestored
	// renderings. A nil map is the cloak-disabled case: no restore is
	// ever owed, stream-through stays available.
	if stemMap != nil {
		return false
	}
	return true
}

// newLiveTap wraps the response writer for live forwarding. Returns nil when
// the writer cannot stream (no Flusher): the caller keeps the buffered path.
func newLiveTap(h Host, gw *gateway.NenyaGateway, w http.ResponseWriter, toolIndex *mcp.ToolRegistry) *liveTap {
	fw, ok := NewImmediateFlushWriter(w, h.ResolveStreamStallTimeout(gw))
	if !ok {
		return nil
	}
	return &liveTap{w: fw, toolIndex: toolIndex}
}

// newStreamThroughTap builds the request's live tap when the request is
// eligible (NENYA-370) and the writer can stream. Nil keeps the buffered
// loop.
func newStreamThroughTap(h Host, gw *gateway.NenyaGateway, opts ForwardOptions, w http.ResponseWriter) *liveTap {
	if !StreamThroughEligible(h, gw, opts.Agent, opts.AgentName, opts.SourceFormat, opts.Canary.Token, opts.StemRestoreMap) {
		return nil
	}
	tap := newLiveTap(h, gw, w, gw.MCPToolIndex)
	if tap != nil {
		gw.Logger.Debug("MCP stream-through enabled", "agent", opts.AgentName)
	}
	return tap
}

// liveTap forwards buffered-loop frames to the client as they are consumed.
// One tap serves every iteration of one request: each round appends to the
// same client SSE stream (the documented splice shape — a content prefix
// followed by the post-tool round).
type liveTap struct {
	w         *ImmediateFlushWriter
	toolIndex *mcp.ToolRegistry

	// held carries reconstructed frames of an undetermined tool-call region:
	// once a tool delta is seen, ALL frames hold until the region resolves —
	// a finish_reason frame (with or without the final tool delta) resolves
	// it, [DONE] or end-of-round resolves it as truncated (flushed verbatim,
	// matching what the buffered replay would have delivered), and an
	// MCP-named delta resolves it as MCP (dropped, round spliced). A client
	// tool call therefore either reaches the client whole (delivered at
	// resolution, complete with the round's finish frame) or not at all
	// (round spliced; the re-dispatch re-emits it) — never
	// truncated-and-alone, and never stranded without its finish frame.
	// Forwarding progressively once names resolve was evaluated and
	// rejected: a later MCP delta in the same round would splice and strand
	// the already-forwarded call without its finish (the mixed-round pin
	// catches exactly that). An open region exceeding maxHeldBytes splices:
	// for an MCP region the buffered side owns the round (tools still
	// execute); for a client-only region the withheld tail is DROPPED — the
	// splice trades the tail for bounded memory, and the round's terminal
	// path does not re-deliver it (documented disposition, not an accident).
	held      []string
	heldBytes int
	// stopped marks a detected MCP tool call in the CURRENT round: every
	// further frame of this round is suppressed (the buffered loop owns the
	// response from here). Reset at the start of each round — the splice
	// hands control to the loop, and the re-dispatched round streams again.
	stopped bool
	// frames counts what actually reached the client in the CURRENT round.
	frames int
	err    error
	// headersSent persists across rounds: the client SSE stream is written
	// once, by whichever round forwards first.
	headersSent bool
}

// resetRound clears the per-round classification state between loop
// iterations. headersSent and err persist: the client stream is one wire,
// and a client that went away stays gone.
func (t *liveTap) resetRound() {
	t.stopped = false
	t.held = t.held[:0]
	t.heldBytes = 0
	t.frames = 0
}

// mcpName reports whether the tool-call name targets a gateway-managed MCP
// tool. A nil registry (defensive) treats everything as non-MCP.
func (t *liveTap) mcpName(name string) bool {
	return name != "" && t.toolIndex != nil && t.toolIndex.IsMCPTool(name)
}

// emit writes one reconstructed frame to the client with the SSE headers
// set on the very first write of the request (mirroring
// ReplayBufferedResponse's header block); rounds share the one stream.
func (t *liveTap) emit(frame string) {
	if t.err != nil {
		return
	}
	if !t.headersSent {
		t.w.Header().Set("Content-Type", "text/event-stream")
		t.w.Header().Set("Cache-Control", "no-cache")
		t.w.WriteHeader(http.StatusOK)
		t.headersSent = true
	}
	if _, err := t.w.Write([]byte(frame)); err != nil {
		// The client went away mid-stream: stop forwarding. The loop keeps
		// buffering this round; handleStreamThroughAction treats the write
		// failure as connection-scoped (no provider charge, sweep stops).
		t.err = err
		return
	}
	t.frames++
}

// flushHeld emits the held region verbatim (the region resolved as
// non-MCP, or the round ended while it was still open — the truncated
// tail the buffered replay would have delivered).
func (t *liveTap) flushHeld() {
	for _, frame := range t.held {
		t.emit(frame)
		if t.err != nil {
			return
		}
	}
	t.held = t.held[:0]
	t.heldBytes = 0
}

// anyAccumulatedMCP reports whether any tool-call name accumulated so far
// targets a gateway-managed MCP tool.
func (t *liveTap) anyAccumulatedMCP(acc *SSEAccumulator) bool {
	for _, name := range acc.TCNameAccum {
		if t.mcpName(name) {
			return true
		}
	}
	return false
}

// writeStreamThroughTerminator ends an already-started client stream with
// an in-band error event + [DONE]. The buffered paths' replay/response
// shapes are unreachable once frames are on the wire — a skipped replay
// must still terminate the stream or the client parses EOF mid-JSON.
func writeStreamThroughTerminator(tap *liveTap, kind infra.ErrorKind, message string) {
	if tap == nil || !tap.headersSent || tap.err != nil {
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"error_kind": string(kind),
		"error": map[string]any{
			"message":    message,
			"type":       "gateway_error",
			"error_kind": string(kind),
		},
	})
	tap.emit("data: " + string(payload) + "\n\n")
	tap.emit("data: [DONE]\n\n")
}

// streamChunk is the minimal OpenAI chunk shape the classifier needs.
// Deliberately narrow: a chunk it cannot shape falls into the divergence
// guard, which consults the accumulator's tolerant parse — the splice
// decision is never weaker than extraction.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			ToolCalls []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	FinishReason string `json:"finish_reason"`
}

// observe classifies one consumed line and forwards its reconstructed frame
// when the classification allows it. Called AFTER acc.ProcessLine so the
// accumulator state is current. Mirrors ProcessLine's Raw reconstruction:
// only data lines produce frames ("data: <payload>\n\n", [DONE] canonical).
func (t *liveTap) observe(acc *SSEAccumulator, line string) {
	if t.stopped || t.err != nil {
		return
	}
	value, isData := stream.SSEDataField([]byte(line))
	if !isData {
		return
	}
	data := strings.TrimSpace(string(value))
	if data == "" {
		return
	}
	frame := "data: " + data + "\n\n"
	if data == stream.DonePayload {
		// [DONE] resolves an open region as truncated: flush it verbatim
		// (the buffered replay would have delivered those frames) and end
		// the round naturally.
		t.flushHeld()
		t.emit(frame)
		return
	}

	switch kind := t.classify(acc, data); kind {
	case frameSplice:
		// The splice point: drop the held region (a truncated client tool
		// call must never reach the client) and stop forwarding this round.
		t.stopped = true
		t.held = t.held[:0]
		t.heldBytes = 0
	case frameHold:
		t.held = append(t.held, frame)
		t.heldBytes += len(frame)
		if t.heldBytes > maxHeldBytes {
			// Bound exceeded: splice the round rather than grow further
			// (pathological round — the buffered side still owns it).
			t.stopped = true
			t.held = t.held[:0]
			t.heldBytes = 0
		}
	case frameFlushForward:
		t.flushHeld()
		t.emit(frame)
	default:
		t.emit(frame)
	}
}

// frameKind is the forwarding decision for one data frame.
type frameKind int

const (
	// frameForward emits the frame now (no held region is open).
	frameForward frameKind = iota
	// frameFlushForward flushes the held region first, then the frame: the
	// region resolved as non-MCP.
	frameFlushForward
	// frameHold holds the frame: a tool-call region is open and
	// undetermined (once open, everything holds until it resolves).
	frameHold
	// frameSplice marks an MCP-named tool call: the round splices.
	frameSplice
)

// classify decides the forwarding fate of one data frame from the
// accumulator state and the frame's own chunk shape. A finish_reason frame
// ALWAYS resolves an open region — including the legal combined shape where
// the final tool-call delta rides the same chunk as the finish.
func (t *liveTap) classify(acc *SSEAccumulator, data string) frameKind {
	var chunk streamChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		// Parser-divergence guard (round-2 review): the accumulator's
		// tolerant map parser can extract an MCP call from a chunk this
		// strict struct rejects — the splice decision must never be weaker
		// than the extraction decision, or an MCP frame leaks to the client.
		if t.anyAccumulatedMCP(acc) {
			return frameSplice
		}
		if len(t.held) > 0 {
			return frameHold
		}
		return frameForward
	}

	finish := chunk.FinishReason
	hasToolDelta := false
	var names []string
	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]
		if finish == "" {
			finish = choice.FinishReason
		}
		for _, tc := range choice.Delta.ToolCalls {
			hasToolDelta = true
			if tc.Function.Name != "" {
				names = append(names, tc.Function.Name)
			}
		}
	}

	// A finish frame resolves the round BEFORE the tool-delta branch (the
	// combined shape: final tool delta + finish in one chunk).
	if finish != "" {
		return t.finishResolution(names, acc)
	}

	if hasToolDelta {
		if t.deltasSplice(names) {
			return frameSplice
		}
		// Undetermined (client tool or continuation): hold until the region
		// resolves.
		return frameHold
	}

	// Once a region is open, everything holds until it resolves — a
	// reasoning/content frame between tool deltas does NOT mean the tool
	// call ended (flushing here would put a truncated call on the wire),
	// and forwarding progressively once names resolve would strand the
	// forwarded call without its finish when a later MCP delta splices the
	// same round (the mixed-round pin catches exactly that).
	if len(t.held) > 0 {
		return frameHold
	}
	return frameForward
}

// deltasSplice reports whether any name in this frame's tool deltas targets
// a gateway-managed MCP tool.
func (t *liveTap) deltasSplice(names []string) bool {
	for _, name := range names {
		if t.mcpName(name) {
			return true
		}
	}
	return false
}

// finishResolution decides a finish frame's fate: splice when an MCP name
// rides the frame itself or the accumulated state; otherwise the region was
// client-side and flushes with the finish.
func (t *liveTap) finishResolution(names []string, acc *SSEAccumulator) frameKind {
	if t.deltasSplice(names) {
		return frameSplice
	}
	if t.anyAccumulatedMCP(acc) {
		return frameSplice
	}
	return frameFlushForward
}

// HandleStreamThrough consumes a streaming dispatch action with live
// forwarding (the stream-through variant of HandleBufferedStream). The
// buffer accumulates exactly as the buffered path does, so tool-call
// extraction, usage, calibration, and the loop's re-dispatch are unchanged;
// the only difference is what reaches the client and when.
func HandleStreamThrough(h Host, ctx context.Context, action UpstreamAction, target routing.UpstreamTarget, gw *gateway.NenyaGateway, cooldownDuration time.Duration, agentName string, canary pipeline.CanarResult, tap *liveTap) (*BufferedSSE, error) {
	defer action.Cancel()
	tap.resetRound()
	buf, err := bufferStreamResponseWithTap(ctx, action.Resp.Body, gw.Logger, target.Model, target, tap)
	_ = action.Resp.Body.Close()
	if err != nil {
		// Mirror HandleBufferedStream: the caller records the failure for
		// this attempt (charging here would double-charge the dispatch).
		return nil, fmt.Errorf("stream-through response: %w", err)
	}
	if !tap.stopped {
		// End-of-round resolution: a region still open at a clean EOF is
		// truncated — flush it verbatim (exactly the tail the buffered
		// replay would have delivered) rather than dropping it.
		tap.flushHeld()
	}
	tap.applyRoundOutcome(h, gw, buf, target, cooldownDuration, agentName, canary)
	buf.StreamedToClient = tap.frames > 0
	// bodyReadAt is the full-read instant: the slow-call measurement stays
	// in parity with the buffered path (a provider that streams its first
	// byte fast but generates for minutes must still trip
	// slow_call_threshold_seconds).
	// Served rounds only — mirroring HandleBufferedStream's ordering, where
	// blocked/stream-error/empty rounds return BEFORE the outcome record
	// (a charged failure must never be wiped by a success record; blocked
	// and empty are frames==0-only, and an MCP-first spliced round is
	// served with zero forwarded frames by design).
	if bodyReadAt := time.Now(); tap.err == nil && !buf.StreamError && !buf.ExfilBlocked && !buf.CanaryBlocked && !buf.EmptyResponse && !buf.Interrupted() {
		h.RecordBufferedOutcome(gw, target, agentName, action.DispatchAt, bodyReadAt, cooldownDuration)
	}
	return buf, nil
}

// applyRoundOutcome carries the buffered failure/block semantics for a
// consumed round: a client write failure is connection-scoped (NENYA-42 —
// no provider charge); when NO frame reached the client, the buffered
// guards and failover outcomes apply verbatim (the eligibility gate
// normally keeps the guards off for streamed rounds — this is the
// frames-never-flowed safety net); when bytes were committed, a committed
// in-stream error charges the failure but the sweep cannot retry what the
// client already has.
func (t *liveTap) applyRoundOutcome(h Host, gw *gateway.NenyaGateway, buf *BufferedSSE, target routing.UpstreamTarget, cooldownDuration time.Duration, agentName string, canary pipeline.CanarResult) {
	if t.err != nil {
		// The client went away mid-round: connection-scoped (NENYA-42).
		// Release the probe slot; charge no provider state.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return
	}
	if t.frames != 0 {
		if buf.StreamError {
			// An in-stream error frame after forwarded bytes: the client
			// already has it on the wire — charge the failure (NENYA-153)
			// but the sweep cannot retry what was committed.
			gw.AgentState.RecordFailure(target, cooldownDuration)
		}
		if buf.Interrupted() {
			// 74407b84: a committed content-then-cut round is detected and
			// counted; it charges nothing (NENYA-419: truncated = no
			// charge), so the probe slot the dispatch consumed is released
			// instead of being resolved by a success that never happened.
			gw.Metrics.RecordStreamInterrupt(target.Model, target.Provider, "buffered_truncation")
			gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		}
		return
	}
	// The stream-through path carries no egress guard (eligibility gates
	// on it), so the stem-map half of the restore is nil here; a guarded
	// agent keeps buffering and takes the map through
	// HandleBufferedStream instead.
	ApplyExfilToBufferedSSE(h, gw, buf, agentName, nil)
	ApplyCanaryToBufferedSSE(h, gw, buf, agentName, canary)
	if buf.ExfilBlocked || buf.CanaryBlocked {
		// A policy block is not a provider failure: record no outcome (a
		// success would clear the failure streak and close a half-open
		// circuit on a response the gateway rejected), and release the probe
		// slot the dispatch consumed.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return
	}
	if buf.StreamError {
		// An in-stream error frame is a failed upstream attempt even though
		// the HTTP status was 200: charge the failure rather than a success
		// (NENYA-153).
		gw.AgentState.RecordFailure(target, cooldownDuration)
		return
	}
	if buf.EmptyResponse {
		// AUD-16 (NENYA-258): an HTTP-200 that carried no SSE data frames is
		// a failed upstream attempt like any other — the loop fails over on
		// it (streamResult{empty} → retryable).
		gw.Metrics.RecordEmptyResponse(target.Model, target.Provider, "buffered")
		gw.AgentState.RecordFailure(target, cooldownDuration)
		gw.Logger.Warn("empty stream-through response from upstream, trying next target",
			"model", target.Model, "provider", target.Provider)
	}
	if buf.Interrupted() {
		// 74407b84: content-then-cut on the never-forwarded path — counted
		// and charged nothing (NENYA-419); the probe slot is released here
		// and HandleStreamThrough's outcome record skips the buffer via the
		// same check.
		gw.Metrics.RecordStreamInterrupt(target.Model, target.Provider, "buffered_truncation")
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	}
}

// streamThroughStep resolves one dispatch action through the live tap
// (NENYA-370). handled is false when the tap is nil, the action is not a
// streaming action, or the serving target's wire format is not the OpenAI
// chat format — a non-OpenAI-format target's raw frames cannot be forwarded
// to a passthrough client (the conversion happens over the whole buffer in
// the buffered path), so that round buffers and converts exactly as before.
func streamThroughStep(h Host, ctx context.Context, gw *gateway.NenyaGateway, target routing.UpstreamTarget, cooldownDuration time.Duration, agentName string, action UpstreamAction, canary pipeline.CanarResult, tap *liveTap, stemMap map[string]string) (*BufferedSSE, bufferedOutcome, bool) {
	if tap == nil || action.Kind != actionStream {
		return nil, bufferedOutcome{}, false
	}
	switch target.Format {
	case "", "openai":
	default:
		return nil, bufferedOutcome{}, false
	}
	result, outcome := handleStreamThroughAction(h, ctx, gw, target, cooldownDuration, agentName, action, canary, tap)
	return result, outcome, true
}

// handleStreamThroughAction is HandleBufferedAction's actionStream branch
// for the stream-through tap: same slot release, same NENYA-42
// connection-scoped error handling (extended to client write failures),
// same empty-response failover (only possible when nothing reached the
// client), same terminal stop.
func handleStreamThroughAction(h Host, ctx context.Context, gw *gateway.NenyaGateway, target routing.UpstreamTarget, cooldownDuration time.Duration, agentName string, action UpstreamAction, canary pipeline.CanarResult, tap *liveTap) (*BufferedSSE, bufferedOutcome) {
	// Every path must free the per-model concurrency slot acquired by
	// prepareAndSend (idempotent release).
	defer action.ReleaseSlot()
	buf, err := HandleStreamThrough(h, ctx, action, target, gw, cooldownDuration, agentName, canary, tap)
	if err != nil {
		// A failure caused by the client going away is connection-scoped
		// (NENYA-42): release the probe slot instead of charging the
		// provider. The tap's write error is the same class — the client is
		// gone even if the server ctx has not tripped yet.
		if ctx.Err() != nil || tap.err != nil {
			gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		} else {
			gw.AgentState.RecordFailure(target, cooldownDuration)
		}
		return nil, bufferedOutcome{Step: BufferedStepStop}
	}
	if tap.err != nil {
		// The client died mid-round with the buffering completing: the round
		// is connection-scoped (no provider charge) and the sweep stops —
		// no further rounds dispatch against a dead peer.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return buf, bufferedOutcome{Step: BufferedStepStop}
	}
	if buf.EmptyResponse {
		// The void is a failed attempt: continue the sweep instead of
		// replaying it (AUD-16 / NENYA-258). When no target remains the
		// loop's exhaustion path handles the request.
		return nil, bufferedOutcome{Step: BufferedStepNext}
	}
	return buf, bufferedOutcome{Step: BufferedStepStop}
}
