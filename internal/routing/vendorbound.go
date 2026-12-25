package routing

import (
	"strings"

	"github.com/nenya/internal/util"
)

// Vendor-bound continuation state (NENYA-482): opaque blobs an upstream
// mints for its own continuation — Responses reasoning items carrying
// encrypted_content, Gemini thought signatures. A sibling target (another
// account or provider) cannot decrypt or validate them: replaying the state
// verbatim is a guaranteed rejection (invalid_encrypted_content 400), so on
// cross-account/provider re-dispatch the state is carved. Portable
// reasoning — summary text, reasoning_content strings — and the
// vendor-neutral thought-signature placeholder survive.

// encryptedContentThresholdLen exists to keep the walker readable: any
// non-empty encrypted_content is vendor-bound.
const encryptedContentThresholdLen = 0

// CarveVendorBoundContinuation strips vendor-bound continuation state from
// a chat payload's history in place: content parts of type "reasoning"
// carrying a non-empty encrypted_content are removed whole (mirroring the
// LiteLLM strip-items precedent — a part carrying both an encrypted blob
// and summary text loses the summary with it), and real Gemini thought
// signatures (flat spellings or the canonical extra_content form) are
// dropped while the skip placeholder is kept in both spellings. Portable
// reasoning — separate summary-only parts and reasoning_content strings —
// survives. Returns whether anything was carved.
func CarveVendorBoundContinuation(payload map[string]any) bool {
	msgs, ok := payload["messages"].([]any)
	if !ok {
		return false
	}
	carved := false
	for _, raw := range msgs {
		msg, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if carveMessageVendorBound(msg) {
			carved = true
		}
	}
	return carved
}

// carveMessageVendorBound carves one message's vendor-bound carriers and
// reports whether anything changed.
func carveMessageVendorBound(msg map[string]any) bool {
	carved := carveEncryptedReasoningParts(msg)
	for _, tcRaw := range messageToolCallsOf(msg) {
		if tc, ok := tcRaw.(map[string]any); ok && carveThoughtSignature(tc) {
			carved = true
		}
	}
	return carved
}

// carveEncryptedReasoningParts removes content parts of type "reasoning"
// that carry a non-empty encrypted_content (the minting account's opaque
// continuation blob); summary-only and text parts stay. The parts array is
// rebuilt in place; an array left empty keeps an empty array (the message
// itself stays valid on the wire shapes that accept it).
func carveEncryptedReasoningParts(msg map[string]any) bool {
	parts, ok := msg["content"].([]any)
	if !ok {
		return false
	}
	kept := make([]any, 0, len(parts))
	carved := false
	for _, partRaw := range parts {
		part, ok := partRaw.(map[string]any)
		if !ok {
			kept = append(kept, partRaw)
			continue
		}
		if typ, _ := part["type"].(string); typ == "reasoning" && hasVendorEncryptedContent(part) {
			carved = true
			continue
		}
		kept = append(kept, partRaw)
	}
	if !carved {
		return false
	}
	msg["content"] = kept
	return true
}

// hasVendorEncryptedContent reports whether a part carries a non-empty
// encrypted_content.
func hasVendorEncryptedContent(part map[string]any) bool {
	enc, _ := part["encrypted_content"].(string)
	return len(enc) > encryptedContentThresholdLen
}

// messageToolCallsOf returns an assistant message's tool_calls array, or nil.
func messageToolCallsOf(msg map[string]any) []any {
	calls, _ := msg["tool_calls"].([]any)
	return calls
}

// carveThoughtSignature removes a REAL thought signature from a tool_call
// (flat spellings or the canonical extra_content.google form) — it is
// vendor/account-bound and unusable by a sibling target. The vendor-neutral
// skip placeholder survives so the upstream keeps skipping validation.
func carveThoughtSignature(tc map[string]any) bool {
	carved := false
	for _, key := range []string{"thought_signature", "thoughtSignature"} {
		// Same placeholder equality as the canonical branch: a flattened
		// history may carry the vendor-neutral skip marker in flat form —
		// carving it would make the sibling target validate instead of
		// skip (NENYA-482 review round 1).
		if sig, ok := tc[key].(string); ok && strings.TrimSpace(sig) != "" && sig != util.ThoughtSignaturePlaceholder {
			delete(tc, key)
			carved = true
		}
	}
	extra, ok := tc["extra_content"].(map[string]any)
	if !ok {
		return carved
	}
	google, ok := extra["google"].(map[string]any)
	if !ok {
		return carved
	}
	if sig, ok := google["thought_signature"].(string); ok && sig != util.ThoughtSignaturePlaceholder && strings.TrimSpace(sig) != "" {
		delete(google, "thought_signature")
		carved = true
	}
	if len(google) == 0 {
		delete(extra, "google")
	}
	if len(extra) == 0 {
		delete(tc, "extra_content")
	}
	return carved
}
