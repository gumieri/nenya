package stream

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/nenya/internal/pipeline"
)

var ErrStreamBlocked = errors.New("stream blocked by execution policy")

// ErrExfilBlocked is a stream terminated by the URL egress guard
// (wraps ErrStreamBlocked so generic block handling still matches).
var ErrExfilBlocked = fmt.Errorf("stream blocked by data-exfiltration policy: %w", ErrStreamBlocked)

// ErrCanaryDetected is a stream terminated by the canary tripwire
// (wraps ErrStreamBlocked so generic block handling still matches).
var ErrCanaryDetected = fmt.Errorf("stream blocked: canary token detected in output: %w", ErrStreamBlocked)

type FilterAction int

const (
	ActionPass FilterAction = iota
	ActionRedact
	ActionBlock
)

type StreamFilter struct {
	secretPatterns []*regexp.Regexp
	blockPatterns  []*regexp.Regexp
	redactLabel    string
	window         []rune
	windowSize     int
	windowLen      int
	blocked        bool
	blockReason    string
}

func NewStreamFilter(secretPatterns, blockPatterns []*regexp.Regexp, redactLabel string, windowSize int) *StreamFilter {
	if windowSize <= 0 {
		windowSize = 4096
	}
	return &StreamFilter{
		secretPatterns: secretPatterns,
		blockPatterns:  blockPatterns,
		redactLabel:    redactLabel,
		window:         make([]rune, 0, windowSize),
		windowSize:     windowSize,
	}
}

func (f *StreamFilter) FilterContent(content string) (string, FilterAction, string) {
	if f.blocked {
		return content, ActionBlock, f.blockReason
	}

	if len(content) == 0 {
		return content, ActionPass, ""
	}

	if action, reason := f.checkBlockPatterns(content); action != ActionPass {
		return content, action, reason
	}

	f.appendToWindow(content)
	// Capture the window AFTER appending so straddling matches span the
	// prior window plus this chunk; the chunk's byte offset inside the
	// window is the difference (negative when the chunk exceeded the
	// window: windowStr is then a suffix of the chunk, which is the
	// correct offset mapping).
	windowStr := string(f.window)
	// Negative when the chunk exceeded the window (suffix window): the
	// value is the true chunk offset of the window start and must not be
	// clamped — span-prevWindowBytes maps window coordinates into
	// content coordinates correctly in that case.
	prevWindowBytes := len(windowStr) - len(content)

	if f.checkWindowBlock(windowStr) {
		return content, ActionBlock, f.blockReason
	}

	return f.processSecrets(content, windowStr, prevWindowBytes)
}

// processSecrets applies boundary-straddling (window) redaction first, on
// the pristine chunk, then fully in-chunk pattern redaction. Running the
// window pass first prevents an in-chunk replacement from consuming a
// straddling match's in-chunk fragment — which would leak the secret once
// the client concatenates chunks.
func (f *StreamFilter) processSecrets(content, windowStr string, prevWindowBytes int) (string, FilterAction, string) {
	action := ActionPass
	var reason string
	if f.checkWindowRedact(windowStr) {
		var a FilterAction
		content, a, reason = f.redactFromWindow(content, windowStr, prevWindowBytes)
		if a == ActionRedact {
			action = a
		}
	}
	redacted, a := f.checkSecretPatterns(content)
	if a != ActionPass {
		content = redacted
		action = a
	}
	return content, action, reason
}

func (f *StreamFilter) checkBlockPatterns(content string) (FilterAction, string) {
	if len(f.blockPatterns) == 0 {
		return ActionPass, ""
	}
	for _, re := range f.blockPatterns {
		if re.MatchString(content) {
			f.blocked = true
			f.blockReason = re.String()
			return ActionBlock, f.blockReason
		}
	}
	return ActionPass, ""
}

func (f *StreamFilter) checkSecretPatterns(content string) (string, FilterAction) {
	if len(f.secretPatterns) == 0 {
		return content, ActionPass
	}

	redacted := content
	wasRedacted := false
	for _, re := range f.secretPatterns {
		next := pipeline.ReplaceValidated(re, redacted, f.redactLabel)
		if next != redacted {
			wasRedacted = true
			redacted = next
		}
	}

	if wasRedacted {
		return redacted, ActionRedact
	}
	return content, ActionPass
}

