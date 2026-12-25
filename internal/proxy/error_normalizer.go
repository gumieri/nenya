package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/stream"
)

const (
	maxErrorBodySize = 64 * 1024 // 64KB limit for error bodies
	maxParamLength   = 256       // 256 char limit for param/code fields
)

// ErrorType represents the type of error that occurred during request processing.
// Maps to upstream provider error types (provider_error, rate_limit_error, etc.).
// The type and its wire spellings are single-sourced in internal/infra
// (NENYA-315); these aliases keep the package-local names compiling.
type ErrorType = infra.ErrorType

const (
	ErrorTypeProvider           = infra.ErrorTypeProvider
	ErrorTypeRateLimit          = infra.ErrorTypeRateLimit
	ErrorTypeQuotaExhausted     = infra.ErrorTypeQuotaExhausted
	ErrorTypeInvalidRequest     = infra.ErrorTypeInvalidRequest
	ErrorTypeUserRequestTimeout = infra.ErrorTypeUserRequestTimeout
	ErrorTypeAuthentication     = infra.ErrorTypeAuthentication
	ErrorTypeNotFound           = infra.ErrorTypeNotFound
	ErrorTypePolicyRefusal      = infra.ErrorTypePolicyRefusal
	ErrorTypeGateway            = infra.ErrorTypeGateway
	ErrorTypeBouncer            = infra.ErrorTypeBouncer
)

// GatewayError represents an error that occurred in the gateway, with structured
// fields for logging, client responses, and debugging. The Err field contains
// the original error for debugging (not exposed to clients).
type GatewayError struct {
	Type       ErrorType `json:"type"`
	Message    string    `json:"message"`
	StatusCode int       `json:"status_code"`
	Provider   string    `json:"provider,omitempty"`
	Param      *string   `json:"param,omitempty"`
	Code       *string   `json:"code,omitempty"`
	// Original error for debugging (not exposed to clients)
	Err error `json:"-"`
}

// OpenAIErrorEnvelope is the OpenAI-compatible response envelope for errors.
// Clients expect errors in this format for OpenAI wire format.
type OpenAIErrorEnvelope struct {
	Error OpenAIErrorObject `json:"error"`
	// TargetsFailed/TargetsSkipped carry the failover attribution ledger on
	// exhaustion errors (88839603): dispatched-and-failed targets with their
	// failure class, and guard-skipped targets (never dispatched) with their
	// skip reason. Additive and omitempty — responses without a ledger are
	// byte-identical to the pre-88839603 wire.
	TargetsFailed  []failoverEvent `json:"targets_failed,omitempty"`
	TargetsSkipped []failoverEvent `json:"targets_skipped,omitempty"`
}

// OpenAIErrorObject is the public error object exposed to clients in OpenAI format.
// Contains type, message, optional param, code, and optional error_kind fields.
type OpenAIErrorObject struct {
	Type      ErrorType       `json:"type"`
	Message   string          `json:"message"`
	Param     *string         `json:"param,omitempty"`
	Code      *string         `json:"code,omitempty"`
	ErrorKind infra.ErrorKind `json:"error_kind,omitempty"`
}

// WithParam sets the param field and returns the error
func (e *GatewayError) WithParam(param string) *GatewayError {
	if len(param) > maxParamLength {
		param = param[:maxParamLength]
	}
	e.Param = &param
	return e
}

// WithCode sets the code field and returns the error
func (e *GatewayError) WithCode(code string) *GatewayError {
	if len(code) > maxParamLength {
		code = code[:maxParamLength]
	}
	e.Code = &code
	return e
}

// NewProviderError creates a new provider error
func NewProviderError(provider string, statusCode int, message string, err error) *GatewayError {
	return &GatewayError{
		Type:       ErrorTypeProvider,
		Message:    message,
		StatusCode: statusCode,
		Provider:   provider,
		Err:        err,
	}
}

// NewNotFoundError creates a new not found error
func NewNotFoundError(message string) *GatewayError {
	return &GatewayError{
		Type:       ErrorTypeNotFound,
		Message:    message,
		StatusCode: http.StatusNotFound,
	}
}

