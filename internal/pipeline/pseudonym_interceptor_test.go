package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pseudonym"
)

func pseudonymTestTable() *pseudonym.Table {
	return pseudonym.NewTable([]pseudonym.Term{
		{Value: "Maria Silva", Kind: pseudonym.KindPerson},
		{Value: "Acme Corp", Kind: pseudonym.KindCompany},
	})
}

func pseudonymTestRequest() *InterceptRequest {
	msgs := []map[string]any{}
	return &InterceptRequest{
		Payload: map[string]any{
			"model":    "test-agent",
			"messages": msgs,
		},
		Messages:  msgs,
		AgentName: "test-agent",
	}
}

// setMessages installs the message array the way the proxy pipeline does:
// the payload keeps its []interface{} JSON shape while Messages holds the
// same map references — in-place mutations flow through both views.
func setMessages(req *InterceptRequest, msgs []map[string]any) {
	req.Messages = msgs
	anyMsgs := make([]any, len(msgs))
	for i, m := range msgs {
		anyMsgs[i] = m
	}
	req.Payload["messages"] = anyMsgs
}

// NENYA-357 pins: the pseudonym interceptor patches declared terms in
// message text so the model never sees the real values, while tool-call
// argument surfaces stay untouched (restore-in-args is a later phase —
// patching args would break JSON structure the way flat matching would).
func TestPseudonymInterceptorPatchesBodyLeavesArgs(t *testing.T) {
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "system", "content": "You help Acme Corp staff."},
		{"role": "user", "content": "Hi, I'm Maria Silva from Acme Corp."},
		{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":      "lookup",
					"arguments": `{"customer":"Maria Silva"}`,
				},
			},
		}},
		{"role": "tool", "content": `{"name":"Maria Silva","status":"active"}`},
	})

	ic := NewPseudonymInterceptor(pseudonymTestTable(), []byte("pipeline-pin-salt-0123456789"), nil)
	if !ic.CanHandle(context.Background(), req) {
		t.Fatal("CanHandle must be true with terms declared and messages present")
	}
	res, err := ic.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if res == nil || res.Skip {
		t.Fatal("expected a processed (non-skip) result")
	}

	msgs := req.Payload["messages"].([]any)
	sys := msgs[0].(map[string]any)["content"].(string)
	user := msgs[1].(map[string]any)["content"].(string)
	if strings.Contains(sys, "Acme Corp") || strings.Contains(user, "Maria Silva") || strings.Contains(user, "Acme Corp") {
		t.Fatalf("real values survived the patch: sys=%q user=%q", sys, user)
	}
	if !strings.Contains(sys, "ORG-") || !strings.Contains(user, "PER-") || !strings.Contains(user, "ORG-") {
		t.Fatalf("pseudonym shapes missing: sys=%q user=%q", sys, user)
	}
	// Tool-call ARGUMENTS (the JSON-encoded surface) untouched —
	// restore-in-args is a later phase's scope. Tool-role CONTENT is
	// request text: it patches (and the interceptor joins the MCP rescan
	// subset so appended tool results get the same scrub).
	args := msgs[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if !strings.Contains(args, "Maria Silva") {
		t.Fatalf("tool-call arguments were patched (out of C020 scope): %q", args)
	}
	tool := msgs[3].(map[string]any)["content"].(string)
	if strings.Contains(tool, "Maria Silva") {
		t.Fatalf("tool-role content survived unpatched: %q", tool)
	}
	if !strings.Contains(tool, "PER-") {
		t.Fatalf("tool-role content carries no pseudonym: %q", tool)
	}
}

