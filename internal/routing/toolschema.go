package routing

import (
	"strings"

	"github.com/nenya/config"
	"github.com/nenya/internal/jsonschema"
)

// toolSchemaCompatRule is the resolved form of a config
// governance.tool_schema_compat rule (4a01f289).
type toolSchemaCompatRule struct {
	prefix       string
	strictOpenAI bool
}

// resolveToolSchemaCompatRules returns the config-declared rules only —
// there is NO built-in table: guessing a schema dialect from a model-ID
// prefix is exactly the anti-pattern NENYA-179 rejected (an aggregator
// relaying a gpt-5* model may enforce nothing at all).
func resolveToolSchemaCompatRules(cfg *config.GovernanceConfig) []toolSchemaCompatRule {
	if cfg == nil || len(cfg.ToolSchemaCompat) == 0 {
		return nil
	}
	out := make([]toolSchemaCompatRule, 0, len(cfg.ToolSchemaCompat))
	for _, r := range cfg.ToolSchemaCompat {
		if r.ModelPrefix == "" || !r.StrictOpenAI {
			continue
		}
		out = append(out, toolSchemaCompatRule{prefix: strings.ToLower(r.ModelPrefix), strictOpenAI: true})
	}
	return out
}

// normalizeToolSchemas reshapes tool schemas into the TARGET's declared
// dialect (4a01f289, the NENYA-179 lesson for schemas): the mutation is a
// function of the (client shape, target executor) pair, so the rule set
// matches the target's model ID — never a client-format guess. Runs AFTER
// the neutral sanitize (the transform pass orders SanitizePayload first):
// the tree is already inlined, depth-capped, and budgeted.
//
// OpenAI-shaped declarations transform only when the TOOL declares
// strict:true — the strict-mode contract changes semantics (optional
// properties become required), so the gateway never imposes it on a tool
// that did not opt in. An Anthropic-shaped declaration (input_schema)
// carries no per-tool flag, so the operator's target declaration governs.
func normalizeToolSchemas(deps TransformDeps, payload map[string]interface{}, rules []toolSchemaCompatRule, modelName string) {
	if len(rules) == 0 {
		return
	}
	matched := false
	for _, r := range rules {
		if strings.HasPrefix(strings.ToLower(modelName), r.prefix) {
			matched = true
			break
		}
	}
	if !matched {
		return
	}
	tools, ok := payload["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		return
	}
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]interface{})
		if !ok {
			continue
		}
		if fn, ok := tool["function"].(map[string]interface{}); ok {
			if strict, _ := fn["strict"].(bool); strict {
				fn["parameters"] = jsonschema.SanitizeStrict(fn["parameters"])
				rewriteLog(deps, modelName, "function", fn["name"])
			}
			continue
		}
		if _, ok := tool["input_schema"]; ok {
			tool["input_schema"] = jsonschema.SanitizeStrict(tool["input_schema"])
			rewriteLog(deps, modelName, "input_schema", tool["name"])
		}
	}
}

// rewriteLog surfaces a dialect rewrite at Debug (observability parity
// with the other target-driven normalizations; the strict rewrite is
// semantics-visible — optional properties become required).
func rewriteLog(deps TransformDeps, modelName, shape, name any) {
	if deps.Logger == nil {
		return
	}
	deps.Logger.Debug("tool schema rewritten for the target dialect (strict_openai)",
		"model", modelName, "shape", shape, "tool", name)
}