// ParseProviderError converts a raw HTTP error response from an upstream provider into a GatewayError
func ParseProviderError(provider string, statusCode int, body []byte, originalErr error) *GatewayError {
	message := string(body)
	if len(body) > maxErrorBodySize {
		message = string(body[:maxErrorBodySize]) + "... (truncated)"
	}
	errorResponse := parseProviderErrorBody(body)
	if errorResponse.Message != "" {
		if len(errorResponse.Message) > maxErrorBodySize {
			errorResponse.Message = errorResponse.Message[:maxErrorBodySize] + "... (truncated)"
		}
		message = errorResponse.Message
	}

	var gatewayErr *GatewayError
	switch {
	case statusCode == http.StatusUnauthorized:
		gatewayErr = &GatewayError{
			Type:       ErrorTypeAuthentication,
			Message:    message,
			StatusCode: http.StatusUnauthorized,
			Provider:   provider,
			Err:        originalErr,
		}
	case statusCode == http.StatusForbidden:
		gatewayErr = &GatewayError{
			Type:       ErrorTypeAuthentication,
			Message:    message,
			StatusCode: http.StatusForbidden,
			Provider:   provider,
			Err:        originalErr,
		}
	case statusCode == http.StatusTooManyRequests:
		gatewayErr = &GatewayError{
			Type:       ErrorTypeRateLimit,
			Message:    message,
			StatusCode: http.StatusTooManyRequests,
			Provider:   provider,
			Err:        originalErr,
		}
	case statusCode == http.StatusRequestTimeout:
		// NENYA-488: an upstream 408 means the request was delivered too
		// slowly — the client's pacing fault, not provider health. A
		// same-target repeat is deterministic, so it neither retries nor
		// fails over; the error surfaces to the client verbatim.
		gatewayErr = &GatewayError{
			Type:       ErrorTypeUserRequestTimeout,
			Message:    message,
			StatusCode: http.StatusRequestTimeout,
			Provider:   provider,
			Err:        originalErr,
		}
	case statusCode == http.StatusNotFound:
		gatewayErr = NewNotFoundError(message)
		gatewayErr.Provider = provider
		gatewayErr.Err = originalErr
	case statusCode >= 400 && statusCode < 500:
		gatewayErr = newClientClassError(provider, statusCode, message, errorResponse, originalErr)
	case statusCode >= 500:
		gatewayErr = NewProviderError(provider, statusCode, message, originalErr)
	default:
		gatewayErr = NewProviderError(provider, http.StatusBadGateway, message, originalErr)
	}

	if errorResponse.Param != "" {
		gatewayErr = gatewayErr.WithParam(errorResponse.Param)
	}
	if errorResponse.Code != "" {
		gatewayErr = gatewayErr.WithCode(errorResponse.Code)
	}
	return gatewayErr
}

// newClientClassError builds the GatewayError for a non-auth, non-429,
// non-404 4xx: a content-policy/safeguard rejection (NENYA-191) surfaces as
// policy_refusal — request-scoped, never a provider fault, failover-eligible —
// and everything else as invalid_request.
func newClientClassError(provider string, statusCode int, message string, details providerErrorDetails, originalErr error) *GatewayError {
	isPolicy := stream.IsPolicyRefusalText(details.Code) ||
		stream.IsPolicyRefusalText(details.Type) ||
		stream.IsPolicyRefusalText(details.Message) ||
		stream.IsPolicyRefusalText(message)
	if !isPolicy {
		gatewayErr := &GatewayError{
			Type:       ErrorTypeInvalidRequest,
			Message:    message,
			StatusCode: statusCode,
			Err:        originalErr,
			Provider:   provider,
		}
		return gatewayErr
	}
	return &GatewayError{
		Type:       ErrorTypePolicyRefusal,
		Message:    message,
		StatusCode: statusCode,
		Provider:   provider,
		Err:        originalErr,
	}
}

// providerErrorDetails holds parsed error fields
type providerErrorDetails struct {
	Message string
	Param   string
	Code    string
	Type    string
}

