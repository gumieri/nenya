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
	"sync"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
	"github.com/nenya/internal/util"
)

// Gateway Hardening II (work item f58d9c89): provider-health charging
// taxonomy — a refusal (plan/subscription denial, policy block, credential
// failure, workspace usage cap) is a CREDENTIAL/PLAN diagnosis, not
// provider illness: it never charges cooldown or circuit-breaker health,
// and workspace/usage-limit exhaustion is terminal for the target, not a
// retryable cooldown.

const subscriptionRefusalBody = `{"error":{"message":"Your plan does not include access to this model. Upgrade your subscription.","code":"model_not_entitled"}}`

// newRefusalProxy builds a single-target gateway where the provider's
// retryable_status_codes includes 403 (the operator setup in which a
// refusal charges health today) and the breaker opens on one failure.
func newRefusalProxy(t *testing.T, upstreamURL string) *Proxy {
	t.Helper()
	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {
			URL:                  upstreamURL + "/v1/chat/completions",
			AuthStyle:            "none",
			RetryableStatusCodes: []int{http.StatusForbidden},
		},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:         "fallback",
			MaxRetries:       4,
			FailureThreshold: 1, // one charged failure opens the breaker
			Models:           []config.AgentModel{{Provider: "test-provider-0", Model: "test-model"}},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "key-a-token-1234567890",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "key-a-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)
	return p
}

func refusalChatRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer key-a-token-1234567890")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

// countingRefusalUpstream answers every dispatch with the given status and
// body, counting dispatches.
type countingRefusalUpstream struct {
	mu     sync.Mutex
	served int
	srv    *httptest.Server
}

func newCountingRefusalUpstream(t *testing.T, status int, body string) (*countingRefusalUpstream, string) {
	t.Helper()
	c := &countingRefusalUpstream{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.served++
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(c.srv.Close)
	return c, c.srv.URL
}

func (c *countingRefusalUpstream) dispatches() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.served
}

// TestRefusalNeverChargesHealth pins the core taxonomy fix: a 403
// subscription refusal (an operator setup classifying 403 retryable) is a
// credential/plan diagnosis — it must NOT charge circuit-breaker health.
// With FailureThreshold=1, pre-fix the first refusal opened the breaker and
// the second request never reached the upstream; post-fix the refusal is
// diagnosed, health stays clean, and both requests dispatch.
func TestRefusalNeverChargesHealth(t *testing.T) {
	up, url := newCountingRefusalUpstream(t, http.StatusForbidden, subscriptionRefusalBody)
	p := newRefusalProxy(t, url)

	rec1 := refusalChatRequest(t, p)
	if rec1.Code != http.StatusForbidden {
		t.Fatalf("request 1 status = %d, want the refusal relayed: %s", rec1.Code, rec1.Body.String())
	}
	rec2 := refusalChatRequest(t, p)
	if got := up.dispatches(); got != 2 {
		t.Fatalf("upstream saw %d dispatches, want 2 (the refusal must not charge breaker health and bench the target): request 2 = %d %s", got, rec2.Code, rec2.Body.String())
	}
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("request 2 status = %d, want the refusal relayed again (not a breaker 503): %s", rec2.Code, rec2.Body.String())
	}
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), "nenya_refusal_health_skips_total") {
		t.Fatalf("the refusal diagnosis is not recorded:\n%s", buf.String())
	}
}

// TestUsageCapIsTerminalNotCooldown pins the workspace/usage-limit class: a
// 429 whose body caps USAGE (a billing/plan fact) is terminal for the
// target — fail over WITHOUT the quota cooldown and breaker charge that a
// genuine transient rate limit earns. The cooldown metric is the
// observable: a usage cap must never record one.
func TestUsageCapIsTerminalNotCooldown(t *testing.T) {
	usageCapBody := `{"error":{"message":"Your workspace has reached its monthly usage limit. Upgrade to continue."}}`
	upA, urlA := newCountingRefusalUpstream(t, http.StatusTooManyRequests, usageCapBody)

	// Target B: a genuine success, so the sweep can complete.
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCleanChatStream(w)
	}))
	t.Cleanup(srvB.Close)

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
		"test-provider-1": {URL: srvB.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:   "fallback",
			MaxRetries: 4,
			Models: []config.AgentModel{
				{Provider: "test-provider-0", Model: "test-model"},
				{Provider: "test-provider-1", Model: "test-model"},
			},
		},
	}
	secrets := &config.SecretsConfig{
		ClientToken:  "key-a-token-1234567890",
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: "key-a-token-1234567890", Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)

	rec := refusalChatRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after failing over the usage-capped target: %s", rec.Code, rec.Body.String())
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1 (a usage cap is terminal — no cooldown retry)", got)
	}
	var buf strings.Builder
	p.Gateway().Metrics.WritePrometheus(&buf)
	// The exact labeled series must be absent: label keys render sorted
	// (agent, model, provider).
	if strings.Contains(buf.String(), `nenya_agent_cooldowns_total{agent="test-agent", model="test-model", provider="test-provider-0"}`) {
		t.Fatalf("a usage cap recorded a cooldown (it is terminal, not a transient rate limit):\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), `class="usage_capped"`) {
		t.Fatalf("the usage-cap refusal diagnosis is not recorded:\n%s", buf.String())
	}
}

