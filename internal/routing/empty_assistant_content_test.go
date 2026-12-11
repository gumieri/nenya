package routing

import (
	"testing"
)

// TestSanitizePayloadDropsEmptyAssistantContent pins the empty-assistant
// normalization on tool-call turns (43d05726, peer-mined from CLIProxyAPI
// v8.1) at the production call site: strict executors reject
// content:""/null beside tool_calls, and the OpenAI wire spec makes
// content optional there — omission is universally legal. The pin walks
// the FULL sanitize pipeline's output (ordering repair included), so
// deleting the call inside SanitizePayload fails exactly this test.
//
// A bare empty assistant message (no tool_calls) must KEEP its content:
// removing the message's only field would produce an invalid message on
// every dialect (ordering repair itself inserts content:"" bridge
// assistants — they must survive verbatim).
func TestSanitizePayloadDropsEmptyAssistantContent(t *testing.T) {
	deps := defaultSanitizeDeps()
	call := func(name string) map[string]interface{} {
		return map[string]interface{}{
			"id":   "call_" + name,
			"type": "function",
			"function": map[string]interface{}{
				"name":      "get_weather",
				"arguments": "{}",
			},
		}
	}
	payload := map[string]interface{}{
		"model": "gpt-4o",
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "weather in two cities?"},
			// Tool-call turn with empty-string content: the shape strict
			// targets reject — must lose the content key.
			map[string]interface{}{"role": "assistant", "content": "", "tool_calls": []interface{}{call("a")}},
			map[string]interface{}{"role": "tool", "tool_call_id": "call_a", "content": "sunny"},
			// Tool-call turn with null content: same treatment.
			map[string]interface{}{"role": "assistant", "content": nil, "tool_calls": []interface{}{call("b")}},
			map[string]interface{}{"role": "tool", "tool_call_id": "call_b", "content": "rainy"},
			// The empty-ARRAY spelling beside tool_calls (round 1 [L]):
			// legal OpenAI shape, same strict-target rejection — same drop.
			map[string]interface{}{"role": "assistant", "content": []interface{}{}, "tool_calls": []interface{}{call("c")}},
			map[string]interface{}{"role": "tool", "tool_call_id": "call_c", "content": "windy"},
			// A real answer: content must survive untouched.
			map[string]interface{}{"role": "assistant", "content": "Sunny and rainy."},
			map[string]interface{}{"role": "user", "content": "thanks"},
			// Bare empty assistant (no tool_calls — the shape ordering
			// repair itself inserts as a bridge): content must SURVIVE.
			map[string]interface{}{"role": "assistant", "content": ""},
		},
	}
	SanitizePayload(deps, payload, "gpt-4o", "openai")

	messages, ok := payload["messages"].([]interface{})
	if !ok {
		t.Fatal("messages lost by sanitize")
	}
	for i, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if role != "assistant" {
			continue
		}
		calls, hasCalls := msg["tool_calls"].([]interface{})
		if hasCalls && len(calls) > 0 {
			if _, has := msg["content"]; has {
				t.Errorf("message %d: an assistant tool-call turn kept an empty/nil content key (strict targets reject it): %v", i, msg["content"])
			}
			continue
		}
		if _, has := msg["content"]; !has {
			t.Errorf("message %d: a bare empty assistant message lost its content key (it is the message's only field — it must survive)", i)
		}
	}
	// The real answer must be verbatim (no collateral rewrites).
	last := messages[7].(map[string]interface{})
	if c, _ := last["content"].(string); c != "Sunny and rainy." {
		t.Errorf("the answered assistant turn was rewritten: %q", c)
	}
}

// TestNormalizeEmptyAssistantContentOnToolTurns pins the leaf decision
// table: empty-string and nil content drop ONLY on assistant messages
// carrying non-empty tool_calls; real content, bare empty assistants
// (both spellings — content is their only field), absent content, and
// non-assistant roles are untouched.
func TestNormalizeEmptyAssistantContentOnToolTurns(t *testing.T) {
	deps := defaultSanitizeDeps()
	call := func(id string) map[string]interface{} {
		return map[string]interface{}{
			"id":   "call_" + id,
			"type": "function",
			"function": map[string]interface{}{
				"name":      "get_weather",
				"arguments": "{}",
			},
		}
	}
	msg := func(content interface{}, hasContent bool, calls bool) map[string]interface{} {
		m := map[string]interface{}{"role": "assistant"}
		if hasContent {
			m["content"] = content
		}
		if calls {
			m["tool_calls"] = []interface{}{call("leaf")}
		}
		return m
	}
	payload := map[string]interface{}{"messages": []interface{}{
		msg("", true, true),                                   // 0: "" + tool_calls → dropped
		msg(nil, true, true),                                  // 1: nil + tool_calls → dropped
		msg("thinking aloud", true, true),                     // 2: real content → kept
		msg("", true, false),                                  // 3: bare "" → kept
		msg(nil, true, false),                                 // 4: bare nil → kept
		msg(nil, false, true),                                 // 5: absent content → untouched (no count, no panic)
		map[string]interface{}{"role": "user", "content": ""}, // 6: non-assistant → untouched
		msg([]interface{}{}, true, true),                      // 7: [] + tool_calls → dropped (round 1 [L])
		msg([]interface{}{}, true, false),                     // 8: bare [] → kept
	}}
	normalizeEmptyAssistantContent(deps, payload, "gpt-4o")

	msgs := payload["messages"].([]interface{})
	checks := []struct {
		i       int
		present bool
		want    interface{} // nil want = expect the nil value verbatim
	}{
		{0, false, nil},
		{1, false, nil},
		{2, true, "thinking aloud"},
		{3, true, ""},
		{4, true, nil},
		{5, false, nil},
		{6, true, ""},
	}
	for _, c := range checks {
		m := msgs[c.i].(map[string]interface{})
		content, has := m["content"]
		if has != c.present {
			t.Errorf("message %d: content key present = %v, want %v", c.i, has, c.present)
			continue
		}
		if has {
			if c.want == nil {
				if content != nil {
					t.Errorf("message %d: content = %v, want nil", c.i, content)
				}
				continue
			}
			if s, ok := content.(string); !ok || s != c.want.(string) {
				t.Errorf("message %d: content = %v, want %q", c.i, content, c.want)
			}
		}
	}
	if _, has := msgs[5].(map[string]interface{})["tool_calls"]; !has {
		t.Error("message 5: absent-content tool-call turn lost its tool_calls")
	}
	// The empty-array spellings (round 1 [L]): dropped beside tool_calls,
	// kept on the bare assistant (the array is its only field).
	if c, has := msgs[7].(map[string]interface{})["content"]; has {
		t.Errorf("message 7: empty-array content beside tool_calls was not dropped: %v", c)
	}
	if _, has := msgs[8].(map[string]interface{})["content"]; !has {
		t.Error("message 8: a bare empty-array assistant lost its content (it is the message's only field)")
	}
}
