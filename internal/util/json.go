package util

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// DecodeJSONPrecise decodes ONE JSON value from data into a generic
// interface{} tree with integer precision preserved: numbers decode as
// json.Number instead of float64, so integers beyond 2^53 arrive
// bit-identical (NENYA-477; peer GoModel PR #1822 — tool-call arguments
// carrying large ids were silently rounded on every conversion
// direction). Re-marshaling the returned tree with encoding/json emits
// every number verbatim (json.Number is written literally, and the
// decoder only produces valid number spellings).
//
// Trailing non-whitespace data after the value is an ERROR, not a
// silent truncation: these strings are model- and attacker-controlled,
// and a truncated decode could smuggle a second value past a strict
// validator downstream.
func DecodeJSONPrecise(data []byte) (interface{}, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after the JSON value")
	}
	return v, nil
}
