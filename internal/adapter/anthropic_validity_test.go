package adapter

import (
	"encoding/json"
	"slices"
	"testing"
)

// NENYA-481 pins: Anthropic request validity — the converter must not
// forward shapes the upstream API rejects (empty text blocks, the OpenAI
// "required" tool_choice spelling) and must resolve thinking-vs-sampling
// conflicts instead of shipping a guaranteed 400.

// TestConvertToolChoice_ObjectForms pins NENYA-497: the OBJECT form of
// tool_choice resolves through the same contract as the string forms —
// required→any, auto→auto, none→delete. Unconvertible shapes (function
// forced without a usable name, foreign types) drop WITH A LOG instead of
// the pre-fix silent fall-through (tool_choice unset = the wire's silent
// auto; the Warn makes the fidelity loss visible).
func TestConvertToolChoice_ObjectForms(t *testing.T) {
	a := &AnthropicAdapter{}
	cases := []struct {
		name string
		in   map[string]interface{}
		want map[string]interface{} // nil = the key must end unset
	}{
		{"required maps to any", map[string]interface{}{"type": "required"}, map[string]interface{}{"type": "any"}},
		{"auto maps to auto", map[string]interface{}{"type": "auto"}, map[string]interface{}{"type": "auto"}},
		{"none deletes", map[string]interface{}{"type": "none"}, nil},
		{"function object without a function key drops", map[string]interface{}{"type": "function"}, nil},
		{"function object with a non-string name drops", map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": 42}}, nil},
		{"foreign type drops", map[string]interface{}{"type": "allowed_tools"}, nil},
		{"typeless foreign object drops", map[string]interface{}{"mode": "weird"}, nil},
		{"named function object still converts", map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "f"}}, map[string]interface{}{"type": "tool", "name": "f"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			anthropic := map[string]interface{}{"tool_choice": "sentinel"}
			a.convertToolChoice(tc.in, anthropic)
			got, has := anthropic["tool_choice"]
			if tc.want == nil {
				if has {
					t.Fatalf("tool_choice must be dropped (logged), got %v", got)
				}
				return
			}
			m, _ := got.(map[string]interface{})
			if m == nil || m["type"] != tc.want["type"] {
				t.Fatalf("tool_choice = %v, want %v", got, tc.want)
			}
			if tc.want["name"] != nil && m["name"] != tc.want["name"] {
				t.Fatalf("tool_choice name = %v, want %v", m["name"], tc.want["name"])
			}
		})
	}
}

// TestConvertToolChoice_EmptyFunctionNameDrops pins NENYA-499: a function
// object whose name is the EMPTY string resolves through the same
// drop-with-log contract as a missing/non-string name — the pre-fix
// conversion emitted {type:tool, name:""}, a guaranteed upstream 400.
func TestConvertToolChoice_EmptyFunctionNameDrops(t *testing.T) {
	a := &AnthropicAdapter{}

	for _, name := range []string{"", "   "} {
		anthropic := map[string]interface{}{"tool_choice": "sentinel"}
		a.convertToolChoice(map[string]interface{}{
			"type":     "function",
			"function": map[string]interface{}{"name": name},
		}, anthropic)
		if got, has := anthropic["tool_choice"]; has {
			t.Fatalf("empty-name tool_choice must be dropped (logged), got %v", got)
		}
	}
}

// TestReverseConvertToolChoice_EmptyNameDroppedAndReported pins the NENYA-499
// mirror on the reverse conversion: an Anthropic-wire tool pin with an
// empty/missing/whitespace name must NOT become
// {"type":"function","function":{"name":""}} on the OpenAI wire (a
// guaranteed upstream 400) — it is omitted and reported (omit-not-400,
// NENYA-176). A usable name still converts.
func TestReverseConvertToolChoice_EmptyNameDroppedAndReported(t *testing.T) {
	a := &AnthropicAdapter{}

	for _, name := range []string{"", "   "} {
		report := NewDropReport()
		openai := map[string]interface{}{"tool_choice": "sentinel"}
		a.reverseConvertToolChoice(map[string]interface{}{"type": "tool", "name": name}, openai, report)
		if got, has := openai["tool_choice"]; has {
			t.Fatalf("empty-name tool pin must be omitted (reported), got %v", got)
		}
		if !slices.Contains(report.Kinds(), "tool_choice") {
			t.Fatalf("omitted tool pin must be reported, kinds = %v", report.Kinds())
		}
	}

	report := NewDropReport()
	openai := map[string]interface{}{}
	a.reverseConvertToolChoice(map[string]interface{}{"type": "tool"}, openai, report)
	if _, has := openai["tool_choice"]; has {
		t.Fatalf("nameless tool pin must be omitted (reported), got %v", openai["tool_choice"])
	}
	if !slices.Contains(report.Kinds(), "tool_choice") {
		t.Fatalf("omitted nameless tool pin must be reported, kinds = %v", report.Kinds())
	}

	a.reverseConvertToolChoice(map[string]interface{}{"type": "tool", "name": "f"}, openai, report)
	tc, _ := openai["tool_choice"].(map[string]interface{})
	if tc == nil || tc["type"] != "function" {
		t.Fatalf("usable tool pin must convert, got %v", openai["tool_choice"])
	}
	fn, _ := tc["function"].(map[string]interface{})
	if fn["name"] != "f" {
		t.Fatalf("converted pin name = %v, want f", fn["name"])
	}
}