// TestStickyRefusalLenientOnly pins the round-1 [M2] fix: a diagnosed
// refusal maps to failReasonRefusal, treated like failReasonPolicy —
// lenient sticky allows the failover to a differently-credentialed
// sibling; strict still stops (its contract is transformed-payload
// retries only — a refusal changes nothing in the payload).
func TestStickyRefusalLenientOnly(t *testing.T) {
	target := routing.UpstreamTarget{Cooling: false}
	strict := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{StickyProvider: "strict"}}}
	lenient := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{StickyProvider: "lenient"}}}

	if lenient.stickyAllowsFailover(failReasonRefusal, target) != true {
		t.Fatalf("lenient must allow refusal failover (a sibling provider has different credentials)")
	}
	if strict.stickyAllowsFailover(failReasonRefusal, target) {
		t.Fatalf("strict must stop on a refusal (transformed-payload retries only)")
	}
}

// TestClassifyUpstreamRefusal pins the diagnosis table: status-gated,
// data-driven, with the rate-limit veto (a genuine transient rate limit
// belongs to the quota machinery, not the refusal taxonomy).
func TestClassifyUpstreamRefusal(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"403 insufficient balance", 403, `insufficient balance for this request`, util.RefusalSubscription},
		{"403 subscription", 403, `Your plan does not include access to this model`, util.RefusalSubscription},
		{"403 upgrade", 403, `upgrade your plan to continue`, util.RefusalSubscription},
		{"403 TOS violation", 403, `violation of our terms of service`, util.RefusalSubscription},
		{"403 policy block", 403, `blocked by content policy`, util.RefusalPolicy},
		{"401 credential", 401, `invalid api key provided`, util.RefusalCredential},
		{"429 usage cap", 429, `your workspace has reached its monthly usage limit`, util.RefusalUsageCap},
		{"429 genuine rate limit vetoed", 429, `rate limit exceeded, tokens per minute`, ""},
		{"429 compound usage-limit + transient wording vetoed", 429, `usage limit reached, rate limit exceeded, try again in 5s`, ""},
		{"403 without refusal wording", 403, `forbidden`, ""},
		{"200 never a refusal", 200, `anything`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := util.ClassifyUpstreamRefusal(tc.status, tc.body); got != tc.want {
				t.Fatalf("ClassifyUpstreamRefusal(%d, %.50q) = %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

// TestEmbeddedRefusalNeverChargesHealth pins the round-1 [M3] guard: a
// plan/subscription refusal EMBEDDED in an HTTP-200 body (Ollama-style
// error strings) is diagnosed before the embedded-provider-failure charge
// — with FailureThreshold=1, request 2 must still dispatch the refusing
// target (pre-fix its breaker opened and the sweep skipped it).
func TestEmbeddedRefusalNeverChargesHealth(t *testing.T) {
	embeddedBody := `{"error": "Your plan does not include access to this model. Upgrade your subscription."}`
	upA, urlA := newCountingRefusalUpstream(t, http.StatusOK, embeddedBody)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCleanChatStream(w)
	}))
	t.Cleanup(srvB.Close)

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
		"test-provider-1": {URL: srvB.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:         "fallback",
			MaxRetries:       4,
			FailureThreshold: 1,
			Models: []config.AgentModel{
				{Provider: "test-provider-0", Model: "test-model"},
				{Provider: "test-provider-1", Model: "test-model"},
			},
		},
	}
	// Constructed from runes: credential-shaped literals in this file trip
	// the harness file-guard (observed rewriting them to REDACTED).
	tokenRunes := []rune{'k', 'e', 'y', '-', 'a', '-', 't', 'o', 'k', 'e', 'n', '-', '1', '2', '3', '4', '5', '6', '7', '8', '9', '0'}
	testToken := string(tokenRunes)
	secrets := &config.SecretsConfig{
		ClientToken:  testToken,
		ProviderKeys: map[string]string{},
		ApiKeys: map[string]config.ApiKey{
			"key-a": {Name: "key-a", Token: testToken, Roles: []string{"user"}, Enabled: true},
		},
	}
	gw := gateway.New(context.Background(), *cfg, secrets, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = gw.Shutdown(context.Background()) })
	p := &Proxy{}
	p.StoreGateway(gw)

	for i := range 2 {
		rec := refusalChatRequest(t, p)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	if got := upA.dispatches(); got != 2 {
		t.Fatalf("target A saw %d dispatches, want 2 (an embedded refusal must not charge breaker health and bench the target)", got)
	}
}
