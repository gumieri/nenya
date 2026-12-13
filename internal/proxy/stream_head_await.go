package proxy

// Gateway Hardening II (work item e0b02d44; LiteLLM #46493/#51358/#50310):
// the chat routes commit the 200 only after the stream head is decidable
// (bootstrap head probe, NENYA-45). The other streaming dispatch paths —
// /v1/responses and /proxy/* passthrough SSE — committed the 200 the moment
// upstream headers arrived, so a pre-content failure (an error payload at
// the stream head) reached the client as a poisoned 200 or a raw cut. These
// routes now await the first effective frame before the first client write:
// an error head re-enters the route's retry budget and charges only the
// guilty attempt; an undetermined head (handshake-only streams, keepalives,
// budget exhaustion) commits whatever was buffered — the clean empty-stream
// signal stays with NENYA-160, not the head await.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/resilience"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/util"
)

// headAwaitBudgetBytes bounds how many head bytes the await buffers before
// committing (an undecided head must not buffer unboundedly — the byte
// budget is the same bound the chat bootstrap uses).
const headAwaitBudgetBytes = 64 << 10

// headAwaitVerdict is the outcome of the pre-commit head await.
type headAwaitVerdict int

const (
	// headAwaitCommit: the first effective frame arrived (or a bound was
	// reached) — commit the response, replaying the buffered bytes ahead of
	// the live stream.
	headAwaitCommit headAwaitVerdict = iota
	// headAwaitFailover: an error payload arrived before any effective
	// output, a transport fault aborted the read, or the maxHold ceiling
	// elapsed with the head still undecided — the attempt is abandoned and
	// re-enters the retry budget.
	headAwaitFailover
	// headAwaitRefused: a policy refusal/safeguard terminal arrived before
	// any effective output — re-enter the retry budget WITHOUT a
	// provider-fault charge (NENYA-191: the model declining content is not
	// a provider fault).
	headAwaitRefused
)

// headAwaitCBKey builds the circuit-breaker key for one of these routes.
// The leading colon makes the namespace collision-proof against chat keys
// ("<agent>:<provider>:<model>"): agent names can never be empty or contain
// ':', so a chat CoolKey can never start with ':'. The key is
// PROVIDER-scoped by design (round 3): embedding the client-controlled
// model string would let hostile clients churn the global CB registry and
// evict other routes' protective state, and the head-await breaker judges
// provider health, not per-model health.
func headAwaitCBKey(route, providerName string) string {
	return ":" + route + ":" + providerName
}

// headStallTimeout is the cooldown duration charged to the guilty provider
// on a head failover. These routes have no agent context, so the routing
// default applies (the chat path scales it per-agent via getAgentCooldown).
var headStallTimeout = routing.DefaultAgentCooldownSec * time.Second

// headAwait is one attempt's head-phase resources.
//
// When stall detection is enabled (stream_idle_timeout_seconds > 0), every
// head read runs through a stall reader exactly like the chat bootstrap
// (NENYA-45 reads through stallR) — a bare body.Read would park the
// goroutine, the upstream connection and the client request indefinitely on
// a headers-then-silent upstream, defeating NENYA-155/156. The stall reader
// runs on the PARENT request context (round 3): a committed stream must
// outlive any head ceiling, bounded only by the idle stall timeout. With
// stall detection disabled (timeout 0, an operator's explicit choice) the
// await reads the raw body like the sibling pipe paths (pipeSSERaw).
type headAwait struct {
	stall *stallReader // nil when stall detection is disabled
	raw   io.ReadCloser
}

// beginHeadAwait builds the attempt's head-phase reader.
func beginHeadAwait(ctx context.Context, gw *gateway.NenyaGateway, body io.ReadCloser, providerName string) *headAwait {
	ha := &headAwait{raw: body}
	if timeout := resolveStreamIdleTimeout(gw, providerName); timeout > 0 {
		ha.stall = newStallReader(ctx, body, timeout, 0)
	}
	return ha
}

// read reads one chunk through the attempt's bounded path.
func (ha *headAwait) read(p []byte) (int, error) {
	if ha.stall != nil {
		return ha.stall.Read(p)
	}
	return ha.raw.Read(p)
}

// teardown releases the attempt on a failover or an abandoned wait: stop
// the reader goroutine, drain its state, close the body.
func (ha *headAwait) teardown(body io.Closer) {
	if ha.stall != nil {
		ha.stall.Stop()
		ha.stall.DrainBuffered()
	}
	if body != nil {
		_ = body.Close()
	}
}

