package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/auth"
	"github.com/nenya/internal/routing"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/mcp/oauth"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/stream"
	"github.com/nenya/internal/util"
)

// MCPExecTimeout bounds one MCP tool call dispatch. The parent package
// aliases it (mcpExecTimeout) so the auto-save path shares the value.
const (
	MCPExecTimeout = 30 * time.Second

	mcpExecTimeout = MCPExecTimeout
)

// UsageChunk returns the final SSE data line carrying a usage object over
// the shared single scan (nil = no usage present).
func (b *BufferedSSE) UsageChunk() map[string]interface{} {
	chunks := b.UsageChunks()
	if len(chunks) == 0 {
		return nil
	}
	return chunks[len(chunks)-1]
}

// Interrupted reports whether the buffered SSE response carried data
// frames but ended without any recognized terminal marker — the
// buffered equivalent of the streaming path's content-then-cut
// (74407b84). Terminal evidence: the accumulator's parsed FinishReason
// (set only from a non-empty finish_reason — the null that canonical
// OpenAI-compat chunks carry on EVERY intermediate chunk never counts,
// round-2), the SSE terminal lines ("data: [DONE]" in its spaced and
// compact spellings, "event: message_stop"), and the Responses terminal
// events. Error, empty, and policy-blocked buffers classify on their
// own paths and are never Interrupted. Evidence-free cuts (data frames
// with no extractable content or tool calls, no terminal evidence) ARE
// Interrupted: a cut with no usable payload must not record a success
// either (round-2).
func (b *BufferedSSE) Interrupted() bool {
	if b == nil || b.EmptyResponse || b.ExfilBlocked || b.CanaryBlocked || b.StreamError {
		return false
	}
	if b.FinishReason != "" {
		return false
	}
	for rest := b.RawBytes; len(rest) > 0; {
		line := rest
		if i := bytes.IndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		switch string(bytes.TrimSpace(line)) {
		case "data: [DONE]", "data:[DONE]", "event: message_stop":
			return false
		}
	}
	if bytes.Contains(b.RawBytes, []byte(`"message_stop"`)) ||
		bytes.Contains(b.RawBytes, []byte(`"response.completed"`)) ||
		bytes.Contains(b.RawBytes, []byte(`"response.failed"`)) {
		return false
	}
	return true
}

// servedOutcomeEligible reports whether a buffered round served to the
// client may resolve the breaker outcome: error, blocked, empty, and
// interrupted buffers resolve on their own paths instead (74407b84
// round-2: named predicate so HandleStreamThrough's guard and
// applyRoundOutcome's tail cannot drift).
func (b *BufferedSSE) servedOutcomeEligible() bool {
	return !b.StreamError && !b.ExfilBlocked && !b.CanaryBlocked && !b.EmptyResponse && !b.MalformedAssembly && !b.Interrupted()
}

// UsageChunks parses RawBytes ONCE (cached) and returns every data chunk
// carrying a usage object in order — the shared scan behind UsageChunk and
// UsageTotals, which previously each walked and unmarshaled the same lines
// independently (AUD-82 / NENYA-287).
func (b *BufferedSSE) UsageChunks() []map[string]interface{} {
	if b.usageScanParsed {
		return b.usageScan
	}
	b.usageScanParsed = true
	for _, line := range strings.Split(string(b.RawBytes), "\n") {
		if value, isData := stream.SSEDataField([]byte(line)); isData {
			line = string(value)
		}
		line = strings.TrimSpace(line)
		if line == "" || line == stream.DonePayload || !strings.Contains(line, "usage") {
			// Prefilter: content deltas are the bulk of a large buffer; only
			// lines mentioning usage in any spelling (usage, usageMetadata) are
			// worth unmarshaling.
			continue
		}
		var chunk map[string]interface{}
		if err := json.Unmarshal([]byte(line), &chunk); err != nil {
			continue
		}
		// Any accepted placement counts: the OpenAI top-level "usage", the
		// Anthropic "message.usage" and Gemini's "usageMetadata" (NENYA-167).
		if _, hasUsage := stream.UsageMapFromChunk(chunk); hasUsage {
			b.usageScan = append(b.usageScan, chunk)
		}
	}
	return b.usageScan
}

// ReplayBufferedResponse writes a buffered SSE response to the client.
// This is used during MCP tool call loops to replay the assistant message
// and tool calls before sending tool results.
// convertBufferedForReplay re-renders the buffer's SSE frames into the
// client's wire format when the serving target's format differs from it
// (issue 723f3db1): the chat paths translate every response target→client,
// but the MCP replay wrote the upstream's NATIVE frames verbatim — an OpenAI
// client of an Anthropic-format chain received message_start/
// content_block_delta frames it cannot parse, and an Anthropic client of an
// OpenAI chain received chunks with no message_stop. The same resolver the
// chat streaming path uses picks the transformer; frames are fed in order
// (the transformers are stateful across a stream) and the held tail is
// pulled at the end (stream.TailFinisher, AUD-29). A matching format (or no
// resolver verdict) replays verbatim; a transformer error also falls back to
// the verbatim buffer — replaying what the upstream said — rather than
// dropping the answer.
// ConvertBufferedForReplay converts a buffered upstream response into the
// client's wire format for replay. ctx is the request context, threaded into
// the transformer so stage spans keep their trace (NENYA-332: the replay
// drove conversions on context.Background(), severing propagation).
//
// Cancellation is DETACHED here (context.WithoutCancel): the replay fires
// exactly when the request's ctx is already dead (loop deadline exhausted,
// dispatch failed on the deadline) yet must still deliver the buffered
// response — and every production transformer fails a canceled ctx, which
// would silently degrade cross-format replays to verbatim bytes. Values are
// preserved, so trace propagation survives.
func ConvertBufferedForReplay(ctx context.Context, h Host, gw *gateway.NenyaGateway, buf *BufferedSSE, sourceFormat string, apiKey *config.ApiKey) []byte {
	ctx = context.WithoutCancel(ctx)
	if buf == nil || len(buf.RawBytes) == 0 {
		return buf.RawBytes
	}
	target := buf.ServingTarget
	if target.Format == "" || target.Format == sourceFormat {
		return buf.RawBytes
	}
	tr := h.ResolveTransformer(gw, target, sourceFormat, h.ScopedThoughtSigCache(gw, apiKey))
	if tr == nil {
		return buf.RawBytes
	}
	converted, ok := ConvertReplayFrames(ctx, tr, buf.RawBytes)
	if !ok {
		// The conversion aborted mid-buffer (transform error or a frame the
		// event decoder could not parse). Serving the truncated conversion
		// would corrupt the client stream: fall back to the verbatim buffer,
		// loudly — the client may see the WRONG wire format (NENYA-332).
		gw.Logger.Warn("MCP replay conversion failed; serving the buffer verbatim (possible wire-format mismatch)",
			"target_format", target.Format, "client_format", sourceFormat, "provider", target.Provider, "model", target.Model)
		return buf.RawBytes
	}
	// NENYA-337: Responses SSE carries no [DONE] sentinel (the live reader
	// composes it at EOF), so a replayed stream would end without one and
	// chat clients would hang on the final read. Anthropic-shaped clients
	// terminate on message_stop — no sentinel for them.
	if sourceFormat != "anthropic" && !replayEndsWithDone(converted) {
		converted = append(converted, "data: [DONE]\n\n"...)
	}
	return converted
}

