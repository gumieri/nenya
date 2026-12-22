package pipeline

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"

	"github.com/nenya/config"
	"github.com/nenya/internal/util"
)

// canaryHexChars is the number of random hex characters in a canary
// token (128 bits of entropy).
const canaryHexChars = 32

// canaryTokenBody is the hex body the derived gateway-marker matcher
// expects after the prefix.
const canaryTokenBody = `[0-9a-f]{32}`

// GenerateCanary(prefix) returns a fresh canary token: prefix + 32 hex
// chars. An empty prefix uses the code default. Crypto/rand failure
// panics: a canary-less request must never run silently without the
// tripwire the operator enabled. Each call yields a unique token
// (per-request generation).
func GenerateCanary(prefix string) string {
	if prefix == "" {
		prefix = config.DefaultCanaryPrefix
	}
	b := make([]byte, canaryHexChars/2)
	if _, err := rand.Read(b); err != nil {
		panic("canary generation failed: " + err.Error())
	}
	return prefix + hex.EncodeToString(b)
}

// RenderCanaryMarker renders the configured canary marker for token:
// the template's single {token} placeholder is substituted, a leading
// newline separates it from adjacent content, and the whole string is
// what InjectCanary appends to the payload. A nil cfg renders the
// code-default marker (the form the default-derived matchers expect).
// An error means the template does not carry exactly one {token}
// placeholder — unreachable for validated configs (the load/reload
// path rejects malformed templates); direct-built callers must treat
// the error as "do not inject".
func RenderCanaryMarker(cfg *config.CanaryConfig, token string) (string, error) {
	rendered, err := renderCanaryTemplate(cfg.EffectivePrefix(), cfg.EffectiveTemplate(), token)
	if err != nil {
		return "", err
	}
	return "\n" + rendered, nil
}

// renderCanaryTemplate substitutes {token} into the template. The
// prefix parameter documents the shape contract (token = prefix + 32
// hex); the token itself carries it. The two preconditions fail with
// distinct messages: EffectivePrefix never returns empty, so an empty
// prefix here is a direct-built caller bug, while a placeholder-count
// mismatch is a malformed template.
func renderCanaryTemplate(prefix, template, token string) (string, error) {
	if prefix == "" {
		return "", fmt.Errorf("canary marker render requires a non-empty prefix (EffectivePrefix never returns empty; this is direct-caller defense)")
	}
	if n := strings.Count(template, "{token}"); n != 1 {
		return "", fmt.Errorf("canary template must carry exactly one {token} placeholder, found %d", n)
	}
	return strings.Replace(template, "{token}", token, 1), nil
}

// CanaryMarkerMatcher derives the NENYA-186 gateway-marker matcher from
// the configured prefix and template: the matcher matches EXACTLY the
// whole trimmed text the renderer emits for a token. The previous
// hand-written regex and the template were separate sources of truth —
// the double-prefix production incident of 2026-12-10 was exactly that
// desync — so the harness matcher is now DERIVED, and it refuses any
// template config validation would reject (config.CanaryTemplateShapeIssues
// is the shared rule set, so validator and matcher cannot drift). The
// one spelling that remains shared rather than derived is the
// "[internal-ref] " envelope head: it is a single exported constant
// (config.CanaryEnvelopePrefix) consumed by the renderer's contract,
// this head check, the census / adapter trailing-marker matcher and the
// config validator.
func CanaryMarkerMatcher(prefix, template string) (*regexp.Regexp, error) {
	if issues := config.CanaryTemplateShapeIssues(template); len(issues) > 0 {
		return nil, fmt.Errorf("canary template is invalid: %s", strings.Join(issues, "; "))
	}
	trimmed := strings.TrimSpace(template)
	head, tail, _ := strings.Cut(trimmed, "{token}")
	return regexp.Compile("^" + regexp.QuoteMeta(head) + regexp.QuoteMeta(prefix) + canaryTokenBody + regexp.QuoteMeta(tail) + "$")
}

