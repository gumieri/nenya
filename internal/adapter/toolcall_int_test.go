package adapter

import (
	"encoding/json"
	"strings"
	"testing"
)

// Pins the NENYA-477 class (peer: GoModel PR #1822): tool-call arguments
// decoded with plain json.Unmarshal turn numbers into float64, silently
// rounding integers above 2^53 — a tool receiving id 9007199254740993
// would get ...992 on both conversion directions. The decoded tree must
// hold json.Number so the re-marshals emit the value verbatim.
const sixtyFourBitArgs = `{"big_id":9007199254740993,"small":42,"neg":-9007199254740993,"frac":0.5}`

func TestToolCallToUsePreserves64BitIntegers(t *testing.T) {
	a := &AnthropicAdapter{}
	tc := map[string]interface{}{
		"id":   "call_1",
		"type": "function",
		"function": map[string]interface{}{
			"name":      "do_thing",
			"arguments": sixtyFourBitArgs,
		},
	}
	block := a.convertToolCallToUse(tc)
	if block == nil {
		t.Fatal("convertToolCallToUse returned nil")
	}
	input, ok := block["input"].(map[string]interface{})
	if !ok {
		t.Fatalf("input is %T, want map", block["input"])
	}
	want := map[string]string{
		"big_id": "9007199254740993",
		"neg":    "-9007199254740993",
	}
	for key, wantStr := range want {
		got, ok := input[key]
		if !ok {
			t.Fatalf("%s missing from decoded input", key)
		}
		num, isNum := got.(json.Number)
		if !isNum {
			t.Fatalf("%s decoded as %T (%v) — precision lost", key, got, got)
		}
		if num.String() != wantStr {
			t.Fatalf("%s = %s; want %s", key, num.String(), wantStr)
		}
	}
	// The re-marshal must carry the integer verbatim (this is what the
	// outgoing Anthropic request actually sends).
	b, err := json.Marshal(block)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), "9007199254740993") {
		t.Fatalf("re-marshal rounded the integer: %s", b)
	}
	// Small integers and fractions stay intact too.
	if !strings.Contains(string(b), `"small":42`) || !strings.Contains(string(b), `"frac":0.5`) {
		t.Fatalf("ordinary numbers mangled: %s", b)
	}
}

func TestToolCallToAnthropicPreserves64BitIntegers(t *testing.T) {
	a := &AnthropicAdapter{}
	tc := map[string]interface{}{
		"id": "call_2",
		"function": map[string]interface{}{
			"name":      "do_thing",
			"arguments": sixtyFourBitArgs,
		},
	}
	block := a.convertToolCallToAnthropic(tc)
	if block == nil {
		t.Fatal("convertToolCallToAnthropic returned nil")
	}
	b, err := json.Marshal(block)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), "9007199254740993") {
		t.Fatalf("response-direction re-marshal rounded the integer: %s", b)
	}
	if !strings.Contains(string(b), "-9007199254740993") {
		t.Fatalf("response-direction re-marshal mangled the negative integer: %s", b)
	}
}
