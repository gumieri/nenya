package auth

// Pins NENYA-395's pool boundary: the shared per-provider account pool
// keys model-scoped cooldown/backoff state (NENYA-170) by the VERBATIM
// model spelling of the failing request (applyModelScope), while
// selection-time reads (isModelLocked via availabilityMask) key by the
// CURRENT request's spelling. Two spellings of one model — an explicit
// config entry vs a catalog/registry-expanded variant, or a case/trim
// difference — split the shared lock and the NENYA-170 escalation
// ladder: agent A's scoped 429 benches the model on the account under
// one spelling while agent B keeps dispatching the other spelling on
// the SAME account. Post-fix both store boundaries canonicalize the
// key; the dispatch spelling (what the gateway sends upstream) is
// bookkeeping-untouched.

import (
	"context"
	"errors"
	"testing"

	"github.com/nenya/config"
)

func TestModelScopedLockCanonicalAcrossSpellings(t *testing.T) {
	pool := NewAccountPool("test-provider", []*config.ProviderAccount{newTestAccount("a1", "key1")})
	ctx := context.Background()

	// A scoped 429: the body's "model": token makes the quota signal
	// model-scoped (isModelScopedQuotaSignal), so applyModelScope locks
	// the model on the account (NENYA-170) instead of the credential.
	const spelled = "Test-Model"
	if err := pool.ApplyErrorForModel("a1", spelled, 429, `rate limit exceeded for "model": "Test-Model"`); err != nil {
		t.Fatalf("ApplyErrorForModel: %v", err)
	}

	// Fixture validity: the exact spelling must be benched (this stays
	// green both pre- and post-fix). The empty-availability-mask path
	// returns NoAvailableAccountError without a Reason — in this fixture
	// the mask's only possible gate IS the model lock (fresh active
	// account, no rate-limit state), so the denial type is the signal.
	var locked *NoAvailableAccountError
	if _, err := pool.SelectAccount(ctx, spelled); !errors.As(err, &locked) {
		t.Fatalf("fixture: the exact spelling %q must be model-locked, got err=%v", spelled, err)
	}

	// The pin: a case-variant spelling of the SAME model must observe
	// the shared lock. Pre-fix the lock lives under "Test-Model" only
	// and selection under "test-model" hands out the account (RED).
	if _, err := pool.SelectAccount(ctx, "test-model"); !errors.As(err, &locked) {
		t.Fatalf("a scoped model lock written under %q must bench the account for the variant spelling %q (the shared pool's lock split), got err=%v", spelled, "test-model", err)
	}

	// The trim variant must observe it too.
	if _, err := pool.SelectAccount(ctx, " Test-Model "); !errors.As(err, &locked) {
		t.Fatalf("the trim variant must observe the shared lock, got err=%v", err)
	}
}
