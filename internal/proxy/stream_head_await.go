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
// budget/time exhaustion) commits whatever was buffered — the clean
// empty-stream signal stays with NENYA-160, not the head await.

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
	// output — a provider fault; charge the attempt and re-enter the retry
	// budget.
	headAwaitFailover
	// headAwaitRefused: a policy refusal/safeguard terminal arrived before
	// any effective output — re-enter the retry budget WITHOUT a
	// provider-fault charge (NENYA-191: the model declining content is not
	// a provider fault).
	headAwaitRefused
)

// headAwait is one attempt's head-phase resources: the stall-bounded
// reader and (when stream_bootstrap_max_hold_seconds is set) the cancel for
// the maxHold-bounded context the reader runs under — the hold ceiling must
// bound the WAIT, not only the checks between reads.
type headAwait struct {
	stall  *stallReader
	cancel context.CancelFunc // nil without the ceiling
}

// beginHeadAwait builds the attempt's head-phase reader: a stall reader at
// the provider's stream idle timeout (review round 1: a bare body.Read
// would park the goroutine, the upstream connection and the client request
// indefinitely on a headers-then-silent upstream, defeating NENYA-155/156),
// under a maxHold-bounded context when the ceiling is configured.
func beginHeadAwait(ctx context.Context, gw *gateway.NenyaGateway, body io.Reader, providerName string) *headAwait {
	ha := &headAwait{}
	if s := gw.Config.Governance.StreamBootstrapMaxHoldSeconds; s > 0 {
		ctx, ha.cancel = context.WithTimeout(ctx, time.Duration(s)*time.Second)
	}
	ha.stall = newStallReader(ctx, body, resolveStreamIdleTimeout(gw, providerName), 0)
	return ha
}

// teardown releases the attempt on a failover or an abandoned wait: cancel
// the bounded context, stop the reader goroutine, drain its state, close
// the body.
func (ha *headAwait) teardown(body io.Closer) {
	if ha.cancel != nil {
		ha.cancel()
	}
	ha.stall.Stop()
	ha.stall.DrainBuffered()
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
	if len(replay) == 0 {
		// Nothing replayed: the live stream still reads through the stall
		// bound; keep the raw body and the same teardown contract.
		resp.Body = &stallOwnedBody{
			prefixedReadCloser: &prefixedReadCloser{reader: ha.stall},
			stall:              ha.stall,
			cancel:             ha.cancel,
		}
		return
	}
	resp.Body = &stallOwnedBody{
		prefixedReadCloser: &prefixedReadCloser{prefix: replay, reader: ha.stall},
		stall:              ha.stall,
		cancel:             ha.cancel,
	}
}

// headStallTimeout is the cooldown duration charged to the guilty provider
// on a head failover. These routes have no agent context, so the routing
// default applies (the chat path scales it per-agent via getAgentCooldown).
var headStallTimeout = routing.DefaultAgentCooldownSec * time.Second

// awaitStreamHead reads the head of an upstream SSE body until the verdict is
// decidable: the first effective frame (stream.HasEffectiveOutput rules via
// the shared bootstrap scanner, NENYA-178 — the same source of truth as the
// chat bootstrap so the routes cannot drift), an error payload, a policy
// refusal terminal, or a bound. Bounds: the byte budget, maxHold
// (governance stream_bootstrap_max_hold_seconds; 0 = no ceiling), the
// stall reader's idle timeout, and the body's own EOF. A clean EOF (or ctx
// exit) with no decision COMMITS the buffered prefix — an output-less but
// clean stream forwards exactly as before; only a transport-level read
// error before any effective output fails the attempt (retried by the
// caller's budget). The caller owns the stall reader's lifecycle: stop and
// drain it on failover, transfer it to the response body on commit.
func (p *Proxy) awaitStreamHead(ctx context.Context, gw *gateway.NenyaGateway, head *stallReader) ([]byte, headAwaitVerdict) {
	acc := make([]byte, 0, 4096)
	scanned := 0
	buf := make([]byte, 8192)
	for {
		n, readErr := head.Read(buf)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			v, next := scanBootstrapBuffer(acc, scanned)
			scanned = next
			switch v {
			case bootstrapOutput:
				return acc, headAwaitCommit
			case bootstrapReject:
				return acc, headAwaitFailover
			case bootstrapRefusal:
				return acc, headAwaitRefused
			}
			if len(acc) >= headAwaitBudgetBytes {
				return acc, headAwaitCommit
			}
		}
		if readErr != nil {
			// A stall abort or transport error before any effective output
			// is a pre-content failure: the attempt retries — EXCEPT when
			// the reader's own context ended: a clean EOF forwards as
			// today (the NENYA-160 always-on counter owns the empty-stream
			// signal), and the maxHold/client-gone ctx expiry commits the
			// buffered prefix (the relay dies on the same dead context, so
			// ownership closes out cleanly either way).
			if errors.Is(readErr, io.EOF) || head.ctx.Err() != nil {
				return acc, headAwaitCommit
			}
			return acc, headAwaitFailover
		}
		if ctx.Err() != nil {
			return acc, headAwaitCommit
		}
	}
}

