package stream

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/nenya/internal/util"
)

// IsStreamErrorPayload reports whether a parsed SSE data payload represents an
// upstream error event rather than a content chunk. It recognizes:
//   - OpenAI-style payloads with a top-level "error" key;
//   - Anthropic-style payloads with "type":"error";
//   - flat payloads whose top-level "type" ends with "_error" (e.g.
//     "server_error", "overloaded_error", "api_error").
//
// Content chunks (choices/candidates/message_*/content_block_* deltas) never
// match these shapes, so they are never misclassified.
func IsStreamErrorPayload(parsed map[string]any) bool {
	if parsed == nil {
		return false
	}
	if v, hasError := parsed["error"]; hasError && v != nil {
		return true
	}
	if t, ok := parsed["type"]; ok {
		if s, ok := t.(string); ok {
			if s == "error" || strings.HasSuffix(s, "_error") {
				return true
			}
		}
	}
	return false
}

// rejectionText concatenates the fields an upstream uses to report a failure —
// message, type, code, detail and status, at the top level or nested under
// "error". Numeric values (Gemini carries a numeric error "code"; parse paths
// yield float64 or json.Number) render into the text so classifiers and logs
// see the full failure description (NENYA-480). Content fields (choices,
// candidates, delta, text) are never inspected: a model that quotes "the
// server is overloaded" in its answer is not a rejection. Known gap
// (accepted): an OpenAI Responses "response.failed" event carries its failure
// under "response".*, which is not read here, so a policy-worded one is
// charged as a regular rejection (conservative).
func rejectionText(parsed map[string]any) string {
	var b strings.Builder
	appendFields := func(m map[string]any) {
		// "detail" covers FastAPI-style rejections; "status" carries the
		// Gemini availability enum (NENYA-480).
		for _, key := range []string{"message", "type", "code", "detail", "status"} {
			switch v := m[key].(type) {
			case string:
				if v == "" {
					continue
				}
				b.WriteString(v)
				b.WriteByte(' ')
			case float64:
				b.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
				b.WriteByte(' ')
			case json.Number:
				b.WriteString(v.String())
				b.WriteByte(' ')
			}
		}
	}
	appendFields(parsed)
	if errObj, ok := parsed["error"].(map[string]any); ok {
		appendFields(errObj)
	}
	return b.String()
}

// geminiAvailabilityStatuses are the Gemini error "status" enum spellings
// that mark the availability/capacity class (NENYA-480): UNAVAILABLE (HTTP
// 503 semantics) and RESOURCE_EXHAUSTED (HTTP 429 semantics — Gemini also
// uses it for overloaded models). Matched structurally on the status field,
// never on prose, so wording like "unavailable in your region" stays out of
// the capacity class; bare numeric codes render into the text but do not
// classify (quota semantics vary too much without the enum). Accepted gap:
// space variants ("resource exhausted") do not match — only the wire enum's
// underscore spelling does.
var geminiAvailabilityStatuses = map[string]bool{
	"unavailable":        true,
	"resource_exhausted": true,
}

// IsCapacityRejection reports whether a parsed upstream payload reports a
// capacity/overload failure that is not shaped as an error envelope
// (NENYA-168) — e.g. {"message":"model is at capacity"} with no "error" key and
// no "_error" type. It shares the overload phrase list with the circuit
// breaker's capacity class, so a rejection the breaker treats as overload also
// releases the NENYA-45 bootstrap buffer for failover.
func IsCapacityRejection(parsed map[string]any) bool {
	if parsed == nil {
		return false
	}
	// Gemini availability enum (NENYA-480), read structurally at both the
	// top level and under "error". No error-shape gate is deliberate: this
	// function exists for non-envelope frames (NENYA-168) and both
	// consumers call it shape-free as an OR-clause beside the shape
	// checks.
	for _, m := range []map[string]any{parsed, errObject(parsed)} {
		if s, ok := m["status"].(string); ok && geminiAvailabilityStatuses[strings.ToLower(strings.TrimSpace(s))] {
			return true
		}
	}
	return util.IsOverloadMessage(rejectionText(parsed))
}

// errObject returns the payload's nested "error" object, or nil.
func errObject(parsed map[string]any) map[string]any {
	obj, _ := parsed["error"].(map[string]any)
	return obj
}

// IsResponseFailedEvent reports whether a parsed payload is the OpenAI Responses
// API's terminal failure event. Shared by the bootstrap head probe and the
// buffered MCP replay path (NENYA-153), so both treat the same frame as a
// rejection.
func IsResponseFailedEvent(parsed map[string]any) bool {
	if parsed == nil {
		return false
	}
	t, _ := parsed["type"].(string)
	return t == "response.failed"
}