// replayEndsWithDone reports whether the converted replay buffer already
// closes with the replayDoneMarker frame — a suffix match on the trailing
// complete frame (trailing separators trimmed), not a substring probe: a
// text payload that happens to contain the marker must not suppress the
// close. The ResponsesTransformer never emits the sentinel, so the append
// below is what closes those streams.
func replayEndsWithDone(converted []byte) bool {
	const replayDoneMarker = "data: [DONE]"
	trimmed := bytes.TrimRight(converted, "\n")
	return bytes.HasSuffix(trimmed, []byte(replayDoneMarker))
}

// convertReplayFrames drives a stateful transformer over the buffer's SSE
// data frames in order and frames the converted events for the client. A
// transformer error OR a converted frame/tail the SSE-event decoder cannot
// parse aborts with ok=false (the caller falls back to the verbatim buffer) —
// a silent truncated conversion would corrupt the client stream (NENYA-332).
func ConvertReplayFrames(ctx context.Context, tr stream.ResponseTransformer, raw []byte) ([]byte, bool) {
	ctx = context.WithoutCancel(ctx) // conversion of received bytes must survive a dead request ctx (see ConvertBufferedForReplay)
	var out []byte
	for _, line := range strings.Split(string(raw), "\n") {
		value, isData := stream.SSEDataField([]byte(line))
		if !isData {
			continue
		}
		payload := strings.TrimSpace(string(value))
		if payload == "" {
			continue
		}
		converted, ok := convertReplayFrame(ctx, tr, payload)
		if !ok {
			return nil, false
		}
		if converted == stream.DonePayload {
			out = append(out, "data: [DONE]\n\n"...)
			continue
		}
		var eventsOK bool
		out, eventsOK = appendSSEEvents(out, []byte(converted))
		if !eventsOK {
			return nil, false
		}
	}
	out, tailOK := appendConvertedTail(tr, out)
	if !tailOK {
		return nil, false
	}
	return out, true
}

// convertReplayFrame transforms one data payload. The "[DONE]" sentinel and
// a terminator the transformer renders itself (the forward transformer emits
// it on message_stop) both come back as the sentinel string. ctx is the
// request context (trace propagation — NENYA-332).
func convertReplayFrame(ctx context.Context, tr stream.ResponseTransformer, payload string) (string, bool) {
	// A "[DONE]" payload is fed through like any frame: the transformer
	// decides — a held tail is flushed in its place (the converted Anthropic
	// stream terminates at message_stop), otherwise the sentinel passes
	// through for OpenAI clients.
	converted, err := tr.TransformSSEChunk(ctx, []byte(payload))
	if err != nil && !errors.Is(err, stream.ErrEventConsumed) {
		return "", false
	}
	return string(converted), true
}

// appendSSEEvents frames each JSON event of a transformer's (possibly
// multi-event) output as its own "data: " frame. ok=false means the output
// could not be decoded as JSON events — the caller aborts the conversion
// rather than shipping a truncated stream (NENYA-332).
func appendSSEEvents(out, events []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(events))
	for dec.More() {
		var evt map[string]interface{}
		if err := dec.Decode(&evt); err != nil {
			return out, false
		}
		reencoded, err := json.Marshal(evt)
		if err != nil {
			return out, false
		}
		out = append(out, "data: "...)
		out = append(out, reencoded...)
		out = append(out, '\n', '\n')
	}
	return out, true
}

// appendConvertedTail pulls the transformer's held tail (stream.TailFinisher,
// AUD-29) and appends its events. A transformer without a tail is unchanged.
// ok=false means the tail could not be decoded — the caller aborts (NENYA-332).
func appendConvertedTail(tr stream.ResponseTransformer, out []byte) ([]byte, bool) {
	finisher, ok := tr.(stream.TailFinisher)
	if !ok {
		return out, true
	}
	tail := finisher.FinishTail()
	if len(tail) == 0 {
		return out, true
	}
	dec := json.NewDecoder(bytes.NewReader(tail))
	for dec.More() {
		var evt map[string]interface{}
		if err := dec.Decode(&evt); err != nil {
			// Fail WITHOUT appending: the caller discards out on ok=false —
			// symmetric with appendSSEEvents (NENYA-332 review).
			return out, false
		}
		reencoded, err := json.Marshal(evt)
		if err != nil {
			return out, false // fail without appending (symmetric with appendSSEEvents)
		}
		out = append(out, "data: "...)
		out = append(out, reencoded...)
		out = append(out, '\n', '\n')
	}
	return out, true
}

func ReplayBufferedResponse(h Host, w http.ResponseWriter, buf *bufferedSSE, gw *gateway.NenyaGateway, providerName string, logger *slog.Logger) {
	if len(buf.RawBytes) == 0 {
		logger.Warn("MCP loop: empty buffered response, sending error")
		h.WriteSSEError(gw, w, http.StatusInternalServerError, "MCP loop: empty response from upstream")
		return
	}

	logger.Info("replaying buffered SSE response",
		"has_content", buf.HasContent,
		"finish_reason", buf.FinishReason,
		"raw_bytes_len", len(buf.RawBytes))

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	if fw, ok := NewImmediateFlushWriter(w, h.ResolveStreamStallTimeout(gw)); ok {
		replayViaFlushWriter(gw, fw, buf, providerName)
	} else {
		if _, err := w.Write(buf.RawBytes); err != nil {
			return
		}
	}
}

// replayViaFlushWriter writes one replay chunk through the flushing writer and
// classifies a failure: a per-write deadline timeout is client_stalled
// (NENYA-155) — telemetry only, never a provider fault.
func replayViaFlushWriter(gw *gateway.NenyaGateway, fw *ImmediateFlushWriter, buf *bufferedSSE, providerName string) {
	if _, err := fw.Write(buf.RawBytes); err == nil {
		return
	} else if IsWriteTimeout(err) {
		if gw != nil {
			gw.Metrics.RecordClientStalled("", providerName)
		}
	}
}

// ProcessLine handles a single scanner line. Returns true when [DONE] is seen.
func (acc *SSEAccumulator) ProcessLine(line string) bool {
	if line == "" {
		return false
	}
	acc.TotalLines++

	value, isData := stream.SSEDataField([]byte(line))
	if !isData {
		return false
	}
	acc.DataLines++

	// Tolerant field recognition (NENYA-197): a provider emitting
	// "data:{json}" must not be read as an empty response.
	data := strings.TrimSpace(string(value))
	if data == "" {
		return false
	}

	if data == stream.DonePayload {
		acc.Raw.WriteString("data: [DONE]\n\n")
		return true
	}

	acc.processChunk(data)
	switch acc.Format {
	case "anthropic":
		acc.processAnthropicData(data)
	case "gemini":
		acc.processGeminiData(data)
	case "openai-responses":
		acc.processResponsesData(data)
	}
	acc.Raw.WriteString("data: ")
	acc.Raw.WriteString(data)
	acc.Raw.WriteString("\n\n")
	return false
}

