package routing

import (
	"encoding/json"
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

// toolsSnapshot is the deep copy of a payload's tools slice taken before
// the dialect rewrite (the same shared-failover-payload discipline as
// tokenCapSnapshot: the corrective lineage re-marshals the shared map
// without a clone, so an in-place rewrite for target A must not leak its
// contract into target B's dispatch). A nil snapshot restores nothing.
type toolsSnapshot []interface{}

func (s toolsSnapshot) restore(payload map[string]interface{}) {
	if s == nil {
		return
	}
	payload["tools"] = []interface{}(s)
}

// snapshotTools deep-copies the tools slice (a JSON round-trip — the
// payload is JSON-shaped by construction, and the copy must be deep
// because the rewrite mutates nested maps in place).
func snapshotTools(payload map[string]interface{}) toolsSnapshot {
	tools, ok := payload["tools"].([]interface{})
	if !ok || len(tools) == 0 {
		return nil
	}
	b, err := json.Marshal(tools)
	if err != nil {
		return nil
	}
	var copied []interface{}
	if err := json.Unmarshal(b, &copied); err != nil {
		return nil
	}
	return copied
}

// normalizeToolSchemas reshapes tool schemas into the TARGET's declared
// dialect (4a01f289, the NENYA-179 lesson for schemas): the mutation is a
// function of the (client shape, target executor) pair, so the rule set
// matches the target's model ID — never a client-format guess. Runs AFTER
// the neutral sanitize (the transform pass orders SanitizePayload first):
// the tree is already inlined, depth-capped, and budgeted.
//
// Gating: an OpenAI-shaped declaration transforms when the TOOL declares
// strict:true — the strict-mode contract changes semantics (optional
// properties become required), so the gateway never imposes it on a tool
// that did not opt in — OR when the client's provenance is the Anthropic
// format (deps.SourceFormat), because admission converts native Anthropic
// bodies to OpenAI shape and the converter emits no strict flag: without
// the provenance gate a rule-matching target fed by a Claude-Code-style
// client would silently skip the rewrite the rule exists for. The
// flag-less input_schema shape (the NENYA-171 landmark-miss subset that
// survives admission unchanged) transforms under the same provenance
// gate. Returns the snapshot to restore next to the cap snapshot after
// marshaling; nil when nothing was rewritten.
func normalizeToolSchemas(deps TransformDeps, payload map[string]interface{}, rules []toolSchemaCompatRule, modelName string) toolsSnapshot {
	if len(rules) == 0 || !ruleMatches(rules, modelName) {
		return nil
	}
	if _, ok := payload["tools"].([]interface{}); !ok {
		return nil
	}
	snapshot := snapshotTools(payload)
	if !rewriteTools(deps, payload["tools"].([]interface{}), modelName) {
		return nil
	}
	return snapshot
}

// ruleMatches reports whether any resolved rule matches the target's
// model-ID prefix.
func ruleMatches(rules []toolSchemaCompatRule, modelName string) bool {
	lower := strings.ToLower(modelName)
	for _, r := range rules {
		if strings.HasPrefix(lower, r.prefix) {
			return true
		}
	}
	return false
}

// rewriteTools applies the dialect rewrite to each tool declaration;
// reports whether anything changed.
func rewriteTools(deps TransformDeps, tools []interface{}, modelName string) bool {
	// The client's provenance gates the flag-less rewrite: admission
	// converts native Anthropic bodies (and their tool declarations) to
	// OpenAI shape with no strict flag, so source format is the only
	// surviving evidence of the client axis.
	anthropicSource := deps.SourceFormat == "anthropic"
	rewrote := false
	for _, rawTool := range tools {
		tool, ok := rawTool.(map[string]interface{})
		if !ok {
			continue
		}
		if rewriteOneTool(deps, modelName, tool, anthropicSource) {
			rewrote = true
		}
	}
	return rewrote
}

// rewriteOneTool rewrites one declaration; reports whether it changed.
// An OpenAI-shaped function transforms when the tool declared strict:true
// or the provenance is Anthropic; the flag-less input_schema shape
// transforms only under the Anthropic provenance. An absent parameters
// key stays absent — a null parameters value is itself a strict-mode 400
// shape the gateway must not introduce.
func rewriteOneTool(deps TransformDeps, modelName string, tool map[string]interface{}, anthropicSource bool) bool {
	if fn, ok := tool["function"].(map[string]interface{}); ok {
		strict, _ := fn["strict"].(bool)
		if !strict && !anthropicSource {
			return false
		}
		params, ok := fn["parameters"].(map[string]interface{})
		if !ok {
			return false
		}
		newParams, changed := jsonschema.SanitizeStrict(params)
		fn["parameters"] = newParams
		if changed {
			rewriteLog(deps, modelName, "function", fn["name"])
		}
		return changed
	}
	schema, ok := tool["input_schema"].(map[string]interface{})
	if !ok || !anthropicSource {
		return false
	}
	newSchema, changed := jsonschema.SanitizeStrict(schema)
	tool["input_schema"] = newSchema
	if changed {
		rewriteLog(deps, modelName, "input_schema", tool["name"])
	}
	return changed
}

// rewriteLog surfaces a dialect rewrite at Debug (observability parity
// with the other target-driven normalizations; the strict rewrite is
// semantics-visible — optional properties become required). Fires only
// when the walk changed something: an already-strict schema must not log
// a rewrite that did not happen.
func rewriteLog(deps TransformDeps, modelName string, shape string, name any) {
	if deps.Logger == nil {
		return
	}
	deps.Logger.Debug("tool schema rewritten for the target dialect (strict_openai)",
		"model", modelName, "shape", shape, "tool", name)
}
