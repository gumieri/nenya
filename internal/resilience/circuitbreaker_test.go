package resilience

import (
	"testing"
	"time"
)

// TestLegacyRecordSuccessNoopInOpen pins the pre-existing Open-state no-op:
// RecordSuccess handles only Closed/HalfOpen, so an in-flight success
// completing after the breaker opened cannot clear it. Coverage leg for the
// stale-success analysis (8c5722d1 item 4) — passes pre-fix (disclosed).
func TestLegacyRecordSuccessNoopInOpen(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Minute, nil)
	cb.RecordFailure("k")
	if cb.State("k") != StateOpen {
		t.Fatalf("expected StateOpen after failure, got %v", cb.State("k"))
	}
	cb.RecordSuccess("k")
	if cb.State("k") != StateOpen {
		t.Fatalf("a success cleared the Open circuit, got %v", cb.State("k"))
	}
}

// TestStaleFailureFreshAtCannotOpenRecoveredCircuit pins the dispatch-age
// guard on the failure side (NENYA-483, mirroring the success-side
// 8c5722d1 fencing): a failure observed from a dispatch that predates the
// circuit's recovery is stale in-flight evidence — it must not re-open the
// recovered circuit, count toward the threshold, or extend cooldown; a
// fresh failure still opens (threshold 1), and a zero dispatchAt records
// unguarded (the documented fail-open for unmeasured callers).
func TestStaleFailureFreshAtCannotOpenRecoveredCircuit(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, 15*time.Millisecond, nil)
	staleDispatch := time.Now()
	cb.RecordFailure("k")
	if cb.State("k") != StateOpen {
		t.Fatalf("expected StateOpen after the fresh failure, got %v", cb.State("k"))
	}
	// Recover through the half-open probe (cooldown expires quickly; the
	// guard's subject is dispatch-age, not the cooldown timer).
	time.Sleep(20 * time.Millisecond)
	if !cb.Allow("k") {
		t.Fatal("expected the HalfOpen probe to be admitted")
	}
	cb.RecordSuccess("k")
	if cb.State("k") != StateClosed {
		t.Fatalf("expected the admitted probe to close the circuit, got %v", cb.State("k"))
	}

	// The stale dispatch resolving NOW must not re-open the recovered
	// circuit: its evidence predates the Close transition.
	if cb.RecordFailureFreshAt("k", staleDispatch) {
		t.Fatal("a stale failure must be rejected as stale (returns false)")
	}
	if cb.State("k") != StateClosed {
		t.Fatalf("a stale failure re-opened the recovered circuit, got %v", cb.State("k"))
	}

	// Control: a FRESH failure opens again (threshold 1).
	if !cb.RecordFailureFreshAt("k", time.Now()) {
		t.Fatal("a fresh failure must record (returns true)")
	}
	if cb.State("k") != StateOpen {
		t.Fatalf("a fresh failure must re-open the circuit, got %v", cb.State("k"))
	}

	// Zero dispatchAt records unguarded (fail-open): a fresh key opens.
	if !cb.RecordFailureFreshAt("z", time.Time{}) {
		t.Fatal("a zero dispatchAt records unguarded (returns true)")
	}
	if cb.State("z") != StateOpen {
		t.Fatalf("zero dispatchAt must delegate to RecordFailure, got %v", cb.State("z"))
	}
}

// TestFencedFailureReopensOnAdmittedProbeFailure pins the live probe-failure
// path through the fenced recorder (NENYA-483): an admitted HalfOpen probe's
// dispatch postdates its admission, so its failure is fresh evidence and
// re-opens the circuit — the fencing must not swallow a genuine probe
// failure.
func TestFencedFailureReopensOnAdmittedProbeFailure(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, 15*time.Millisecond, nil)
	cb.RecordFailure("k")
	time.Sleep(20 * time.Millisecond)
	if !cb.Allow("k") {
		t.Fatal("expected the HalfOpen probe to be admitted")
	}
	if !cb.RecordFailureFreshAt("k", time.Now()) {
		t.Fatal("an admitted probe's failure is fresh evidence (returns true)")
	}
	if cb.State("k") != StateOpen {
		t.Fatalf("an admitted probe's failure must re-open the circuit, got %v", cb.State("k"))
	}
}