// processChunk unmarshals a JSON data chunk and extracts model, delta, and
// finish_reason.
func (acc *SSEAccumulator) processChunk(data string) {
	var chunk map[string]any
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return
	}

	// NENYA-153: a 200 stream can carry an error frame (a capacity rejection
	// smuggled after the handshake). Flag it here, where the map is already
	// parsed, so the breaker outcome can charge a failure instead of a success.
	// The predicate matches the bootstrap head probe's rejection set
	// (classifyBootstrapLine): an error payload, the OpenAI Responses
	// "response.failed" event, or (NENYA-168) a capacity/overload rejection that
	// is not shaped as an error envelope — with the NENYA-191 exemption: a
	// policy-worded rejection is the model declining the content, not a
	// provider fault, so it is not charged here either.
	policy := stream.IsPolicyRefusalPayload(chunk)
	if !policy && (stream.IsStreamErrorPayload(chunk) || stream.IsResponseFailedEvent(chunk) || stream.IsCapacityRejection(chunk)) {
		acc.StreamError = true
	}

	if m := stream.ResponseModelOf(chunk); m != "" {
		acc.Model = m
	}

	if choice := extractFirstChoice(chunk); choice != nil {
		if d, ok := choice["delta"].(map[string]any); ok {
			acc.processDelta(d)
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" {
			acc.FinishReason = fr
		}
	}

	if acc.FinishReason == "" {
		if fr, ok := chunk["finish_reason"].(string); ok && fr != "" {
			acc.FinishReason = fr
		}
	}
}

// extractFirstChoice extracts the first choices[0] element from a chunk.
func extractFirstChoice(chunk map[string]any) map[string]any {
	choices, ok := chunk["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil
	}
	choice, ok := choices[0].(map[string]any)
	if !ok {
		return nil
	}
	return choice
}

// processDelta extracts content, reasoning_content, and tool_calls from a
// delta map.
func (acc *SSEAccumulator) processDelta(delta map[string]any) {
	if content, ok := delta["content"]; ok && content != nil {
		if s, ok := content.(string); ok && s != "" {
			acc.HasContent = true
			acc.Content.WriteString(s)
		}
	}

	if rc, ok := delta["reasoning_content"]; ok && rc != nil {
		if s, ok := rc.(string); ok && s != "" {
			acc.Reasoning.WriteString(s)
		}
	}

	if tcSlice, ok := delta["tool_calls"].([]any); ok {
		for _, tcAny := range tcSlice {
			tc, ok := tcAny.(map[string]any)
			if !ok {
				continue
			}
			acc.processToolCallChunk(tc)
		}
	}
}

// processToolCallChunk extracts index, id, name, and arguments from a single
// tool_call delta chunk, accumulating arguments across chunks by index.
func (acc *SSEAccumulator) processToolCallChunk(tc map[string]any) {
	// An absent index defaults to 0 (sloppy single-tool emitters); a present
	// but out-of-shape index is dropped, not trusted (NENYA-48 class).
	idx := 0
	if idxVal := tc["index"]; idxVal != nil {
		var ok bool
		if idx, ok = boundedIndex(idxVal); !ok {
			return
		}
	}

	if id, ok := tc["id"].(string); ok && id != "" {
		acc.noteToolID(idx, id)
	}

	if extra, ok := tc["extra_content"]; ok {
		acc.TCExtraAccum[idx] = extra
	}

	fn, ok := tc["function"].(map[string]any)
	if !ok {
		return
	}

	if name, ok := fn["name"].(string); ok && name != "" {
		acc.noteToolName(idx, name)
	}

	if argsAny, ok := fn["arguments"]; ok {
		argsStr, ok := argsAny.(string)
		if !ok || argsStr == "" {
			return
		}
		if acc.TCArgsAccum[idx] == nil {
			acc.TCArgsAccum[idx] = &strings.Builder{}
		}
		acc.TCArgsAccum[idx].WriteString(argsStr)
	}
}

// processResponsesData extracts tool calls, text, reasoning, and the model
// name from a Responses-API SSE data line (NENYA-337). Complete function_call
// items arrive whole on response.output_item.done — no deltas to join — so
// they get synthetic indices like Gemini's functionCall parts; everything
// feeds the same index-keyed accumulators, so buildToolCalls stays
// format-agnostic downstream. Stream-error flagging for response.failed
// already happens in processChunk (IsResponseFailedEvent).
func (acc *SSEAccumulator) processResponsesData(data string) {
	var chunk map[string]any
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return
	}
	eventType, _ := chunk["type"].(string)
	switch eventType {
	case "response.created":
		if response, ok := chunk["response"].(map[string]any); ok {
			if model, ok := response["model"].(string); ok && model != "" {
				acc.Model = model
			}
		}
	case "response.output_text.delta":
		if delta, ok := chunk["delta"].(string); ok && delta != "" {
			acc.HasContent = true
			acc.Content.WriteString(delta)
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if delta, ok := chunk["delta"].(string); ok && delta != "" {
			acc.Reasoning.WriteString(delta)
		}
	case "response.output_item.done":
		acc.responsesOutputItemDone(chunk)
	case "response.completed", "response.incomplete":
		acc.FinishReason = acc.responsesTerminalFinishReason(eventType, chunk)
	}
}

// responsesTerminalFinishReason folds the terminal event into the loop's
// finish_reason spelling: completed streams close tool_calls (calls recorded
// on this stream) or stop; incomplete honors the reason like the buffered
// converter does (content_filter is not a length truncation).
func (acc *SSEAccumulator) responsesTerminalFinishReason(eventType string, chunk map[string]any) string {
	if eventType == "response.incomplete" {
		return responsesIncompleteReason(chunk)
	}
	if acc.ResponsesToolSeq > 0 {
		return "tool_calls"
	}
	return "stop"
}

// responsesIncompleteReason maps a response.incomplete event's reason to the
// chat finish_reason spelling.
func responsesIncompleteReason(chunk map[string]any) string {
	if response, ok := chunk["response"].(map[string]any); ok {
		if d, ok := response["incomplete_details"].(map[string]any); ok {
			if r, _ := d["reason"].(string); r == "content_filter" {
				return "content_filter"
			}
		}
	}
	return "length"
}

// responsesOutputItemDone folds one completed output item: a function_call
// item records its whole tool call under a synthetic index.
func (acc *SSEAccumulator) responsesOutputItemDone(chunk map[string]any) {
	item, ok := chunk["item"].(map[string]any)
	if !ok {
		return
	}
	if itemType, _ := item["type"].(string); itemType != "function_call" {
		return
	}
	idx := acc.ResponsesToolSeq
	acc.ResponsesToolSeq++
	if callID, ok := item["call_id"].(string); ok && callID != "" {
		acc.TCIDAccum[idx] = callID
	}
	if name, ok := item["name"].(string); ok {
		acc.TCNameAccum[idx] = name
	}
	if args, ok := item["arguments"].(string); ok {
		b := &strings.Builder{}
		b.WriteString(args)
		acc.TCArgsAccum[idx] = b
	}
}

