package proxy

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/pipeline"
)

// Gateway Hardening II (work item 06d4cf8a): engine summaries are validated
// as untrusted artifacts at the bouncer and context-limit sites — bounded
// retry on malformed output, fail-closed swap refusal at the terminal. The
// pins rely on the DEFAULT summary-validation policy (enabled, 2 attempts),
// so they exercise the shipped behavior without referencing config knobs.

// newScriptedEngineGateway builds a gateway whose bouncer engine is a fake
// OpenAI-compatible server returning the given contents in order (the last
// repeats). The provider carries AuthStyle none so no key wiring is needed.
func newScriptedEngineGateway(t *testing.T, failOpen bool, contents []string) (*gateway.NenyaGateway, *int) {
	t.Helper()
	calls := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		calls++
		n := calls
		if n > len(contents) {
			n = len(contents)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + pipelineJSONQuote(contents[n-1]) + `}}]}`))
	}))
	t.Cleanup(up.Close)

	provider := &config.Provider{Name: "engine-provider", URL: up.URL, ApiFormat: "openai", AuthStyle: config.AuthStyleNone}
	gw := &gateway.NenyaGateway{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Providers: map[string]*config.Provider{"engine-provider": provider},
		Client:    up.Client(),
		Config: config.Config{
			Bouncer: config.BouncerConfig{
				FailOpen: config.PtrTo(failOpen),
				Engine: config.EngineRef{
					ResolvedTargets: []config.EngineTarget{{
						Provider: provider,
						Engine:   config.EngineConfig{Provider: "engine-provider", Model: "engine-model", TimeoutSeconds: 5},
					}},
				},
			},
		},
	}
	return gw, &calls
}

// pipelineJSONQuote wraps a raw engine content string as a JSON string
// literal (local helper; pipeline's jsonQuote is package-private).
func pipelineJSONQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestBouncerRetriesInvalidEngineSummary pins the bouncer site: an
// unterminated-fence engine output is retried and the VALID output is what
// is written into the message — the malformed one never reaches upstream.
func TestBouncerRetriesInvalidEngineSummary(t *testing.T) {
	gw, calls := newScriptedEngineGateway(t, true, []string{"valid start\n```go\nunclosed", "clean redacted text."})
	b := NewBouncerInterceptor(gw, gw.Logger)
	// One shared map: Process rewrites the caller's message in place.
	msg := map[string]any{"role": "user", "content": strings.Repeat("heavy text ", 500)}
	payload := map[string]any{"messages": []any{msg}}
	req := &pipeline.InterceptRequest{
		Payload:    payload,
		Messages:   []map[string]any{msg},
		SoftLimit:  10,
		HardLimit:  500000,
		TokenCount: 4000,
	}
	res, err := b.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("the retry should recover a valid summary: %v", err)
	}
	if res.Skip {
		t.Fatalf("a recovered summary must not skip: %+v", res)
	}
	content, _ := payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "clean redacted text") {
		t.Fatalf("shipped content = %q, want the valid retry output", content)
	}
	if strings.Contains(content, "```go") {
		t.Fatalf("the malformed first attempt leaked into the payload: %q", content)
	}
	if *calls != 2 {
		t.Fatalf("engine calls = %d, want 2 (one invalid, one valid)", *calls)
	}
}

// TestBouncerInvalidSummaryFailClosedTerminal pins the fail-closed swap at
// the bouncer: when every bounded attempt is invalid, the request is
// REJECTED (fail_open disabled) — a malformed summary never replaces the
// message, and unsummarized oversized content does not reach upstream.
func TestBouncerInvalidSummaryFailClosedTerminal(t *testing.T) {
	gw, calls := newScriptedEngineGateway(t, false, []string{"```go\nnever closed"})
	b := NewBouncerInterceptor(gw, gw.Logger)
	msg := map[string]any{"role": "user", "content": strings.Repeat("heavy text ", 500)}
	payload := map[string]any{"messages": []any{msg}}
	req := &pipeline.InterceptRequest{
		Payload:    payload,
		Messages:   []map[string]any{msg},
		SoftLimit:  10,
		HardLimit:  500000,
		TokenCount: 4000,
	}
	_, err := b.Process(context.Background(), req)
	var reject *pipeline.RejectError
	if !asRejectError(err, &reject) {
		t.Fatalf("err = %v, want a RejectError at the validation terminal", err)
	}
	if *calls != 2 {
		t.Fatalf("engine calls = %d, want the bounded 2", *calls)
	}
	if content, _ := payload["messages"].([]any)[0].(map[string]any)["content"].(string); strings.Contains(content, "never closed") {
		t.Fatalf("the malformed summary was swapped into the payload")
	}
}

func asRejectError(err error, target **pipeline.RejectError) bool {
	if r, ok := err.(*pipeline.RejectError); ok {
		*target = r
		return true
	}
	return false
}

// TestSummarizeMessagesRefusesBlankSummary pins the context-limit site: an
// engine that returns an EMPTY summary must not swap the entire conversation
// history for an empty envelope — summarizeMessages fails (the caller keeps
// the original error path).
func TestSummarizeMessagesRefusesBlankSummary(t *testing.T) {
	gw, _ := newScriptedEngineGateway(t, true, []string{""})
	p := &Proxy{}
	messages := []interface{}{
		map[string]interface{}{"role": "user", "content": "turn one"},
		map[string]interface{}{"role": "assistant", "content": "answer one"},
	}
	_, err := p.summarizeMessages(context.Background(), gw, messages, "agent", "provider", "model")
	if err == nil {
		t.Fatalf("a blank engine summary must refuse the swap (history would be replaced by an empty envelope)")
	}
}

