package adapter

import "testing"

// Gateway Hardening II (work item 7db825aa): the Responses route already
// folds developer-role messages into the system class
// (responses_request.go:249) — the chat route must do the same. Pre-fix a
// developer message passed through with role "developer", which the
// Anthropic wire rejects (400 territory), and never hoisted into the
// system prompt like its system twin.

// TestDeveloperRoleHeadMessageHoistsAsSystem pins the head-run: a leading
// developer message hoists into the top-level system prompt exactly like a
// system message, and no "developer" role reaches the Anthropic wire.
func TestDeveloperRoleHeadMessageHoistsAsSystem(t *testing.T) {
	a := &AnthropicAdapter{}
	openai := map[string]interface{}{
		"model": "claude-3-5-sonnet",
		"messages": []interface{}{
			map[string]interface{}{"role": "developer", "content": "coding guidelines"},
			map[string]interface{}{"role": "user", "content": "do the thing"},
		},
	}
	out := a.ConvertOpenAIToAnthropicBody(openai, "claude-3-5-sonnet", false, CacheOpts{})
	sys, _ := out["system"].(string)
	if sys == "" || !contains(sys, "coding guidelines") {
		t.Fatalf("developer head message did not hoist into the system prompt; system = %q", sys)
	}
	msgs, _ := out["messages"].([]interface{})
	for _, m := range msgs {
		msg, _ := m.(map[string]interface{})
		if role, _ := msg["role"].(string); role == "developer" {
			t.Fatalf("role \"developer\" reached the Anthropic wire: %v", msgs)
		}
	}
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1 (the user turn; the developer turn hoisted)", len(msgs))
	}
}

// TestDeveloperRoleMidConversationFollowsSystemPolicy pins the
// mid-conversation shape: a developer message after a user turn follows the
// SAME policy as a mid-conversation system message (hoisted on capable
// models with the same placement rules — never passed as "developer").
func TestDeveloperRoleMidConversationFollowsSystemPolicy(t *testing.T) {
	a := &AnthropicAdapter{}
	openai := map[string]interface{}{
		"model": "claude-3-5-sonnet",
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "start"},
			map[string]interface{}{"role": "developer", "content": "mid-convo guidance"},
			map[string]interface{}{"role": "user", "content": "continue"},
		},
	}
	out := a.ConvertOpenAIToAnthropicBody(openai, "claude-3-5-sonnet", false, CacheOpts{})
	msgs, _ := out["messages"].([]interface{})
	for _, m := range msgs {
		msg, _ := m.(map[string]interface{})
		if role, _ := msg["role"].(string); role == "developer" {
			t.Fatalf("role \"developer\" reached the Anthropic wire: %v", msgs)
		}
	}
	// The guidance must survive SOMEWHERE in the payload (hoisted into
	// system, or as a system-role message under the legacy policy) — never
	// silently dropped.
	found := containsAny(out, "mid-convo guidance")
	if !found {
		t.Fatalf("mid-convo developer guidance lost: %v", out)
	}
}

func contains(s, sub string) bool { return len(sub) > 0 && len(s) >= len(sub) && indexOf(s, sub) >= 0 }
func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
func containsAny(v interface{}, sub string) bool {
	switch t := v.(type) {
	case string:
		return contains(t, sub)
	case []interface{}:
		for _, e := range t {
			if containsAny(e, sub) {
				return true
			}
		}
	case map[string]interface{}:
		for _, e := range t {
			if containsAny(e, sub) {
				return true
			}
		}
	}
	return false
}
