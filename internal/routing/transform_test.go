package routing

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/infra"
)

func testProviders() map[string]*config.Provider {
	cfg := &config.Config{}
	if err := config.ApplyDefaults(cfg); err != nil {
		panic(err)
	}
	return config.ResolveProviders(cfg, &config.SecretsConfig{
		ProviderKeys: map[string]string{
			"gemini":   "test-gemini-key",
			"deepseek": "test-ds-key",
			"zai":      "test-zai-key",
			"groq":     "test-groq-key",
		},
	})
}

func testDeps(providers map[string]*config.Provider) TransformDeps {
	return TransformDeps{
		Logger:          testLogger(),
		Providers:       providers,
		Config:          &config.Config{Agents: map[string]config.AgentConfig{}},
		ThoughtSigCache: nil,
		ExtractContentText: func(msg map[string]interface{}) string {
			if c, ok := msg["content"].(string); ok {
				return c
			}
			return ""
		},
		Catalog: nil,
	}
}

func TestTransformRequest_GeminiModelMapping(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	tests := []struct {
		name     string
		model    string
		expected string
	}{
		{"gemini-3-flash to preview", "gemini-3-flash", "gemini-3-flash-preview"},
		{"gemini-3.5-flash identity", "gemini-3.5-flash", "gemini-3.5-flash"},
		{"gemini-3.1-flash to preview", "gemini-3.1-flash", "gemini-3.1-flash-preview"},
		{"gemini-3.1-flash-lite to preview", "gemini-3.1-flash-lite", "gemini-3.1-flash-lite-preview"},
		{"gemini-flash to 2.5", "gemini-flash", "gemini-2.5-flash"},
		{"gemini-flash-lite to 2.5-lite", "gemini-flash-lite", "gemini-2.5-flash-lite"},
		{"gemini-pro to 2.5-pro", "gemini-pro", "gemini-2.5-pro"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload := map[string]interface{}{
				"model":    tt.model,
				"messages": []interface{}{},
			}
			body, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if returnedModel != tt.expected {
				t.Errorf("expected model %q, got %q", tt.expected, returnedModel)
			}
			var parsed map[string]interface{}
			if err := json.Unmarshal(body, &parsed); err != nil {
				t.Fatalf("failed to unmarshal body: %v", err)
			}
			if parsed["model"] != tt.expected {
				t.Errorf("expected body model %q, got %q", tt.expected, parsed["model"])
			}
			if payload["model"] != tt.model {
				t.Errorf("original payload mutated: got %v, want %v", payload["model"], tt.model)
			}
		})
	}
}

func TestTransformRequest_GeminiUnknownModel(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    "gemini-totally-unknown",
		"messages": []interface{}{},
	}
	body, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if returnedModel != "gemini-totally-unknown" {
		t.Errorf("expected model %q, got %q", "gemini-totally-unknown", returnedModel)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	if parsed["model"] != "gemini-totally-unknown" {
		t.Errorf("expected body model %q, got %q", "gemini-totally-unknown", parsed["model"])
	}
}

func TestTransformRequest_NonGeminiNoMapping(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    "deepseek-v4-flash",
		"messages": []interface{}{},
	}
	_, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if returnedModel != "deepseek-v4-flash" {
		t.Errorf("expected model %q, got %q", "deepseek-v4-flash", returnedModel)
	}
	if payload["model"] != "deepseek-v4-flash" {
		t.Errorf("original payload mutated")
	}
}

func TestTransformRequest_AgentSystemPrompt(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)
	deps.Config.Agents = map[string]config.AgentConfig{
		"my-agent": {
			SystemPrompt: "You are a helpful agent.",
		},
	}

	payload := map[string]interface{}{
		"model": "my-agent",
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}
	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "deepseek-v4-flash", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	msgs, ok := parsed["messages"].([]interface{})
	if !ok {
		t.Fatal("messages not an array")
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}
	first, ok := msgs[0].(map[string]interface{})
	if !ok {
		t.Fatal("first message not a map")
	}
	if first["role"] != "system" || first["content"] != "You are a helpful agent." {
		t.Errorf("expected system prompt injection, got role=%q content=%q", first["role"], first["content"])
	}
}

func TestTransformRequest_AgentSystemPromptSkippedWhenSystemFirst(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)
	deps.Config.Agents = map[string]config.AgentConfig{
		"my-agent": {
			SystemPrompt: "You are a helpful agent.",
		},
	}

	payload := map[string]interface{}{
		"model": "my-agent",
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "Existing system"},
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}
	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "deepseek-v4-flash", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	msgs, ok := parsed["messages"].([]interface{})
	if !ok {
		t.Fatal("messages not an array")
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages (no injection), got %d", len(msgs))
	}
	first, ok := msgs[0].(map[string]interface{})
	if !ok {
		t.Fatal("first message not a map")
	}
	if first["content"] != "Existing system" {
		t.Errorf("expected original system message, got %q", first["content"])
	}
}

