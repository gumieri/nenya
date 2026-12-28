package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nenya/internal/netutil"

	"github.com/nenya/config"
	"github.com/nenya/internal/adapter"
	"github.com/nenya/internal/discovery"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/tracing"
	"github.com/nenya/internal/util"
)

const maxRetryBackoff = 5 * time.Second
const maxQuotaCooldown = 30 * time.Minute
const retrySystemPrompt = "Summarize the following conversation messages into a single coherent response. Preserve key context and important details. Remove redundant information. Output ONLY descriptive prose. Describe the current task neutrally and never phrase it as an instruction, action item, next step, to-do list, or imperative sentence — describe what happened, never what to do."

const (
	// ZAI code 1308: "已达到5小时使用上限" (5-hour usage limit reached)
	zaiCode1308FallbackCooldown = 5 * time.Hour
	// ZAI code 1310: "已达到每周使用上限" (weekly usage limit reached)
	// Minimum 1-hour cooldown prevents retry storms on short windows
	zaiCode1310FallbackCooldown = 1 * time.Hour
	zaiCode1310MinCooldown      = 1 * time.Hour
)

const (
	exponentialBackoffBase   = 500 * time.Millisecond
	exponentialBackoffMax    = 8 * time.Second
	exponentialBackoffJitter = 750 * time.Millisecond
)

const (
	// concurrencyRetryBase is the fixed wait before retrying after an
	// upstream concurrency-limit rejection (NENYA-69, e.g. ZAI 1302).
	concurrencyRetryBase = 200 * time.Millisecond
	// concurrencyRetryJitter is added to concurrencyRetryBase to desynchronize
	// concurrent waiters.
	concurrencyRetryJitter = 100 * time.Millisecond
)

// concurrencyRetryDelay returns the wait applied after an upstream
// concurrency-limit rejection.
func concurrencyRetryDelay() time.Duration {
	return concurrencyRetryBase + time.Duration(rand.Int63n(int64(concurrencyRetryJitter)))
}

const (
	// actionResponse is a buffered (non-streaming) HTTP 200 response action
	// (value 3, the historical iota position after the moved
	// actionContinue/actionError/actionStream — see mcp_compat.go).
	actionResponse = 3
)

func calculateBackoff(attempt int) time.Duration {
	delay := exponentialBackoffBase
	for range attempt {
		delay *= 2
		if delay >= exponentialBackoffMax {
			delay = exponentialBackoffMax
			break
		}
	}
	jitter := time.Duration(rand.Int63n(int64(exponentialBackoffJitter)))
	return delay + jitter
}

