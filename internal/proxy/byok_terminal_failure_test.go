package proxy

// Pins for 5db600d1 (AUD-14): terminal provider-fault STATE WRITES must
// stand down on caller-funded (BYOK) dispatches. A BYOK failure is
// evidence about the CALLER's credential, never the shared account's
// (NENYA-195). The enforcement point is the AgentState wrapper
// (routing/targets.go: RecordFailure/RecordFailureWithStatus/
// ActivateCooldown all check target.BYOK) — these pins are the
// end-to-end regression pins on that stand-down across the four
// terminal families (mutation MR-Y binds them: dropping the wrapper's
// BYOK check turns every BYOK leg RED). The fix commit itself gates the
// ONE terminal write that bypasses the wrapper — recordRetryable4xx's
// direct CB.RecordOpaqueFailure — which is counter-only (no threshold
// contribution) and therefore structurally pinned, not behaviorally
// (disclosed; the same class as the 823eaaa7 finding-2 precedent). The
// failover-freedom evidence (the retry loop's chargedThisSweep flag) is
// deliberately orthogonal: failover after a real fault is desired for
// BYOK too; only the shared-state writes are gated. A persistently
// failing BYOK target therefore runs the retry ladder to its budget
// instead of being exhausted early by the breaker — the assertions are
// DIFFERENTIAL (request 2 must dispatch again), not exact counts.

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
	"github.com/nenya/internal/testutil"
)

// newBYOKChargingProxy builds a full front-door gateway with BYOK
// enabled (the caller's key carries the byok permission; the provider
// opts in via allow_byok) and a FailureThreshold of 1, so ONE charged
// failure benches the target for subsequent requests.
func newBYOKChargingProxy(t *testing.T, url string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.BYOK = &config.BYOKConfig{Enabled: true, Header: config.DefaultBYOKHeader}
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: url + "/v1/chat/completions", AuthStyle: "none", AllowBYOK: config.PtrTo(true)},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:         "fallback",
			FailureThreshold: 1, // one charged failure opens the breaker
			Models:           []config.AgentModel{{Provider: "test-provider-0", Model: "test-model"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  chargingToken,
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: chargingToken, Roles: []string{"user"}, Permissions: map[string]any{"byok": true}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

// byokTerminalLegs name the terminal families the fix covers, each a
// distinct charge site: a 5xx error action (the classification ladder),
// a transport error at dispatch (recordNetworkError), a 200 body that is
// terminal garbage (the non-streaming handle branches), and a transport
// error at the stream head (the streaming head-probe charge).
func byokTerminalLegs() map[string]func(w http.ResponseWriter, r *http.Request) {
	return map[string]func(w http.ResponseWriter, r *http.Request){
		"500-error-action": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
		},
		"transport-error": func(w http.ResponseWriter, r *http.Request) {
			panic(http.ErrAbortHandler) // kill the connection before any bytes
		},
		"embedded-200-garbage": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "completely not json")
		},
	}
}

