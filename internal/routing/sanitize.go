package routing

import (
	"log/slog"
	"math"
	"strings"

	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/jsonschema"
	"github.com/nenya/internal/pipeline"
)

func modelSupportsCapability(deps TransformDeps, modelName string, cap discovery.Capability) bool {
	meta := resolveModelMeta(deps, modelName)
	if meta == nil {
		return false
	}
	return meta.HasCapability(cap)
}

func resolveModelMeta(deps TransformDeps, modelName string) *discovery.ModelMetadata {
	if deps.Catalog != nil && modelName != "" {
		if dm, ok := deps.Catalog.Lookup(modelName); ok && dm.Metadata != nil {
			return dm.Metadata
		}
	}
	return discovery.InferCapabilities(modelName)
}

// SanitizePayload removes unsupported fields from the request payload
// based on the target model's capabilities (e.g. stream_options,
// tool_choice, reasoning parameters). It also validates and repairs
// message role ordering to comply with the OpenAI chat completions spec.
func stripStreamOptions(deps TransformDeps, payload map[string]interface{}, modelName string) {
	if _, ok := payload["stream_options"]; !ok {
		return
	}
	if modelSupportsCapability(deps, modelName, discovery.CapStreamOptions) {
		return
	}
	delete(payload, "stream_options")
	deps.log().Debug("stripped stream_options", "model", modelName)
}

// injectStreamOptionsUsage ensures include_usage rides streaming dispatches
// to stream_options-capable targets (8c5722d1 item 1): OpenAI-compatible
// upstreams emit the terminal usage chunk only when the request opt-ins, and
// usage extraction (billing, statsz, TPM) must not depend on the client
// having asked. Runs at body-build — the idempotency binding digests the
// DISPATCHED body, so the injected field sits inside the bound body
// automatically (NENYA-165). An explicit client include_usage:false is
// upgraded: the gateway needs the accounting frame. Incapable targets keep
// the strip above; non-streaming payloads and Anthropic/Gemini wire shapes
// are untouched (their usage rides native fields).
func injectStreamOptionsUsage(deps TransformDeps, payload map[string]interface{}, modelName, format string) {
	if format == "anthropic" || format == "gemini" || format == "openai-responses" {
		return
	}
	if stream, ok := payload["stream"].(bool); !ok || !stream {
		return
	}
	if !modelSupportsCapability(deps, modelName, discovery.CapStreamOptions) {
		return
	}
	opts, ok := payload["stream_options"].(map[string]interface{})
	if !ok {
		payload["stream_options"] = map[string]interface{}{"include_usage": true}
		deps.log().Debug("injected stream_options.include_usage", "model", modelName)
		return
	}
	if v, ok := opts["include_usage"].(bool); ok && v {
		return
	}
	opts["include_usage"] = true
	deps.log().Debug("upgraded stream_options.include_usage", "model", modelName)
}

func stripToolChoice(deps TransformDeps, payload map[string]interface{}, modelName string) {
	toolChoice, ok := payload["tool_choice"]
	if !ok {
		return
	}
	tc, ok := toolChoice.(string)
	if !ok || tc != "auto" {
		return
	}
	if modelSupportsCapability(deps, modelName, discovery.CapAutoToolChoice) {
		return
	}
	delete(payload, "tool_choice")
	deps.log().Debug("stripped tool_choice \"auto\"", "model", modelName)
}

func flattenContentArrays(deps TransformDeps, payload map[string]interface{}, modelName string) {
	messagesRaw, ok := payload["messages"]
	if !ok {
		return
	}
	messages, ok := messagesRaw.([]interface{})
	if !ok {
		return
	}
	if modelSupportsCapability(deps, modelName, discovery.CapContentArrays) {
		return
	}
	changed := false
	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		contentRaw, ok := msg["content"]
		if !ok {
			continue
		}
		arr, ok := contentRaw.([]interface{})
		if !ok || len(arr) == 0 {
			continue
		}
		flat := flattenContentArray(arr)
		if flat == "" {
			continue
		}
		msg["content"] = flat
		changed = true
	}
	if changed {
		deps.log().Debug("flattened content arrays", "model", modelName)
	}
}

func shouldStripReasoning(deps TransformDeps, modelName string) bool {
	return !modelSupportsCapability(deps, modelName, discovery.CapReasoning)
}

func processReasoningContent(deps TransformDeps, payload map[string]interface{}, modelName string) {
	if !shouldStripReasoning(deps, modelName) {
		return
	}
	if pipeline.StripReasoningContent(payload) {
		deps.log().Debug("stripped reasoning_content", "model", modelName)
	}
}

