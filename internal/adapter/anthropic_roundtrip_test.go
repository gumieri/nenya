package adapter

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// NENYA-489 pins: the thinking_blocks interop round-trip. Emit is
// knob-gated (ConvertAnthropicToOpenAIBodyRoundtripped); read is
// presence-driven (a client sending thinking_blocks opts in, everyone else
// sees zero change).

func roundtripAnthropicBody() map[string]interface{} {
	return map[string]interface{}{
		"model": "claude-test",
		"content": []interface{}{
			map[string]interface{}{
				"type":      "thinking",
				"thinking":  "step one about the puzzle",
				"signature": "foreign-encrypted-blob-942bda9",
			},
			map[string]interface{}{"type": "text", "text": "the answer"},
		},
		"stop_reason": "end_turn",
	}
}

func TestThinkingRoundtrip_EmitKnobOn(t *testing.T) {
	a := NewAnthropicAdapter()
	report := NewDropReport()
	out := a.ConvertAnthropicToOpenAIBodyRoundtripped(roundtripAnthropicBody(), false, report)

	choice := out["choices"].([]interface{})[0].(map[string]interface{})
	msg := choice["message"].(map[string]interface{})
	if got, _ := msg["reasoning_content"].(string); got != "step one about the puzzle" {
		t.Fatalf("reasoning_content = %q, want the thinking text", got)
	}
	tbs, ok := msg["thinking_blocks"].([]interface{})
	if !ok || len(tbs) != 1 {
		t.Fatalf("thinking_blocks = %v, want exactly 1 entry", msg["thinking_blocks"])
	}
	tb := tbs[0].(map[string]interface{})
	if tb["type"] != "thinking" || tb["thinking"] != "step one about the puzzle" || tb["signature"] != "foreign-encrypted-blob-942bda9" {
		t.Fatalf("thinking_blocks[0] = %v, want the signed block carried verbatim", tb)
	}
	for _, k := range report.Kinds() {
		if k == "thinking_signature" {
			t.Fatalf("carried signature must not be reported as a drop, kinds = %v", report.Kinds())
		}
	}
}

func TestThinkingRoundtrip_EmitKnobOffUnchanged(t *testing.T) {
	a := NewAnthropicAdapter()
	report := NewDropReport()
	out := a.ConvertAnthropicToOpenAIBodyReported(roundtripAnthropicBody(), false, report)

	choice := out["choices"].([]interface{})[0].(map[string]interface{})
	msg := choice["message"].(map[string]interface{})
	if _, has := msg["thinking_blocks"]; has {
		t.Fatalf("knob-off must not emit thinking_blocks, got %v", msg["thinking_blocks"])
	}
	found := false
	for _, k := range report.Kinds() {
		if k == "thinking_signature" {
			found = true
		}
	}
	if !found {
		t.Fatalf("knob-off keeps the thinking_signature drop report, kinds = %v", report.Kinds())
	}
}

func TestThinkingRoundtrip_EmitBounds(t *testing.T) {
	a := NewAnthropicAdapter()
	blocks := make([]interface{}, 0, 70)
	for i := 0; i < 70; i++ {
		blocks = append(blocks, map[string]interface{}{
			"type":      "thinking",
			"thinking":  "r",
			"signature": "s",
		})
	}
	body := roundtripAnthropicBody()
	body["content"] = blocks

	out := a.ConvertAnthropicToOpenAIBodyRoundtripped(body, false, NewDropReport())
	choice := out["choices"].([]interface{})[0].(map[string]interface{})
	msg := choice["message"].(map[string]interface{})
	tbs, _ := msg["thinking_blocks"].([]interface{})
	if len(tbs) != 64 {
		t.Fatalf("thinking_blocks carried %d entries, want the 64-entry bound", len(tbs))
	}
}

func roundtripOpenAIBody(tbs []interface{}, extra map[string]interface{}) map[string]interface{} {
	msg := map[string]interface{}{
		"role":            "assistant",
		"content":         "the answer",
		"thinking_blocks": tbs,
	}
	for k, v := range extra {
		msg[k] = v
	}
	return map[string]interface{}{
		"model":    "claude-sonnet-5",
		"messages": []interface{}{msg},
	}
}