// redactFromWindow redacts matches that straddle the window boundary. All
// match ranges are computed against the pristine chunk and spliced in a
// single left-to-right pass so progressive mutation cannot corrupt later
// offsets. A checksum-gated match fully inside the fresh chunk is skipped
// when validation fails; a straddling match fuses prior-window text with
// this chunk's text, so validation there is unreliable and the match is
// redacted ungated — over-redaction is fail-safe, a leaked fragment is not.
// windowSpan is a redaction range in content coordinates for a secret
// match straddling the stream window boundary.
type windowSpan struct {
	start, end int
	// placeholder overrides the caller's splice placeholder for this
	// span (aff26600: identity spans redact with the identity marker
	// placeholder, URL spans with the exfil one).
	placeholder string
}

// collectWindowSpans finds straddling secret matches in content
// coordinates. Checksum-gated matches fully inside the fresh chunk are
// skipped when validation fails; straddling matches fall back to ungated
// replacement. Returns the spans and the first matching pattern source.
func (f *StreamFilter) collectWindowSpans(windowStr string, prevWindowBytes, contentLen int) (spans []windowSpan, reason string) {
	for _, re := range f.secretPatterns {
		validate, hasValidator := pipeline.MatchValidator(re.String())
		for _, loc := range re.FindAllStringIndex(windowStr, -1) {
			if hasValidator && !validate(windowStr[loc[0]:loc[1]]) && loc[0] >= prevWindowBytes {
				continue
			}
			start := loc[0] - prevWindowBytes
			if start < 0 {
				start = 0
			}
			end := loc[1] - prevWindowBytes
			if end > contentLen {
				end = contentLen
			}
			if start < end {
				spans = append(spans, windowSpan{start: start, end: end})
				if reason == "" {
					// Pattern source, never the matched text — reason
					// values surface in logs and metrics.
					reason = re.String()
				}
			}
		}
	}
	return spans, reason
}

func (f *StreamFilter) redactFromWindow(content, windowStr string, prevWindowBytes int) (string, FilterAction, string) {
	spans, reason := f.collectWindowSpans(windowStr, prevWindowBytes, len(content))
	if len(spans) == 0 {
		return content, ActionPass, ""
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.start < last {
			// Overlapping match: extend the redacted region so a longer
			// overlapping span cannot leak its tail.
			if s.end > last {
				last = s.end
			}
			continue
		}
		if s.start > last {
			b.WriteString(content[last:s.start])
		}
		b.WriteString(f.redactLabel)
		last = s.end
	}
	if last < len(content) {
		b.WriteString(content[last:])
	}
	return b.String(), ActionRedact, reason
}

func (f *StreamFilter) appendToWindow(text string) {
	f.windowLen = AppendRuneWindow(&f.window, &f.windowLen, f.windowSize, text)
}

func (f *StreamFilter) checkWindowBlock(windowStr string) bool {
	if len(f.blockPatterns) == 0 || f.windowLen == 0 {
		return false
	}
	for _, re := range f.blockPatterns {
		if re.MatchString(windowStr) {
			f.blocked = true
			f.blockReason = re.String()
			return true
		}
	}
	return false
}

func (f *StreamFilter) checkWindowRedact(windowStr string) bool {
	if len(f.secretPatterns) == 0 || f.windowLen == 0 {
		return false
	}
	for _, re := range f.secretPatterns {
		if re.MatchString(windowStr) {
			return true
		}
	}
	return false
}

func (f *StreamFilter) IsBlocked() bool {
	return f.blocked
}

func (f *StreamFilter) WindowContent() string {
	return string(f.window)
}

func (f *StreamFilter) WindowLen() int {
	return f.windowLen
}

// ExtractDeltaContentFromMap extracts the delta content field from a parsed SSE chunk.
// It navigates the OpenAI-style structure: choices[0].delta.content and returns the
// content string, or an empty string if the structure is invalid.
//
// Deliberately OpenAI-shaped only: the terminal-state matrix keys its
// cut/continuation semantics on this function's OpenAI-only view, so
// Gemini-native model text goes through forEachFilterableTextPart at the
// filter call sites instead of broadening this one (AUD-04).
func ExtractDeltaContentFromMap(chunk map[string]interface{}) string {
	choices, ok := chunk["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return ""
	}
	choice, ok := choices[0].(map[string]interface{})
	if !ok {
		return ""
	}
	delta, ok := choice["delta"].(map[string]interface{})
	if !ok {
		return ""
	}
	content, _ := delta["content"].(string)
	return content
}