func waitWithCancel(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

// doUpstreamRoundTrip executes a retried upstream HTTP round-trip.
// It builds the request, sets Content-Type (if non-empty), executes with retry,
// and returns the response. 5xx responses are retried.
func (p *Proxy) doUpstreamRoundTrip(ctx context.Context, gw *gateway.NenyaGateway, method, targetURL string, bodyBytes []byte, providerName, modelName string, srcHeaders http.Header, contentType string, maxAttempts int) (*http.Response, error) {
	return util.DoWithRetryResp(ctx, maxAttempts, func() (*http.Response, error) {
		upstreamReq, _, reqErr := p.buildUpstreamRequest(gw, ctx, method, targetURL, bodyBytes, providerName, modelName, "", "", srcHeaders)
		if reqErr != nil {
			return nil, reqErr
		}
		if contentType != "" {
			upstreamReq.Header.Set("Content-Type", contentType)
		}
		resp, fetchErr := gw.ClientForModel(providerName, modelName).Do(upstreamReq)
		if fetchErr != nil {
			if resp != nil {
				_ = resp.Body.Close()
			}
			return nil, fetchErr
		}
		if resp.StatusCode >= 500 {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("upstream error: %d", resp.StatusCode)
		}
		return resp, nil
	})
}

// bufferedEgressOpts groups the egress-policy inputs of the buffered
// response checkpoint (AGENTS.md §11 parameter grouping).
type bufferedEgressOpts struct {
	Canary pipeline.CanarResult
	// IdentityMarkers (aff26600): the request's cataloged prompt-carried
	// session identity markers; the buffered surface scan strips (strip
	// action) or counts (log action) their occurrences.
	IdentityMarkers []string
	IdentityAction  string
	Screen          *egressScreenRuntime
	EntropyRedacted bool
	// SigCache is the caller-namespaced thought-signature view (NENYA-189).
	// A nil view fails closed: the buffered path records no signature state.
	SigCache infra.ThoughtSignatureKV
	// StemRestoreMap is the request-scoped C050 cloak rendering map
	// (NENYA-360) — the buffered restore merges it with the gateway's
	// derived declared-term map.
	StemRestoreMap map[string]string
}

// retryLoop encapsulates the state and logic for retrying upstream requests.
// Maintains attempt counter, quota exhaustion flag, and request context across retries.
type retryLoop struct {
	p               *Proxy
	gw              *gateway.NenyaGateway
	w               http.ResponseWriter
	r               *http.Request
	opts            forwardOptions
	ctxLogger       *slog.Logger
	originalPayload []byte
	stream          bool
	// corrective is the most recent corrective-transform lineage for
	// re-dispatch (4b16e663 round 1): the media-budget cut, the summarized
	// payload, or the param-strip — RECENCY decides, so a later transform
	// never re-dispatches a stale earlier one (the type-ordered fields this
	// replaced let a post-media summarization be shadowed by the stale cut).
	corrective     map[string]interface{}
	correctiveKind string // "media" | "summary" | "param-strip" | "vendor-carve"
	// correctiveGen bumps on every corrective write; dispatchedGen snapshots
	// it at dispatch — the same-target 413 exemption fires only when a
	// corrective write happened AFTER the failed dispatch (a changed body),
	// never for a lineage that predates it (round 2).
	correctiveGen int
	dispatchedGen int
	// summarized latches the summarization retry (one attempt) and the
	// param-strip's shared gate; the lineages those produced live in
	// corrective.
	summarized bool
	// mediaDrops counts the ladder's corrective cuts for this request (the
	// step cap lives in media_budget.go).
	mediaDrops int
	// mediaDeclined latches a DECLINED media ladder on this request (round
	// 2): only then does a non-retryable 4xx snapshot for the exhaustion
	// relay — the sticky-exhaustion contract (generic 503) is preserved
	// everywhere else.
	mediaDeclined  bool
	attempt        int
	quotaExhausted bool
	// telemetry carries the once-per-request telemetry gates shared with
	// transformDeps across failover attempts (AUD-39 / AUD-35).
	telemetry routing.RequestTelemetry
	// lastStreamErr holds the final transport-level stream read error observed
	// across targets (distinct from an empty stream). Its detail is logged, not
	// echoed to the client after Exhausted(), to avoid leaking internal
	// network topology.
	lastStreamErr error
	// rateLimitedPairs tracks provider+account pairs that returned 429 during
	// this failover round (NENYA-41): later targets on the same pair are
	// skipped while a different pair remains eligible.
	// lastFailReason classifies the most recent target failure for the
	// sticky_provider failover gate (NENYA-18); reset before each dispatch.
	lastFailReason failReason
	// chargedThisSweep records that at least one CHARGED-class failure
	// (5xx / dispatch round-trip / stream-head transport / charged empty
	// body — real provider faults) happened during this sweep
	// (d130a9c1 / NENYA-433): stickyAllowsFailover's lenient case
	// consults it so a mid-sweep charge passes the gate on real health
	// state instead of the build-time Cooling snapshot. Guard skips and
	// build errors never reach the provider and must NOT set it (the
	// dispatch path discriminates via the action's UpstreamAttempted).
	// Every charged Dispatch/Stream site co-sets it today, so at
	// reachable points the gate currently simplifies to allowed — the
	// flag's contract value is the charged-only invariant plus any
	// FUTURE uncharged Dispatch/Stream site, which must keep the gate
	// closed. Set beside each charged reason assignment; never reset —
	// one retryLoop per request is one sweep.
	chargedThisSweep bool
	// keyBudgetCharged ensures the per-key daily token budget is charged
	// once per request, not per failover attempt (NENYA-20).
	keyBudgetCharged bool
	// keyOutputCharged latches the per-identity OUTPUT daily charge the
	// same way (issue 72939dae): one reservation per logical request.
	keyOutputCharged bool
	// providerBudgetSkipped records that at least one target was skipped
	// because its provider's daily budget was exhausted, and upstreamReached
	// records that at least one target actually attempted an upstream call
	// (a real dispatch or a retryable local failure) rather than being skipped
	// by a guard (NENYA-188).
	providerBudgetSkipped bool
	// peakSkipped records that at least one target was skipped because its
	// provider's peak_routing is "off" and the request instant fell inside
	// a peak window (NENYA-467). Like providerBudgetSkipped it shapes the
	// exhaustion response only when no upstream was reached — a real
	// provider fault must never be masked by the clock.
	peakSkipped      bool
	upstreamReached  bool
	rateLimitedPairs map[string]bool
	// failoverLedger records per-target sweep outcomes for the response
	// attribution headers and the structured exhaustion error (88839603):
	// X-Nenya-Attempted-Failovers / X-Nenya-Failover-Reason carry the
	// dispatched-and-failed chain on every response, and the exhaustion
	// error names targets_failed distinctly from targets_skipped.
	failoverLedger []failoverEvent
	// paramRejectRetried ensures the strip-and-retry safety net (NENYA-32)
	// fires at most once per request.
	paramRejectRetried bool
	// vendorCarveRetried gates the NENYA-482 carve corrective: exactly one
	// invalid_encrypted_content strip-and-resend per request.
	vendorCarveRetried bool
	// sameTargetRetries counts re-attempts of the last target performed
	// because a retryable failure had no later target to fail over to. It
	// is bounded by maxSameTargetRetries so a persistently retryable
	// failure (including ones that intentionally skip circuit-breaker
	// accounting, e.g. concurrency limits) cannot loop forever.
	sameTargetRetries int
	// dispatches counts every call to prepareAndSend, including guard skips
	// that dispatch nothing. It complements `attempt` (error actions only)
	// in the exhaustion log.
	dispatches int
	// waited records that handleActionError already slept (or deliberately
	// skipped the sleep for an immediate corrective retry) before Run decides
	// whether to repeat the same target, so the backoff is not applied twice.
	waited bool
	// lastUpstream4xx snapshots the most recent upstream 4xx-class
	// error so Exhausted can relay the real client-class status instead of
	// a generic 503 when the retry budget runs out.
	lastUpstream4xx *upstreamErrorSnapshot
}

// upstreamErrorSnapshot captures the parts of a retryable upstream error
// needed to re-render it to the client after the retry budget is exhausted.
type upstreamErrorSnapshot struct {
	provider string
	status   int
	body     []byte
}

// trackInFlight increments the in-flight gauge for the first target in
// the agent's fallback chain and returns a function that decrements it.
// The gauge uses the first target's model/agent/provider labels to represent
// the entire agent group's in-flight status. Safe to defer.
func (rl *retryLoop) trackInFlight() func() {
	if len(rl.opts.Targets) == 0 || rl.gw.Metrics == nil {
		return func() {}
	}
	rl.gw.Metrics.IncInFlight(rl.opts.Targets[0].Model, rl.opts.AgentName, rl.opts.Targets[0].Provider)
	return func() {
		rl.gw.Metrics.DecInFlight(rl.opts.Targets[0].Model, rl.opts.AgentName, rl.opts.Targets[0].Provider)
	}
}

// copyPayload clears and unmarshals the original payload into dest. Returns
// false on unmarshal failure (logs and skips target).
func (rl *retryLoop) copyPayload(dest map[string]any, idx int) bool {
	for k := range dest {
		delete(dest, k)
	}
	if err := json.Unmarshal(rl.originalPayload, &dest); err != nil {
		rl.ctxLogger.Error("failed to unmarshal payload for target",
			"target", idx+1, "total", len(rl.opts.Targets), "err", err)
		return false
	}
	// NENYA-482: a re-dispatch (idx > 0) targets a different account or
	// provider — the vendor-bound continuation state the originator minted
	// (encrypted reasoning content, thought signatures) cannot be used
	// there. Carve the fresh copy; the original bytes stay pristine and the
	// first dispatch replays verbatim.
	if idx > 0 && routing.CarveVendorBoundContinuation(dest) {
		rl.ctxLogger.Warn("carved vendor-bound continuation state for re-dispatch",
			"target", idx+1, "total", len(rl.opts.Targets))
	}
	return true
}

// actionOutcome classifies how the retry loop should proceed after a
// dispatched target.
type actionOutcome struct {
	// handled marks a terminal outcome: a response (or terminal error) was
	// written to the client and the loop must stop.
	handled bool
	// retryable marks a transient failure that may be re-attempted on the
	// same target when no later target remains. Run decides whether to
	// advance (a later target exists) or repeat (last target).
	retryable bool
	// status is the upstream HTTP status for error outcomes (0 otherwise),
	// used to keep 413 failover-only.
	status int
}

// failoverEvent is one sweep-outcome entry in the request's failover
// attribution ledger (88839603): a target either FAILED (dispatched and
// errored — Reason names the failure class) or was SKIPPED before any
// dispatch (a guard denial — Reason is the guard's own skip spelling).
type failoverEvent struct {
	Target  string `json:"target"`
	Reason  string `json:"reason"`
	Skipped bool   `json:"-"`
}

// recordFailover appends one sweep-outcome entry (deduplicated per target —
// a same-target retry must not multiply the attribution) and, for FAILED
// entries, refreshes the response attribution headers: sweep order is the
// header order and the latest failure is the failover reason. Skipped
// targets never touched the wire, so they stay off the headers and surface
// only in the structured exhaustion error.
func (rl *retryLoop) recordFailover(target routing.UpstreamTarget, reason string, skipped bool) {
	entry := failoverEvent{Target: target.Provider + "/" + target.Model, Reason: reason, Skipped: skipped}
	for _, prev := range rl.failoverLedger {
		if prev == entry {
			return
		}
	}
	rl.failoverLedger = append(rl.failoverLedger, entry)
	if skipped {
		return
	}
	attempted := make([]string, 0, len(rl.failoverLedger))
	// 88839603 round-1 MINOR-2: the header dedupes per TARGET — a
	// same-target retry that failed under a different class must not read
	// "p1/test-model,p1/test-model". The ledger keeps both events (honest
	// event semantics); the attribution channel lists each target once.
	seenTargets := make(map[string]bool, len(rl.failoverLedger))
	for _, e := range rl.failoverLedger {
		if e.Skipped || seenTargets[e.Target] {
			continue
		}
		seenTargets[e.Target] = true
		attempted = append(attempted, e.Target)
	}
	rl.w.Header().Set("X-Nenya-Attempted-Failovers", strings.Join(attempted, ","))
	rl.w.Header().Set("X-Nenya-Failover-Reason", reason)
}

// continueFailedReasons names actionContinue outcomes where the target WAS
// dispatched and the exchange failed without a classifiable status — the
// HTML-rejection shape: a real response arrived but is unusable output.
// They file as FAILED entries under their own spelling rather than skipped
// (the target touched the wire), without flipping UpstreamAttempted so the
// sweep's charge semantics stay untouched — attribution only
// (88839603 round-1 MAJOR-1; the spelling is deliberate per round-1 NIT-2:
// "dispatch" would under-state an exchange that produced output).
var continueFailedReasons = map[string]bool{"html_response": true}

// recordContinueOutcome records the ledger entry for an outcome that
// continues the sweep: a guard skip (never dispatched — its SkipReason is
// the guard's own spelling), a dispatched-and-failed continue
// (continueFailedReasons), or a transport-level dispatch failure (the
// round-trip happened and died before any response). The two terminal
// refusal renderings (dispatch_blocked/frame_blocked) surface their own
// structured errors and never reach exhaustion, so they carry no entry.
func (rl *retryLoop) recordContinueOutcome(target routing.UpstreamTarget, action upstreamAction) {
	if action.UpstreamAttempted {
		reason := "dispatch"
		if action.SkipReason != "" {
			reason = action.SkipReason
		}
		rl.recordFailover(target, reason, false)
		return
	}
	if continueFailedReasons[action.SkipReason] {
		rl.recordFailover(target, action.SkipReason, false)
		return
	}
	switch action.SkipReason {
	case "", "dispatch_blocked", "frame_blocked":
		return
	}
	rl.recordFailover(target, action.SkipReason, true)
}

// failoverArrays splits the ledger for the structured exhaustion error:
// FAILED entries (dispatched, errored) and SKIPPED entries (guard denials
// that never touched the wire) name targets distinctly (88839603).
func (rl *retryLoop) failoverArrays() (failed, skipped []failoverEvent) {
	for _, e := range rl.failoverLedger {
		if e.Skipped {
			skipped = append(skipped, e)
		} else {
			failed = append(failed, e)
		}
	}
	return failed, skipped
}

// handleActionResult dispatches on action.Kind and reports whether the
// request is handled and, when not, whether the failure is retryable.
func (rl *retryLoop) handleActionResult(i int, target routing.UpstreamTarget, action upstreamAction) actionOutcome {
	defer action.ReleaseSlot()
	// Any outcome other than a classified upstream error invalidates the
	// retryable-4xx snapshot: the exhaustion relay must reflect the last
	// failure. handleUpstreamError re-snapshots when this attempt is itself a
	// retryable 4xx.
	// A guard skip never attempted an upstream call; every other outcome did
	// (a real response, a classified upstream error, an HTML rejection, or a
	// retryable local failure). This is what keeps the budget-exhaustion report
	// from masking a later target's real failure (NENYA-188).
	if action.UpstreamAttempted || action.Kind != actionContinue || action.Retryable {
		rl.upstreamReached = true
	}
	if action.Kind != actionError {
		rl.lastUpstream4xx = nil
	}
	switch action.Kind {
	case actionContinue:
		rl.recordContinueOutcome(target, action)
		return rl.handleResumeAction(action)
	case actionError:
		return rl.handleErrorActionOutcome(i, target, action)
	case actionStream:
		out := rl.handleStreamAction(i, target, action)
		if !out.handled && out.retryable {
			rl.recordFailover(target, "stream", false)
		}
		return out
	default:
		return rl.handleNonStreamingActionOutcome(i, target, action)
	}
}

// handleErrorActionOutcome classifies an upstream error action.
// retrySignalRetry is eligible for a same-target repeat; retrySignalContinue
// only advances.
func (rl *retryLoop) handleErrorActionOutcome(i int, target routing.UpstreamTarget, action upstreamAction) actionOutcome {
	if action.Resp.StatusCode >= http.StatusInternalServerError {
		rl.lastFailReason = failReason5xx
		rl.chargedThisSweep = true // a provider-fault 5xx charges the breaker
		rl.recordFailover(target, "5xx", false)
	} else {
		rl.lastFailReason = failReason4xx
		rl.recordFailover(target, "4xx", false)
	}
	status := action.Resp.StatusCode
	switch rl.handleActionError(i, target, action) {
	case retrySignalDone:
		return actionOutcome{handled: true, status: status}
	case retrySignalRetry:
		return actionOutcome{retryable: true, status: status}
	}
	return actionOutcome{status: status}
}

// handleResumeAction handles a local dispatch outcome (network failure or
// guard skip): a network failure is retryable. Backoff is applied by Run
// immediately before a same-target repeat, so a plain failover to a healthy
// later target stays immediate. NENYA-363: a dispatch-verification block is
// terminal — the structured 403 is written and the loop ends, because the
// CONTENT is what is blocked and no other provider would accept it either.
func (rl *retryLoop) handleResumeAction(action upstreamAction) actionOutcome {
	if action.SkipReason == "dispatch_blocked" {
		writeStructuredError(rl.w, http.StatusForbidden, infra.ErrorKindDispatchBlocked,
			"the request body was refused by the dispatch verification pass")
		return actionOutcome{handled: true}
	}
	if action.SkipReason == "frame_blocked" {
		writeStructuredError(rl.w, http.StatusBadRequest, infra.ErrorKindInvalidRequest,
			"the request frame was refused by the configured field policy")
		return actionOutcome{handled: true}
	}
	rl.lastFailReason = failReasonDispatch
	if action.UpstreamAttempted {
		// A real dispatch round-trip failed at the network layer and
		// charged via recordNetworkError. Guard skips (rate_limit,
		// budgets, max_cost, breaker-open) and build errors never reach
		// the provider and record NO charge — they must not widen the
		// charged-sweep gate (review round 1, finding 1).
		rl.chargedThisSweep = true
	}
	if action.SkipReason == "provider_budget" {
		rl.providerBudgetSkipped = true
	}
	if action.SkipReason == "peak_window" {
		rl.peakSkipped = true
	}
	return actionOutcome{retryable: action.Retryable}
}

// handleStreamAction maps a streaming attempt result to a loop outcome.
func (rl *retryLoop) handleStreamAction(i int, target routing.UpstreamTarget, action upstreamAction) actionOutcome {
	result := rl.p.streamResponse(streamResponseOpts{
		gw:              rl.gw,
		w:               rl.w,
		r:               rl.r,
		target:          target,
		agentName:       rl.opts.AgentName,
		sourceFormat:    rl.opts.SourceFormat,
		windowCompacted: rl.opts.WindowCompacted,
		cacheKey:        rl.opts.CacheKey,
		cooldown:        rl.opts.Cooldown,
		payload:         rl.opts.Payload,
		targets:         rl.opts.Targets,
		idx:             i,
		tokenCount:      rl.opts.TokenCount,
		apiKey:          rl.opts.APIKey,
		canary:          rl.opts.Canary,
		identityMarkers: rl.opts.IdentityMarkers,
		identityAction:  rl.opts.IdentityAction,
		stemMap:         rl.opts.StemRestoreMap,
		dispatchAt:      action.DispatchAt,
	}, action)
	if result.Terminal {
		// Response fully written (content-policy block): stop, never append
		// another target's output to the committed bytes.
		return actionOutcome{handled: true}
	}
	if result.Empty {
		if result.FailoverReason == streamFailoverPolicyRefusal {
			rl.lastFailReason = failReasonPolicy
			rl.ctxLogger.Warn("policy refusal before any output, failing over without breaker charge",
				"model", target.Model, "provider", target.Provider)
			return actionOutcome{retryable: true}
		}
		if result.FailoverReason == streamFailoverRefusal {
			rl.lastFailReason = failReasonRefusal
			rl.ctxLogger.Warn("refusal before any output, failing over without breaker charge",
				"model", target.Model, "provider", target.Provider)
			return actionOutcome{retryable: true}
		}
		// NENYA-411 (d266cf78): a CHARGED empty stream is the same
		// provider-fault outcome as the non-streaming empty body
		// (b0e0151) — map to failReason5xx, whose lenient case allows
		// the failover unconditionally. failReasonStream's lenient case
		// gates on build-time target.Cooling — false for a target
		// charged during THIS sweep — so lenient sticky blocked an
		// empty-stream sweep despite a healthy sibling (the pin's
		// pre-fix wire: the exhausted 503, provider_error "All upstream
		// targets exhausted").
		rl.lastFailReason = failReason5xx
		rl.chargedThisSweep = true // the charged empty stream is a provider fault (NENYA-411)
		rl.ctxLogger.Warn("empty stream from upstream, trying next target",
			"model", target.Model, "provider", target.Provider)
		return actionOutcome{retryable: true}
	}
	if result.Err != nil {
		// Transport-level failure before any stream bytes: fail over; on the
		// last target Exhausted() surfaces the error.
		rl.lastFailReason = failReasonStream
		rl.chargedThisSweep = true // the head site charges the breaker for a transport error
		rl.lastStreamErr = result.Err
		rl.ctxLogger.Warn("stream read error from upstream, trying next target",
			"err", result.Err, "model", target.Model, "provider", target.Provider)
		return actionOutcome{retryable: true}
	}
	return actionOutcome{handled: true}
}

// observeCloakTokenInflation observes the C050 token-inflation histogram
// (NENYA-360): the dispatched estimate against the pre-chain estimate,
// ONLY on requests whose stems were cloaked. The delta is the whole
// chain's — documented: on a trimming request it can land negative, and
// the canary marker rides post-chain so it is inside the dispatched
// estimate.
func observeCloakTokenInflation(gw *gateway.NenyaGateway, dp dispatchParams, agentName string, target routing.UpstreamTarget, inputEstimate int) {
	if len(dp.StemRestoreMap) > 0 && dp.PreChainEstimate > 0 {
		gw.Metrics.ObserveCloakTokenInflation(agentName, target.Model, target.Provider, inputEstimate-dp.PreChainEstimate)
	}
}

// handleNonStreamingActionOutcome maps a non-streaming attempt result to a
// loop outcome (the actionResponse case plus the defensive default).
func (rl *retryLoop) handleNonStreamingActionOutcome(i int, target routing.UpstreamTarget, action upstreamAction) actionOutcome {
	if action.Kind != actionResponse {
		return actionOutcome{}
	}
	if action.Resp.StatusCode >= http.StatusInternalServerError {
		rl.recordFailover(target, "5xx", false)
	} else if action.Resp.StatusCode >= http.StatusBadRequest {
		rl.recordFailover(target, "4xx", false)
	}
	egress := bufferedEgressOpts{
		Canary:          rl.opts.Canary,
		IdentityMarkers: rl.opts.IdentityMarkers,
		IdentityAction:  rl.opts.IdentityAction,
		Screen:          rl.opts.Screen,
		EntropyRedacted: rl.opts.EntropyRedacted,
		SigCache:        scopedThoughtSigCache(rl.gw, rl.opts.APIKey),
		StemRestoreMap:  rl.opts.StemRestoreMap,
	}
	result := rl.p.handleNonStreamingResponse(rl.gw, rl.w, rl.r, target, rl.opts.AgentName, rl.opts.SourceFormat, action, rl.opts.CacheKey, rl.opts.Cooldown, egress)
	if result.Terminal {
		// 403 already written (exfil block): stop the loop.
		return actionOutcome{handled: true}
	}
	if result.Empty {
		if result.FailoverReason == streamFailoverRefusal {
			rl.lastFailReason = failReasonRefusal
			rl.ctxLogger.Warn("refusal embedded in HTTP-200 body, failing over without breaker charge",
				"model", target.Model, "provider", target.Provider)
			return actionOutcome{retryable: true}
		}
		// Round 4: the charged target is a provider-fault outcome — map to
		// failReason5xx (lenient allows it unconditionally). failReasonStream
		// would gate on target.Cooling, which only the build-time flags set
		// (breaker-open at build, routing/targets.go — a CB charge during the
		// sweep leaves it false) and the sweep stays blocked (observed:
		// reason=6, sticky blocks, exhausted 503).
		rl.lastFailReason = failReason5xx
		rl.chargedThisSweep = true // a charged non-streaming empty body is a provider fault
		rl.ctxLogger.Warn("empty non-streaming response from upstream, trying next target",
			"model", target.Model, "provider", target.Provider)
		return actionOutcome{retryable: true}
	}
	return actionOutcome{handled: true}
}

// newRetryLoop creates a retryLoop with the given parameters.
func newRetryLoop(p *Proxy, gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, opts forwardOptions) (*retryLoop, error) {
	ctxLogger := gw.Logger.With("operation", "forward", "agent", opts.AgentName, "api_key", opts.KeyRef)

	// Identity output ceiling (72939dae): clamp the dispatched output cap
	// before the payload bytes are captured, so every attempt and
	// continuation carries the clamped cap.
	clampIdentityOutputCeiling(gw, opts.Payload, opts.APIKey)

	originalPayload, err := json.Marshal(opts.Payload)
	if err != nil {
		ctxLogger.Error("failed to marshal original payload for retry loop", "err", err)
		return nil, err
	}

	if (gw.Config.Compaction.Enabled != nil && *gw.Config.Compaction.Enabled) && gw.Config.Compaction.JSONMinify != nil && *gw.Config.Compaction.JSONMinify {
		minified := bytes.NewBuffer(make([]byte, 0, len(originalPayload)))
		err = json.Compact(minified, originalPayload)
		if err != nil {
			ctxLogger.Warn("failed to minify JSON payload, using original", "err", err)
		} else {
			originalPayload = minified.Bytes()
		}
	}

	return &retryLoop{
		p:                p,
		gw:               gw,
		w:                w,
		r:                r,
		opts:             opts,
		ctxLogger:        ctxLogger,
		originalPayload:  originalPayload,
		stream:           opts.Stream,
		rateLimitedPairs: make(map[string]bool),
	}, nil
}

// accountPair returns the round-scoped dedup key for a target: provider plus
// account when multi-account, provider alone otherwise.
func (rl *retryLoop) accountPair(target routing.UpstreamTarget) string {
	if target.AccountName != "" {
		return target.Provider + "/" + target.AccountName
	}
	return target.Provider
}

// markRateLimitedPair records that a target's provider+account pair returned
// 429 during this failover round.
func (rl *retryLoop) markRateLimitedPair(target routing.UpstreamTarget) {
	rl.rateLimitedPairs[rl.accountPair(target)] = true
}

// shouldSkipRateLimitedPair decides whether a target is benched for the
// remainder of the round: its provider+account pair already returned 429 AND
// a different un-limited pair remains later in the chain (a single-credential
// chain never skips, preserving backoff-retry semantics).
func (rl *retryLoop) shouldSkipRateLimitedPair(i int, target routing.UpstreamTarget) bool {
	if !rl.rateLimitedPairs[rl.accountPair(target)] {
		return false
	}
	return rl.hasOtherEligiblePair(i)
}

// hasOtherEligiblePair reports whether any target after index i belongs to a
// provider+account pair that has not already been rate-limited this round.
// The target at index i itself is excluded from the scan, so a sole
// single-credential chain reports false (preserving its backoff semantics).
func (rl *retryLoop) hasOtherEligiblePair(i int) bool {
	if i < 0 || i >= len(rl.opts.Targets) {
		return false
	}
	for j := i + 1; j < len(rl.opts.Targets); j++ {
		if pair := rl.accountPair(rl.opts.Targets[j]); !rl.rateLimitedPairs[pair] {
			return true
		}
	}
	return false
}

// consumeErrorBody reads the upstream error response's (limited) body into
// the action and closes it. A mid-body read failure is logged loudly: the
// truncated payload feeds retryable-phrase classification, so a flipped
// retryable↔terminal decision must be traceable (NENYA-332 — the read error
// used to be swallowed silently).
func (rl *retryLoop) consumeErrorBody(target routing.UpstreamTarget, action *upstreamAction) {
	var bodyReadErr error
	action.Body, bodyReadErr = io.ReadAll(io.LimitReader(action.Resp.Body, pipeline.MaxErrorBodyBytes))
	_ = action.Resp.Body.Close()
	if bodyReadErr != nil && !errors.Is(bodyReadErr, context.Canceled) {
		// A mid-body network reset truncated the error payload that feeds
		// retryable-phrase classification — surface it loudly so a flipped
		// retryable↔terminal decision is traceable (NENYA-332). Client
		// cancellation while draining the body is benign teardown, not a
		// classification hazard — skip the warning for it.
		rl.ctxLogger.Warn("upstream error body read failed; classification runs on a truncated body",
			"model", target.Model, "provider", target.Provider,
			"status", action.Resp.StatusCode, "error_message", bodyReadErr.Error())
	}
}

// clientCanceledDuringErrorHandling reports a connection-scoped cancel
// (NENYA-42): the client is gone, so the error handling surfaces nothing,
// mutates no resilience state, and releases the consumed probe slot.
func (rl *retryLoop) clientCanceledDuringErrorHandling(action upstreamAction, coolKey, model, provider string) bool {
	if err := rl.r.Context().Err(); err != nil {
		action.Cancel()
		// A consumed half-open probe slot would otherwise leak.
		rl.gw.AgentState.CB.ReleaseHalfOpen(coolKey)
		rl.ctxLogger.Info("client context canceled during upstream error handling",
			"model", model, "provider", provider, "error_message", err.Error())
		return true
	}
	return false
}

// setCorrective installs the most recent corrective-transform lineage
// (4b16e663): recency decides — a later transform always supersedes an
// earlier one regardless of kind.
func (rl *retryLoop) setCorrective(kind string, payload map[string]interface{}) {
	rl.corrective = payload
	rl.correctiveKind = kind
	rl.correctiveGen++
}

// correctivePayload returns the most recent corrective-transform lineage
// for re-dispatch — the media-budget cut, the summarized payload, or the
// param-strip in recency order — or nil when the loop re-dispatches from
// the pristine original.
func (rl *retryLoop) correctivePayload() map[string]interface{} {
	return rl.corrective
}

// paramRejectCorrectiveRetry runs the NENYA-32 safety net: a 400 naming a
// parameter the compat table knows how to drop gets one strip-and-retry
// chance, re-entering the loop immediately (no backoff) with the stripped
// payload. Context-length handling keeps precedence upstream of this.
func (rl *retryLoop) paramRejectCorrectiveRetry(i int, target routing.UpstreamTarget, action upstreamAction) bool {
	if action.Resp.StatusCode != http.StatusBadRequest {
		return false
	}
	if !rl.maybeStripAndRetryParamReject(i, target, action) {
		return false
	}
	rl.waited = true // corrective retry: no backoff, Run must not sleep
	// The retry re-dispatches and consumes a fresh probe; release this
	// attempt's probe so the corrective retry does not leak a slot.
	rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	return true
}

// vendorBoundCorrectiveRetry runs the NENYA-482 carve corrective: a 400
// naming invalid_encrypted_content is failover-induced — the payload
// carries vendor-bound continuation state (encrypted reasoning content,
// thought signatures) minted by another account, which the target cannot
// decrypt or validate. The state is carved and the SAME target gets exactly
// one corrective re-dispatch, re-entering the loop immediately (no backoff)
// with the carved payload in the corrective slot. Sits with the param-reject
// net: it bypasses request-scoped rules for its attempt — the failure is
// ours to fix, not the client's.
func (rl *retryLoop) vendorBoundCorrectiveRetry(i int, target routing.UpstreamTarget, action upstreamAction) bool {
	if action.Resp == nil || action.Resp.StatusCode != http.StatusBadRequest {
		return false
	}
	if rl.vendorCarveRetried || !strings.Contains(string(action.Body), "invalid_encrypted_content") {
		return false
	}
	// Work on the current corrective lineage when one exists (recency
	// decides — 4b16e663); the carve must not compound with prior
	// per-target transforms on the original bytes.
	var payload map[string]interface{}
	if cp := rl.correctivePayload(); cp != nil {
		clone := make(map[string]interface{}, len(cp))
		for k, v := range cp {
			clone[k] = v
		}
		payload = clone
	} else {
		cp := make(map[string]interface{}, 16)
		if !rl.copyPayload(cp, i) {
			return false
		}
		payload = cp
	}
	if !routing.CarveVendorBoundContinuation(payload) {
		return false
	}
	rl.vendorCarveRetried = true
	rl.setCorrective("vendor-carve", payload)
	rl.gw.Metrics.RecordVendorCarve(target.Provider, target.Model)
	rl.ctxLogger.Warn("carved vendor-bound continuation state for corrective resend",
		"model", target.Model, "provider", target.Provider)
	rl.waited = true // corrective retry: no backoff, Run must not sleep
	rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	return true
}

// handleActionError processes an upstream error action, applies backoff, and returns a loop signal.
// handleRequestScopedError applies the NENYA-42 client-fault handling when
// the upstream error is request-scoped: an operator request_scoped_errors
// rule wins, else the built-in request-fault matchers apply (NENYA-488b —
// Cloudflare 1010 bans, 405 method refusals). The client's payload is at
// fault: no cooldown/rotation state is charged, the probe slot is released,
// and the upstream error surfaces directly to the client. Returns the
// terminal signal and handled=true, or handled=false when the error is not
// request-scoped (context-length handling above wins over rules — an
// operator rule cannot disable the summarization retry for ctx-limit
// shapes).
func (rl *retryLoop) handleRequestScopedError(target routing.UpstreamTarget, action upstreamAction) (retrySignal, bool) {
	matched := rl.p.matchRequestScopedError(rl.gw, target.Provider, action.Resp.StatusCode, action.Body)
	builtin := ""
	if matched == nil {
		builtin = defaultRequestFaultReason(action.Resp.StatusCode, action.Body)
	}
	if matched == nil && builtin == "" {
		var zero retrySignal // RetrySignalContinue — ignored when handled=false
		return zero, false
	}
	gwErr := ParseProviderError(target.Provider, action.Resp.StatusCode, action.Body, nil)
	if matched != nil {
		rl.ctxLogger.Warn("request-scoped error from provider, failing without rotation",
			"model", target.Model, "provider", target.Provider, "status", action.Resp.StatusCode,
			"rule_pattern", matched.MessagePattern)
	} else {
		rl.ctxLogger.Warn("request-scoped error from builtin matcher, failing without rotation",
			"model", target.Model, "provider", target.Provider, "status", action.Resp.StatusCode,
			"rule_pattern", builtin)
	}
	action.Cancel()
	// No circuit outcome is recorded for a client-fault error; release the
	// probe slot consumed by the pre-dispatch guard.
	rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	rl.writeUpstreamErrorToClient(action.Resp.StatusCode, gwErr)
	return retrySignalDone, true
}

func (rl *retryLoop) handleActionError(i int, target routing.UpstreamTarget, action upstreamAction) retrySignal {
	rl.attempt++
	// Any previously remembered upstream 4xx verdict is stale the moment a
	// new upstream error is classified; rememberUpstream4xx re-snapshots
	// below when this failure is itself 4xx-class.
	rl.lastUpstream4xx = nil
	rl.consumeErrorBody(target, &action)
	// The upstream response is fully consumed; release its request context on
	// every path so retries do not abandon in-flight upstream contexts.
	// CancelFunc is idempotent, so the later cancels are harmless.
	if action.Cancel != nil {
		action.Cancel()
	}

	// Connection-scoped (client cancel/disconnect, NENYA-42): the client is
	// gone. Surface nothing, mutate no resilience state, retry nothing.
	if rl.clientCanceledDuringErrorHandling(action, target.CoolKey, target.Model, target.Provider) {
		return retrySignalDone
	}

	// Attempted-set (NENYA-41): a 429 rate/quota failure benches the target's
	// provider+account pair for the remainder of this failover round — the
	// same credential would just 429 again. Other pairs are still eligible.
	if action.Resp.StatusCode == http.StatusTooManyRequests {
		rl.markRateLimitedPair(target)
	}

	if util.IsContextLengthError(action.Resp.StatusCode, string(action.Body)) {
		return rl.handleContextLimitError(i, target, action)
	}

	// Media-budget recovery ladder (4b16e663): a provider media-count /
	// payload-too-large rejection drops the oldest inline media and
	// re-dispatches immediately. Context-length handling keeps precedence
	// (an overflow naming media is still an overflow — an operator rule
	// cannot disable it, same as the summarization retry). A DECLINED
	// ladder falls through: the param-reject net, the request-scoped rules
	// (NENYA-42), and normal upstream handling all still see the error.
	if util.IsMediaLimitError(action.Resp.StatusCode, string(action.Body)) {
		if signal := rl.handleMediaLimitError(target, action); signal != retrySignalContinue {
			return signal
		}
	}

	// Param-reject safety net (NENYA-32): a 400 that names a parameter the
	// compat table knows how to drop gets one strip-and-retry chance.
	// Context-length handling above keeps precedence; when the safety net
	// fires it re-enters the loop immediately (no backoff) with the
	// stripped payload, bypassing request-scoped rules for that attempt.
	if rl.paramRejectCorrectiveRetry(i, target, action) {
		return retrySignalRetry
	}

	// Vendor-bound carve corrective (NENYA-482): a 400 naming
	// invalid_encrypted_content is failover-induced — the payload carries
	// continuation state a sibling target cannot decrypt or validate. Carve
	// + one same-target resend, ahead of the request-scoped rules (same
	// bypass rationale as the param-reject net above).
	if rl.vendorBoundCorrectiveRetry(i, target, action) {
		return retrySignalRetry
	}

	// Request-scoped via provider config (NENYA-42) + the built-in
	// request-fault matchers (NENYA-488b): the client's payload is at
	// fault — skip cooldown/rotation and surface directly. Extracted to
	// keep this dispatcher under the complexity gate.
	if signal, handled := rl.handleRequestScopedError(target, action); handled {
		return signal
	}

	// Refusal taxonomy (f58d9c89): a credential/plan diagnosis outranks
	// status-class retryability — an operator classifying 403/429
	// retryable must not make a plan refusal charge provider health
	// (NENYA-42: the account or plan is the verdict, not provider
	// illness). No cooldown, no circuit outcome; the sweep advances (a
	// sibling provider may serve) and the last refusal surfaces verbatim.
	// Sits after the operator rules (they win) and before
	// handleUpstreamError's status-class cascade (the refusal beats
	// retryability).
	if class := util.ClassifyUpstreamRefusal(action.Resp.StatusCode, string(action.Body)); class != "" {
		rl.gw.Metrics.RecordRefusalHealthSkip(target.Provider, target.Model, class)
		rl.lastFailReason = failReasonRefusal
		rl.ctxLogger.Warn("upstream refusal diagnosed, continuing without charging health",
			"class", class, "status", action.Resp.StatusCode, "body", redactForLog(string(action.Body), rl.gw))
		rl.gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		if i+1 < len(rl.opts.Targets) {
			return retrySignalContinue
		}
		logErrorRetryable(rl.ctxLogger, action.Body, rl.gw, "refusal diagnosed, no more targets")
		// The last refusal surfaces verbatim (the tail's Done write, which
		// this early return bypasses).
		gwErr := ParseProviderError(target.Provider, action.Resp.StatusCode, action.Body, nil)
		rl.writeUpstreamErrorToClient(action.Resp.StatusCode, gwErr)
		return retrySignalDone
	}

	signal, retryDelay := rl.handleUpstreamError(i, target, action)
	rl.rememberUpstream4xx(target, action, signal)
	if signal == retrySignalDone {
		gwErr := ParseProviderError(target.Provider, action.Resp.StatusCode, action.Body, nil)
		rl.writeUpstreamErrorToClient(action.Resp.StatusCode, gwErr)
		return retrySignalDone
	}
	return rl.pacingAfterUpstreamError(target, action, signal, retryDelay)
}

// pacingAfterUpstreamError applies the post-handling pacing: max_retries
// enforcement, the concurrency-limited fixed pacing, then generic
// exponential backoff (unless the handler already paced). Returns the loop
// signal for the sweep.
func (rl *retryLoop) pacingAfterUpstreamError(target routing.UpstreamTarget, action upstreamAction, signal retrySignal, retryDelay time.Duration) retrySignal {
	// max_retries bounds the retry budget. handleActionError increments
	// attempt only for upstream error actions, and Run's top-of-loop check
	// (attempt > Max) lets same-target/local repeats consume the remainder;
	// together, Max permits Max retries beyond the initial attempt.
	if rl.opts.MaxRetries > 0 && rl.attempt > rl.opts.MaxRetries {
		return retrySignalBreak
	}
	// Concurrency saturation follows its own short fixed pacing: honor the
	// delay handleUpstreamError derived, then mark the wait so Run does not
	// add the generic backoff on top.
	if signal == retrySignalRetry && adapter.ForProvider(target.Provider).NormalizeError(action.Resp.StatusCode, action.Body) == adapter.ErrorConcurrencyLimited {
		if retryDelay > 0 {
			rl.ctxLogger.Info("retrying with concurrency delay",
				"model", target.Model, "delay_ms", retryDelay.Milliseconds())
			waitWithCancel(rl.r.Context(), retryDelay)
		}
		rl.waited = true
		return signal
	}
	if retryDelay > 0 {
		rl.ctxLogger.Info("retrying with parsed delay",
			"model", target.Model, "delay_ms", retryDelay.Milliseconds())
		waitWithCancel(rl.r.Context(), retryDelay)
	} else {
		backoff := calculateBackoff(rl.attempt - 1)
		rl.ctxLogger.Info("retrying with exponential backoff",
			"model", target.Model, "attempt", rl.attempt, "delay_ms", backoff.Milliseconds())
		waitWithCancel(rl.r.Context(), backoff)
	}
	rl.waited = true
	return signal
}

// rememberUpstream4xx snapshots an upstream 4xx-class verdict so a later
// exhaustion relays the real client-class status instead of a generic 503 —
// non-retryable verdicts too (round 2: a declined media 413 used to die as
// a generic 503). 429 is excluded (its quota semantics keep the 503
// quota_exhausted flow). Any other failure clears a previously remembered
// snapshot: the exhaustion relay must reflect the *last* failure, not a
// stale earlier target's 4xx.
func (rl *retryLoop) rememberUpstream4xx(target routing.UpstreamTarget, action upstreamAction, signal retrySignal) {
	status := action.Resp.StatusCode
	if status < 400 || status >= 500 || status == http.StatusTooManyRequests {
		rl.lastUpstream4xx = nil
		return
	}
	// A 4xx-class quota exhaustion (e.g. ZAI 1308/1310 on 403) is not a
	// client error: it must keep the 503 quota_exhausted contract.
	if rl.quotaExhausted {
		rl.lastUpstream4xx = nil
		return
	}
	// Round 2 (4b16e663): NON-retryable verdicts snapshot only after a
	// DECLINED media ladder — the declined multi-target sweep used to die
	// as a generic 503 instead of relaying the upstream 413. Everywhere
	// else the sticky-exhaustion contract keeps its generic 503, and
	// terminal paths write the error directly regardless.
	if signal != retrySignalRetry && !rl.mediaDeclined {
		rl.lastUpstream4xx = nil
		return
	}
	rl.lastUpstream4xx = &upstreamErrorSnapshot{
		provider: target.Provider,
		status:   status,
		body:     append([]byte(nil), action.Body...),
	}
}

// maybeStripAndRetryParamReject implements the strip-and-retry safety net
// for upstream parameter rejections (NENYA-32): when a 400 error body
// names a well-known chat parameter that is present in the payload, the
// gateway strips it, records the strip, and queues one retry. The
// proactive param-compat table already removes table-known parameters
// pre-dispatch, so the net exists for rejections the table did not
// anticipate — hence the gate here is payload presence, not table
// membership. Returns true when the safety net fired (stripped payload
// queued, re-enter the loop immediately) and false when normal error
// handling should proceed (retry disabled, safety net already spent, no
// recognizable parameter in the body, or nothing present to strip).
func (rl *retryLoop) maybeStripAndRetryParamReject(i int, target routing.UpstreamTarget, action upstreamAction) bool {
	if rl.paramRejectRetried || !rl.gw.Config.Governance.AutoRetryOnParamRejectEnabled() {
		return false
	}
	params := extractRejectedParamNames(string(action.Body))
	if len(params) == 0 {
		return false
	}

	// The retry re-dispatches from the current corrective lineage when one
	// exists (recency decides — 4b16e663), so the strip must not compound
	// with prior per-target transforms: work on a clone.
	var payload map[string]interface{}
	if cp := rl.correctivePayload(); cp != nil {
		// The most recent corrective-transform lineage wins — recency
		// decides, never a type ordering.
		clone := make(map[string]interface{}, len(cp))
		for k, v := range cp {
			clone[k] = v
		}
		payload = clone
	} else {
		cp := make(map[string]interface{}, 16)
		if !rl.copyPayload(cp, i) {
			return false
		}
		payload = cp
	}

	// Only strip parameters the payload actually carries; an error body
	// can mention a parameter the client never sent.
	var strippable []string
	for _, p := range params {
		if _, ok := payload[p]; ok {
			strippable = append(strippable, p)
		}
	}
	if len(strippable) == 0 {
		return false
	}
	routing.StripParams(payload, strippable)

	for _, param := range strippable {
		rl.gw.Metrics.RecordParamRejectStrip(rl.opts.AgentName, target.Provider, target.Model, param, "retry")
	}
	rl.gw.Metrics.RecordParamRejectRetry(rl.opts.AgentName, target.Provider, target.Model)
	rl.paramRejectRetried = true

	// Re-enter the loop with the stripped payload in the corrective slot:
	// recency decides (4b16e663) — a later cut or summary supersedes this.
	// The summarized flag stays the shared one-attempt gate. No further
	// param retries can occur (paramRejectRetried latches).
	rl.summarized = true
	rl.setCorrective("param-strip", payload)
	rl.lastFailReason = failReasonSummarized
	rl.ctxLogger.Info("upstream rejected known parameter, stripping and retrying once",
		"provider", target.Provider, "model", target.Model, "params", strings.Join(strippable, ","))
	return true
}

// extractRejectedParamNames scans an upstream error body for names of the
// well-known chat-completion parameters it complains about. Deliberately
// conservative: it only recognizes the top-level OpenAI parameters the
// compat table can drop, so arbitrary body text never yields matches.
func extractRejectedParamNames(body string) []string {
	lower := strings.ToLower(body)
	wellKnown := []string{
		"temperature", "top_p", "top_k", "presence_penalty",
		"frequency_penalty", "candidate_count", "reasoning_effort",
		"tool_choice", "stream_options", "logit_bias", "logprobs",
	}
	var found []string
	for _, p := range wellKnown {
		if strings.Contains(lower, p) {
			found = append(found, p)
		}
	}
	return found
}

// failReason classifies why the loop is about to move past a target, so
// the sticky_provider policy can gate failover (NENYA-18).
type failReason int

const (
	// failReasonNone is the zero value: no failover decision recorded.
	failReasonNone failReason = iota
	// failReasonSummarized: a context-limit summarization retry is
	// queued; both sticky modes allow the sweep to continue for it.
	failReasonSummarized
	// failReasonMedia: a media-budget ladder cut is queued (4b16e663) —
	// the corrective payload may be served by a sibling, so both sticky
	// modes allow the sweep to continue for it (the media sibling of the
	// summarized reason; round 1: inheriting failReason4xx dead-ended a
	// good cut under strict sticky).
	failReasonMedia
	// failReason5xx: an explicit server-side (>=500) upstream status.
	failReason5xx
	// failReason4xx: an upstream 4xx-class error (retryable by config).
	failReason4xx
	// failReasonDispatch: local dispatch/transport failure before any
	// upstream response.
	failReasonDispatch
	// failReasonStream: stream-level failure (empty, stalled, read error).
	failReasonStream
	// failReasonPolicy: a policy refusal/safeguard outcome (NENYA-191). The
	// model declining the content is not a provider fault, so a lenient
	// sticky_provider allows the failover to a sibling target (strict still
	// stops: its contract is summarized-retries only).
	failReasonPolicy
	// failReasonRefusal: a diagnosed credential/plan refusal (f58d9c89) —
	// the account or plan is the verdict, not provider illness. Same
	// sticky treatment as failReasonPolicy: lenient allows the failover to
	// a differently-credentialed sibling; strict stops.
	failReasonRefusal
)

// reserveKeyBudget charges a request's token estimate against the
// authenticated key's daily budget. It is charged once per logical request (the
// caller latches it) and is non-refundable, so a failed dispatch still consumes
// the reservation (NENYA-20). Returns the denial reason when the charge is
// refused.
func reserveKeyBudget(gw *gateway.NenyaGateway, key *config.ApiKey, tokenCount int) (string, bool) {
	if tokenCount <= 0 || key == nil || key.TokenBudgetDaily <= 0 {
		return "", false
	}
	if !gw.KeyUsage.ChargeKeyTokens(key.Name, key.TokenBudgetDaily, tokenCount) {
		return "key_budget", true
	}
	return "", false
}

// reserveKeyOutputBudget charges the request's effective output against the
// key's per-identity daily OUTPUT ceiling (issue 72939dae) beside
// reserveKeyBudget's total-token charge. The reservation reflects the
// ACTUAL output bound (round-1 MINOR-2): the ceiling when the clamp binds
// (a usable client cap above it), the client cap when within it, and the
// target's declared max when no cap is sent — the ceiling cannot bind what
// it does not clamp, so an uncapped request reserves its declared bound
// rather than silently shrinking to the ceiling. Non-refundable, charged
// once per logical request (the caller latches). Denial reuses the closed
// key_budget vocabulary; the Warn log distinguishes the output ceiling for
// operators.
func reserveKeyOutputBudget(gw *gateway.NenyaGateway, key *config.ApiKey, payload map[string]any, targets []routing.UpstreamTarget) (string, bool) {
	if key == nil || key.MaxOutputTokensPerDay <= 0 {
		return "", false
	}
	declared := 0
	if len(targets) > 0 {
		declared = targets[0].MaxOutput
	}
	reservation := util.EffectiveOutputTokens(payload, declared)
	if ceiling := key.MaxOutputTokensPerRequest; ceiling > 0 && util.EffectiveOutputTokens(payload, 0) > ceiling {
		// The clamp binds the wire (a usable client cap above the ceiling):
		// the output bound becomes the ceiling itself. Without a usable
		// client cap the bound stays the target's declared max — the
		// ceiling cannot bind what it does not clamp (round-1 MINOR-2), so
		// the reservation keeps the declared figure instead of silently
		// shrinking to the ceiling.
		reservation = ceiling
	}
	if reservation <= 0 {
		return "", false
	}
	if !gw.KeyUsage.ChargeKeyOutputTokens(key.Name, key.MaxOutputTokensPerDay, reservation) {
		if gw.Logger != nil {
			gw.Logger.Warn("identity output budget exhausted",
				"api_key", key.Name,
				"daily_output_budget", key.MaxOutputTokensPerDay,
				"reservation", reservation)
		}
		return "key_budget", true
	}
	return "", false
}

// clampIdentityOutputCeiling applies the key's per-identity per-request
// output ceiling to the dispatched payload (issue 72939dae): a client cap
// above the ceiling is clamped to it (smaller-cap-wins, NENYA-179) across
// both cap spellings. A payload without a usable cap is left untouched —
// the gateway never invents a cap the client did not send; the ceiling
// still binds through the reservation and the daily output charge. Called
// before the retry loop captures its payload bytes, so every attempt and
// continuation dispatches the clamped cap.
func clampIdentityOutputCeiling(gw *gateway.NenyaGateway, payload map[string]any, key *config.ApiKey) {
	if key == nil || key.MaxOutputTokensPerRequest <= 0 || len(payload) == 0 {
		return
	}
	// EffectiveOutputTokens resolves the usable cap across both spellings
	// (NENYA-179) and returns the declared fallback (0 here) when the
	// payload carries no usable cap.
	clientCap := util.EffectiveOutputTokens(payload, 0)
	if clientCap <= 0 || clientCap <= key.MaxOutputTokensPerRequest {
		return
	}
	for _, param := range []string{"max_tokens", "max_completion_tokens"} {
		if clampCapParam(gw, payload, param, clientCap, key) {
			return
		}
	}
}

// clampCapParam clamps the one payload param that holds the usable client
// cap — the ceiling only applies to the spelling that carried it — and logs
// the clamp for operators. Returns whether it clamped. Duplicate spellings
// need no second clamp here: the harness payload normalization (NENYA-186)
// dedups them to the canonical max_tokens before dispatch (round-1 MINOR-3,
// closed structurally — pinned by the both-spellings subtest observing no
// newer spelling in the dispatched body).
func clampCapParam(gw *gateway.NenyaGateway, payload map[string]any, param string, clientCap int, key *config.ApiKey) bool {
	raw, ok := payload[param]
	if !ok {
		return false
	}
	if util.EffectiveOutputTokens(map[string]any{param: raw}, 0) != clientCap {
		return false // not the spelling that held the usable cap
	}
	payload[param] = key.MaxOutputTokensPerRequest
	if gw.Logger != nil {
		gw.Logger.Info("identity output ceiling applied",
			"api_key", key.Name,
			"param", param,
			"client_cap", clientCap,
			"identity_ceiling", key.MaxOutputTokensPerRequest)
	}
	return true
}

// admitMCPIdentityCeilings applies the per-identity output ceilings on the
// MCP dispatch branch (issue 72939dae, round-1 MAJOR-1): the MCP branch
// returns before newRetryLoop, so the clamp runs here on the SHARED payload
// map (the MCP loop re-marshals it per iteration, so the clamp propagates
// to every turn) and the daily output reservation is charged here with the
// same NENYA-188 denial shape the loop itself uses (always SSE, typed 429,
// closed key_budget vocabulary). The clamp precedes the charge so the
// reservation reads the clamped payload. Returns false when denied (the
// response is already written).
func admitMCPIdentityCeilings(gw *gateway.NenyaGateway, w http.ResponseWriter, req *chatRequest, key *config.ApiKey) bool {
	clampIdentityOutputCeiling(gw, req.Payload, key)
	if reason, denied := reserveKeyOutputBudget(gw, key, req.Payload, req.Targets); denied {
		if gw.Metrics != nil {
			gw.Metrics.IncAuthDenials(apiKeyName(key), reason)
		}
		if gw.Logger != nil {
			gw.Logger.Warn("MCP request rejected: identity output budget exhausted",
				"agent", req.AgentName,
				"reason", reason,
				"api_key", apiKeyName(key))
		}
		writeGatewayStreamError(w, http.StatusTooManyRequests, infra.ErrorTypeRateLimit, "Token budget exhausted ("+reason+")")
		return false
	}
	return true
}

// enforceBudgets charges the per-key daily token budget once per logical
// request, latching the charge so a failover sweep cannot reserve twice. It
// returns denied=true with the reason ("key_budget"); the caller writes the
// typed 429 and ends the request. The per-provider daily budget is checked per
// dispatch by checkPreDispatchGuards (after the other guards, so a skipped
// target does not consume provider budget) — that also covers the MCP buffered
// sweep and the stream continuation (NENYA-188).
func (rl *retryLoop) enforceBudgets() (bool, string) {
	if rl.opts.TokenCount <= 0 {
		return false, ""
	}
	if !rl.keyBudgetCharged {
		rl.keyBudgetCharged = true
		if reason, denied := reserveKeyBudget(rl.gw, rl.opts.APIKey, rl.opts.TokenCount); denied {
			return true, reason
		}
	}
	if !rl.keyOutputCharged {
		rl.keyOutputCharged = true
		if reason, denied := reserveKeyOutputBudget(rl.gw, rl.opts.APIKey, rl.opts.Payload, rl.opts.Targets); denied {
			return true, reason
		}
	}
	return false, ""
}

// writeBudgetDenial answers a budget denial in the client's wire format: an SSE
// error for a streaming request, structured JSON otherwise (NENYA-188).
func (rl *retryLoop) writeBudgetDenial(reason string) {
	message := "Token budget exhausted (" + reason + ")"
	if rl.stream {
		// ErrorTypeRateLimit maps to error_kind=rate_limited, matching the JSON
		// path (and the pre-NENYA-188 streaming kind).
		writeGatewayStreamError(rl.w, http.StatusTooManyRequests, ErrorTypeRateLimit, message)
		return
	}
	writeStructuredError(rl.w, http.StatusTooManyRequests, infra.ErrorKindRateLimited, message)
}

// stickyAllowsFailover applies the agent's sticky_provider policy to a
// fail reason. Lenient allows 5xx, policy refusals (NENYA-191, without
// requiring a bench), Cooling targets, and summarization retries; strict
// allows summarization retries only.
func (rl *retryLoop) stickyAllowsFailover(reason failReason, target routing.UpstreamTarget) bool {
	switch rl.opts.Agent.StickyProvider {
	case "strict":
		// failReasonMedia (4b16e663): a corrective ladder cut may be
		// served by a sibling, same contract as summarized retries.
		return reason == failReasonSummarized || reason == failReasonMedia
	case "lenient":
		switch reason {
		case failReasonSummarized, failReasonMedia, failReason5xx, failReasonPolicy, failReasonRefusal:
			// failReasonPolicy (NENYA-191): the refusing target is NOT
			// benched — Cooling is false by design — and a sibling target
			// may serve the same request, so the sticky gate allows it.
			return true
		case failReasonDispatch, failReasonStream:
			// d130a9c1 (NENYA-433): a charge DURING this sweep is real
			// provider-fault evidence — the build-time Cooling snapshot
			// is stale for a mid-sweep charge, so the charged sweep
			// passes the gate on real health state.
			return target.Cooling || rl.chargedThisSweep
		default:
			return false
		}
	default:
		return true
	}
}

// Run executes the retry loop. It returns true when the request has been fully
// handled (streaming or non-streaming success, or a terminal HTTP error response
// written to the client). It returns false when all targets are exhausted
// without sending a complete response, so the caller should respond with 503.
//
// The sweep is forward-only: a failure advances to the next target. When a
// retryable failure lands on the last target, the same target is re-attempted
// (bounded by maxSameTargetRetries) instead of exhausting with no retry.
func (rl *retryLoop) Run() bool {
	defer rl.trackInFlight()()
	workingPayload := make(map[string]interface{}, 16)
	for i := 0; i < len(rl.opts.Targets); i++ {
		target := rl.opts.Targets[i]
		if err := rl.r.Context().Err(); err != nil {
			rl.ctxLogger.Debug("request context canceled, stopping failover sweep", "err", err)
			break
		}
		if rl.opts.MaxRetries > 0 && rl.attempt > rl.opts.MaxRetries {
			rl.ctxLogger.Warn("max retries reached", "attempt", rl.attempt, "max", rl.opts.MaxRetries)
			break
		}

		// Attempted-set (NENYA-41): skip a target whose provider+account pair
		// already 429'd this round — but only while a different pair remains
		// later in the chain, so a single-credential chain keeps its
		// backoff-retry semantics.
		if rl.shouldSkipRateLimitedPair(i, target) {
			rl.ctxLogger.Info("skipping rate-limited account for remaining round",
				"model", target.Model, "provider", target.Provider, "account", target.AccountName)
			continue
		}

		// Per-key token budget (NENYA-20): charged once per request for the
		// key's daily budget. The per-provider budget is checked per dispatch
		// inside checkPreDispatchGuards. A denial writes a typed 429 and ends
		// the request.
		if denied, reason := rl.enforceBudgets(); denied {
			rl.gw.Metrics.IncAuthDenials(apiKeyName(rl.opts.APIKey), reason)
			rl.ctxLogger.Warn("token budget exhausted, rejecting request",
				"reason", reason, "model", target.Model, "provider", target.Provider,
				"token_count", rl.opts.TokenCount)
			rl.writeBudgetDenial(reason)
			return true
		}

		var payloadToUse map[string]interface{}
		if cp := rl.correctivePayload(); cp != nil {
			// The most recent corrective-transform lineage — recency
			// decides (4b16e663). NOTE (round 1, pre-existing hazard): the
			// lineage is dispatched WITHOUT a clone — per-target transforms
			// (sanitize, cache injection, TrimPayload, the vision gate)
			// persist into this shared map, so a later ladder step cuts a
			// transform-polluted lineage and a failover re-dispatches
			// prior-target state. "Stable cuts" holds strictly on the
			// pristine lineage; the param-strip site clones for exactly
			// this reason.
			payloadToUse = cp
		} else {
			if !rl.copyPayload(workingPayload, i) {
				continue
			}
			payloadToUse = workingPayload
		}

		// Snapshot the corrective generation this dispatch carries: a
		// corrective write AFTER a failed dispatch voids the same-target
		// 413 exclusion (the body changed — 4b16e663 round 2).
		rl.dispatchedGen = rl.correctiveGen
		action := rl.prepareAndSend(i, target, payloadToUse)
		rl.dispatches++
		if err := rl.r.Context().Err(); err != nil {
			if action.Cancel != nil {
				action.Cancel()
			}
			action.ReleaseSlot()
			// prepareAndSend releases any probe it consumed on its own exit
			// paths; this break only stops the sweep.
			rl.ctxLogger.Debug("request context canceled during prepareAndSend, stopping failover sweep", "err", err)
			break
		}
		outcome := rl.handleActionResult(i, target, action)
		if outcome.handled {
			return true
		}
		// Same-target retry: a retryable failure with no later dispatchable
		// target (or one the sticky_provider policy would refuse) has no
		// failover slot, so re-attempt it. Retrying the same target is not
		// failover, so the sticky gate does not apply to it.
		if rl.consumeSameTargetRetry(i, outcome.status, outcome.retryable) {
			rl.retrySameTarget(target)
			i-- // re-attempt this target
			continue
		}
		rl.waited = false
		if reason := rl.lastFailReason; !rl.stickyAllowsFailover(reason, target) {
			rl.ctxLogger.Info("sticky_provider blocks failover, stopping sweep",
				"policy", rl.opts.Agent.StickyProvider,
				"reason", reason, "model", target.Model, "provider", target.Provider)
			break
		}
		rl.lastFailReason = failReasonNone
	}
	return false
}

// retrySameTarget logs and prepares the same-target repeat, applying the
// backoff unless handleActionError already slept for this failure.
func (rl *retryLoop) retrySameTarget(target routing.UpstreamTarget) {
	rl.ctxLogger.Info("retrying same target",
		"model", target.Model, "provider", target.Provider,
		"retry", rl.sameTargetRetries, "max", rl.maxSameTargetRetries())
	// handleActionError already slept for an upstream error action; only local
	// (network/stream) outcomes still need the backoff, escalated by the
	// local-retry index since `attempt` tracks error actions only.
	if !rl.waited {
		waitWithCancel(rl.r.Context(), calculateBackoff(rl.sameTargetRetries-1))
	}
	rl.waited = false
	rl.lastFailReason = failReasonNone
}

// consumeSameTargetRetry reports whether a retryable failure at index i should
// be re-attempted on the same target, consuming one same-target retry slot.
// It only qualifies at the final index of the sweep: while any later target
// remains (dispatchable, or merely still to be attempted and possibly skipped),
// the forward sweep proceeds and any same-target repeat belongs to that later
// attempt. This keeps the retry budget from being spent early — e.g. a 429 that
// benches the current pair while duplicate same-pair entries remain later.
// A 413 is excluded: re-sending the same oversized payload can only fail again,
// so it is failover-only — UNLESS a corrective transform has changed the
// payload since the failure (the media-budget ladder's cut, 4b16e663): the
// exclusion's rationale is voided by the new body, so the corrective retry
// may repeat the target. A summarized/param-strip lineage qualifies too.
// Named "consume" because a true result spends a slot, not a pure predicate.
func (rl *retryLoop) consumeSameTargetRetry(i int, status int, retryable bool) bool {
	if !retryable || i != len(rl.opts.Targets)-1 || rl.sameTargetRetries >= rl.maxSameTargetRetries() {
		return false
	}
	// A 413 is excluded — re-sending the same oversized payload can only
	// fail again, so it is failover-only — UNLESS a corrective transform
	// has changed the payload SINCE the failed dispatch (the media-budget
	// ladder's cut, 4b16e663): the generation comparison keys on what the
	// failed dispatch actually carried, so a lineage that predates the
	// failure (ladder exhausted, param-strip, summary) does NOT exempt an
	// unchanged body (round 2).
	if status == http.StatusRequestEntityTooLarge && rl.correctiveGen == rl.dispatchedGen {
		return false
	}
	rl.sameTargetRetries++
	return true
}

// maxSameTargetRetries returns the same-target retry budget for this request.
// The agent's max_retries wins when positive; otherwise the governance default
// (governance.max_retry_attempts, default 3) applies so a persistently
// retryable failure on a single-target chain cannot loop forever.
func (rl *retryLoop) maxSameTargetRetries() int {
	if rl.opts.MaxRetries > 0 {
		return rl.opts.MaxRetries
	}
	return rl.gw.Config.Governance.EffectiveMaxRetryAttempts()
}

// prepareAndSend wraps the proxy's prepareAndSend method.
func (rl *retryLoop) prepareAndSend(idx int, target routing.UpstreamTarget, payload map[string]interface{}) upstreamAction {
	return rl.p.prepareAndSend(rl.gw, rl.r, dispatchParams{
		Idx:                  idx,
		Targets:              rl.opts.Targets,
		Target:               target,
		Payload:              payload,
		Cooldown:             rl.opts.Cooldown,
		TokenCount:           rl.opts.TokenCount,
		AgentName:            rl.opts.AgentName,
		APIKey:               rl.opts.APIKey,
		Streaming:            rl.stream,
		SourceFormat:         rl.opts.SourceFormat,
		WindowCompacted:      rl.opts.WindowCompacted,
		UnknownFieldsAudited: &rl.telemetry,
		StemRestoreMap:       rl.opts.StemRestoreMap,
		PreChainEstimate:     rl.opts.PreChainEstimate,
	})
}

// handleUpstreamError wraps the proxy's handleUpstreamError method.
func (rl *retryLoop) handleUpstreamError(idx int, target routing.UpstreamTarget, action upstreamAction) (retrySignal, time.Duration) {
	// AUD-13 (NENYA-229): the quota signal arrives per call. The old
	// load-and-clear on a process-wide atomic leaked one request's quota
	// exhaustion into a concurrent loop (and lost it for its own).
	signal, delay, quotaNow := rl.p.handleUpstreamError(rl.gw, idx, rl.opts.Targets, target, rl.opts.Cooldown, rl.opts.AgentName, action)
	if quotaNow {
		rl.quotaExhausted = true
	}
	return signal, delay
}

// Exhausted is called when all upstream targets have been exhausted without success.
// Writes an error response to the client. If quota exhaustion was detected during retries,
// returns error_kind=quota_exhausted; otherwise returns error_kind=provider_error.
func (rl *retryLoop) Exhausted() {
	// Connection-scoped (NENYA-42): a canceled client is gone — no metric,
	// no error-level log, no write attempt.
	if rl.clientGoneBeforeReport() {
		return
	}
	// Every target was skipped because its provider's daily budget is
	// exhausted: report the budget reason rather than a generic exhaustion
	// (NENYA-188).
	if rl.providerBudgetSkipped && !rl.upstreamReached {
		rl.ctxLogger.Warn("all upstream targets skipped: provider token budget exhausted",
			"total", len(rl.opts.Targets), "token_count", rl.opts.TokenCount)
		if rl.opts.AgentName != "" {
			rl.gw.Metrics.RecordExhausted(rl.opts.AgentName)
		}
		rl.gw.Metrics.IncAuthDenials(apiKeyName(rl.opts.APIKey), "provider_budget")
		rl.writeBudgetDenial("provider_budget")
		return
	}
	// Every target was skipped for its peak window (peak_routing "off",
	// NENYA-467) and no upstream was reached: answer with the structured
	// quota exhaustion and the machine-readable back-off. At a window
	// boundary (no window contains "now" any more) the renderer writes
	// nothing and the generic response below takes over.
	if rl.peakSkipped && !rl.upstreamReached && rl.writePeakExhaustion() {
		return
	}
	// An upstream 4xx verdict that consumed its retry budget is more useful
	// to the client relayed verbatim than as a generic 503: the status is
	// the upstream's own client-class verdict — retryable or not (round 2
	// relayed declined media 413s too).
	if snap := rl.lastUpstream4xx; snap != nil {
		if rl.opts.AgentName != "" {
			rl.gw.Metrics.RecordExhausted(rl.opts.AgentName)
		}
		gwErr := ParseProviderError(snap.provider, snap.status, snap.body, nil)
		rl.ctxLogger.Warn("retry budget exhausted, relaying last upstream client error",
			"provider", snap.provider, "status", snap.status)
		rl.writeUpstreamErrorToClient(snap.status, gwErr)
		return
	}
	rl.ctxLogger.Error("all upstream targets exhausted",
		"total", len(rl.opts.Targets), "attempts", rl.attempt, "dispatches", rl.dispatches, "token_count", rl.opts.TokenCount)
	if rl.opts.AgentName != "" {
		rl.gw.Metrics.RecordExhausted(rl.opts.AgentName)
	}
	var errType ErrorType
	var message string
	if rl.quotaExhausted {
		errType = ErrorTypeQuotaExhausted
		message = "Quota exhausted on all upstream targets"
	} else {
		errType = ErrorTypeProvider
		message = "All upstream targets exhausted"
	}
	if rl.lastStreamErr != nil {
		// Last target died from a transport-level stream read error rather than
		// an empty stream. Log the cause for operators; the client message
		// stays generic so raw error text does not leak network topology.
		rl.ctxLogger.Error("last upstream target failed with stream read error",
			"err", rl.lastStreamErr)
	}
	if rl.stream {
		failed, skipped := rl.failoverArrays()
		writeGatewayStreamErrorLedger(rl.w, http.StatusServiceUnavailable, errType, message, failed, skipped)
	} else {
		failed, skipped := rl.failoverArrays()
		writeGatewayErrorLedger(rl.w, http.StatusServiceUnavailable, errType, message, failed, skipped)
	}
}

// clientGoneBeforeReport reports a canceled-client exhaustion as Info and
// returns true when the client is gone (connection-scoped, NENYA-42): the
// exhaustion then gets no metric, no error-level log, and no write attempt.
func (rl *retryLoop) clientGoneBeforeReport() bool {
	if rl.r == nil || rl.r.Context().Err() == nil {
		return false
	}
	model := ""
	if len(rl.opts.Targets) > 0 {
		model = rl.opts.Targets[0].Model
	}
	rl.ctxLogger.Info("client gone before exhaustion reporting", "model", model)
	return true
}

// writePeakExhaustion renders the all-peak-skipped exhaustion response
// (NENYA-467) and reports whether it wrote anything. The caller must have
// verified peakSkipped && !upstreamReached; when no window contains "now"
// any more (window-boundary race) it writes nothing and returns false so
// the caller falls back to the generic response.
func (rl *retryLoop) writePeakExhaustion() bool {
	retryAfter, recoverAt, ok := rl.peakBackoff()
	if !ok {
		return false
	}
	rl.ctxLogger.Warn("all upstream targets skipped: inside a peak routing window",
		"total", len(rl.opts.Targets), "retry_after_seconds", retryAfter)
	if rl.opts.AgentName != "" {
		rl.gw.Metrics.RecordExhausted(rl.opts.AgentName)
	}
	message := "All upstream targets are inside a peak routing window"
	if rl.stream {
		rl.w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeGatewayStreamError(rl.w, http.StatusServiceUnavailable, ErrorTypeQuotaExhausted, message)
		return true
	}
	writeStructuredErrorHint(rl.w, http.StatusServiceUnavailable, infra.ErrorKindQuotaExhausted, message, retryAfter, recoverAt)
	return true
}

// peakBackoff computes the machine-readable horizon for an all-peak-skipped
// sweep: the seconds (ceiling) until the EARLIEST window end across the
// sweep's off-mode providers, and that end instant rounded up to the whole
// second. ok is false when no
// window contains "now" any more (window-boundary race) — the caller falls
// back to the generic exhaustion response.
func (rl *retryLoop) peakBackoff() (int, time.Time, bool) {
	now := time.Now().UTC()
	var best time.Time
	found := false
	seen := map[string]bool{}
	for _, t := range rl.opts.Targets {
		if seen[t.Provider] {
			continue
		}
		seen[t.Provider] = true
		prov := rl.gw.Providers[t.Provider]
		if prov == nil || prov.PeakRouting != config.PeakRoutingOff {
			continue
		}
		end, ok := prov.PeakWindowEnd(now)
		if !ok {
			continue
		}
		if !found || end.Before(best) {
			best = end
			found = true
		}
	}
	if !found {
		return 0, time.Time{}, false
	}
	// NENYA-398 contract: RecoverAt is the horizon as an RFC3339 instant
	// rounded UP to the whole second (the hintCeil precedent) — never a
	// past instant sitting next to a positive Retry-After.
	horizon := best.Truncate(time.Second)
	if horizon.Before(best) {
		horizon = horizon.Add(time.Second)
	}
	secs := int(math.Ceil(time.Until(horizon).Seconds()))
	if secs < 1 {
		secs = 1
	}
	return secs, horizon, true
}

// forwardToUpstream processes chat completion requests with retry logic across all targets.
// Creates a retryLoop, tracks in-flight metrics, and runs the retry loop. If retry loop
// creation fails, returns 500 Internal Server Error.
func (p *Proxy) forwardToUpstream(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, opts forwardOptions) {
	// NENYA-140: the dispatch loop is a traced stage.
	ctx, span := tracing.StartSpan(r.Context(), gw.Logger, "upstream.dispatch")
	defer span.End()
	tracing.RecordStage(ctx, "upstream.dispatch")
	r = r.WithContext(ctx)

	rl, err := newRetryLoop(p, gw, w, r, opts)
	if err != nil {
		writeGatewayError(w, http.StatusInternalServerError, ErrorTypeProvider, "Internal Server Error")
		return
	}

	if rl.Run() {
		return
	}

	rl.Exhausted()
}

// logRequestIfDebug logs request details at Debug level. Header values are
// intentionally NOT logged — CodeQL's go/clear-text-logging query traces all
// http.Header values as potentially sensitive (Authorization, Cookie, API keys).
// Only header_count is logged for debugging context without exposing values.
func logRequestIfDebug(ctx context.Context, logger *slog.Logger, req *http.Request, targetURL string, body []byte) {
	if !logger.Enabled(ctx, slog.LevelDebug) {
		return
	}
	// NENYA-145 + NENYA-476: the URL is redacted before logging — a
	// provider URL may carry userinfo credentials AND credential-shaped
	// query parameters (same class as proxy URLs).
	logger.Debug("forwarding to upstream", "url", netutil.SafeURL(targetURL), "header_count", len(req.Header))
	if len(body) > 0 && len(body) < 1000 {
		logger.Debug("request body", "body", string(body))
	}
}

func handleUpstreamResponse(ctxLogger *slog.Logger, resp *http.Response, cancel context.CancelFunc, release func()) upstreamAction {
	ct := resp.Header.Get("Content-Type")
	if strings.Contains(strings.ToLower(ct), "text/html") {
		ctxLogger.Warn("upstream returned HTML instead of API response, skipping target",
			"content_type", ct, "status", resp.StatusCode)
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		cancel()
		// 88839603 round-1 MAJOR-1: the target WAS dispatched and the
		// exchange failed (the output is unusable) — the ledger must not
		// lose it. The reason files as a FAILED entry via
		// continueFailedReasons; UpstreamAttempted stays false so the
		// sweep's charge semantics are unchanged (attribution only).
		return upstreamAction{Kind: actionContinue, SkipReason: "html_response", Release: release}
	}
	isSSE := strings.Contains(strings.ToLower(ct), "text/event-stream")
	if isSSE {
		return upstreamAction{Kind: actionStream, Resp: resp, Cancel: cancel, Release: release}
	}
	return upstreamAction{Kind: actionResponse, Resp: resp, Cancel: cancel, Release: release}
}

// upstreamRequestContext builds the context for an outbound upstream call.
// Streaming requests use an unbounded cancelable context — the stream idle
// stall reader enforces inactivity limits — while non-streaming calls honor
// the provider's TimeoutSeconds when set, falling back to the governance
// upstream timeout and finally an unbounded context.
func upstreamRequestContext(base context.Context, gw *gateway.NenyaGateway, target routing.UpstreamTarget, streaming bool) (context.Context, context.CancelFunc) {
	if streaming {
		return context.WithCancel(base)
	}
	if pr, ok := gw.Providers[target.Provider]; ok && pr.TimeoutSeconds > 0 {
		return context.WithTimeout(base, time.Duration(pr.TimeoutSeconds)*time.Second)
	}
	timeout := gw.Config.Governance.EffectiveUpstreamTimeout()
	if timeout > 0 {
		return context.WithTimeout(base, timeout)
	}
	return context.WithCancel(base)
}

func resolveCacheSalt(apiKey *config.ApiKey, agentName string, cfg *config.Config) string {
	if apiKey != nil && apiKey.CacheSalt != nil && *apiKey.CacheSalt != "" {
		return *apiKey.CacheSalt
	}
	if agent, ok := cfg.Agents[agentName]; ok && agent.CacheSalt != nil && *agent.CacheSalt != "" {
		return *agent.CacheSalt
	}
	return ""
}

func (p *Proxy) prepareAndSend(gw *gateway.NenyaGateway,
	r *http.Request,
	dp dispatchParams,
) upstreamAction {
	idx, targets, target := dp.Idx, dp.Targets, dp.Target
	payload, cooldownDuration, tokenCount := dp.Payload, dp.Cooldown, dp.TokenCount
	agentName, apiKey, streaming := dp.AgentName, dp.APIKey, dp.Streaming
	sourceFormat, windowCompacted, unknownFieldsAudited := dp.SourceFormat, dp.WindowCompacted, dp.UnknownFieldsAudited
	ctxLogger := gw.Logger.With(
		"operation", "upstream",
		"agent", agentName,
		"provider", target.Provider,
		"model", target.Model,
		"target_idx", fmt.Sprintf("%d/%d", idx+1, len(targets)),
	)

	if action := p.checkPreDispatchGuards(gw, ctxLogger, target, tokenCount, agentName, apiKey); action != nil {
		// A skipped target never became an upstream request, so it is not
		// counted as one (NENYA-188).
		return *action
	}

	gw.Stats.RecordRequest(target.Model, tokenCount)
	gw.Metrics.RecordUpstreamRequest(target.Model, agentName, target.Provider)

	// Per-model concurrency admission control (NENYA-69): hold a slot for
	// the entire upstream round-trip, including SSE stream consumption.
	// Queue-and-wait: the request blocks here (ctx-aware) until a slot
	// frees instead of colliding with the upstream concurrency cap.
	concLimit := gw.EffectiveConcurrencyLimit(target.Provider, target.Model)
	waitStart := time.Now()
	release, acqErr := gw.ConcurrencyLimiter.Acquire(r.Context(), target.Provider+"/"+target.Model, concLimit)
	if acqErr != nil {
		// Client gone while queued: no circuit-breaker pollution, no write.
		// Release the half-open probe slot consumed by the pre-dispatch guard
		// so an abandoned probe cannot wedge the circuit.
		gw.Metrics.RecordConcurrencyRejected(target.Provider, target.Model)
		ctxLogger.Info("client canceled while waiting for concurrency slot",
			"model", target.Model, "provider", target.Provider)
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return upstreamAction{Kind: actionContinue}
	}
	gw.Metrics.RecordConcurrencyWait(target.Provider, target.Model, time.Since(waitStart))
	gw.Metrics.IncConcurrencyInflight(target.Provider, target.Model)
	release = wrapConcurrencyRelease(release, gw, target.Provider, target.Model)
	// A panic between the acquire and the action's return escapes to the
	// handler's recover with the slot and the inflight gauge leaked
	// (NENYA-184). Release on the panic path; Once makes this idempotent
	// with the action's own releaseSlot on every normal path.
	defer func() {
		if r := recover(); r != nil {
			release()
			panic(r)
		}
	}()

	// NENYA-189: the thought-signature view is scoped to the caller's API
	// key; a nil key fails closed (no cached signature state at all).
	sigCache := scopedThoughtSigCache(gw, apiKey)
	transformDeps := routing.TransformDeps{
		Logger:             gw.Logger,
		Providers:          gw.Providers,
		Config:             &gw.Config,
		ThoughtSigCache:    sigCache,
		ExtractContentText: gateway.ExtractContentText,
		Catalog:            gw.ModelCatalog,
		// Budget-critical estimates (context-window trim, input budget)
		// apply the model's learned cl100k drift ratio (NENYA-135) — the
		// ratio learned from PAST traffic, since this request's own actual
		// is unknown until the upstream answers.
		CountTokens: func(text string) int {
			return gw.CalibratedCountTokens(text, target.Model)
		},
		AgentName: agentName,
		// The client axis of the (client, target) pair (NENYA-179).
		SourceFormat: sourceFormat,
		// The live canary token namespace: the stable-history census and
		// the adapter's trailing-marker exclusion must agree with the
		// marker InjectCanary rendered for this request (AUD-47/NENYA-254).
		CanaryPrefix: gw.Config.Governance.Canary.EffectivePrefix(),
		// Auto cache-breakpoint anchoring stands down on a compacted
		// history (NENYA-185).
		WindowCompacted: windowCompacted,
		CacheSalt:       resolveCacheSalt(apiKey, agentName, &gw.Config),
		// Per-conversation cache affinity (NENYA-158): the same coherent
		// session identity the sticky/synthesized-session machinery
		// produced — ensureOpencodeSessionHeader ran before dispatch.
		SessionIdentity: sessionIdentityOrEmpty(r),
		CacheAffinity: func() string {
			if p, ok := gw.Providers[target.Provider]; ok && p != nil {
				return p.CacheAffinity
			}
			return ""
		}(),
		Metrics:   gw.Metrics,
		Telemetry: unknownFieldsAudited,
	}
	transformedBody, _, transformErr := routing.TransformRequestForUpstream(transformDeps, routing.TransformParams{
		ProviderName:    target.Provider,
		Model:           target.Model,
		MaxOutput:       target.MaxOutput,
		MaxContext:      target.MaxContext,
		Format:          target.Format,
		ReasoningEffort: target.ReasoningEffort,
	}, payload)
	if transformErr != nil {
		// NENYA-365: a request-frame policy block is terminal — the frame
		// is what is refused, failover cannot help, and the generic
		// transform fallback (marshal the ORIGINAL payload) must not
		// defeat the policy by dispatching it anyway.
		if errors.Is(transformErr, routing.ErrFramePolicyViolation) {
			return upstreamAction{Kind: actionContinue, SkipReason: "frame_blocked", Release: release}
		}
		ctxLogger.Warn("failed to transform request, using original payload", "err", transformErr)
		transformedBody, _ = json.Marshal(payload)
	}

	// Record the input estimate AFTER transform so the value reflects the
	// payload actually dispatched (post trim/window/bouncer), making
	// direction="client" − direction="input" the whole-pipeline savings.
	// The UNCALIBRATED count feeds the calibration loop (NENYA-135) — the
	// calibrated value would compound the ratio — and it is the same composed
	// measure the budget seed uses (NENYA-157): counting the serialized body
	// instead would price an inlined base64 image as text (~0.74 tokens per
	// character of base64) and drive the learned ratio to its clamp on image
	// traffic. It is taken from the pre-format-conversion payload, so a
	// conversion that drops declarations folds its overhead into the learned
	// ratio (the safe direction: the ratio then corrects the next estimate).
	inputEstimate := gw.CountRequestTokens(payload)
	gw.Calibration.RecordEstimate(target.Model, inputEstimate)
	gw.Metrics.RecordTokens("input", target.Model, agentName, target.Provider, inputEstimate)
	observeCloakTokenInflation(gw, dp, agentName, target, inputEstimate)

	req, verifiedBody, err := p.buildUpstreamRequest(gw, r.Context(), r.Method, target.URL, transformedBody, target.Provider, target.Model, agentName, target.Credential, r.Header)
	if err != nil {
		// NENYA-363: a dispatch-verification block is terminal — the
		// content is what is blocked, so failover cannot help. The skip
		// reason maps to a structured 403 in the loop (handleResumeAction)
		// and no upstream call happened for this target.
		if errors.Is(err, errDispatchBlocked) {
			return upstreamAction{Kind: actionContinue, SkipReason: "dispatch_blocked", Release: release}
		}
		ctxLogger.Error("failed to create upstream request", "err", err)
		// No dispatch happened: release the probe slot consumed by the guard
		// so an abandoned half-open probe cannot wedge the circuit.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		// 88839603 round-1 MAJOR-1: the build failure is a guard-class skip —
		// the target never touched the wire, and the ledger must say so.
		return upstreamAction{Kind: actionContinue, SkipReason: "build_error", Release: release}
	}

	logRequestIfDebug(r.Context(), ctxLogger, req, target.URL, verifiedBody)

	// Streaming keeps an unbounded context (bounded by the stream idle stall
	// reader); non-streaming calls are bounded by the provider timeout.
	clientCtx := r.Context()
	if gw.Config.Governance.EffectiveStreamDisconnectGrace() > 0 {
		// NENYA-484: with a disconnect grace the upstream outlives the
		// client — decouple the dispatch context from client cancellation
		// (values — trace, canary — are preserved). Streaming dispatches
		// run unbounded by design; the stream is bounded by the grace
		// drain and its own end, and the drain reaps it when it ends.
		clientCtx = context.WithoutCancel(clientCtx)
	}
	upstreamCtx, upstreamCancel := upstreamRequestContext(clientCtx, gw, target, streaming)
	req = req.WithContext(upstreamCtx)

	startTime := time.Now()
	resp, err := gw.ClientForTarget(target).Do(req)
	if err != nil {
		upstreamCancel()
		p.recordNetworkError(ctxLogger, gw, target, err, r, cooldownDuration, startTime)
		// Network failures are transient: retryable for a same-target repeat
		// when no later target remains (bounded by the attempt cap).
		return upstreamAction{Kind: actionContinue, Release: release, Retryable: true, UpstreamAttempted: true}
	}

	duration := time.Since(startTime)
	gw.Metrics.RecordUpstreamLatency(target.Model, agentName, target.Provider, duration)
	if gw.LatencyTracker != nil {
		gw.LatencyTracker.Record(target.Model, target.Provider, duration)
	}

	ctxLogger.Info("upstream response", "status", resp.StatusCode)

	if resp.StatusCode >= 400 {
		gw.Stats.RecordError(target.Model)
		if gw.CostTracker != nil {
			gw.CostTracker.RecordError(target.Model)
		}
		gw.Metrics.RecordUpstreamError(target.Model, agentName, target.Provider, resp.StatusCode)
		return upstreamAction{Kind: actionError, Resp: resp, Cancel: upstreamCancel, Release: release, UpstreamAttempted: true}
	}

	action := handleUpstreamResponse(ctxLogger, resp, upstreamCancel, release)
	action.UpstreamAttempted = true
	// The dispatch instant starts the TTFT clock (NENYA-178); the streaming
	// path records the elapsed time at the first effective output frame.
	action.DispatchAt = startTime
	return action
}

// wrapConcurrencyRelease ties the in-flight gauge to the slot release so the
// occupancy metric mirrors exactly when slots are held.
func wrapConcurrencyRelease(release func(), gw *gateway.NenyaGateway, provider, model string) func() {
	return sync.OnceFunc(func() {
		release()
		gw.Metrics.DecConcurrencyInflight(provider, model)
	})
}

// recordNetworkError records an upstream network error, distinguishing between
// true client disconnects (parent context canceled or deadline exceeded — no CB
// pollution) and real provider failures (connection refused, provider timeout on
// child context). When the parent context is healthy but the error is
// context-related, the provider timed out and RecordFailure is called.
func (p *Proxy) recordNetworkError(ctxLogger *slog.Logger, gw *gateway.NenyaGateway, target routing.UpstreamTarget, err error, r *http.Request, cooldownDuration time.Duration, dispatchedAt time.Time) {
	if util.IsContextCanceled(err) {
		// Provider timeout (DeadlineExceeded on child context) IS a provider failure.
		// Client disconnect (parent context terminated) is NOT.
		if r.Context().Err() == nil {
			// Parent is healthy → child timed out → provider failure
			ctxLogger.Warn("target network error (provider timeout)", "err", err)
			gw.AgentState.RecordFailureFreshAt(target, dispatchedAt, cooldownDuration)
			return
		}
		// Parent is also terminated → client disconnect, skip CB pollution
		ctxLogger.Debug("request canceled (client disconnect), releasing half-open CB slot", "err", err)
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return
	}
	ctxLogger.Warn("target network error", "err", err)
	gw.AgentState.RecordFailureFreshAt(target, dispatchedAt, cooldownDuration)
}

// accountStandDownKey returns the target's account cooldown key
// (NENYA-490): the precomputed AccountCoolKey when the builder populated
// it, derived lazily otherwise (literal-built fixtures and any pre-490
// construction path). The lazy path re-derives the hash; the built path is
// allocation-free on the dispatch hot path (NENYA-177, review r1).
func accountStandDownKey(target routing.UpstreamTarget) string {
	if target.AccountCoolKey != "" {
		return target.AccountCoolKey
	}
	return routing.AccountCoolKeyFor(target)
}

// planStandDownKey is accountStandDownKey for the plan-group axis; the
// lazy path needs the provider table to resolve the operator-declared
// group mapping.
func planStandDownKey(gw *gateway.NenyaGateway, target routing.UpstreamTarget) string {
	if target.PlanCoolKey != "" {
		return target.PlanCoolKey
	}
	return routing.PlanCoolKeyFor(target, gw.Providers)
}

// breakerGate applies the shared circuit-breaker gate to a target, returning
// the skip action when the breaker is open. A caller-funded target consults no
// shared breaker: the shared account's health is not evidence about the
// caller's credential, and calling Allow would consume a half-open probe slot
// the BYOK path never releases (NENYA-195).
func breakerGate(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget) *upstreamAction {
	if target.CoolKey == "" || target.BYOK {
		return nil
	}
	// NENYA-490: sibling stand-down BEFORE the consuming Allow below — the
	// non-consuming State checks must not race a half-open probe slot into
	// being spent on a target that cannot dispatch anyway. An open account
	// key (or declared plan-group key) means a shared-quota sibling was
	// charged; this target would 429 identically.
	if key := accountStandDownKey(target); key != "" && gw.AgentState.CB.State(key) == resilience.StateOpen {
		ctxLogger.Warn("target skipped: account cooldown open (shared-quota sibling)",
			"provider", target.Provider, "account", target.AccountName)
		return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "account_cooldown"})
	}
	if key := planStandDownKey(gw, target); key != "" && gw.AgentState.CB.State(key) == resilience.StateOpen {
		ctxLogger.Warn("target skipped: plan cooldown open (shared-quota sibling)",
			"provider", target.Provider, "account", target.AccountName)
		return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "plan_cooldown"})
	}
	if gw.AgentState.CB.Allow(target.CoolKey) {
		return nil
	}
	ctxLogger.Warn("target skipped: circuit breaker open")
	return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "breaker_open"})
}

