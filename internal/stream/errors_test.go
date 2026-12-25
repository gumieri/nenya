package stream

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestIsStreamErrorPayload(t *testing.T) {
	tests := []struct {
		name   string
		input  map[string]any
		expect bool
	}{
		{
			name:   "openai error object",
			input:  map[string]any{"error": map[string]any{"message": "overloaded", "type": "server_error"}},
			expect: true,
		},
		{
			name:   "openai string error",
			input:  map[string]any{"error": "rate limited"},
			expect: true,
		},
		{
			name:   "anthropic error type",
			input:  map[string]any{"type": "error", "error": map[string]any{"type": "overloaded_error"}},
			expect: true,
		},
		{
			name:   "flat server_error type",
			input:  map[string]any{"message": "Streaming response failed: [502] Upstream error from Nvidia: Service temporarily overloaded", "type": "server_error"},
			expect: true,
		},
		{
			name:   "flat overloaded_error type",
			input:  map[string]any{"type": "overloaded_error", "message": "busy"},
			expect: true,
		},
		{
			name: "openai content chunk",
			input: map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": "Hi"}}},
			},
			expect: false,
		},
		{
			name:   "anthropic message_start",
			input:  map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1"}},
			expect: false,
		},
		{
			name:   "gemini candidates",
			input:  map[string]any{"candidates": []any{map[string]any{"content": "hi"}}},
			expect: false,
		},
		{
			name:   "empty map",
			input:  map[string]any{},
			expect: false,
		},
		{
			name:   "nil payload",
			input:  nil,
			expect: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsStreamErrorPayload(tc.input); got != tc.expect {
				t.Errorf("IsStreamErrorPayload(%v) = %v, want %v", tc.input, got, tc.expect)
			}
		})
	}
}

// TestIsCapacityRejection pins NENYA-168: a capacity/overload rejection is
// recognized from the failure-reporting fields only, never from content — a
// model that quotes "the server is overloaded" in its answer is not a
// rejection, and a rejection that is not shaped as an error envelope still
// releases the NENYA-45 bootstrap buffer for failover.
func TestIsCapacityRejection(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    bool
	}{
		{name: "top-level capacity message", payload: `{"message":"model is at capacity"}`, want: true},
		{name: "overload type without the _error suffix", payload: `{"type":"overload","message":"server overloaded"}`, want: true},
		{name: "nested error message", payload: `{"error":{"message":"model is at capacity"}}`, want: true},
		{name: "nested error code", payload: `{"error":{"code":"overloaded"}}`, want: true},
		{name: "fastapi detail field", payload: `{"detail":"model is at capacity"}`, want: true},
		{name: "content quoting the word is not a rejection", payload: `{"choices":[{"delta":{"content":"the server is overloaded"}}]}`, want: false},
		{name: "anthropic text delta quoting the word is not a rejection", payload: `{"type":"content_block_delta","delta":{"type":"text_delta","text":"overloaded"}}`, want: false},
		{name: "gemini part quoting the word is not a rejection", payload: `{"candidates":[{"content":{"parts":[{"text":"capacity"}]}}]}`, want: false},
		{name: "unrelated message", payload: `{"message":"invalid parameter"}`, want: false},
		{name: "empty payload", payload: `{}`, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := ParseSSEChunk([]byte(tt.payload))
			if parsed == nil {
				t.Fatalf("payload did not parse: %s", tt.payload)
			}
			if got := IsCapacityRejection(parsed); got != tt.want {
				t.Fatalf("IsCapacityRejection(%s) = %v, want %v", tt.payload, got, tt.want)
			}
		})
	}
	if IsCapacityRejection(nil) {
		t.Error("a nil payload is not a capacity rejection")
	}
}

// TestIsCapacityRejectionGeminiStatusEnum pins NENYA-480 prong 1: Gemini
// in-band error envelopes carry the availability class in the string
// "status" enum and a NUMERIC "code" — neither was readable before
// (rejectionText only captured string-typed message/type/code/detail), so a
// status-only envelope classified as nothing. The enum is matched
// structurally (never by prose), so "unavailable in your region" wording
// stays out of the capacity class.
func TestIsCapacityRejectionGeminiStatusEnum(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    bool
	}{
		{"unavailable status with numeric code", `{"error":{"code":503,"status":"UNAVAILABLE"}}`, true},
		{"resource exhausted status", `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, true},
		{"flat shape without error key", `{"code":503,"status":"UNAVAILABLE"}`, true},
		{"case-insensitive enum", `{"error":{"status":"resource_exhausted"}}`, true},
		{"policy wording is not capacity", `{"error":{"code":400,"message":"content policy violation"}}`, false},
		{"region prose is not the enum", `{"error":{"code":400,"message":"model unavailable in your region"}}`, false},
		{"invalid argument status is not capacity", `{"error":{"code":400,"status":"INVALID_ARGUMENT"}}`, false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			var parsed map[string]any
			if err := json.Unmarshal([]byte(tt.payload), &parsed); err != nil {
				t.Fatalf("payload did not parse: %s (%v)", tt.payload, err)
			}
			if got := IsCapacityRejection(parsed); got != tt.want {
				t.Fatalf("IsCapacityRejection(%s) = %v, want %v", tt.payload, got, tt.want)
			}
		})
	}
	t.Run("json.Number parse path (DecodeJSONPrecise payloads)", func(t *testing.T) {
		parsed := map[string]any{
			"error": map[string]any{
				"code":   json.Number("503"),
				"status": "UNAVAILABLE",
			},
		}
		if !IsCapacityRejection(parsed) {
			t.Fatal("a json.Number-coded UNAVAILABLE envelope must capacity-classify")
		}
	})
}

// TestRejectionTextRendersNumericCodeAndStatus pins NENYA-480 prong 1's
// text faithfulness: numeric codes and the "status" key render into the
// rejection text (across float64 and json.Number parse paths) so downstream
// phrase classifiers and logs see the full failure description.
func TestRejectionTextRendersNumericCodeAndStatus(t *testing.T) {
	got := rejectionText(map[string]any{
		"error": map[string]any{
			"code":   float64(429),
			"status": "RESOURCE_EXHAUSTED",
		},
	})
	if !strings.Contains(got, "429") {
		t.Errorf("rejectionText must render the numeric code, got %q", got)
	}
	if !strings.Contains(got, "RESOURCE_EXHAUSTED") {
		t.Errorf("rejectionText must render the status key, got %q", got)
	}
	got = rejectionText(map[string]any{
		"error": map[string]any{
			"code": json.Number("503"),
		},
	})
	if !strings.Contains(got, "503") {
		t.Errorf("rejectionText must render json.Number codes, got %q", got)
	}
}