func TestTransformRequest_ForceSystemPromptOverridesExistingSystem(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)
	deps.Config.Agents = map[string]config.AgentConfig{
		"my-agent": {
			SystemPrompt:      "You are a helpful agent.",
			ForceSystemPrompt: true,
		},
	}

	payload := map[string]interface{}{
		"model": "my-agent",
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "Existing system"},
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}
	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "deepseek-v4-flash", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	msgs, ok := parsed["messages"].([]interface{})
	if !ok {
		t.Fatal("messages not an array")
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages (force injected + 2 original), got %d", len(msgs))
	}
	first, ok := msgs[0].(map[string]interface{})
	if !ok {
		t.Fatal("first message not a map")
	}
	if first["role"] != "system" || first["content"] != "You are a helpful agent." {
		t.Errorf("expected forced system prompt, got role=%q content=%q", first["role"], first["content"])
	}
	second, ok := msgs[1].(map[string]interface{})
	if !ok {
		t.Fatal("second message not a map")
	}
	if second["role"] != "system" || second["content"] != "Existing system" {
		t.Errorf("expected original system message preserved, got role=%q content=%q", second["role"], second["content"])
	}
}

func TestTransformRequest_NoModelField(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"messages": []interface{}{},
	}
	body, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body != nil {
		t.Errorf("expected nil body, got %s", string(body))
	}
	if returnedModel != "" {
		t.Errorf("expected empty model, got %q", returnedModel)
	}
}

func TestTransformRequest_NonStringModel(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    12345,
		"messages": []interface{}{},
	}
	body, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if body != nil {
		t.Errorf("expected nil body, got %s", string(body))
	}
	if returnedModel != "" {
		t.Errorf("expected empty model, got %q", returnedModel)
	}
}

func TestTransformRequest_ModelOverride(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    "some-agent",
		"messages": []interface{}{},
	}
	_, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "deepseek-v4-flash", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if returnedModel != "deepseek-v4-flash" {
		t.Errorf("expected model %q, got %q", "deepseek-v4-flash", returnedModel)
	}
	if payload["model"] != "some-agent" {
		t.Errorf("original payload mutated: got %v", payload["model"])
	}
}

func TestTransformRequest_OriginalPayloadNotMutated(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	origModel := "gemini-3-flash"
	payload := map[string]interface{}{
		"model":    origModel,
		"messages": []interface{}{},
	}
	_, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if payload["model"] != origModel {
		t.Errorf("original payload model mutated: got %v, want %v", payload["model"], origModel)
	}
}

func TestTransformRequest_MaxTokensCapping(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	t.Run("sets max_tokens from registry when absent", func(t *testing.T) {
		payload := map[string]interface{}{
			"model":    "gemini-2.5-flash",
			"messages": []interface{}{},
		}
		body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("failed to unmarshal body: %v", err)
		}
		mt, ok := parsed["max_tokens"]
		if !ok {
			t.Fatal("expected max_tokens to be set")
		}
		if mt.(float64) != 65536 {
			t.Errorf("expected max_tokens=65536, got %v", mt)
		}
	})

	t.Run("caps existing max_tokens when higher than registry", func(t *testing.T) {
		payload := map[string]interface{}{
			"model":      "gemini-2.5-flash",
			"messages":   []interface{}{},
			"max_tokens": float64(128000),
		}
		body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("failed to unmarshal body: %v", err)
		}
		if parsed["max_tokens"].(float64) != 65536 {
			t.Errorf("expected max_tokens capped to 65536, got %v", parsed["max_tokens"])
		}
	})

	t.Run("respects lower max_tokens when already below registry", func(t *testing.T) {
		payload := map[string]interface{}{
			"model":      "gemini-2.5-flash",
			"messages":   []interface{}{},
			"max_tokens": float64(4000),
		}
		body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("failed to unmarshal body: %v", err)
		}
		if parsed["max_tokens"].(float64) != 4000 {
			t.Errorf("expected max_tokens=4000, got %v", parsed["max_tokens"])
		}
	})

	t.Run("maxOutput param caps registry value", func(t *testing.T) {
		payload := map[string]interface{}{
			"model":    "gemini-2.5-flash",
			"messages": []interface{}{},
		}
		body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 4096, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatalf("failed to unmarshal body: %v", err)
		}
		if parsed["max_tokens"].(float64) != 4096 {
			t.Errorf("expected max_tokens=4096, got %v", parsed["max_tokens"])
		}
	})
}

