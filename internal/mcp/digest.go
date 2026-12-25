package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ToolDigest returns the SHA-256 integrity digest (64-char lowercase hex)
// of a tool's DEFINITION as the gateway models it (NENYA-487): name,
// description, and the full input schema — the authoritative decoded
// keyword map when the tool arrived from the wire (NENYA-172), the typed
// view rendered with the error PROPAGATED when the schema was built in
// code. The code-built projection is frozen to the current typed field
// set (Type/Properties/Required/AdditionalProperties): a future InputSchema
// field must be added here AND to the typed view together, or it silently
// escapes the digest. The projection is exactly what the tool registry
// routes and the argument validator walks, so a digest that matches at
// discovery and drifts at injection time means the server changed the
// definition under an operator's trust decision. Canonical form:
// encoding/json marshal — Go sorts map keys, so the digest is key-order
// independent. A marshal failure (a schema carrying a value JSON cannot
// render) returns an error: callers must treat that as a mismatch and
// drop (fail closed).
func ToolDigest(t Tool) (string, error) {
	var schema any
	if t.InputSchema.raw != nil {
		schema = t.InputSchema.raw
	} else {
		encoded, err := json.Marshal(struct {
			Type                 string         `json:"type,omitempty"`
			Properties           map[string]any `json:"properties,omitempty"`
			Required             []string       `json:"required,omitempty"`
			AdditionalProperties any            `json:"additionalProperties,omitempty"`
		}{t.InputSchema.Type, t.InputSchema.Properties, t.InputSchema.Required, t.InputSchema.AdditionalProperties})
		if err != nil {
			return "", err
		}
		schema = json.RawMessage(encoded)
	}
	canonical := map[string]any{
		"name":        t.Name,
		"description": t.Description,
		"inputSchema": schema,
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}