// chargingChatRequestWithBYOK is chargingChatRequest plus the BYOK
// credential header (the pin's caller-funded requests); the control row
// uses the plain chargingChatRequest so the shared credential serves.
func chargingChatRequestWithBYOK(t *testing.T, p *Proxy, stream bool) *httptest.ResponseRecorder {
	t.Helper()
	payload := `{"model":"test-agent","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	if !stream {
		payload = `{"model":"test-agent","messages":[{"role":"user","content":"hi"}]}`
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer "+chargingToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(config.DefaultBYOKHeader, "caller-key-1")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

// assertNotBenched runs the three-request sequence that pins the
// cross-tenant contract: (1) a BYOK request hits a terminal failure —
// the shared breaker must NOT be charged; (2) a second BYOK request
// must still dispatch (the caller is not self-benched); (3) a SHARED
// request must also still dispatch — the decisive assertion, since the
// dispatch-side breaker gate exempts BYOK targets from the shared
// circuit: only a SHARED request observes a wrongly charged breaker.
func assertNotBenched(t *testing.T, p *Proxy, hits *atomic.Int32, stream bool) {
	t.Helper()
	chargingChatRequestWithBYOK(t, p, stream) // request 1: BYOK terminal failure
	h1 := hits.Load()
	if h1 < 1 {
		t.Fatalf("request 1 must dispatch (hits=%d)", h1)
	}
	chargingChatRequestWithBYOK(t, p, stream) // request 2: the caller is not self-benched
	h2 := hits.Load()
	if h2 <= h1 {
		t.Fatalf("a BYOK terminal failure must not bench the caller: request 2 dispatched %d new times (hits %d -> %d)", h2-h1, h1, h2)
	}
	chargingChatRequest(t, p) // request 3: the SHARED lane must be untouched
	if h3 := hits.Load(); h3 <= h2 {
		t.Fatalf("a BYOK terminal failure must not contaminate the shared breaker: the shared request was benched (hits %d -> %d)", h2, h3)
	}
}

// TestByokTerminalFailureDoesNotBenchTarget pins the stand-down end to
// end across the four terminal families, plus the shared-credential
// control row which MUST bench (the breaker opens on the first charge).
func TestByokTerminalFailureDoesNotBenchTarget(t *testing.T) {
	for name, handler := range byokTerminalLegs() {
		t.Run("byok-"+name, func(t *testing.T) {
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				handler(w, r)
			}))
			defer up.Close()
			assertNotBenched(t, newBYOKChargingProxy(t, up.URL), &hits, false)
		})
	}
	t.Run("byok-stream-head-transport", func(t *testing.T) {
		var hits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			panic(http.ErrAbortHandler) // kill the connection at the stream head
		}))
		defer up.Close()
		assertNotBenched(t, newBYOKChargingProxy(t, up.URL), &hits, true)
	})
	t.Run("shared-500-control", func(t *testing.T) {
		var hits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			http.Error(w, "upstream exploded", http.StatusInternalServerError)
		}))
		defer up.Close()
		// Same gateway shape but the request carries NO BYOK header (the
		// plain charging fixture): the shared credential serves and the
		// terminal failure MUST bench the target after the first charge.
		p := newBYOKChargingProxy(t, up.URL)
		chargingChatRequest(t, p) // request 1: charged, breaker opens
		if hits.Load() != 1 {
			t.Fatalf("control request 1 must dispatch exactly once (hits=%d)", hits.Load())
		}
		chargingChatRequest(t, p) // request 2: benched by the shared breaker
		if hits.Load() != 1 {
			t.Fatalf("a SHARED-credential terminal failure must bench the target (hits=%d, want 1)", hits.Load())
		}
	})
}

// TestBYOK429SparesSharedProviderState pins 88839603's never-charge contract
// for the quota family: a caller-funded dispatch answered 429 by the
// provider is the CALLER's credential illness — the shared provider's
// cooldown/breaker must not move, so the shared credential keeps reaching
// the provider afterwards. The terminal families are pinned separately
// (byokTerminalLegs); this adds the rate-limit leg.
func TestBYOK429SparesSharedProviderState(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		http.Error(w, `{"error":{"message":"quota on the caller credential"}}`, http.StatusTooManyRequests)
	}))
	t.Cleanup(up.Close)
	p := newBYOKChargingProxy(t, up.URL)

	rec := chargingChatRequestWithBYOK(t, p, false)
	if rec.Code != http.StatusTooManyRequests && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected the 429 to surface, got %d: %s", rec.Code, rec.Body.String())
	}
	detail := p.Gateway().AgentState.CBDetailedSnapshot()
	if got := getFailureCountFromSnapshot(detail, "test-agent:test-provider-0:test-model"); got != 0 {
		t.Fatalf("a caller-funded 429 must not charge the shared breaker, got %d failures", got)
	}

	// The shared credential must still reach the provider afterwards —
	// no cooldown benching from the caller-funded failure. The BYOK
	// request's own same-target retry count is retry policy, not
	// never-charge contract, so only the lower bound is asserted.
	chargingChatRequest(t, p)
	if hits.Load() < 2 {
		t.Fatalf("a caller-funded 429 must not bench the target for the shared credential (hits=%d, want >= 2)", hits.Load())
	}
}
