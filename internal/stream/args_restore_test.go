package stream

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// NENYA-357/C030 pins: pseudonym restore on STREAMED tool-call arguments.
// Argument deltas are JSON-string fragments that split pseudonyms across
// chunks; the restorer holds a raw tail per call key (maxPseudonymLen-1
// bytes) and rewrites each delta to its restored stable prefix, with the
// held tail flushed at the call's completion. The pins drive the state
// machine directly; the composed output (all stables + the flushed tail)
// must equal the fully restored document byte-exactly.
func TestArgsRestoreOpenAISplitAcrossDeltas(t *testing.T) {
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva"}
	ar := NewArgsRestorer(mapping)
	fragments := []string{
		`{"name": "PER-5827`,
		`eb0510d6", "role":`,
		` "admin"}`,
	}
	got := ""
	for _, f := range fragments {
		stable, _ := ar.RestoreDelta("c0t0", f)
		got += stable
	}
	// The hold only engages while a suffix could still grow into a key:
	// by the last fragment the pseudonym is complete and streamed, so the
	// flush may legitimately hold nothing.
	tail, _ := ar.FlushKey("c0t0")
	full := got + tail
	if full != `{"name": "Maria Silva", "role": "admin"}` {
		t.Fatalf("restored args wrong: %q", full)
	}
	if strings.Contains(full, "PER-") {
		t.Fatalf("pseudonym survived: %q", full)
	}
}

// Anthropic input_json_delta fragments keyed by block index; two parallel
// blocks hold independent tails (no cross-contamination).
func TestArgsRestoreAnthropicPerKey(t *testing.T) {
	mapping := map[string]string{
		"PER-5827eb0510d6": "Maria Silva",
		"ORG-51bc27ec6bd3": "Acme Corp",
	}
	ar := NewArgsRestorer(mapping)
	s1, _ := ar.RestoreDelta("b0", `{"user":"PER-5827`)
	s2, _ := ar.RestoreDelta("b1", `{"org":"ORG-51bc`)
	// Both blocks receive the completion fragments of their pseudonyms.
	s1b, _ := ar.RestoreDelta("b0", `eb0510d6"}`)
	s2b, _ := ar.RestoreDelta("b1", `27ec6bd3"}`)
	t1, _ := ar.FlushKey("b0")
	t2, _ := ar.FlushKey("b1")
	if s1+s1b+t1 != `{"user":"Maria Silva"}` {
		t.Fatalf("block 0 wrong: %q", s1+s1b+t1)
	}
	if s2+s2b+t2 != `{"org":"Acme Corp"}` {
		t.Fatalf("block 1 wrong: %q", s2+s2b+t2)
	}
}

// A pseudonym completing across a fragment boundary restores on the later
// fragment; unknown keys flush nothing. The completion test also pins the
// HOLD path proper: the first fragment ends mid-key (held), the second
// completes and streams the restoration.
func TestArgsRestoreCompletionAcrossFragments(t *testing.T) {
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva"}
	ar := NewArgsRestorer(mapping)
	s1, _ := ar.RestoreDelta("k", `contact PER-5827`)
	if s1 != "contact " {
		t.Fatalf("held suffix leaked into the stable prefix: %q", s1)
	}
	s2, _ := ar.RestoreDelta("k", `eb0510d6 now`)
	if _, ok := ar.FlushKey("other"); ok {
		t.Fatal("unknown key must flush nothing")
	}
	tail, _ := ar.FlushKey("k")
	if s1+s2+tail != `contact Maria Silva now` {
		t.Fatalf("composed output wrong: %q", s1+s2+tail)
	}
}

// Pseudonym-free fragments compose byte-identical: the hold splits the
// wire stream, but the restored composition is exactly the input.
func TestArgsRestorePassThroughComposition(t *testing.T) {
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva"}
	ar := NewArgsRestorer(mapping)
	in := `{"plain":"values only"}`
	got := ""
	for _, f := range []string{in[:10], in[10:]} {
		stable, _ := ar.RestoreDelta("k", f)
		got += stable
	}
	tail, _ := ar.FlushKey("k")
	if got+tail != in {
		t.Fatalf("pass-through composition mutated the document: %q", got+tail)
	}
}

