package proxy

// Pins NENYA-398 (surface the earliest recovery instant on bench-driven
// rejections) — remediation of review round 1 (ses_d95193933ffeg4ySjVDz287icd):
// the original pin's scoped-429 lock horizon was the backoff ladder's
// level-0 step (~500ms ± jitter) and its recover_at future-assert lost to
// second-truncation plus decode latency in ~50% of wall-clock phases (7/16
// FAIL; a fresh full-suite -race run aggregate-FAILED on the committed
// tree). The fixtures now use horizons that dwarf truncation and decode
// latency: (1) the quota-class classifier branch (400 + quota body →
// quotaBaseMs ~60s) for the surface pin; (2) an upstream-declared window
// (Retry-After folded into the model lock at bench time — the round-1
// MAJOR remediation) for the plumbing pin. Guards give the pin its
// promised discriminative power: the SAME 413 branch with a context-fit
// exclusion driven by a tiny fixture MaxContext (no lock → no fields) and
// the empty-models 422 (no fields). Both pins drive the real HTTP surface
// (ServeHTTP) through a local chain builder (the shared budgetChainProxy
// helper pins no MaxContext, so its fixture cannot produce the
// context-fit exclusion the guard needs).

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

// hintBody extracts error_kind and the two NENYA-398 fields from a
// structured rejection.
type hintBody struct {
	Error struct {
		RetryAfterSeconds int    `json:"retry_after_seconds"`
		RecoverAt         string `json:"recover_at"`
	} `json:"error"`
	Kind string `json:"error_kind"`
}

func decodeHint(t *testing.T, body []byte) hintBody {
	t.Helper()
	var b hintBody
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
	return b
}

func assertNoHorizon(t *testing.T, b hintBody, why string) {
	t.Helper()
	if b.Error.RetryAfterSeconds != 0 || b.Error.RecoverAt != "" {
		t.Fatalf("%s: must not invent a horizon (retry_after_seconds=%d recover_at=%q)", why, b.Error.RetryAfterSeconds, b.Error.RecoverAt)
	}
}

// modelLockChain builds a single-target chain whose agent model carries
// the given MaxContext (0 = unknown → no context-fit exclusion), with a
// deterministic primary-token auth pair. Mirrors budgetChainProxy's
// construction with the MaxContext axis the NENYA-398 guards need.
func modelLockChain(t *testing.T, upstreamURL string, maxContext int) (*Proxy, *gateway.NenyaGateway) {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Governance.MaxRetryAttempts = 1
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {URL: upstreamURL, AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {Strategy: "fallback", Models: []config.AgentModel{{
			Provider:   "p1",
			Model:      "test-model",
			MaxContext: maxContext,
		}}},
	}
	secrets := &config.SecretsConfig{ClientToken: chargingToken, ProviderKeys: map[string]string{}}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p, gw
}

func authedRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+chargingToken)
	return req
}

