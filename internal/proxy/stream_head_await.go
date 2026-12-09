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
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/routing"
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

// awaitStreamHead reads the head of an upstream SSE body until the verdict is
// decidable: the first effective frame (stream.HasEffectiveOutput rules via
// the shared bootstrap scanner, NENYA-178 — the same source of truth as the
// chat bootstrap so the routes cannot drift), an error payload, a policy
// refusal terminal, or a bound. Bounds: the byte budget, maxHold
// (governance stream_bootstrap_max_hold_seconds; 0 = no ceiling), the
// dispatch context, and the body's own EOF. A clean EOF (or ctx exit) with
// no decision COMMITS the buffered prefix — an output-less but clean stream
// forwards exactly as before; only a transport-level read error before any
// effective output fails the attempt (retried by the caller's budget).
func (p *Proxy) awaitStreamHead(ctx context.Context, gw *gateway.NenyaGateway, body io.Reader) ([]byte, headAwaitVerdict) {
	acc := make([]byte, 0, 4096)
	scanned := 0
	buf := make([]byte, 8192)
	var deadline time.Time
	if s := gw.Config.Governance.StreamBootstrapMaxHoldSeconds; s > 0 {
		deadline = time.Now().Add(time.Duration(s) * time.Second)
	}
	for {
		if !deadline.IsZero() && time.Now().After(deadline) {
			return acc, headAwaitCommit
		}
		n, readErr := body.Read(buf)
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
			if readErr == io.EOF || context.Cause(ctx) != nil || ctx.Err() != nil {
				// Clean end (or abandoned wait): commit the buffered
				// prefix — the undetermined head forwards as today.
				return acc, headAwaitCommit
			}
			// A transport-level read error before any effective output is
			// a pre-content failure: the attempt retries.
			return acc, headAwaitFailover
		}
		if ctx.Err() != nil {
			return acc, headAwaitCommit
		}
	}
}

// chargeHeadAwaitFailure records a head-await failover: the early-stream
// error metric (the NENYA-45 family) and, for provider faults, the
// circuit-breaker/cooldown state of the guilty (model, provider) pair. A
// policy refusal skips the charge (NENYA-191).
func chargeHeadAwaitFailure(gw *gateway.NenyaGateway, model, providerName, outcome string, refusal bool) {
	if gw == nil {
		return
	}
	if gw.Metrics != nil {
		gw.Metrics.RecordEarlyStreamError(model, providerName, outcome)
	}
	if refusal || gw.AgentState == nil {
		return
	}
	gw.AgentState.RecordFailure(routing.UpstreamTarget{
		Model:    model,
		Provider: providerName,
	}, routing.DefaultAgentCooldownSec*time.Second)
}

// awaitResponsesStreamHead guards one /v1/responses dispatch attempt: a 200
// SSE body is held at the head before it can reach the relay (and the
// client). Returns a non-nil error when the attempt failed at the head (the
// DoWithRetryResp budget retries it); on commit the body replays the
// buffered head ahead of the live stream.
func (p *Proxy) awaitResponsesStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, model, providerName string) error {
	if resp == nil || resp.Body == nil {
		return nil
	}
	replay, verdict := p.awaitStreamHead(ctx, gw, resp.Body)
	switch verdict {
	case headAwaitCommit:
		if len(replay) > 0 {
			resp.Body = &prefixedReadCloser{prefix: replay, reader: resp.Body}
		}
		return nil
	case headAwaitFailover:
		_ = resp.Body.Close()
		chargeHeadAwaitFailure(gw, model, providerName, "responses_head_failover", false)
		return fmt.Errorf("responses stream head rejected by %s", providerName)
	default:
		_ = resp.Body.Close()
		chargeHeadAwaitFailure(gw, model, providerName, "responses_head_refusal", true)
		return fmt.Errorf("responses stream head policy refusal by %s", providerName)
	}
}

// awaitPassthroughStreamHead guards one /proxy/* dispatch attempt. Returns
// the (possibly body-replayed) response on commit; ok=false when the attempt
// failed at the head and the budget is exhausted (the caller surfaces the
// structured 502).
func (p *Proxy) awaitPassthroughStreamHead(gw *gateway.NenyaGateway, ctx context.Context, resp *http.Response, providerName string, retry func() (*http.Response, error), maxAttempts int) (*http.Response, bool) {
	for attempt := 1; ; attempt++ {
		replay, verdict := p.awaitStreamHead(ctx, gw, resp.Body)
		switch verdict {
		case headAwaitCommit:
			if len(replay) > 0 {
				resp.Body = &prefixedReadCloser{prefix: replay, reader: resp.Body}
			}
			return resp, true
		case headAwaitFailover:
			_ = resp.Body.Close()
			chargeHeadAwaitFailure(gw, "", providerName, "passthrough_head_failover", false)
		default:
			_ = resp.Body.Close()
			chargeHeadAwaitFailure(gw, "", providerName, "passthrough_head_refusal", true)
		}
		if attempt >= maxAttempts {
			return nil, false
		}
		var err error
		resp, err = retry()
		if err != nil || resp == nil {
			return nil, false
		}
	}
}
