package stream

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"

	"github.com/nenya/internal/util"
)

// safeFloatToInt converts a float64 to int with overflow protection. The
// boundary is the exact float 2⁶³ (constant rounding makes `v > math.MaxInt`
// pass for float64(1<<63), and int(that) is implementation-defined — the
// CWE-190 §7 guard the responsesToInt clamp mirrors).
func safeFloatToInt(v float64) int {
	if v >= 1<<63 || v < math.MinInt {
		return 0
	}
	return int(v)
}

type anthropicBlock struct {
	index       int
	blockType   string
	toolUseID   string
	toolUseName string
	// inputJSON accumulates the input_json_delta stream of a
	// server_tool_use block (Gateway Hardening II): the compact input is
	// part of the degradation marker emitted at content_block_stop, so
	// streaming and buffered markers are identical for the same block.
	inputJSON strings.Builder
}

type AnthropicTransformer struct {
	mu                    sync.Mutex
	messageID             string
	model                 string
	promptTokens          int
	outputTokens          int
	cacheCreationTokens   int
	cacheReadTokens       int
	cacheCreation5mTokens int
	cacheCreation1hTokens int
	iterations            []map[string]interface{}
	hasToolCalls          bool
	blockMap              map[int]*anthropicBlock
	malformedIndexes      map[int]bool
	streamDone            bool
}

func NewAnthropicTransformer() *AnthropicTransformer {
	return &AnthropicTransformer{
		blockMap:         make(map[int]*anthropicBlock),
		malformedIndexes: make(map[int]bool),
	}
}

func (t *AnthropicTransformer) TransformSSEChunk(ctx context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, ErrEventConsumed
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}

	var event map[string]interface{}
	if err := json.Unmarshal(data, &event); err != nil {
		slog.Debug("Failed to unmarshal SSE event, passthrough", "error", err, "data", string(data))
		return data, nil
	}

	eventType, _ := event["type"].(string)

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.streamDone {
		slog.Debug("Dropping chunk after stream_done", "event", eventType)
		return nil, ErrEventConsumed
	}

	switch eventType {
	case "message_start":
		return t.handleMessageStart(event)
	case "content_block_start":
		return t.handleContentBlockStart(event)
	case "content_block_delta":
		return t.handleContentBlockDelta(event)
	case "content_block_stop":
		return t.handleContentBlockStop(event)
	case "message_delta":
		return t.handleMessageDelta(event)
	case "message_stop":
		return t.handleMessageStop()
	case "ping":
		return nil, ErrEventConsumed
	default:
		return data, nil
	}
}

func (t *AnthropicTransformer) handleMessageStart(event map[string]interface{}) ([]byte, error) {
	msg, ok := event["message"].(map[string]interface{})
	if !ok {
		return nil, ErrEventConsumed
	}

	t.messageID, _ = msg["id"].(string)
	t.model, _ = msg["model"].(string)

	if t.messageID == "" {
		t.messageID = "anthropic-" + util.GenerateID()
	}

	if usage, ok := msg["usage"].(map[string]interface{}); ok {
		t.extractUsage(usage)
	}

	return nil, ErrEventConsumed
}

// extractUsage parses token accounting fields from an Anthropic usage object
// into the transformer's cached counters. Unknown or malformed fields are
// silently skipped to keep streaming resilient to provider schema drift.
func (t *AnthropicTransformer) extractUsage(usage map[string]interface{}) {
	if it, ok := usage["input_tokens"].(float64); ok {
		t.promptTokens = safeFloatToInt(it)
	}
	if ct, ok := usage["cache_creation_input_tokens"].(float64); ok {
		t.cacheCreationTokens = safeFloatToInt(ct)
	}
	if rt, ok := usage["cache_read_input_tokens"].(float64); ok {
		t.cacheReadTokens = safeFloatToInt(rt)
	}
	t.extractCacheCreation(usage)
	t.extractIterations(usage)
}

// extractCacheCreation parses the per-TTL cache_creation breakdown object.
func (t *AnthropicTransformer) extractCacheCreation(usage map[string]interface{}) {
	cc, ok := usage["cache_creation"].(map[string]interface{})
	if !ok {
		return
	}
	if e5m, ok := cc["ephemeral_5m_input_tokens"].(float64); ok {
		t.cacheCreation5mTokens = safeFloatToInt(e5m)
	}
	if e1h, ok := cc["ephemeral_1h_input_tokens"].(float64); ok {
		t.cacheCreation1hTokens = safeFloatToInt(e1h)
	}
}