func TestModelLockRejectionCarriesRecoveryInstant(t *testing.T) {
	p, gw := modelLockChain(t, "http://unused.invalid", 200)

	// GUARD A (same 413 branch, no lock): the long payload exceeds the
	// fixture MaxContext (200 → ~150-token input budget) — a bare
	// context-fit 413 must carry NO horizon. This is the discriminative
	// guard the amended pin contract promised (a future edit attaching
	// horizons without a lock fails here).
	longBody := fmt.Sprintf(`{"model":"test-agent","stream":false,"max_tokens":16,"messages":[{"role":"user","content":"%s"}]}`, strings.Repeat("please tell me a long story about dragons and castles ", 60))
	guardA := httptest.NewRecorder()
	p.ServeHTTP(guardA, authedRequest(t, longBody))
	if guardA.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("guard A: expected the context-fit 413, got %d: %s", guardA.Code, guardA.Body.String())
	}
	assertNoHorizon(t, decodeHint(t, guardA.Body.Bytes()), "guard A: a context-fit 413 with no model lock")

	// MAIN: a quota-class bench writes a ~60s model lock (the classifier's
	// quotaBaseMs at backoff level 0 ± 5% jitter — dwarfs truncation and
	// decode latency, unlike the round-1 pin's ~500ms 429 ladder step).
	gw.AgentState.RecordFailureWithStatus(routing.UpstreamTarget{CoolKey: "test-agent:p1:test-model"}, 400, `quota exhausted: insufficient remaining quota for "model": "test-model"`)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, authedRequest(t, `{"model":"test-agent","stream":false,"messages":[{"role":"user","content":"hi"}]}`))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("the model-lock rejection must keep the 413 payload_too_large contract (handleEmptyAgentTargets' all-models-excluded branch), got %d: %s", rec.Code, rec.Body.String())
	}
	b := decodeHint(t, rec.Body.Bytes())
	if b.Kind != "payload_too_large" {
		t.Fatalf("expected error_kind=payload_too_large, got %q", b.Kind)
	}
	if b.Error.RetryAfterSeconds < 55 {
		t.Fatalf("a model-bench rejection must surface the earliest recovery instant (retry_after_seconds=%d, recover_at=%q)", b.Error.RetryAfterSeconds, b.Error.RecoverAt)
	}
	ra, err := time.Parse(time.RFC3339, b.Error.RecoverAt)
	if err != nil || !ra.After(time.Now()) {
		t.Fatalf("recover_at must parse as a future RFC3339 instant, got %q (err=%v)", b.Error.RecoverAt, err)
	}

	// GUARD B (different branch, no lock): a configured agent with zero
	// models is the 422 no-models case — no horizon may be invented.
	cfg := testutil.MinimalConfig()
	cfg.Bouncer.Enabled = config.PtrTo(false)
	cfg.Agents = map[string]config.AgentConfig{"empty-agent": {Strategy: "fallback"}}
	gw2 := gateway.New(context.Background(), *cfg, &config.SecretsConfig{ClientToken: chargingToken, ProviderKeys: map[string]string{}},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw2.Shutdown(context.Background()) })
	p2 := &Proxy{}
	p2.StoreGateway(gw2)
	guardB := httptest.NewRecorder()
	p2.ServeHTTP(guardB, authedRequest(t, `{"model":"empty-agent","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if guardB.Code != http.StatusUnprocessableEntity {
		t.Fatalf("guard B: expected the 422 no-models contract, got %d: %s", guardB.Code, guardB.Body.String())
	}
	assertNoHorizon(t, decodeHint(t, guardB.Body.Bytes()), "guard B: the 422 no-models rejection")
}

func TestModelLockCarriesUpstreamWindow(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			// First (only) dispatch: an upstream-declared window (45s).
			// The proxy's derive429Cooldown folds it into the bench; the
			// retry wait is capped at maxRetryBackoff (5s).
			w.Header().Set("Retry-After", "45")
			http.Error(w, `rate limit exceeded`, http.StatusTooManyRequests)
			return
		}
		t.Errorf("unexpected extra dispatch: the single-target chain must exhaust after the benched 429")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	t.Cleanup(up.Close)

	// MaxContext 0 (unknown): the context-fit check cannot exclude, so the
	// ONLY path into the 413 branch is the model lock.
	p, _ := modelLockChain(t, up.URL, 0)

	// Phase 1: the 429 benches the target (the derived cooldown — the
	// configured agent cooldown vs the upstream window, longest wins —
	// extends the model lock); the single-target chain then exhausts (the
	// 503 provider_error contract, unchanged).
	rec1 := httptest.NewRecorder()
	p.ServeHTTP(rec1, authedRequest(t, `{"model":"test-agent","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if rec1.Code != http.StatusServiceUnavailable {
		t.Fatalf("phase 1: expected the exhausted-503 contract, got %d: %s", rec1.Code, rec1.Body.String())
	}

	// Phase 2: the model lock now carries the upstream window (monotonic
	// fold over the ~500ms ladder step) — the builder drops the locked
	// target into the 413 branch, which must surface the upstream budget,
	// not a ladder step the freshness gate would drop.
	rec2 := httptest.NewRecorder()
	p.ServeHTTP(rec2, authedRequest(t, `{"model":"test-agent","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("phase 2: expected the bench-driven 413, got %d: %s", rec2.Code, rec2.Body.String())
	}
	b := decodeHint(t, rec2.Body.Bytes())
	if b.Error.RetryAfterSeconds < 40 {
		t.Fatalf("the surfaced horizon must fold the upstream-declared window (retry_after_seconds=%d, recover_at=%q); the backoff ladder alone is a sub-second step that the freshness gate drops", b.Error.RetryAfterSeconds, b.Error.RecoverAt)
	}
	ra, err := time.Parse(time.RFC3339, b.Error.RecoverAt)
	if err != nil || !ra.After(time.Now()) {
		t.Fatalf("recover_at must parse as a future RFC3339 instant, got %q (err=%v)", b.Error.RecoverAt, err)
	}
}
