package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nenya/internal/pseudonym"
)

// Tool results identified as Go file content (whole-content detection, no
// fences): the file body cloaks; non-Go tool output passes through.
func TestCloakStemsToolResultIdentifiedAsGo(t *testing.T) {
	goFile := "package telemetry\n\nimport \"fmt\"\n\n// Drains the buffered spans to the sink.\nfunc (e *Emitter) Flush(buf []Span) error {\n\tif len(buf) == 0 {\n\t\treturn nil\n\t}\n\treturn e.writer.Write(buf)\n}\n"
	logs := "2026-11-30 03:14:15 INFO span_buffer flushed=120 dropped=0\n2026-11-30 03:14:16 INFO healthy\n"
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": "read internal/telemetry/emitter.go please"},
		{"role": "tool", "content": goFile},
		{"role": "tool", "content": logs},
	})
	ic := newCloakTestInterceptor("toolres-pin-salt-0123456789abcd")
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	msgs := req.Payload["messages"].([]any)
	cloaked := msgs[1].(map[string]any)["content"].(string)
	for _, gone := range []string{"Emitter", "Flush", "Span", "writer"} {
		if strings.Contains(cloaked, gone) {
			t.Errorf("Go-file identifier %q survived in the tool result: %q", gone, cloaked)
		}
	}
	if !strings.Contains(cloaked, "package telemetry") || !strings.Contains(cloaked, "len(buf)") {
		t.Errorf("package clause / exempt identifiers must survive: %q", cloaked)
	}
	kept := msgs[2].(map[string]any)["content"].(string)
	if kept != logs {
		t.Errorf("non-Go tool output must pass through byte-exact: %q", kept)
	}
}

// Tool-call string values holding Go source cloak through a proper JSON
// decode/re-encode: non-Go values (paths, numbers) stay byte-exact and the
// arguments remain valid JSON.
func TestCloakStemsToolCallStringValues(t *testing.T) {
	args := `{"path":"internal/telemetry/emitter.go","content":"package telemetry\n\nfunc (e *Emitter) Flush() error { return e.writer.Flush() }\n","limit":1700000000000000000}`
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{
				"type":     "function",
				"function": map[string]any{"name": "write_file", "arguments": args},
			},
		}},
	})
	ic := newCloakTestInterceptor("toolargs-pin-salt-012345678abcd")
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	out := req.Payload["messages"].([]any)[0].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if !json.Valid([]byte(out)) {
		t.Fatalf("re-encoded arguments are not valid JSON: %q", out)
	}
	for _, gone := range []string{"Emitter", "Flush", "writer"} {
		if strings.Contains(out, gone) {
			t.Errorf("Go-source identifier %q survived inside the argument string value: %q", gone, out)
		}
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decoded args: %v", err)
	}
	if doc["path"] != "internal/telemetry/emitter.go" {
		t.Errorf("non-Go string value mutated: %v", doc["path"])
	}
	// The large integer must round-trip byte-verbatim (json.Number, never
	// a float64 re-render).
	if !strings.Contains(out, "1700000000000000000") {
		t.Errorf("large integer precision lost on re-encode: %q", out)
	}
}

// Composition: declared terms own prose/comments/literals, the stem cloak
// owns identifier tokens — in one message, in one pass.
func TestCloakStemsComposeWithDeclaredTerms(t *testing.T) {
	table := pseudonym.NewTable([]pseudonym.Term{
		{Value: "Acme Corp", Kind: pseudonym.KindCompany},
	})
	ic := NewPseudonymInterceptor(table, []byte("compose-pin-salt-012345678abc"), nil)
	ic.SetCodeCloaker(NewStemCloaker(StemCloakConfig{Salt: []byte("compose-pin-salt-012345678abc")}))
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": "```go\n// Acme Corp client.\nfunc NewAcmeClient(host string) *AcmeClient { return &AcmeClient{host: host} }\n```\nTalk to Acme Corp today.\n"},
	})
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	out := req.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	if strings.Contains(out, "AcmeClient") {
		t.Errorf("identifier token survived the cloak: %q", out)
	}
	if strings.Contains(out, "Acme Corp") {
		t.Errorf("declared term survived the declared pass: %q", out)
	}
	if !strings.Contains(out, "ORG-") {
		t.Errorf("comment/literal occurrence must carry the declared pseudonym: %q", out)
	}
}

// The C020 args boundary closes for decode-re-encodeable JSON: declared
// terms patch inside argument string values (the C030 restore already
// covers this channel), non-JSON arguments degrade to the flat patch.
func TestCloakStemsArgsDeclaredTerms(t *testing.T) {
	table := pseudonym.NewTable([]pseudonym.Term{
		{Value: "acme.com", Kind: pseudonym.KindDomain},
		{Value: "Maria Silva", Kind: pseudonym.KindPerson},
	})
	ic := NewPseudonymInterceptor(table, []byte("argsdecl-pin-salt-0123456abc"), nil)
	ic.SetCodeCloaker(NewStemCloaker(StemCloakConfig{Salt: []byte("argsdecl-pin-salt-0123456abc")}))

	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "http_get", "arguments": `{"url":"https://acme.com/api","note":"call Maria Silva"}`}},
			map[string]any{"type": "function", "function": map[string]any{"name": "legacy", "arguments": "contact Maria Silva at Acme Corp"}},
		}},
	})
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	msgs := req.Payload["messages"].([]any)
	calls := msgs[0].(map[string]any)["tool_calls"].([]any)
	jsonArgs := calls[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if strings.Contains(jsonArgs, "acme.com") || strings.Contains(jsonArgs, "Maria Silva") {
		t.Errorf("declared terms survived inside JSON argument string values: %q", jsonArgs)
	}
	if !strings.Contains(jsonArgs, "DOM-") || !strings.Contains(jsonArgs, "PER-") {
		t.Errorf("declared pseudonym shapes missing from JSON arguments: %q", jsonArgs)
	}
	flatArgs := calls[1].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if strings.Contains(flatArgs, "Maria Silva") {
		t.Errorf("non-JSON arguments must still take the flat declared patch: %q", flatArgs)
	}
}