// forEachFilterableTextPart applies fn to EVERY model-text surface of a
// parsed chunk — the OpenAI/Anthropic delta fields and every Gemini-native
// text part (AUD-04) — writing each rewritten value back in place. Gemini
// chunks can carry multiple text parts (a thought-summary part next to the
// answer part), so the parts loop is per part: scanning only the first
// would let a violation in a later part stream through. fn returns
// (rewritten, action); iteration stops on ActionBlock. Returns whether any
// surface was blocked and whether any value was rewritten.
func forEachFilterableTextPart(parsed map[string]interface{}, fn func(content string) (string, FilterAction)) (blocked, rewrote bool) {
	return forEachFilterableTextPartKey(parsed, func(_ string, content string) (string, FilterAction) {
		return fn(content)
	})
}

// forEachFilterableTextPartKey is forEachFilterableTextPart with the
// visited surface's bucket key passed through (NENYA-427): the exfil
// guard holds per bucket, so a rewrite must be scoped to the bucket
// that armed it. Keys: the delta's model-text field ("content",
// "reasoning_content", "thinking", "text"), "delta" for
// Responses-format top-level string deltas, "text" for Gemini parts —
// ALWAYS qualified with the element identity (NENYA-457 round 3): the
// wire index when the chunk carries one, else the element's array
// position ("content#1" for choices[1]), so every choice / candidate /
// content block / Responses output item guards as its own stream and an
// intermittent wire index cannot fragment a stream across buckets.
func forEachFilterableTextPartKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	if parsed == nil {
		return false, false
	}
	blocked, rewrote = forEachDeltaTextPartKey(parsed, fn)
	if blocked {
		return true, rewrote
	}
	// The Gemini result composes with the delta result: a chunk whose
	// text surface was rewritten before the (absent) Gemini parts must
	// still report the rewrite — the return contract covers EVERY
	// surface visited.
	geminiBlocked, geminiRewrote := forEachGeminiTextPartKey(parsed, fn)
	return geminiBlocked, rewrote || geminiRewrote
}

// forEachDeltaTextPartKey visits the OpenAI/Anthropic delta fields of a
// chunk with the visited field's key (see
// forEachFilterableTextPartKey). Responses-format deltas (NENYA-346)
// carry the text as a TOP-LEVEL STRING delta
// (response.output_text.delta and friends) and are visited too.
// NENYA-457: every OpenAI choice is visited (n>1 responses and some
// aggregators stream choices[1..] with their own text), the Anthropic
// content_block_start initial text prefix is a text surface, and the
// complete text of a finished Responses segment
// (response.output_text.done) is visited so strip mode also rewrites
// the copy of the text the done event carries.
func forEachDeltaTextPartKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	b, r := forEachAnthropicDeltaKey(parsed, fn)
	rewrote = rewrote || r
	if b {
		return true, rewrote
	}
	// OpenAI chunks: every choice's delta is a model-text surface.
	b, r = forEachChoicesDeltaKey(parsed, fn)
	rewrote = rewrote || r
	if b {
		return true, rewrote
	}
	// Anthropic content_block_start: the block may open with an initial
	// text prefix (content_block.text / .thinking) — no delta object
	// exists on that shape, so the branches above never see it.
	b, r = forEachBlockStartTextKey(parsed, fn)
	rewrote = rewrote || r
	if b {
		return true, rewrote
	}
	// Responses-format top-level string delta (function-call argument
	// deltas are excluded — the assembler + tool-args guards own those).
	b, r = forEachResponsesStringDeltaKey(parsed, fn)
	rewrote = rewrote || r
	if b {
		return true, rewrote
	}
	// Responses output_text.done carries the segment's COMPLETE text
	// (a distinct copy the client renders — see the visitor).
	b, r = forEachResponsesDoneTextKey(parsed, fn)
	rewrote = rewrote || r
	if b {
		return true, rewrote
	}
	return false, rewrote
}

// forEachAnthropicDeltaKey visits the top-level delta's model-text
// fields (the Anthropic content_block_delta shape), scoped to the
// block's own guarded bucket (axisFn).
func forEachAnthropicDeltaKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	delta, ok := parsed["delta"].(map[string]interface{})
	if !ok {
		return false, false
	}
	return forEachDeltaKey(delta, exfilContentKeys, axisFn(fn, parsed, 0))
}