// TestStaleSuccessFreshAtCannotCloseHalfOpenCircuit pins the dispatch-age
// guard (8c5722d1 item 4): completion evidence must postdate every state
// transition. A success dispatched BEFORE the failure that opened the
// circuit is stale in-flight evidence — it must not clear the Open circuit
// nor count toward the HalfOpen success threshold (it was never an admitted
// probe); a success dispatched after the transition (an admitted probe) is
// fresh and closes normally. A zero dispatchAt records unguarded — the
// documented fail-open for unmeasured callers. Behavioral RED pre-fix:
// the stale success CLOSED the half-open circuit (RecordSuccess counted it
// toward the threshold).
func TestStaleSuccessFreshAtCannotCloseHalfOpenCircuit(t *testing.T) {
	// A short cooldown so the two probe admissions expire quickly; the
	// guard's subject is dispatch-age, not the cooldown timer.
	cb := NewCircuitBreaker(1, 1, 1, 15*time.Millisecond, nil)
	staleDispatch := time.Now()
	cb.RecordFailure("k")
	if cb.State("k") != StateOpen {
		t.Fatalf("expected StateOpen after failure, got %v", cb.State("k"))
	}
	cb.RecordSuccessFreshAt("k", staleDispatch)
	if cb.State("k") != StateOpen {
		t.Fatalf("a stale success cleared the Open circuit, got %v", cb.State("k"))
	}
	time.Sleep(20 * time.Millisecond)
	if !cb.Allow("k") {
		t.Fatal("expected the HalfOpen probe to be admitted")
	}
	if cb.State("k") != StateHalfOpen {
		t.Fatalf("expected StateHalfOpen after Allow, got %v", cb.State("k"))
	}
	// The stale dispatch resolving NOW (post-transition) still counts
	// nothing: its evidence predates the Open and HalfOpen transitions.
	cb.RecordSuccessFreshAt("k", staleDispatch)
	if cb.State("k") != StateHalfOpen {
		t.Fatalf("a stale success closed the half-open circuit, got %v", cb.State("k"))
	}
	// A fresh probe dispatch (post-transition) closes normally.
	cb.RecordSuccessFreshAt("k", time.Now())
	if cb.State("k") != StateClosed {
		t.Fatalf("a fresh probe success failed to close the circuit, got %v", cb.State("k"))
	}
	// Zero dispatchAt stays fail-open: an unmeasured caller records.
	cb.RecordFailure("k")
	time.Sleep(20 * time.Millisecond)
	if !cb.Allow("k") {
		t.Fatal("expected the probe to be admitted")
	}
	cb.RecordSuccessFreshAt("k", time.Time{})
	if cb.State("k") != StateClosed {
		t.Fatalf("a zero-dispatch success failed to record, got %v", cb.State("k"))
	}
	// A FRESH circuit (never transitioned, no entry yet) records normally:
	// no entry means nothing can be stale — the guard must not drop healthy
	// successes on first-traffic keys (the served-content path).
	fresh := NewCircuitBreaker(1, 1, 1, time.Minute, nil)
	fresh.RecordSuccessFreshAt("n", time.Now())
	entry := fresh.SnapshotDetailed()["circuits"].(map[string]interface{})["n"].(map[string]interface{})
	if got := entry["success_count"]; got != uint32(1) {
		t.Fatalf("a fresh circuit must record its first success, got %v", got)
	}
}

func TestCircuitBreaker_AllowClosed(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)

	// First request allowed
	if !cb.Allow("test") {
		t.Error("expected first request to be allowed")
	}

	// Second request allowed
	if !cb.Allow("test") {
		t.Error("expected second request to be allowed")
	}
}

func TestCircuitBreaker_TripOnFailures(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "test"

	// Record 2 failures to trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Next request should be blocked
	if cb.Allow(key) {
		t.Error("expected request to be blocked after tripping")
	}
}

func TestCircuitBreaker_HalfOpenRecovery(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, 10*time.Millisecond, nil)
	key := "test"

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Wait for cooldown
	time.Sleep(15 * time.Millisecond)

	// First request in half-open should be allowed
	if !cb.Allow(key) {
		t.Error("expected half-open request to be allowed")
	}

	// Second request should be blocked
	if cb.Allow(key) {
		t.Error("expected second half-open request to be blocked")
	}

	// Record success to close the circuit
	cb.RecordSuccess(key)

	// Circuit should now be closed
	if !cb.Peek(key) {
		t.Error("expected circuit to be closed after success")
	}
}

func TestCircuitBreaker_HalfOpenFailure(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, 10*time.Millisecond, nil)
	key := "test"

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Wait for cooldown
	time.Sleep(15 * time.Millisecond)

	// Allow the half-open request
	cb.Allow(key)

	// Record failure during half-open
	cb.RecordFailure(key)

	// Circuit should be open again
	if cb.Peek(key) {
		t.Error("expected circuit to remain open after half-open failure")
	}
}

