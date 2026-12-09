package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/routing"
)

// Gateway Hardening II (work item e0b02d44): /proxy/* SSE streams must await
// the first effective frame before the first client write — a pre-content
// error payload re-enters the retry budget and is charged to the guilty
// provider, never forwarded as a poisoned 200.

func passthroughHeadAwaitProxy(t *testing.T, providers map[string]*config.Provider) *Proxy {
	t.Helper()
	cfg := config.Config{
		Server: config.ServerConfig{MaxBodyBytes: 10 << 20},
		Governance: config.GovernanceConfig{
			RatelimitMaxRPM: config.PtrTo(10000),
			RatelimitMaxTPM: config.PtrTo(1000000),
		},
	}
	logger := infra.SetupLogger(false)
	metrics := infra.NewMetrics()
	gw := &gateway.NenyaGateway{
		Config:      cfg,
		Secrets:     &config.SecretsConfig{ClientToken: "client-token"},
		Client:      http.DefaultClient,
		Providers:   providers,
		RateLimiter: infra.NewRateLimiter(10000, 1000000),
		Stats:       infra.NewUsageTracker(),
		Metrics:     metrics,
		AgentState:  routing.NewAgentStateWithConfig(logger, metrics, &cfg.Governance, nil),
		Logger:      logger,
	}
	proxy := &Proxy{}
	proxy.StoreGateway(gw)
	return proxy
}

func passthroughSSEUpstream(t *testing.T, handler func(w http.ResponseWriter, hits *atomic.Int32)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		handler(w, &hits)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// TestPassthroughSSEHeadAwaitRecoversErrorHead pins the failover: the first
// attempt's stream head is an error payload; the second attempt is healthy.
// The client sees only the healthy stream.
func TestPassthroughSSEHeadAwaitRecoversErrorHead(t *testing.T) {
	srv, hits := passthroughSSEUpstream(t, func(w http.ResponseWriter, hits *atomic.Int32) {
		if hits.Load() == 1 {
			w.Header().Set("X-Upstream-Marker", "attempt-1")
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, `data: {"type":"error","error":{"type":"upstream_crash","message":"head failure"}}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"type":"message_start"}`+"\n\n")
		_, _ = fmt.Fprint(w, `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`+"\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if got := hits.Load(); got != 2 {
		t.Fatalf("upstream hits = %d, want 2 (the error head must re-enter the retry budget)", got)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if strings.Contains(out, "upstream_crash") {
		t.Fatalf("the error head leaked to the client:\n%s", out)
	}
	if !strings.Contains(out, `"hi"`) {
		t.Fatalf("healthy stream missing:\n%s", out)
	}
	// Attempt 1's headers are not forwarded: CopyHeaders runs after the
	// guard on the final attempt only.
	if rec.Header().Get("X-Upstream-Marker") != "" {
		t.Fatalf("failed attempt's headers leaked onto the committed stream")
	}
}

// TestPassthroughSSEHeadAwaitExhaustionSurfacesStructuredError pins the
// exhaustion path: every attempt fails at the head — the client gets a
// structured 502, never a committed 200 with the error frame.
func TestPassthroughSSEHeadAwaitExhaustionSurfacesStructuredError(t *testing.T) {
	srv, hits := passthroughSSEUpstream(t, func(w http.ResponseWriter, hits *atomic.Int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"type":"error","error":{"type":"overloaded_error","message":"head failure"}}`+"\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if got := hits.Load(); got != 3 {
		t.Fatalf("upstream hits = %d, want exactly the outer budget (3)", got)
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("poisoned 200 committed; body:\n%s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "error_kind") {
		t.Fatalf("status %d without a structured error payload: %s", rec.Code, rec.Body.String())
	}
	// Attempt 1's upstream headers must not contaminate the 502.
	if rec.Header().Get("X-Upstream-Marker") != "" {
		t.Fatalf("failed attempt's headers leaked onto the 502")
	}
}

// TestPassthroughSSEHeadAwaitRefusalExhaustionKind pins the honest error
// kind on the passthrough route too: refusal exhaustion is policy_refusal.
func TestPassthroughSSEHeadAwaitRefusalExhaustionKind(t *testing.T) {
	srv, hits := passthroughSSEUpstream(t, func(w http.ResponseWriter, _ *atomic.Int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, `data: {"type":"message_delta","delta":{"stop_reason":"refusal"}}`+"\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if got := hits.Load(); got != 3 {
		t.Fatalf("upstream hits = %d, want the full budget", got)
	}
	if !strings.Contains(rec.Body.String(), `"error_kind":"policy_refusal"`) {
		t.Fatalf("status %d body %s, want policy_refusal kind", rec.Code, rec.Body.String())
	}
}

// TestPassthroughSSEHeadAwaitHandshakeOnlyStreamStillForwards pins the
// commit bound: a stream that never decides (handshake/undetermined frames
// only, then EOF) forwards as today — the await must not turn a clean but
// output-less stream into a 502 (the NENYA-160 always-on counter owns that
// signal, not the head await).
func TestPassthroughSSEHeadAwaitHandshakeOnlyStreamStillForwards(t *testing.T) {
	srv, _ := passthroughSSEUpstream(t, func(w http.ResponseWriter, _ *atomic.Int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"type\":\"message_delta\"}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (undetermined-at-EOF commits): %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "message_stop") {
		t.Fatalf("frames lost:\n%s", rec.Body.String())
	}
}

// Keepalive/comment lines and unknown frames are undetermined: the await
// keeps buffering until a decision or a bound — never commits early.
func TestPassthroughSSEHeadAwaitKeepsBufferingOnKeepalives(t *testing.T) {
	srv, _ := passthroughSSEUpstream(t, func(w http.ResponseWriter, _ *atomic.Int32) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, ": keepalive\n\n")
		_, _ = fmt.Fprint(w, `data: {"type":"ping"}`+"\n\n")
		_, _ = fmt.Fprint(w, `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"after keepalives"}}`+"\n\n")
	})
	provider := &config.Provider{
		Name:           "anthropic",
		URL:            srv.URL + "/v1/messages",
		BaseURL:        srv.URL,
		APIKey:         "test-key",
		AuthStyle:      "bearer",
		TimeoutSeconds: 30,
	}
	p := passthroughHeadAwaitProxy(t, map[string]*config.Provider{provider.Name: provider})

	req := httptest.NewRequest(http.MethodPost, "/proxy/anthropic/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer client-token")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, "after keepalives") {
		t.Fatalf("post-keepalive output missing:\n%s", out)
	}
}
