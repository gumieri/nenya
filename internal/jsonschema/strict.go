package jsonschema

import "sort"

// SanitizeStrict reshapes an ALREADY-SANITIZED schema into OpenAI
// strict-mode form (4a01f289): every object schema declares
// additionalProperties=false and its required list names every declared
// property — the contract a strict tool declaration must satisfy or the
// upstream rejects it. A schema-valued (or true) additionalProperties
// tightens to false, because optional properties cannot survive the
// contract: the rewrite is only ever applied to a declaration that opted
// in (the tool's strict flag, or the operator's target rule for the
// flag-less Anthropic shape — see routing.normalizeToolSchemas).
// unevaluatedProperties/unevaluatedItems are not strict-mode keywords and
// drop.
//
// The walk is depth-capped like Sanitize; a deeper subtree is left
// untouched (the neutral sanitize already degraded it to {}). The input
// must already be neutral-sanitized: the walk does not inline $refs or
// strip dialect keywords — it only imposes the strict-mode contract.
func SanitizeStrict(schema any) any {
	return strictWalk(schema, 0)
}

// subschema keys, mirroring sanitize.go's keyword tables.
var (
	strictSubschemaMapKeys    = []string{"properties", "patternProperties", "dependentSchemas"}
	strictSubschemaListKeys   = []string{"allOf", "anyOf", "oneOf", "prefixItems"}
	strictSubschemaSingleKeys = []string{"not", "if", "then", "else", "contains", "propertyNames", "contentSchema", "additionalItems"}
)

func strictWalk(schema any, depth int) any {
	if depth >= maxDepth {
		return schema
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return schema
	}
	// unevaluated* are not strict-mode keywords: a true would loosen the
	// contract the rewrite is imposing, so they drop for every schema.
	delete(m, "unevaluatedProperties")
	delete(m, "unevaluatedItems")
	strictWalkSubschemas(m, depth)
	if !strictObject(m) {
		return m
	}
	strictTighten(m)
	return m
}

// strictWalkSubschemas recurses into every subschema container, so nested
// objects get the contract too.
func strictWalkSubschemas(m map[string]any, depth int) {
	for _, kw := range strictSubschemaMapKeys {
		if props, ok := m[kw].(map[string]any); ok {
			for k, v := range props {
				props[k] = strictWalk(v, depth+1)
			}
		}
	}
	for _, kw := range strictSubschemaListKeys {
		if list, ok := m[kw].([]any); ok {
			for i, v := range list {
				list[i] = strictWalk(v, depth+1)
			}
		}
	}
	for _, kw := range strictSubschemaSingleKeys {
		if v, ok := m[kw]; ok {
			m[kw] = strictWalk(v, depth+1)
		}
	}
	if items, ok := m["items"]; ok {
		m["items"] = strictWalk(items, depth+1)
	}
}

// strictTighten imposes the strict-mode contract on one object schema:
// additionalProperties tightens to the boolean false (strict mode admits
// only the boolean — a schema-valued entry or a true degrades), and
// required names every declared property in sorted order (deterministic,
// so identical schemas stay byte-identical across targets). A schema
// without properties is fully described by additionalProperties=false and
// keeps whatever required it declared.
func strictTighten(m map[string]any) {
	if ap, present := m["additionalProperties"]; !present {
		m["additionalProperties"] = false
	} else if b, isBool := ap.(bool); !isBool || b {
		m["additionalProperties"] = false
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
		m["required"] = req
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