// processAnthropicData extracts tool calls, text, reasoning, the model name
// and the stop reason from an Anthropic-format SSE data line (AUD-10 /
// NENYA-218). The data line carries its own "type" — the event: line is not
// needed. Everything feeds the same index-keyed accumulators the OpenAI
// parser uses, so buildToolCalls is format-agnostic downstream.
func (acc *SSEAccumulator) processAnthropicData(data string) {
	var chunk map[string]any
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return
	}

	msgType, _ := chunk["type"].(string)
	switch msgType {
	case "message_start":
		acc.anthropicMessageStart(chunk)
	case "content_block_start":
		acc.anthropicBlockStart(chunk)
	case "content_block_delta":
		acc.anthropicBlockDelta(chunk)
	case "message_delta":
		acc.anthropicMessageDelta(chunk)
	}
}

// anthropicMessageStart records the serving model's name.
func (acc *SSEAccumulator) anthropicMessageStart(chunk map[string]any) {
	msg, ok := chunk["message"].(map[string]any)
	if !ok {
		return
	}
	if model, ok := msg["model"].(string); ok && model != "" {
		acc.Model = model
	}
}

// anthropicMessageDelta records the stop reason (e.g. tool_use).
func (acc *SSEAccumulator) anthropicMessageDelta(chunk map[string]any) {
	delta, ok := chunk["delta"].(map[string]any)
	if !ok {
		return
	}
	if sr, ok := delta["stop_reason"].(string); ok && sr != "" {
		acc.FinishReason = sr
	}
}

// anthropicBlockStart registers a tool_use block (id + name) under its index.
func (acc *SSEAccumulator) anthropicBlockStart(chunk map[string]any) {
	idx, ok := boundedIndex(chunk["index"])
	if !ok {
		return
	}
	cb, ok := chunk["content_block"].(map[string]any)
	if !ok {
		return
	}
	if t, _ := cb["type"].(string); t != "tool_use" {
		return
	}
	if id, ok := cb["id"].(string); ok && id != "" {
		acc.noteToolID(idx, id)
	}
	if name, ok := cb["name"].(string); ok && name != "" {
		acc.noteToolName(idx, name)
	}
	// Anthropic sends the parsed input at start when it is empty and streams
	// the rest via input_json_delta — seed the accumulator so a complete
	// start-frame input survives even with no delta following.
	if input, ok := cb["input"].(map[string]any); ok && len(input) > 0 {
		if encoded, err := json.Marshal(input); err == nil {
			acc.TCArgsAccum[idx] = &strings.Builder{}
			acc.TCArgsAccum[idx].WriteString(string(encoded))
		}
	}
}

// anthropicBlockDelta appends input_json_delta fragments (keyed by block
// index) and text/thinking deltas to the content accumulators.
func (acc *SSEAccumulator) anthropicBlockDelta(chunk map[string]any) {
	idx, ok := boundedIndex(chunk["index"])
	if !ok {
		return
	}
	delta, ok := chunk["delta"].(map[string]any)
	if !ok {
		return
	}
	switch t, _ := delta["type"].(string); t {
	case "input_json_delta":
		if frag, ok := delta["partial_json"].(string); ok && frag != "" {
			if acc.TCArgsAccum[idx] == nil {
				acc.TCArgsAccum[idx] = &strings.Builder{}
			}
			acc.TCArgsAccum[idx].WriteString(frag)
		}
	case "text_delta":
		if s, ok := delta["text"].(string); ok && s != "" {
			acc.HasContent = true
			acc.Content.WriteString(s)
		}
	case "thinking_delta":
		if s, ok := delta["thinking"].(string); ok && s != "" {
			acc.Reasoning.WriteString(s)
		}
	}
}

// processGeminiData extracts tool calls, text, the model version and the
// finish reason from a Gemini-format SSE chunk (AUD-10 / NENYA-218).
// Gemini functionCall parts arrive COMPLETE (name + args in one part — no
// deltas to join); each gets a synthetic index in the shared accumulators.
// A part's thoughtSignature is carried into tcExtraAccum so the NENYA-51
// history preservation covers native-Gemini tool calls too.
func (acc *SSEAccumulator) processGeminiData(data string) {
	var chunk map[string]any
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return
	}

	if mv, ok := chunk["modelVersion"].(string); ok && mv != "" {
		acc.Model = mv
	}

	candidates, ok := chunk["candidates"].([]any)
	if !ok {
		return
	}
	for _, candAny := range candidates {
		if cand, ok := candAny.(map[string]any); ok {
			acc.geminiCandidate(cand)
		}
	}
}

// geminiCandidate handles one Gemini candidate: its finish reason and its
// content parts.
func (acc *SSEAccumulator) geminiCandidate(cand map[string]any) {
	if fr, ok := cand["finishReason"].(string); ok && fr != "" && acc.FinishReason == "" {
		acc.FinishReason = fr
	}
	content, ok := cand["content"].(map[string]any)
	if !ok {
		return
	}
	parts, ok := content["parts"].([]any)
	if !ok {
		return
	}
	for _, partAny := range parts {
		if part, ok := partAny.(map[string]any); ok {
			acc.geminiPart(part)
		}
	}
}

// geminiPart handles one content part: text accumulation and a complete
// functionCall (synthetic index in the shared accumulators).
func (acc *SSEAccumulator) geminiPart(part map[string]any) {
	if text, ok := part["text"].(string); ok && text != "" {
		acc.HasContent = true
		acc.Content.WriteString(text)
	}
	fc, ok := part["functionCall"].(map[string]any)
	if !ok {
		return
	}
	name, _ := fc["name"].(string)
	if name == "" {
		return
	}
	idx := acc.GeminiToolSeq
	acc.GeminiToolSeq++
	acc.TCNameAccum[idx] = name
	// No-args calls (common for parameterless Gemini tools) must carry an
	// empty-object argument JSON, not a nil accumulator (which the history
	// builder would render as "arguments":"null").
	if args, ok := fc["args"].(map[string]any); ok && len(args) > 0 {
		if encoded, err := json.Marshal(args); err == nil {
			acc.TCArgsAccum[idx] = &strings.Builder{}
			acc.TCArgsAccum[idx].WriteString(string(encoded))
		}
	} else {
		acc.TCArgsAccum[idx] = &strings.Builder{}
		acc.TCArgsAccum[idx].WriteString("{}")
	}
	if sig, ok := part["thoughtSignature"]; ok && sig != nil {
		acc.TCExtraAccum[idx] = sig
	}
}

// boundedIndex converts a JSON index value (float64) guarding against
// hostile values (negative, fractional, astronomically large — the NENYA-48
// class): out-of-shape indices are dropped rather than trusted.
func boundedIndex(v any) (int, bool) {
	f, ok := v.(float64)
	if !ok || f < 0 || f != float64(int(f)) || f > 1e9 {
		return 0, false
	}
	return int(f), true
}

// noteToolID records a tool-call id for an index, flagging the detectable
// gluing conflict (1864b13b, operator decision: fail-closed): a DIFFERENT id
// under one index means a protocol-violating emitter is gluing two calls
// into one accumulator — the loop would execute one mangled call and
// silently lose the second. Identical repetition stays legal and idempotent.
// TCConflictDetail is last-conflict-wins: the flag persists, the detail
// names only the most recent pair (1864b13b round-1 NIT-2).
func (acc *SSEAccumulator) noteToolID(idx int, id string) {
	if prev, ok := acc.TCIDAccum[idx]; ok && prev != id {
		acc.TCIdentityConflict = true
		acc.TCConflictDetail = fmt.Sprintf("index %d: tool id %q conflicts with earlier %q", idx, id, prev)
		return
	}
	acc.TCIDAccum[idx] = id
}