func TestCopyHeaders_Normal(t *testing.T) {
	src := http.Header{
		"Content-Type":  []string{"application/json"},
		"Authorization": []string{"Bearer token123"},
		"Accept":        []string{"application/json"},
	}
	dst := http.Header{}

	CopyHeaders(src, dst)

	if dst.Get("Content-Type") != "application/json" {
		t.Errorf("expected Content-Type copied, got %q", dst.Get("Content-Type"))
	}
	if dst.Get("Authorization") != "Bearer token123" {
		t.Errorf("expected Authorization copied, got %q", dst.Get("Authorization"))
	}
	if dst.Get("Accept") != "application/json" {
		t.Errorf("expected Accept copied, got %q", dst.Get("Accept"))
	}
}

func TestCopyHeaders_HopByHopStripped(t *testing.T) {
	src := http.Header{
		"Connection":         []string{"keep-alive"},
		"Content-Length":     []string{"1234"},
		"Transfer-Encoding":  []string{"chunked"},
		"Content-Type":       []string{"application/json"},
		"Keep-Alive":         []string{"timeout=5"},
		"Te":                 []string{"trailers"},
		"Upgrade":            []string{"h2c"},
		"Proxy-Authorize":    []string{"Basic abc"},
		"Proxy-Authenticate": []string{"Basic realm=test"},
		"Trailers":           []string{"chunked"},
	}
	dst := http.Header{}

	CopyHeaders(src, dst)

	if dst.Get("Connection") != "" {
		t.Error("Connection should be stripped")
	}
	if dst.Get("Content-Length") != "" {
		t.Error("Content-Length should be stripped")
	}
	if dst.Get("Transfer-Encoding") != "" {
		t.Error("Transfer-Encoding should be stripped")
	}
	if dst.Get("Content-Type") != "application/json" {
		t.Error("Content-Type should be preserved")
	}
}

func TestCopyHeaders_EmptySource(t *testing.T) {
	src := http.Header{}
	dst := http.Header{"X-Existing": []string{"value"}}

	CopyHeaders(src, dst)

	if len(dst) != 1 {
		t.Errorf("expected dst unchanged with 1 header, got %d", len(dst))
	}
}

func TestSliceContains_Found(t *testing.T) {
	if !SliceContains([]int{1, 2, 3}, 2) {
		t.Error("expected true")
	}
}

func TestSliceContains_NotFound(t *testing.T) {
	if SliceContains([]int{1, 2, 3}, 5) {
		t.Error("expected false")
	}
}

func TestSliceContains_Empty(t *testing.T) {
	if SliceContains([]int{}, 1) {
		t.Error("expected false for empty slice")
	}
}

func TestTransformDeps_WithCache(t *testing.T) {
	cache := infra.NewThoughtSignatureCache(100, 10*time.Minute)
	cache.Store("tc-1", "cached-sig-value")

	providers := testProviders()
	deps := testDeps(providers)
	deps.ThoughtSigCache = cache

	payload := map[string]interface{}{
		"model": "gemini-3-flash",
		"messages": []interface{}{
			map[string]interface{}{
				"role": "assistant",
				"tool_calls": []interface{}{
					map[string]interface{}{
						"id":   "tc-1",
						"type": "function",
						"function": map[string]interface{}{
							"name": "read_file",
						},
					},
				},
			},
			map[string]interface{}{
				"role":         "tool",
				"tool_call_id": "tc-1",
				"content":      "file contents here",
			},
		},
	}

	body, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if returnedModel != "gemini-3-flash-preview" {
		t.Errorf("expected mapped model, got %q", returnedModel)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	msgs := parsed["messages"].([]interface{})
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages, got %d", len(msgs))
	}

	assistant := msgs[0].(map[string]interface{})
	tcs := assistant["tool_calls"].([]interface{})
	tc := tcs[0].(map[string]interface{})
	if tc["extra_content"] != "cached-sig-value" {
		t.Errorf("expected cached thought_signature injected, got %v", tc["extra_content"])
	}
}

