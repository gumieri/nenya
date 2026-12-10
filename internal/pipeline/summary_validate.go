package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/nenya/internal/infra"
)

// This file validates LOCALLY GENERATED summary text (NENYA-148 companion,
// Gateway Hardening II 06d4cf8a): an engine summary is unvalidated model
// output, and a TRUNCATED or malformed one must never replace conversation
// history. The validator checks structural shape/termination/truncation
// signals only — content quality is the summary-fidelity judgment's domain
// (window.go applyFidelityGate), transport failure is the engine chain's
// own retry domain. The wrapper adds a bounded retry around the engine call
// and a structured terminal so every call site can fail closed.

// Closed set of validation failure reasons (metric/log labels).
const (
	// SummaryInvalidBlank: the output carries no content.
	SummaryInvalidBlank = "blank"
	// SummaryInvalidUnterminatedFence: an odd number of code-fence lines —
	// the summary was cut inside a fenced block, and re-inserted it would
	// swallow the rest of the conversation into "code".
	SummaryInvalidUnterminatedFence = "unterminated_code_fence"
	// SummaryInvalidFullyWrapped: the entire output is one code-fence block
	// — the engine wrapped the summary instead of writing it (upstream
	// #59059's "wrapped" signature).
	SummaryInvalidFullyWrapped = "fully_fenced"
	// SummaryInvalidUnterminatedTail: the final line is long prose without
	// terminal punctuation — the max-tokens truncation signature. Short
	// unpunctuated tails are style, not truncation, and stay valid.
	SummaryInvalidUnterminatedTail = "unterminated_tail"
)

// SummaryInvalid reports a failed summary validation with the closed-set
// Reason label.
type SummaryInvalid struct {
	Reason string
}

// Error implements error.
func (e *SummaryInvalid) Error() string {
	return "summary validation failed: " + e.Reason
}

// SummaryValidationError is the structured terminal of the bounded retry:
// every attempt produced invalid output. Call sites fail closed on it.
// Transport errors pass through untouched and are NOT this type — a
// transport failure returns the chain's raw error, so errors.As against
// this type classifies validation exhaustion only.
type SummaryValidationError struct {
	Site     string
	Reason   string
	Attempts int
}

// Error implements error.
func (e *SummaryValidationError) Error() string {
	return fmt.Sprintf("summary validation failed after %d attempt(s): %s", e.Attempts, e.Reason)
}

// fenceLineRe-style helpers live below as plain functions: fences are
// recognized by a trimmed "```" prefix (open or close share the form).

// ValidateEngineSummary checks the structural shape/termination/truncation
// signals of an engine summary. nil means the output is shippable; a
// *SummaryInvalid carries the closed-set reason. The checks are deliberately
// conservative: only signatures that (a) prove the text was cut or wrapped
// and (b) corrupt the re-inserted conversation are hard failures.
func ValidateEngineSummary(summary string) error {
	return validateEngineSummary(summary, false)
}

// validateEngineSummary is ValidateEngineSummary with the site-scoped knobs:
// allowFullyFenced exempts the fully-wrapped check for contracts whose
// legitimate output IS one code block (the bouncer's redaction rewrite
// preserves structure, so a payload that was one code block redacts to
// exactly one — rejecting it would fail-closed the IDE-shaped requests the
// proxy serves).
func validateEngineSummary(summary string, allowFullyFenced bool) error {
	if strings.TrimSpace(summary) == "" {
		return &SummaryInvalid{Reason: SummaryInvalidBlank}
	}
	lines := splitNonBlankLines(summary)
	fences := 0
	for _, line := range lines {
		if isFenceLine(line) {
			fences++
		}
	}
	if fences%2 != 0 {
		return &SummaryInvalid{Reason: SummaryInvalidUnterminatedFence}
	}
	if fences == 2 && !allowFullyFenced && isFenceLine(lines[0]) && isFenceLine(lines[len(lines)-1]) {
		// Exactly one head+tail fence pair with nothing outside it: the
		// engine wrapped the whole summary instead of writing it.
		return &SummaryInvalid{Reason: SummaryInvalidFullyWrapped}
	}
	if reason := tailTermination(lines[len(lines)-1]); reason != "" {
		return &SummaryInvalid{Reason: reason}
	}
	return nil
}