// TestConvertToolChoice_RequiredMapsToAny pins the tool_choice spelling
// translation: the Anthropic wire has no "required" type (auto / any /
// tool), so the OpenAI spelling must map to "any" — forwarding it verbatim
// is an upstream 400.
func TestConvertToolChoice_RequiredMapsToAny(t *testing.T) {
	a := &AnthropicAdapter{}

	anthropic := map[string]interface{}{}
	a.convertToolChoice("required", anthropic)
	tc, _ := anthropic["tool_choice"].(map[string]interface{})
	if tc == nil || tc["type"] != "any" {
		t.Fatalf("tool_choice required = %v, want {type: any} (the Anthropic spelling)", anthropic["tool_choice"])
	}

	anthropic = map[string]interface{}{}
	a.convertToolChoice("auto", anthropic)
	if tc, _ := anthropic["tool_choice"].(map[string]interface{}); tc == nil || tc["type"] != "auto" {
		t.Fatalf("tool_choice auto = %v, want {type: auto}", anthropic["tool_choice"])
	}

	anthropic = map[string]interface{}{"tool_choice": map[string]interface{}{"type": "auto"}}
	a.convertToolChoice("none", anthropic)
	if _, has := anthropic["tool_choice"]; has {
		t.Fatalf("tool_choice none must be deleted, got %v", anthropic["tool_choice"])
	}

	anthropic = map[string]interface{}{}
	a.convertToolChoice(map[string]interface{}{"function": map[string]interface{}{"name": "f"}}, anthropic)
	if tc, _ := anthropic["tool_choice"].(map[string]interface{}); tc == nil || tc["type"] != "tool" || tc["name"] != "f" {
		t.Fatalf("named tool_choice = %v, want {type: tool, name: f}", anthropic["tool_choice"])
	}
}

// TestThinkingConflictsNormalized pins the thinking-vs-sampling resolution:
// once thinking is enabled on the outbound Anthropic request (injected from
// reasoning_effort or passed through), temperature/top_p must be dropped and
// forced tool_choice downgraded to auto — the API rejects the combination,
// so shipping it verbatim is a guaranteed 400.
func TestThinkingConflictsNormalized(t *testing.T) {
	a := &AnthropicAdapter{}
	convert := func(t *testing.T, openai map[string]interface{}) map[string]interface{} {
		t.Helper()
		raw, err := json.Marshal(openai)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]interface{}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		return a.convertOpenAIToAnthropic(decoded, "claude-sonnet-5", false, CacheOpts{})
	}

	t.Run("reasoning_effort plus sampling and forced choice", func(t *testing.T) {
		out := convert(t, map[string]interface{}{
			"model":            "claude-sonnet-5",
			"reasoning_effort": "medium",
			"temperature":      0.2,
			"top_p":            0.9,
			"tool_choice":      "required",
			"max_tokens":       1024,
			"messages":         []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
			"tools":            []interface{}{map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "f"}}},
		})
		if _, ok := out["thinking"]; !ok {
			t.Fatal("thinking must be injected from reasoning_effort")
		}
		if _, has := out["temperature"]; has {
			t.Fatalf("temperature must be dropped under thinking (API rejects the pair), got %v", out["temperature"])
		}
		if _, has := out["top_p"]; has {
			t.Fatalf("top_p must be dropped under thinking, got %v", out["top_p"])
		}
		if tc, _ := out["tool_choice"].(map[string]interface{}); tc == nil || tc["type"] != "auto" {
			t.Fatalf("forced tool_choice must downgrade to auto under thinking, got %v", out["tool_choice"])
		}
	})

	t.Run("sampling without thinking is preserved", func(t *testing.T) {
		out := convert(t, map[string]interface{}{
			"model":       "claude-sonnet-5",
			"temperature": 0.2,
			"top_p":       0.9,
			"tool_choice": "required",
			"max_tokens":  1024,
			"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
			"tools":       []interface{}{map[string]interface{}{"type": "function", "function": map[string]interface{}{"name": "f"}}},
		})
		if _, ok := out["thinking"]; ok {
			t.Fatal("no reasoning_effort: thinking must not be injected")
		}
		if v, _ := out["temperature"].(float64); v != 0.2 {
			t.Fatalf("temperature without thinking must survive, got %v", out["temperature"])
		}
		if tc, _ := out["tool_choice"].(map[string]interface{}); tc == nil || tc["type"] != "any" {
			t.Fatalf("forced tool_choice without thinking must map to the Anthropic any spelling, got %v", out["tool_choice"])
		}
	})
}