func TestTransformRequest_ZAIWithTools_PreservesMessages(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model": "gpt-4o",
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": "first part"},
			map[string]interface{}{"role": "user", "content": "second part"},
			map[string]interface{}{"role": "assistant", "content": "response"},
		},
		"tools":       []interface{}{map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "read_file"}}},
		"tool_choice": "auto",
	}

	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "zai", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	msgs := parsed["messages"].([]interface{})
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages (untouched), got %d", len(msgs))
	}
	if msgs[0].(map[string]interface{})["role"] == "system" {
		t.Error("system bridge should NOT be prepended when tools are present")
	}
	if msgs[0].(map[string]interface{})["content"] != "first part" {
		t.Errorf("first message should be unchanged, got content=%q", msgs[0].(map[string]interface{})["content"])
	}
	if msgs[1].(map[string]interface{})["content"] != "second part" {
		t.Errorf("second message should be unchanged, got content=%q", msgs[1].(map[string]interface{})["content"])
	}
	if _, ok := parsed["tools"]; !ok {
		t.Error("tools should be preserved in output")
	}
	if parsed["tool_choice"] != "auto" {
		t.Errorf("tool_choice should be preserved, got %v", parsed["tool_choice"])
	}
}

func TestTransformRequest_ZAIWithTools_KeepsMaxTokens(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":      "glm-5-turbo",
		"messages":   []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		"max_tokens": float64(16384),
		"tools":      []interface{}{},
	}

	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "zai", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	if parsed["max_tokens"].(float64) != 16384 {
		t.Errorf("expected max_tokens=16384, got %v", parsed["max_tokens"])
	}
}

func TestTransformRequest_ZAIWithTools_KeepsStreamOptions(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    "gpt-4o",
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		"stream_options": map[string]interface{}{
			"include_usage": true,
		},
		"tools": []interface{}{},
	}

	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "zai", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}
	if _, ok := parsed["stream_options"]; !ok {
		t.Error("stream_options should be kept for gpt-4o (inferred supports_stream_options)")
	}
}

// TestTransformRequest_InputBudgetDerivedFromContextWindow pins NENYA-25: the
// transform-side TrimPayload budget must derive from the model's context
// window (3/4 headroom, further reduced by the declared output cap so input +
// output fit the window; agent-resolved maxContext wins over catalog/registry),
// never from the output-token cap alone. A known MaxOutput with unknown
// MaxContext must NOT trim (documented UNKNOWN_MAXCONTEXT fallback);
// context.hard_limit_tokens replaces the budget (same precedence as the
// Bouncer interceptor), including when no model metadata exists.
//
// Payloads are built so trimming engages the drop-oldest path only (the newest
// message exactly fills the budget), keeping assertions exact and independent
// of the middle-out truncation heuristic.
func TestTransformRequest_InputBudgetDerivedFromContextWindow(t *testing.T) {
	providers := testProviders()

	type catalogEntry struct {
		ctx int
		out int
	}
	tests := []struct {
		name        string
		agentCtx    int
		catalog     *catalogEntry
		registryCtx int
		hardLimit   int
		oldMsg      int
		newMsg      int
		wantTotal   int // exact expected total content tokens after transform
	}{
		{"catalog context under budget: untouched", 0, &catalogEntry{200000, 16000}, 0, 0, 50000, 30000, 80003},
		{"over catalog-derived budget: oldest dropped", 0, &catalogEntry{100000, 16000}, 0, 0, 50000, 75000, 75003},
		// Discriminating case: payload sits between the catalog-derived
		// budget (150000) and the agent-override budget (1500000), so a
		// buggy catalog-preferring implementation would trim (150003) and
		// fail this assertion.
		{"agent max_context override wins over catalog", 2000000, &catalogEntry{200000, 16000}, 0, 0, 150000, 150000, 300003},
		{"unknown context disables trim despite known output", 0, &catalogEntry{0, 16000}, 0, 0, 50000, 30000, 80003},
		{"no metadata anywhere disables trim", 0, nil, 0, 0, 50000, 30000, 80003},
		{"hard limit clamps catalog budget", 0, &catalogEntry{200000, 16000}, 0, 10000, 50000, 10000, 10003},
		{"hard limit enables trim without any model metadata", 0, nil, 0, 10000, 50000, 10000, 10003},
		{"registry fallback when catalog absent", 0, nil, 80000, 0, 50000, 60000, 60003},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := testDeps(providers)
			deps.CountTokens = func(s string) int { return len(s) }
			deps.Config.Context.HardLimitTokens = tt.hardLimit
			if tt.catalog != nil {
				cat := discovery.NewModelCatalog()
				cat.Add(discovery.DiscoveredModel{
					ID:         "ctx-test-model",
					Provider:   "deepseek",
					MaxContext: tt.catalog.ctx,
					MaxOutput:  tt.catalog.out,
				})
				deps.Catalog = cat
			}
			if tt.registryCtx > 0 {
				config.ModelRegistry["ctx-test-model"] = config.ModelEntry{MaxContext: tt.registryCtx}
				t.Cleanup(func() { delete(config.ModelRegistry, "ctx-test-model") })
			}

			payload := map[string]interface{}{
				"model": "ctx-test-model",
				"messages": []interface{}{
					map[string]interface{}{"role": "system", "content": "sys"},
					map[string]interface{}{"role": "user", "content": strings.Repeat("a", tt.oldMsg)},
					map[string]interface{}{"role": "user", "content": strings.Repeat("b", tt.newMsg)},
				},
			}

			body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "ctx-test-model", MaxOutput: 16000, MaxContext: tt.agentCtx, Format: "openai"}, payload)
			if err != nil {
				t.Fatalf("TransformRequestForUpstream: %v", err)
			}

			var out struct {
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &out); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}

			total := 0
			for _, m := range out.Messages {
				total += len(m.Content)
			}
			if total != tt.wantTotal {
				t.Fatalf("content token total after transform = %d, want exactly %d", total, tt.wantTotal)
			}
		})
	}
}

