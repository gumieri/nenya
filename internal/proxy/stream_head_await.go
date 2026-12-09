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
	// expired with the parent request alive — the attempt is abandoned and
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
// ("<agent>:<provider>:<model>"): validateAgentNames rejects empty agent
// names, so a chat CoolKey can never start with ':'. The model field runs
// the NENYA-144 label guard — the /v1/responses model string is
// client-controlled and would otherwise decorate the breaker snapshot with
// attacker-chosen keys.
func headAwaitCBKey(gw *gateway.NenyaGateway, route, providerName, model string) string {
	if model != "" && gw != nil && gw.Metrics != nil {
		model = gw.Metrics.ModelLabel(model)
	}
	if model == "" {
		return ":" + route + ":" + providerName
	}
	return ":" + route + ":" + providerName + ":" + model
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
// a headers-then-silent upstream, defeating NENYA-155/156. When
// stream_bootstrap_max_hold_seconds is set, the reader runs under a
// maxHold-bounded context so the hold ceiling bounds the VERDICT WAIT, not
// just the checks between reads: expiry abandons the attempt (data-safe
// failover — nothing was committed), mirroring the chat bootstrap's
// documented hold-timeout abandon. With stall detection disabled (timeout
// 0, an operator's explicit choice) the await reads the raw body like the
// sibling pipe paths (pipeSSERaw).
type headAwait struct {
	parent context.Context
	stall  *stallReader // nil when stall detection is disabled
	raw    io.ReadCloser
	cancel context.CancelFunc // non-nil when the stall ctx is maxHold-bounded
}

// beginHeadAwait builds the attempt's head-phase reader.
func beginHeadAwait(ctx context.Context, gw *gateway.NenyaGateway, body io.ReadCloser, providerName string) *headAwait {
	ha := &headAwait{parent: ctx, raw: body}
	timeout := resolveStreamIdleTimeout(gw, providerName)
	if timeout <= 0 {
		// Stall detection disabled by config: unbounded raw reads, like
		// pipeSSERaw. maxHold cannot interrupt a raw read mid-call.
		return ha
	}
	if s := gw.Config.Governance.StreamBootstrapMaxHoldSeconds; s > 0 {
		ctx, ha.cancel = context.WithTimeout(ctx, time.Duration(s)*time.Second)
	}
	ha.stall = newStallReader(ctx, body, timeout, 0)
	return ha
}

// read reads one chunk through the attempt's bounded path.
func (ha *headAwait) read(p []byte) (int, error) {
	if ha.stall != nil {
		return ha.stall.Read(p)
	}
	return ha.raw.Read(p)
}

// boundedExpired reports whether the maxHold-bounded context expired while
// the parent request is still alive.
func (ha *headAwait) boundedExpired() bool {
	return ha.cancel != nil && ha.stall != nil && ha.stall.ctx.Err() != nil
}

// teardown releases the attempt on a failover or an abandoned wait: cancel
// the bounded context, stop the reader goroutine, drain its state, close
// the body.
func (ha *headAwait) teardown(body io.Closer) {
	if ha.cancel != nil {
		ha.cancel()
	}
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
// live stream; closing the body (both routes defer it) cancels the bounded
// context, stops the reader goroutine, drains its state and closes the
// underlying body.
func (ha *headAwait) own(resp *http.Response, replay []byte) {
	switch {
	case ha.stall != nil:
		resp.Body = &stallOwnedBody{
			prefixedReadCloser: &prefixedReadCloser{prefix: replay, reader: ha.stall},
			stall:              ha.stall,
			cancel:             ha.cancel,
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
// refusal terminal, or a bound. Bounds: the byte budget, the
// maxHold-bounded reader context (expiry = failover, data-safe: nothing was
// committed), the stall reader's idle timeout, and the body's own EOF. A
// clean EOF with no decision COMMITS the buffered prefix — an output-less
// but clean stream forwards exactly as before; a transport fault or a
// maxHold expiry fails the attempt (retried by the caller's budget). The
// caller owns the attempt's lifecycle: teardown on failover, own on commit.
func (p *Proxy) awaitStreamHead(ctx context.Context, ha *headAwait) ([]byte, headAwaitVerdict) {
	acc := make([]byte, 0, 4096)
	scanned := 0
	buf := make([]byte, 8192)
	zeroReads := 0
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
			continue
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
			return acc, classifyHeadReadError(ctx, ha, readErr)
		}
		if ctx.Err() != nil {
			return acc, headAwaitCommit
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
// ownership closes out cleanly either way. A maxHold expiry with the parent
// still alive is a data-safe FAILOVER (nothing was committed; committing
// would transfer a ctx-dead reader and truncate the stream right after the
// prefix). Any other transport fault or stall abort fails the attempt.
func classifyHeadReadError(ctx context.Context, ha *headAwait, readErr error) headAwaitVerdict {
	if errors.Is(readErr, io.EOF) {
		return headAwaitCommit
	}
	if ha.boundedExpired() && ctx.Err() == nil {
		return headAwaitFailover
	}
	if ctx.Err() != nil {
		return headAwaitCommit
	}
	return headAwaitFailover
}

// chargeHeadAwaitFailure records a head-await failover: the early-stream
// error metric (the NENYA-45 family) and, for provider faults, the
// circuit-breaker/cooldown state of the guilty pair under the
// route-namespaced key (see headAwaitCBKey — a bare UpstreamTarget would
// silently no-op: RecordFailure ignores empty CoolKeys). A policy refusal
// skips the charge (NENYA-191).
func chargeHeadAwaitFailure(gw *gateway.NenyaGateway, coolKey, model, providerName, outcome string, refusal bool) {
	if gw == nil {
		return
	}
	if gw.Metrics != nil {
		gw.Metrics.RecordEarlyStreamError(model, providerName, outcome)
	}
	if refusal || gw.AgentState == nil {
		return
	}
	gw.AgentState.CB.RecordFailure(coolKey, headStallTimeout)
}

// stallOwnedBody couples the replay prefix with the head stall reader's
// lifecycle: closing the body (both routes defer it) cancels the bounded
// context, stops the background read goroutine, drains its buffered state
// and closes the underlying body. Without this the head stall reader's
// goroutine would live until the request context cancels.
type stallOwnedBody struct {
	*prefixedReadCloser
	stall  *stallReader
	cancel context.CancelFunc // nil without the maxHold ceiling
}

func (s *stallOwnedBody) Close() error {
	if s.cancel != nil {
		s.cancel()
	}
	s.stall.Stop()
	s.stall.DrainBuffered()
	return s.prefixedReadCloser.Close()
}

// awaitResponsesStreamHead guards one /v1/responses dispatch attempt: a 200
// SSE body is held at the head before it can reach the relay (and the
// client). Returns a non-nil error when the attempt failed at the head (the
// DoWithRetryResp budget retries it); on commit the body replays the
// buffered head ahead of the live stream through the stall-bounded reader.
func (p *Proxy) awaitResponsesStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, model, providerName string) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	ha := beginHeadAwait(ctx, gw, resp.Body, providerName)
	replay, verdict := p.awaitStreamHead(ctx, ha)
	switch verdict {
	case headAwaitCommit:
		ha.own(resp, replay)
		return nil
	case headAwaitFailover:
		ha.teardown(resp.Body)
		chargeHeadAwaitFailure(gw, headAwaitCBKey(gw, "responses", providerName, model), model, providerName, "responses_head_failover", false)
		return &headAwaitError{verdict: headAwaitFailover, msg: fmt.Sprintf("responses stream head rejected by %s", providerName)}
	default:
		ha.teardown(resp.Body)
		chargeHeadAwaitFailure(gw, headAwaitCBKey(gw, "responses", providerName, model), model, providerName, "responses_head_refusal", true)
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
func (p *Proxy) awaitPassthroughStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, providerName string, retry func() (*http.Response, error), maxAttempts int) (*http.Response, headAwaitVerdict, bool) {
	var lastVerdict headAwaitVerdict
	for attempt := 1; ; attempt++ {
		ha := beginHeadAwait(ctx, gw, resp.Body, providerName)
		replay, verdict := p.awaitStreamHead(ctx, ha)
		switch verdict {
		case headAwaitCommit:
			ha.own(resp, replay)
			return resp, verdict, true
		case headAwaitFailover:
			ha.teardown(resp.Body)
			chargeHeadAwaitFailure(gw, headAwaitCBKey(gw, "proxy", providerName, ""), "", providerName, "passthrough_head_failover", false)
		default:
			ha.teardown(resp.Body)
			chargeHeadAwaitFailure(gw, headAwaitCBKey(gw, "proxy", providerName, ""), "", providerName, "passthrough_head_refusal", true)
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
		var err error
		resp, err = retry()
		if err != nil || resp == nil {
			// A transport/5xx failure of the retry itself is a provider
			// fault, never a refusal.
			return nil, headAwaitFailover, false
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			// The retry degraded to a non-SSE response: hand it back for
			// the caller to re-evaluate the relay path (it takes
			// writeUpstreamResponse, not the SSE pipe).
			return resp, headAwaitCommit, true
		}
	}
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
