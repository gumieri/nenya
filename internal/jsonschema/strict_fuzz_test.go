package jsonschema

import (
	"encoding/json"
	"testing"
)

// FuzzSanitizeStrict covers the exported, in-place-mutating strict-mode
// rewriter (repo §12 mandates fuzzing for security-adjacent schema
// rewriting): no panic, the output stays marshalable, and a second pass
// is byte-identical (idempotence).
func FuzzSanitizeStrict(f *testing.F) {
	f.Add(`{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]}`)
	f.Add(`{"type":["object","null"],"properties":{},"required":["x"],"additionalProperties":{"type":"string"}}`)
	f.Add(`{"items":[{"type":"object","properties":{"x":{}}},{"type":"string"}]}`)
	f.Add(`{"type":"array","items":{"type":"object","properties":{"x":{"type":"string"}}}}`)
	f.Add(`{"allOf":[{"type":"object","properties":{"a":{}}}],"not":{"type":"object"},"unevaluatedProperties":true}`)
	f.Add(`{"type":"object","properties":{},"required":["ghost"]}`)
	f.Fuzz(func(t *testing.T, s string) {
		var v any
		if json.Unmarshal([]byte(s), &v) != nil {
			t.Skip()
		}
		out, _ := SanitizeStrict(v)
		b1, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("output not marshalable: %v", err)
		}
		out2, _ := SanitizeStrict(v)
		b2, _ := json.Marshal(out2)
		if string(b1) != string(b2) {
			t.Fatalf("not idempotent:\n%s\n%s", b1, b2)
		}
	})
}