// parseProviderErrorBody extracts error details from a provider response body
func parseProviderErrorBody(body []byte) providerErrorDetails {
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil || len(payload.Error) == 0 {
		return providerErrorDetails{}
	}
	if message := jsonString(payload.Error); message != "" {
		return providerErrorDetails{Message: message}
	}
	var errorFields map[string]json.RawMessage
	if err := json.Unmarshal(payload.Error, &errorFields); err != nil {
		return providerErrorDetails{}
	}
	details := providerErrorDetails{
		Message: jsonString(errorFields["message"]),
		Param:   jsonString(errorFields["param"]),
		Code:    jsonScalarString(errorFields["code"]),
		Type:    jsonString(errorFields["type"]),
	}
	if raw := providerErrorMetadataRaw(errorFields["metadata"]); shouldPreferProviderRaw(details.Message, raw) {
		details.Message = raw
	}
	return details
}

// shouldPreferProviderRaw handles OpenRouter wrapper errors: OpenRouter can
// return a generic "Provider returned ..." message while placing the useful
// upstream provider detail in metadata.raw.
func shouldPreferProviderRaw(message, raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return false
	}
	normalizedMessage := strings.ToLower(strings.TrimSpace(message))
	if normalizedMessage == "" || strings.HasPrefix(normalizedMessage, "provider returned") {
		return true
	}
	return false
}

// providerErrorMetadataRaw extracts the raw metadata field from an OpenRouter-wrapped error
func providerErrorMetadataRaw(raw json.RawMessage) string {
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(raw, &metadata); err != nil {
		return ""
	}
	return jsonString(metadata["raw"])
}

// jsonString extracts a string value from JSON raw bytes
func jsonString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// jsonScalarString extracts a string or number value from JSON raw bytes
func jsonScalarString(raw json.RawMessage) string {
	if v := jsonString(raw); v != "" {
		return v
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var number json.Number
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&number); err != nil {
		return ""
	}
	return number.String()
}

// networkErrorFinishReasons are the finish_reason spellings upstreams use to
// signal that a generation terminated because of a network failure rather
// than completing (observed: "network_error", "network-error", "network
// error"). Matching is case-insensitive on the trimmed value.
var networkErrorFinishReasons = []string{
	"network_error",
	"network-error",
	"network error",
}

// isNetworkErrorFinishReason reports whether reason is a network-failure
// finish_reason variant.
func isNetworkErrorFinishReason(reason string) bool {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	for _, variant := range networkErrorFinishReasons {
		if normalized == variant {
			return true
		}
	}
	return false
}

// terminalNetworkErrorReason returns the first network-failure finish_reason
// found in a completion body — OpenAI-shaped (choices[].finish_reason) or
// Anthropic-shaped (top-level stop_reason) — or "" when the body carries no
// such terminal. The policy is all-or-nothing: one network-failure choice
// voids the entire multi-choice completion, which is then treated as a failed
// upstream attempt instead of being relayed as a successful response.
func terminalNetworkErrorReason(responseMap map[string]interface{}) string {
	if reason, ok := responseMap["stop_reason"].(string); ok && isNetworkErrorFinishReason(reason) {
		return reason
	}
	choicesRaw, ok := responseMap["choices"].([]interface{})
	if !ok {
		return ""
	}
	for _, choiceRaw := range choicesRaw {
		choice, ok := choiceRaw.(map[string]interface{})
		if !ok {
			continue
		}
		reason, _ := choice["finish_reason"].(string)
		if isNetworkErrorFinishReason(reason) {
			return reason
		}
	}
	return ""
}

// forbiddenFinishReasons are terminal outcomes whose streams must never be
// cached (NENYA-27): network-failure finish/stop reasons, plus every policy
// refusal class from stream.IsRefusalStopReasonName (NENYA-191) — the two
// gates share one reason list so a refusal that fails over or terminates can
// never be cached. Values are compared decoded-and-trimmed; providers and
// transformers emit these as lowercase enums.
var forbiddenFinishReasons = map[string]bool{
	"network_error": true,
	"network-error": true,
	"network error": true,
}