// TestResolveTransformInputBudget_ReservesOutputRoom pins Phase 012 on the
// transform side: the input budget reserves the effective output cap so input +
// output stay within the context window, falling back to 3/4 when the cap is
// unknown or degenerate, and letting context.hard_limit_tokens win outright.
func TestResolveTransformInputBudget_ReservesOutputRoom(t *testing.T) {
	deps := testDeps(testProviders())

	tests := []struct {
		name       string
		maxContext int
		maxOutput  int
		want       int
	}{
		{"output unknown uses three quarters", 1_000_000, 0, 750_000},
		{"negative output uses three quarters", 1_000_000, -5, 750_000},
		{"output reservation wins", 1_000_000, 384_000, 616_000},
		{"three quarters wins when larger", 1_000_000, 100_000, 750_000},
		{"output equals context falls back", 1_000_000, 1_000_000, 750_000},
		{"output exceeds context falls back", 1_000_000, 2_000_000, 750_000},
		{"tiny window with output", 10, 8, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveTransformInputBudget(deps, "phase012-no-such-model", tt.maxContext, tt.maxOutput); got != tt.want {
				t.Errorf("resolveTransformInputBudget(%d, %d) = %d, want %d", tt.maxContext, tt.maxOutput, got, tt.want)
			}
		})
	}

	t.Run("hard_limit_tokens wins over reservation", func(t *testing.T) {
		deps.Config.Context.HardLimitTokens = 100
		defer func() { deps.Config.Context.HardLimitTokens = 0 }()
		if got := resolveTransformInputBudget(deps, "phase012-no-such-model", 1_000_000, 384_000); got != 100 {
			t.Errorf("resolveTransformInputBudget with hard limit = %d, want 100", got)
		}
	})
}

// TestTransformRequest_ClientMaxTokensAvoidsOverTrim verifies the transform-side
// budget uses the effective output room: a client max_tokens well below the
// model cap must not trigger the worst-case declared-cap reservation. 1M ctx /
// 384K out gives a declared-cap budget of 616000 and a small-output budget of
// 750000; the payload (newest message exactly fills 616000) sits between them.
func TestTransformRequest_ClientMaxTokensAvoidsOverTrim(t *testing.T) {
	newDeps := func() TransformDeps {
		deps := testDeps(testProviders())
		deps.CountTokens = func(s string) int { return len(s) }
		cat := discovery.NewModelCatalog()
		cat.Add(discovery.DiscoveredModel{
			ID:         "ctx-test-model",
			Provider:   "deepseek",
			MaxContext: 1_000_000,
			MaxOutput:  384_000,
		})
		deps.Catalog = cat
		return deps
	}
	// system "sys" (3) + oldest 50000 + newest exactly 616000 = 666003.
	payload := func() map[string]interface{} {
		return map[string]interface{}{
			"model": "ctx-test-model",
			"messages": []interface{}{
				map[string]interface{}{"role": "system", "content": "sys"},
				map[string]interface{}{"role": "user", "content": strings.Repeat("a", 50_000)},
				map[string]interface{}{"role": "user", "content": strings.Repeat("b", 616_000)},
			},
		}
	}
	contentTotal := func(t *testing.T, body []byte) int {
		t.Helper()
		var out struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		total := 0
		for _, m := range out.Messages {
			total += len(m.Content)
		}
		return total
	}

	t.Run("declared cap drops the oldest message", func(t *testing.T) {
		body, _, err := TransformRequestForUpstream(newDeps(), TransformParams{ProviderName: "deepseek", Model: "ctx-test-model", MaxOutput: 384_000, MaxContext: 1_000_000, Format: "openai", ReasoningEffort: ""}, payload())
		if err != nil {
			t.Fatalf("TransformRequestForUpstream: %v", err)
		}
		if got := contentTotal(t, body); got != 616_003 {
			t.Errorf("content total = %d, want 616003 (oldest dropped to the 616K budget)", got)
		}
	})

	t.Run("small max_tokens keeps the payload", func(t *testing.T) {
		p := payload()
		p["max_tokens"] = float64(8192)
		body, _, err := TransformRequestForUpstream(newDeps(), TransformParams{ProviderName: "deepseek", Model: "ctx-test-model", MaxOutput: 384_000, MaxContext: 1_000_000, Format: "openai", ReasoningEffort: ""}, p)
		if err != nil {
			t.Fatalf("TransformRequestForUpstream: %v", err)
		}
		if got := contentTotal(t, body); got != 666_003 {
			t.Errorf("content total = %d, want 666003 (no trim at the 750K budget)", got)
		}
	})
}