// checkProviderBudget skips a target whose provider daily token budget is
// exhausted for the caller's priority tier (NENYA-188): the sweep then reaches a
// later target with headroom, and the request only fails when no target is left.
// It runs per dispatch, after the other guards, so a target skipped for another
// reason does not consume provider budget.
func checkProviderBudget(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget, tokenCount int, apiKey *config.ApiKey) *upstreamAction {
	prov := gw.Providers[target.Provider]
	if prov == nil || prov.TokenBudgetDaily <= 0 {
		return nil
	}
	tier := "always"
	if apiKey != nil && apiKey.BudgetTier != "" {
		tier = apiKey.BudgetTier
	}
	if gw.KeyUsage.AllowProviderTokens(target.Provider, tier, prov.TokenBudgetDaily, tokenCount) {
		return nil
	}
	ctxLogger.Warn("target skipped: provider token budget exhausted",
		"tier", tier, "provider_budget_daily", prov.TokenBudgetDaily, "token_count", tokenCount)
	return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "provider_budget"})
}

func (p *Proxy) checkPreDispatchGuards(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget, tokenCount int, agentName string, apiKey *config.ApiKey) *upstreamAction {
	if allowed, rej := gw.RateLimiter.CheckDetailed(target.Provider, target.URL, tokenCount); !allowed {
		gw.Metrics.RecordRateLimitRejected(infra.ExtractHost(target.URL))
		ctxLogger.Warn("target skipped: rate limit exceeded",
			"dimension", rej.Dimension,
			"limit", rej.Limit,
			"bucket_left", rej.BucketLeft,
			"token_count", rej.TokenCount)
		return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "rate_limit"})
	}

	// Peak routing (NENYA-467): an "off" provider is dark inside its peak
	// window. Before the cost guard so a refused target never pays for a
	// catalog lookup, and before breakerGate so it never consumes a
	// half-open probe slot (CB.Allow is not a pure predicate).
	if skip := peakDispatchSkip(gw, ctxLogger, target, time.Now()); skip != nil {
		return skip
	}

	// NENYA-208: a BYOK dispatch costs the gateway nothing — the caller's own
	// credential pays — so the gateway's max-cost estimate must not skip it.
	// (The rate limiter above stays: it is gateway capacity, not money.)
	if gw.Config.Governance.MaxCostPerRequest > 0 && !target.BYOK {
		dm, ok := gw.ModelCatalog.Lookup(target.Model)
		if ok && dm.Pricing != nil && dm.Pricing.HasStandardRate() {
			// Conservative: estimate at the peak rate (worst case). Peak-less
			// entries fall back to the standard pair inside CalculateCost.
			estCost := dm.Pricing.CalculateCost(discovery.PricingUsage{Input: int64(tokenCount), Output: int64(target.MaxOutput), Peak: true})
			if estCost > gw.Config.Governance.MaxCostPerRequest {
				gw.Metrics.RecordCostLimitRejected(target.Model)
				ctxLogger.Warn("target skipped: estimated cost exceeds max_cost_per_request",
					"estimated_cost_usd", estCost, "max_cost_usd", gw.Config.Governance.MaxCostPerRequest)
				return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "max_cost"})
			}
		}
	}

	// NENYA-208: the agent budget reads SHARED-account spend evidence
	// (BillingTracker.GetTotalSpend for the gateway account), which a BYOK
	// dispatch does not draw on — standing it down prevents a shared account's
	// spend from spuriously skipping a caller-funded target.
	agent, ok := gw.Config.Agents[agentName]
	if ok && agent.BudgetLimitUSD > 0 && gw.BillingTracker != nil && !target.BYOK {
		account := gw.BillingTracker.GetTotalSpend(target.Provider, target.AccountName)
		if account >= agent.BudgetLimitUSD {
			gw.Metrics.RecordBudgetLimitRejected(target.Model)
			ctxLogger.Warn("target skipped: agent budget exhausted",
				"agent", agentName, "spent_usd", account, "budget_usd", agent.BudgetLimitUSD)
			return ptrAction(upstreamAction{Kind: actionContinue, SkipReason: "agent_budget"})
		}
	}

	if skip := breakerGate(gw, ctxLogger, target); skip != nil {
		return skip
	}

	// Provider daily budget with the caller's priority tier (NENYA-188), last so
	// that a target skipped for any other reason never consumes provider budget.
	return providerBudgetGate(gw, ctxLogger, target, tokenCount, apiKey)
}

