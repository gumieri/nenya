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
	raw, changed := SanitizeStrict(schema)
	if !changed {
		t.Fatal("an expanding rewrite must report changed")
	}
	got := raw.(map[string]any)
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
	raw, changed := SanitizeStrict(schema)
	if changed {
		t.Fatal("an already-strict schema must be a no-op (changed = false)")
	}
	got := raw.(map[string]any)
	if got["additionalProperties"] != false || len(got["required"].([]any)) != 1 {
		t.Fatalf("a declared-false contract must survive untouched: %+v", got)
	}
	nonObject := map[string]any{"type": "string", "minLength": 2.0}
	raw2, changed2 := SanitizeStrict(nonObject)
	if changed2 {
		t.Fatal("a non-object schema must be a no-op")
	}
	got2 := raw2.(map[string]any)
	if _, has := got2["required"]; has {
		t.Fatal("a non-object schema must not gain required")
	}
	if _, has := got2["additionalProperties"]; has {
		t.Fatal("a non-object schema must not gain additionalProperties")
	}
}

func TestSanitizeStrict_DropsUnevaluated(t *testing.T) {
	schema := map[string]any{"type": "object", "unevaluatedProperties": true}
	raw, changed := SanitizeStrict(schema)
	if !changed {
		t.Fatal("dropping unevaluatedProperties must report changed")
	}
	got := raw.(map[string]any)
	if _, has := got["unevaluatedProperties"]; has {
		t.Fatal("unevaluatedProperties is not a strict-mode keyword and must drop")
	}
}

func TestSanitizeStrict_TupleItemsWalked(t *testing.T) {
	// The neutral sanitize emits pre-2020 tuple items as a list of
	// subschema maps — each object entry must gain the contract.
	schema := map[string]any{
		"type":  "array",
		"items": []any{map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}}},
	}
	raw, changed := SanitizeStrict(schema)
	if !changed {
		t.Fatal("a tuple-items rewrite must report changed")
	}
	entry := raw.(map[string]any)["items"].([]any)[0].(map[string]any)
	if entry["additionalProperties"] != false {
		t.Fatal("an object inside tuple items must gain the contract")
	}
}

func TestSanitizeStrict_StaleRequiredDropped(t *testing.T) {
	schema := map[string]any{"type": "object", "required": []any{"ghost"}}
	raw, changed := SanitizeStrict(schema)
	if !changed {
		t.Fatal("dropping a stale required must report changed")
	}
	got := raw.(map[string]any)
	if _, has := got["required"]; has {
		t.Fatal("a required naming unknown properties is invalid strict form once there are no properties to name")
	}
}

func TestSanitizeStrict_MapItemsWalked(t *testing.T) {
	// The STANDARD array-of-objects shape: items as a single map
	// subschema. The tuple-walk fix briefly regressed this form out of
	// the walk (round-2, M) — the most common items shape must gain the
	// contract.
	schema := map[string]any{
		"type":  "array",
		"items": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
	}
	raw, changed := SanitizeStrict(schema)
	if !changed {
		t.Fatal("a map-items rewrite must report changed")
	}
	entry := raw.(map[string]any)["items"].(map[string]any)
	if entry["additionalProperties"] != false {
		t.Fatal("the map form of items must gain the contract (the standard array-of-objects shape)")
	}
	if req := entry["required"].([]any); !reflect.DeepEqual(req, []any{"x"}) {
		t.Fatalf("items required = %v, want [x]", req)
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
	a, _ := SanitizeStrict(mk())
	s1, _ := json.Marshal(a)
	a2, _ := SanitizeStrict(a)
	s2, _ := json.Marshal(a2)
	if string(s1) != string(s2) {
		t.Fatalf("not idempotent:\n%s\n%s", s1, s2)
	}
}