// forEachChoicesDeltaKey visits every OpenAI choice's delta with the
// visited field's key — every choice is a model-text surface (n>1
// responses and aggregator hybrids stream choices[1..], NENYA-457),
// each scoped to its own guarded bucket (axisFn).
func forEachChoicesDeltaKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	choices, ok := parsed["choices"].([]interface{})
	if !ok {
		return false, false
	}
	for i, rawChoice := range choices {
		choice, ok := rawChoice.(map[string]interface{})
		if !ok {
			continue
		}
		delta, ok := choice["delta"].(map[string]interface{})
		if !ok {
			continue
		}
		b, r := forEachDeltaKey(delta, exfilContentKeys, axisFn(fn, choice, i))
		if b {
			return true, r
		}
		rewrote = rewrote || r
	}
	return false, rewrote
}

// forEachResponsesStringDeltaKey visits the Responses-format top-level
// string delta (NENYA-346). Function-call argument deltas carry tool
// arguments, not model text, and are never visited
// (responsesArgsDelta — the assembler + tool-args guards own those).
// The visited key is qualified with the item's output_index when the
// event carries one, so parallel output items guard as separate streams
// (NENYA-457 round 3); content segments WITHIN one item share the
// item's bucket — a one-item stream-of-parts merge accepted like the
// Gemini same-candidate parts.
func forEachResponsesStringDeltaKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	text, ok := parsed["delta"].(string)
	if !ok || text == "" || responsesArgsDelta(parsed) {
		return false, false
	}
	field := "delta"
	if responsesReasoningDelta(parsed) {
		// NENYA-458: reasoning-summary/reasoning deltas are the Responses
		// reasoning channel — the raw frame is scanned before the
		// Responses transformer maps it to reasoning_content, so the
		// visited key (the guarded-bucket identity) must classify it.
		field = "reasoning_content"
	}
	idx, _ := wireElemIndex(parsed, "output_index")
	out, action := fn(exfilBucketKey(field, idx), text)
	if action == ActionBlock {
		return true, false
	}
	if out != text {
		parsed["delta"] = out
		return false, true
	}
	return false, false
}

// responsesReasoningDelta reports whether the chunk is a Responses
// reasoning-channel delta (reasoning summaries and raw reasoning text —
// the events the Responses transformer maps to reasoning_content).
func responsesReasoningDelta(parsed map[string]interface{}) bool {
	typ, _ := parsed["type"].(string)
	return typ == "response.reasoning_summary_text.delta" || typ == "response.reasoning_text.delta"
}

// forEachBlockStartTextKey visits the initial text fields of an
// Anthropic content_block_start event (no delta object exists on that
// shape — NENYA-457), scoped to the block's own guarded bucket (axisFn).
func forEachBlockStartTextKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	if typ, _ := parsed["type"].(string); typ != "content_block_start" {
		return false, false
	}
	cb, ok := parsed["content_block"].(map[string]interface{})
	if !ok {
		return false, false
	}
	return forEachDeltaKey(cb, exfilContentKeys, axisFn(fn, parsed, 0))
}

// forEachResponsesDoneTextKey visits the complete text of a finished
// Responses segment (response.output_text.done, NENYA-457): the delta
// stream covered it piecemeal, but the done event's own text field is a
// distinct copy the client renders — scanning it is safe (watchers
// latch) and lets strip mode rewrite that copy too. Bucket-qualified by
// output_index like the string delta (NENYA-457 round 3).
func forEachResponsesDoneTextKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	if typ, _ := parsed["type"].(string); typ != "response.output_text.done" {
		return false, false
	}
	text, ok := parsed["text"].(string)
	if !ok || text == "" {
		return false, false
	}
	idx, _ := wireElemIndex(parsed, "output_index")
	out, action := fn(exfilBucketKey("text", idx), text)
	if action == ActionBlock {
		return true, false
	}
	if out != text {
		parsed["text"] = out
		return false, true
	}
	return false, false
}

// forEachDeltaKey applies fn (with the field's key) to every named
// string field of one delta object, writing rewrites back in place (see
// forEachDeltaTextPartKey for the contract).
func forEachDeltaKey(delta map[string]interface{}, keys []string, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	for _, key := range keys {
		if text, ok := delta[key].(string); ok && text != "" {
			out, action := fn(key, text)
			if action == ActionBlock {
				return true, rewrote
			}
			if out != text {
				delta[key] = out
				rewrote = true
			}
		}
	}
	return false, rewrote
}

// wireElemIndex reports the index a chunk carries under the given wire
// field ("index" for choice/candidate/content-block elements,
// "output_index" for Responses items) and whether it was present.
func wireElemIndex(m map[string]interface{}, field string) (int, bool) {
	idx, ok := m[field].(float64)
	if !ok {
		return 0, false
	}
	return int(idx), true
}