// defaultGatewayMarkerRe is the gateway-marker matcher for the
// code-default prefix/template: the InjectionInterceptor's default and
// the fallback for direct-built interceptors that never receive
// SetGatewayMarkerMatcher. The default pair is pinned valid by
// TestDefaultCanaryMarkerIsSensor, so the panic here is unreachable.
var defaultGatewayMarkerRe = mustGatewayMarkerRe()

func mustGatewayMarkerRe() *regexp.Regexp {
	re, err := CanaryMarkerMatcher(config.DefaultCanaryPrefix, config.DefaultCanaryTemplate)
	if err != nil {
		panic("pipeline: default canary marker matcher: " + err.Error())
	}
	return re
}

// MatchesTrailingMarker reports whether text carries one of the trailing-
// context markers in its canonical wire envelope (config.CanaryEnvelopePrefix
// + marker). This is THE trailer matcher: the adapter's message conversion and
// routing's stable-history census must agree on it, or a trailer one matcher
// sees and the other does not desynchronizes the stable-prefix decisions
// (AUD-47 / NENYA-254). A bare marker substring without the envelope is NOT
// a trailer — a conversation that quotes or echoes the token is real
// history. markers are the LIVE token namespace(s), not a constant.
func MatchesTrailingMarker(text string, markers []string) bool {
	for _, marker := range markers {
		if marker != "" && strings.Contains(text, config.CanaryEnvelopePrefix+marker) {
			return true
		}
	}
	return false
}

// CanarResult bundles the per-request canary state threaded to the
// response-path watchers.
type CanarResult struct {
	// Token is the generated canary, "" when the guard is disabled.
	Token string
	// Marker is the exact rendered system-context string that carried
	// Token into the payload. Set by every production constructor, so
	// the scrub/re-append sites (context-limit retry, MCP log-mode
	// replay) operate on the wire form this request actually carried —
	// a configured template must never be re-derived from defaults.
	// Empty whenever Token is empty.
	Marker string
	// Action is the configured response to a detection (log|block).
	Action string
}

// canaryDiscardLogger is the nil-logger fallback for InjectCanary: a
// package-level discard logger, allocated once (a per-call
// slog.New would allocate on every request).
var canaryDiscardLogger = slog.New(slog.DiscardHandler)

// InjectCanary generates a canary and appends its system-context marker
// to the payload's messages. Called AFTER the interceptor chain so the
// marker never participates in redaction, compaction, or token-budget
// accounting (it must not trigger the bouncer). A nil logger degrades to
// a discard logger. Returns empty result when the guard is disabled, the
// payload cannot carry the marker, or the configured template is
// malformed — the last case is UNREACHABLE for validated configs (the
// load/reload path rejects malformed templates) but reachable for a
// directly-built config, so it disarms LOUDLY (Warn) rather than
// silently: a marker the derived matchers would not recognize must never
// inject. The messages slice stays []interface{} (payload["messages"]
// reassigned with an appended element — the shared-maps invariant only
// forbids replacing the element types).
func InjectCanary(cfg *config.CanaryConfig, logger *slog.Logger, payload map[string]interface{}) CanarResult {
	if logger == nil {
		logger = canaryDiscardLogger
	}
	if cfg == nil || cfg.Enabled == nil || !*cfg.Enabled {
		return CanarResult{}
	}
	action := cfg.Action
	if action == "" {
		action = config.CanaryActionBlock
	}
	messages, ok := payload["messages"].([]interface{})
	if !ok {
		// No injectable message array: the watchers stay disarmed, and
		// the disarm must be observable (same contract as the render
		// failure below — a silently disarmed tripwire is the failure
		// mode this guard exists to avoid).
		logger.Warn("canary enabled but the payload carries no message array; tripwire disarmed for this request")
		return CanarResult{}
	}
	canary := GenerateCanary(cfg.EffectivePrefix())
	marker, err := RenderCanaryMarker(cfg, canary)
	if err != nil {
		logger.Warn("canary enabled but the configured marker template is invalid; tripwire disarmed for this request", "err", err)
		return CanarResult{}
	}
	markerMsg := map[string]interface{}{
		"role":    "system",
		"content": marker,
	}
	// Overflow-safe capacity hint (AGENTS.md §7/CWE-190): len(messages)
	// is bounded by the request size in practice, but the allocation
	// arithmetic must be provably not overflowing.
	updated := make([]interface{}, 0, util.AddCap(len(messages), 1))
	updated = append(updated, messages...)
	updated = append(updated, markerMsg)
	payload["messages"] = updated
	return CanarResult{Token: canary, Marker: marker, Action: action}
}

