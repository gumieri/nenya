package util

import (
	"encoding/json"
	"testing"
)

// Fuzz pin for the security-critical decode helper (AGENTS §12): any
// input either errors or yields a tree that re-marshals to valid JSON.
// The precision property (integers beyond 2^53 survive verbatim) is
// pinned by the adapter round-trip tests; here the invariant is
// "never a silent half-decode".
func FuzzDecodeJSONPrecise(f *testing.F) {
	f.Add([]byte(`{"big":9007199254740993}`))
	f.Add([]byte(`[1,2,3]`))
	f.Add([]byte(`{}{}`))
	f.Add([]byte(`  {"a":1}  `))
	f.Add([]byte(`{"a":1}trailing`))
	f.Add([]byte(``))
	f.Add([]byte(`null`))
	f.Add([]byte(`{"nested":{"deep":[9007199254740993,-9007199254740993,1e400]}}`))
	f.Add([]byte(`{"a":1}` + "\x00"))
	f.Fuzz(func(t *testing.T, data []byte) {
		v, err := DecodeJSONPrecise(data)
		if err != nil {
			return
		}
		// Any successful decode must re-marshal to valid JSON — the
		// decoder only produces valid json.Number spellings, so a marshal
		// failure would mean the helper returned something impossible.
		if _, err := json.Marshal(v); err != nil {
			t.Fatalf("DecodeJSONPrecise(%q) decoded a tree that cannot re-marshal: %v", data, err)
		}
	})
}

// TestDecodeJSONPreciseTrailingData pins the trailing-token rejection
// (GoModel #1822 class): a second value after the first must error, not
// silently decode the first and drop the rest.
func TestDecodeJSONPreciseTrailingData(t *testing.T) {
	if _, err := DecodeJSONPrecise([]byte(`{"a":1}{"b":2}`)); err == nil {
		t.Fatal("trailing data after the JSON value must error")
	}
	if _, err := DecodeJSONPrecise([]byte(`{"a":1} garbage`)); err == nil {
		t.Fatal("trailing garbage after the JSON value must error")
	}
	// Whitespace-padded single values stay allowed.
	if _, err := DecodeJSONPrecise([]byte("  {\"a\":1}  \n")); err != nil {
		t.Fatalf("whitespace padding must be tolerated: %v", err)
	}
	// Empty input errors (io.EOF) — the adapter callers rely on the error
	// to hit their empty-map fallback (review round 1, nit 2).
	if _, err := DecodeJSONPrecise([]byte("")); err == nil {
		t.Fatal("empty input must error")
	}
}