// Cross-turn determinism is the cache-retention property: the same text
// patched by the same interceptor instance (and a fresh one over the same
// salt) yields byte-identical output.
func TestPseudonymInterceptorDeterministic(t *testing.T) {
	build := func() map[string]any {
		return map[string]any{
			"role":    "user",
			"content": "Maria Silva at Acme Corp again.",
		}
	}
	salt := []byte("determinism-pin-0123456789abcdef")

	first := pseudonymTestRequest()
	setMessages(first, []map[string]any{build()})
	ic := NewPseudonymInterceptor(pseudonymTestTable(), salt, nil)
	res1, err := ic.Process(context.Background(), first)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}

	second := pseudonymTestRequest()
	setMessages(second, []map[string]any{build()})
	fresh := NewPseudonymInterceptor(pseudonymTestTable(), salt, nil)
	res2, err := fresh.Process(context.Background(), second)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}

	out1 := first.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	out2 := second.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	if res1.Skip || res2.Skip {
		t.Fatal("both runs must patch")
	}
	if out1 != out2 {
		t.Fatalf("patching diverged across instances:\n%q\n%q", out1, out2)
	}
}

// Nothing declared in the payload: the interceptor must skip without
// touching the payload (the chain's fast path).
func TestPseudonymInterceptorSkipsWithoutOccurrences(t *testing.T) {
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": "Nothing declared here."},
	})
	ic := NewPseudonymInterceptor(pseudonymTestTable(), []byte("skip-pin-salt-0123456789abcdef"), nil)
	res, err := ic.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if res == nil || !res.Skip {
		t.Fatal("expected a skip result when nothing matches")
	}
	if got := req.Payload["messages"].([]any)[0].(map[string]any)["content"].(string); got != "Nothing declared here." {
		t.Fatalf("skip mutated the payload: %q", got)
	}
}

// Surface contract: strict security interceptor, stable name, priority 11
// (after redaction, before spotlight), and a member of the MCP loop's
// deterministic rescan subset so appended tool results get the same scrub.
func TestPseudonymInterceptorSurfaceContract(t *testing.T) {
	ic := NewPseudonymInterceptor(pseudonymTestTable(), []byte("surface-pin-salt-0123456789ab"), nil)
	if ic.Name() != "pseudonym" {
		t.Fatalf("Name() = %q", ic.Name())
	}
	if ic.Priority() != 11 {
		t.Fatalf("Priority() = %d, want 11 (after redact=10, before spotlight=12)", ic.Priority())
	}
	var anyInterceptor Interceptor = ic
	strict, ok := anyInterceptor.(StrictInterceptor)
	if !ok || !strict.Strict() {
		t.Fatal("pseudonymization is a security surface: must implement StrictInterceptor with Strict()==true")
	}
	if _, ok := anyInterceptor.(deterministicSecurityInterceptor); !ok {
		t.Fatal("must join the MCP loop's deterministic rescan subset (appended tool results carry request text)")
	}
}

// CanHandle gates: disabled/empty table never handles; the CanHandle probe
// must not depend on message content.
func TestPseudonymInterceptorCanHandle(t *testing.T) {
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{{"role": "user", "content": "x"}})
	ic := NewPseudonymInterceptor(pseudonym.NewTable(nil), []byte("handle-pin-salt-0123456789abc"), nil)
	if ic.CanHandle(context.Background(), req) {
		t.Fatal("empty table must not handle")
	}
	if ic.CanHandle(context.Background(), pseudonymTestRequest()) {
		t.Fatal("no messages must not handle")
	}
}

// Patch accounting flows to the nil-safe metrics receiver.
func TestPseudonymInterceptorMetrics(t *testing.T) {
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": "Maria Silva and Maria Silva again."},
	})
	m := infra.NewMetrics()
	ic := NewPseudonymInterceptor(pseudonymTestTable(), []byte("metrics-pin-salt-0123456789ab"), m)
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	buf := &strings.Builder{}
	m.WritePrometheus(buf)
	if !strings.Contains(buf.String(), "nenya_pseudonym_terms_patched_total 2") {
		t.Fatalf("patch counter missing/incorrect in:\n%s", buf.String())
	}
}
