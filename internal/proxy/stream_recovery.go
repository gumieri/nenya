package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"time"

	mcpproxy "github.com/nenya/internal/proxy/mcp"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/stream"
)

// streamResponseOpts groups the request-scoped context needed by streamResponse,
// including the routing context required to re-dispatch the same target when a
// stream continuation attempt is made.
type streamResponseOpts struct {
	gw           *gateway.NenyaGateway
	w            http.ResponseWriter
	r            *http.Request
	target       routing.UpstreamTarget
	agentName    string
	sourceFormat string
	// windowCompacted carries the pipeline's history-rewrite signal to a
	// continuation re-dispatch (NENYA-185): an anchored cache boundary must
	// never sit on a gateway-produced head.
	windowCompacted bool
	cacheKey        string
	cooldown        time.Duration
	payload         map[string]any

	// Routing context for continuation attempts: the full failover list
	// and the current target's index — the cross-target resolution
	// (345cedc3) walks the list after idx.
	targets    []routing.UpstreamTarget
	idx        int
	tokenCount int
	apiKey     *config.ApiKey

	// canary carries the per-request tripwire token (empty Token when
	// the guard is disabled).
	canary pipeline.CanarResult

	// identityMarkers carry the request's cataloged prompt-carried
	// session identity markers (aff26600); identityAction resolves the
	// screen's response to a detection (log | strip).
	identityMarkers []string
	identityAction  string

	// dispatchAt is when the upstream request was sent (NENYA-178): the start
	// of the TTFT clock recorded for this target on streaming paths.
	dispatchAt time.Time

	// stemMap is the request-scoped C050 cloak rendering map (NENYA-360):
	// the stream's restore surfaces arm with the merged derived + stem
	// map. A continuation re-dispatch carries it unchanged.
	stemMap map[string]string
}

// streamContinuation carries the state for transparent stream continuation:
// when an upstream SSE stream is cut mid-generation (content seen, no
// finish_reason, no [DONE]), the proxy appends the partial assistant message
// and re-dispatches the same target so the client sees the stream keep flowing.
type streamContinuation struct {
	// capture accumulates the transformed output of the current attempt so a
	// partial assistant message can be rebuilt after a cut.
	capture *continuationCapture

	// maxAttempts is the total number of stream attempts including the
	// original dispatch (>= 1). A value of 2 means one continuation retry.
	maxAttempts int

	// includeReasoning controls whether partial reasoning_content is appended
	// to the continuation assistant message.
	includeReasoning bool

	// crossTarget marks that the continuation may resume onto a DIFFERENT
	// target from the failover list (governance
	// stream_continuation.same_model_only=false, 345cedc3): the re-dispatch
	// resolves the next eligible candidate after the current index and
	// falls back to the same target when none exists.
	crossTarget bool
}

// newStreamContinuation returns a continuation state when transparent stream
// continuation is applicable, or nil when it must be disabled:
//   - governance.stream_continuation.enabled is false or unset;
//   - the effective max attempts is < 2 (no room for a continuation);
//   - the client uses the Anthropic Messages API, the target speaks the
//     Anthropic wire format, or the target is an openai-responses format
//     (transformer-state carry-over: Anthropic deferred to a later phase;
//     Responses' item-id → positional mapping is stateful per stream).
func (p *Proxy) newStreamContinuation(gw *gateway.NenyaGateway, opts streamResponseOpts) *streamContinuation {
	if gw == nil || !gw.Config.Governance.StreamContinuationEnabled() {
		return nil
	}
	maxAttempts := gw.Config.Governance.EffectiveStreamContinuationMaxAttempts()
	if maxAttempts < 2 {
		return nil
	}
	if opts.sourceFormat == "anthropic" || !continuationFormatEligible(opts.target.Format) {
		// Stand-down conditions: Anthropic-shaped streams (message_stop
		// protocol closes the message), and the NENYA-337 Responses
		// transformer (stateful item-id → positional tool-call mapping — a
		// continuation re-dispatch would resume into a fresh transformer
		// with no mapping).
		return nil
	}
	// same_model_only=false opts INTO cross-target continuation (345cedc3):
	// the re-dispatch resolves the next eligible candidate from the
	// failover list (resolveCrossTargetContinuation skips targets whose
	// wire format breaks the transformer carry-over) and falls back to the
	// same target when none exists — an eligible-but-unavailable cross
	// target degrades to today's same-target resume, never to a give-up.
	crossTarget := !gw.Config.Governance.StreamContinuationSameModelOnly()
	return &streamContinuation{
		capture:          newContinuationCapture(gw.Config.Governance.EffectiveMaxTransformedSSEBytes()),
		maxAttempts:      maxAttempts,
		includeReasoning: gw.Config.Governance.StreamContinuationIncludeReasoning(),
		crossTarget:      crossTarget,
	}
}