// noteToolName is noteToolID's name namespace.
func (acc *SSEAccumulator) noteToolName(idx int, name string) {
	if prev, ok := acc.TCNameAccum[idx]; ok && prev != name {
		acc.TCIdentityConflict = true
		acc.TCConflictDetail = fmt.Sprintf("index %d: tool name %q conflicts with earlier %q", idx, name, prev)
		return
	}
	acc.TCNameAccum[idx] = name
}

// buildToolCalls assembles the final tool call list from accumulators.
func (acc *SSEAccumulator) BuildToolCalls() []MCPToolCall {
	indices := make([]int, 0, len(acc.TCNameAccum))
	for idx := range acc.TCNameAccum {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	calls := make([]mcpToolCall, 0, len(indices))
	for _, idx := range indices {
		name := acc.TCNameAccum[idx]
		if name == "" {
			continue
		}
		id := acc.TCIDAccum[idx]
		if id == "" {
			id = util.SyntheticToolCallID(idx)
		}
		var args map[string]any
		if argsBuilder := acc.TCArgsAccum[idx]; argsBuilder != nil {
			argsStr := argsBuilder.String()
			if err := json.Unmarshal([]byte(argsStr), &args); err != nil {
				if acc.Logger != nil {
					acc.Logger.Warn("MCP: failed to parse tool arguments, calling with empty args",
						"tool", name, "err", err)
				}
				args = make(map[string]any)
			}
		}
		calls = append(calls, mcpToolCall{ID: id, Name: name, Arguments: args, ExtraContent: acc.TCExtraAccum[idx]})
	}
	return calls
}

// result produces the final bufferedSSE from accumulated state.
func (acc *SSEAccumulator) Result() *BufferedSSE {
	if acc.DataLines == 0 && acc.TotalLines > 0 {
		if acc.Logger != nil {
			acc.Logger.Warn("MCP stream: no SSE 'data:' lines found; possible non-SSE response",
				"total_lines", acc.TotalLines)
		}
	}

	toolCalls := acc.BuildToolCalls()
	reasoningStr := acc.Reasoning.String()

	var assistantMsg map[string]any
	if len(toolCalls) > 0 {
		assistantMsg = map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": BuildOpenAIToolCalls(toolCalls),
		}
		if reasoningStr != "" {
			assistantMsg["reasoning_content"] = reasoningStr
		}
	} else if acc.HasContent {
		assistantMsg = map[string]any{
			"role":    "assistant",
			"content": acc.Content.String(),
		}
		if reasoningStr != "" {
			assistantMsg["reasoning_content"] = reasoningStr
		}
	}

	return &bufferedSSE{
		RawBytes:               []byte(acc.Raw.String()),
		ToolCalls:              toolCalls,
		MalformedAssembly:      acc.TCIdentityConflict,
		AssemblyConflictDetail: acc.TCConflictDetail,
		AssistantMessage:       assistantMsg,
		FinishReason:           acc.FinishReason,
		HasContent:             acc.HasContent,
		Model:                  acc.Model,
		ProviderName:           "",
		ReasoningContent:       reasoningStr,
		StreamError:            acc.StreamError,
		EmptyResponse:          acc.DataLines == 0,
	}
}

func bufferStreamResponse(ctx context.Context, r io.Reader, logger *slog.Logger, servingModel string, servingTarget routing.UpstreamTarget) (*bufferedSSE, error) {
	return bufferStreamResponseWithTap(ctx, r, logger, servingModel, servingTarget, nil)
}

// bufferStreamResponseWithTap is bufferStreamResponse with an optional
// live-forwarding tap (NENYA-370): when tap is non-nil, every consumed frame
// is classified and — when the classification allows — written to the client
// while the accumulation proceeds unchanged (RawBytes, tool calls, usage).
func bufferStreamResponseWithTap(ctx context.Context, r io.Reader, logger *slog.Logger, servingModel string, servingTarget routing.UpstreamTarget, tap *liveTap) (*bufferedSSE, error) {
	acc := NewSSEAccumulator(logger)
	// AUD-10 (NENYA-218): tool-call extraction follows the serving target's
	// wire format — an Anthropic/Gemini-format target's tool calls must be
	// extracted or the loop replays them unexecuted.
	acc.Format = servingTarget.Format
	scanner := bufio.NewScanner(r)
	// The shared SSE splitter (LF, CRLF or lone CR) so non-canonical framing is
	// parsed per line instead of as one glued line (NENYA-197).
	scanner.Split(stream.SplitSSELines)
	scanner.Buffer(make([]byte, stream.SSEScannerInitialBuf), stream.SSEScannerMaxBuf)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}

		line := scanner.Text()
		done := acc.ProcessLine(line)
		if tap != nil {
			// Observe AFTER ProcessLine: the accumulator state (tool-call
			// names, finish reason) is current, and the tap forwards the
			// same canonical frame shape ProcessLine wrote to Raw.
			tap.observe(acc, line)
		}
		if done {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		if err == bufio.ErrTooLong {
			return nil, fmt.Errorf("MCP SSE line exceeded buffer limit: %w", err)
		}
		return nil, fmt.Errorf("reading SSE stream: %w", err)
	}
	out := acc.Result()
	out.CalibrationModel = servingModel
	out.ServingTarget = servingTarget
	// NENYA-155: the replay write's client-stall telemetry is labeled with
	// the producing provider.
	out.ProviderName = servingTarget.Provider
	return out, nil
}

// BuildOpenAIToolCalls converts internal mcpToolCall structs to OpenAI function call format.
func BuildOpenAIToolCalls(calls []mcpToolCall) []any {
	result := make([]any, 0, len(calls))
	for _, call := range calls {
		argsBytes, _ := json.Marshal(call.Arguments)
		tc := map[string]any{
			"id":   call.ID,
			"type": "function",
			"function": map[string]any{
				"name":      call.Name,
				"arguments": string(argsBytes),
			},
		}
		if call.ExtraContent != nil {
			// NENYA-51: keep the model's thought signature inline so the
			// Gemini sanitizer sees it and does not strip the tool pair.
			tc["extra_content"] = call.ExtraContent
		}
		result = append(result, tc)
	}
	return result
}

// PartitionMCPToolCalls splits tool calls into MCP and non-MCP categories.
// This is used to route MCP tools to the MCP server while passing other tools upstream.
func PartitionMCPToolCalls(calls []mcpToolCall, toolIndex *mcp.ToolRegistry) (mcpCalls, nonMcpCalls []mcpToolCall) {
	for _, call := range calls {
		if toolIndex.IsMCPTool(call.Name) {
			mcpCalls = append(mcpCalls, call)
		} else {
			nonMcpCalls = append(nonMcpCalls, call)
		}
	}
	return
}

// argsAckLatch resolves the request-scoped tool-args acknowledgment
// latch: the MCP loop seeds ForwardOptions.ArgsAck once per request and
// every batch and client-side call site shares it (NENYA-457 gap 7).
// Nil (direct-test constructions) falls back to a per-batch latch.
func argsAckLatch(in mcpExecOptions) *sync.Once {
	if in.ArgsAck != nil {
		return in.ArgsAck
	}
	local := sync.Once{}
	return &local
}