// extractIterations parses the iterations array, keeping only well-formed
// map entries and dropping anything else.
func (t *AnthropicTransformer) extractIterations(usage map[string]interface{}) {
	iterRaw, ok := usage["iterations"].([]interface{})
	if !ok {
		return
	}
	t.iterations = make([]map[string]interface{}, 0, len(iterRaw))
	for _, i := range iterRaw {
		if m, ok := i.(map[string]interface{}); ok {
			t.iterations = append(t.iterations, m)
		}
	}
}

func (t *AnthropicTransformer) handleContentBlockStart(event map[string]interface{}) ([]byte, error) {
	idx := getFloat64(event, "index")
	if idx < 0 || idx > math.MaxInt32 {
		slog.Warn("Content block index out of valid range", "index", idx)
		return nil, ErrEventConsumed
	}
	index := safeFloatToInt(idx)

	blockRaw, ok := event["content_block"].(map[string]interface{})
	if !ok {
		return nil, ErrEventConsumed
	}

	blockType, _ := blockRaw["type"].(string)
	blockTypeLower := strings.ToLower(blockType)
	block := &anthropicBlock{index: index, blockType: blockTypeLower}
	if prev, exists := t.blockMap[index]; exists {
		if t.blockIdentityDiffers(prev, blockTypeLower, blockRaw) {
			// 1864b13b (operator decision: fail-closed): a repeated
			// content_block_start with a DIFFERENT identity under one index
			// is a protocol-violating emitter gluing two blocks — serving it
			// would orphan the first block's accumulated args. Emit an
			// in-band error frame (the client keeps the first block's clean
			// deltas plus an explicit error, never glued garbage) and latch
			// the index so its remaining deltas are consumed. The frame is
			// the provider's fault (malformed upstream), so the existing
			// error-frame machinery charges it once and blocks the cache.
			t.malformedIndexes[index] = true
			return t.marshalChunk(map[string]interface{}{
				"error": map[string]interface{}{
					"message": fmt.Sprintf("malformed tool-call assembly: distinct content block under index %d", index),
					"type":    "gateway_error",
				},
			})
		}
		// Identical repetition: legal — keep the accumulated block.
		return nil, ErrEventConsumed
	}
	t.blockMap[index] = block

	switch blockTypeLower {
	case "text":
		if text, ok := blockRaw["text"].(string); ok && text != "" {
			return t.marshalChunk(t.makeOpenAIChunk(
				map[string]interface{}{"content": text}, nil))
		}
		return nil, ErrEventConsumed
	case "thinking":
		if thinking, ok := blockRaw["thinking"].(string); ok && thinking != "" {
			return t.marshalChunk(t.makeOpenAIChunk(
				map[string]interface{}{"content": "<thinking>" + thinking + "</thinking>"}, nil))
		}
		return nil, ErrEventConsumed
	case "redacted_thinking":
		return nil, ErrEventConsumed
	case "server_tool_use", "tool_search_tool_result":
		return t.handleDeferredToolBlockStart(index, block, blockRaw)
	case "tool_use":
		block.toolUseID, _ = blockRaw["id"].(string)
		block.toolUseName, _ = blockRaw["name"].(string)
		t.hasToolCalls = true

		tcIndex := indexToToolCall(index, t.blockMap)
		tc := map[string]interface{}{
			"index": tcIndex,
			"id":    block.toolUseID,
			"type":  "function",
			"function": map[string]interface{}{
				"name":      block.toolUseName,
				"arguments": "",
			},
		}
		return t.marshalChunk(t.makeOpenAIChunk(
			map[string]interface{}{"tool_calls": []interface{}{tc}}, nil))
	default:
		slog.Debug("Unknown Anthropic content block type", "type", blockType, "normalized", blockTypeLower, "index", index)
		return nil, ErrEventConsumed
	}
}

