// Provider-health refusal taxonomy (work item f58d9c89): a data-driven
// credential/plan diagnosis that outranks status-class retryability. A
// refusal is the account's or plan's verdict — not provider illness — so
// it never charges cooldown or circuit-breaker health (the NENYA-42
// principle applied to refusals).
package util

import (
	"net/http"
	"strings"
)

// Refusal classes diagnosed by ClassifyUpstreamRefusal. RefusalNone means
// no refusal was diagnosed and existing status-class handling applies.
const (
	// RefusalNone: no refusal diagnosed.
	RefusalNone = ""
	// RefusalSubscription: plan/subscription/entitlement denial (403).
	RefusalSubscription = "subscription_denied"
	// RefusalPolicy: a safety/policy block decided upstream (403).
	RefusalPolicy = "policy_refusal"
	// RefusalCredential: the credential was rejected (401).
	RefusalCredential = "credential_failure"
	// RefusalUsageCap: workspace/usage-limit exhaustion (429) — a billing/
	// plan fact: terminal for the target, never a transient cooldown.
	RefusalUsageCap = "usage_capped"
)

// refusalPhraseGroups pairs each refusal class with the body phrases that
// diagnose it (all matches are case-insensitive substrings).
var (
	subscriptionPhrases = []string{
		"subscription", "plan does not include", "upgrade your plan",
		"not entitled", "does not have access", "terms of service",
		"tos violation", "insufficient credits", "billing",
	}
	policyPhrases = []string{
		"content policy", "safety system", "policy violation",
		"blocked by", "harmful",
	}
	credentialPhrases = []string{
		"invalid api key", "invalid_api_key", "unauthorized",
		"authentication", "incorrect api key", "api key not valid",
	}
	usageCapPhrases = []string{
		"usage limit", "monthly usage", "workspace has reached",
		"plan limit", "credit limit", "billing limit", "monthly quota",
	}
	// transientRateLimitPhrases veto the usage-cap diagnosis: genuine
	// transient rate limits belong to the quota cooldown machinery, which
	// derives a provider-supplied cooldown and retries.
	transientRateLimitPhrases = []string{
		"rate limit", "tokens per minute", "requests per minute",
		"too many requests", "try again",
	}
)

// ClassifyUpstreamRefusal diagnoses an upstream error as a refusal class
// from its status and body — data-driven and status-gated. Returns
// RefusalNone when the error is not a refusal: genuine transient rate
// limits are vetoed (the quota machinery owns them), and bodies without
// refusal wording classify as undiagnosed (existing status-class handling
// applies unchanged).
func ClassifyUpstreamRefusal(status int, body string) string {
	lower := strings.ToLower(body)
	switch status {
	case http.StatusForbidden:
		if containsAnyPhrase(lower, subscriptionPhrases) {
			return RefusalSubscription
		}
		if containsAnyPhrase(lower, policyPhrases) {
			return RefusalPolicy
		}
		return RefusalNone
	case http.StatusUnauthorized:
		if containsAnyPhrase(lower, credentialPhrases) {
			return RefusalCredential
		}
		return RefusalNone
	case http.StatusTooManyRequests:
		// The transient rate-limit veto runs FIRST: a genuine rate limit
		// belongs to the quota cooldown machinery even when the body also
		// mentions limits of other kinds.
		if containsAnyPhrase(lower, transientRateLimitPhrases) {
			return RefusalNone
		}
		if containsAnyPhrase(lower, usageCapPhrases) {
			return RefusalUsageCap
		}
		return RefusalNone
	}
	return RefusalNone
}

// containsAnyPhrase reports whether the lowered body contains any of the
// lowered phrases.
func containsAnyPhrase(lower string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}
