package routing

import (
	"testing"

	"github.com/nenya/config"
)

func TestNormalizeToolSchemas_StrictRule(t *testing.T) {
	rules := []toolSchemaCompatRule{{prefix: "gpt-5", strictOpenAI: true}}
	openaiTool := func(strict any) map[string]any {
		return map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":   "t",
				"strict": strict,
				"parameters": map[string]any{
					"type":       "object",
					"properties": map[string]any{"x": map[string]any{"type": "string"}},
				},
			},
		}
	}
	payload := func(tools ...map[string]any) map[string]any {
		list := make([]any, len(tools))
		for i, tl := range tools {
			list[i] = tl
		}
		return map[string]any{"tools": list}
	}

	// Matching prefix + a strict-declared tool: the contract applies.
	p := payload(openaiTool(true))
	normalizeToolSchemas(TransformDeps{}, p, rules, "gpt-5.3-codex")
	params := p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if params["additionalProperties"] != false {
		t.Fatal("a strict tool on a matching target must gain the strict-mode contract")
	}
	if req := params["required"].([]any); len(req) != 1 || req[0] != "x" {
		t.Fatalf("required = %v, want [x]", req)
	}

	// strict:false: semantics preserved (optional properties stay optional).
	p = payload(openaiTool(false))
	normalizeToolSchemas(TransformDeps{}, p, rules, "gpt-5.3-codex")
	params = p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, has := params["additionalProperties"]; has {
		t.Fatal("a non-strict tool must keep its semantics")
	}

	// Non-matching prefix: untouched.
	p = payload(openaiTool(true))
	normalizeToolSchemas(TransformDeps{}, p, rules, "claude-opus-4-5")
	params = p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, has := params["additionalProperties"]; has {
		t.Fatal("a non-matching target must leave the schema untouched")
	}

	// The Anthropic shape (no per-tool flag) transforms under a matching rule.
	anthropicTool := map[string]any{
		"name":         "t",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
	}
	p = payload(anthropicTool)
	normalizeToolSchemas(TransformDeps{}, p, rules, "gpt-5.3-codex")
	schema := p["tools"].([]any)[0].(map[string]any)["input_schema"].(map[string]any)
	if schema["additionalProperties"] != false {
		t.Fatal("an Anthropic-shaped declaration transforms under a matching rule")
	}

	// No rules: untouched (operator-declared only).
	p = payload(openaiTool(true))
	normalizeToolSchemas(TransformDeps{}, p, nil, "gpt-5.3-codex")
	params = p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, has := params["additionalProperties"]; has {
		t.Fatal("with no rules the gateway must not guess a dialect")
	}
}

func TestResolveToolSchemaCompatRules_ConfigOnly(t *testing.T) {
	if resolveToolSchemaCompatRules(nil) != nil {
		t.Fatal("nil governance resolves to no rules")
	}
	gov := &config.GovernanceConfig{ToolSchemaCompat: []config.ToolSchemaCompatRule{
		{ModelPrefix: "", StrictOpenAI: true}, // dead: no prefix — skipped
		{ModelPrefix: "gpt-5"},                // dead: no axis — skipped
		{ModelPrefix: "GPT-5", StrictOpenAI: true},
	}}
	rules := resolveToolSchemaCompatRules(gov)
	if len(rules) != 1 || rules[0].prefix != "gpt-5" || !rules[0].strictOpenAI {
		t.Fatalf("rules = %+v (dead rules skipped, prefix lowercased)", rules)
	}
}