// blockIdentityDiffers reports whether a repeated content_block_start
// carries a DIFFERENT identity than the block it would overwrite (1864b13b):
// the block type, and for tool_use blocks the tool id/name. Residual
// boundary (1864b13b round-1 NIT-1): a repeated NON-tool start of the same
// type with different content (text→text) is treated as identical
// repetition — its deltas flow into the first block, gluing text silently.
// Non-tool blocks carry no per-block identity on the wire, so that variant
// has no detectable boundary signal (the id-less residual's sibling).
func (t *AnthropicTransformer) blockIdentityDiffers(prev *anthropicBlock, blockType string, blockRaw map[string]interface{}) bool {
	if prev.blockType != blockType {
		return true
	}
	if blockType == "tool_use" {
		id, _ := blockRaw["id"].(string)
		name, _ := blockRaw["name"].(string)
		return prev.toolUseID != id || prev.toolUseName != name
	}
	return false
}

func (t *AnthropicTransformer) handleContentBlockDelta(event map[string]interface{}) ([]byte, error) {
	idx := getFloat64(event, "index")
	if idx < 0 || idx > math.MaxInt32 {
		slog.Warn("Content block delta index out of valid range", "index", idx)
		return nil, ErrEventConsumed
	}
	index := safeFloatToInt(idx)

	if t.malformedIndexes[index] {
		// 1864b13b: a latched conflicted index — consume everything further
		// so no glued delta reaches the client after the in-band error.
		return nil, ErrEventConsumed
	}
	block, ok := t.blockMap[index]
	if !ok {
		return nil, ErrEventConsumed
	}

	deltaRaw, ok := event["delta"].(map[string]interface{})
	if !ok {
		return nil, ErrEventConsumed
	}

	deltaType, _ := deltaRaw["type"].(string)

	switch block.blockType {
	case "text":
		return t.handleTextDelta(deltaRaw, deltaType, index)
	case "thinking":
		return t.handleThinkingDelta(deltaRaw, deltaType, index)
	case "redacted_thinking":
		return nil, ErrEventConsumed
	case "tool_use":
		return t.handleToolUseDelta(deltaRaw, deltaType, index, t.blockMap)
	case "server_tool_use":
		// Gateway Hardening II: input_json_delta accumulates toward the
		// content_block_stop marker (server-internal payload, consumed).
		return t.handleDeferredToolDelta(block, deltaType, deltaRaw)
	default:
		slog.Debug("Unknown Anthropic content block type in delta", "type", block.blockType, "index", index)
		return nil, ErrEventConsumed
	}
}

func (t *AnthropicTransformer) handleTextDelta(deltaRaw map[string]interface{}, deltaType string, index int) ([]byte, error) {
	if deltaType != "text_delta" {
		return nil, ErrEventConsumed
	}

	payload := map[string]interface{}{}
	if text, ok := deltaRaw["text"].(string); ok && text != "" {
		payload["content"] = text
	}

	if len(payload) == 0 {
		return nil, ErrEventConsumed
	}

	return t.marshalChunk(t.makeOpenAIChunk(payload, nil))
}

func (t *AnthropicTransformer) handleThinkingDelta(deltaRaw map[string]interface{}, deltaType string, index int) ([]byte, error) {
	if deltaType != "thinking_delta" {
		return nil, ErrEventConsumed
	}

	payload := map[string]interface{}{}
	if thinking, ok := deltaRaw["thinking"].(string); ok && thinking != "" {
		payload["content"] = thinking
	}

	if len(payload) == 0 {
		return nil, ErrEventConsumed
	}

	return t.marshalChunk(t.makeOpenAIChunk(payload, nil))
}

// handleDeferredToolBlockStart degrades Anthropic's server-side tool-search
// blocks to visible OpenAI content markers (Gateway Hardening II, GoModel
// #1209/#1214). tool_search_tool_result arrives complete and emits its
// marker immediately (bare marker when no references survive). The
// server_tool_use action streams its query as input_json_delta, so its
// marker — identical to the buffered form, compact input included — is
// emitted at content_block_stop after the deltas accumulate in the block.
// Deltas are consumed either way: the payload is server-internal.
func (t *AnthropicTransformer) handleDeferredToolBlockStart(index int, block *anthropicBlock, blockRaw map[string]interface{}) ([]byte, error) {
	if block.blockType == "tool_search_tool_result" {
		names := ToolReferenceNames(blockRaw["content"])
		if len(names) == 0 {
			return t.marshalChunk(t.makeOpenAIChunk(
				map[string]interface{}{"content": "[deferred tools]"}, nil))
		}
		return t.marshalChunk(t.makeOpenAIChunk(
			map[string]interface{}{"content": "[deferred tools: " + BoundedToolList(names) + "]"}, nil))
	}
	block.toolUseName, _ = blockRaw["name"].(string)
	return nil, ErrEventConsumed
}

