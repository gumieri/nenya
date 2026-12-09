package pipeline

import (
	"strings"
	"testing"

	"github.com/nenya/config"
)

// Gateway Hardening II (work item 7db825aa): developer-role messages are
// SYSTEM-class for the trim partition too — the budget trim drops the
// oldest non-system messages, and a developer message (coding guidelines)
// must be protected exactly like a system message, not trimmed first.

func TestTrimProtectsDeveloperRoleMessages(t *testing.T) {
	mk := func(role, text string) map[string]interface{} {
		return map[string]interface{}{"role": role, "content": text}
	}
	payload := map[string]interface{}{
		"model": "test-model",
		"messages": []interface{}{
			mk("developer", "protected developer guidelines"),
			mk("user", "oldest user turn that should trim first"),
			mk("user", "recent user turn that survives"),
		},
	}
	countTokens := func(s string) int { return len(strings.Fields(s)) + 2 }
	cfg := config.ContextConfig{HardLimitTokens: 18}
	trimmed, _ := TrimPayload(nil, payload, 18, countTokens, cfg)
	if !trimmed {
		t.Fatalf("expected the payload to trim")
	}
	msgs, _ := payload["messages"].([]interface{})
	var last map[string]interface{}
	for _, m := range msgs {
		last, _ = m.(map[string]interface{})
	}
	if last == nil || last["role"] != "user" || !strings.Contains(last["content"].(string), "recent") {
		t.Fatalf("trim dropped the wrong end: %v", msgs)
	}
	for _, m := range msgs {
		msg, _ := m.(map[string]interface{})
		if msg["role"] == "developer" {
			// Content must be INTACT: pre-fix the developer message joined
			// the non-system units and was budget-truncated to a fragment.
			if content, _ := msg["content"].(string); !strings.Contains(content, "protected developer guidelines") {
				t.Fatalf("the developer message survived but was truncated (not system-class): %q", content)
			}
			return
		}
	}
	t.Fatalf("the developer message was trimmed (system-class messages are protected): %v", msgs)
}
