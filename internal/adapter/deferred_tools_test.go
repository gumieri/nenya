package adapter

import (
	"slices"
	"strings"
	"testing"

	"github.com/nenya/internal/stream"
)

// Gateway Hardening II (GoModel #1209/#1214 evidence): Anthropic's
// server-side tool search surfaces shapes the OpenAI dialect cannot
// represent — server_tool_use / tool_search_tool_result blocks in content,
// and tool_search_tool_* definitions (plus defer_loading flags) in the
// tools array. The typed degradation: blocks degrade to visible bracketed
// text (surfaced AND reported per NENYA-176), search-tool definitions are
// dropped (an OpenAI upstream cannot serve them; deferred tools ride in
// full), and regular tools convert without the anthropic-only flag.

func TestExtractContentBlocksServerToolUseDegradesToText(t *testing.T) {
	report := NewDropReport()
	a := &AnthropicAdapter{}
	blocks := []interface{}{
		map[string]interface{}{
			"type": "server_tool_use",
			"id":   "srvtoolu_1",
			"name": "web_search",
			"input": map[string]interface{}{
				"query": "nenya gateway",
			},
		},
	}
	textParts, toolCalls, _ := a.extractContentBlocks(blocks, report, false)

	if len(textParts) != 1 {
		t.Fatalf("textParts = %v, want one degraded marker", textParts)
	}
	if !strings.Contains(textParts[0], "web_search") || !strings.Contains(textParts[0], "[tool search") {
		t.Errorf("marker = %q, want a [tool search: ...] degradation naming the tool", textParts[0])
	}
	if len(toolCalls) != 0 {
		t.Errorf("toolCalls = %v, want none (the search is not a client-executable call)", toolCalls)
	}
	if report.Empty() {
		t.Error("the degradation must be recorded on the report (NENYA-176 placeholder+record precedent)")
	}
}

func TestExtractContentBlocksToolSearchResultDegradesToText(t *testing.T) {
	report := NewDropReport()
	a := &AnthropicAdapter{}
	blocks := []interface{}{
		map[string]interface{}{
			"type": "tool_search_tool_result",
			"id":   "srvtoolu_result_1",
			"content": []interface{}{
				map[string]interface{}{"type": "tool_reference", "tool_name": "Read"},
				map[string]interface{}{"type": "tool_reference", "tool_name": "Bash"},
			},
		},
	}
	textParts, _, _ := a.extractContentBlocks(blocks, report, false)

	if len(textParts) != 1 {
		t.Fatalf("textParts = %v, want one degraded marker", textParts)
	}
	if !strings.Contains(textParts[0], "Read") || !strings.Contains(textParts[0], "Bash") {
		t.Errorf("marker = %q, want the referenced tool names surfaced", textParts[0])
	}
	if report.Empty() {
		t.Error("the degradation must be recorded on the report")
	}
}

func TestReverseConvertMessagesAssistantHistoryDegradation(t *testing.T) {
	// Cross-format history: a Claude Code conversation whose assistant turn
	// used server-side tool search replays against an OpenAI upstream. The
	// degraded markers must preserve the turn's flow (no silent loss that
	// repeats every turn).
	a := &AnthropicAdapter{}
	report := NewDropReport()
	anthropic := map[string]interface{}{
		"model": "gpt-x",
		"messages": []interface{}{
			map[string]interface{}{
				"role": "assistant",
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "searching docs"},
					map[string]interface{}{
						"type":  "server_tool_use",
						"id":    "srvtoolu_1",
						"name":  "web_search",
						"input": map[string]interface{}{"query": "nenya"},
					},
					map[string]interface{}{
						"type":    "tool_search_tool_result",
						"id":      "srvtoolu_r1",
						"content": []interface{}{map[string]interface{}{"type": "tool_reference", "tool_name": "Read"}},
					},
				},
			},
		},
	}
	msgs, _ := anthropic["messages"].([]interface{})
	out := a.reverseConvertMessages(anthropic, msgs, report)

	if len(out) != 1 {
		t.Fatalf("messages = %d, want 1", len(out))
	}
	content, _ := out[0].(map[string]interface{})["content"].(string)
	for _, want := range []string{"searching docs", "[tool search", "web_search", "[deferred tools", "Read"} {
		if !strings.Contains(content, want) {
			t.Errorf("degraded content missing %q: %q", want, content)
		}
	}
}