// handleDeferredToolDelta accumulates a server_tool_use input_json_delta
// into the block; nothing reaches the client until content_block_stop.
// Accumulation is capped EXACTLY at deferredInputMaxBytes (the write is
// sliced to the remaining room): a hostile upstream can otherwise stream
// unlimited delta frames into memory; once the cap is hit the stop marker
// falls back to the name-only form.
func (t *AnthropicTransformer) handleDeferredToolDelta(block *anthropicBlock, deltaType string, deltaRaw map[string]interface{}) ([]byte, error) {
	if deltaType != "input_json_delta" {
		return nil, ErrEventConsumed
	}
	partial, ok := deltaRaw["partial_json"].(string)
	if !ok || block.inputJSON.Len() >= deferredInputMaxBytes {
		return nil, ErrEventConsumed
	}
	if room := deferredInputMaxBytes - block.inputJSON.Len(); len(partial) > room {
		partial = partial[:room]
	}
	block.inputJSON.WriteString(partial)
	return nil, ErrEventConsumed
}

// deferredInputMaxBytes bounds the accumulated input_json_delta of a
// server_tool_use block (Gateway Hardening II, review round 2). CompactJSON
// caps the marker's payload, but the accumulation itself must also be capped:
// per-frame scanner limits do not bound the stream's total.
const deferredInputMaxBytes = 64 << 10

// handleDeferredToolStop emits the server_tool_use degradation marker with
// the compact accumulated input — identical to the buffered marker for the
// same block. Truncated accumulation (cap hit) or invalid partial JSON fails
// closed to the name-only marker. The blockMap entry is consumed: a repeated
// stop for the same index cannot re-emit. Non-deferred blocks keep the inert
// stop behavior.
func (t *AnthropicTransformer) handleDeferredToolStop(event map[string]interface{}) ([]byte, error) {
	idxRaw, present := event["index"].(float64)
	if !present || idxRaw < 0 || idxRaw > math.MaxInt32 {
		return nil, ErrEventConsumed
	}
	index := safeFloatToInt(idxRaw)
	block, ok := t.blockMap[index]
	if !ok || block.blockType != "server_tool_use" {
		return nil, ErrEventConsumed
	}
	delete(t.blockMap, index)
	accumulated := block.inputJSON.String()
	if len(accumulated) >= deferredInputMaxBytes {
		// The accumulation filled the cap: the payload may be truncated,
		// and a compacted fragment could misrepresent the query.
		return t.marshalChunk(t.makeOpenAIChunk(
			map[string]interface{}{"content": "[tool search: " + block.toolUseName + "]"}, nil))
	}
	marker := "[tool search: " + block.toolUseName + "]"
	if raw := strings.TrimSpace(accumulated); raw != "" {
		var parsed interface{}
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			if compact := CompactJSON(parsed); compact != "" {
				marker = "[tool search: " + block.toolUseName + " " + compact + "]"
			}
		}
	}
	return t.marshalChunk(t.makeOpenAIChunk(
		map[string]interface{}{"content": marker}, nil))
}

func (t *AnthropicTransformer) handleToolUseDelta(deltaRaw map[string]interface{}, deltaType string, index int, blocks map[int]*anthropicBlock) ([]byte, error) {
	if deltaType != "input_json_delta" {
		return nil, ErrEventConsumed
	}

	payload := map[string]interface{}{}
	if partial, ok := deltaRaw["partial_json"].(string); ok && partial != "" {
		tcIndex := indexToToolCall(index, blocks)
		payload["tool_calls"] = []interface{}{
			map[string]interface{}{
				"index": tcIndex,
				"function": map[string]interface{}{
					"arguments": partial,
				},
			},
		}
	}

	if len(payload) == 0 {
		return nil, ErrEventConsumed
	}

	return t.marshalChunk(t.makeOpenAIChunk(payload, nil))
}

func (t *AnthropicTransformer) handleContentBlockStop(event map[string]interface{}) ([]byte, error) {
	return t.handleDeferredToolStop(event)
}