// TestTransformRequest_RecordsTrimSavings verifies the transform-side trim
// wiring records its token savings in the pipeline savings metric.
func TestTransformRequest_RecordsTrimSavings(t *testing.T) {
	deps := testDeps(testProviders())
	deps.CountTokens = func(s string) int { return len(s) }
	deps.Config.Context.HardLimitTokens = 100
	deps.Metrics = infra.NewMetrics()

	payload := map[string]interface{}{
		"model": "ctx-test-model",
		"messages": []interface{}{
			map[string]interface{}{"role": "user", "content": strings.Repeat("a", 500)},
		},
	}

	if _, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "ctx-test-model", MaxOutput: 16000, MaxContext: 0, Format: "openai", ReasoningEffort: ""}, payload); err != nil {
		t.Fatalf("TransformRequestForUpstream: %v", err)
	}

	var buf bytes.Buffer
	deps.Metrics.WritePrometheus(&buf)
	out := buf.String()
	if !strings.Contains(out, `nenya_pipeline_tokens_saved_total{source="trim"} `) {
		t.Fatalf("missing trim savings counter in output:\n%s", out)
	}
	if strings.Contains(out, `nenya_pipeline_tokens_saved_total{source="trim"} 0`) {
		t.Fatalf("trim savings counter recorded zero:\n%s", out)
	}
}

// TestTransformRequest_ConfigModelAlias pins NENYA-22: a provider-level
// model_aliases entry rewrites the outbound model ID (canonical → physical)
// without mutating the caller's payload, and an unaliased model passes
// through unchanged.
func TestTransformRequest_ConfigModelAlias(t *testing.T) {
	providers := testProviders()
	providers["gemini"].ModelAliases = map[string]string{
		"claude-haiku-4.5": "claude-haiku-4-5",
	}
	deps := testDeps(providers)

	payload := map[string]interface{}{
		"model":    "claude-haiku-4.5",
		"messages": []interface{}{},
	}
	_, returnedModel, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if returnedModel != "claude-haiku-4-5" {
		t.Errorf("expected aliased model, got %q", returnedModel)
	}
	if payload["model"] != "claude-haiku-4.5" {
		t.Errorf("original payload mutated: %v", payload["model"])
	}

	// Unaliased model: unchanged.
	payload2 := map[string]interface{}{
		"model":    "gemini-2.5-flash",
		"messages": []interface{}{},
	}
	_, model2, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "gemini", Model: "", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if model2 != "gemini-2.5-flash" {
		t.Errorf("unaliased model changed: %q", model2)
	}
}

// TestResolveModelMapping_ConfigAliasWinsOverSpec verifies precedence:
// an explicit operator alias overrides a built-in spec ModelMap entry.
func TestResolveModelMapping_ConfigAliasWinsOverSpec(t *testing.T) {
	providers := map[string]*config.Provider{
		"test-provider": {Name: "test-provider"},
	}
	deps := TransformDeps{
		Logger:    testLogger(),
		Providers: providers,
		Config:    &config.Config{},
		ExtractContentText: func(msg map[string]interface{}) string {
			return ""
		},
	}

	payload := map[string]interface{}{"model": "logical-model"}
	got := resolveModelMapping(deps, payload, "test-provider", "logical-model")
	if got != "logical-model" {
		t.Fatalf("expected passthrough without alias, got %q", got)
	}

	providers["test-provider"].ModelAliases = map[string]string{
		"logical-model": "physical-model",
	}
	got = resolveModelMapping(deps, payload, "test-provider", "logical-model")
	if got != "physical-model" {
		t.Fatalf("expected alias applied, got %q", got)
	}
	if payload["model"] != "physical-model" {
		t.Errorf("payload model not rewritten: %v", payload["model"])
	}
}

