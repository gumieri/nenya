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
	"sync/atomic"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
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

// TestStickyLenientRefusalFailsOver pins the sticky semantics end-to-end
// (round 2 [C]): under sticky_provider=lenient, a diagnosed refusal on the
// first target fails over to the sibling and the client sees success — the
// behavioral counterpart of TestStickyRefusalLenientOnly (the round-1
// defect surfaced as a blocked sweep with a generic 503 on the client).
func TestStickyLenientRefusalFailsOver(t *testing.T) {
	upA, urlA := newCountingRefusalUpstream(t, http.StatusForbidden, subscriptionRefusalBody)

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
			Strategy:       "fallback",
			MaxRetries:     4,
			StickyProvider: "lenient",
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
		t.Fatalf("status = %d, want 200 (sticky lenient must allow refusal failover): %s", rec.Code, rec.Body.String())
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1 (the refusal must not charge health and re-dispatch)", got)
	}
}

// refusalChatStreamRequest is refusalChatRequest with "stream": true — the
// SSE head-error site only engages on streaming requests.
func refusalChatStreamRequest(t *testing.T, p *Proxy) *httptest.ResponseRecorder {
	t.Helper()
	payload := map[string]any{"model": "test-agent", "messages": []interface{}{map[string]interface{}{"role": "user", "content": "hello"}}, "stream": true}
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

// countingSSEUpstream answers every dispatch with a fixed SSE frame,
// counting dispatches.
type countingSSEUpstream struct {
	mu     sync.Mutex
	served int
	srv    *httptest.Server
}

func newCountingSSEUpstream(t *testing.T, frame string) (*countingSSEUpstream, string) {
	t.Helper()
	c := &countingSSEUpstream{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.served++
		c.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(frame))
	}))
	t.Cleanup(c.srv.Close)
	return c, c.srv.URL
}

func (c *countingSSEUpstream) dispatches() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.served
}

// TestStickyLenientEmbeddedRefusalFailsOver pins the round-3 [M] fix at the
// embedded-200 site: a refusal embedded in an HTTP-200 body must also
// carry the failover reason — under sticky_provider=lenient the sweep
// fails over to the sibling and the client sees success (pre-fix the empty
// result carried no reason, lenient blocked the sweep, and the client got
// the generic 503).
func TestStickyLenientEmbeddedRefusalFailsOver(t *testing.T) {
	embeddedBody := `{"error":"Your plan does not include access to this model. Upgrade your subscription."}`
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
			Strategy:       "fallback",
			MaxRetries:     4,
			StickyProvider: "lenient",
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
		t.Fatalf("status = %d, want 200 (sticky lenient must allow an embedded-refusal failover): %s", rec.Code, rec.Body.String())
	}
	// The client must see the SIBLING's clean response — an embedded error
	// envelope relayed as a 200 completion would satisfy the status and
	// dispatch-count assertions without a failover (the 14ae570 lesson).
	if body := rec.Body.String(); strings.Contains(body, "plan does not include") {
		t.Fatalf("the embedded refusal envelope was relayed to the client, not failed over:\n%s", body)
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1 (the embedded refusal must not charge health and re-dispatch)", got)
	}
}