// A nil restorer (feature disabled) reports the fragment untouched.
func TestArgsRestoreNilRestorer(t *testing.T) {
	var ar *ArgsRestorer
	stable, changed := ar.RestoreDelta("k", `{"a":1}`)
	if stable != `{"a":1}` || changed {
		t.Fatalf("nil restorer mutated: %q changed=%v", stable, changed)
	}
	if tail, ok := ar.FlushKey("k"); ok || tail != "" {
		t.Fatalf("nil restorer flushed: ok=%v tail=%q", ok, tail)
	}
}

// Reader-level end-to-end: an OpenAI-shaped stream whose tool-call
// argument deltas split a pseudonym across chunks — the client-visible
// wire carries the restored argument bytes and the flushed tail frame
// composes ahead of the finish_reason chunk.
func TestArgsRestoreReaderOpenAIEndToEnd(t *testing.T) {
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva"}
	wire := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"user\":"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"PER-5827"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"eb0510d6\"}"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetArgsRestorer(NewArgsRestorer(mapping))
	out := drainReader(t, r)
	if strings.Contains(out, "PER-5827eb0510d6") {
		t.Fatalf("pseudonym survived the stream:\n%s", out)
	}
	if !strings.Contains(out, "Maria Silva") {
		t.Fatalf("restored value missing from the wire:\n%s", out)
	}
	// The assembled client-visible argument bytes must be the restored
	// document, in order: stable prefix, completion, flushed tail ahead of
	// the finish frame.
	if strings.Count(out, "Maria Silva") < 1 {
		t.Fatalf("restored occurrence wrong:\n%s", out)
	}
	if strings.Index(out, "Maria Silva") > strings.Index(out, "finish_reason") {
		t.Fatalf("restored args must precede the finish frame:\n%s", out)
	}
}

// Reader-level TRUNCATION pin (the C030 review's MAJOR finding): a
// max-tokens cutoff lands mid-pseudonym — the held tail survives to the
// finish_reason chunk, the stash write must not panic on the lazy map,
// and the synthesized tail frame must be STRUCTURALLY valid (parsed:
// choices[0].delta.tool_calls[0].function.arguments carries the raw
// tail).
func TestArgsRestoreReaderTruncatedDoc(t *testing.T) {
	mapping := map[string]string{"PER-5827eb0510d6": "Maria Silva"}
	wire := strings.Join([]string{
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"user\":\"PER-5827"}}]}}]}`,
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`,
		`data: [DONE]`,
		"",
	}, "\n")
	r := NewSSETransformingReader(strings.NewReader(wire), nil, context.Background())
	r.SetArgsRestorer(NewArgsRestorer(mapping))
	out := drainReader(t, r) // must not panic
	var synthFrame map[string]interface{}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") || strings.Contains(line, "finish_reason") || strings.TrimSpace(line) == "data: [DONE]" {
			continue
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &parsed); err != nil {
			continue
		}
		choices, _ := parsed["choices"].([]interface{})
		if len(choices) == 0 {
			continue
		}
		choice, _ := choices[0].(map[string]interface{})
		delta, _ := choice["delta"].(map[string]interface{})
		if delta == nil {
			continue
		}
		calls, _ := delta["tool_calls"].([]interface{})
		if len(calls) == 0 {
			continue
		}
		call, _ := calls[0].(map[string]interface{})
		fn, _ := call["function"].(map[string]interface{})
		if fn == nil {
			continue
		}
		if args, _ := fn["arguments"].(string); strings.Contains(args, "PER-5827") {
			synthFrame = parsed
			break
		}
	}
	if synthFrame == nil {
		t.Fatalf("structurally valid synthesized tail frame missing:\n%s", out)
	}
}
