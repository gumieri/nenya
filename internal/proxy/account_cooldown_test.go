package proxy

import (
	"bytes"
	"log/slog"
	"net/http"
	"testing"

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

	handleRetryableError429(logger, []byte(`{"error":{"message":"You have exceeded your quota"}}`), quota429Action(), 0, t1, "agent", gw)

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

	chargeAccountCooldown(gw, t1, 60_000_000_000, logger)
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
	gw.AgentState.CB.ForceOpen(planKey, 60_000_000_000)

	gate := breakerGate(gw, logger, t1)
	if gate == nil || gate.SkipReason != "plan_cooldown" {
		t.Fatalf("plan-only sibling must be skipped with plan_cooldown, got %+v", gate)
	}
}