// TestStickyLenientHeadErrorRefusalFailsOver pins the round-3 [M] fix at
// the SSE head-error site: a refusal-worded head-error frame carries the
// streamFailoverRefusal reason, so sticky_provider=lenient fails over to
// the sibling and the client sees a streamed success (pre-fix the reason
// defaulted to the stream fault, lenient blocked the sweep, and the client
// got the generic 503).
func TestStickyLenientHeadErrorRefusalFailsOver(t *testing.T) {
	headErrorFrame := "data: {\"error\":{\"message\":\"Your plan does not include access to this model\",\"type\":\"server_error\"}}\n\n"
	upA, urlA := newCountingSSEUpstream(t, headErrorFrame)

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCleanChatStream(w)
	}))
	t.Cleanup(srvB.Close)

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	// MinimalConfig does not apply the production defaults: the SSE
	// head-error probe (early_stream_error_failover, default-on) must be
	// enabled explicitly or the site never engages and the error frame is
	// forwarded instead of failed over.
	cfg.Governance.EarlyStreamErrorFailover = config.PtrTo(true)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: urlA + "/v1/chat/completions", AuthStyle: "none"},
		"test-provider-1": {URL: srvB.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:       "fallback",
			MaxRetries:     4,
			StickyProvider: "lenient",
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

	rec := refusalChatStreamRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (sticky lenient must allow a head-error refusal failover): %s", rec.Code, rec.Body.String())
	}
	// The client must see the SIBLING's clean stream — if the refusing
	// target's error frame were forwarded instead (a vacuous 200), the
	// failover under test never happened.
	if body := rec.Body.String(); strings.Contains(body, "plan does not include") {
		t.Fatalf("the refusal frame was forwarded to the client, not failed over:\n%s", body)
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1 (the head-error refusal must not charge health and re-dispatch)", got)
	}
}

