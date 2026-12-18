package proxy

import (
	"strings"

	"net/http"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/stream"
)

// exfilGuardFor builds the effective egress guard for a request: the
// per-agent override (enabled/action) applied on top of the global
// config. Returns nil when the guard is disabled for this agent — the
// zero-cost fast path for the response hot loop. Unknown agents resolve
// to the global settings.
func exfilGuardFor(gw *gateway.NenyaGateway, agentName string) *stream.ExfilGuard {
	global := gw.Config.Governance.ExfilGuard
	if global == nil {
		return nil
	}
	enabled := global.Enabled != nil && *global.Enabled
	action := global.Action
	if agent, ok := gw.Config.Agents[agentName]; ok && agent.ExfilGuard != nil {
		if agent.ExfilGuard.Enabled != nil {
			enabled = *agent.ExfilGuard.Enabled
		}
		if agent.ExfilGuard.Action != "" {
			action = agent.ExfilGuard.Action
		}
	}
	if !enabled {
		return nil
	}
	effective := *global
	effective.Enabled = &enabled
	effective.Action = action
	return stream.NewExfilGuard(effective, gw.Metrics)
}

// canaryScanHits aggregates a buffered canary scan.
type canaryScanHits struct {
	hit bool
	// reasoningHit reports that an echo appeared on a REASONING-channel
	// surface (NENYA-458): a counted detection that never blocks and
	// never scrubs — the caller records the event and logs
	// surface="reasoning" only when no actionable hit exists.
	reasoningHit bool
	// matchKind is the matcher that hit ("exact"|"normalized" — the
	// exact echo is scrubbed below, a normalized (laced) echo cannot be
	// and remains in log-mode output); feeds the detection log only.
	matchKind string
	// ack reports that a surface carried an acknowledgment cue (the
	// canary vocabulary without any echo of the token) — the heuristic
	// noise signal (NENYA-453); the caller records it once per request.
	ack bool
	// ackSurface is the first surface name that carried the cue; feeds
	// the NENYA-460 attribution log ("" when none).
	ackSurface string
	// markerEcho reports that a surface reproduced the gateway's
	// sanitize placeholder verbatim — the NENYA-460 narration signal,
	// counted regardless of the canary verdict on that surface.
	markerEcho bool
	// echoSurface is the first surface name that carried the
	// placeholder; feeds the same attribution log ("" when none).
	echoSurface string
}

// pseudonymRestoreGuardFor builds the TEXT-path egress guard for a request
// (NENYA-357): the effective exfil guard with the restore armed when
// either restore source is present — the gateway's derived declared-term
// map, or the request-scoped C050 stem map — merged when both exist; a
// hold-only guard (URL policy disabled, log action) with restore when
// pseudonymization is on but exfil is off; the plain exfil guard when both
// are absent. The tool-args channel builds its own instance via
// exfilGuardFor and must NOT carry the restore (its streamed-argument
// restore is the ArgsRestorer, NENYA-357/C030 — rewriting model-produced
// arguments in flight here would desynchronize the client's tool
// execution).
func pseudonymRestoreGuardFor(gw *gateway.NenyaGateway, agentName string, stemMap map[string]string) *stream.ExfilGuard {
	restoreMap := mergedRestoreMap(gw, stemMap)
	if len(restoreMap) == 0 {
		return exfilGuardFor(gw, agentName)
	}
	guard := exfilGuardFor(gw, agentName)
	if guard == nil {
		guard = stream.NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, gw.Metrics)
		guard.DisableURLPolicy()
	}
	guard.SetPseudonymRestore(restoreMap)
	return guard
}

