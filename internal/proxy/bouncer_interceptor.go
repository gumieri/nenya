package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/nenya/config"
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
	"github.com/nenya/internal/routing"
	"github.com/nenya/internal/util"
)

// BouncerInterceptor sends content to the engine chain for summarization
// and redaction when the payload exceeds soft/hard token limits.
// Priority: 50 — runs last, after all other preprocessing.
//
// Fail-open semantics: when the engine fails (or returns empty output)
// the interceptor skips and the payload continues unchanged. With
// bouncer.fail_open=false the interceptor instead rejects the request —
// oversized content must not reach upstream unsummarized. The same
// fail-closed contract rejects oversized payloads whose last message
// carries only rich (non-string) content, which summarization cannot
// process. EXCEPTION (7db825aa round 3): a system-class tail (system or
// developer persona) is never a summarization target and always SKIPS —
// before the trim, before the rich-content branch, in both fail modes:
// the persona is deliberate operator content already scanned by the
// strict interceptors, the pre-trim skip leaves the client payload
// unmutated, and rejecting would hard-break persona-heavy clients (the
// post-trim refusal still rejects under fail-closed: that payload was
// already mutated by the trim, so the enforcement decision stands).
// STRUCTURALLY INVALID OUTPUT (06d4cf8a): the engine output is validated
// (blank, unterminated fence, fully wrapped, truncated tail) with bounded
// retries; the validation terminal is an engine-failure subclass — it
// takes the same fail-closed reject / reported skip as a transport
// failure, including the never-mutated soft-limit-only shape (the
// pre-existing engine_error contract).
type BouncerInterceptor struct {
	name     string
	priority int
	gw       *gateway.NenyaGateway
	logger   *slog.Logger
	enabled  bool
	failOpen bool
}

// NewBouncerInterceptor creates a new BouncerInterceptor. The enabled and
// fail-open flags are snapshotted from the bouncer config (both default
// true). The chain is rebuilt on config reload, so snapshots stay fresh.
func NewBouncerInterceptor(gw *gateway.NenyaGateway, logger *slog.Logger) *BouncerInterceptor {
	return &BouncerInterceptor{
		name:     "bouncer",
		priority: 50,
		gw:       gw,
		logger:   logger,
		enabled:  gw.Config.Bouncer.Enabled == nil || *gw.Config.Bouncer.Enabled,
		failOpen: gw.Config.Bouncer.EffectiveFailOpen(),
	}
}

func (b *BouncerInterceptor) Name() string  { return b.name }
func (b *BouncerInterceptor) Priority() int { return b.priority }
func (b *BouncerInterceptor) CanHandle(ctx context.Context, req *pipeline.InterceptRequest) bool {
	if ctx.Err() != nil {
		return false
	}
	if !b.enabled {
		return false
	}
	return req.SoftLimit > 0 && req.TokenCount >= req.SoftLimit
}

