package routing

import (
	"encoding/json"
	"strings"
	"testing"
)

const vendorBoundPayloadFixture = `{
  "model": "gpt-5-codex",
  "messages": [
    {"role": "user", "content": "run the thing"},
    {"role": "assistant", "content": [
      {"type": "reasoning", "encrypted_content": "blob-minted-by-account-A"},
      {"type": "reasoning", "summary": [{"type": "summary_text", "text": "portable summary"}]},
      {"type": "text", "text": "here is the answer"}
    ]},
    {"role": "assistant", "reasoning_content": "portable plain reasoning", "content": "ok"},
    {"role": "assistant", "tool_calls": [
      {"id": "c1", "type": "function", "function": {"name": "f", "arguments": "{}"},
       "extra_content": {"google": {"thought_signature": "sig-minted-by-account-A"}}},
      {"id": "c2", "type": "function", "function": {"name": "g", "arguments": "{}"},
       "thought_signature": "flat-sig"},
      {"id": "c3", "type": "function", "function": {"name": "h", "arguments": "{}"},
       "extra_content": {"google": {"thought_signature": "skip_thought_signature_validator"}}},
      {"id": "c4", "type": "function", "function": {"name": "k", "arguments": "{}"},
       "thought_signature": "skip_thought_signature_validator"}
    ]}
  ]
}`

// TestCarveVendorBoundContinuation pins NENYA-482: on cross-account/provider
// re-dispatch the payload's vendor-bound continuation state is carved —
// reasoning parts carrying another account's encrypted_content and real
// Gemini thought signatures cannot be used (or even decrypted) by a sibling
// target. Portable reasoning (summary text, reasoning_content strings) and
// the vendor-neutral thought-signature placeholder survive.
func TestCarveVendorBoundContinuation(t *testing.T) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(vendorBoundPayloadFixture), &payload); err != nil {
		t.Fatal(err)
	}
	if !CarveVendorBoundContinuation(payload) {
		t.Fatal("a payload with vendor-bound state must report carved=true")
	}
	body, _ := json.Marshal(payload)
	joined := string(body)

	for _, leaked := range []string{"blob-minted-by-account-A", "sig-minted-by-account-A", "flat-sig"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("vendor-bound %q survived the carve: %s", leaked, joined)
		}
	}
	for _, kept := range []string{"portable summary", "portable plain reasoning", "here is the answer",
		"skip_thought_signature_validator", `"name":"f"`, `"name":"h"`} {
		if !strings.Contains(joined, kept) {
			t.Fatalf("portable state or surviving call must stay (%q missing): %s", kept, joined)
		}
	}
}

// TestCarveVendorBoundContinuationClean pins the no-op: a payload without
// vendor-bound state is untouched and reports carved=false (the caller logs
// and skips).
func TestCarveVendorBoundContinuationClean(t *testing.T) {
	payload := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "answer"},
			}},
		},
	}
	if CarveVendorBoundContinuation(payload) {
		t.Fatal("a clean payload must report carved=false")
	}
	body, _ := json.Marshal(payload)
	if !strings.Contains(string(body), "answer") {
		t.Fatalf("clean payload must be untouched: %s", body)
	}
}