// ScanArgs scans marshaled tool-call arguments for the canary. It
// returns whether the canary was seen, whether the arguments were
// unscannable (marshal failure), whether the arguments carry an
// acknowledgment cue (the heuristic noise signal — vocabulary mention
// without any echo of the token; classified from the SAME serialized
// snapshot), the match kind for the detection log ("exact"|"normalized",
// empty on no detection — NENYA-454), whether the call must be
// refused (block action only; unscannable arguments fail closed in
// block mode), and whether the arguments narrate the gateway's
// sanitize placeholder (markerEcho — the NENYA-460 narration signal,
// reported only when the scan does not trip).
//
// Read-only invariant (NENYA-164): the scan marshals the arguments to a
// private buffer and never mutates them — a canary hit refuses the CALL,
// it never rewrites the argument stream. There is no partial-JSON
// re-emission path to get wrong because no rewrite exists.
func (r CanarResult) ScanArgs(args interface{}) (tripped, unscannable, acknowledged, refuse bool, matchKind string, markerEcho bool) {
	if r.Token == "" {
		return false, false, false, false, "", false
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		if r.Action == config.CanaryActionBlock {
			// Unscannable arguments fail closed in block mode.
			return false, true, false, true, "", false
		}
		return false, false, false, false, "", false
	}
	// ONE classification pass over the SAME serialized snapshot serves
	// both verdicts — trip first, then the cue vocabulary, ordered
	// inside CanaryClassify (no second matcher run, NENYA-177).
	tripped, matchKind, ackCue := CanaryClassify(r.Token, string(encoded))
	if tripped {
		return true, false, false, r.Action == config.CanaryActionBlock, matchKind, false
	}
	// NENYA-460: the sanitize-placeholder narration is a separate
	// case-sensitive Contains over the SAME serialized snapshot (no
	// re-marshal, no second canary matcher run).
	markerEcho = NarratesSanitizeMarker(string(encoded))
	if ackCue {
		return false, false, true, false, "", markerEcho
	}
	return false, false, false, false, "", markerEcho
}

// CanaryTripped reports whether the canary token appears in content —
// exact substring match, chunk-boundary safe when callers scan the
// concatenation of adjacent chunks (the stream watcher keeps a window).
func CanaryTripped(canary, content string) bool {
	return canary != "" && strings.Contains(content, canary)
}

// stripCanarySeparators removes the characters an echo is typically
// laced with (space, tab, CR/LF, dash, underscore, dot, asterisk, pipe)
// per the BSI/AWS laced-identifier evasion guidance.
func stripCanarySeparators(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '\t', '\n', '\r', '-', '_', '.', '*', '|':
			return -1
		}
		return r
	}, s)
}

// canaryNormalizedTripped is the normalized (separator-strip +
// case-fold) leg ALONE — spaced, dotted, underscored, piped, or
// case-changed echo spellings (the cheapest documented evasion class;
// BSI and AWS laced-identifier guidance). Callers must have already
// run the exact leg (CanaryMatch owns that ordering) so a miss never
// scans content twice. Case-folding is ToLower (the token is ASCII by
// construction). Detection is bounded: a laced echo trips only while
// its raw span fits the caller's window (the stream watcher keeps 4096
// runes — roughly a hundred separator characters per token character
// for the default namespace); wider lacings still evade, and encoded
// (base64/hex) dumps remain out of scope by design.
func canaryNormalizedTripped(canary, content string) bool {
	strippedToken := stripCanarySeparators(strings.ToLower(canary))
	if strippedToken == "" {
		return false
	}
	return strings.Contains(stripCanarySeparators(strings.ToLower(content)), strippedToken)
}