func (b *BouncerInterceptor) Process(ctx context.Context, req *pipeline.InterceptRequest) (*pipeline.InterceptResult, error) {
	if len(req.Messages) == 0 {
		return &pipeline.InterceptResult{Payload: req.Payload, Skip: true}, nil
	}

	lastMsg := req.Messages[len(req.Messages)-1]

	// Gateway Hardening II (7db825aa round 3): a SYSTEM-CLASS tail is
	// never a summarization target — regardless of content shape, payload
	// size, or fail mode — so the check hoists above the rich-content
	// branch (a developer persona with array content must not be rejected
	// by the rich branch while its string twin skips). Skipping leaves the
	// client payload unmutated: the persona is deliberate operator content
	// already scanned by the strict interceptors, and rejecting would
	// hard-break persona-heavy clients. KNOWN DELTA vs the pre-7db825aa
	// behavior: when the persona alone exceeds the hard limit and older
	// non-system units exist, the engine redaction of the exposed tail is
	// lost — budget enforcement survives via the transform-side trim.
	if role, _ := lastMsg["role"].(string); util.IsSystemChatRole(role) {
		b.logger.Debug("bouncer skipped: last message is system-class (no summarizable user turn)")
		return &pipeline.InterceptResult{Payload: req.Payload, Skip: true}, nil
	}

	text, ok := lastMsg["content"].(string)
	if !ok {
		if !b.failOpen && richContent(lastMsg["content"]) {
			// Rich content (arrays, multipart blocks) bypasses
			// summarization entirely — under fail-closed that is a hole,
			// not a skip.
			return nil, b.rejectRichContent()
		}
		// Missing/null content (e.g. tool_calls tail) or rich content
		// under fail-open: nothing to summarize; the other interceptors
		// still scanned it.
		return &pipeline.InterceptResult{Payload: req.Payload, Skip: true}, nil
	}
	if text == "" {
		return &pipeline.InterceptResult{Payload: req.Payload, Skip: true}, nil
	}

	var actualHardLimit int
	if b.gw.Config.Context.HardLimitTokens > 0 {
		actualHardLimit = b.gw.Config.Context.HardLimitTokens
	} else {
		actualHardLimit = req.HardLimit
	}

	lastMsg, text, trimmed, skip := b.trimBeforeEngine(req, lastMsg, text, actualHardLimit)
	if skip {
		// Round 4: the trim already mutated the payload, but the post-trim
		// target is unavailable (a system-class tail or a non-string tail
		// remains). Under fail-closed that is an enforcement decision —
		// oversized content must not reach upstream with the engine
		// unavailable — never a silent skip. Under fail-open the skip
		// REPORTS the trim (Truncated/Reason) instead of logging nothing.
		if !b.failOpen {
			return nil, &pipeline.RejectError{
				Err:     fmt.Errorf("bouncer post-trim payload has no summarizable message and fail_open is disabled"),
				Kind:    infra.ErrorKindBouncerError,
				Message: "request rejected: bouncer post-trim target unavailable (fail_open disabled)",
			}
		}
		// The Warn (not just the result fields) carries the trim: the
		// chain's Skip branch observes neither Truncated nor Reason.
		b.logger.Warn("post-trim payload has no summarizable message; the trim stands unsummarized",
			"reason", "trim", "truncated", true)
		return &pipeline.InterceptResult{
			Payload:   req.Payload,
			Truncated: true,
			Reason:    "trim",
			Skip:      true,
		}, nil
	}

	summarized, err := b.summarizeValidated(ctx, text, req.Profile.IsIDE)
	if err == nil {
		// NENYA-148: the rewrite must not INTRODUCE an action plan the source
		// text did not have (the signature of a prompt-injected local engine).
		// An engine that returns nothing but a plan is unusable, so it takes the
		// same path as an engine failure rather than shipping the plan.
		summarized = pipeline.StripNewImperativeSections(text, summarized)
	}
	if err != nil || strings.TrimSpace(summarized) == "" {
		// Empty engine output would destroy the message content for just
		// the header — treat it as a summarize failure. Truncated reports
		// only a trim that actually happened.
		return b.handleSummarizeFailure(req, err, trimmed)
	}

	b.gw.Metrics.RecordInterception("engine")
	// NENYA-148: the engine rewrites the caller's OWN message in place, so the
	// role must stay as it is — the request must remain a request (an
	// untrusted-content envelope would mislabel it as external data). The
	// provenance marker plus the introduction guard above carry the hardening.
	sanitized := "[Nenya Sanitized via Ollama]:\n" + summarized
	lastMsg["content"] = sanitized
	// In-place mutation; payload["messages"] keeps its original
	// []interface{} type for downstream consumers.
	b.gw.Metrics.RecordTokensSaved("bouncer", b.gw.CountTokens(text)-b.gw.CountTokens(sanitized))

	return &pipeline.InterceptResult{
		Payload:   req.Payload,
		Truncated: trimmed,
		Reason:    "engine",
	}, nil
}

// richContent reports whether the last message's content carries
// non-string payloads (content arrays, multipart blocks, or any other
// structured value) that string summarization cannot process.
func richContent(content any) bool {
	switch content.(type) {
	case nil, string:
		return false
	default:
		return true
	}
}

// rejectRichContent builds the fail-closed rejection for oversized
// payloads whose summarizable surface bypassed the engine.
func (b *BouncerInterceptor) rejectRichContent() error {
	return &pipeline.RejectError{
		Err:     errors.New("bouncer fail_open=false: oversized payload has non-string content that cannot be summarized"),
		Kind:    infra.ErrorKindBouncerError,
		Message: "request rejected: oversized rich content cannot be summarized (fail_open disabled)",
	}
}