// inspectCanaryTexts scans every model-produced text surface of a
// buffered response for the canary. Block action never needs the
// surfaces rewritten (the response is discarded); log action strips the
// canary occurrence from each surface in place — the exact wire form
// (the marker sentence) first, then the bare token, matching the MCP
// replay scrub: a sentence minus its token would still disclose the
// trap mechanism to an extraction attacker.
func inspectCanaryTexts(responseMap map[string]interface{}, canary pipeline.CanarResult) canaryScanHits {
	hits := canaryScanHits{}
	rewrite := func(surface, text string) string {
		// ONE classification pass per surface (NENYA-177): trip verdict
		// first, cue vocabulary only on a miss — ordered inside
		// pipeline.CanaryClassify, no second matcher run.
		tripped, kind, ackCue := pipeline.CanaryClassify(canary.Token, text)
		// NENYA-460: the sanitize-placeholder narration is a separate
		// case-sensitive Contains over the SAME surface text (no second
		// canary matcher run), counted regardless of the canary verdict;
		// armed canary only (D3 — the signal rides the armed watcher;
		// callers gate on Token != "" and this leg re-checks so a direct
		// unarmed call stays inert).
		if canary.Token != "" && pipeline.NarratesSanitizeMarker(text) {
			hits.markerEcho = true
			if hits.echoSurface == "" {
				hits.echoSurface = surface
			}
		}
		if !tripped {
			if ackCue {
				hits.ack = true
				if hits.ackSurface == "" {
					hits.ackSurface = surface
				}
			}
			return text
		}
		// NENYA-458: the reasoning channel is a counted detection that
		// never blocks and never scrubs — rewriting is trip-bound and a
		// reasoning-only detection never trips. The response proceeds
		// in BOTH actions; the caller records the event and logs
		// surface="reasoning" when no actionable hit exists.
		switch surface {
		case "reasoning_content", "thinking", "summary":
			hits.reasoningHit = true
			if hits.matchKind != "exact" {
				hits.matchKind = kind
			}
			return text
		}
		hits.hit = true
		// Prefer the exact classification for the log; a response can
		// mix surfaces (one exact echo, one laced). Scrubbing below is
		// exact-only, so a laced echo SURVIVES in log-mode output (block
		// mode discards the response) — documented limitation.
		if hits.matchKind != "exact" {
			hits.matchKind = kind
		}
		scrubbed := text
		if canary.Marker != "" {
			scrubbed = strings.ReplaceAll(scrubbed, canary.Marker, "")
		}
		return strings.ReplaceAll(scrubbed, canary.Token, "")
	}
	walkResponseTextSurface(responseMap, rewrite)
	return hits
}

// inspectIdentityTexts scans every model-produced text surface for the
// request's cataloged identity markers (aff26600). strip action rewrites
// the surfaces in place; log action leaves them untouched.
func inspectIdentityTexts(responseMap map[string]interface{}, markers []string, action string) (tripped, changed bool) {
	rewrite := func(surface string) string {
		if !pipeline.IdentityMarkersTripped(markers, surface) {
			return surface
		}
		tripped = true
		if action == config.IdentityActionStrip {
			stripped, _ := pipeline.StripIdentityMarkers(surface, markers)
			changed = true
			return stripped
		}
		return surface
	}
	walkResponseText(responseMap, rewrite)
	return tripped, changed
}

// bufferedIdentityScan screens the response surfaces for the request's
// cataloged identity markers (aff26600). strip action rewrites the
// surfaces in place; log action counts only.
func (p *Proxy) bufferedIdentityScan(gw *gateway.NenyaGateway, responseMap map[string]interface{}, markers []string, action, agentName, model string) {
	if len(markers) == 0 {
		return
	}
	tripped, _ := inspectIdentityTexts(responseMap, markers, action)
	if !tripped {
		return
	}
	gw.Metrics.RecordIdentityDisclosure(action)
	gw.Logger.Warn("identity disclosure detected in buffered output",
		"agent", agentName, "model", model, "channel", "buffered", "action", action)
}

// responseExfilHits is the aggregated outcome of inspecting every text
// surface of a non-streaming response.
type responseExfilHits struct {
	blocked bool
	// fired reports whether the guard flagged anything, including
	// log-action violations that pass through untouched (reason set on
	// a Pass action). Used as an egress-screen trigger.
	fired  bool
	reason string
	// rewrote reports whether any surface's content actually changed
	// (a strip splice) — the caller decides whether re-encoding the
	// body is required (NENYA-346 uses it to keep unrewritten bodies
	// byte-verbatim).
	rewrote bool
}