// tailTermination classifies the summary's final line: "" when the output
// ends at a natural boundary (closing fence, list item, heading, table row,
// indented continuation, punctuation, or a short unpunctuated fragment),
// unterminated_tail when a long prose line stops without any terminal
// punctuation.
func tailTermination(last string) string {
	if isFenceLine(last) || listItemRe.MatchString(last) ||
		isIndentedLine(last) ||
		strings.HasPrefix(strings.TrimSpace(last), "#") ||
		strings.HasPrefix(strings.TrimSpace(last), "|") {
		return ""
	}
	runes := len([]rune(strings.TrimSpace(last)))
	if runes <= 40 {
		return ""
	}
	switch runesEnding(last) {
	case '.', '!', '?', ':', ';', '…', ')', ']', '”', '’', '»', '"', '\'', '-', '—',
		// CJK sentence terminators and closing brackets: qwen2.5-coder and
		// the other multilingual engines summarize in the conversation's
		// language; a systematic CJK locale would otherwise fail-closed
		// every oversized request.
		'。', '！', '？', '；', '：', '」', '』':
		return ""
	}
	return SummaryInvalidUnterminatedTail
}

// runesEnding returns the final rune of a trimmed string, or 0 when empty.
// TrimSpace (not just blank spaces): a CRLF-terminated line must not read
// its terminator as '\r' and flag unterminated_tail.
func runesEnding(s string) rune {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	r := []rune(s)
	return r[len(r)-1]
}

// isFenceLine reports whether the line opens or closes a code fence.
func isFenceLine(line string) bool {
	return strings.HasPrefix(strings.TrimSpace(line), "```")
}

// splitNonBlankLines returns the summary's non-blank lines.
func splitNonBlankLines(summary string) []string {
	raw := strings.Split(summary, "\n")
	lines := make([]string, 0, len(raw))
	for _, line := range raw {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "")
	}
	return lines
}

// SummaryEngineCall groups the bounded-retry wrapper's inputs: the metric
// Site label, the validation policy, the per-attempt engine invocation, and
// the observability sinks.
type SummaryEngineCall struct {
	// Site is the closed-set metric label: "bouncer", "window", or
	// "context_limit".
	Site string
	// SkipValidation disables the validator (operator opt-out): a single
	// unvalidated passthrough call, no outcome metrics.
	SkipValidation bool
	// AllowFullyFenced exempts the fully-wrapped check (validateEngineSummary
	// doc): set for contracts whose legitimate output IS one code block —
	// the bouncer's redaction rewrite preserves structure.
	AllowFullyFenced bool
	// Attempts is the total engine invocations on invalid output; values
	// below 1 clamp to 1. Transport errors are never retried here.
	Attempts int
	// Call performs one engine attempt. The attempt number (1-based) is
	// informational.
	Call func(ctx context.Context, attempt int) (string, error)
	// Logger receives the per-attempt and terminal warnings; nil skips them.
	Logger *slog.Logger
	// Metrics records the outcome ledger; nil skips recording.
	Metrics *infra.Metrics
}

// SummarizeValidated runs the engine call with bounded validation retries:
// an output failing ValidateEngineSummary is retried until the attempt
// budget is exhausted, then terminated with *SummaryValidationError. A
// transport error from Call passes through untouched (the engine chain has
// its own retry/failover semantics; re-calling it here would double-retry).
//
// Outcome ledger (nenya_summary_validation_total{site, outcome}): every
// invalid attempt counts invalid_retry, a success after a retry counts
// valid_retry, a first-attempt success counts valid, and exhaustion counts
// invalid_terminal exactly once.
func SummarizeValidated(ctx context.Context, c SummaryEngineCall) (string, error) {
	if c.SkipValidation {
		return c.Call(ctx, 1)
	}
	attempts := c.Attempts
	if attempts < 1 {
		attempts = 1
	}
	retried := false
	var last *SummaryInvalid
	for attempt := 1; attempt <= attempts; attempt++ {
		out, err := c.Call(ctx, attempt)
		if err != nil {
			return "", err
		}
		verr := validateEngineSummary(out, c.AllowFullyFenced)
		if verr == nil {
			if retried {
				c.record("valid_retry")
			} else {
				c.record("valid")
			}
			return out, nil
		}
		var invalid *SummaryInvalid
		if !errors.As(verr, &invalid) {
			// Defensive: a foreign error from the validator is terminal.
			return "", verr
		}
		last = invalid
		if attempt < attempts {
			c.record("invalid_retry")
			if c.Logger != nil {
				c.Logger.Warn("summary validation failed; retrying",
					"site", c.Site, "reason", invalid.Reason, "attempt", attempt, "attempts", attempts)
			}
			retried = true
			continue
		}
	}
	c.record("invalid_terminal")
	if c.Logger != nil {
		c.Logger.Warn("summary validation exhausted retries",
			"site", c.Site, "reason", last.Reason, "attempts", attempts)
	}
	return "", &SummaryValidationError{Site: c.Site, Reason: last.Reason, Attempts: attempts}
}

// record writes one outcome ledger entry; nil sinks are skipped.
func (c SummaryEngineCall) record(outcome string) {
	c.Metrics.RecordSummaryValidation(c.Site, outcome)
}