// forbiddenFinishReason reports whether a decoded finish/stop reason must
// block the cache write.
func forbiddenFinishReason(reason string) bool {
	reason = strings.TrimSpace(strings.ToLower(reason))
	return forbiddenFinishReasons[reason] || stream.IsRefusalStopReasonName(reason)
}

// capturedStreamHasRefusalOrFilter decodes the captured transformed SSE data
// lines and reports refusal/content_filter terminal outcomes, replacing the
// previous serialized-JSON substring match that false-positived on user
// content merely containing the words. Checks OpenAI finish_reason, refusal
// deltas, and Anthropic stop_reason shapes.
// capturedStreamHasResumableTerminal reports whether the captured stream's
// terminal events carry a resumable stop reason (Anthropic pause_turn,
// NENYA-174): the upstream expects a resume, so the capture is not a
// complete answer and must never be cached as one.
func capturedStreamHasResumableTerminal(captured []byte) bool {
	for _, raw := range bytes.Split(captured, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		var payload []byte
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			payload = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		case len(line) > 0 && line[0] == '{':
			payload = line
		default:
			continue
		}
		if len(payload) == 0 || payload[0] != '{' || stream.IsDonePayload(payload) {
			continue
		}
		var parsed struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			} `json:"choices"`
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
			StopReason string `json:"stop_reason"`
		}
		if json.Unmarshal(payload, &parsed) != nil {
			continue
		}
		for _, ch := range parsed.Choices {
			if stream.IsResumableStopReasonName(ch.FinishReason) || stream.IsResumableStopReasonName(ch.Delta.StopReason) {
				return true
			}
		}
		if stream.IsResumableStopReasonName(parsed.Delta.StopReason) || stream.IsResumableStopReasonName(parsed.StopReason) {
			return true
		}
	}
	return false
}

