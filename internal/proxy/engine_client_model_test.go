package proxy

// Pins NENYA-410 (model-aware client resolution for the engine chain):
// the engine chain must resolve its dispatch client with the TARGET'S
// MODEL so reasoning-capable engine models ride the reasoning-class
// header-wait headroom (gw.ReasoningClient,
// governance.reasoning_header_wait_seconds, default 600s) instead of the
// fleet client's 30s. Pre-fix the wiring (bouncer summarize →
// pipeline.CallEngineChain(ctx, b.gw.ClientFor, …)) resolved by provider
// only, so a reasoning engine model sat silent past the fleet header
// wait, the transport timed out, and the chain fell through (or failed
// outright on a single-target chain) even though the operator's
// reasoning headroom knob says the model legitimately waits minutes.
// The pin drives the REAL production entry (BouncerInterceptor.Process →
// summarize → CallEngineChain) against a real gateway whose two dispatch
// clients are replaced by recording spies — it compiles and runs RED
// against the pre-fix wiring without depending on the new signature.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/testutil"
)

type countingTransport struct {
	inner  http.RoundTripper
	served *atomic.Int32
}

func (t *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.served.Add(1)
	return t.inner.RoundTrip(r)
}

func TestEngineChainResolvesReasoningHeadroomClient(t *testing.T) {
	var fleetServed, reasoningServed atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"summarized body"}}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`)
	}))
	defer up.Close()

	cfg := testutil.MinimalConfig()
	cfg.Bouncer.Enabled = config.PtrTo(true)
	cfg.Bouncer.Engine = config.EngineRef{
		Provider: "eng",
		Model:    "deepseek-r1",
		ResolvedTargets: []config.EngineTarget{{
			Engine:   config.EngineConfig{Provider: "eng", Model: "deepseek-r1"},
			Provider: &config.Provider{Name: "eng", URL: up.URL + "/v1/chat/completions"},
		}},
	}
	cfg.Providers = map[string]config.ProviderConfig{
		"eng": {URL: up.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	gw := gateway.New(context.Background(), *cfg, &config.SecretsConfig{ClientToken: chargingToken, ProviderKeys: map[string]string{}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })

	// Replace the two dispatch clients with recording spies (exported
	// fields; the providers carry no transport overrides, so
	// ClientFor("eng") resolves exactly g.Client and ClientForTarget's
	// reasoning branch selects exactly g.ReasoningClient).
	gw.Client = &http.Client{Transport: &countingTransport{inner: http.DefaultTransport, served: &fleetServed}}
	gw.ReasoningClient = &http.Client{Transport: &countingTransport{inner: http.DefaultTransport, served: &reasoningServed}}
	gw.ProviderClients = map[string]*http.Client{}

	b := NewBouncerInterceptor(gw, slog.New(slog.NewTextHandler(io.Discard, nil)))
	text := strings.Repeat("please redact this credential-laden paragraph. ", 40)
	req := &pipeline.InterceptRequest{
		Payload:    map[string]any{"model": "test-agent", "messages": []any{map[string]any{"role": "user", "content": text}}},
		Messages:   []map[string]any{{"role": "user", "content": text}},
		AgentName:  "test-agent",
		Agent:      &config.AgentConfig{},
		SoftLimit:  10,
		TokenCount: 500,
		HardLimit:  100000,
	}
	if _, err := b.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}

	if reasoningServed.Load() != 1 || fleetServed.Load() != 0 {
		t.Fatalf("the engine dispatch for a reasoning-capable model must ride the reasoning headroom client (reasoning=%d fleet=%d); pre-fix the provider-only resolver served the fleet client and a reasoning model timed out at the fleet header wait", reasoningServed.Load(), fleetServed.Load())
	}
}