// exfilBucketKey qualifies a model-text field with its element identity
// — the shared bucket naming for the guard's pending/window state (via
// axisFn) and the reader's lastSurfaces bookkeeping (via
// exfilSurface.bucketKey); the two sides must never drift. Always
// qualified (NENYA-457 round 3): an intermittent wire index cannot split
// one logical stream across two buckets.
func exfilBucketKey(field string, idx int) string {
	return field + "#" + strconv.Itoa(idx)
}

// canarySurfaceIsReasoning reports whether the visited model-text field
// (the key grammar of exfilBucketKey: field[#element]) is the REASONING
// channel — reasoning_content (OpenAI-style deltas and the re-keyed
// Responses reasoning deltas), thinking (Anthropic blocks and Gemini
// thought parts). NENYA-458: an echo on a reasoning surface is counted
// (metric + log) but never actionable — thinking agents quoting the
// injected marker in their own reasoning are benign for the user's own
// agent, and under block action a trip would cut off benign streams.
// The empty key (raw bytes, tool arguments — no field grammar) is
// actionable, fail-closed: only a positively identified reasoning field
// relaxes the action.
func canarySurfaceIsReasoning(key string) bool {
	field := key
	if i := strings.IndexByte(key, '#'); i >= 0 {
		field = key[:i]
	}
	return field == "reasoning_content" || field == "thinking"
}

// axisFn scopes fn to one repeated element's guarded bucket (NENYA-457
// review): each choice / candidate / content block is its own logical
// stream, so the visited key is qualified with the element's wire
// index, falling back to the element's array position when the wire
// omits it (pos — identical within a stream, so an intermittent wire
// index cannot fragment a stream across buckets; a stream that is BOTH
// index-less AND sparse in n>1 would place later-only choices at
// position 0, colliding with choices[0]'s bucket — doubly out-of-spec,
// the OpenAI wire mandates index for every choice, explicitly accepted;
// NENYA-457 round 3). Responses qualify by output_index directly (no
// array position — those visitors inline the qualification). Allocation
// note (NENYA-177): one closure per indexed element per chunk, guard
// path only — acceptable; hoist to a per-chunk slice if a profile ever
// flags it.
func axisFn(fn func(key, content string) (string, FilterAction), m map[string]interface{}, pos int) func(key, content string) (string, FilterAction) {
	idx, has := wireElemIndex(m, "index")
	if !has {
		idx = pos
	}
	return func(key, content string) (string, FilterAction) {
		return fn(exfilBucketKey(key, idx), content)
	}
}

// forEachGeminiTextPartKey visits every Gemini-native text part of a
// chunk with the visited field's key (see
// forEachFilterableTextPartKey). NENYA-457: every CANDIDATE is visited —
// text on candidates[1..] is a model-text surface n>1 responses
// deliver — and each candidate is scoped to its own guarded bucket
// (axisFn), so a held tail never crosses between candidates. Multiple
// text parts of ONE candidate share the candidate's bucket per KIND
// (NENYA-458): thought parts share the "thinking" bucket, plain parts
// the "text" bucket — a tail withheld from a thought-summary part can
// chain into the next thought delta, never into the answer part's
// (accepted same-stream merge within a kind; one candidate is one
// client-visible stream). NENYA-458: parts with thought:true are the
// GEMINI REASONING CHANNEL — they are visited under the "thinking" key
// so the canary classifies their echoes as reasoning (counted, never
// actionable). The key is the guarded-bucket identity only; the
// writeback field is still the part's own "text".
func forEachGeminiTextPartKey(parsed map[string]interface{}, fn func(key, content string) (string, FilterAction)) (blocked, rewrote bool) {
	candidates, _ := parsed["candidates"].([]interface{})
	for i, rawCandidate := range candidates {
		candidate, ok := rawCandidate.(map[string]interface{})
		if !ok {
			continue
		}
		content, ok := candidate["content"].(map[string]interface{})
		if !ok {
			continue
		}
		parts, _ := content["parts"].([]interface{})
		candidateFn := axisFn(fn, candidate, i)
		for _, rawPart := range parts {
			part, ok := rawPart.(map[string]interface{})
			if !ok {
				continue
			}
			text, ok := part["text"].(string)
			if !ok || text == "" {
				continue
			}
			out, action := candidateFn(geminiPartField(part), text)
			if action == ActionBlock {
				return true, rewrote
			}
			if out != text {
				part["text"] = out
				rewrote = true
			}
		}
	}
	return false, rewrote
}

