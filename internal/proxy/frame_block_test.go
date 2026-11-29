package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

// NENYA-365 pins (proxy side): a request-frame policy block maps to a
// TERMINAL 400 — the generic transform fallback ("using original
// payload") must never dispatch the violating frame, and failover
// cannot help (the frame is what is refused).

func TestPrepareAndSend_FrameBlockSkipsFallback(t *testing.T) {
	cfg := &config.Config{}
	cfg.Governance.RequestFrame = &config.RequestFrameConfig{Mode: "block"}
	gw := newTestGateway(cfg, map[string]*config.Provider{
		"test-provider": {Name: "test-provider"},
	})
	// Any upstream reach would surface as a different action shape: the
	// sentinel must exit BEFORE the transport and BEFORE the generic
	// fallback marshal.
	gw.Client = &http.Client{
		Transport: &errorRoundTripper{err: context.Canceled},
	}
	gw.RateLimiter = infra.NewRateLimiter(0, 0)

	target := routing.UpstreamTarget{
		Provider:   "test-provider",
		Model:      "test-model",
		CoolKey:    "agent:test-provider:test-model",
		URL:        "http://test-provider/v1/chat/completions",
		Credential: "test-token",
		MaxOutput:  4096,
	}
	payload := map[string]interface{}{
		"model":              "test-model",
		"messages":           []interface{}{},
		"weird_client_field": 1,
	}
	payloadBytes, _ := json.Marshal(payload)
	r, err := http.NewRequestWithContext(context.Background(), "POST", "http://test.com", bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("NewRequestWithContext failed: %v", err)
	}

	p := &Proxy{}
	p.StoreGateway(gw)
	action := p.prepareAndSend(gw, r, dispatchParams{Idx: 0, Targets: []routing.UpstreamTarget{target}, Target: target, Payload: payload, Cooldown: 0, TokenCount: 0, AgentName: "test-agent", APIKey: nil, Streaming: false, SourceFormat: "openai", WindowCompacted: false, UnknownFieldsAudited: nil})
	if action.Kind != actionContinue {
		t.Fatalf("Kind = %v, want actionContinue (skip)", action.Kind)
	}
	if action.SkipReason != "frame_blocked" {
		t.Fatalf("SkipReason = %q, want frame_blocked (a different reason means the sentinel branch did not run)", action.SkipReason)
	}
}

func TestHandleResumeActionFrameBlockedTerminal(t *testing.T) {
	gw := newTestGateway(nil, nil)
	p := &Proxy{}
	p.StoreGateway(gw)
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	opts := forwardOptions{
		Targets:   []routing.UpstreamTarget{{Provider: "prov", Model: "m", CoolKey: "a|x|prov|m"}},
		AgentName: "a",
	}
	rl, err := newRetryLoop(p, gw, rec, r, opts)
	if err != nil {
		t.Fatalf("newRetryLoop: %v", err)
	}
	outcome := rl.handleResumeAction(upstreamAction{Kind: actionContinue, SkipReason: "frame_blocked"})
	if !outcome.handled {
		t.Fatal("frame block was not terminal (would failover)")
	}
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "field policy") {
		t.Fatalf("structured error missing the policy wording: %q", rec.Body.String())
	}
}