// providerBudgetGate applies the provider daily-budget gate, returning the skip
// action when it denies the dispatch. A caller-funded dispatch does not draw on
// the gateway's provider budget (NENYA-195), so the gate is skipped entirely.
// When it does deny, any half-open probe the breaker gate above consumed is
// returned rather than wedged (ReleaseHalfOpen is a no-op outside HalfOpen).
func providerBudgetGate(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget, tokenCount int, apiKey *config.ApiKey) *upstreamAction {
	if target.BYOK {
		return nil
	}
	action := checkProviderBudget(gw, ctxLogger, target, tokenCount, apiKey)
	if action == nil {
		return nil
	}
	if target.CoolKey != "" {
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	}
	return action
}

func ptrAction(a upstreamAction) *upstreamAction {
	return &a
}

func logRetryableError(ctxLogger *slog.Logger, errorBody []byte, gw *gateway.NenyaGateway) {
	if len(errorBody) > 0 {
		logBody := pipeline.RedactSecrets(string(errorBody), (gw.Config.Bouncer.Enabled != nil && *gw.Config.Bouncer.Enabled), gw.SecretPatterns, gw.Config.Bouncer.RedactionLabel)
		if len(logBody) > 512 {
			logBody = logBody[:512] + "...[truncated]"
		}
		ctxLogger.Warn("upstream retryable error", "body", logBody)
	} else {
		ctxLogger.Warn("retryable error, trying next target")
	}
}