// TestBuildContentBlocksSkipsEmptyText pins the content-array discipline:
// the string path already skips empty text and falls back to the empty
// placeholder, but the array path forwarded parts verbatim — an empty text
// block reaches the API, which rejects it ("String should have at least 1
// character"). Non-string text values coerce to their string rendering
// rather than forwarding a guaranteed-400 shape.
func TestBuildContentBlocksSkipsEmptyText(t *testing.T) {
	a := &AnthropicAdapter{}

	t.Run("empty text part is skipped", func(t *testing.T) {
		out := a.buildContentBlocks(map[string]interface{}{
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "text", "text": ""},
				map[string]interface{}{"type": "text", "text": "real"},
			},
		})
		if len(out) != 1 {
			t.Fatalf("empty text part must be skipped, got %d blocks: %v", len(out), out)
		}
		if b, _ := out[0].(map[string]interface{}); b["text"] != "real" {
			t.Fatalf("surviving block = %v, want the real text", out[0])
		}
	})

	t.Run("whitespace-only array still yields the placeholder", func(t *testing.T) {
		out := a.buildContentBlocks(map[string]interface{}{
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "text", "text": "   "},
			},
		})
		if len(out) != 1 {
			t.Fatalf("placeholder fallback expected, got %d blocks: %v", len(out), out)
		}
		if b, _ := out[0].(map[string]interface{}); b["type"] != "text" || b["text"] == "" {
			t.Fatalf("placeholder block = %v, want a non-empty text block", out[0])
		}
	})

	t.Run("non-string text coerces to its rendering", func(t *testing.T) {
		out := a.buildContentBlocks(map[string]interface{}{
			"role": "user",
			"content": []interface{}{
				map[string]interface{}{"type": "text", "text": 123},
			},
		})
		if len(out) != 1 {
			t.Fatalf("coerced block expected, got %d blocks: %v", len(out), out)
		}
		if b, _ := out[0].(map[string]interface{}); b["text"] != "123" {
			t.Fatalf("non-string text must coerce to its rendering, got %v", out[0])
		}
	})

	t.Run("empty string content keeps the placeholder guard", func(t *testing.T) {
		out := a.buildContentBlocks(map[string]interface{}{"role": "user", "content": ""})
		if len(out) != 1 {
			t.Fatalf("placeholder fallback expected, got %d blocks: %v", len(out), out)
		}
	})
}

// TestAnthropicAdapter_MutateRequest_DropsEmptyNameToolDeclarations pins
// NENYA-501 (the residual class behind NENYA-499): an empty-name tool
// DECLARATION is a guaranteed upstream 400 on every wire — the forward
// converter omits it (with a Warn) instead of forwarding {"name": ""}.
func TestAnthropicAdapter_MutateRequest_DropsEmptyNameToolDeclarations(t *testing.T) {
	a := NewAnthropicAdapter()
	body := []byte(`{
		"model": "claude-sonnet-5",
		"messages": [{"role": "user", "content": "hi"}],
		"tools": [
			{"type": "function", "function": {"name": "", "description": "broken", "parameters": {"type": "object"}}},
			{"type": "function", "function": {"name": "get_weather", "description": "ok", "parameters": {"type": "object"}}}
		]
	}`)
	out, err := a.MutateRequest(body, "claude-sonnet-5", true)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var m map[string]interface{}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("failed to parse output: %v", err)
	}

	tools, ok := m["tools"].([]interface{})
	if !ok {
		t.Fatalf("missing tools in converted body: %v", m["tools"])
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool (empty-name declaration dropped), got %d: %v", len(tools), tools)
	}
	tool := tools[0].(map[string]interface{})
	if tool["name"] != "get_weather" {
		t.Fatalf("surviving tool = %v, want get_weather", tool["name"])
	}
}