// argsEchoLatch resolves the request-scoped tool-args sanitize-marker
// echo latch (NENYA-460), mirroring argsAckLatch: the MCP loop seeds
// ForwardOptions.ArgsEcho once per request. Nil (direct-test
// constructions) falls back to a per-batch latch.
func argsEchoLatch(in mcpExecOptions) *sync.Once {
	if in.ArgsEcho != nil {
		return in.ArgsEcho
	}
	local := sync.Once{}
	return &local
}

// toolArgsScanEnv carries the per-call context for the tool-args canary
// verdict helper (§11 parameter grouping): the host, gateway, per-call
// logger, request-scoped noise latches, and agent identity.
type toolArgsScanEnv struct {
	h         Host
	gw        *gateway.NenyaGateway
	logger    *slog.Logger
	ackOnce   *sync.Once
	echoOnce  *sync.Once
	agentName string
}

// applyVerdict consumes the tool-args canary scan verdict (NENYA-453,
// NENYA-460): latches the two noise counters — the acknowledgment cue
// and the sanitize-marker echo, each with its one-per-latch Info
// attribution line — and, on refuse (block action), writes the
// egress-blocked result and records the failed call. Returns the trip
// verdict and whether the call was refused.
func (e toolArgsScanEnv) applyVerdict(canary pipeline.CanarResult, c mcpToolCall, results []*mcp.CallToolResult, idx int, start time.Time) (tripped, refused bool) {
	tripped, ack, refuse, markerEcho := e.h.ScanToolArgsCanary(canary, c.Arguments, e.gw.Metrics, e.logger, c.Name)
	if ack {
		e.ackOnce.Do(func() {
			e.gw.Metrics.RecordCanaryAcknowledgment("tool_args")
			e.logger.Info("model output narrates a gateway marker",
				"kind", "canary_ack", "channel", "tool_args",
				"agent", e.agentName, "tool", c.Name, "surface", "arguments")
		})
	}
	if markerEcho {
		e.echoOnce.Do(func() {
			e.gw.Metrics.RecordInjectionMarkerEcho("tool_args")
			e.logger.Info("model output narrates a gateway marker",
				"kind", "sanitize_marker_echo", "channel", "tool_args",
				"agent", e.agentName, "tool", c.Name, "surface", "arguments")
		})
	}
	if refuse {
		results[idx] = &mcp.CallToolResult{
			Content: []mcp.ContentBlock{{Type: "text", Text: "[blocked by egress policy: canary detected in tool arguments]"}},
			IsError: true,
		}
		e.gw.Metrics.RecordMCPToolCall("unknown", c.Name, e.agentName, time.Since(start), errMCPCanaryBlock)
		return tripped, true
	}
	return tripped, false
}

// ExecuteMCPCallsWithUnavailable executes MCP tool calls concurrently using the registered MCP servers.
// When the canary tripwire is armed, call arguments are scanned first:
// a canary hit means the model reproduced gateway-injected context into
// an outbound tool call — the signature of injection-driven exfiltration.
// Block action refuses the call with an error result; log action allows
// it after recording. When the egress screen is enabled, tool arguments
// flagged by a deterministic signal (canary hit, unscannable arguments,
// or argument-guard violations) get one advisory adjudication per
// request (shared budget); an exfil verdict under strict action refuses
// the call. Returns a slice of tool results in the same order
// as the input calls.
func ExecuteMCPCallsWithUnavailable(h Host, in mcpExecOptions) []*mcp.CallToolResult {
	ctx, calls, gw, agentName := in.Ctx, in.Calls, in.GW, in.AgentName
	canary, screen, apiKey, unavailable := in.Canary, in.Screen, in.APIKey, in.Unavailable
	if len(calls) == 0 {
		return nil
	}

	results := make([]*mcp.CallToolResult, len(calls))
	var wg sync.WaitGroup
	// The acknowledgment counter is latched per REQUEST (NENYA-457 gap
	// 7): the MCP loop seeds one sync.Once per request
	// (ForwardOptions.ArgsAck) and every batch and client-side call site
	// shares it, so a multi-round request whose every round carries cues
	// records exactly once. The goroutines race for the latch —
	// sync.Once arbitrates.
	argsAckOnce := argsAckLatch(in)
	// NENYA-460: the sanitize-marker echo latches per request via its
	// own Once (independent from the acknowledgment latch).
	argsEchoOnce := argsEchoLatch(in)

	for i, call := range calls {
		wg.Add(1)
		go func(idx int, c mcpToolCall) {
			defer wg.Done()

			logger := gw.Logger
			if logger == nil {
				logger = slog.New(slog.NewTextHandler(io.Discard, nil))
			}

			ctxLogger := logger.With(
				"mcp_operation", "tool_call",
				"agent", agentName,
				"mcp_call_id", c.ID,
			)

			start := time.Now()

			// Canary tripwire on the tool-args egress channel: scan
			// BEFORE dispatching the call to the MCP server. Block
			// action refuses the call (unscannable arguments fail
			// closed); log action records and allows. The scan runs even
			// for a non-injected tool (below): the arguments are still an
			// egress channel worth recording.
			tripped, refused := toolArgsScanEnv{
				h: h, gw: gw, logger: ctxLogger,
				ackOnce: argsAckOnce, echoOnce: argsEchoOnce, agentName: agentName,
			}.applyVerdict(canary, c, results, idx, start)
			if refused {
				return
			}

			route, ok := gw.MCPToolIndex.Lookup(c.Name)
			if !ok {
				ctxLogger.Warn("MCP tool call failed: unknown tool", "tool", c.Name)
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "unknown MCP tool: " + c.Name}},
					IsError: true,
				}
				gw.Metrics.RecordMCPToolCall("unknown", c.Name, agentName, time.Since(start), fmt.Errorf("unknown tool"))
				return
			}

			ctxLogger = ctxLogger.With(
				"mcp_server", route.ServerName,
				"mcp_tool", route.MCPToolName,
			)

			// NENYA-183: dispatch is bounded by the agent's own server list,
			// the caller's tool grant, and the server's credential health.
			if refusal, reason, refusalKind := mcpDispatchRefusal(gw, agentName, route.ServerName, route.MCPToolName, apiKey); refusal != "" {
				ctxLogger.Warn("MCP tool call refused", "reason", reason)
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: refusal}},
					IsError: true,
				}
				gw.Metrics.RecordMCPToolCall(route.ServerName, c.Name, agentName, time.Since(start), refusalKind)
				return
			}

			// NENYA-162 loop correctness: a model naming an MCP tool the
			// session did not inject (cut by the server's tool policy or by
			// relevance-based selection) is refused with a STRUCTURED error
			// result the model can act on — never a silent drop, never an
			// upstream dispatch on a guessed name. unavailable is nil for
			// callers outside the MCP loop (the guard is then inert). The
			// refusal is counted by the selection metric, not as a server
			// call: nothing was dispatched.
			if unavailable[c.Name] {
				ctxLogger.Warn("MCP tool call refused: not injected in this session",
					"tool", c.Name, "agent", agentName)
				gw.Metrics.RecordMCPToolSearch("noninjected_call_refused")
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "[unavailable tool: " + c.Name + "]"}},
					IsError: true,
				}
				return
			}

			client := gw.MCPClients[route.ServerName]
			if client == nil {
				ctxLogger.Warn("MCP tool call failed: server not available")
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "MCP tool call refused: server unavailable"}},
					IsError: true,
				}
				gw.Metrics.RecordMCPToolCall(route.ServerName, c.Name, agentName, time.Since(start), fmt.Errorf("server not available"))
				return
			}

			toolCtx, cancel := context.WithTimeout(ctx, mcpExecTimeout)
			defer cancel()

			// Tool-argument guard (NENYA-78): schema validation, size
			// cap, and URL destination policy — the last line before a
			// model-controlled argument reaches an MCP server.
			violations, rejected := mcp.ValidateArgs(c.Arguments, route.Schema, mcp.GuardConfigFromServer(
				gw.Config.Governance.MCPGuard,
				gw.Config.MCPServers[route.ServerName].AllowedHosts,
			))
			if len(violations) > 0 && !rejected {
				// log policy: record the flags and let the call proceed.
				ctxLogger.Warn("MCP tool arguments flagged by policy (log action)",
					"violations", len(violations), "detail", mcp.SummarizeArgViolations(violations))
			}
			if rejected {
				summary := mcp.SummarizeArgViolations(violations)
				ctxLogger.Warn("MCP tool call rejected by argument guard",
					"violations", len(violations), "detail", summary)
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "[blocked by argument policy: " + summary + "]"}},
					IsError: true,
				}
				gw.Metrics.RecordMCPToolCall(route.ServerName, route.MCPToolName, agentName, time.Since(start), errMCPArgumentPolicy)
				return
			}

			// Egress screen on the tool-args channel: advisory second
			// opinion when a deterministic signal fired (canary hit or
			// argument-guard flags; unscannable arguments are already
			// refused or unadjudicable). One judgment per request;
			// strict action refuses the call.
			screenTriggered := tripped || len(violations) > 0
			if screen.ScreenToolArgs(ctx, gw, agentName, c.Arguments, screenTriggered) {
				results[idx] = &mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "[blocked by egress policy: data exfiltration detected in tool arguments]"}},
					IsError: true,
				}
				gw.Metrics.RecordMCPToolCall(route.ServerName, route.MCPToolName, agentName, time.Since(start), errMCPEgressScreen)
				return
			}

			result, err := client.CallTool(toolCtx, route.MCPToolName, c.Arguments)
			duration := time.Since(start)
			results[idx] = recordMCPCallOutcome(gw, ctxLogger, route, result, err, agentName, duration)
		}(i, call)
	}

	wg.Wait()
	return results
}