// stripBareReasoningField removes the non-standard "reasoning" field from the
// payload when it is redundant with "reasoning_effort" or when the target model
// does not support reasoning capabilities. This prevents upstream providers
// from rejecting requests with unexpected fields.
func stripBareReasoningField(deps TransformDeps, payload map[string]interface{}, modelName string) {
	_, hasReasoning := payload["reasoning"]
	if !hasReasoning {
		return
	}

	_, hasReasoningEffort := payload["reasoning_effort"]
	if hasReasoningEffort {
		delete(payload, "reasoning")
		deps.log().Debug("stripped bare reasoning field (redundant with reasoning_effort)", "model", modelName)
		return
	}

	if shouldStripReasoning(deps, modelName) {
		delete(payload, "reasoning")
		deps.log().Debug("stripped bare reasoning field (model does not support reasoning)", "model", modelName)
	}
}

func processMessages(deps TransformDeps, payload map[string]interface{}, modelName string) {
	messagesRaw, ok := payload["messages"]
	if !ok {
		return
	}
	messages, ok := messagesRaw.([]interface{})
	if !ok {
		return
	}
	flattenContentArrays(deps, payload, modelName)
	processReasoningContent(deps, payload, modelName)
	repaired, repairedMessages := repairMessageOrdering(messages)
	if !repaired {
		return
	}
	payload["messages"] = repairedMessages
	deps.log().Info("repaired invalid message role ordering", "model", modelName)
}

func applyDeepSeekFixes(deps TransformDeps, payload map[string]interface{}, modelName string) {
	if !strings.HasPrefix(modelName, "deepseek") {
		return
	}
	ensureDeepSeekReasoningContent(payload, deps.Logger)
	stripDeepSeekThinkingParams(payload, modelName, deps.Logger)
}

// SanitizePayload applies request sanitization transformations to the payload
// before routing to the upstream provider. It removes unsupported fields,
// strips incompatible parameters, repairs message ordering issues, and drops
// image blocks the routed model or target format cannot carry (NENYA-149;
// format is the target wire format).
func SanitizePayload(deps TransformDeps, payload map[string]interface{}, modelName, format string) {
	stripStreamOptions(deps, payload, modelName)
	injectStreamOptionsUsage(deps, payload, modelName, format)
	stripToolChoice(deps, payload, modelName)
	stripBareReasoningField(deps, payload, modelName)
	sanitizeToolSchemas(payload)
	DropUnsupportedVisionContent(deps, payload, modelName, format)
	processMessages(deps, payload, modelName)
	normalizeEmptyAssistantContent(deps, payload, modelName)
	applyDeepSeekFixes(deps, payload, modelName)
}

// normalizeEmptyAssistantContent drops an empty content field on
// assistant tool-call turns (43d05726, peer-mined from CLIProxyAPI
// v8.1): strict executors reject content:""/[]/null beside tool_calls,
// while the OpenAI wire spec makes content optional there — omission is
// universally legal, so tolerant targets accept it too. A bare empty
// assistant message (no tool_calls) is NOT touched: content is its only
// field, and removing it would produce an invalid message on every
// dialect (ordering repair itself inserts content:"" bridge assistants
// that must survive verbatim).
func normalizeEmptyAssistantContent(deps TransformDeps, payload map[string]interface{}, modelName string) {
	messagesRaw, ok := payload["messages"]
	if !ok {
		return
	}
	messages, ok := messagesRaw.([]interface{})
	if !ok {
		return
	}
	dropped := 0
	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		role, ok := msg["role"].(string)
		if !ok || role != "assistant" {
			continue
		}
		calls, ok := msg["tool_calls"].([]interface{})
		if !ok || len(calls) == 0 {
			continue
		}
		if dropEmptyAssistantContent(msg) {
			dropped++
		}
	}
	if dropped > 0 {
		deps.log().Debug("dropped empty assistant content on tool-call turns", "count", dropped, "model", modelName)
	}
}

// dropEmptyAssistantContent is the per-message decision of
// normalizeEmptyAssistantContent: drop msg's content field when it is an
// empty string, an empty array, or null (the strict-target rejections),
// reporting whether a drop happened. Absent content never drops.
func dropEmptyAssistantContent(msg map[string]interface{}) bool {
	if _, exists := msg["content"]; !exists {
		return false
	}
	switch c := msg["content"].(type) {
	case string:
		if c == "" {
			delete(msg, "content")
			return true
		}
	case []interface{}:
		if len(c) == 0 {
			delete(msg, "content")
			return true
		}
	case nil:
		delete(msg, "content")
		return true
	}
	return false
}