// TestTransformRequest_ForceSystemPromptDoesNotDisplaceCachedSystem pins the
// NENYA-30 displacement guard: when the client's leading system message
// carries a cache_control breakpoint, a forced agent system prompt is
// inserted AFTER it so the provider-cached prefix is not shifted.
func TestTransformRequest_ForceSystemPromptDoesNotDisplaceCachedSystem(t *testing.T) {
	providers := testProviders()
	deps := testDeps(providers)
	deps.Config.Agents = map[string]config.AgentConfig{
		"my-agent": {
			SystemPrompt:      "You are a helpful agent.",
			ForceSystemPrompt: true,
		},
	}

	payload := map[string]interface{}{
		"model": "my-agent",
		"messages": []interface{}{
			map[string]interface{}{
				"role": "system",
				"content": []interface{}{
					map[string]interface{}{
						"type":          "text",
						"text":          "Client system",
						"cache_control": map[string]interface{}{"type": "ephemeral"},
					},
				},
			},
			map[string]interface{}{"role": "user", "content": "hello"},
		},
	}
	body, _, err := TransformRequestForUpstream(deps, TransformParams{ProviderName: "deepseek", Model: "deepseek-v4-flash", MaxOutput: 0, MaxContext: 0, Format: "", ReasoningEffort: ""}, payload)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("failed to unmarshal body: %v", err)
	}
	msgs, ok := parsed["messages"].([]interface{})
	if !ok {
		t.Fatal("messages not an array")
	}
	if len(msgs) != 3 {
		t.Fatalf("expected 3 messages, got %d", len(msgs))
	}

	first, ok := msgs[0].(map[string]interface{})
	if !ok {
		t.Fatal("first message not a map")
	}
	blocks, ok := first["content"].([]interface{})
	if !ok {
		t.Fatalf("expected client system blocks intact at index 0, got %v", first["content"])
	}
	block, _ := blocks[0].(map[string]interface{})
	if block["text"] != "Client system" {
		t.Errorf("expected client system message to stay at index 0, got %v", first)
	}
	if _, hasCC := block["cache_control"]; !hasCC {
		t.Error("expected cache_control preserved on client system block")
	}

	second, ok := msgs[1].(map[string]interface{})
	if !ok || second["content"] != "You are a helpful agent." {
		t.Errorf("expected agent system prompt at index 1, got %v", msgs[1])
	}
}