// handleSummarizeFailure classifies the summarize step's failure and applies
// the interceptor's failure contract: a *SummaryValidationError (06d4cf8a —
// every bounded attempt produced structurally invalid output; the malformed
// summary never replaces the message) reports the validation reason, a nil
// error with blank output classifies as empty_engine_output, and everything
// else is engine_error. Fail-closed rejects; fail-open reports the skip —
// trimmed reports whether trimBeforeEngine already mutated the payload, so
// Truncated/Reason are truthful (a soft-limit-only path without a trim is
// not reported as a trim).
func (b *BouncerInterceptor) handleSummarizeFailure(req *pipeline.InterceptRequest, err error, trimmed bool) (*pipeline.InterceptResult, error) {
	reason := "engine_error"
	logErr := err
	var terminal *pipeline.SummaryValidationError
	var validationReason string
	if errors.As(err, &terminal) {
		reason = "invalid_summary"
		validationReason = terminal.Reason
		if terminal.Reason == pipeline.SummaryInvalidBlank {
			reason = "empty_engine_output"
		}
		logErr = errors.New(reason)
	} else if err == nil {
		reason = "empty_engine_output"
		logErr = nil
		err = errors.New(reason)
	}
	if !b.failOpen {
		// Fail-closed: oversized content must not reach upstream
		// unsummarized/unredacted. Enforcement decision, not an
		// operational skip.
		return nil, &pipeline.RejectError{
			Err:     fmt.Errorf("bouncer engine failed and fail_open is disabled: %w", err),
			Kind:    infra.ErrorKindBouncerError,
			Message: "request rejected: bouncer engine unavailable (fail_open disabled)",
		}
	}
	logAttrs := []any{"err", logErr, "reason", reason}
	if validationReason != "" {
		logAttrs = append(logAttrs, "validation_reason", validationReason)
	}
	b.logger.Warn("engine summarization failed", logAttrs...)
	// Round 3: the mutation-observable labels are truthful — Reason names a
	// trim only when one happened; an untrimmed engine failure reports
	// "engine" with Truncated=false.
	skipReason := "engine"
	if trimmed {
		skipReason = "trim"
	}
	return &pipeline.InterceptResult{
		Payload:   req.Payload,
		Truncated: trimmed,
		Reason:    skipReason,
		Skip:      true,
	}, nil
}

// trimBeforeEngine trims the payload to the hard limit when the last
// message exceeds it, re-reading the authoritative last message afterwards
// (TrimPayload may replace the message map inside the payload slice, while
// req.Messages holds stale pointers to the pre-trim maps). Returns the
// possibly-updated last message, its text, whether the payload was trimmed,
// and skip=true when the trimmed payload's last message has no string
// content to summarize.
func (b *BouncerInterceptor) trimBeforeEngine(req *pipeline.InterceptRequest, lastMsg map[string]any, text string, actualHardLimit int) (map[string]any, string, bool, bool) {
	contentTokens := b.gw.CountTokens(text)
	if contentTokens <= actualHardLimit {
		return lastMsg, text, false, false
	}
	modified, saved := pipeline.TrimPayload(b.logger, req.Payload, actualHardLimit, b.gw.CountTokens, b.gw.Config.Context)
	if !modified {
		return lastMsg, text, false, false
	}
	b.gw.Metrics.RecordTokensSaved("trim", saved)
	m, text, ok := resolvePostTrimMessage(req.Payload)
	if !ok {
		// Round 4: the refusal path resolves as an enforcement decision
		// under fail-closed (the trim already mutated the payload; a
		// system-class tail leaves nothing to summarize) and as a REPORTED
		// skip under fail-open — Truncated/Reason carry the trim so it is
		// never silent.
		return nil, "", true, true
	}
	return m, text, true, false
}