func TestReverseConvertToolsDropsSearchDefinitions(t *testing.T) {
	a := &AnthropicAdapter{}
	report := NewDropReport()
	tools := []interface{}{
		// Server-side search definitions: an OpenAI upstream cannot serve
		// them — dropped, not converted into degenerate function tools.
		map[string]interface{}{"type": "tool_search_tool_regex_20250919", "name": "regex_search"},
		map[string]interface{}{"type": "tool_search_tool_bm25_20250919", "name": "bm25_search"},
		// A regular tool declared with the anthropic-only defer_loading
		// flag rides in full, minus the flag (not an OpenAI field).
		map[string]interface{}{
			"name":          "Read",
			"description":   "read a file",
			"input_schema":  map[string]interface{}{"type": "object"},
			"defer_loading": true,
		},
	}
	out, dropped := a.reverseConvertTools(tools, report)

	if len(out) != 1 {
		t.Fatalf("tools = %d entries, want exactly the regular function tool", len(out))
	}
	fn, _ := out[0].(map[string]interface{})["function"].(map[string]interface{})
	if fn["name"] != "Read" {
		t.Errorf("function name = %v, want Read", fn["name"])
	}
	if _, has := out[0].(map[string]interface{})["defer_loading"]; has {
		t.Error("defer_loading must not leak onto the OpenAI tool shape")
	}
	kinds := strings.Join(report.Kinds(), ",")
	if !strings.Contains(kinds, "tool_search_tool_definition") {
		t.Errorf("drop report kinds = %q, want the dropped search definitions recorded", kinds)
	}
	if !slices.Contains(dropped, "regex_search") || !slices.Contains(dropped, "bm25_search") {
		t.Errorf("dropped names = %v, want both search tools named for tool_choice neutralization", dropped)
	}
}

// Gateway Hardening II review round 1 (M3): a tool_choice pinning a dropped
// server-side search tool would guarantee an upstream 400 repeating every
// turn — it must be neutralized to the provider default and reported, per
// the documented omit-not-400 stance.
func TestReverseConvertNeutralizesToolChoicePinningDroppedSearchTool(t *testing.T) {
	a := &AnthropicAdapter{}
	report := NewDropReport()
	anthropic := map[string]interface{}{
		"model": "gpt-x",
		"tools": []interface{}{
			map[string]interface{}{"type": "tool_search_tool_regex_20250919", "name": "regex_search"},
			map[string]interface{}{"name": "Read", "input_schema": map[string]interface{}{"type": "object"}},
		},
		"tool_choice": map[string]interface{}{"type": "tool", "name": "regex_search"},
	}
	out := a.convertAnthropicToOpenAIRequest(anthropic, report)

	if _, has := out["tool_choice"]; has {
		t.Errorf("tool_choice = %v, want it dropped (pins a tool that was dropped)", out["tool_choice"])
	}
	if _, has := out["tools"]; !has {
		t.Error("regular tools must still ride")
	}
	kinds := strings.Join(report.Kinds(), ",")
	if !strings.Contains(kinds, "tool_choice") {
		t.Errorf("drop report kinds = %q, want the neutralized tool_choice recorded", kinds)
	}
}