// inspectResponseTexts runs the guard over every text surface of a
// response body (OpenAI choices[].message.content in string or
// content-array form, and Anthropic content[] text blocks), mutating
// stripped surfaces in place.
func inspectResponseTexts(guard *stream.ExfilGuard, responseMap map[string]interface{}) responseExfilHits {
	hits := responseExfilHits{}
	rewrite := func(surface string) string {
		cleaned, action, reason := guard.InspectFull(surface)
		switch action {
		case stream.ActionBlock:
			hits.blocked = true
			hits.fired = true
			if hits.reason == "" {
				hits.reason = reason
			}
		case stream.ActionRedact:
			hits.fired = true
			if hits.reason == "" {
				hits.reason = reason
			}
		default:
			// Log action: the violation reason is reported on a Pass.
			if reason != "" {
				hits.fired = true
			}
		}
		if cleaned != surface {
			hits.rewrote = true
		}
		return cleaned
	}

	walkResponseText(responseMap, rewrite)
	return hits
}

// stripInvisibleTexts runs the outbound invisible-text guard over every
// text surface of a buffered response body (NENYA-351), mutating
// stripped surfaces in place. Strip mode rewrites; log mode counts only.
func stripInvisibleTexts(guard *stream.InvisibleGuard, responseMap map[string]interface{}) {
	rewrite := func(surface string) string {
		stripped, _ := guard.Apply(surface)
		return stripped
	}
	walkResponseText(responseMap, rewrite)
}

// collectResponseTexts concatenates the model-produced text surfaces of
// a response body (post deterministic rewrites) for the egress screen,
// skipping surfaces once maxBytes have been collected (the walk may
// overshoot by at most one surface; the Judge caps the excerpt again).
func collectResponseTexts(responseMap map[string]interface{}, maxBytes int) string {
	var b strings.Builder
	walkResponseText(responseMap, func(surface string) string {
		if b.Len() > maxBytes {
			return surface
		}
		b.WriteString(surface)
		b.WriteByte('\n')
		return surface
	})
	return b.String()
}

// walkResponseText visits every model-produced text surface in a
// response body, applying fn and storing its result back in place.
// Covered: OpenAI choices[].message.content (string or content array),
// message.reasoning_content, message.tool_calls[].function.arguments;
// Anthropic content[] text and thinking blocks; Responses output[] items
// (walkResponsesOutput — NENYA-346). Anthropic tool_use input objects and
// Responses function_call_output items are structured JSON / tool output,
// not model prose — excluded (documented).
func walkResponseText(responseMap map[string]interface{}, fn func(string) string) {
	walkResponseTextSurface(responseMap, func(_ string, text string) string { return fn(text) })
}

// walkResponseTextSurface is walkResponseText with the visited surface's
// field label passed through ("content", "reasoning_content", "thinking",
// "text", "refusal", "arguments", "summary") — the canary policy splits
// the reasoning channel from visible text (NENYA-458). Coverage is
// identical to walkResponseText; only the buffered canary scan consumes
// the label today.
func walkResponseTextSurface(responseMap map[string]interface{}, fn func(surface, text string) string) {
	if responseMap == nil {
		return
	}
	// OpenAI shape: choices[].message.*.
	if choices, ok := responseMap["choices"].([]interface{}); ok {
		for _, c := range choices {
			choice, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			walkOpenAIMessage(choice, fn)
		}
	}
	// Anthropic shape: content[] blocks.
	if blocks, ok := responseMap["content"].([]interface{}); ok {
		for _, b := range blocks {
			block, ok := b.(map[string]interface{})
			if !ok {
				continue
			}
			switch block["type"] {
			case "text":
				if text, ok := block["text"].(string); ok {
					block["text"] = fn("text", text)
				}
			case "thinking":
				if text, ok := block["thinking"].(string); ok {
					block["thinking"] = fn("thinking", text)
				}
			}
		}
	}
	// Responses shape: output[] items (NENYA-346).
	walkResponsesOutput(responseMap, fn)
}

