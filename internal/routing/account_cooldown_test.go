package routing

import (
	"testing"

	"github.com/nenya/config"
)

// NENYA-490 pins: the account identity is the RESOLVED CREDENTIAL (same key
// ⇒ same account, zero config); plan-group keys resolve only for
// operator-declared groups.

func TestAccountCoolKeyFor(t *testing.T) {
	base := UpstreamTarget{Provider: "prov", Credential: "sk-credential-1"}
	other := UpstreamTarget{Provider: "prov", Credential: "sk-credential-2"}

	k1, k2 := AccountCoolKeyFor(base), AccountCoolKeyFor(other)
	if k1 == "" || k2 == "" {
		t.Fatalf("keys must be non-empty for credentialed targets, got %q / %q", k1, k2)
	}
	if k1 == k2 {
		t.Fatalf("different credentials must derive different account keys, both %q", k1)
	}
	if again := AccountCoolKeyFor(base); again != k1 {
		t.Fatalf("derivation must be deterministic: %q vs %q", k1, again)
	}
	if len(k1) < 9 || k1[:8] != "account:" {
		t.Fatalf("key %q must use the account key space", k1)
	}
	if got := AccountCoolKeyFor(UpstreamTarget{Provider: "prov"}); got != "" {
		t.Fatalf("credential-less target must derive no account key, got %q", got)
	}
	if got := AccountCoolKeyFor(UpstreamTarget{Credential: "k"}); got != "" {
		t.Fatalf("provider-less target must derive no account key, got %q", got)
	}
}

func TestPlanCoolKeyFor(t *testing.T) {
	providers := map[string]*config.Provider{
		"prov": {PlanGroups: map[string]string{"acct1": "plan-gold"}},
	}
	target := UpstreamTarget{Provider: "prov", AccountName: "acct1", Credential: "sk-1"}

	got := PlanCoolKeyFor(target, providers)
	if got != "plan:prov:plan-gold" {
		t.Fatalf("plan key = %q, want plan:prov:plan-gold", got)
	}

	target.AccountName = "acct-unmapped"
	if got := PlanCoolKeyFor(target, providers); got != "" {
		t.Fatalf("unmapped account must derive no plan key, got %q", got)
	}

	target.AccountName = "acct1"
	if got := PlanCoolKeyFor(target, map[string]*config.Provider{}); got != "" {
		t.Fatalf("unmapped provider must derive no plan key, got %q", got)
	}
	if got := PlanCoolKeyFor(UpstreamTarget{Provider: "prov", Credential: "k"}, providers); got != "" {
		t.Fatalf("account-less target must derive no plan key, got %q", got)
	}
}
