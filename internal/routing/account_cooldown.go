// Package routing — account/plan cooldown keys (NENYA-490): a shared-quota
// fault charged to one target stands its ACCOUNT (and, when the operator
// maps one, its billing PLAN GROUP) down across requests, not just the
// failover round. The design note lives in docs/ARCHITECTURE.md
// §Plan/Account-Level Cooldown (NENYA-490).
package routing

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/nenya/config"
)

// AccountCoolKeyFor returns the cross-request cooldown key for a target's
// RESOLVED CREDENTIAL: "account:<provider>:<sha256(credential)[0:16]>". The
// credential IS the identity (same key ⇒ same account, zero config — a
// name or model prefix is not executor evidence, NENYA-179 precedent).
// Empty when the target carries no credential: a provider-level fault
// without a resolved account stays target-level.
func AccountCoolKeyFor(target UpstreamTarget) string {
	if target.Provider == "" || target.Credential == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(target.Credential))
	return "account:" + target.Provider + ":" + hex.EncodeToString(sum[:])[:16]
}

// PlanCoolKeyFor returns the cross-request cooldown key for the target's
// billing plan group (NENYA-490): "plan:<provider>:<group>", resolved from
// providers[provider].plan_groups[accountName]. Empty when the provider is
// unmapped, the account is not a group member, or the group id is empty —
// nothing is inferred from key names; only operator-declared groups cool
// together.
func PlanCoolKeyFor(target UpstreamTarget, providers map[string]*config.Provider) string {
	if target.Provider == "" || target.AccountName == "" {
		return ""
	}
	provider, ok := providers[target.Provider]
	if !ok || len(provider.PlanGroups) == 0 {
		return ""
	}
	group, ok := provider.PlanGroups[target.AccountName]
	if !ok || group == "" {
		return ""
	}
	return "plan:" + target.Provider + ":" + group
}
