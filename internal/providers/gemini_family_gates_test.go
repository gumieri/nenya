package providers

import (
	"testing"
)

// NENYA-495 pins: the three modern-Gemini gates must agree on the family.
// The pre-fix predicates diverged — isGemini3OrNewer (prefix "gemini-3")
// drove the temperature default AND the NENYA-50 thought-signature policy,
// so gemini-4*/helium missed both (the 4-family treated as pre-3), and
// isGemini35OrNewer missed helium for function-call-ID forwarding. The
// aligned design: one shared isModernGeminiFamily predicate (gemini-3
// prefix OR gemini-4 OR helium — the family usesThinkingLevel already
// encodes) for the temperature and signature gates; isGemini35OrNewer
// gains helium but stays DELIBERATELY narrower (gemini-3.0 does not
// require ID forwarding). No behavior change for gemini-2.5/3.x.

func TestIsModernGeminiFamily(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool
	}{
		{"gemini-3-pro", true},
		{"gemini-3.5-pro", true},
		{"gemini-4-flash", true},
		{"gemini-4-neon", true},
		{"gemini-helium", true},
		{"GEMINI-Helium", true}, // case-insensitive like every other gate
		{"gemini-2.5-pro", false},
		{"gemini-2.0-flash", false},
		{"gpt-4o", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isModernGeminiFamily(tc.model); got != tc.want {
			t.Errorf("isModernGeminiFamily(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestIsGemini35OrNewer_Table(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool
	}{
		{"gemini-3.5-pro", true},
		{"gemini-4-flash", true},
		{"gemini-helium", true}, // RED pre-fix: the 4-family member was missed
		{"gemini-3-pro", false}, // gemini-3.0 does not require ID forwarding
		{"gemini-2.5-pro", false},
		{"gpt-4o", false},
	}
	for _, tc := range cases {
		if got := isGemini35OrNewer(tc.model); got != tc.want {
			t.Errorf("isGemini35OrNewer(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestInjectTemperatureDefaultsForGemini_Family(t *testing.T) {
	t.Parallel()
	cases := []struct {
		model string
		want  bool // true = the temperature=1.0 anti-loop default applies
	}{
		{"gemini-3-pro", true},
		{"gemini-4-flash", true},  // RED pre-fix: missed by the prefix gate
		{"gemini-helium", true},   // RED pre-fix: missed by the prefix gate
		{"gemini-2.5-pro", false}, // control: 2.5 stays on its own default
		{"gpt-4o", false},
	}
	for _, tc := range cases {
		payload := map[string]interface{}{"model": tc.model}
		injectTemperatureDefaultsForGemini(payload)
		temp, has := payload["temperature"]
		if tc.want && (!has || temp != 1.0) {
			t.Errorf("%s: temperature = %v (has=%v), want the 1.0 anti-loop default", tc.model, temp, has)
		}
		if !tc.want && has {
			t.Errorf("%s: temperature must stay unset, got %v", tc.model, temp)
		}
	}

	// Control: an explicit temperature is never overridden.
	payload := map[string]interface{}{"model": "gemini-4-flash", "temperature": 0.3}
	injectTemperatureDefaultsForGemini(payload)
	if temp, _ := payload["temperature"].(float64); temp != 0.3 {
		t.Errorf("explicit temperature overridden: %v, want 0.3", payload["temperature"])
	}
}

// TestGemini_StripPolicyEngagesForGemini4Family pins the thought-signature
// gate alignment: the NENYA-50 strip policy (orphaned unsigned tool calls
// removed) engages for the gemini-4 family too — pre-fix the prefix gate
// treated the 4-family as an older generation and kept the orphaned pair.
func TestGemini_StripPolicyEngagesForGemini4Family(t *testing.T) {
	for _, model := range []string{"gemini-4-flash", "gemini-helium"} {
		t.Run(model, func(t *testing.T) {
			deps := geminiDeps()
			payload := map[string]interface{}{
				"model": model,
				"messages": []interface{}{
					map[string]interface{}{
						"role":    "assistant",
						"content": "Let me do things.",
						"tool_calls": []interface{}{
							map[string]interface{}{
								"id":       "tc-orphan",
								"type":     "function",
								"function": map[string]interface{}{"name": "bad_func"},
							},
							map[string]interface{}{
								"id":            "tc-valid",
								"type":          "function",
								"extra_content": "thought-sig-valid",
								"function":      map[string]interface{}{"name": "good_func"},
							},
						},
					},
					map[string]interface{}{
						"role":         "tool",
						"tool_call_id": "tc-orphan",
						"content":      "orphan response",
					},
					map[string]interface{}{
						"role":         "tool",
						"tool_call_id": "tc-valid",
						"content":      "valid response",
					},
				},
			}

			geminiSanitize(deps, payload)

			msgs, _ := payload["messages"].([]interface{})
			if len(msgs) != 2 {
				t.Fatalf("%s: expected the orphaned pair stripped (2 messages remain), got %d — the strip policy did not engage", model, len(msgs))
			}
		})
	}
}