// continuationFormatEligible reports whether a target's wire format keeps
// the transformer carry-over a continuation re-dispatch needs: an
// anthropic-format stream closes with the message_stop protocol and a
// Responses-format stream maps tool calls by stateful item-id — both
// break when the resume starts into a fresh transformer. Gemini and the
// canonical OpenAI chat formats transform per attempt (state confined to
// the transformer instance) and are eligible. Shared by the entry
// stand-down and the candidate resolver so a future format constant moves
// both in lockstep.
func continuationFormatEligible(format string) bool {
	return format != "anthropic" && format != routing.FormatOpenAIResponses
}

// resolveCrossTargetContinuation returns the first ELIGIBLE continuation
// target after idx in the failover list, skipping the CURRENT target: a
// multi-hop resume (A→B→C) re-invokes the resolver after the swap, and
// anchoring to the original index alone would re-offer the current target
// — a same-target resume recorded as cross-target. Eligibility is the
// transformer carry-over (continuationFormatEligible). Returns the
// candidate's INDEX so the dispatch log labels the resolved position;
// ok=false means no eligible candidate exists and the continuation falls
// back to the same target.
func resolveCrossTargetContinuation(targets []routing.UpstreamTarget, idx int, current routing.UpstreamTarget) (routing.UpstreamTarget, int, bool) {
	for i := idx + 1; i < len(targets); i++ {
		c := targets[i]
		if c == current || !continuationFormatEligible(c.Format) {
			continue
		}
		return c, i, true
	}
	return routing.UpstreamTarget{}, 0, false
}

// finishStreamAttempt releases the resources of a single stream attempt before
// a continuation re-dispatch. Cancels the upstream context, closes the body,
// and drains the stall reader so its background goroutine does not leak.
func (p *Proxy) finishStreamAttempt(gw *gateway.NenyaGateway, action upstreamAction, stallR *stallReader) {
	action.Cancel()
	_ = action.Resp.Body.Close()
	if stallR != nil {
		drained, err := stallR.DrainPending(100 * time.Millisecond)
		if err != nil {
			gw.Logger.Debug("stall reader drain result", "drained_bytes", drained, "err", err)
		}
	}
}

// continuationCapture is a bounded tee sink that records the transformed bytes
// written to the client during a stream attempt. When the limit is exceeded the
// capture is abandoned (exceeded=true) so an unbounded partial assistant message
// is never built.
type continuationCapture struct {
	buf      bytes.Buffer
	maxBytes int
	exceeded bool
}

func newContinuationCapture(maxBytes int) *continuationCapture {
	if maxBytes <= 0 {
		maxBytes = 16 * 1024 * 1024
	}
	return &continuationCapture{maxBytes: maxBytes}
}