// recordMCPCallOutcome turns one dispatched tool call into its result and
// records the outcome: a refused credential marks the server unavailable so
// later requests fail closed instead of degrading to per-call errors, and a
// successful call re-proves the credential (NENYA-183).
func recordMCPCallOutcome(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, route mcp.ToolRouting, result *mcp.CallToolResult, err error, agentName string, duration time.Duration) *mcp.CallToolResult {
	if err != nil {
		if errors.Is(err, mcp.ErrAuthRejected) {
			// A refused credential (a token that expired or was revoked
			// mid-session) takes the server out of service so later requests
			// fail closed instead of degrading to per-call errors. The mark is
			// transient: it expires so a restored credential is re-probed
			// (NENYA-183). A 403 may be a single tool's ACL, which the
			// cooldown bounds.
			if _, alreadyMarked := gw.MCPUnavailableReason(route.ServerName); !alreadyMarked {
				ctxLogger.Warn("MCP server refused the configured credential, marking it unusable",
					"server", route.ServerName, "cooldown", gateway.MCPCredentialRejectionCooldown().String())
				gw.Metrics.IncMCPCredentialRejection(route.ServerName)
			}
			// A DEFINITIVE auth state (a fenced grant or a tokenless
			// session — the client-level refresh heal already ran and
			// failed, 409) surfaces as needs_auth; bare rejections stay
			// on the cooldown alone. No provider-side cooldown or
			// breaker is charged here (NENYA-42).
			markMCPNeedsAuth(gw, route.ServerName, err)
			gw.MarkMCPCredentialRejected(route.ServerName, "credential rejected")
		}
		ctxLogger.Warn("MCP tool call failed",
			"err", err,
			"duration_ms", duration.Milliseconds())
		gw.Metrics.RecordMCPToolCall(route.ServerName, route.MCPToolName, agentName, duration, err)
		return &mcp.CallToolResult{
			Content: []mcp.ContentBlock{{Type: "text", Text: fmt.Sprintf("MCP tool call failed: %v", err)}},
			IsError: true,
		}
	}
	gw.ClearMCPUnavailable(route.ServerName)
	gw.Metrics.RecordMCPToolCall(route.ServerName, route.MCPToolName, agentName, duration, err)
	textLen := 0
	if result != nil {
		textLen = len(result.Text())
	}
	ctxLogger.Debug("MCP tool call completed",
		"duration_ms", duration.Milliseconds(),
		"result_bytes", textLen)
	return result
}

// markMCPNeedsAuth flips the server's status to needs_auth when a call
// error carries a DEFINITIVE auth state (409): a fenced refresh grant
// (oauth.ErrGrantFenced) or a tokenless session (oauth.ErrNeedsAuth).
// Bare rejections (mcp.ErrAuthRejected without a fence — a tool-ACL
// 403, a transient 401) stay on the NENYA-183 unavailable cooldown:
// the status surface names needs_auth only when re-authorization is
// genuinely required. The flip is a status write plus its counter —
// no provider-side cooldown or breaker charge (NENYA-42).
func markMCPNeedsAuth(gw *gateway.NenyaGateway, serverName string, err error) {
	if gw == nil || err == nil {
		return
	}
	if !errors.Is(err, oauth.ErrGrantFenced) && !errors.Is(err, oauth.ErrNeedsAuth) {
		return
	}
	gw.SetMCPServerStatus(serverName, gateway.MCPServerStatusNeedsAuth, err)
	gw.Metrics.RecordMCPServerStatus(serverName, gateway.MCPServerStatusNeedsAuth)
}

// mcpDispatchRefusal returns the model-facing refusal text and the operator
// reason for a tool dispatch that is not allowed, or ("", "") when the call
// may proceed (NENYA-183): the server must be in the agent's own MCP
// configuration (the registry is global), the caller's tool grant must cover
// the tool, and the server must not be marked unusable for a credential
// reason. The texts share one shape and name no server or header, so a model
// cannot echo configured server names to the client.
func mcpDispatchRefusal(gw *gateway.NenyaGateway, agentName, serverName, toolName string, apiKey *config.ApiKey) (string, string, error) {
	if !gw.AgentHasMCPServer(agentName, serverName) {
		return "MCP tool call refused: server not configured for this agent",
			"server not configured for this agent", errMCPNotGranted
	}
	if !auth.AuthorizeMCPTool(apiKey, serverName, toolName) {
		return "MCP tool call refused: not permitted for this API key",
			"outside the key's tool grant", errMCPNotGranted
	}
	if reason, unavailable := gw.MCPUnavailableReason(serverName); unavailable {
		return "MCP tool call refused: server unusable", reason, errMCPServerUnavailable
	}
	return "", "", nil
}

