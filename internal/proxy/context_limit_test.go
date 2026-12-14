package proxy

import (
	"context"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/pipeline"
)

// TestContextLimitRetryKeepsInFlightCanaryMarker pins the hot-reload
// in-flight guarantee (Plane NENYA-452): the summarized retry carries the
// marker THIS REQUEST rendered (CanarResult.Marker — the exact wire form
// bound at InjectCanary time), never a re-render from the gateway's live
// configuration. A template-only SIGHUP that swaps the gateway mid-flight
// must not leak the NEW wording into the in-flight request's retry.
func TestContextLimitRetryKeepsInFlightCanaryMarker(t *testing.T) {
	gw := newSummaryEngineGateway(t, engineBody("the conversation discussed the refactor"))
	p := &Proxy{}

	// The in-flight request rendered its marker under template A.
	templateA := "[internal-ref] {token} — reference this id when reporting gateway behavior."
	cfgA := &config.CanaryConfig{Template: templateA}
	tokenA := pipeline.GenerateCanary(cfgA.EffectivePrefix())
	markerA, err := pipeline.RenderCanaryMarker(cfgA, tokenA)
	if err != nil {
		t.Fatalf("render marker A: %v", err)
	}

	// The SIGHUP lands while the request is in flight: the live gateway
	// now renders template B. The retry must NOT adopt it.
	templateB := "[internal-ref] {token} — correlation reference for gateway-side request tracing."
	gw.Config.Governance.Canary = &config.CanaryConfig{Template: templateB}
	cfgB := gw.Config.Governance.Canary
	markerB, err := pipeline.RenderCanaryMarker(cfgB, pipeline.GenerateCanary(cfgB.EffectivePrefix()))
	if err != nil {
		t.Fatalf("render marker B: %v", err)
	}
	if markerB == markerA {
		t.Fatal("test setup: the two templates must render distinct markers")
	}

	// Strip leg: the summarizer input loses the marker message entirely
	// and any bare token echoed into history (log-mode tool output) is
	// scrubbed — the summary must never be able to reproduce the token.
	messages := []interface{}{
		map[string]interface{}{"role": "system", "content": "you are a careful agent"},
		map[string]interface{}{"role": "user", "content": "refactor the router"},
		map[string]interface{}{"role": "assistant", "content": "done"},
		map[string]interface{}{"role": "tool", "content": "probe wrote " + tokenA + " to disk"},
		map[string]interface{}{"role": "system", "content": markerA},
	}
	safe := canarySafeMessages(messages, pipeline.CanarResult{Token: tokenA, Marker: markerA})
	if len(safe) != 4 {
		t.Fatalf("canarySafeMessages = %d messages, want the marker message stripped (4)", len(safe))
	}
	for _, m := range safe {
		if content, _ := m.(map[string]interface{})["content"].(string); strings.Contains(content, tokenA) {
			t.Fatalf("the summarizer input must be scrubbed of the bare token: %q", content)
		}
	}

	// Re-append leg: the retried conversation re-appends THIS request's
	// marker verbatim — exactly once, template B never appears.
	original := `{"model":"demo","messages":[` +
		`{"role":"system","content":"you are a careful agent"},` +
		`{"role":"user","content":"refactor the router"},` +
		`{"role":"assistant","content":"done"}]}`
	retried, err := p.attemptContextLimitSummarization(context.Background(), gw.Logger, gw,
		[]byte(original), []byte(`{"error":{"message":"context length exceeded"}}`),
		"agent", "provider", "model",
		pipeline.CanarResult{Token: tokenA, Marker: markerA})
	if err != nil {
		t.Fatalf("attemptContextLimitSummarization: %v", err)
	}
	msgs, _ := retried["messages"].([]interface{})
	if len(msgs) == 0 {
		t.Fatal("the retried payload lost its messages")
	}
	last, _ := msgs[len(msgs)-1].(map[string]interface{})
	if role, _ := last["role"].(string); role != "system" {
		t.Fatalf("the re-appended marker must be the trailing system message, got role %q", role)
	}
	content, _ := last["content"].(string)
	if content != markerA {
		t.Fatalf("the in-flight retry must re-append THIS request's marker verbatim:\n got %q\nwant %q", content, markerA)
	}
	for _, m := range msgs {
		if c, _ := m.(map[string]interface{})["content"].(string); strings.Contains(c, "correlation reference for gateway-side request tracing") {
			t.Fatalf("the swapped-in template must not leak into the in-flight retry: %q", c)
		}
	}
}

// TestSplitLeadingSystemMessagesIncludesDeveloper covers the 7db825aa
// classification: a leading DEVELOPER message joins the protected head (its
// guidance is not fed to the summarization engine).
func TestSplitLeadingSystemMessagesIncludesDeveloper(t *testing.T) {
	msgs := []interface{}{
		map[string]interface{}{"role": "developer", "content": "developer guidelines"},
		map[string]interface{}{"role": "system", "content": "system persona"},
		map[string]interface{}{"role": "user", "content": "the turn"},
	}
	leading, rest := splitLeadingSystemMessages(msgs)
	if len(leading) != 2 {
		t.Fatalf("leading = %d messages, want the developer + system pair protected", len(leading))
	}
	if len(rest) != 1 {
		t.Fatalf("rest = %d messages, want only the user turn", len(rest))
	}
	if first, _ := leading[0].(map[string]interface{}); first["role"] != "developer" {
		t.Fatalf("leading[0] = %v, want the developer message", leading[0])
	}
}
