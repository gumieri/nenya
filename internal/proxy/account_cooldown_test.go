package proxy

import (
	"bytes"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/nenya/config"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/routing"
)

// NENYA-490 pins: a shared-quota 429 charges the ACCOUNT (and declared plan
// group) cooldown axes; sibling targets are skipped before dispatch; BYOK
// and account-less targets charge nothing; non-quota 429s keep target-level
// granularity.

func quota429Action() upstreamAction {
	return upstreamAction{
		Resp: &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}},
	}
}

func TestAccountCooldown_Quota429CoolsAccountAndSkipsSibling(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	gw.Config.Governance.MinQuotaCooldownSeconds = 10
	gw.Providers["prov"] = &config.Provider{PlanGroups: map[string]string{"acct1": "plan-gold"}}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}
	t2 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelB", Provider: "prov", Model: "modelB",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}

	_, isQuota := handleRetryableError429(logger, []byte(`{"error":{"message":"quota exceeded for this credential"}}`), quota429Action(), 0, t1, "agent", gw)
	if !isQuota {
		t.Fatalf("fixture body must classify as quota (isQuota=true), got false")
	}

	if got := gw.AgentState.CB.State(routing.AccountCoolKeyFor(t1)); got != resilience.StateOpen {
		t.Fatalf("account circuit = %v, want StateOpen after a shared-quota 429", got)
	}
	planKey := routing.PlanCoolKeyFor(t1, gw.Providers)
	if planKey == "" {
		t.Fatalf("plan key must resolve for the mapped account, got empty")
	}
	if got := gw.AgentState.CB.State(planKey); got != resilience.StateOpen {
		t.Fatalf("plan circuit = %v, want StateOpen for the declared group", got)
	}

	gate := breakerGate(gw, logger, t2)
	if gate == nil || gate.SkipReason != "account_cooldown" {
		t.Fatalf("sibling target must be skipped with account_cooldown, got %+v", gate)
	}
}

func TestAccountCooldown_NonQuota429StaysTargetLevel(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	gw.Config.Governance.MinQuotaCooldownSeconds = 10

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}

	_, isQuota := handleRetryableError429(logger, []byte(`{"error":{"message":"rate limit exceeded for your key"}}`), quota429Action(), 0, t1, "agent", gw)
	if isQuota {
		t.Fatalf("plain rate-limit body must not classify as quota, got isQuota=true")
	}
	if got := gw.AgentState.CB.State(routing.AccountCoolKeyFor(t1)); got == resilience.StateOpen {
		t.Fatal("non-quota 429 must keep target-level granularity (no account charge)")
	}
}

func TestAccountCooldown_BYOKStandsDown(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "byok:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-caller-credential", BYOK: true,
	}

	handleRetryableError429(logger, []byte(`{"error":{"message":"quota exceeded for the shared plan pool"}}`), quota429Action(), 0, t1, "agent", gw)

	if got := gw.AgentState.CB.State(routing.AccountCoolKeyFor(t1)); got == resilience.StateOpen {
		t.Fatal("BYOK 429 must never charge shared account state (NENYA-195)")
	}
}

func TestAccountCooldown_NoResolvedAccountStaysTargetLevel(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
	}

	chargeAccountCooldown(gw, t1, 60*time.Second, logger)
	if got := gw.AgentState.CB.State(routing.AccountCoolKeyFor(t1)); got == resilience.StateOpen {
		t.Fatal("a target without a resolved account/credential must charge nothing (account key empty)")
	}
}

func TestBreakerGate_PlanOnlySiblingSkipsWithPlanReason(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()
	gw.Providers["prov"] = &config.Provider{PlanGroups: map[string]string{"acct1": "plan-gold"}}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}

	// Directly charge ONLY the plan key (the account axis recovered): the
	// remaining reason for the sibling skip must be the plan axis.
	planKey := routing.PlanCoolKeyFor(t1, gw.Providers)
	if planKey == "" {
		t.Fatal("plan key must resolve")
	}
	gw.AgentState.CB.ForceOpen(planKey, 60*time.Second)

	gate := breakerGate(gw, logger, t1)
	if gate == nil || gate.SkipReason != "plan_cooldown" {
		t.Fatalf("plan-only sibling must be skipped with plan_cooldown, got %+v", gate)
	}
}

// TestBreakerGate_AccountSkipStopsAfterCooldownExpires pins the recovery
// economics (NENYA-490 review r1): State() is read-only and nobody calls
// Allow on a ForceOpen-only account key, so the sibling skip must stop once
// the cooldown expires — it must never latch.
func TestBreakerGate_AccountSkipStopsAfterCooldownExpires(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}
	gw.AgentState.CB.ForceOpen(routing.AccountCoolKeyFor(t1), 200*time.Millisecond)

	if gate := breakerGate(gw, logger, t1); gate == nil || gate.SkipReason != "account_cooldown" {
		t.Fatalf("open account cooldown must skip, got %+v", gate)
	}
	time.Sleep(400 * time.Millisecond)
	if gate := breakerGate(gw, logger, t1); gate != nil {
		t.Fatalf("expired account cooldown must stop skipping, got %+v", gate)
	}
}

// TestBreakerGate_AccountSkipDoesNotConsumeProbeSlot pins the probe-slot
// economics (NENYA-490 review r1): when the ACCOUNT sibling is open, the
// gate skips BEFORE the consuming Allow, so the target circuit's half-open
// probe slot survives for a later dispatch.
func TestBreakerGate_AccountSkipDoesNotConsumeProbeSlot(t *testing.T) {
	p, _ := newTestProxy(t)
	gw := p.Gateway()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	t1 := routing.UpstreamTarget{
		CoolKey: "agent:prov:modelA", Provider: "prov", Model: "modelA",
		AccountName: "acct1", Credential: "sk-shared-credential",
	}
	// Drive the TARGET circuit into half-open and consume TWO of the three
	// default probe slots, so the discrimination is exact: after the
	// account-axis skip, the LAST slot must still be available — a gate
	// that consumed a probe slot would make the final Allow fail.
	gw.AgentState.CB.ForceOpen(t1.CoolKey, 30*time.Millisecond)
	time.Sleep(45 * time.Millisecond)
	if got := gw.AgentState.CB.State(t1.CoolKey); got != resilience.StateHalfOpen {
		t.Fatalf("target circuit must be half-open before the gate, got %v", got)
	}
	first := gw.AgentState.CB.Allow(t1.CoolKey)
	second := gw.AgentState.CB.Allow(t1.CoolKey)
	if !first || !second {
		t.Fatal("fixture broken: the two pre-consumed probes must succeed")
	}
	// The ACCOUNT sibling is open: skip must fire on the account axis and
	// leave the target's last probe slot intact.
	gw.AgentState.CB.ForceOpen(routing.AccountCoolKeyFor(t1), time.Minute)
	if gate := breakerGate(gw, logger, t1); gate == nil || gate.SkipReason != "account_cooldown" {
		t.Fatalf("open account sibling must skip, got %+v", gate)
	}
	if !gw.AgentState.CB.Allow(t1.CoolKey) {
		t.Fatal("the account skip must not consume the target circuit's half-open probe slot (last of three was taken)")
	}
}