// TestTransformIncomingAnthropicNativeBodyWithoutType pins NENYA-171: a
// real native Messages body carries no top-level "type" (a response
// field), so it must be recognized by landmark (the top-level "system")
// and converted WITHOUT losing the system prompt.
func TestTransformIncomingAnthropicNativeBodyWithoutType(t *testing.T) {
	body := []byte(`{
		"model": "claude-sonnet-4",
		"max_tokens": 64,
		"system": [{"type":"text","text":"Be terse.","cache_control":{"type":"ephemeral","ttl":"1h"}}],
		"messages": [{"role":"user","content":"hi"}]
	}`)

	converted, err := TransformIncomingAnthropicRequestReported(context.Background(), body, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(converted) == string(body) {
		t.Fatal("a native body must be converted, not passed through")
	}
	var openai map[string]interface{}
	if unmarshalErr := json.Unmarshal(converted, &openai); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	msgs, ok := openai["messages"].([]interface{})
	if !ok || len(msgs) == 0 {
		t.Fatalf("converted body lost its messages: %s", converted)
	}
	found := false
	for _, raw := range msgs {
		msg, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if msg["role"] == "system" && strings.Contains(msg["content"].(string), "Be terse.") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the native system prompt was dropped in conversion: %s", converted)
	}

	// An OpenAI-only landmark bails out (no conversion).
	openaiBody := []byte(`{"model":"gpt-4","max_completion_tokens":64,"system":"x","messages":[]}`)
	kept, err := TransformIncomingAnthropicRequestReported(context.Background(), openaiBody, nil)
	if err != nil {
		t.Fatal(err)
	}
	if string(kept) != string(openaiBody) {
		t.Fatalf("an OpenAI body with a system field must not be converted: %s", kept)
	}
}

// Guard pins for issue d2e00e40 (GoModel GHSA-vjv9 class): a provider whose
// auth style needs a credential but resolves none must refuse dispatch and
// NEVER fall back to ambient host credentials (the advisory: a keyless entry
// sent the host's AWS_BEARER_TOKEN_BEDROCK to an operator-set URL). Nenya
// fails closed today (resolveCredential: "provider %s has no API key
// configured"; the files/passthrough paths write "Provider not configured").
// These pins guard the exchanged-credential mode against reintroducing an
// ambient fallback: even with the advisory's exact environment variable set
// in the test process, the refusal path must not read it and must not attach
// any credential. GREEN-by-design (the fail-closed exists) — disclosed as a
// regression guard, not a RED-first feature pin.

type fakeKeyEntry struct {
	key     []byte
	account string
}

// staticKeyProvider is a fixed key table standing in for the gateway's
// SecureMem-backed key provider.
type staticKeyProvider struct {
	keys map[string]fakeKeyEntry
}

func (s *staticKeyProvider) GetProviderAPIKey(providerName string) ([]byte, bool) {
	k, ok := s.keys[providerName]
	return k.key, ok
}

func (s *staticKeyProvider) GetProviderAPIKeyForModel(_ context.Context, providerName, _ string) ([]byte, string, bool) {
	k, ok := s.keys[providerName]
	return k.key, k.account, ok
}

type fakeGatewayModel struct {
	providers map[string]*config.Provider
	keys      *staticKeyProvider
}

func (f *fakeGatewayModel) GetProviderAPIKey(p string) ([]byte, bool) {
	return f.keys.GetProviderAPIKey(p)
}

func (f *fakeGatewayModel) GetProviderAPIKeyForModel(ctx context.Context, p, m string) ([]byte, string, bool) {
	return f.keys.GetProviderAPIKeyForModel(ctx, p, m)
}

func (f *fakeGatewayModel) GetProvidersMap() map[string]*config.Provider {
	return f.providers
}

// TestCredentialRefusalNeverFallsBackToAmbient pins the fail-closed refusal:
// a credential-needing provider with no configured key refuses dispatch,
// attaches no credential header, and never reads ambient host credentials.
func TestCredentialRefusalNeverFallsBackToAmbient(t *testing.T) {
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "ghsa-vjv9-decoy-credential")
	gw := &fakeGatewayModel{
		providers: map[string]*config.Provider{
			"bedrock-probe": {AuthStyle: "bearer"},
		},
		keys: &staticKeyProvider{keys: map[string]fakeKeyEntry{}},
	}
	headers := http.Header{}
	err := InjectAPIKeyWithGatewayCtx(context.Background(), "bedrock-probe", "test-model", gw, headers, "")
	if err == nil {
		t.Fatalf("a credential-needing provider with no configured key must refuse dispatch, got nil error")
	}
	if !strings.Contains(err.Error(), "no API key configured") {
		t.Fatalf("refusal must name the missing credential, got: %v", err)
	}
	if len(headers) != 0 {
		t.Fatalf("a refused dispatch must attach no credential headers, got %v", headers)
	}
	for _, values := range headers {
		for _, v := range values {
			if strings.Contains(v, "ghsa-vjv9-decoy-credential") {
				t.Fatalf("ambient host credential leaked into dispatch headers: %v", headers)
			}
		}
	}
}

// TestCredentialInjectionUsesResolvedKey pins the happy path the exchanged
// mode must preserve: a resolved key is injected via the provider adapter's
// auth style, and the preselected credential wins over the key table.
func TestCredentialInjectionUsesResolvedKey(t *testing.T) {
	gw := &fakeGatewayModel{
		providers: map[string]*config.Provider{
			"probe": {AuthStyle: "bearer"},
		},
		keys: &staticKeyProvider{keys: map[string]fakeKeyEntry{
			"probe": {key: []byte("table-key")},
		}},
	}
	headers := http.Header{}
	if err := InjectAPIKeyWithGatewayCtx(context.Background(), "probe", "test-model", gw, headers, ""); err != nil {
		t.Fatalf("inject with configured key: %v", err)
	}
	if got := headers.Get("Authorization"); got != "Bearer table-key" {
		t.Fatalf("Authorization = %q, want Bearer table-key", got)
	}
	headers = http.Header{}
	if err := InjectAPIKeyWithGatewayCtx(context.Background(), "probe", "test-model", gw, headers, "preselected-key"); err != nil {
		t.Fatalf("inject with preselected credential: %v", err)
	}
	if got := headers.Get("Authorization"); got != "Bearer preselected-key" {
		t.Fatalf("Authorization = %q, want Bearer preselected-key", got)
	}
}