// chargeHeadAwaitFailure records a head-await failover: the early-stream
// error metric (the NENYA-45 family; the model label runs the NENYA-144
// cardinality guard — the responses model string is client-controlled) and,
// for provider faults, the circuit-breaker/cooldown state of the guilty
// pair under a route-namespaced CoolKey (chat breakers key
// "<agent>:<provider>:<model>"; these routes have no agent, so a bare
// UpstreamTarget would silently no-op — RecordFailure ignores empty keys).
// A policy refusal skips the charge (NENYA-191).
func chargeHeadAwaitFailure(gw *gateway.NenyaGateway, coolKey, model, providerName, outcome string, refusal bool) {
	if gw == nil {
		return
	}
	if gw.Metrics != nil {
		gw.Metrics.RecordEarlyStreamError(gw.Metrics.ModelLabel(model), providerName, outcome)
	}
	if refusal || gw.AgentState == nil {
		return
	}
	gw.AgentState.CB.RecordFailure(coolKey, headStallTimeout)
}

// stallOwnedBody couples the replay prefix with the head stall reader's
// lifecycle: closing the body (both routes defer it) stops the background
// read goroutine and releases its buffered state, then closes the
// underlying body. Without this the head stall reader's goroutine would
// live until the request context cancels.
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
	replay, verdict := p.awaitStreamHead(ctx, gw, ha.stall)
	switch verdict {
	case headAwaitCommit:
		ha.own(resp, replay)
		return nil
	case headAwaitFailover:
		ha.teardown(resp.Body)
		chargeHeadAwaitFailure(gw, "responses:"+providerName+":"+model, model, providerName, "responses_head_failover", false)
		return &headAwaitError{verdict: headAwaitFailover, msg: fmt.Sprintf("responses stream head rejected by %s", providerName)}
	default:
		ha.teardown(resp.Body)
		chargeHeadAwaitFailure(gw, "responses:"+providerName+":"+model, model, providerName, "responses_head_refusal", true)
		return &headAwaitError{verdict: headAwaitRefused, msg: fmt.Sprintf("responses stream head policy refusal by %s", providerName)}
	}
}

// awaitPassthroughStreamHead guards one /proxy/* dispatch attempt. Returns
// the (possibly body-replayed) response on commit; ok=false when the attempt
// failed at the head and the budget is exhausted (lastVerdict distinguishes
// a provider-fault exhaustion from a policy-refusal exhaustion so the
// caller's error kind is honest). Attempts back off with the shared
// CalculateBackoff schedule (the responses route gets the same pacing from
// DoWithRetryResp); the dispatch ctx bounds every sleep.
func (p *Proxy) awaitPassthroughStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, providerName string, retry func() (*http.Response, error), maxAttempts int) (*http.Response, headAwaitVerdict, bool) {
	var lastVerdict headAwaitVerdict
	for attempt := 1; ; attempt++ {
		ha := beginHeadAwait(ctx, gw, resp.Body, providerName)
		replay, verdict := p.awaitStreamHead(ctx, gw, ha.stall)
		switch verdict {
		case headAwaitCommit:
			ha.own(resp, replay)
			return resp, verdict, true
		case headAwaitFailover:
			ha.teardown(resp.Body)
			chargeHeadAwaitFailure(gw, "proxy:"+providerName, "", providerName, "passthrough_head_failover", false)
		default:
			ha.teardown(resp.Body)
			chargeHeadAwaitFailure(gw, "proxy:"+providerName, "", providerName, "passthrough_head_refusal", true)
		}
		lastVerdict = verdict
		if attempt >= maxAttempts {
			return nil, lastVerdict, false
		}
		select {
		case <-time.After(util.CalculateBackoff(attempt)):
		case <-ctx.Done():
			return nil, lastVerdict, false
		}
		var err error
		resp, err = retry()
		if err != nil || resp == nil {
			return nil, lastVerdict, false
		}
		if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
			// The retry degraded to a non-SSE response: hand it back for
			// the normal relay paths.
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
