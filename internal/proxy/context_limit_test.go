package proxy

import "testing"

// TestSplitLeadingSystemMessagesIncludesDeveloper covers the 7db825aa
// classification: a leading DEVELOPER message joins the protected head (its
// guidance is not fed to the summarization engine).
func TestSplitLeadingSystemMessagesIncludesDeveloper(t *testing.T) {
	msgs := []interface{}{
		map[string]interface{}{"role": "developer", "content": "developer guidelines"},
		map[string]interface{}{"role": "system", "content": "system persona"},
		map[string]interface{}{"role": "user", "content": "the turn"},
	}
	leading, rest := splitLeadingSystemMessages(msgs)
	if len(leading) != 2 {
		t.Fatalf("leading = %d messages, want the developer + system pair protected", len(leading))
	}
	if len(rest) != 1 {
		t.Fatalf("rest = %d messages, want only the user turn", len(rest))
	}
	if first, _ := leading[0].(map[string]interface{}); first["role"] != "developer" {
		t.Fatalf("leading[0] = %v, want the developer message", leading[0])
	}
}