// errMCPNotGranted is the sentinel recorded when a model asks for an MCP tool
// outside the authenticated key's grant (NENYA-183).
var errMCPNotGranted = errors.New("tool outside the key's grant")

// errMCPServerUnavailable marks a dispatch refused because the server is
// recorded as unusable for a credential reason (NENYA-183).
var errMCPServerUnavailable = errors.New("MCP server unusable")

// errMCPArgumentPolicy is the sentinel returned when the argument
// guard rejects a dispatch (any MCP path).
var errMCPArgumentPolicy = errors.New("argument policy")

// errMCPCanaryBlock marks a tool call refused by the canary tripwire.
var errMCPCanaryBlock = errors.New("canary block")

// errMCPEgressScreen marks a tool call refused by the advisory egress
// screen (distinct from the deterministic argument guard).
var errMCPEgressScreen = errors.New("egress screen")

// guardMCPArgs runs the tool-argument guard for dispatches that are not
// routed through the tool registry (auto-search, auto-save): size cap
// and URL policy apply; schema validation is skipped (no declared
// schema at these call sites). Rejections log once; log-policy flags
// are recorded and allowed. The caller turns rejections into its own
// failure semantics (auto-search failure, auto-save fallback) and
// records its own outcome metric.
// guardMCPArgs returns nil when the dispatch is allowed, or the sentinel that
// names why it was refused (errMCPNotGranted, errMCPArgumentPolicy) so callers
// can record the right outcome.
func guardMCPArgs(gw *gateway.NenyaGateway, logger *slog.Logger, d mcpGuardDispatch) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// NENYA-183: auto-search and auto-save are tool dispatches too, so the
	// caller's grant caps them as well.
	if !auth.AuthorizeMCPTool(d.APIKey, d.ServerName, d.ToolName) {
		logger.Warn("MCP dispatch refused: outside the key's grant",
			"purpose", d.Purpose, "server", d.ServerName, "tool", d.ToolName)
		return errMCPNotGranted
	}
	if reason, unavailable := gw.MCPUnavailableReason(d.ServerName); unavailable {
		logger.Warn("MCP dispatch refused: server unusable",
			"purpose", d.Purpose, "server", d.ServerName, "tool", d.ToolName, "reason", reason)
		return errMCPServerUnavailable
	}
	cfg := mcp.GuardConfigFromServer(gw.Config.Governance.MCPGuard, gw.Config.MCPServers[d.ServerName].AllowedHosts)
	violations, rejected := mcp.ValidateArgs(d.Args, nil, cfg)
	if len(violations) > 0 {
		summary := mcp.SummarizeArgViolations(violations)
		if rejected {
			logger.Warn("MCP dispatch rejected by argument guard",
				"purpose", d.Purpose, "server", d.ServerName, "tool", d.ToolName, "detail", summary)
			return errMCPArgumentPolicy
		}
		// log policy: flag and allow.
		logger.Warn("MCP dispatch flagged by argument policy (log action)",
			"purpose", d.Purpose, "server", d.ServerName, "tool", d.ToolName, "detail", summary)
	}
	return nil
}

// ApplySpotlightToParts applies the untrusted-content spotlight envelope to a
// tool result's content array (NENYA-149): only its text parts are enveloped —
// an image part is binary and has no envelope home. Returns whether any part
// was actually enveloped, so the spotlight counter does not fire for an
// image-only result.
func ApplySpotlightToParts(content any, settings pipeline.SpotlightSettings, server, tool string) (any, bool) {
	parts, ok := content.([]any)
	if !ok {
		return content, false
	}
	enveloped := false
	for _, raw := range parts {
		part, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if part["type"] != "text" {
			continue
		}
		text, _ := part["text"].(string)
		part["text"] = settings.Apply(text, pipeline.SpotlightSourceTool(server, tool))
		enveloped = true
	}
	return parts, enveloped
}

// buildToolResultMessage formats one MCP call/result pair as an OpenAI tool
// message: the tool text (spotlight-enveloped), plus the result's image blocks
// gated on the routed target (NENYA-149).
func buildToolResultMessage(call mcpToolCall, result *mcp.CallToolResult, opts mcpAppendContext) map[string]any {
	settings, metrics, toolIndex := opts.Settings, opts.Metrics, opts.ToolIndex
	content := result.Text()
	if result.IsError {
		content = "[MCP Error] " + content
	}
	// NENYA-149: image blocks ride only when the routed model and target
	// format can carry them; rejected images are dropped with a counter and
	// a debug log, and the omission is made visible in the tool text.
	contentAny, drops := ToolResultContent(content, result, opts.Vision, opts.Logger)
	RecordVisionDrops(metrics, drops)
	server, tool := "unknown", call.Name
	// The registry is the source of truth for the (server, tool) pair: the
	// advertised name is sanitized and may be disambiguated, so re-splitting
	// it would mislabel the spotlight source (NENYA-172).
	if toolIndex != nil {
		if route, ok := toolIndex.Lookup(call.Name); ok {
			server, tool = route.ServerName, route.MCPToolName
		}
	}
	if server == "unknown" {
		if s, t, ok := mcp.ParseMCPCall(call.Name); ok {
			server, tool = s, t
		}
	}
	if text, ok := contentAny.(string); ok {
		contentAny = settings.Apply(text, pipeline.SpotlightSourceTool(server, tool))
		if settings.Enabled {
			metrics.RecordSpotlighted("mcp:" + server)
		}
	} else {
		var enveloped bool
		contentAny, enveloped = ApplySpotlightToParts(contentAny, settings, server, tool)
		if settings.Enabled && enveloped {
			metrics.RecordSpotlighted("mcp:" + server)
		}
	}
	return map[string]any{
		"role":         "tool",
		"tool_call_id": call.ID,
		"content":      contentAny,
	}
}

// AppendMCPResults appends MCP tool results to the request payload's messages array.
// The results are formatted as OpenAI tool messages with the corresponding tool call IDs.
// AppendMCPResults appends the assistant tool-call message and one tool
// result message per call to the payload's conversation, applying
// spotlight enveloping to result content. It returns the appended message
// maps (the same maps now referenced by the payload) so the MCP loop can
// re-scan them through the deterministic security interceptors (NENYA-136).
func AppendMCPResults(payload map[string]any, calls []mcpToolCall, results []*mcp.CallToolResult, assistantMsg map[string]any, opts mcpAppendContext) []map[string]any {
	if len(calls) == 0 || len(results) == 0 {
		return nil
	}

	messages, ok := payload["messages"].([]any)
	if !ok {
		return nil
	}

	var appended []map[string]any

	// Inject assistant message if provided
	if assistantMsg != nil {
		messages = append(messages, assistantMsg)
		appended = append(appended, assistantMsg)
	}

	var toolResults []any
	for i, call := range calls {
		if i >= len(results) || results[i] == nil {
			continue
		}
		toolResult := buildToolResultMessage(call, results[i], opts)
		toolResults = append(toolResults, toolResult)
		appended = append(appended, toolResult)
	}

	newMessages := make([]any, 0, util.AddCap(len(messages), len(toolResults)))
	newMessages = append(newMessages, messages...)
	newMessages = append(newMessages, toolResults...)

	payload["messages"] = newMessages
	return appended
}