func handleAdapterRetryableError(ctxLogger *slog.Logger, target routing.UpstreamTarget, action upstreamAction, gw *gateway.NenyaGateway) (bool, bool) {
	a := adapter.ForProvider(target.Provider)
	errClass := a.NormalizeError(action.Resp.StatusCode, action.Body)
	if (errClass == adapter.ErrorRetryable || errClass == adapter.ErrorQuotaExhausted) && action.Resp.StatusCode >= 400 && action.Resp.StatusCode < 500 {
		ctxLogger.Warn("adapter classified client error as retryable, trying next target", "error_class", errClass)
		gw.AgentState.RecordFailureWithStatusFreshAt(target, action.DispatchAt, action.Resp.StatusCode, string(action.Body))
		return true, errClass == adapter.ErrorQuotaExhausted
	}
	return false, false
}

// handleUpstreamError classifies an upstream error action and returns the
// loop signal, any upstream-declared retry delay, and whether THIS error was
// quota exhaustion. retrySignalRetry marks a transient/retryable failure
// (same-target eligible when no later target remains); retrySignalContinue
// marks a permanent client error with a later target to fail over to;
// retrySignalDone means the caller must surface the error to the client.
//
// The quota flag is returned per call, never stored on the Proxy (AUD-13 /
// NENYA-229): a process-wide flag let one request's quota exhaustion be
// consumed by (or attributed to) a concurrent request's retry loop,
// corrupting the client-facing error_kind for both.
//
// Cancellation contract (AUD-49 / NENYA-235): the CALLER owns action.Cancel
// — the chat loop cancels before entry (handleActionError, once the error
// body is consumed), the MCP buffered loop right after return. This function
// must not assume the action is still live; historically a redundant
// `defer action.Cancel()` sat on the terminal paths here and panicked any
// caller (or test) that passed a cancel-less action.
func (p *Proxy) handleUpstreamError(gw *gateway.NenyaGateway,
	idx int,
	targets []routing.UpstreamTarget,
	target routing.UpstreamTarget,
	cooldownDuration time.Duration,
	agentName string,
	action upstreamAction,
) (retrySignal, time.Duration, bool) {
	errorBody := action.Body

	ctxLogger := gw.Logger.With(
		"operation", "upstream_error",
		"agent", agentName,
		"provider", target.Provider,
		"model", target.Model,
		"target_idx", fmt.Sprintf("%d/%d", idx+1, len(targets)),
		"status", action.Resp.StatusCode,
	)

	errClass := adapter.ForProvider(target.Provider).NormalizeError(action.Resp.StatusCode, action.Body)
	// Concurrency-limit rejection (NENYA-69): e.g. ZAI 1302. Hitting a
	// per-model in-flight cap is saturation, not provider illness — do not
	// activate a cooldown or count a circuit-breaker failure. A short fixed
	// wait lets a just-freed slot settle before the sweep proceeds.
	if errClass == adapter.ErrorConcurrencyLimited {
		gw.Metrics.RecordConcurrencyLimited(target.Provider, target.Model)
		ctxLogger.Warn("upstream concurrency limit hit, retrying without cooldown",
			"model", target.Model, "provider", target.Provider)
		// Saturation is not a circuit outcome: release the half-open probe
		// slot consumed by the pre-dispatch guard so repeated retries cannot
		// exhaust the probe budget and wedge the circuit.
		gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
		return retrySignalRetry, concurrencyRetryDelay(), false
	}

	if p.isRetryableStatus(gw, target.Provider, action.Resp.StatusCode) {
		logRetryableError(ctxLogger, errorBody, gw)
		delay, isQuota := handleRetryableError429(ctxLogger, errorBody, action, cooldownDuration, target, agentName, gw)
		return retrySignalRetry, delay, isQuota
	}

	// Retryable 4xx: built-in body patterns, provider-configured phrases, and
	// — when governance.retry_opaque_4xx is enabled — opaque JSON bodies a
	// gateway relayed without an error envelope. Classified retryable
	// regardless of how many targets remain: Run advances when a later
	// target exists and re-attempts this one when it is the last.
	if p.recordRetryable4xx(gw, ctxLogger, target, action, errorBody) {
		return retrySignalRetry, 0, false
	}

	if retryable, isQuota := handleAdapterRetryableError(ctxLogger, target, action, gw); retryable {
		return retrySignalRetry, 0, isQuota
	}

	// No action.Cancel() here (AUD-49 / NENYA-235): both callers own the
	// cancel — see the contract in the doc comment above.
	// A model-not-found from the upstream is a target fault, not a malformed
	// client request (NENYA-168): the model may simply be absent from this
	// provider while a later target serves it. Cool the target down (and lock
	// the model on it) and fail over; with no later target the error stays the
	// client-facing one it always was — which also means a single-target agent
	// never benches its only provider for a model it does not have.
	//
	// sticky_provider: the continue signal maps to the 4xx fail reason, which
	// BOTH "lenient" and "strict" treat as sweep-stopping — so on a sticky
	// agent the 404 surfaces to the client instead of failing over, even though
	// the model is genuinely unavailable on this target. Loosening that is a
	// sticky-semantics change, not part of NENYA-168.
	if idx+1 < len(targets) && isModelNotFoundError(action.Resp.StatusCode, errorBody) {
		gw.AgentState.RecordFailureWithStatusFreshAt(target, action.DispatchAt, action.Resp.StatusCode, string(errorBody))
		logWarnRetryable(ctxLogger, errorBody, gw, "model not found on this target, trying next target")
		return retrySignalContinue, 0, false
	}
	// A permanent client-class error records no circuit outcome; release the
	// half-open probe slot consumed by the pre-dispatch guard so repeated
	// client errors cannot exhaust the probe budget.
	gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
	if idx+1 < len(targets) {
		logWarnRetryable(ctxLogger, errorBody, gw, "non-retryable upstream error, trying next target")
		return retrySignalContinue, 0, false
	}

	logErrorRetryable(ctxLogger, errorBody, gw, "non-retryable upstream error, no more targets")
	return retrySignalDone, 0, false
}