func (c *continuationCapture) Write(p []byte) (int, error) {
	if c.exceeded {
		return len(p), nil
	}
	if c.buf.Len()+len(p) > c.maxBytes {
		c.exceeded = true
		c.buf.Reset()
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *continuationCapture) reset() {
	c.buf.Reset()
	c.exceeded = false
}

// continuationTee wraps a destination writer and a continuationCapture, writing
// every byte to both. It is used to mirror the client-facing transformed output
// into the continuation accumulator.
type continuationTee struct {
	dst     io.Writer
	capture *continuationCapture
}

func (t *continuationTee) Write(p []byte) (int, error) {
	_, _ = t.capture.Write(p)
	return t.dst.Write(p)
}

// buildContinuationMessage parses the captured output of a cut attempt and
// returns the partial assistant message to append, or a give-up reason when the
// stream cannot be resumed. Reasons mirror the metric outcome labels:
// "gave_up_tool_call" when a tool call is in flight, "gave_up_no_content" when
// there is nothing meaningful to append.
func (p *Proxy) buildContinuationMessage(ctx context.Context, gw *gateway.NenyaGateway, cont *streamContinuation) (map[string]any, string) {
	if cont == nil || cont.capture == nil || cont.capture.exceeded {
		return nil, "gave_up_no_content"
	}

	buffered, err := mcpproxy.BufferStreamResponse(ctx, bytes.NewReader(cont.capture.buf.Bytes()), gw.Logger, "", routing.UpstreamTarget{})
	if err != nil {
		gw.Logger.Warn("stream continuation: failed to parse captured output",
			"err", err)
		return nil, "gave_up_no_content"
	}

	// A tool call without a finish_reason means arguments were cut mid-stream;
	// resuming would silently corrupt the tool call. Give up.
	if len(buffered.ToolCalls) > 0 && buffered.FinishReason == "" {
		return nil, "gave_up_tool_call"
	}

	if buffered.AssistantMessage == nil || !buffered.HasContent {
		return nil, "gave_up_no_content"
	}

	msg := buffered.AssistantMessage
	if !cont.includeReasoning {
		delete(msg, "reasoning_content")
	}
	return msg, ""
}

// appendAssistantMessage appends the partial assistant message to the payload's
// messages slice so the continuation attempt can resume from where it was cut.
func appendAssistantMessage(payload map[string]any, msg map[string]any) {
	msgs, ok := payload["messages"].([]any)
	if !ok {
		return
	}
	payload["messages"] = append(msgs, msg)
}

// writeStreamCutSSE terminates a stream that could not be continued with an
// OpenAI-compatible gateway_error event followed by [DONE]. Used when the cut
// error injection was suppressed because a continuation attempt was possible
// but ultimately given up.
func writeStreamCutSSE(gw *gateway.NenyaGateway, w http.ResponseWriter) {
	writeSSEError(gw, w, http.StatusOK, "upstream stream ended without [DONE]")
}

// streamContinueStatus describes the result of a continuation attempt.
type streamContinueStatus int

const (
	// streamContinueOK means the continuation re-dispatch succeeded and the
	// caller must stream the new action.
	streamContinueOK streamContinueStatus = iota
	// streamContinueGaveUp means the continuation was not possible and the
	// gateway_error terminator has already been written to the client.
	streamContinueGaveUp
)

// isStreamCut reports whether the upstream stream was cut mid-generation:
// content was seen but no finish_reason and no [DONE] marker arrived.
func isStreamCut(cont *streamContinuation, transformingReader *stream.SSETransformingReader, copyErr error) bool {
	if cont == nil || transformingReader == nil || copyErr != nil {
		return false
	}
	return transformingReader.SawContent() &&
		!transformingReader.SawFinishReason() &&
		!transformingReader.SawDone()
}

// tryContinueStream attempts to resume a cut stream by rebuilding the partial
// assistant message from the captured output and re-dispatching the resolved
// continuation target (the same target under same_model_only, or the next
// eligible failover candidate — 345cedc3). On success the new action and the
// resolved target are returned with streamContinueOK; on any give-up path the
// gateway_error terminator is written to the client and
// streamContinueGaveUp is returned.
func (p *Proxy) tryContinueStream(gw *gateway.NenyaGateway, w http.ResponseWriter, r *http.Request, opts streamResponseOpts, target routing.UpstreamTarget, payload map[string]any, cooldownDuration time.Duration, action upstreamAction, cont *streamContinuation, stallR *stallReader, buf *[]byte) (streamContinueStatus, upstreamAction, routing.UpstreamTarget) {
	msg, giveUpReason := p.buildContinuationMessage(r.Context(), gw, cont)
	if giveUpReason != "" {
		gw.Metrics.RecordStreamContinuation(target.Model, target.Provider, giveUpReason)
		p.finishStreamAttempt(gw, action, stallR)
		writeStreamCutSSE(gw, w)
		putStreamBuffer(buf)
		return streamContinueGaveUp, action, target
	}

	appendAssistantMessage(payload, msg)
	// Cross-target resolution (345cedc3): when eligible, the resume
	// dispatches the next eligible failover candidate; the same target
	// remains the fallback when no candidate exists.
	contTarget := target
	contIdx := opts.idx
	contReason := "recovered"
	if cont.crossTarget {
		if candidate, candIdx, ok := resolveCrossTargetContinuation(opts.targets, opts.idx, target); ok {
			contTarget = candidate
			contIdx = candIdx
			contReason = "recovered_cross_target"
		}
	}
	gw.Metrics.RecordStreamContinuation(contTarget.Model, contTarget.Provider, contReason)

	p.finishStreamAttempt(gw, action, stallR)

	// Stream continuation is a re-dispatch of the same logical request; nil
	// keeps per-attempt audit semantics (the chat loop's first attempt
	// already audited this payload).
	newAction := p.prepareAndSend(gw, r, dispatchParams{
		Idx:             contIdx,
		Targets:         opts.targets,
		Target:          contTarget,
		Payload:         payload,
		Cooldown:        cooldownDuration,
		TokenCount:      opts.tokenCount,
		AgentName:       opts.agentName,
		APIKey:          opts.apiKey,
		Streaming:       true,
		SourceFormat:    opts.sourceFormat,
		WindowCompacted: opts.windowCompacted,
		StemRestoreMap:  opts.stemMap,
	})
	if newAction.Kind != actionStream {
		gw.Metrics.RecordStreamContinuation(contTarget.Model, contTarget.Provider, "gave_up_redispatch")
		resolveRedispatchOutcome(gw, contTarget, cooldownDuration, newAction)
		if newAction.Cancel != nil {
			newAction.Cancel()
		}
		if newAction.Resp != nil {
			_ = newAction.Resp.Body.Close()
		}
		// The failed re-dispatch consumed a concurrency slot (when it got as
		// far as an upstream attempt): release it, or the give-up path
		// orphans the slot and its in-flight gauge (AUD-05).
		newAction.ReleaseSlot()
		writeStreamCutSSE(gw, w)
		putStreamBuffer(buf)
		return streamContinueGaveUp, action, contTarget
	}
	return streamContinueOK, newAction, contTarget
}

// resolveRedispatchOutcome resolves the half-open probe slot a continuation
// re-dispatch consumed (NENYA-153), where its outcome is known. Only an action
// that actually performed a round-trip (upstreamAttempted) held a slot: an
// upstream error is charged with the standard status classification, any other
// attempted-but-not-streaming outcome releases the slot, and a guard skip that
// never dispatched is a no-op.
func resolveRedispatchOutcome(gw *gateway.NenyaGateway, target routing.UpstreamTarget, cooldownDuration time.Duration, action upstreamAction) {
	if !action.UpstreamAttempted {
		return
	}
	if action.Kind == actionError && action.Resp != nil {
		// f58d9c89 follow-up: the body is EMPTY here — nothing for
		// ClassifyUpstreamRefusal to diagnose — so this charge cannot skip
		// refusal classes. If a refusal diagnosis ever becomes possible at
		// this site (a richer action payload), route it through the
		// taxonomy before charging.
		gw.AgentState.RecordFailureWithStatus(target, action.Resp.StatusCode, "")
		return
	}
	gw.AgentState.CB.ReleaseHalfOpen(target.CoolKey)
}