// own hands the attempt's resources to the committed response body: the
// replay prefix (when non-empty) rides ahead of the still-stall-bounded
// live stream; closing the body (both routes defer it) stops the reader
// goroutine, drains its buffered state and closes the underlying body.
func (ha *headAwait) own(resp *http.Response, replay []byte) {
	switch {
	case ha.stall != nil:
		resp.Body = &stallOwnedBody{
			prefixedReadCloser: &prefixedReadCloser{prefix: replay, reader: ha.stall},
			stall:              ha.stall,
		}
	case len(replay) > 0:
		// No stall bound (disabled by config): the raw body under the
		// replay prefix — the deferred close reaches the raw body.
		resp.Body = &prefixedReadCloser{prefix: replay, reader: ha.raw}
	default:
		// Nothing replayed, no stall bound: the raw body as-is.
		resp.Body = ha.raw
	}
}

// awaitStreamHead reads the head of an upstream SSE body until the verdict is
// decidable: the first effective frame (stream.HasEffectiveOutput rules via
// the shared bootstrap scanner, NENYA-178 — the same source of truth as the
// chat bootstrap so the routes cannot drift), an error payload, a policy
// refusal terminal, or a bound. Bounds: the byte budget, the stall reader's
// idle timeout, and maxHold — an elapsed wall-clock check BETWEEN reads
// (round 3: the deadline must never ride the reader itself; a committed
// stream outlives any head ceiling, bounded only by the idle stall
// timeout). A maxHold expiry with the head still undecided is a data-safe
// FAILOVER: nothing was committed, the attempt re-enters the retry budget.
// A clean EOF with no decision COMMITS the buffered prefix — an
// output-less but clean stream forwards exactly as before; a transport
// fault fails the attempt. The caller owns the attempt's lifecycle:
// teardown on failover, own on commit.
func (p *Proxy) awaitStreamHead(ctx context.Context, ha *headAwait, maxHold time.Duration) ([]byte, headAwaitVerdict) {
	acc := make([]byte, 0, 4096)
	scanned := 0
	buf := make([]byte, 8192)
	zeroReads := 0
	start := time.Now()
	for {
		n, readErr := ha.read(buf)
		if n > 0 {
			zeroReads = 0
			acc = append(acc, buf[:n]...)
			v, next := scanBootstrapBuffer(acc, scanned)
			scanned = next
			if v != bootstrapUndetermined {
				return acc, bootstrapToHeadVerdict(v)
			}
			if len(acc) >= headAwaitBudgetBytes {
				return acc, headAwaitCommit
			}
		}
		if n == 0 && readErr == nil {
			// NENYA-332 class: a source in OUR stack returning (0, nil)
			// forever would spin the loop unbounded.
			zeroReads++
			if zeroReads > maxConsecutiveZeroReads {
				return acc, headAwaitFailover
			}
		}
		if readErr != nil {
			return acc, classifyHeadReadError(ctx, readErr)
		}
		// A dead request context commits BEFORE the ceiling check (round 4):
		// the client is gone — failing over here would charge the provider
		// for a client cancel.
		if ctx.Err() != nil {
			return acc, headAwaitCommit
		}
		// maxHold is the chat-bootstrap pattern: an elapsed check BETWEEN
		// reads. An undecided head past the ceiling abandons the attempt
		// (data-safe); a decided verdict always wins — a committed stream
		// is bounded only by the idle stall timeout.
		if maxHold > 0 && time.Since(start) > maxHold {
			return acc, headAwaitFailover
		}
	}
}

// bootstrapToHeadVerdict maps a shared bootstrap scan verdict onto the
// head-await verdict (extracted to keep the loop under the complexity gate).
func bootstrapToHeadVerdict(v bootstrapVerdict) headAwaitVerdict {
	switch v {
	case bootstrapOutput:
		return headAwaitCommit
	case bootstrapRefusal:
		return headAwaitRefused
	default:
		return headAwaitFailover
	}
}

// classifyHeadReadError resolves a head-read error into a verdict: a clean
// EOF is NOT a failure — the undetermined head forwards as today (the
// NENYA-160 always-on counter owns the empty-stream signal). A dead REQUEST
// context commits too: the relay dies on the same dead context, so
// ownership closes out cleanly either way. Any other transport fault or
// stall abort fails the attempt.
func classifyHeadReadError(ctx context.Context, readErr error) headAwaitVerdict {
	if errors.Is(readErr, io.EOF) {
		return headAwaitCommit
	}
	if ctx.Err() != nil {
		return headAwaitCommit
	}
	return headAwaitFailover
}