// recordRetryable4xx classifies a 4xx body and, when retryable, logs the
// reason and records the appropriate circuit-breaker signal. Returns true when
// the caller should treat the error as retryable.
func (p *Proxy) recordRetryable4xx(gw *gateway.NenyaGateway, ctxLogger *slog.Logger, target routing.UpstreamTarget, action upstreamAction, errorBody []byte) bool {
	reason := retryable4xxReasonFor(gw, action.Resp.StatusCode, errorBody, target.Provider)
	if reason == retryable4xxNone {
		return false
	}
	logBody := redactForLog(string(errorBody), gw)
	if reason == retryable4xxPhrase {
		ctxLogger.Warn("provider-configured retryable phrase matched", "reason", string(reason), "body", logBody)
	} else {
		ctxLogger.Warn("retryable client error from upstream", "reason", string(reason), "body", logBody)
	}
	// An opaque body is a heuristic: count the request without contributing
	// to the failure threshold, so a client provoking an ambiguous body
	// cannot bench a healthy provider. Pattern and phrase matches are
	// deliberate signals and record normally. This is the one terminal
	// write that bypasses the AgentState wrapper's NENYA-195 stand-down
	// (a direct CB call), so the BYOK gate is applied here explicitly
	// (5db600d1 / AUD-14): a caller-funded opaque 4xx writes no shared
	// bookkeeping.
	if reason == retryable4xxOpaque {
		if !target.BYOK {
			gw.AgentState.CB.RecordOpaqueFailure(target.CoolKey)
		}
	} else {
		gw.AgentState.RecordFailureWithStatusFreshAt(target, action.DispatchAt, action.Resp.StatusCode, string(errorBody))
	}
	return true
}