// capturedStreamHasRefusalOrFilter reports whether the captured stream's
// terminal events name a refusal or content-filter outcome (decoded from the
// terminal events, NENYA-27 — not substring-matched).
func capturedStreamHasRefusalOrFilter(captured []byte) bool {
	for _, raw := range bytes.Split(captured, []byte{'\n'}) {
		line := bytes.TrimSpace(raw)
		var payload []byte
		switch {
		case bytes.HasPrefix(line, []byte("data:")):
			payload = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		case len(line) > 0 && line[0] == '{':
			// Bare JSON line (sseDataLine convention: some upstreams emit
			// raw JSON bodies under Content-Type: text/event-stream).
			payload = line
		default:
			continue
		}
		if len(payload) == 0 || payload[0] != '{' || stream.IsDonePayload(payload) {
			continue
		}
		var parsed struct {
			Choices []struct {
				FinishReason string `json:"finish_reason"`
				Delta        struct {
					Refusal    string `json:"refusal"`
					StopReason string `json:"stop_reason"`
				} `json:"delta"`
			} `json:"choices"`
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		if json.Unmarshal(payload, &parsed) != nil {
			continue
		}
		for _, ch := range parsed.Choices {
			if forbiddenFinishReason(ch.FinishReason) {
				return true
			}
			if ch.Delta.Refusal != "" {
				return true
			}
			if forbiddenFinishReason(ch.Delta.StopReason) {
				return true
			}
		}
		if forbiddenFinishReason(parsed.Delta.StopReason) {
			// Anthropic message_delta shape: {"type":"message_delta","delta":{"stop_reason":...}}
			return true
		}
	}
	return false
}

// capturedStreamHasNetworkErrorFinish reports whether a captured transformed
// SSE buffer contains a network-failure finish_reason or stop_reason. The
// buffer is lowercased first so case variants cannot defeat the match.
// Conservative substring matching (same style as the refusal check): false
// positives (user content echoing the literal JSON) cost only a cache miss.
func capturedStreamHasNetworkErrorFinish(captured []byte) bool {
	lower := bytes.ToLower(captured)
	for _, needle := range []string{
		`"finish_reason":"network_error"`,
		`"finish_reason": "network_error"`,
		`"finish_reason":"network-error"`,
		`"finish_reason": "network-error"`,
		`"finish_reason":"network error"`,
		`"finish_reason": "network error"`,
		`"stop_reason":"network_error"`,
		`"stop_reason": "network_error"`,
		`"stop_reason":"network-error"`,
		`"stop_reason": "network-error"`,
	} {
		if bytes.Contains(lower, []byte(needle)) {
			return true
		}
	}
	return false
}

// embeddedProviderError reports whether an HTTP-200 completion body is
// actually an error object — a top-level "error" key carrying a non-empty
// message, either an Ollama-style string or an OpenAI/Anthropic-style object.
// Returns the parsed details and true when the body is error-shaped. A
// missing, null, or empty "error" field is not an error (some providers emit
// "error": null on success).
func embeddedProviderError(body map[string]interface{}) (providerErrorDetails, bool) {
	if body == nil {
		return providerErrorDetails{}, false
	}
	raw, ok := body["error"]
	if !ok || raw == nil {
		return providerErrorDetails{}, false
	}
	switch errVal := raw.(type) {
	case string:
		if strings.TrimSpace(errVal) == "" {
			return providerErrorDetails{}, false
		}
		return providerErrorDetails{Message: errVal}, true
	case map[string]interface{}:
		message, _ := errVal["message"].(string)
		if strings.TrimSpace(message) == "" {
			// Use the raw JSON value as the message so structural errors
			// still surface instead of being silently relayed.
			if len(errVal) == 0 {
				return providerErrorDetails{}, false
			}
			if code, _ := errVal["code"].(string); code != "" {
				return providerErrorDetails{Message: code, Code: code}, true
			}
			return providerErrorDetails{Message: fmt.Sprintf("%v", errVal)}, true
		}
		details := providerErrorDetails{Message: message}
		if code, _ := errVal["code"].(string); code != "" {
			details.Code = code
		}
		return details, true
	case []interface{}:
		if len(errVal) == 0 {
			return providerErrorDetails{}, false
		}
		return providerErrorDetails{Message: fmt.Sprintf("%v", errVal)}, true
	default:
		// Numbers/booleans/arrays in the error field: non-standard, but
		// clearly not a completion — surface them rather than relaying.
		return providerErrorDetails{Message: fmt.Sprintf("%v", raw)}, true
	}
}

// capturedStreamEndsWithErrorObject reports whether a captured transformed
// SSE buffer ENDS on an error frame: the last non-empty line must be a
// `data:` line carrying a JSON payload classified by
// stream.IsStreamErrorPayload (top-level "error" key, "type":"error", or a
// flat "type":"*_error"). A [DONE] terminator means the upstream considers
// the stream a completion. A mid-stream error object superseded by later
// completion events does not match — only a stream whose terminal event is
// the error counts, since that is what the client actually received.
// Limitation: genuinely multi-line `data:` frames (rare) fragment the
// terminal-line parse and are not classified.
func capturedStreamEndsWithErrorObject(captured []byte) bool {
	trimmed := bytes.TrimSpace(captured)
	if len(trimmed) == 0 {
		return false
	}
	// Last non-empty line only (no slice allocations).
	idx := bytes.LastIndexByte(trimmed, '\n')
	line := bytes.TrimSpace(trimmed[idx+1:])
	if !bytes.HasPrefix(line, []byte("data:")) {
		return false
	}
	if bytes.Equal(bytes.TrimSpace(line), []byte("data: [DONE]")) {
		return false
	}
	payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
	if len(payload) == 0 || payload[0] != '{' {
		return false
	}
	var parsed map[string]any
	if json.Unmarshal(payload, &parsed) != nil {
		return false
	}
	return stream.IsStreamErrorPayload(parsed)
}

// writeGatewayError writes an OpenAI-compatible JSON error response to the
// client with the appropriate Content-Type header and the structured
// error_kind field (§6 contract: all error responses carry error_kind).
func writeGatewayError(w http.ResponseWriter, statusCode int, errType ErrorType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(OpenAIErrorEnvelope{
		Error: OpenAIErrorObject{
			Type:      errType,
			Message:   message,
			ErrorKind: mapErrorKind(errType),
		},
	})
}

// mapErrorKind converts ErrorType to ErrorKind for error_kind field.
func mapErrorKind(errType ErrorType) infra.ErrorKind {
	switch errType {
	case ErrorTypeAuthentication:
		return infra.ErrorKindAuthFailed
	case ErrorTypeRateLimit:
		return infra.ErrorKindRateLimited
	case ErrorTypeQuotaExhausted:
		return infra.ErrorKindQuotaExhausted
	case ErrorTypeProvider:
		return infra.ErrorKindProviderError
	case ErrorTypeUserRequestTimeout:
		return infra.ErrorKindUserRequestTimeout
	case ErrorTypeGateway:
		return infra.ErrorKindNetworkError
	case ErrorTypeBouncer:
		return infra.ErrorKindBouncerError
	case ErrorTypeNotFound:
		return infra.ErrorKindModelNotFound
	case ErrorTypeInvalidRequest:
		return infra.ErrorKindInvalidRequest
	case ErrorTypePolicyRefusal:
		return infra.ErrorKindPolicyRefusal
	default:
		return infra.ErrorKindInternal
	}
}

// writeGatewayErrorLedger is writeGatewayError with the failover attribution
// ledger (88839603): the exhaustion 503 names targets_failed distinctly from
// targets_skipped. Both arrays are omitted when empty.
func writeGatewayErrorLedger(w http.ResponseWriter, statusCode int, errType ErrorType, message string, failed, skipped []failoverEvent) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(OpenAIErrorEnvelope{
		Error:          OpenAIErrorObject{Type: errType, Message: message, ErrorKind: mapErrorKind(errType)},
		TargetsFailed:  failed,
		TargetsSkipped: skipped,
	})
}