func TestCircuitBreaker_ForceOpen(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Hour, nil)
	key := "test"

	// Force open the circuit
	cb.ForceOpen(key, time.Hour)

	// Circuit should be open
	if cb.Peek(key) {
		t.Error("expected circuit to be open")
	}
}

func TestCircuitBreaker_StateTransitions(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "test"

	// Initially closed
	if cb.State(key) != StateClosed {
		t.Errorf("expected StateClosed, got %v", cb.State(key))
	}

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Should be open
	if cb.State(key) != StateOpen {
		t.Errorf("expected StateOpen, got %v", cb.State(key))
	}

	// Wait for cooldown and allow half-open
	time.Sleep(time.Second + 10*time.Millisecond)
	cb.Allow(key)

	if cb.State(key) != StateHalfOpen {
		t.Errorf("expected StateHalfOpen, got %v", cb.State(key))
	}

	// Record success to close
	cb.RecordSuccess(key)

	// Should be closed again
	if cb.State(key) != StateClosed {
		t.Errorf("expected StateClosed, got %v", cb.State(key))
	}
}

func TestCircuitBreaker_ForceOpen_EdgeCases(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Hour, nil)

	// ForceOpen with empty key should be no-op
	cb.ForceOpen("", time.Hour)
	if cb.State("") != StateClosed {
		t.Error("expected ForceOpen with empty key to be no-op")
	}

	// ForceOpen with zero cooldown should be no-op
	cb.ForceOpen("test", 0)
	if cb.State("test") != StateClosed {
		t.Error("expected ForceOpen with zero cooldown to be no-op")
	}

	// ForceOpen with negative cooldown should be no-op
	cb.ForceOpen("test", -1)
	if cb.State("test") != StateClosed {
		t.Error("expected ForceOpen with negative cooldown to be no-op")
	}
}

func TestCircuitBreaker_RecordFailure_CooldownOverride(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "test"

	// Record failures with cooldown override
	cb.RecordFailure(key, 100*time.Millisecond)
	cb.RecordFailure(key, 100*time.Millisecond)

	// Circuit should be open with the overridden cooldown
	if cb.State(key) != StateOpen {
		t.Error("expected circuit to be open after failures with cooldown override")
	}

	// Wait for the overridden cooldown
	time.Sleep(150 * time.Millisecond)

	// Should transition to half-open
	if cb.State(key) != StateHalfOpen {
		t.Errorf("expected StateHalfOpen after overridden cooldown, got %v", cb.State(key))
	}
}

func TestCircuitBreaker_Peek_ReadOnly(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Hour, nil)
	key := "test"

	// Peek on closed circuit should return true without side effects
	if !cb.Peek(key) {
		t.Error("expected Peek to return true for closed circuit")
	}

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Peek should return false for open circuit
	if cb.Peek(key) {
		t.Error("expected Peek to return false for open circuit")
	}

	// Peek should not increment inflight counter like Allow does
	cb.Allow(key) // This enters half-open and increments inflight

	// Peek should still check inflight correctly
	if cb.Peek(key) {
		t.Error("expected Peek to return false when half-open with inflight")
	}
}

func TestCircuitBreaker_RecordFailure_OpenWithOverride(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Hour, nil)
	key := "test"

	// Trip the breaker
	cb.RecordFailure(key)

	if cb.State(key) != StateOpen {
		t.Error("expected circuit to be open")
	}

	// RecordFailure in open state with longer cooldown override should extend expiry
	cb.RecordFailure(key, 2*time.Hour)

	// Circuit should remain open
	if cb.State(key) != StateOpen {
		t.Error("expected circuit to remain open")
	}
}

func TestCircuitBreaker_RecordFailureWithStatus(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "test"

	// 401 should lock for 2 minutes
	decision := cb.RecordFailureWithStatus(key, 401, "unauthorized")
	if decision.Class != ErrorClassAuth {
		t.Errorf("expected ErrorClassAuth, got %v", decision.Class)
	}
	if decision.Cooldown != 2*time.Minute {
		t.Errorf("expected 2 minute cooldown, got %v", decision.Cooldown)
	}
	if !cb.IsModelLocked(key) {
		t.Error("model should be locked after 401")
	}

	// 429 should trigger exponential backoff
	decision = cb.RecordFailureWithStatus(key, 429, "rate limit exceeded")
	if decision.Class != ErrorClassRate {
		t.Errorf("expected ErrorClassRate, got %v", decision.Class)
	}
	if !decision.IncrementBackoff {
		t.Error("rate limit should increment backoff")
	}

	// 500 should lock for 1 second
	decision = cb.RecordFailureWithStatus(key, 500, "internal server error")
	if decision.Class != ErrorClassServer {
		t.Errorf("expected ErrorClassServer, got %v", decision.Class)
	}
	if decision.Cooldown != 1*time.Second {
		t.Errorf("expected 1 second cooldown, got %v", decision.Cooldown)
	}
}

