package proxy

// Pins for d130a9c1 (NENYA-433): a CHARGED stream-head transport error
// must not block a lenient sticky failover — the failure happened
// during THIS sweep, so real health state (the healthy sibling) must
// win over the build-time Cooling snapshot. Pre-fix the sweep blocked
// and the client got the exhausted 503 despite the sibling. The flag's
// charged-only invariant (uncharged guard skips never widen the gate)
// is pinned by TestChargedFlagDiscriminatesSkipsFromDispatches
// (review round 1, finding 1).

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/testutil"
)

// newLenientStickyStreamProxy delegates to the shared charging fixture
// with sticky_provider=lenient (review round 1: the duplicated builder
// is gone — one fixture, no config drift).
func newLenientStickyStreamProxy(t *testing.T, urls []string) *Proxy {
	t.Helper()
	return newChargingStreamProxy(t, urls, false, false, "lenient")
}

// TestLenientStickyFailsOverAfterChargedTransportError pins the
// d130a9c1 sweep: a stream-head TRANSPORT error charges the first
// target, and the lenient sticky gate must allow the failover to the
// healthy sibling IN THE SAME SWEEP. Pre-fix the gate read the
// build-time Cooling snapshot (false for a mid-sweep charge) and the
// client got the exhausted 503.
func TestLenientStickyFailsOverAfterChargedTransportError(t *testing.T) {
	var badCalls, cleanCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		badCalls.Add(1)
		panic(http.ErrAbortHandler) // kill the connection before any bytes
	}))
	defer bad.Close()
	clean := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		cleanCalls.Add(1)
		writeCleanChatStream(w)
	}))
	defer clean.Close()

	p := newLenientStickyStreamProxy(t, []string{bad.URL, clean.URL})

	rec := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec, http.StatusOK)
	if badCalls.Load() != 1 || cleanCalls.Load() != 1 {
		t.Fatalf("the sweep must charge the failing target and serve from the sibling (bad=%d clean=%d)", badCalls.Load(), cleanCalls.Load())
	}
	if !strings.Contains(rec.Body.String(), `"content":"ok"`) {
		t.Fatalf("the healthy sibling must serve the client:\n%s", rec.Body.String())
	}

	// The charge benches the failing target: the next request goes
	// straight to the sibling.
	rec2 := chargingChatRequest(t, p)
	testutil.AssertResponseStatusCode(t, rec2, http.StatusOK)
	if badCalls.Load() != 1 || cleanCalls.Load() != 2 {
		t.Fatalf("the charged target must be benched (bad=%d clean=%d)", badCalls.Load(), cleanCalls.Load())
	}
}

// TestChargedFlagDiscriminatesSkipsFromDispatches pins the flag's
// charged-only invariant (review round 1, finding 1): guard skips and
// build errors never reach the provider and record NO circuit charge —
// they must NOT widen the charged-sweep gate; only a real dispatch
// round-trip failure (charged via recordNetworkError) may.
func TestChargedFlagDiscriminatesSkipsFromDispatches(t *testing.T) {
	rl := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{StickyProvider: "lenient"}}}
	rl.handleResumeAction(upstreamAction{Kind: actionContinue, SkipReason: "rate_limit"})
	if rl.chargedThisSweep {
		t.Fatal("an uncharged guard skip must not set chargedThisSweep")
	}
	rl.handleResumeAction(upstreamAction{Kind: actionContinue, SkipReason: "max_cost"})
	if rl.chargedThisSweep {
		t.Fatal("an uncharged cost skip must not set chargedThisSweep")
	}
	rl.handleResumeAction(upstreamAction{Kind: actionContinue, Release: func() {}, Retryable: true, UpstreamAttempted: true})
	if !rl.chargedThisSweep {
		t.Fatal("a real dispatch failure (charged) must set chargedThisSweep")
	}
}

// TestStickyChargedSweepAllowsFailover pins the charged-this-sweep
// decision table (d130a9c1): a LENIENT gate must allow failover for a
// charged reason regardless of the build-time Cooling snapshot; strict
// stays closed even on a charged sweep; an UNCHARGED sweep keeps the
// old Cooling gate; the default (no sticky) allows either way.
func TestStickyChargedSweepAllowsFailover(t *testing.T) {
	target := routing.UpstreamTarget{CoolKey: "a:p:m"} // not Cooling
	build := func(sticky string, charged bool) *retryLoop {
		rl := &retryLoop{opts: forwardOptions{Agent: config.AgentConfig{}}}
		rl.opts.Agent.StickyProvider = sticky
		rl.chargedThisSweep = charged
		return rl
	}
	for _, reason := range []failReason{failReasonStream, failReasonDispatch} {
		if !build("lenient", true).stickyAllowsFailover(reason, target) {
			t.Fatalf("a charged sweep must allow the lenient failover (%v)", reason)
		}
		if build("lenient", false).stickyAllowsFailover(reason, target) {
			t.Fatalf("an uncharged sweep keeps the Cooling gate (%v)", reason)
		}
		if build("strict", true).stickyAllowsFailover(reason, target) {
			t.Fatalf("strict stays closed even on a charged sweep (%v)", reason)
		}
		if !build("", true).stickyAllowsFailover(reason, target) {
			t.Fatalf("the default (no sticky) allows (%v)", reason)
		}
	}
}