// writeGatewayStreamError writes an OpenAI-compatible error as an SSE event
// followed by [DONE]. Use this for streaming requests that fail before headers
// are written, so the client receives a properly terminated SSE stream.
// Contract (NENYA-155): call sites must run before any client-visible bytes —
// a mid-stream terminal must instead go through a writer that re-arms the
// client-stall deadline (writeSSEError/writeStallSSE/writeBlockedSSEPayload),
// otherwise the deadline left armed by the last streamed chunk drops it.
// NENYA-434: the structured error_kind rides at the payload's TOP level,
// joining NENYA-406's in-band terminal convention (the reader's injected
// gateway_error frames and the stall/timeout frames carry it there — one
// shape for clients that classify terminals programmatically). The nested
// error.error_kind stays: it is the shipped shape existing clients read;
// the hoist is additive.
func writeGatewayStreamError(w http.ResponseWriter, statusCode int, errType ErrorType, message string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(statusCode)
	errPayload := map[string]any{
		"error_kind": string(mapErrorKind(errType)),
		"error": map[string]any{
			"message":    message,
			"type":       string(errType),
			"error_kind": string(mapErrorKind(errType)),
		},
	}
	errBytes, _ := json.Marshal(errPayload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", errBytes)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

// writeGatewayStreamErrorLedger is writeGatewayStreamError with the failover
// attribution ledger (88839603); the NENYA-434 top-level error_kind join
// carries the arrays additively. Same contract as its base: call before any
// client-visible bytes.
func writeGatewayStreamErrorLedger(w http.ResponseWriter, statusCode int, errType ErrorType, message string, failed, skipped []failoverEvent) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(statusCode)
	errPayload := map[string]any{
		"error_kind": string(mapErrorKind(errType)),
		"error": map[string]any{
			"message":    message,
			"type":       string(errType),
			"error_kind": string(mapErrorKind(errType)),
		},
	}
	if len(failed) > 0 {
		errPayload["targets_failed"] = failed
	}
	if len(skipped) > 0 {
		errPayload["targets_skipped"] = skipped
	}
	errBytes, _ := json.Marshal(errPayload)
	_, _ = fmt.Fprintf(w, "data: %s\n\n", errBytes)
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}