func mustForward(t *testing.T, a *AnthropicAdapter, body map[string]interface{}) []interface{} {
	t.Helper()
	out := a.ConvertOpenAIToAnthropicBody(body, "claude-sonnet-5", false, CacheOpts{})
	msgs, ok := out["messages"].([]interface{})
	if !ok || len(msgs) == 0 {
		t.Fatalf("no converted messages: %v", out["messages"])
	}
	first := msgs[0].(map[string]interface{})
	blocks, ok := first["content"].([]interface{})
	if !ok {
		t.Fatalf("content is not a block array: %v", first["content"])
	}
	return blocks
}

func TestThinkingRoundtrip_ReadSignedBlock(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{
			"type":      "thinking",
			"thinking":  "step one about the puzzle",
			"signature": "sig-942bda9",
		},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	if len(blocks) < 2 {
		t.Fatalf("expected thinking + text blocks, got %v", blocks)
	}
	tb := blocks[0].(map[string]interface{})
	if tb["type"] != "thinking" || tb["thinking"] != "step one about the puzzle" || tb["signature"] != "sig-942bda9" {
		t.Fatalf("first block = %v, want the signed thinking block (reasoning first)", tb)
	}
	text := blocks[1].(map[string]interface{})
	if text["type"] != "text" || text["text"] != "the answer" {
		t.Fatalf("second block = %v, want the text block verbatim", text)
	}
}

func TestThinkingRoundtrip_ReadUnsignedBecomesReasoningText(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "thinking", "thinking": "unsigned musing"},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	tb := blocks[0].(map[string]interface{})
	if tb["type"] != "text" || !strings.HasPrefix(tb["text"].(string), "[reasoning] unsigned musing") {
		t.Fatalf("unsigned thinking must surface as a [reasoning] text block, got %v", tb)
	}
	for _, b := range blocks {
		if b.(map[string]interface{})["type"] == "thinking" {
			t.Fatal("unsigned thinking must never ride as a thinking block")
		}
	}
}

func TestThinkingRoundtrip_ReadSignatureOnlyRebindsReasoning(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "thinking", "signature": "sig-only-1"},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, map[string]interface{}{
		"reasoning_content": "paired reasoning text",
	}))

	tb := blocks[0].(map[string]interface{})
	if tb["type"] != "thinking" || tb["thinking"] != "paired reasoning text" || tb["signature"] != "sig-only-1" {
		t.Fatalf("signature-only entry must re-bind reasoning_content, got %v", tb)
	}
	for _, b := range blocks {
		bm := b.(map[string]interface{})
		if bm["type"] == "text" && strings.Contains(bm["text"].(string), "paired reasoning text") {
			t.Fatalf("re-bound reasoning must not be duplicated as text, blocks = %v", blocks)
		}
	}
}

func TestThinkingRoundtrip_ReadOrphanSignatureDropped(t *testing.T) {
	// Review r1 SHOULD FIX: the drop must be distinguishable from "field
	// ignored" — assert the orphan Warn through a bounded slog handler.
	var logBuf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "thinking", "signature": "orphan-1"},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	if len(blocks) != 1 || blocks[0].(map[string]interface{})["type"] != "text" {
		t.Fatalf("orphan signature must be dropped leaving the text block, got %v", blocks)
	}
	if !strings.Contains(logBuf.String(), "no reasoning_content to pair") {
		t.Fatalf("orphan drop must Warn, log = %q", logBuf.String())
	}
}

func TestThinkingRoundtrip_ReadRedactedPassesThrough(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "redacted_thinking", "data": "opaque-blob"},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	tb := blocks[0].(map[string]interface{})
	if tb["type"] != "redacted_thinking" || tb["data"] != "opaque-blob" {
		t.Fatalf("redacted_thinking must pass through verbatim, got %v", tb)
	}
}