func TestCircuitBreaker_ModelLock(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Second, nil)
	key := "agent:provider:model"

	// Lock the model
	cb.RecordFailureWithStatus(key, 429, "rate limit")

	if !cb.IsModelLocked(key) {
		t.Error("model should be locked")
	}

	until := cb.GetModelLockUntil(key)
	if until.IsZero() {
		t.Error("expected non-zero lock expiry")
	}

	// Wait for lock to expire
	time.Sleep(700 * time.Millisecond)

	if cb.IsModelLocked(key) {
		t.Error("model lock should have expired")
	}
}

func TestCircuitBreaker_RecordSuccessWithModel(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Second, nil)
	key := "agent:provider:model"

	// Lock the model with rate limit error
	cb.RecordFailureWithStatus(key, 429, "rate limit")

	if !cb.IsModelLocked(key) {
		t.Error("model should be locked after rate limit")
	}

	// Record 2 failures to trip the breaker
	cb.RecordFailureWithStatus(key, 500, "server error")

	if cb.State(key) != StateOpen {
		t.Error("circuit should be open")
	}

	// Wait for cooldown and allow half-open
	time.Sleep(1100 * time.Millisecond)
	cb.Allow(key)

	if cb.State(key) != StateHalfOpen {
		t.Error("circuit should be half-open")
	}

	// Record success should clear the model lock and close the circuit
	cb.RecordSuccessWithModel(key, "model")

	if cb.State(key) != StateClosed {
		t.Error("circuit should be closed after success")
	}

	if cb.IsModelLocked("model") {
		t.Error("model lock should be cleared after success")
	}
}

func TestCircuitBreaker_UnlockModel(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Hour, nil)
	key := "agent:provider:model"

	// Lock the model
	cb.RecordFailureWithStatus(key, 429, "rate limit")

	if !cb.IsModelLocked(key) {
		t.Error("model should be locked")
	}

	// Unlock the model
	cb.UnlockModel(key)

	if cb.IsModelLocked(key) {
		t.Error("model should be unlocked after UnlockModel")
	}

	// Backoff level should be reset
	if cb.GetBackoffLevel(key) != 0 {
		t.Errorf("backoff level should be 0 after unlock, got %d", cb.GetBackoffLevel(key))
	}
}

func TestCircuitBreaker_SnapshotDetailed(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Minute, nil)
	key1 := "agent1:provider1:model1"
	key2 := "agent2:provider2:model2"

	// Record failures to create circuits and locks
	cb.RecordFailureWithStatus(key1, 429, "rate limit")
	cb.RecordFailureWithStatus(key1, 500, "server error")
	cb.RecordFailureWithStatus(key2, 401, "unauthorized")

	snap := cb.SnapshotDetailed()

	circuits, ok := snap["circuits"].(map[string]interface{})
	if !ok {
		t.Fatal("circuits should be a map")
	}

	if len(circuits) != 2 {
		t.Errorf("expected 2 circuits, got %d", len(circuits))
	}

	c1, ok := circuits[key1].(map[string]interface{})
	if !ok {
		t.Fatal("circuit data should be a map")
	}

	if c1["state"] != "open" {
		t.Errorf("expected circuit state 'open', got %v", c1["state"])
	}

	locks, ok := snap["model_locks"].(map[string]string)
	if !ok {
		t.Fatal("model_locks should be a map")
	}

	if len(locks) == 0 {
		t.Error("expected at least one model lock")
	}

	backoffLevels, ok := snap["backoff_levels"].(map[string]int)
	if !ok {
		t.Fatal("backoff_levels should be a map")
	}

	if backoffLevels[key1] == 0 {
		t.Error("expected backoff level > 0 for rate-limited model")
	}
}

