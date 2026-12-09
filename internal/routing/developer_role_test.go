package routing

import (
	"testing"

	"github.com/nenya/config"
)

// Gateway Hardening II (work item 7db825aa): the agent system prompt is
// skipped when the first message is already SYSTEM-class — the Responses
// route counts "developer" there (responses_request.go:249), and the chat
// route must agree, or a developer-first request gets a second system
// prompt injected above it.

func TestShouldInjectSystemTreatsDeveloperAsSystemClass(t *testing.T) {
	agent := config.AgentConfig{SystemPrompt: "agent persona"}
	if !shouldInjectSystem(map[string]interface{}{"role": "user", "content": "hi"}, agent) {
		t.Fatalf("user-first request must inject the agent system prompt")
	}
	if shouldInjectSystem(map[string]interface{}{"role": "system", "content": "existing"}, agent) {
		t.Fatalf("system-first request must skip injection")
	}
	if shouldInjectSystem(map[string]interface{}{"role": "developer", "content": "existing guidelines"}, agent) {
		t.Fatalf("developer-first request must skip injection (system-class), like the Responses route")
	}
}