// walkResponsesOutput applies fn to the model-text surfaces of a response
// body's Responses output[] items (NENYA-346): function_call arguments,
// message content[] parts (output_text text, refusal) plus the item-level
// refusal, and reasoning summary[] text. function_call_output items carry
// TOOL output (untrusted content, not model text) and stay excluded,
// matching the chat walker's treatment of tool results.
func walkResponsesOutput(responseMap map[string]interface{}, fn func(surface, text string) string) {
	items, ok := responseMap["output"].([]interface{})
	if !ok {
		return
	}
	for _, raw := range items {
		item, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		switch item["type"] {
		case "function_call":
			if args, ok := item["arguments"].(string); ok {
				item["arguments"] = fn("arguments", args)
			}
		case "message":
			walkResponsesContentParts(item["content"], fn)
			if refusal, ok := item["refusal"].(string); ok {
				item["refusal"] = fn("refusal", refusal)
			}
		case "reasoning":
			walkResponsesSummaryParts(item["summary"], fn)
		}
	}
}

// walkResponsesContentParts applies fn to the model-text fields of a
// Responses message item's content[] parts: output_text text and refusal.
func walkResponsesContentParts(content interface{}, fn func(surface, text string) string) {
	parts, ok := content.([]interface{})
	if !ok {
		return
	}
	for _, raw := range parts {
		part, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		switch part["type"] {
		case "output_text":
			if text, ok := part["text"].(string); ok {
				part["text"] = fn("text", text)
			}
		case "refusal":
			if refusal, ok := part["refusal"].(string); ok {
				part["refusal"] = fn("refusal", refusal)
			}
		}
	}
}

// walkResponsesSummaryParts applies fn to the text of a Responses reasoning
// item's summary[] parts (summary_text) — the reasoning channel.
func walkResponsesSummaryParts(summary interface{}, fn func(surface, text string) string) {
	parts, ok := summary.([]interface{})
	if !ok {
		return
	}
	for _, raw := range parts {
		part, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		if part["type"] == "summary_text" {
			if text, ok := part["text"].(string); ok {
				part["text"] = fn("summary", text)
			}
		}
	}
}

// walkOpenAIMessage applies fn to every model-produced text surface of
// one OpenAI choice: message.content, reasoning_content, and tool-call
// argument strings.
func walkOpenAIMessage(choice map[string]interface{}, fn func(surface, text string) string) {
	msg, ok := choice["message"].(map[string]interface{})
	if !ok {
		return
	}
	msg["content"] = walkContentSurface(msg["content"], "content", fn)
	if reasoning, isStr := msg["reasoning_content"].(string); isStr {
		msg["reasoning_content"] = fn("reasoning_content", reasoning)
	}
	toolCalls, ok := msg["tool_calls"].([]interface{})
	if !ok {
		return
	}
	for _, tc := range toolCalls {
		call, ok := tc.(map[string]interface{})
		if !ok {
			continue
		}
		fnObj, ok := call["function"].(map[string]interface{})
		if !ok {
			continue
		}
		if args, ok := fnObj["arguments"].(string); ok {
			fnObj["arguments"] = fn("arguments", args)
		}
	}
}

// walkContentSurface handles a single content field: plain string (the
// given surface label) or OpenAI content-array (text parts only; other
// part types untouched).
func walkContentSurface(content interface{}, surface string, fn func(surface, text string) string) interface{} {
	switch v := content.(type) {
	case string:
		return fn(surface, v)
	case []interface{}:
		for _, p := range v {
			part, ok := p.(map[string]interface{})
			if !ok || part["type"] != "text" {
				continue
			}
			if text, ok := part["text"].(string); ok {
				part["text"] = fn("text", text)
			}
		}
		return content
	default:
		return content
	}
}

// handleExfilBlock writes the structured block response for a
// non-streaming reply: 403 with error_kind=exfil_blocked.
func (p *Proxy) handleExfilBlock(gw *gateway.NenyaGateway, w http.ResponseWriter, model, reason string) {
	gw.Logger.Warn("response blocked by exfil guard",
		"model", model, "reason", reason)
	writeStructuredError(w, http.StatusForbidden, infra.ErrorKindExfil,
		"response blocked by data-exfiltration policy")
}