func TestCircuitBreaker_ReleaseHalfOpen_DecrementsInflight(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, 10*time.Millisecond, nil)
	key := "test"

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Wait for cooldown
	time.Sleep(15 * time.Millisecond)

	// Allow enters HalfOpen and increments halfOpenInflight
	if !cb.Allow(key) {
		t.Fatal("expected Allow to succeed in HalfOpen")
	}

	// ReleaseHalfOpen should free the inflight slot
	cb.ReleaseHalfOpen(key)

	// Allow should succeed again since ReleaseHalfOpen freed the slot
	if !cb.Allow(key) {
		t.Error("expected Allow to succeed after ReleaseHalfOpen freed the slot")
	}
}

// RecordOpaqueFailure must not contribute to the failure threshold (a client
// provoking an ambiguous body cannot bench a healthy provider), and in
// HalfOpen it must release the probe slot consumed by Allow so the circuit is
// not wedged.
func TestCircuitBreaker_RecordOpaqueFailure(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, 10*time.Millisecond, nil)
	key := "test"

	// Closed state: repeated opaque failures must not trip the breaker.
	for i := 0; i < 10; i++ {
		cb.RecordOpaqueFailure(key)
	}
	if cb.State(key) != StateClosed {
		t.Fatalf("opaque failures must not trip the breaker, got state %v", cb.State(key))
	}

	// Trip it, wait, then consume the single half-open probe.
	cb.RecordFailure(key)
	cb.RecordFailure(key)
	time.Sleep(15 * time.Millisecond)
	if !cb.Allow(key) {
		t.Fatal("expected Allow to succeed in HalfOpen")
	}

	// The opaque failure releases the probe slot without resolving the state.
	cb.RecordOpaqueFailure(key)
	if !cb.Allow(key) {
		t.Error("expected the half-open probe slot to be released by RecordOpaqueFailure")
	}
}

func TestCircuitBreaker_ReleaseHalfOpen_NoopOnClosedState(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "test"

	// Circuit is Closed by default
	cb.ReleaseHalfOpen(key)

	// No panic, circuit still Closed
	if cb.State(key) != StateClosed {
		t.Error("expected circuit to remain Closed after ReleaseHalfOpen on Closed state")
	}
}

func TestCircuitBreaker_ReleaseHalfOpen_NoopOnNonExistentCircuit(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, time.Second, nil)
	key := "non-existent"

	// Circuit doesn't exist at all — should be no-op (no panic)
	cb.ReleaseHalfOpen(key)

	// Circuit should still not exist (StateClosed for non-existent)
	if cb.State(key) != StateClosed {
		t.Error("expected StateClosed for non-existent circuit after ReleaseHalfOpen")
	}
}

func TestCircuitBreaker_HalfOpenInflightLeak_GuardsAgainstAbandonedProbe(t *testing.T) {
	cb := NewCircuitBreaker(2, 1, 1, 10*time.Millisecond, nil)
	key := "test"

	// Trip the breaker
	cb.RecordFailure(key)
	cb.RecordFailure(key)

	// Wait for cooldown
	time.Sleep(15 * time.Millisecond)

	// Allow enters HalfOpen and increments halfOpenInflight — simulating
	// a probe that was allowed but never completed (no RecordSuccess/Failure)
	if !cb.Allow(key) {
		t.Fatal("expected Allow to succeed in HalfOpen")
	}

	// halfOpenMaxRequests is 1, so no further probes allowed
	if cb.Allow(key) {
		t.Error("expected Allow to be rejected when HalfOpen with inflight = 1")
	}

	// ReleaseHalfOpen cleans up the abandoned probe
	cb.ReleaseHalfOpen(key)

	// Now Allow should succeed again
	if !cb.Allow(key) {
		t.Error("expected Allow to succeed after ReleaseHalfOpen cleaned up abandoned probe")
	}
}

// TestCircuitBreaker_ModelLockMonotonic pins NENYA-41: a later, softer
// failure must never shorten an active model lock — deadlines only extend.
func TestCircuitBreaker_ModelLockMonotonic(t *testing.T) {
	cb := NewCircuitBreaker(5, 1, 3, time.Second, nil)
	key := "agent:p:model"

	long := time.Now().Add(time.Hour)
	cb.mu.Lock()
	cb.modelLocks[key] = long
	cb.mu.Unlock()

	// Unknown-class failure locks for unknownCooldown (30s) — far shorter
	// than the active 1h lock, which must be preserved.
	decision := cb.RecordFailureWithStatus(key, 404, `{"error":"not found"}`)
	if !decision.ShouldLock {
		t.Fatal("expected unknown-class failure to lock")
	}

	cb.mu.Lock()
	got := cb.modelLocks[key]
	cb.mu.Unlock()
	if got.Before(long) {
		t.Fatalf("model lock shortened by softer failure: was ~%v away, now %v", time.Until(long), time.Until(got))
	}
}