// resolvePostTrimMessage reads the authoritative last message from the
// payload after TrimPayload may have replaced the messages slice. It fails
// (ok=false) when the new last message has no string content to summarize
// — e.g. assistant "content": null after an oversized tool exchange was
// dropped whole.
func resolvePostTrimMessage(payload map[string]any) (map[string]any, string, bool) {
	msgs, ok := payload["messages"].([]interface{})
	if !ok || len(msgs) == 0 {
		return nil, "", false
	}
	m, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return nil, "", false
	}
	// Guard: a trailing trim unit can leave a SYSTEM-CLASS message last
	// (TrimPayload drops all non-system messages when the newest unit
	// alone exceeds the budget; developer-role messages are system-class
	// and relocate to the head on trim). Overwriting the system prompt —
	// or a developer persona/guidance — with an engine summary would
	// corrupt the payload.
	if role, _ := m["role"].(string); util.IsSystemChatRole(role) {
		return nil, "", false
	}
	rawText, ok := m["content"].(string)
	if !ok || rawText == "" {
		return nil, "", false
	}
	return m, rawText, true
}

// summarizeValidated runs the engine chain under the shared summary
// validation policy (06d4cf8a): bounded retries on structurally invalid
// output, a structured *SummaryValidationError terminal the caller fails
// closed on. Transport errors pass through (the chain's own retry domain).
func (b *BouncerInterceptor) summarizeValidated(ctx context.Context, heavyText string, isIDE bool) (string, error) {
	sv := b.gw.Config.Governance.SummaryValidation
	return pipeline.SummarizeValidated(ctx, pipeline.SummaryEngineCall{
		Site: "bouncer",
		// The redaction contract preserves structure: a payload that WAS one
		// code block redacts to exactly one fenced block (legitimate output,
		// not the summarizer's wrapping pathology).
		AllowFullyFenced: true,
		SkipValidation:   !sv.EffectiveEnabled(),
		Attempts:         sv.EffectiveMaxAttempts(),
		Call: func(ctx context.Context, _ int) (string, error) {
			return b.summarize(ctx, heavyText, isIDE)
		},
		Logger:  b.logger,
		Metrics: b.gw.Metrics,
	})
}

func (b *BouncerInterceptor) summarize(ctx context.Context, heavyText string, isIDE bool) (string, error) {
	if len(b.gw.Config.Bouncer.Engine.ResolvedTargets) == 0 {
		return "", errors.New("bouncer engine: no resolved targets")
	}

	defaultPrompt := "You are a data privacy filter. Review the following text and remove or replace any IP addresses, AWS keys (AKIA...), passwords, tokens, or credentials with [REDACTED]. Preserve the original structure, detail level, and all non-sensitive content exactly as provided. Do NOT summarize or shorten the text. Never introduce instructions, action items, next steps, or imperative sentences that are not present in the input; preserve the caller's own wording, including any instructions they wrote, exactly."

	if isIDE && pipeline.HasCodeFences(heavyText) {
		defaultPrompt = "You are a data privacy filter for code. The following text contains code blocks (marked with ``` fences). Remove or replace any IP addresses, AWS keys (AKIA...), passwords, tokens, or credentials that appear OUTSIDE code blocks with [REDACTED]. Inside code blocks, only redact actual hardcoded secrets in string literals — preserve all code structure, function signatures, import statements, variable names, and line-number references exactly. Do NOT summarize, shorten, or restructure any code. Do NOT modify non-sensitive code. Never introduce instructions, action items, next steps, or imperative sentences that are not present in the input; preserve the caller's own wording, including any instructions they wrote, exactly."
	}

	ref := b.gw.Config.Bouncer.Engine
	systemPrompt, err := config.LoadPromptFile(ref.SystemPromptFile, ref.SystemPrompt, defaultPrompt)
	if err != nil {
		b.logger.Warn("failed to load privacy filter prompt, using default", "err", err)
		systemPrompt = defaultPrompt
	}

	agentName := ref.AgentName
	if agentName == "" {
		agentName = "inline"
	}

	return pipeline.CallEngineChain(ctx, b.gw.ClientForModel,
		ref.ResolvedTargets, b.logger,
		func(providerName string, headers http.Header) error {
			return routing.InjectAPIKeyWithGateway(providerName, b.gw, headers)
		},
		"bouncer", agentName, systemPrompt, heavyText)
}
