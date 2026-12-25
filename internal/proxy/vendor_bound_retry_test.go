package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

const vendorBoundRetryPayload = `{
  "model": "gpt-4o",
  "messages": [
    {"role": "user", "content": "run"},
    {"role": "assistant", "content": [
      {"type": "reasoning", "encrypted_content": "blob-account-A"},
      {"type": "text", "text": "answer"}
    ]}
  ]
}`

// TestCopyPayloadCarvesOnTargetSwitch pins the NENYA-482 materialization
// hook: the FIRST dispatch replays the payload verbatim (vendor-bound state
// belongs to whoever minted it and the originator can still use it), but any
// re-dispatch to a later target — a different account or provider — carves
// the vendor-bound continuation state from the freshly materialized copy.
// The original payload bytes are never mutated.
func TestCopyPayloadCarvesOnTargetSwitch(t *testing.T) {
	rl := &retryLoop{
		originalPayload: []byte(vendorBoundRetryPayload),
		ctxLogger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	first := map[string]any{}
	if !rl.copyPayload(first, 0) {
		t.Fatal("copyPayload(0) failed")
	}
	if !strings.Contains(mustJSONString(first), "blob-account-A") {
		t.Fatalf("the FIRST dispatch must replay vendor-bound state verbatim: %s", mustJSONString(first))
	}

	second := map[string]any{}
	if !rl.copyPayload(second, 1) {
		t.Fatal("copyPayload(1) failed")
	}
	if strings.Contains(mustJSONString(second), "blob-account-A") {
		t.Fatalf("a re-dispatch must carve vendor-bound state: %s", mustJSONString(second))
	}
	if !strings.Contains(mustJSONString(second), "answer") {
		t.Fatalf("portable content must survive the carve: %s", mustJSONString(second))
	}
	if !strings.Contains(string(rl.originalPayload), "blob-account-A") {
		t.Fatal("the original payload bytes must never be mutated")
	}
}

// TestVendorBoundCarveRetryOnce pins the invalid_encrypted_content
// corrective (NENYA-482, LiteLLM #56096 precedent): a 400 naming
// invalid_encrypted_content is failover-induced, not a client fault — the
// loop carves the vendor-bound state and re-dispatches to the SAME target
// exactly once. A second such 400 falls through to the normal sweep (no
// carve loop).
func TestVendorBoundCarveRetryOnce(t *testing.T) {
	var dispatches atomic.Int64
	var secondBody atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := dispatches.Add(1)
		body, _ := io.ReadAll(r.Body)
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid value: 'encrypted_content'. Item 1 of input cannot be decrypted by this organization.","code":"invalid_encrypted_content"}}`))
			return
		}
		secondBody.Store(string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"done"}}]}`))
	}))
	t.Cleanup(srv.Close)

	cfg := testConfigForVendorBound(t, srv.URL)
	gw := newGatewayForVendorBound(t, cfg)
	p := &Proxy{}
	p.StoreGateway(gw)

	target := routing.UpstreamTarget{
		Provider:   "test-provider-0",
		Model:      "gpt-4o",
		CoolKey:    "test-agent:test-provider-0:gpt-4o",
		URL:        srv.URL + "/v1/chat/completions",
		Credential: "test-token",
		MaxOutput:  4096,
	}
	payloadBytes := []byte(vendorBoundRetryPayload)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payloadBytes))
	rec := httptest.NewRecorder()

	opts := forwardOptions{
		Targets:    []routing.UpstreamTarget{target},
		Payload:    mustDecode(t, vendorBoundRetryPayload),
		AgentName:  "test-agent",
		MaxRetries: 4,
	}
	rl, err := newRetryLoop(p, gw, rec, r, opts)
	if err != nil {
		t.Fatalf("newRetryLoop: %v", err)
	}

	// Dispatch 1: the vendor-bound payload → invalid_encrypted_content 400.
	action := p.prepareAndSend(gw, r, dispatchParams{
		Idx: 0, Targets: opts.Targets, Target: target,
		Payload:  mustDecode(t, vendorBoundRetryPayload),
		Cooldown: 0, TokenCount: 0, AgentName: "test-agent", APIKey: nil,
		Streaming: false, SourceFormat: "openai",
	})
	if action.Kind != actionError {
		t.Fatalf("dispatch 1 Kind = %v, want actionError", action.Kind)
	}

	// The corrective must fire once and re-enter the loop without backoff.
	if signal := rl.handleActionError(0, target, action); signal != retrySignalRetry {
		t.Fatalf("signal = %v, want retrySignalRetry (invalid_encrypted_content is failover-induced: carve + resend once)", signal)
	}
	cp := rl.correctivePayload()
	if cp == nil {
		t.Fatal("a corrective lineage must exist after the carve retry")
	}
	if strings.Contains(mustJSONString(cp), "blob-account-A") {
		t.Fatalf("the corrective lineage must be carved: %s", mustJSONString(cp))
	}
	if !strings.Contains(mustJSONString(cp), "answer") {
		t.Fatalf("portable content must survive the carve: %s", mustJSONString(cp))
	}
	if dispatches.Load() != 1 {
		t.Fatalf("upstream dispatches = %d, want 1 (the retry re-enters the loop, not yet sent)", dispatches.Load())
	}

	// Dispatch 2 (the carved lineage) succeeds against the upstream.
	action2 := p.prepareAndSend(gw, r, dispatchParams{
		Idx: 0, Targets: opts.Targets, Target: target,
		Payload:  cp,
		Cooldown: 0, TokenCount: 0, AgentName: "test-agent", APIKey: nil,
		Streaming: false, SourceFormat: "openai",
	})
	if action2.Kind == actionError {
		t.Fatalf("dispatch 2 Kind = actionError, want a served outcome against the carved payload: %v", action2.SkipReason)
	}
	if dispatches.Load() != 2 {
		t.Fatalf("upstream dispatches = %d, want 2 (original + carved resend)", dispatches.Load())
	}
	echoed, _ := secondBody.Load().(string)
	if strings.Contains(echoed, "blob-account-A") {
		t.Fatalf("the re-dispatched body must be carved: %s", echoed)
	}

	// A SECOND invalid_encrypted_content falls through (once-only): the
	// carve corrective must not loop.
	action3 := p.prepareAndSend(gw, r, dispatchParams{
		Idx: 0, Targets: opts.Targets, Target: target,
		Payload:  mustDecode(t, vendorBoundRetryPayload),
		Cooldown: 0, TokenCount: 0, AgentName: "test-agent", APIKey: nil,
		Streaming: false, SourceFormat: "openai",
	})
	if rl.vendorBoundCorrectiveRetry(0, target, action3) {
		t.Fatal("the carve corrective must fire exactly once per request")
	}
}

// --- harness helpers -----------------------------------------------------

func testConfigForVendorBound(t *testing.T, url string) *config.Config {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: url + "/v1/chat/completions", AuthStyle: "none",
			RetryablePhrases: []string{"zzz-no-match"}},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 4,
			Models:     []config.AgentModel{{Provider: "test-provider-0", Model: "gpt-4o"}},
		},
	}
	return cfg
}

func newGatewayForVendorBound(t *testing.T, cfg *config.Config) *gateway.NenyaGateway {
	t.Helper()
	secrets := &config.SecretsConfig{
		ClientToken:  "tok-client-0123456789abcdef",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "tok-test-0123456789abcdef", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	return gw
}

func mustJSONString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func mustDecode(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return m
}