// cbProbe is one consumed admission slot (round 4): Allow created it, and
// EXACTLY ONE of success/failure/neutral must resolve it before the attempt
// ends — an unresolved slot leaks a half-open probe budget and permanently
// wedges the circuit (denied Allows can never self-heal). Nil probes
// (breaker-less gateways, or a denial) make every resolution a no-op, so
// callers can resolve unconditionally.
type cbProbe struct {
	cb    *resilience.CircuitBreaker
	key   string
	armed bool
	// createdAt is the admission instant (8c5722d1 item 4): the probe's
	// success resolution is guarded on it, so a stale pre-failure dispatch
	// resolving late cannot close a circuit it never probed.
	createdAt time.Time
}

// admitCB consults the route's circuit gate. denied=true means the circuit
// is OPEN (no slot consumed — the caller fails fast); a non-nil probe means
// a slot IS consumed and must be resolved.
func admitCB(gw *gateway.NenyaGateway, key string) (probe *cbProbe, denied bool) {
	if gw == nil || gw.AgentState == nil {
		return nil, false
	}
	if !gw.AgentState.CB.Allow(key) {
		return nil, true
	}
	return &cbProbe{cb: gw.AgentState.CB, key: key, armed: true, createdAt: time.Now()}, false
}

// success resolves the slot as a healthy dispatch.
func (p *cbProbe) success() {
	if p == nil || !p.armed {
		return
	}
	p.armed = false
	p.cb.RecordSuccessFreshAt(p.key, p.createdAt)
}

// failure resolves the slot as a provider fault (charged toward the
// threshold at the head-await cooldown).
func (p *cbProbe) failure() {
	if p == nil || !p.armed {
		return
	}
	p.armed = false
	p.cb.RecordFailure(p.key, headStallTimeout)
}

// neutral resolves the slot without a charge: neither success nor fault
// (policy refusals per NENYA-191, build failures, client-fault 4xx).
func (p *cbProbe) neutral() {
	if p == nil || !p.armed {
		return
	}
	p.armed = false
	p.cb.ReleaseHalfOpen(p.key)
}

// headEarlyError records the early-stream-error metric for a head verdict
// (the NENYA-45 family; the model label runs the NENYA-144 guard).
func headEarlyError(gw *gateway.NenyaGateway, model, providerName, outcome string) {
	if gw == nil || gw.Metrics == nil {
		return
	}
	gw.Metrics.RecordEarlyStreamError(model, providerName, outcome)
}

// stallOwnedBody couples the replay prefix with the head stall reader's
// lifecycle: closing the body (both routes defer it) stops the background
// read goroutine, drains its buffered state and closes the underlying
// body. Without this the head stall reader's goroutine would live until
// the request context cancels.
type stallOwnedBody struct {
	*prefixedReadCloser
	stall *stallReader
}

func (s *stallOwnedBody) Close() error {
	s.stall.Stop()
	s.stall.DrainBuffered()
	return s.prefixedReadCloser.Close()
}

// awaitResponsesStreamHead guards one /v1/responses dispatch attempt: a 200
// SSE body is held at the head before it can reach the relay (and the
// client). Returns a non-nil error when the attempt failed at the head (the
// DoWithRetryResp budget retries it); on commit the body replays the
// buffered head ahead of the live stream through the stall-bounded reader
// and the attempt's circuit entry records success.
func (p *Proxy) awaitResponsesStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, model, providerName string, probe *cbProbe) error {
	if resp == nil || resp.Body == nil {
		// Round-5 close symmetry with the passthrough guard: fail safe —
		// returning nil here would nil-deref the relay at the header copy.
		probe.failure()
		return &headAwaitError{verdict: headAwaitFailover, msg: "responses stream head: empty dispatch response"}
	}
	ha := beginHeadAwait(ctx, gw, resp.Body, providerName)
	replay, verdict := p.awaitStreamHead(ctx, ha, headMaxHold(gw))
	switch verdict {
	case headAwaitCommit:
		ha.own(resp, replay)
		probe.success()
		return nil
	case headAwaitFailover:
		ha.teardown(resp.Body)
		probe.failure()
		headEarlyError(gw, model, providerName, "responses_head_failover")
		return &headAwaitError{verdict: headAwaitFailover, msg: fmt.Sprintf("responses stream head rejected by %s", providerName)}
	default:
		ha.teardown(resp.Body)
		probe.neutral() // refusal: neither success nor provider fault (NENYA-191)
		headEarlyError(gw, model, providerName, "responses_head_refusal")
		return &headAwaitError{verdict: headAwaitRefused, msg: fmt.Sprintf("responses stream head policy refusal by %s", providerName)}
	}
}

