package jsonschema

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestSanitizeStrict_ObjectExpansion(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"b": map[string]any{"type": "integer"},
			"a": map[string]any{
				"type":                 "object",
				"properties":           map[string]any{"x": map[string]any{"type": "string"}},
				"additionalProperties": true,
			},
		},
	}
	got := SanitizeStrict(schema).(map[string]any)
	if got["additionalProperties"] != false {
		t.Fatalf("root additionalProperties = %v, want false", got["additionalProperties"])
	}
	if req := got["required"].([]any); !reflect.DeepEqual(req, []any{"a", "b"}) {
		t.Fatalf("root required = %v, want [a b] (sorted, both properties)", req)
	}
	inner := got["properties"].(map[string]any)["a"].(map[string]any)
	if inner["additionalProperties"] != false {
		t.Fatalf("nested additionalProperties = %v, want false (the schema-valued entry tightens)", inner["additionalProperties"])
	}
	if req := inner["required"].([]any); !reflect.DeepEqual(req, []any{"x"}) {
		t.Fatalf("nested required = %v, want [x]", req)
	}
}

func TestSanitizeStrict_PreservesFalseAndLeavesNonObjects(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"properties":           map[string]any{"x": map[string]any{"type": "string"}},
		"additionalProperties": false,
		"required":             []any{"x"},
	}
	got := SanitizeStrict(schema).(map[string]any)
	if got["additionalProperties"] != false || len(got["required"].([]any)) != 1 {
		t.Fatalf("a declared-false contract must survive untouched: %+v", got)
	}
	nonObject := map[string]any{"type": "string", "minLength": 2.0}
	got = SanitizeStrict(nonObject).(map[string]any)
	if _, has := got["required"]; has {
		t.Fatal("a non-object schema must not gain required")
	}
	if _, has := got["additionalProperties"]; has {
		t.Fatal("a non-object schema must not gain additionalProperties")
	}
}

func TestSanitizeStrict_DropsUnevaluated(t *testing.T) {
	schema := map[string]any{"type": "object", "unevaluatedProperties": true}
	got := SanitizeStrict(schema).(map[string]any)
	if _, has := got["unevaluatedProperties"]; has {
		t.Fatal("unevaluatedProperties is not a strict-mode keyword and must drop")
	}
}

func TestSanitizeStrict_Idempotent(t *testing.T) {
	mk := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"x": map[string]any{"type": "object", "properties": map[string]any{"y": map[string]any{"type": "number"}}},
			},
		}
	}
	a := SanitizeStrict(mk())
	s1, _ := json.Marshal(a)
	s2, _ := json.Marshal(SanitizeStrict(a))
	if string(s1) != string(s2) {
		t.Fatalf("not idempotent:\n%s\n%s", s1, s2)
	}
}