// TestCircuitBreaker_ForceOpenMonotonic pins NENYA-41: a later ForceOpen
// with a shorter cooldown never shortens an active one.
func TestCircuitBreaker_ForceOpenMonotonic(t *testing.T) {
	cb := NewCircuitBreaker(5, 1, 3, time.Second, nil)
	key := "agent:p:model"

	cb.ForceOpen(key, time.Hour)
	cb.mu.Lock()
	longExpiry := cb.circuits[key].expiry
	cb.mu.Unlock()

	cb.ForceOpen(key, time.Second)

	cb.mu.Lock()
	got := cb.circuits[key].expiry
	cb.mu.Unlock()
	if got.Before(longExpiry) {
		t.Fatalf("ForceOpen shortened an active cooldown: %v -> %v", longExpiry, got)
	}
}

// TestCircuitBreaker_MinQuotaCooldown pins NENYA-41: quota-class decisions
// are floored at the configured minimum; other classes are untouched.
func TestCircuitBreaker_MinQuotaCooldown(t *testing.T) {
	cb := NewCircuitBreaker(5, 1, 3, time.Second, nil)
	// 90s makes the floor visible above the 60s quota backoff base.
	cb.SetMinQuotaCooldown(90 * time.Second)

	decision := cb.RecordFailureWithStatus("k1", 400, `{"error":"quota exceeded"}`)
	if decision.Class != ErrorClassQuota {
		t.Fatalf("expected quota class, got %q", decision.Class)
	}
	if decision.Cooldown < 90*time.Second {
		t.Fatalf("expected quota cooldown floored to >=90s, got %v", decision.Cooldown)
	}

	// Rate class is NOT floored: level-0 rate backoff is ~500ms ±5% — routed
	// through the public path so a broken class gate fails here.
	rate := cb.RecordFailureWithStatus("k2", 429, "")
	if rate.Class != ErrorClassRate {
		t.Fatalf("expected rate class, got %q", rate.Class)
	}
	if rate.Cooldown >= 90*time.Second {
		t.Fatalf("rate class unexpectedly floored: %v", rate.Cooldown)
	}

	// A negative setter value disables the floor.
	cb2 := NewCircuitBreaker(5, 1, 3, time.Second, nil)
	cb2.SetMinQuotaCooldown(-1)
	d := cb2.RecordFailureWithStatus("k3", 400, `{"error":"quota"}`)
	if d.Cooldown >= 90*time.Second {
		t.Fatalf("disabled floor still applied: %v", d.Cooldown)
	}
}

// TestCircuitBreaker_ExpiredOpenEvictsAtCapacity pins the NENYA-490 review
// r1 carve-out: a ForceOpen-only key (account/plan cooldown — nobody ever
// calls Allow on it) whose cooldown has EXPIRED is eviction-eligible at
// registry capacity. Without the carve-out, dormant expired-open circuits
// persist forever and pin capacity against the NENYA-31 bound.
func TestCircuitBreaker_ExpiredOpenEvictsAtCapacity(t *testing.T) {
	cb := NewCircuitBreaker(1, 1, 1, time.Minute, nil)
	cb.SetRegistryLimits(3, time.Hour)

	cb.ForceOpen("account:prov:deadbeef", 5*time.Millisecond)
	// The negative case (review r2): an ACTIVE (unexpired) ForceOpen circuit
	// must survive the same sweep — the carve-out is expiry-gated.
	cb.ForceOpen("account:prov:livebeef", time.Hour)
	time.Sleep(15 * time.Millisecond)

	// Fill the registry past the cap: the third getOrCreate triggers the
	// eviction pass, which must shed the expired-open account key.
	for i := 0; i < 3; i++ {
		cb.Allow("agent:prov:model" + string(rune('a'+i)))
	}

	cb.mu.Lock()
	_, alive := cb.circuits["account:prov:deadbeef"]
	_, activeAlive := cb.circuits["account:prov:livebeef"]
	cb.mu.Unlock()
	if alive {
		t.Fatal("an expired ForceOpen-only circuit must be eviction-eligible at capacity (NENYA-490 review r1)")
	}
	if !activeAlive {
		t.Fatal("an ACTIVE (unexpired) ForceOpen circuit must survive the sweep (review r2 negative case)")
	}
}
