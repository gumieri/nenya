package proxy

// Pins NENYA-398 (surface the earliest recovery instant on bench-driven
// rejections): when every target of an agent is model-locked, the client
// rejection (413 payload_too_large — handleEmptyAgentTargets'
// all-models-excluded branch; the status/kind contract is unchanged by this
// issue) must carry the earliest model-lock expiry as a machine-readable
// retry horizon. The horizon already exists internally — the scoped-429
// classifier writes modelLocks (NENYA-170) under the canonical CoolKey
// (NENYA-395) — but pre-fix it reached no client, leaving a transient bench
// indistinguishable from a context-fit exclusion. Guards: an agent with
// nothing locked (unknown/empty agent) must NOT invent a horizon. The pin
// drives the real HTTP surface (ServeHTTP), so it binds whichever site
// renders the rejection.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/routing"
)

func TestModelLockRejectionCarriesRecoveryInstant(t *testing.T) {
	p, gw := budgetChainProxy(t, []config.ProviderConfig{{URL: "http://unused.invalid", AuthStyle: "none"}}, config.ApiKey{}, 600, 10_000_000)
	shortRequest := func(model string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", budgetRequest().Header.Get("Authorization"))
		return req
	}

	// Model-lock the target's canonical CoolKey: a scoped 429 (NENYA-170
	// classifier) writes the lock under the canonical key (NENYA-395).
	gw.AgentState.RecordFailureWithStatus(routing.UpstreamTarget{CoolKey: "test-agent:p1:test-model"}, 429, `rate limit exceeded for "model": "test-model"`)

	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, shortRequest("test-agent"))

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("the model-lock rejection must keep the 413 payload_too_large contract (handleEmptyAgentTargets' all-models-excluded branch), got %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Error struct {
			RetryAfterSeconds int    `json:"retry_after_seconds"`
			RecoverAt         string `json:"recover_at"`
		} `json:"error"`
		Kind string `json:"error_kind"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	if body.Kind != "payload_too_large" {
		t.Fatalf("expected error_kind=payload_too_large, got %q", body.Kind)
	}
	if body.Error.RetryAfterSeconds < 1 {
		t.Fatalf("a model-bench rejection must surface the earliest recovery instant (retry_after_seconds=%d, recover_at=%q); pre-fix the lock horizon sat unused in the circuit breaker and a transient bench was indistinguishable from a deployment gap", body.Error.RetryAfterSeconds, body.Error.RecoverAt)
	}
	ra, err := time.Parse(time.RFC3339, body.Error.RecoverAt)
	if err != nil || !ra.After(time.Now()) {
		t.Fatalf("recover_at must parse as a future RFC3339 instant, got %q (err=%v)", body.Error.RecoverAt, err)
	}

	// Guard: an agent with nothing locked must NOT invent a horizon.
	guard := httptest.NewRecorder()
	p.ServeHTTP(guard, shortRequest("no-such-agent"))
	var guardBody struct {
		Error struct {
			RetryAfterSeconds int    `json:"retry_after_seconds"`
			RecoverAt         string `json:"recover_at"`
		} `json:"error"`
	}
	if err := json.Unmarshal(guard.Body.Bytes(), &guardBody); err != nil {
		t.Fatalf("decode guard response %q: %v", guard.Body.String(), err)
	}
	if guardBody.Error.RetryAfterSeconds != 0 || guardBody.Error.RecoverAt != "" {
		t.Fatalf("a rejection with no model lock must not invent a recovery horizon (retry_after_seconds=%d recover_at=%q)", guardBody.Error.RetryAfterSeconds, guardBody.Error.RecoverAt)
	}
}