// sanitizeToolSchemas normalizes every tool declaration in the payload
// (NENYA-172). It runs on the single request path, so it covers every provider
// (the adapter-level sanitization only covered Anthropic): dialect keywords,
// boolean subschemas, unresolved $refs, unsupported regexes, NUL escapes, and a
// missing root type never reach an upstream 400.
func sanitizeToolSchemas(payload map[string]interface{}) {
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
			fn["parameters"] = jsonschema.Sanitize(fn["parameters"])
			continue
		}
		// An Anthropic-shaped declaration (input_schema) survives
		// admission only on the NENYA-171 landmark-miss subset — the
		// mainline path converts native Anthropic bodies (tools included)
		// to OpenAI shape first, so this branch is the rare residue, not
		// the Messages-API mainline.
		if _, ok := tool["input_schema"]; ok {
			tool["input_schema"] = jsonschema.Sanitize(tool["input_schema"])
		}
	}
}

// ensureDeepSeekReasoningContent injects an empty reasoning_content field
// on all assistant messages that lack it. DeepSeek v4 requires all assistant
// messages to carry reasoning_content in multi-turn conversations; requests
// without it return 400 errors with "reasoning_content must be passed back".
func ensureDeepSeekReasoningContent(payload map[string]interface{}, logger *slog.Logger) {
	messagesRaw, ok := payload["messages"]
	if !ok {
		return
	}
	messages, ok := messagesRaw.([]interface{})
	if !ok {
		return
	}
	injected := 0
	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			continue
		}
		role, ok := msg["role"].(string)
		if !ok || role != "assistant" {
			continue
		}
		if _, exists := msg["reasoning_content"]; !exists {
			msg["reasoning_content"] = ""
			injected++
		}
	}
	if injected > 0 {
		logger.Debug("injected reasoning_content on assistant messages", "count", injected)
	}
}

func stripDeepSeekThinkingParams(payload map[string]interface{}, modelName string, logger *slog.Logger) {
	if !strings.HasPrefix(modelName, "deepseek") {
		return
	}
	thinking, ok := payload["thinking"]
	if !ok {
		return
	}
	tm, ok := thinking.(map[string]interface{})
	if !ok {
		return
	}
	typ, ok := tm["type"].(string)
	if !ok || typ != "enabled" {
		return
	}
	for _, key := range []string{"temperature", "top_p", "presence_penalty", "frequency_penalty"} {
		if _, has := payload[key]; has {
			delete(payload, key)
			logger.Debug("stripped param ignored in thinking mode", "param", key, "model", modelName)
		}
	}
}

// flattenContentArray flattens an OpenAI content array to plain text for a
// model whose dialect lacks content arrays. Non-text parts (images,
// attachments, foreign blocks) are unsendable for such models: they mark
// themselves with a visible "[unsendable content: <type>]" entry instead of
// dropping silently (NENYA-176).
func flattenContentArray(arr []interface{}) string {
	var parts []string
	for _, item := range arr {
		m, ok := item.(map[string]interface{})
		if !ok {
			// Non-object parts are unsendable too (NENYA-176).
			parts = append(parts, "[unsendable content: unknown]")
			continue
		}
		typ, _ := m["type"].(string)
		if typ == "text" {
			if text, ok := m["text"].(string); ok {
				parts = append(parts, text)
				continue
			}
		}
		if typ == "" {
			typ = "unknown"
		}
		parts = append(parts, "[unsendable content: "+typ+"]")
	}
	return strings.Join(parts, "\n")
}

// repairMessageOrdering validates and repairs message role ordering to comply
// with the OpenAI chat completions API spec. The valid role sequence requires
// that a "user" message never directly follows a "tool" message — there must
// be an "assistant" message in between. When this invariant is violated, an
// assistant message is inserted to bridge the gap.
//
// Returns true if any repairs were made, and the repaired messages slice.
func repairMessageOrdering(messages []interface{}) (bool, []interface{}) {
	if len(messages) < 2 {
		return false, messages
	}

	repaired := false
	sawToolSinceLastAssistant := false
	if len(messages) >= math.MaxInt-4 {
		return false, messages
	}
	out := make([]interface{}, 0, len(messages)+4)

	for _, msgRaw := range messages {
		msg, ok := msgRaw.(map[string]interface{})
		if !ok {
			out = append(out, msgRaw)
			continue
		}

		role, ok := msg["role"].(string)
		if !ok {
			out = append(out, msgRaw)
			continue
		}

		switch {
		case role == "tool":
			sawToolSinceLastAssistant = true
			out = append(out, msgRaw)

		case role == "user" && sawToolSinceLastAssistant:
			out = append(out, map[string]interface{}{"role": "assistant", "content": ""})
			out = append(out, msgRaw)
			repaired = true
			sawToolSinceLastAssistant = false

		default:
			sawToolSinceLastAssistant = false
			out = append(out, msgRaw)
		}
	}

	return repaired, out
}