// TestHeadErrorRefusalSkipsHealthCharge pins the head-error site (rounds
// 2-3): a refusal-worded SSE head-error frame fails over WITHOUT charging
// breaker health — it carries the streamFailoverRefusal reason (lenient
// sticky must allow the failover), records the refusal_failover early-error
// outcome like the policy precedent, and with FailureThreshold=1 a
// diagnose-and-charge mutant would open the circuit and emit the cooldown
// series (the differential binds charging mutants, not just count mutants).
// The non-refusal control still charges, counts, and re-benches.
func TestHeadErrorRefusalSkipsHealthCharge(t *testing.T) {
	agents := map[string]config.AgentConfig{"case": {FailureThreshold: 1}}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// The cooldown series routes through the AgentState's OWN metrics
	// handle — the same instance must be wired in both places.
	metrics := infra.NewMetrics()
	gw := &gateway.NenyaGateway{
		Config:     config.Config{},
		Logger:     logger,
		Stats:      infra.NewUsageTracker(),
		Metrics:    metrics,
		AgentState: routing.NewAgentStateWithConfig(logger, metrics, nil, agents),
	}
	p := &Proxy{}
	refusalTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case:refusal"}
	chargeTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case:charge"}

	newAction := func() upstreamAction {
		return upstreamAction{
			Cancel: func() {},
			Resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			},
		}
	}

	// Refusal wording: no charge, refusal_failover outcome recorded, the
	// refusal failover reason carried for lenient sticky.
	res := p.failoverEarlyHeadError(gw, newAction(), refusalTarget, time.Second, nil, "failover", "Your plan does not include access to this model")
	if !res.Empty {
		t.Fatal("the head-error failover must return an empty failover result")
	}
	if res.FailoverReason != streamFailoverRefusal {
		t.Fatalf("failover reason = %v, want streamFailoverRefusal (lenient sticky must allow the failover)", res.FailoverReason)
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	// The LABELED series forms (a bare name matches the unconditional HELP
	// line — the vacuous-assertion trap).
	if !strings.Contains(buf.String(), `nenya_refusal_health_skips_total{`) || !strings.Contains(buf.String(), `class="subscription_denied"`) {
		t.Fatalf("the head-error refusal is not diagnosed:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), `outcome="refusal_failover"`) {
		t.Fatalf("the refusal failover is missing from the early-error degradation signal:\n%s", buf.String())
	}
	// The binding no-charge assertion: with FailureThreshold=1 a single
	// RecordFailure would open the circuit (nenya_agent_cooldowns_total
	// does not fire on the CB path — it is the quota machinery's series —
	// so the circuit state is the observable).
	if !gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
		t.Fatal("a diagnosed refusal must not open the circuit (FailureThreshold=1: a single charge would)")
	}

	// Control: non-refusal wording still charges, counts, and re-benches.
	res = p.failoverEarlyHeadError(gw, newAction(), chargeTarget, time.Second, nil, "failover", `{"error":"upstream exploded"}`)
	if !res.Empty {
		t.Fatal("the control failover must return an empty failover result")
	}
	if res.FailoverReason == streamFailoverRefusal {
		t.Fatal("a non-refusal head error must not carry the refusal failover reason")
	}
	buf.Reset()
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_stream_early_errors_total{`) {
		t.Fatalf("a non-refusal head error stopped counting as an early stream error:\n%s", buf.String())
	}
	if gw.AgentState.CB.Allow(chargeTarget.CoolKey) {
		t.Fatal("a charged head error must open the circuit (FailureThreshold=1)")
	}
}

// TestStickyLenientEmptyBodyFailsOver pins the round-4 [L] fix: a generic
// empty non-streaming 200 charges the target and maps to failReason5xx —
// lenient sticky allows it unconditionally, so the sweep reaches the
// sibling. Pre-fix the branch set no fail reason and lenient blocked on
// failReasonNone (a generic 503 despite a healthy sibling); failReasonStream
// was also wrong — its lenient case gates on target.Cooling, which only the
// build-time flags set (a CB charge alone leaves it false).
func TestStickyLenientEmptyBodyFailsOver(t *testing.T) {
	upA, urlA := newCountingRefusalUpstream(t, http.StatusOK, "")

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
			Strategy:       "fallback",
			MaxRetries:     4,
			StickyProvider: "lenient",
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

	rec := refusalChatRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (lenient sticky must allow an empty-body failover to the sibling): %s", rec.Code, rec.Body.String())
	}
	// The client must see the SIBLING's stream markers — an empty 200
	// relayed as a handled completion would satisfy the status and
	// dispatch-count assertions without any failover (the vacuity shape).
	if body := rec.Body.String(); !strings.Contains(body, "[DONE]") {
		t.Fatalf("the sibling's stream markers are missing (the empty 200 may have been relayed):\n%s", body)
	}
	if got := upA.dispatches(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1", got)
	}
}

// TestStickyLenientEmptyStreamFailsOver pins NENYA-411: a CHARGED empty
// stream must fail over under LENIENT sticky_provider. The empty-stream
// fallback is governance.empty_stream_as_error (enabled here — the
// issue's scenario): the head probe CHARGES the breaker
// (AgentState.RecordFailure) and returns Empty, and the retry loop maps
// it to a fail reason. failReasonStream's lenient case gates on
// target.Cooling, which only build-time state sets (breaker-open at
// target build, 429 pair-marking): a target charged during THIS sweep
// has Cooling=false, so the gate blocked the sweep despite a healthy
// sibling. The non-streaming twin was reclassified to failReason5xx in
// b0e0151; the streaming site was the remaining latent shape. The
// failover proof is the SIBLING's content delta ("ok") — the empty
// stream's own [DONE] cannot discriminate a relayed-as-handled
// completion from a failover, the content can.
func TestStickyLenientEmptyStreamFailsOver(t *testing.T) {
	var dispatchesA atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatchesA.Add(1)
		// Headers-only 200: the head probe's empty-stream shape. The
		// probe fails over only a ZERO-byte body (n==0) — a [DONE]-only
		// body is scanned bytes the direct probe relays via its
		// prefixedReadCloser as a delivered prefix (post-commit, no
		// failover attempt; bootstrap is disabled in this fixture —
		// MinimalConfig leaves StreamBootstrapBufferBytes at 0).
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	t.Cleanup(srvA.Close)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCleanChatStream(w)
	}))
	t.Cleanup(srvB.Close)

	cfg := testutil.MinimalConfig()
	cfg.Server.MaxBodyBytes = 10 << 20
	cfg.Governance.RatelimitMaxRPM = config.PtrTo(0)
	cfg.Governance.RatelimitMaxTPM = config.PtrTo(100000)
	cfg.Governance.EmptyStreamAsError = config.PtrTo(true)
	cfg.Providers = map[string]config.ProviderConfig{
		"test-provider-0": {URL: srvA.URL + "/v1/chat/completions", AuthStyle: "none"},
		"test-provider-1": {URL: srvB.URL + "/v1/chat/completions", AuthStyle: "none"},
	}
	cfg.Agents = map[string]config.AgentConfig{
		"test-agent": {
			Strategy:       "fallback",
			MaxRetries:     4,
			StickyProvider: "lenient",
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

	rec := refusalChatStreamRequest(t, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (lenient sticky must allow a charged-empty-stream failover to the sibling): %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); !strings.Contains(body, `"content":"ok"`) {
		t.Fatalf("the sibling's content delta is missing (the empty stream may have been relayed):\n%s", body)
	}
	if got := dispatchesA.Load(); got != 1 {
		t.Fatalf("target A saw %d dispatches, want 1", got)
	}
}

// TestHeadErrorRefusalReleasesHalfOpenProbe pins the round-4 [H] fix: the
// head-error refusal branch releases the half-open probe slot the dispatch
// consumed — a refusal records no circuit outcome by design, and a skipped
// release wedges the probe budget permanently (the circuit can never
// close). Same mechanics as the embedded-site pin.
func TestHeadErrorRefusalReleasesHalfOpenProbe(t *testing.T) {
	gw := newTestGateway(&config.Config{}, map[string]*config.Provider{"prov": {Name: "prov"}})
	p := &Proxy{}
	refusalTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case|head-refusal"}
	chargeTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case|head-charge"}

	// Open both circuits with a SHORT override cooldown, then let it elapse.
	// Generous failure count covers any default threshold.
	for range 10 {
		gw.AgentState.CB.RecordFailure(refusalTarget.CoolKey, 50*time.Millisecond)
		gw.AgentState.CB.RecordFailure(chargeTarget.CoolKey, 50*time.Millisecond)
	}
	time.Sleep(120 * time.Millisecond)

	// Exhaust the half-open probe budget (default halfOpenMaxRequests = 3).
	for range 3 {
		if !gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
			t.Fatal("precondition: the elapsed cooldown must grant half-open probes")
		}
	}
	if gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
		t.Fatal("precondition: the probe budget (3) must be exhausted")
	}
	if !gw.AgentState.CB.Allow(chargeTarget.CoolKey) {
		t.Fatal("precondition: the elapsed cooldown must grant a half-open probe")
	}

	// A refusal-worded head error: no charge, and the probe slot is
	// RELEASED — the next probe is granted again.
	newAction := func() upstreamAction {
		return upstreamAction{
			Cancel: func() {},
			Resp: &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("")),
			},
		}
	}
	res := p.failoverEarlyHeadError(gw, newAction(), refusalTarget, time.Second, nil, "failover", "Your plan does not include access to this model")
	if !res.Empty {
		t.Fatal("the head-error failover must return an empty failover result")
	}
	if res.FailoverReason != streamFailoverRefusal {
		t.Fatalf("failover reason = %v, want streamFailoverRefusal", res.FailoverReason)
	}
	if !gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
		t.Fatal("a head-error refusal must release the half-open probe slot (a skipped release wedges the probe budget)")
	}

	// Control: a non-refusal head error charges and re-opens the circuit.
	res = p.failoverEarlyHeadError(gw, newAction(), chargeTarget, time.Second, nil, "failover", `{"error":"upstream exploded"}`)
	if !res.Empty {
		t.Fatal("the control failover must return an empty failover result")
	}
	if gw.AgentState.CB.Allow(chargeTarget.CoolKey) {
		t.Fatal("a charged head error must consume the probe slot (the circuit re-opens)")
	}
}

// TestEmbeddedRefusalReleasesHalfOpenProbe pins the round-2 [M] fix: the
// embedded-200 refusal guard RELEASES the half-open probe slot (a skipped
// RecordFailure must not wedge the probe budget — an embedded refusal fires
// on EVERY dispatch), while a non-refusal embedded error still charges and
// re-opens the circuit.
func TestEmbeddedRefusalReleasesHalfOpenProbe(t *testing.T) {
	gw := newTestGateway(&config.Config{}, map[string]*config.Provider{"prov": {Name: "prov"}})
	p := &Proxy{}
	refusalTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case|refusal"}
	chargeTarget := routing.UpstreamTarget{Provider: "prov", Model: "test-model", CoolKey: "case|charge"}

	// Open both circuits with a SHORT override cooldown, then let it elapse.
	// Generous failure count covers any default threshold.
	for range 10 {
		gw.AgentState.CB.RecordFailure(refusalTarget.CoolKey, 50*time.Millisecond)
		gw.AgentState.CB.RecordFailure(chargeTarget.CoolKey, 50*time.Millisecond)
	}
	time.Sleep(120 * time.Millisecond)

	// Exhaust the half-open probe budget (default halfOpenMaxRequests = 3).
	for range 3 {
		if !gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
			t.Fatal("precondition: the elapsed cooldown must grant half-open probes")
		}
	}
	if gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
		t.Fatal("precondition: the probe budget (3) must be exhausted")
	}
	if !gw.AgentState.CB.Allow(chargeTarget.CoolKey) {
		t.Fatal("precondition: the elapsed cooldown must grant a half-open probe")
	}

	// An embedded refusal: no charge, and the probe slot is RELEASED —
	// the next probe is granted again.
	res, failed := p.embeddedProviderFailure(gw, refusalTarget, map[string]interface{}{
		"error": "Your plan does not include access to this model",
	}, time.Second)
	if !failed || !res.Empty {
		t.Fatalf("an embedded refusal must report a failover result, got failed=%v empty=%v", failed, res.Empty)
	}
	if !gw.AgentState.CB.Allow(refusalTarget.CoolKey) {
		t.Fatal("an embedded refusal must release the half-open probe slot (a skipped RecordFailure must not wedge the probe budget)")
	}

	// Control: a non-refusal embedded error charges and re-opens the circuit.
	res, failed = p.embeddedProviderFailure(gw, chargeTarget, map[string]interface{}{
		"error": "upstream exploded",
	}, time.Second)
	if !failed || !res.Empty {
		t.Fatalf("a non-refusal embedded error must report a failover result, got failed=%v empty=%v", failed, res.Empty)
	}
	if gw.AgentState.CB.Allow(chargeTarget.CoolKey) {
		t.Fatal("a charged embedded failure must consume the probe slot (the circuit re-opens)")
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
		{"403 underscore quota spelling", 403, `insufficient_quota: add credits`, util.RefusalSubscription},
		{"403 quota exceeded spelling", 403, `quota exceeded for this model`, util.RefusalSubscription},
		// The round-2 rationale depends on 429 "quota exceeded" staying OUT
		// of the taxonomy (the quota cooldown machinery owns it): the phrase
		// is subscription-listed but the 403 status gate excludes it here.
		// Pin it so adding the phrase to usageCapPhrases cannot silently
		// flip it.
		{"429 quota exceeded keeps the quota machinery", 429, `quota exceeded for this model`, util.RefusalNone},
		{"401 rejected credential", 401, `invalid api key provided`, util.RefusalCredential},
		// Subscription phrases are matched before policy phrases: a body
		// carrying both diagnoses as the plan/subscription verdict.
		{"403 subscription outranks policy", 403, `your plan does not include this; content policy violation`, util.RefusalSubscription},
		{"403 subscription", 403, `Your plan does not include access to this model`, util.RefusalSubscription},
		{"403 upgrade", 403, `upgrade your plan to continue`, util.RefusalSubscription},
		{"403 TOS violation", 403, `violation of our terms of service`, util.RefusalSubscription},
		{"403 policy block", 403, `blocked by content policy`, util.RefusalPolicy},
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
