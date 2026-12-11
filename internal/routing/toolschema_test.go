package routing

import (
	"encoding/json"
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

	// The Anthropic shape (no per-tool flag) transforms under a matching
	// rule — gated on the client's Anthropic provenance (round 1, H):
	// admission strips the shape and the flag, so source format is the
	// surviving evidence.
	anthropicTool := map[string]any{
		"name":         "t",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
	}
	p = payload(anthropicTool)
	normalizeToolSchemas(TransformDeps{SourceFormat: "anthropic"}, p, rules, "gpt-5.3-codex")
	schema := p["tools"].([]any)[0].(map[string]any)["input_schema"].(map[string]any)
	if schema["additionalProperties"] != false {
		t.Fatal("an Anthropic-shaped declaration transforms under a matching rule")
	}
	// ...and a non-Anthropic provenance leaves the flag-less input_schema
	// shape alone (the flag-less rewrite is provenance-keyed, not
	// blanket).
	p = payload(map[string]any{
		"name":         "t",
		"input_schema": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
	})
	normalizeToolSchemas(TransformDeps{}, p, rules, "gpt-5.3-codex")
	schema = p["tools"].([]any)[0].(map[string]any)["input_schema"].(map[string]any)
	if _, has := schema["additionalProperties"]; has {
		t.Fatal("a non-Anthropic provenance must not trigger the flag-less rewrite")
	}

	// No rules: untouched (operator-declared only).
	p = payload(openaiTool(true))
	normalizeToolSchemas(TransformDeps{}, p, nil, "gpt-5.3-codex")
	params = p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, has := params["additionalProperties"]; has {
		t.Fatal("with no rules the gateway must not guess a dialect")
	}
}

// TestNormalizeToolSchemas_AnthropicSourceRewrites pins the provenance
// gate (round 1, H): admission converts native Anthropic bodies to OpenAI
// shape and the converter emits no strict flag — a rule-matching target
// fed by an Anthropic-format client must still see the rewrite (the
// client's source format is the surviving evidence of the client axis),
// while an OpenAI-format client without the flag keeps its semantics.
func TestNormalizeToolSchemas_AnthropicSourceRewrites(t *testing.T) {
	rules := []toolSchemaCompatRule{{prefix: "gpt-5", strictOpenAI: true}}
	flagless := map[string]any{
		"type": "function",
		"function": map[string]any{
			"name": "t",
			"parameters": map[string]any{
				"type":       "object",
				"properties": map[string]any{"x": map[string]any{"type": "string"}},
			},
		},
	}
	p := map[string]any{"tools": []any{flagless}}
	deps := TransformDeps{SourceFormat: "anthropic"}
	snap := normalizeToolSchemas(deps, p, rules, "gpt-5.3-codex")
	if snap == nil {
		t.Fatal("an anthropic-source flag-less tool must be rewritten (and snapshotted)")
	}
	params := p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if params["additionalProperties"] != false {
		t.Fatal("the provenance gate must engage the rewrite for the flag-less shape")
	}

	// The same shape from an OpenAI-format client: untouched.
	p2 := map[string]any{"tools": []any{map[string]any{
		"type":     "function",
		"function": map[string]any{"name": "t", "parameters": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}},
	}}}
	deps2 := TransformDeps{SourceFormat: "openai"}
	normalizeToolSchemas(deps2, p2, rules, "gpt-5.3-codex")
	params2 := p2["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if _, has := params2["additionalProperties"]; has {
		t.Fatal("an OpenAI-format flag-less tool must keep its semantics")
	}
}

// TestNormalizeToolSchemas_NoParametersGuard pins the absent-parameters
// guard (round 1, L): a strict tool without parameters must not gain
// "parameters": null — an explicit null is itself a strict-mode 400 shape
// the gateway would have introduced.
func TestNormalizeToolSchemas_NoParametersGuard(t *testing.T) {
	rules := []toolSchemaCompatRule{{prefix: "gpt-5", strictOpenAI: true}}
	p := map[string]any{"tools": []any{map[string]any{
		"type":     "function",
		"function": map[string]any{"name": "t", "strict": true, "description": "no params"},
	}}}
	normalizeToolSchemas(TransformDeps{SourceFormat: "openai"}, p, rules, "gpt-5.3-codex")
	fn := p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if _, has := fn["parameters"]; has {
		t.Fatal("a strict tool without parameters must not gain a null parameters key")
	}
}

// TestNormalizeToolSchemas_SnapshotRestore pins the shared-payload
// discipline (round 1, M): the rewrite mutates nested maps in place and
// the corrective lineage re-marshals the shared payload without a clone —
// the returned snapshot must restore the ORIGINAL tools tree for the next
// failover target.
func TestNormalizeToolSchemas_SnapshotRestore(t *testing.T) {
	rules := []toolSchemaCompatRule{{prefix: "gpt-5", strictOpenAI: true}}
	original := map[string]any{
		"type":     "function",
		"function": map[string]any{"name": "t", "strict": true, "parameters": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}},
	}
	originalJSON, _ := json.Marshal([]any{original})
	p := map[string]any{"tools": []any{original}}
	snap := normalizeToolSchemas(TransformDeps{SourceFormat: "openai"}, p, rules, "gpt-5.3-codex")
	if snap == nil {
		t.Fatal("a rewriting pass must return a snapshot")
	}
	// the rewrite took effect...
	params := p["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)
	if params["additionalProperties"] != false {
		t.Fatal("fixture: the rewrite did not happen")
	}
	// ...and the restore returns the original tree byte-identically.
	snap.restore(p)
	restoredJSON, _ := json.Marshal(p["tools"])
	if string(restoredJSON) != string(originalJSON) {
		t.Fatalf("restore mismatch:\n%s\n%s", originalJSON, restoredJSON)
	}
	// a nil snapshot restores nothing
	nilSnap := toolsSnapshot(nil)
	nilSnap.restore(p)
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