func (t *AnthropicTransformer) handleMessageDelta(event map[string]interface{}) ([]byte, error) {
	delta, ok := event["delta"].(map[string]interface{})
	if !ok {
		return nil, ErrEventConsumed
	}

	stopReason, _ := delta["stop_reason"].(string)

	if usage, ok := event["usage"].(map[string]interface{}); ok {
		if ot, ok := usage["output_tokens"].(float64); ok {
			t.outputTokens = safeFloatToInt(ot)
		}
	}

	finishReason := mapStopReason(stopReason)

	chunk := t.makeOpenAIChunk(map[string]interface{}{}, &finishReason)
	// Use overflow-safe addition: token counters can originate from untrusted
	// upstream usage fields, so clamp to math.MaxInt instead of wrapping.
	totalPromptTokens := util.AddCap(util.AddCap(t.cacheReadTokens, t.cacheCreationTokens), t.promptTokens)
	totalAll := util.AddCap(totalPromptTokens, t.outputTokens)

	usage := map[string]interface{}{
		"prompt_tokens":               totalPromptTokens,
		"completion_tokens":           t.outputTokens,
		"total_tokens":                totalAll,
		"prompt_cache_hit_tokens":     t.cacheReadTokens,
		"prompt_cache_miss_tokens":    t.promptTokens,
		"cache_creation_tokens":       t.cacheCreationTokens,
		"cache_read_input_tokens":     t.cacheReadTokens,
		"cache_creation_input_tokens": t.cacheCreationTokens,
	}

	if t.cacheCreation5mTokens > 0 || t.cacheCreation1hTokens > 0 {
		usage["cache_creation"] = map[string]interface{}{
			"ephemeral_5m_input_tokens": t.cacheCreation5mTokens,
			"ephemeral_1h_input_tokens": t.cacheCreation1hTokens,
		}
	}

	if len(t.iterations) > 0 {
		usage["iterations"] = t.iterations
	}

	chunk["usage"] = usage

	return t.marshalChunk(chunk)
}

func (t *AnthropicTransformer) handleMessageStop() ([]byte, error) {
	t.streamDone = true
	t.blockMap = make(map[int]*anthropicBlock)
	return []byte(DonePayload), nil
}

// Reset clears all transformer state for reuse with a new stream.
func (t *AnthropicTransformer) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.messageID = ""
	t.model = ""
	t.promptTokens = 0
	t.outputTokens = 0
	t.cacheCreationTokens = 0
	t.cacheReadTokens = 0
	t.cacheCreation5mTokens = 0
	t.cacheCreation1hTokens = 0
	t.iterations = nil
	t.hasToolCalls = false
	t.blockMap = make(map[int]*anthropicBlock)
	t.streamDone = false
}

func (t *AnthropicTransformer) makeOpenAIChunk(delta map[string]interface{}, finishReason *string) map[string]interface{} {
	chunk := map[string]interface{}{
		"id":      t.messageID,
		"object":  "chat.completion.chunk",
		"created": 0,
		"model":   t.model,
	}

	choice := map[string]interface{}{"index": 0}
	if delta != nil {
		choice["delta"] = delta
	} else {
		choice["delta"] = map[string]interface{}{}
	}
	if finishReason != nil {
		choice["finish_reason"] = *finishReason
	} else {
		choice["finish_reason"] = nil
	}
	chunk["choices"] = []interface{}{choice}

	return chunk
}

func (t *AnthropicTransformer) marshalChunk(chunk map[string]interface{}) ([]byte, error) {
	b, err := json.Marshal(chunk)
	if err != nil {
		return nil, fmt.Errorf("anthropic: failed to marshal streaming chunk: %w", err)
	}
	return b, nil
}

func getFloat64(m map[string]interface{}, key string) float64 {
	if v, ok := m[key].(float64); ok {
		return v
	}
	return 0
}

func mapStopReason(reason string) string {
	switch reason {
	case "end_turn":
		return "stop"
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "refusal":
		return "content_filter"
	case "pause_turn":
		// Resumable terminal (NENYA-174): OpenAI semantics have no
		// resume verb, so an OpenAI-facing client sees the turn end. The
		// raw stop_reason stays on the Anthropic shape.
		return "stop"
	default:
		slog.Debug("Unknown Anthropic stop_reason, defaulting to 'stop'", "reason", reason)
		return "stop"
	}
}

func indexToToolCall(idx int, blocks map[int]*anthropicBlock) int {
	if idx < 0 {
		return -1
	}
	tcCount := 0
	for i := 0; i <= idx; i++ {
		if b, ok := blocks[i]; ok && b.blockType == "tool_use" {
			tcCount++
		}
	}
	return tcCount - 1
}