// awaitPassthroughStreamHead guards one /proxy/* dispatch attempt. Returns
// the (possibly body-replayed) response on commit; ok=false when the attempt
// failed at the head and the budget is exhausted (lastVerdict distinguishes
// a provider-fault exhaustion from a policy-refusal exhaustion so the
// caller's error kind is honest; a transport failure of the retry itself
// counts as a fault). Attempts back off with the shared CalculateBackoff
// schedule (same pacing family as DoWithRetryResp); the dispatch ctx bounds
// every sleep.
// The probe is PER ATTEMPT (round 4): attempt 1's slot is admitted by the
// caller's gate and passed in; every retry admits its own slot and resolves
// it on its own outcome — transport failures charge, refusals release,
// commits (SSE or the degraded non-SSE handback) succeed.
func (p *Proxy) awaitPassthroughStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, providerName string, probe *cbProbe, retry func() (*http.Response, error), maxAttempts int) (*http.Response, headAwaitVerdict, bool) {
	var lastVerdict headAwaitVerdict
	for attempt := 1; ; attempt++ {
		if resp == nil || resp.Body == nil {
			// Defensive mirror of the responses-side guard (round 5):
			// unreachable via http.Client.Do, but fail SAFE — handing a
			// nil resp to the caller would nil-deref at the header copy.
			probe.failure()
			return nil, headAwaitFailover, false
		}
		ha := beginHeadAwait(ctx, gw, resp.Body, providerName)
		replay, verdict := p.awaitStreamHead(ctx, ha, headMaxHold(gw))
		switch verdict {
		case headAwaitCommit:
			ha.own(resp, replay)
			probe.success()
			return resp, verdict, true
		case headAwaitFailover:
			ha.teardown(resp.Body)
			probe.failure()
			headEarlyError(gw, "", providerName, "passthrough_head_failover")
		default:
			ha.teardown(resp.Body)
			probe.neutral()
			headEarlyError(gw, "", providerName, "passthrough_head_refusal")
		}
		lastVerdict = verdict
		if attempt >= maxAttempts {
			return nil, lastVerdict, false
		}
		select {
		case <-time.After(util.CalculateBackoff(attempt - 1)):
		case <-ctx.Done():
			return nil, lastVerdict, false
		}
		// Retry attempts gate themselves: each dispatch is a fresh slot.
		retryProbe, denied := admitCB(gw, headAwaitCBKey("proxy", providerName))
		if denied {
			return nil, headAwaitFailover, false
		}
		// NOTE: assignment (=), not := — a shadowed resp here would leave
		// the loop head-awaiting the PREVIOUS attempt's closed body.
		var retryErr error
		resp, retryErr = retry()
		if retryErr != nil || resp == nil {
			// A transport/5xx failure of the retry itself is a provider
			// fault, never a refusal — charged (round 4: previously an
			// uncharged slot leak).
			retryProbe.failure()
			return nil, headAwaitFailover, false
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			// The retry degraded to a non-SSE response: resolve the slot
			// (the upstream answered fine) and hand it back for the caller
			// to re-evaluate the relay path.
			retryProbe.success()
			return resp, headAwaitCommit, true
		}
		// SSE retry: its head await resolves retryProbe.
		probe = retryProbe
	}
}

// headMaxHold resolves the head-await verdict ceiling
// (governance.stream_bootstrap_max_hold_seconds; 0 = no ceiling).
func headMaxHold(gw *gateway.NenyaGateway) time.Duration {
	if gw == nil {
		return 0
	}
	s := gw.Config.Governance.StreamBootstrapMaxHoldSeconds
	if s <= 0 {
		return 0
	}
	return time.Duration(s) * time.Second
}

// resolveHeadAwaitErrorKind picks the structured error kind for an
// exhausted head-await budget: a policy-refusal exhaustion keeps the
// refusal semantics visible (502 — the gateway could not serve the
// request; the KIND says why), a provider-fault exhaustion is a network
// error.
func resolveHeadAwaitErrorKind(lastVerdict headAwaitVerdict) infra.ErrorKind {
	if lastVerdict == headAwaitRefused {
		return infra.ErrorKindPolicyRefusal
	}
	return infra.ErrorKindNetworkError
}

// headAwaitError carries the failed attempt's verdict through the retry
// budget (DoWithRetryResp collapses attempts to one error; the /v1/responses
// handler needs the LAST verdict to surface the honest error kind).
type headAwaitError struct {
	verdict headAwaitVerdict
	msg     string
}

func (e *headAwaitError) Error() string { return e.msg }

// headAwaitVerdictOf recovers the verdict from a dispatch error, defaulting
// to a provider fault for non-head failures (transport errors, 5xx).
func headAwaitVerdictOf(err error) headAwaitVerdict {
	var hae *headAwaitError
	if errors.As(err, &hae) {
		return hae.verdict
	}
	return headAwaitFailover
}