// geminiPartField returns the guarded-bucket field for a Gemini text
// part: "thinking" for thought:true parts (the Gemini reasoning channel,
// NENYA-458), "text" otherwise. Single source for the visitor and both
// surface claimers — the visitor's emitted key and the recorded
// surface's bucket must never drift (a one-site edit here would
// silently break the pairing). An out-of-spec string-typed
// thought:"true" classifies as visible — the strict direction, safe.
func geminiPartField(part map[string]interface{}) string {
	if thought, _ := part["thought"].(bool); thought {
		return "thinking"
	}
	return "text"
}

// hasFilterableText reports whether forEachFilterableTextPart would visit
// any surface (used for surface bookkeeping without running a filter).
func hasFilterableText(parsed map[string]interface{}) bool {
	visited := false
	forEachFilterableTextPart(parsed, func(content string) (string, FilterAction) {
		visited = true
		return content, ActionPass
	})
	return visited
}

// ExtractFinishReasonFromMap extracts the finish_reason from choices[0] of an
// OpenAI-format SSE chunk. Returns "" when the finish_reason is absent, null,
// or not a string. Used to determine whether a no-[DONE] stream ending is
// benign truncation (finish_reason seen) or a genuine mid-generation cut.
func ExtractFinishReasonFromMap(chunk map[string]interface{}) string {
	choices, ok := chunk["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return ""
	}
	choice, ok := choices[0].(map[string]interface{})
	if !ok {
		return ""
	}
	fr, _ := choice["finish_reason"].(string)
	return fr
}

// ExtractThinkingSignal detects whether an SSE event indicates active or
// inactive thinking/reasoning phases. Returns (active, hasSignal) where
// hasSignal indicates a definitive state transition (avoid false positives
// from non-thinking events like pings or tool_calls). Handles OpenAI-format
// reasoning_content deltas and Anthropic-format content_block events.
func ExtractThinkingSignal(chunk map[string]interface{}) (active bool, hasSignal bool) {
	if chunk == nil {
		return false, false
	}

	choices, ok := chunk["choices"].([]interface{})
	if !ok || len(choices) == 0 {
		return checkAnthropicThinking(chunk)
	}

	choice, ok := choices[0].(map[string]interface{})
	if !ok {
		return checkAnthropicThinking(chunk)
	}

	delta, ok := choice["delta"].(map[string]interface{})
	if !ok {
		return checkAnthropicThinking(chunk)
	}

	reasoningContent, hasRC := delta["reasoning_content"].(string)
	if hasRC && reasoningContent != "" {
		return true, true
	}
	if hasRC && reasoningContent == "" {
		return false, true
	}

	content, hasContent := delta["content"].(string)
	if hasContent && content != "" {
		return false, true
	}

	return checkAnthropicThinking(chunk)
}

// checkAnthropicThinking checks Anthropic-format events for thinking signals.
// Recognizes content_block_start with type "thinking" and content_block_delta
// with delta type "thinking_delta" as active thinking.
func checkAnthropicThinking(chunk map[string]interface{}) (active bool, hasSignal bool) {
	eventType, ok := chunk["type"].(string)
	if !ok {
		return false, false
	}

	switch eventType {
	case "content_block_start":
		return checkContentBlockStart(chunk)
	case "content_block_delta":
		delta, ok := chunk["delta"].(map[string]interface{})
		if !ok {
			return false, false
		}
		deltaType, ok := delta["type"].(string)
		if !ok {
			return false, false
		}
		if deltaType == "thinking_delta" {
			return true, true
		}
		return false, false
	}
	return false, false
}

// checkContentBlockStart extracts thinking state from Anthropic
// content_block_start events by examining the content_block type field.
func checkContentBlockStart(chunk map[string]interface{}) (active bool, hasSignal bool) {
	cb, ok := chunk["content_block"].(map[string]interface{})
	if !ok {
		return false, false
	}
	cbType, ok := cb["type"].(string)
	if !ok {
		return false, false
	}
	if cbType == "thinking" {
		return true, true
	}
	// Explicit non-thinking type ("text", "tool_use", etc.) signals thinking ended.
	// Empty string is treated as "no signal" to avoid false negatives on malformed events.
	if cbType != "thinking" && cbType != "" {
		return false, true
	}
	return false, false
}

// ParseSSEChunk parses SSE chunk JSON data into a map. Returns nil if the data
// is not valid JSON.
func ParseSSEChunk(data []byte) map[string]interface{} {
	var chunk map[string]interface{}
	if err := json.Unmarshal(data, &chunk); err != nil {
		return nil
	}
	return chunk
}