func logWarnRetryable(ctxLogger *slog.Logger, errorBody []byte, gw *gateway.NenyaGateway, msg string) {
	if len(errorBody) == 0 {
		ctxLogger.Warn(msg + " (empty body)")
		return
	}
	ctxLogger.Warn(msg, "body", redactForLog(string(errorBody), gw))
}

func logErrorRetryable(ctxLogger *slog.Logger, errorBody []byte, gw *gateway.NenyaGateway, msg string) {
	if len(errorBody) == 0 {
		ctxLogger.Error(msg + " (empty body)")
		return
	}
	ctxLogger.Error(msg, "body", redactForLog(string(errorBody), gw))
}

// redactForLog applies secret redaction and truncation to error body text before
// writing to logs, preventing upstream error responses from leaking secrets.
func redactForLog(body string, gw *gateway.NenyaGateway) string {
	s := pipeline.RedactSecrets(body, (gw.Config.Bouncer.Enabled != nil && *gw.Config.Bouncer.Enabled), gw.SecretPatterns, gw.Config.Bouncer.RedactionLabel)
	if len(s) > 512 {
		s = s[:512] + "...[truncated]"
	}
	return s
}

// writeUpstreamErrorToClient relays a parsed upstream error to the client in
// the wire format the request arrived in (SSE error frame for streams, JSON
// envelope otherwise).
func (rl *retryLoop) writeUpstreamErrorToClient(statusCode int, gwErr *GatewayError) {
	if rl.stream {
		writeGatewayStreamError(rl.w, statusCode, gwErr.Type, gwErr.Message)
		return
	}
	writeGatewayError(rl.w, statusCode, gwErr.Type, gwErr.Message)
}

