package jsonschema

import (
	"reflect"
	"sort"
)

// SanitizeStrict reshapes an ALREADY-SANITIZED schema into OpenAI
// strict-mode form (4a01f289): every object schema declares
// additionalProperties=false and its required list names every declared
// property — the contract a strict tool declaration must satisfy or the
// upstream rejects it. A schema-valued (or true) additionalProperties
// tightens to false, because optional properties cannot survive the
// contract: the rewrite is only ever applied to a declaration that opted
// in (the tool's strict flag, or the operator's target rule for a
// flag-less Anthropic-provenance client — see routing.normalizeToolSchemas).
// unevaluatedProperties/unevaluatedItems are not strict-mode keywords and
// drop, as does a stale required on a schema without properties.
//
// The walk is depth-capped like Sanitize; a deeper subtree is left
// untouched (the neutral sanitize already degraded it to {}). The input
// must already be neutral-sanitized: the walk does not inline $refs or
// strip dialect keywords — it only imposes the strict-mode contract.
//
// KNOWN PASS-THROUGH GAPS (documented, not normalized): a nullable type
// list (["object","null"]) and a typeless subschema are neither rewritten
// to the strict spelling (anyOf) nor flagged — the contract is imposed
// where the shape is recognizable; a rule-matched target can still reject
// exotic shapes upstream. The second return reports whether the walk
// changed anything (a no-op rewrite must not log as one).
func SanitizeStrict(schema any) (any, bool) {
	changed := false
	return strictWalk(schema, 0, &changed), changed
}

// subschema keys, mirroring sanitize.go's keyword tables.
var (
	strictSubschemaMapKeys    = []string{"properties", "patternProperties", "dependentSchemas"}
	strictSubschemaListKeys   = []string{"allOf", "anyOf", "oneOf", "prefixItems"}
	strictSubschemaSingleKeys = []string{"not", "if", "then", "else", "contains", "propertyNames", "contentSchema", "additionalItems"}
)

func strictWalk(schema any, depth int, changed *bool) any {
	if depth >= maxDepth {
		return schema
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return schema
	}
	// unevaluated* are not strict-mode keywords: a true would loosen the
	// contract the rewrite is imposing, so they drop for every schema.
	for _, kw := range []string{"unevaluatedProperties", "unevaluatedItems"} {
		if _, had := m[kw]; had {
			delete(m, kw)
			*changed = true
		}
	}
	strictWalkSubschemas(m, depth, changed)
	if !strictObject(m) {
		return m
	}
	strictTighten(m, changed)
	return m
}

// strictWalkSubschemas recurses into every subschema container (including
// the tuple form of items — the neutral sanitize emits pre-2020 tuples as
// a list of subschema maps), so nested objects get the contract too.
func strictWalkSubschemas(m map[string]any, depth int, changed *bool) {
	for _, kw := range strictSubschemaMapKeys {
		if props, ok := m[kw].(map[string]any); ok {
			for k, v := range props {
				props[k] = strictWalk(v, depth+1, changed)
			}
		}
	}
	for _, kw := range strictSubschemaListKeys {
		if list, ok := m[kw].([]any); ok {
			for i, v := range list {
				list[i] = strictWalk(v, depth+1, changed)
			}
		}
	}
	switch items := m["items"].(type) {
	case []any:
		for i, v := range items {
			items[i] = strictWalk(v, depth+1, changed)
		}
	case nil, bool, string:
		// non-schema forms carry no subschema to walk
	default:
		// the map form — the standard array-of-objects shape
		m["items"] = strictWalk(items, depth+1, changed)
	}
	for _, kw := range strictSubschemaSingleKeys {
		if v, ok := m[kw]; ok {
			m[kw] = strictWalk(v, depth+1, changed)
		}
	}
}

// strictTighten imposes the strict-mode contract on one object schema.
func strictTighten(m map[string]any, changed *bool) {
	// additionalProperties: strict mode admits only the boolean false.
	if ap, present := m["additionalProperties"]; !present {
		m["additionalProperties"] = false
		*changed = true
	} else if b, isBool := ap.(bool); !isBool || b {
		m["additionalProperties"] = false
		*changed = true
	}
	if props, ok := m["properties"].(map[string]any); ok && len(props) > 0 {
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		req := make([]any, len(keys))
		for i, k := range keys {
			req[i] = k
		}
		if old, had := m["required"]; !had || !reflect.DeepEqual(old, req) {
			*changed = true
		}
		m["required"] = req
	} else if _, had := m["required"]; had {
		// a required naming unknown properties is invalid strict form
		// once the schema has no properties to name
		delete(m, "required")
		*changed = true
	}
}

// strictObject reports whether the schema declares an object type (a
// string type, a type list containing object, or properties without an
// explicit type — the practical object spelling).
func strictObject(m map[string]any) bool {
	t, ok := m["type"]
	if !ok {
		_, ok = m["properties"]
		return ok
	}
	if ts, ok := t.(string); ok {
		return ts == "object"
	}
	if list, ok := t.([]any); ok {
		for _, e := range list {
			if s, _ := e.(string); s == "object" {
				return true
			}
		}
	}
	return false
}