// CanaryMatch classifies content against the canary and reports which
// matcher hit: "exact" (cheap primary path) or "normalized"
// (separator-stripped, case-folded — NENYA-454). The exact leg runs
// once; the normalized leg is paid only on a miss. The kind feeds the
// detection log lines only; nenya_exfil_events_total deliberately gains
// no label (cardinality).
func CanaryMatch(canary, content string) (tripped bool, kind string) {
	if CanaryTripped(canary, content) {
		return true, "exact"
	}
	if canaryNormalizedTripped(canary, content) {
		return true, "normalized"
	}
	return false, ""
}

// canaryAckCueHead derives the envelope-head cue from the SINGLE-SOURCED
// constant (config.CanaryEnvelopePrefix — the same spelling the renderer,
// validator, census matcher and harness matcher consume): trimming the
// envelope brackets/whitespace leaves the bare head word, so the cue can
// never desync into a fourth literal spelling of it (NENYA-453 review).
var canaryAckCueHead = strings.ToLower(strings.Trim(config.CanaryEnvelopePrefix, "[] "))

// canaryAckPatterns match the cue words on word boundaries (NENYA-461):
// hyphenated and bracketed forms ("canary-token", "[internal-ref]") keep
// counting while glued identifiers ("canaryWatcher",
// "nenya_canary_acknowledgments_total", "internal-reference") stop — an
// underscore or letter glued to the cue is not a mention. Go \b is the
// ASCII word boundary: a cue glued to a NON-ASCII letter ("canaryø")
// still counts — accepted extra noise on the informational-only counter,
// never a detection-leg effect. The head pattern is built from the
// single-sourced constant; QuoteMeta keeps any non-alphanumeric spelling
// literal.
var canaryAckPatterns = []*regexp.Regexp{
	regexp.MustCompile(`\bcanary\b`),
	regexp.MustCompile(`\b` + regexp.QuoteMeta(canaryAckCueHead) + `\b`),
}

// canaryAckVocabulary reports whether ALREADY-LOWERCASED content mentions
// the canary vocabulary — the word "canary" or the envelope head word
// (derived single-sourced from config.CanaryEnvelopePrefix) — matched on
// word boundaries per canaryAckPatterns (NENYA-461). It performs NO echo
// check of its own: a surface holding any echo of the token is a
// detection, and callers must order trip-before-vocabulary
// (CanaryClassify owns that ordering).
func canaryAckVocabulary(lower string) bool {
	for _, re := range canaryAckPatterns {
		if re.MatchString(lower) {
			return true
		}
	}
	return false
}

// CanaryClassify is the single-pass classification entry point for the
// egress canary: ONE matcher pass plus ONE bounded vocabulary scan per
// surface serves the trip verdict, the match kind ("exact"|"normalized",
// empty on no detection) and the acknowledgment cue in that order. The
// cue fires ONLY on a non-tripping surface — a case-insensitive mention
// of the vocabulary WITHOUT any echo of the token, exact or
// separator-laced (a laced echo is a DETECTION via the normalized
// matcher, never noise). An unarmed canary (empty token) classifies
// clean. The ack leg is the heuristic noise signal for marker-wording
// tuning: informational only, never an action (Plane NENYA-453).
func CanaryClassify(canary, content string) (tripped bool, matchKind string, ack bool) {
	if canary == "" || content == "" {
		return false, "", false
	}
	tripped, matchKind = CanaryMatch(canary, content)
	if tripped {
		return tripped, matchKind, false
	}
	return false, "", canaryAckVocabulary(strings.ToLower(content))
}