// A tool_choice pinning a SURVIVING tool is untouched.
func TestReverseConvertKeepsToolChoicePinningSurvivingTool(t *testing.T) {
	a := &AnthropicAdapter{}
	report := NewDropReport()
	anthropic := map[string]interface{}{
		"model": "gpt-x",
		"tools": []interface{}{
			map[string]interface{}{"type": "tool_search_tool_regex_20250919", "name": "regex_search"},
			map[string]interface{}{"name": "Read", "input_schema": map[string]interface{}{"type": "object"}},
		},
		"tool_choice": map[string]interface{}{"type": "tool", "name": "Read"},
	}
	out := a.convertAnthropicToOpenAIRequest(anthropic, report)

	tc, has := out["tool_choice"].(map[string]interface{})
	if !has {
		t.Fatalf("tool_choice missing, want it preserved: %v", out)
	}
	if fn, _ := tc["function"].(map[string]interface{})["name"].(string); fn != "Read" {
		t.Errorf("tool_choice pins %v, want Read", tc)
	}
}

// Review round 2 (M2): Anthropic's any/none tool_choice spellings map to
// their OpenAI equivalents instead of vanishing (releasing the model from
// a forcing constraint the client asked for).
func TestReverseConvertToolChoiceAnyAndNone(t *testing.T) {
	a := &AnthropicAdapter{}
	cases := []struct {
		anthropic string
		want      string
	}{
		{"any", "required"},
		{"none", "none"},
	}
	for _, tc := range cases {
		out := a.convertAnthropicToOpenAIRequest(map[string]interface{}{
			"model":       "gpt-x",
			"tool_choice": map[string]interface{}{"type": tc.anthropic},
		}, nil)
		got, _ := out["tool_choice"].(string)
		if got != tc.want {
			t.Errorf("tool_choice {type:%s} → %q, want %q", tc.anthropic, got, tc.want)
		}
	}
}

// Review round 2 (L6): server-side tool-search shapes inside a preserved
// system-role block slice degrade to markers even on the verbatim path.
// Review round 4: a cache_control mark on the degraded block survives the
// substitution — system-role messages skip the NENYA-207 hoist, so dropping
// the mark would flip the auto-cache-anchor stand-down (NENYA-185).
func TestPreserveSystemContentDegradesDeferredShapes(t *testing.T) {
	a := &AnthropicAdapter{}
	report := NewDropReport()
	content := []interface{}{
		map[string]interface{}{"type": "text", "text": "reminder", "cache_control": map[string]interface{}{"type": "ephemeral"}},
		map[string]interface{}{
			"type":          "tool_search_tool_result",
			"cache_control": map[string]interface{}{"type": "ephemeral"},
			"content": []interface{}{
				map[string]interface{}{"type": "tool_reference", "tool_name": "Read"},
			},
		},
	}
	out := a.preserveSystemContent(content, report)
	blocks, ok := out.([]interface{})
	if !ok {
		t.Fatalf("preserveSystemContent = %T, want block slice", out)
	}
	if len(blocks) != 2 {
		t.Fatalf("blocks = %d, want 2 (text preserved, deferred degraded)", len(blocks))
	}
	first, _ := blocks[0].(map[string]interface{})
	if _, has := first["cache_control"]; !has {
		t.Error("non-deferred blocks must keep verbatim identity (cache_control intact)")
	}
	second, _ := blocks[1].(map[string]interface{})
	if second["type"] != "text" || !strings.Contains(second["text"].(string), "[deferred tools: Read]") {
		t.Errorf("deferred block = %v, want the degradation marker", blocks[1])
	}
	if _, has := second["cache_control"]; !has {
		t.Error("the degraded block's cache_control must carry onto the marker block (NENYA-185 stand-down)")
	}
	if !strings.Contains(strings.Join(report.Kinds(), ","), "tool_search_tool_result") {
		t.Errorf("kinds = %v, want the degradation recorded", report.Kinds())
	}
}

func TestBoundedToolListBounds(t *testing.T) {
	huge := strings.Repeat("n", 5000)
	list := stream.BoundedToolList([]string{huge})
	if len(list) > 204 {
		t.Errorf("single-name list = %d bytes, want bounded", len(list))
	}
	many := make([]string, 100)
	for i := range many {
		many[i] = strings.Repeat("m", 300)
	}
	if got := stream.BoundedToolList(many); len(got) > 204 {
		t.Errorf("many-name list = %d bytes, want bounded", len(got))
	}
}