func TestThinkingRoundtrip_ReadBounds(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := make([]interface{}, 0, 70)
	for i := 0; i < 70; i++ {
		tbs = append(tbs, map[string]interface{}{
			"type":      "thinking",
			"thinking":  "r",
			"signature": "s",
		})
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	count := 0
	for _, b := range blocks {
		if b.(map[string]interface{})["type"] == "thinking" {
			count++
		}
	}
	if count != 64 {
		t.Fatalf("honored %d thinking blocks, want the 64-entry bound", count)
	}
}

func TestThinkingRoundtrip_ReadAbsentFieldUnchanged(t *testing.T) {
	a := NewAnthropicAdapter()
	body := map[string]interface{}{
		"model":    "claude-sonnet-5",
		"messages": []interface{}{map[string]interface{}{"role": "assistant", "content": "plain"}},
	}
	blocks := mustForward(t, a, body)
	if len(blocks) != 1 || blocks[0].(map[string]interface{})["text"] != "plain" {
		t.Fatalf("no thinking_blocks field must convert exactly as before, got %v", blocks)
	}
}

// TestThinkingRoundtrip_ReadEmptySignatureDropped pins the review r2 MUST
// FIX: a signature-only entry with an EMPTY signature must never re-bind
// into an unsigned thinking block (the guaranteed-400 shape that persists in
// the client's history) — it drops with the empty-signature Warn.
func TestThinkingRoundtrip_ReadEmptySignatureDropped(t *testing.T) {
	var logBuf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "thinking", "signature": ""},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, map[string]interface{}{
		"reasoning_content": "would-be rebound text",
	}))

	for _, b := range blocks {
		if b.(map[string]interface{})["type"] == "thinking" {
			t.Fatalf("empty-signature entry must never ride as a thinking block, got %v", blocks)
		}
	}
	if !strings.Contains(logBuf.String(), "empty signature") {
		t.Fatalf("empty-signature drop must Warn, log = %q", logBuf.String())
	}
}

// TestThinkingRoundtrip_ReadRoleGated pins the review r2 role gate: a
// NON-assistant message carrying thinking_blocks ships exactly the
// pre-roundtrip body — thinking blocks on a system/user message are an
// Anthropic-rejected shape.
func TestThinkingRoundtrip_ReadRoleGated(t *testing.T) {
	a := NewAnthropicAdapter()
	// The USER role proves the gate: a head system message is hoisted into
	// the top-level system prompt before buildContentBlocks ever runs, so
	// the field is unreachable there by construction.
	body := map[string]interface{}{
		"model": "claude-sonnet-5",
		"messages": []interface{}{
			map[string]interface{}{
				"role":    "user",
				"content": "plain",
				"thinking_blocks": []interface{}{
					map[string]interface{}{"type": "thinking", "thinking": "t", "signature": "s"},
				},
			},
		},
	}
	blocks := mustForward(t, a, body)
	for _, b := range blocks {
		if b.(map[string]interface{})["type"] == "thinking" {
			t.Fatalf("non-assistant message must never carry thinking blocks, got %v", blocks)
		}
	}
	if len(blocks) != 1 || blocks[0].(map[string]interface{})["text"] != "plain" {
		t.Fatalf("non-assistant message body must be unchanged, got %v", blocks)
	}
}

// TestThinkingRoundtrip_ReadSignedShipsVerbatim pins the review r2 trim
// boundary: the SIGNED block ships the ORIGINAL text — the signature was
// computed over it, and replaying a trimmed text under that signature is an
// upstream signature-integrity 400. The [reasoning] fallback carries the
// trimmed rendering.
func TestThinkingRoundtrip_ReadSignedShipsVerbatim(t *testing.T) {
	a := NewAnthropicAdapter()
	tbs := []interface{}{
		map[string]interface{}{"type": "thinking", "thinking": "  padded reasoning  ", "signature": "sig-pad"},
	}
	blocks := mustForward(t, a, roundtripOpenAIBody(tbs, nil))

	if len(blocks) != 2 {
		t.Fatalf("expected signed block + text, got %v", blocks)
	}
	tb := blocks[0].(map[string]interface{})
	if tb["type"] != "thinking" || tb["thinking"] != "  padded reasoning  " {
		t.Fatalf("signed block must ship the ORIGINAL text verbatim, got %v", tb)
	}
	if tb["signature"] != "sig-pad" {
		t.Fatalf("signed block signature = %v, want sig-pad", tb["signature"])
	}
}
