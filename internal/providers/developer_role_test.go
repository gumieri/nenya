package providers

import (
	"strings"
	"testing"
)

// Gateway Hardening II (work item 7db825aa, round 1): the developer-role
// reclassification must reach the PROVIDER sanitizers too, not just the
// adapter + pipeline layers.

// TestGeminiDemotesMidSessionDeveloper pins the gemini mid-session demote:
// a developer message after a user turn follows the NENYA-44 demote policy
// (a [system]-marked user turn) — never forwarded verbatim as role
// "developer" to the Gemini wire.
func TestGeminiDemotesMidSessionDeveloper(t *testing.T) {
	payload := map[string]interface{}{
		"model": "gemini-2.0-flash",
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "persona"},
			map[string]interface{}{"role": "user", "content": "start"},
			map[string]interface{}{"role": "developer", "content": "mid-session guidance"},
			map[string]interface{}{"role": "assistant", "content": "ok"},
		},
	}
	geminiSanitize(discardDeps(), payload)
	msgs, _ := payload["messages"].([]interface{})
	for _, m := range msgs {
		msg, _ := m.(map[string]interface{})
		if role, _ := msg["role"].(string); role == "developer" {
			t.Fatalf("role \"developer\" reached the Gemini wire: %v", msgs)
		}
	}
	if !containsAnyContent(msgs, "mid-session guidance") {
		t.Fatalf("mid-session developer guidance lost: %v", msgs)
	}
}

func containsAnyContent(v interface{}, sub string) bool {
	switch t := v.(type) {
	case string:
		return strings.Contains(t, sub)
	case []interface{}:
		for _, e := range t {
			if containsAnyContent(e, sub) {
				return true
			}
		}
	case map[string]interface{}:
		for _, e := range t {
			if containsAnyContent(e, sub) {
				return true
			}
		}
	}
	return false
}

// TestZaiKeepsEmptyDeveloperMessages pins the production/adapter sync: the
// production zaiShouldSkipMessage keeps an empty developer message (a
// persona carrier) exactly like the adapter twin — a desync would keep or
// drop it depending on adapter registration.
func TestZaiKeepsEmptyDeveloperMessages(t *testing.T) {
	if zaiShouldSkipMessage("developer", "", nil) {
		t.Fatalf("the production zai sanitize drops empty developer messages while the adapter twin keeps them (sync violation)")
	}
	if !zaiShouldSkipMessage("user", "", nil) {
		t.Fatalf("empty user messages should still drop")
	}
}