func (p *Proxy) isRetryableStatus(gw *gateway.NenyaGateway, providerName string, statusCode int) bool {
	if pr, ok := gw.Providers[providerName]; ok && len(pr.RetryableStatusCodes) > 0 {
		return routing.SliceContains(pr.RetryableStatusCodes, statusCode)
	}
	if len(gw.Config.Governance.RetryableStatusCodes) > 0 {
		return routing.SliceContains(gw.Config.Governance.RetryableStatusCodes, statusCode)
	}
	return routing.SliceContains(defaultRetryableStatusCodes, statusCode)
}

var defaultRetryableStatusCodes = []int{
	http.StatusTooManyRequests,
	http.StatusInternalServerError,
	http.StatusBadGateway,
	http.StatusServiceUnavailable,
	http.StatusGatewayTimeout,
	529, // Provider Overloaded (non-standard, used by xAI and some LLM gateways)
	// Cloudflare's origin-failure family (NENYA-168): 520 unknown origin
	// error, 521 origin down, 522 connect timeout, 523 unreachable origin, 524
	// origin timeout, 525/526 TLS handshake failure. All of them mean the
	// request never reached a healthy origin, so a retry or another target can
	// succeed, and a provider behind Cloudflare returns them for a live,
	// degraded edge. 525/526 are usually persistent origin TLS
	// misconfigurations, so the value here is mostly failover; a same-target
	// retry deterministically re-fails and spends one attempt of the budget.
	520, 521, 522, 523, 524, 525, 526,
}

var commonRetryablePatterns = []string{
	"unavailable_model",
	"tokens_limit_reached",
	"context_length_exceeded",
	"context length",
	"model_overloaded",
	"overloaded",
	"thought_signature",
	"name cannot be empty",
	"messages parameter is illegal",
	"unknown_model",
	"max_tokens",
	"rate_limit_exceeded",
	"extra_forbidden",
	"enable-auto-tool-choice",
	"tool_call_parser",
	"valid string",
	"resource_exhausted",
	"quota exceeded",
	"quota_exceeded",
}

var deepseekRetryablePatterns = []string{
	"reasoning_content",
	"thinking mode",
}

var anthropicRetryablePatterns = []string{
	"overloaded_error",
	"prompt is too long",
	"prompt: length",
}

var geminiRetryablePatterns = []string{
	"the response was blocked",
	"content has no parts",
}

var openrouterRetryablePatterns = []string{
	"insufficient_quota",
	"insufficient balance",
	"no available provider",
	"no available model",
	"capacity exceeded",
	"capacity_limit",
	"provider overloaded",
	"free tier rate limit",
}

// upstreamBlamePatterns are provider-agnostic error-body phrases indicating
// that a 4xx response actually carries a relayed upstream/transient failure
// (aggregators and gateways often wear their upstream's error as a client
// error). Matched case-insensitively in addition to the per-provider sets.
// Known trade-off: providers that echo prompt snippets in error bodies can
// false-positive on the generic phrases; bounded by the multi-target sweep
// and MaxRetries.
var upstreamBlamePatterns = []string{
	"upstream request failed",
	"upstream error",
	"upstream unavailable",
	"upstream is unavailable",
	"reach upstream",
}

var xaiRetryablePatterns = []string{
	"at capacity",
	"temporarily unavailable",
	"service overloaded",
}

type providerMatcher struct {
	name     string
	patterns []string
}

var providerMatchers = []providerMatcher{
	{name: "anthropic", patterns: anthropicRetryablePatterns},
	{name: "gemini", patterns: geminiRetryablePatterns},
	{name: "vertex", patterns: geminiRetryablePatterns},
	{name: "deepseek", patterns: deepseekRetryablePatterns},
	{name: "openrouter", patterns: openrouterRetryablePatterns},
	// name matching is the existing substring heuristic shared by all
	// matchers; "xai" may over-match operator-chosen names (worst case: one
	// wasted retry of a permanent 400).
	{name: "xai", patterns: xaiRetryablePatterns},
}

func parseRetryDelayFromRPCDetails(details []rpcDetail) time.Duration {
	for _, d := range details {
		if d.RetryDelay != "" {
			if dur, err := time.ParseDuration(d.RetryDelay); err == nil {
				return capRetryDelay(dur)
			}
		}
	}
	return 0
}

func parseRetryDelayFromMessage(msg string) time.Duration {
	lower := strings.ToLower(msg)

	patterns := []struct {
		before string
		after  string
	}{
		{"retry in ", "s"},
		{"wait ", "s"},
		{"retry after ", "s"},
	}
	for _, p := range patterns {
		idx := strings.Index(lower, p.before)
		if idx == -1 {
			continue
		}
		candidate := lower[idx+len(p.before):]
		end := len(candidate)
		for i, c := range candidate {
			if c < '0' || c > '9' {
				end = i
				break
			}
		}
		if end == 0 {
			continue
		}
		n, err := strconv.ParseFloat(candidate[:end], 64)
		if err != nil || n <= 0 {
			continue
		}
		return capRetryDelay(time.Duration(n * float64(time.Second)))
	}

	return 0
}

func parseRetryDelayFromErrorObject(body []byte) time.Duration {
	var envelope struct {
		Error struct {
			Details []rpcDetail `json:"details"`
			Message string      `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return 0
	}
	if d := parseRetryDelayFromRPCDetails(envelope.Error.Details); d > 0 {
		return d
	}
	if envelope.Error.Message == "" {
		return 0
	}
	return parseRetryDelayFromMessage(envelope.Error.Message)
}

func parseRetryDelayFromErrorArray(body []byte) time.Duration {
	var arr []struct {
		Error struct {
			Details []rpcDetail `json:"details"`
			Message string      `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &arr); err != nil || len(arr) == 0 {
		return 0
	}
	if d := parseRetryDelayFromRPCDetails(arr[0].Error.Details); d > 0 {
		return d
	}
	if arr[0].Error.Message == "" {
		return 0
	}
	return parseRetryDelayFromMessage(arr[0].Error.Message)
}

func parseRetryAfterHeader(header http.Header) time.Duration {
	v := header.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := time.ParseDuration(v + "s"); err == nil && secs > 0 {
		return capRetryDelay(secs)
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return capRetryDelay(d)
		}
	}
	return 0
}

func parseRetryDelay(header http.Header, body []byte) time.Duration {
	if d := parseRetryAfterHeader(header); d > 0 {
		return d
	}
	if len(body) == 0 {
		return 0
	}
	if d := parseRetryDelayFromErrorObject(body); d > 0 {
		return d
	}
	return parseRetryDelayFromErrorArray(body)
}