// TestSummarizeMessagesRetriesInvalidThenValid pins the bounded retry at the
// context-limit site: an unterminated-fence first output is retried and the
// valid summary (enveloped) is what replaces the history.
func TestSummarizeMessagesRetriesInvalidThenValid(t *testing.T) {
	gw, calls := newScriptedEngineGateway(t, true, []string{"valid start\n```go\nunclosed", "the history in brief."})
	p := &Proxy{}
	messages := []interface{}{
		map[string]interface{}{"role": "user", "content": "turn one"},
		map[string]interface{}{"role": "assistant", "content": "answer one"},
	}
	summarized, err := p.summarizeMessages(context.Background(), gw, messages, "agent", "provider", "model")
	if err != nil {
		t.Fatalf("the retry should recover a valid summary: %v", err)
	}
	if len(summarized) != 1 {
		t.Fatalf("summarized = %d messages, want the single enveloped assistant marker", len(summarized))
	}
	content, _ := summarized[0].(map[string]interface{})["content"].(string)
	if !strings.Contains(content, "the history in brief.") {
		t.Fatalf("summary content = %q, want the valid retry output", content)
	}
	if strings.Contains(content, "```go") {
		t.Fatalf("the malformed first attempt leaked into the swap: %q", content)
	}
	if *calls != 2 {
		t.Fatalf("engine calls = %d, want 2", *calls)
	}
}

// Gateway Hardening II (work item 06d4cf8a, round 2 findings).

// TestBouncerAllowsFullyFencedOutput pins the site-scoped fully-wrapped
// exemption: the redaction contract preserves structure, so a payload that
// WAS one code block redacts to exactly one fenced block — legitimate
// output that must ship on the first attempt, not fail-closed.
func TestBouncerAllowsFullyFencedOutput(t *testing.T) {
	gw, calls := newScriptedEngineGateway(t, false, []string{"```\nredacted code block AKIA[REDACTED]\n```"})
	b := NewBouncerInterceptor(gw, gw.Logger)
	msg := map[string]any{"role": "user", "content": strings.Repeat("heavy text ", 500)}
	payload := map[string]any{"messages": []any{msg}}
	req := &pipeline.InterceptRequest{
		Payload:    payload,
		Messages:   []map[string]any{msg},
		SoftLimit:  10,
		HardLimit:  500000,
		TokenCount: 4000,
	}
	res, err := b.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("a single fenced redaction block is legitimate output: %v", err)
	}
	if res.Skip {
		t.Fatalf("the fenced output must ship, not skip: %+v", res)
	}
	content, _ := payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, "redacted code block") {
		t.Fatalf("shipped content = %q, want the fenced block", content)
	}
	if *calls != 1 {
		t.Fatalf("engine calls = %d, want 1 (no validation retry for a legitimate shape)", *calls)
	}
}

// TestSummarizeMessagesBeltRefusesBlankWhenValidationDisabled pins the belt:
// with summary_validation disabled the validator is off, and the explicit
// blank guard is the only defense against swapping the history for an empty
// envelope — it must hold in that mode too.
func TestSummarizeMessagesBeltRefusesBlankWhenValidationDisabled(t *testing.T) {
	// Whitespace-only output must refuse the swap exactly like "" — the
	// belt is blank-shaped, not exact-empty.
	gw, _ := newScriptedEngineGateway(t, true, []string{"   \n\t"})
	gw.Config.Governance.SummaryValidation = &config.SummaryValidationConfig{Enabled: config.PtrTo(false)}
	p := &Proxy{}
	messages := []interface{}{
		map[string]interface{}{"role": "user", "content": "turn one"},
		map[string]interface{}{"role": "assistant", "content": "answer one"},
	}
	_, err := p.summarizeMessages(context.Background(), gw, messages, "agent", "provider", "model")
	if err == nil {
		t.Fatalf("the belt must refuse a blank swap even with validation disabled")
	}
}

// TestBouncerEngineFailureWithoutTrimReportsEngine pins the round-3
// truthfulness fix: a soft-limit-only engine failure (no trim ran) reports
// a bare engine skip — Truncated=false, Reason="engine" — not a phantom
// trim.
func TestBouncerEngineFailureWithoutTrimReportsEngine(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"engine down"}}`))
	}))
	t.Cleanup(up.Close)
	provider := &config.Provider{Name: "engine-provider", URL: up.URL, ApiFormat: "openai", AuthStyle: config.AuthStyleNone, MaxRetryAttempts: 1}
	gw := &gateway.NenyaGateway{
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Providers: map[string]*config.Provider{"engine-provider": provider},
		Client:    up.Client(),
		Config: config.Config{
			Bouncer: config.BouncerConfig{
				FailOpen: config.PtrTo(true),
				Engine: config.EngineRef{
					ResolvedTargets: []config.EngineTarget{{
						Provider: provider,
						Engine:   config.EngineConfig{Provider: "engine-provider", Model: "engine-model", TimeoutSeconds: 2},
					}},
				},
			},
		},
	}
	b := NewBouncerInterceptor(gw, gw.Logger)
	msg := map[string]any{"role": "user", "content": strings.Repeat("heavy text ", 50)}
	payload := map[string]any{"messages": []any{msg}}
	req := &pipeline.InterceptRequest{
		Payload:    payload,
		Messages:   []map[string]any{msg},
		SoftLimit:  10,
		HardLimit:  500000,
		TokenCount: 400,
	}
	res, err := b.Process(context.Background(), req)
	if err != nil {
		t.Fatalf("fail-open must skip, not reject: %v", err)
	}
	if !res.Skip {
		t.Fatalf("expected a skip: %+v", res)
	}
	if res.Truncated || res.Reason != "engine" {
		t.Fatalf("an untrimmed engine failure must report engine, not a phantom trim: %+v", res)
	}
}
