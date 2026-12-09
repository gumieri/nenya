package stream

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// This file holds the single normalization point for upstream token usage
// (NENYA-167). Every usage object Nenya reads — OpenAI-compatible, Anthropic
// streaming, or Gemini native — is reduced to one canonical shape so that each
// dimension is counted exactly once, whichever wire format carried it:
//
//   - Prompt is the TOTAL input, INCLUDING the cached and cache-write
//     dimensions (the OpenAI invariant). The cache counters are therefore
//     subsets of Prompt, never additional input.
//   - Completion is the TOTAL output, INCLUDING reasoning/thinking tokens
//     (the OpenAI invariant: completion_tokens_details.reasoning_tokens is a
//     subset of completion_tokens).
//   - CacheHit/CacheMiss/CacheCreation are the cache dimensions; a provider
//     that reports them separately from the input total (Anthropic native:
//     input_tokens excludes both cache_read_input_tokens and
//     cache_creation_input_tokens) has them folded into Prompt here rather
//     than at each recording site.
//   - Reasoning is the reasoning/thinking subset of Completion, kept as its
//     own counter for observability. It is never added on top of Completion,
//     because providers that report it separately (Gemini candidatesTokenCount
//     excludes thoughtsTokenCount) are summed into Completion above.
//   - CacheMiss is the uncached remainder of Prompt, so the cache counters
//     always sum to the input total (the hit-rate invariant).

// UsageTotals is a usage object normalized to Nenya's canonical shape. See the
// file comment for the invariants it guarantees.
type UsageTotals struct {
	// Prompt is the total input: uncached input plus the cache dimensions.
	Prompt int
	// Completion is the total output, including reasoning tokens.
	Completion int
	// Total is the provider-reported grand total when available, else
	// Prompt+Completion.
	Total int
	// CacheHit is the cache-read (prompt cache hit) subset of Prompt.
	CacheHit int
	// CacheMiss is the cache-miss (uncached input) subset of Prompt when the
	// provider reports the split explicitly.
	CacheMiss int
	// CacheCreation is the cache-write subset of Prompt.
	CacheCreation int
	// CacheCreation5m / CacheCreation1h are the per-TTL breakdown of
	// CacheCreation when the provider reports it (the Anthropic-native
	// `cache_creation` object: ephemeral_5m_input_tokens /
	// ephemeral_1h_input_tokens). Zero when unreported. Carried so the
	// buffered conversions can publish the same breakdown as the streaming
	// transformer (NENYA-310).
	CacheCreation5m int
	CacheCreation1h int
	// Reasoning is the reasoning/thinking subset of Completion.
	Reasoning int
	// TotalReported records that Total came from the provider instead of being
	// derived from Prompt+Completion. A derived total is per-chunk (the output
	// side of an Anthropic-native stream arrives on a later chunk), so
	// consumers accumulating deltas must derive it from the parts.
	TotalReported bool
	// AmbiguousCacheSemantics records that the object carried an OpenAI-style
	// input total together with the Anthropic-native cache field names and no
	// OpenAI-style cache decomposition, so the cache semantics had to be
	// inferred (the Anthropic reading was chosen: the cache dimensions are
	// folded into the input total). Worth a warning on a billing path.
	AmbiguousCacheSemantics bool
}

// CacheWriteTTLSeconds resolves the longest cache-write TTL in a usage
// breakdown (Gateway Hardening II): ephemeral_1h writes keep the prefix
// live an hour, ephemeral_5m five minutes; 0 when no breakdown was
// reported (the consumer keeps its default freshness window).
func CacheWriteTTLSeconds(creation5m, creation1h int) int {
	if creation1h > 0 {
		return 3600
	}
	if creation5m > 0 {
		return 300
	}
	return 0
}

// ToolReferenceNames extracts the tool names from a
// tool_search_tool_result's content array (tool_reference blocks). Shared
// by the streaming transformer and the adapter's buffered degradation so
// the tool_reference shape is parsed in exactly one place.
func ToolReferenceNames(content interface{}) []string {
	refs, ok := content.([]interface{})
	if !ok {
		return nil
	}
	var names []string
	for _, ref := range refs {
		m, ok := ref.(map[string]interface{})
		if !ok {
			continue
		}
		if n, ok := m["tool_name"].(string); ok && n != "" {
			names = append(names, n)
		}
	}
	return names
}

// CompactJSON renders a value as compact JSON, rune-safe under the byte
// cap (Gateway Hardening II): degradation markers embed provider-controlled
// payloads, and a mid-rune cut would coerce to U+FFFD at marshal. The back-off
// also removes a trailing partial \uXXXX escape (review round 2, corrected in
// round 4) so a cut hex fragment never reaches the client marker.
func CompactJSON(v interface{}) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	s := string(b)
	if len(s) <= markerMaxBytes {
		return s
	}
	out := s[:markerMaxBytes]
	for len(out) > 0 {
		switch trim := trailingMarkerTrim(out); trim {
		case 0:
			return out + "..."
		case len(out):
			return "..." // everything after the cut is one broken fragment
		default:
			out = out[:len(out)-trim]
		}
	}
	return "..."
}

// trailingMarkerTrim returns how many trailing bytes of s form an incomplete
// fragment a display cut must remove: an incomplete \uXXXX escape (a '\u'
// whose hex run is shorter than four digits, including a lone trailing
// backslash) or a partial UTF-8 sequence. Returns 0 when s ends clean.
// (Review round 4: the round-2 detector only ever matched a COMPLETE escape
// — the 6-byte window never aligned with a cut fragment — and then trimmed
// valid text; this scans back to the candidate backslash instead.)
func trailingMarkerTrim(s string) int {
	if !utf8.ValidString(s) {
		return 1
	}
	const maxEscape = 6 // \uXXXX
	start := len(s) - maxEscape
	if start < 0 {
		start = 0
	}
	for i := start; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) || s[i+1] != 'u' {
			continue
		}
		hex := 0
		for j := i + 2; j < len(s) && isASCIIHex(s[j]); j++ {
			hex++
		}
		if hex < 4 {
			return len(s) - i
		}
		// A complete \uXXXX here is valid text; later backslashes in the
		// window still get checked by the loop.
	}
	return 0
}

// isASCIIHex reports whether c is a hexadecimal ASCII digit.
func isASCIIHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// markerMaxBytes bounds a degradation marker's embedded payload.
const markerMaxBytes = 200

// markerMaxTools bounds how many tool names a degradation marker lists
// before the remainder collapses into an ellipsis.
const markerMaxTools = 16

// markerMaxNameBytes bounds a single tool name inside a degradation marker;
// names are client-controlled in replayed history.
const markerMaxNameBytes = 64

// truncateMarkerName rune-safely caps one tool name at markerMaxNameBytes.
func truncateMarkerName(name string) string {
	if len(name) <= markerMaxNameBytes {
		return name
	}
	out := name[:markerMaxNameBytes]
	for len(out) > 0 && !utf8.ValidString(out) {
		out = out[:len(out)-1]
	}
	return out + "…"
}

// BoundedToolList renders a tool_reference name list for a degradation
// marker: at most markerMaxTools names, each capped at markerMaxNameBytes,
// the whole list rune-safe within markerMaxBytes including the trailing
// ellipsis (Gateway Hardening II, review round 2). Replayed history is
// client-controlled — the
// marker must not inflate arbitrarily.
func BoundedToolList(names []string) string {
	capped := make([]string, 0, len(names))
	truncated := false
	if len(names) > markerMaxTools {
		names = names[:markerMaxTools]
		truncated = true
	}
	for _, n := range names {
		t := truncateMarkerName(n)
		if t != n {
			truncated = true
		}
		capped = append(capped, t)
	}
	ellipsis := ", ..."
	budget := markerMaxBytes - len(ellipsis)
	list := strings.Join(capped, ", ")
	for len(list) > budget && len(capped) > 1 {
		capped = capped[:len(capped)-1]
		list = strings.Join(capped, ", ")
		truncated = true
	}
	if truncated {
		return list + ellipsis
	}
	return list
}

// UsageMapFromChunk returns the usage object carried by an upstream SSE chunk
// across every placement Nenya accepts:
//
//   - the OpenAI-compatible top-level "usage" (including usage-only final
//     chunks, the shape some providers such as Together send with no
//     choices) — this also matches a buffered OpenAI Responses body, whose
//     usage is top-level;
//   - the OpenAI Responses streaming shape, where the usage nests under
//     "response" on the terminal event (response.completed/incomplete/
//     failed carry response.usage — NENYA-337);
//   - the Anthropic streaming shape, where the initial input usage is nested
//     under "message" (message_start) and the final output usage is top-level
//     (message_delta);
//   - Gemini's native "usageMetadata".
func UsageMapFromChunk(chunk map[string]interface{}) (map[string]interface{}, bool) {
	if usage, ok := asUsageMap(chunk["usage"]); ok {
		return usage, true
	}
	if response, ok := chunk["response"].(map[string]interface{}); ok {
		if usage, ok := asUsageMap(response["usage"]); ok {
			return usage, true
		}
	}
	if message, ok := chunk["message"].(map[string]interface{}); ok {
		if usage, ok := asUsageMap(message["usage"]); ok {
			return usage, true
		}
	}
	if usage, ok := asUsageMap(chunk["usageMetadata"]); ok {
		return usage, true
	}
	return nil, false
}

func asUsageMap(raw interface{}) (map[string]interface{}, bool) {
	if raw == nil {
		return nil, false
	}
	usage, ok := raw.(map[string]interface{})
	if !ok || usage == nil {
		return nil, false
	}
	return usage, true
}

// NormalizeUsageTotals reduces a provider usage object to UsageTotals. Unknown
// shapes yield the zero value, and a shape that reports both an OpenAI-style
// total and a native field prefers the shape whose cache semantics the object
// actually follows (see usageFields.anthropicInputSemantics).
func NormalizeUsageTotals(usage map[string]interface{}) UsageTotals {
	if usage == nil {
		return UsageTotals{}
	}
	fields := readUsageFields(usage)
	totals := UsageTotals{
		CacheHit:        fields.cacheHit,
		CacheMiss:       fields.cacheMiss,
		CacheCreation:   fields.cacheCreation,
		Reasoning:       ExtractReasoningTokens(usage),
		CacheCreation5m: fields.cacheCreation5m,
		CacheCreation1h: fields.cacheCreation1h,
	}
	switch {
	case fields.geminiOnly():
		totals = fields.geminiTotals(totals)
	case fields.anthropicInputSemantics():
		totals = fields.anthropicTotals(totals)
	default:
		totals = fields.openAITotals(totals)
	}
	if totals.Total == 0 {
		totals.Total = totals.Prompt + totals.Completion
	}
	return totals
}

// hasGemini includes the total/cached-only fields: a usageMetadata object may
// carry only those, and routing it to the OpenAI branch would drop its cache
// count.
func (f usageFields) geminiOnly() bool {
	return f.hasGemini() || f.geminiTotal != 0 || f.geminiCached != 0
}

// usageFields holds the raw candidate fields of one usage object across every
// provider spelling, plus the OpenAI-style cache decomposition probe.
type usageFields struct {
	openAIInput  int
	openAIOutput int

	nativeInput         int
	nativeOutput        int
	nativeCacheRead     int
	nativeCacheCreation int

	geminiPrompt     int
	geminiCandidates int
	geminiThoughts   int
	geminiTotal      int
	geminiCached     int

	openAITotal int

	cacheHit      int
	cacheMiss     int
	cacheCreation int

	cacheCreation5m int
	cacheCreation1h int

	// openAICacheDecomposition records that the object decomposes its input
	// total into cache subsets (prompt_cache_hit_tokens,
	// prompt_tokens_details.cached_tokens, or cache_creation_tokens), which
	// proves the input total already includes the cache dimensions.
	openAICacheDecomposition bool
}

func readUsageFields(usage map[string]interface{}) usageFields {
	f := usageFields{
		openAIInput:         ToInt(usage["prompt_tokens"]),
		openAIOutput:        ToInt(usage["completion_tokens"]),
		nativeInput:         ToInt(usage["input_tokens"]),
		nativeOutput:        ToInt(usage["output_tokens"]),
		nativeCacheRead:     ToInt(usage["cache_read_input_tokens"]),
		nativeCacheCreation: ToInt(usage["cache_creation_input_tokens"]),
		geminiPrompt:        ToInt(usage["promptTokenCount"]),
		geminiCandidates:    ToInt(usage["candidatesTokenCount"]),
		geminiThoughts:      ToInt(usage["thoughtsTokenCount"]),
		geminiTotal:         ToInt(usage["totalTokenCount"]),
		geminiCached:        ToInt(usage["cachedContentTokenCount"]),
		openAITotal:         ToInt(usage["total_tokens"]),
		cacheHit:            ToInt(usage["prompt_cache_hit_tokens"]),
		cacheMiss:           ToInt(usage["prompt_cache_miss_tokens"]),
		cacheCreation:       ToInt(usage["cache_creation_tokens"]),
	}
	// The Anthropic-native per-TTL breakdown (NENYA-310): parsed in every
	// dialect — the key is unambiguous, and a buffered OpenAI-format response
	// from an Anthropic-relaying aggregator carries it verbatim.
	if cc, ok := usage["cache_creation"].(map[string]interface{}); ok {
		f.cacheCreation5m = ToInt(cc["ephemeral_5m_input_tokens"])
		f.cacheCreation1h = ToInt(cc["ephemeral_1h_input_tokens"])
	}
	f.openAICacheDecomposition = f.cacheHit > 0 || f.cacheCreation > 0
	// Cache decompositions read the same cached_tokens detail under both
	// spellings: the OpenAI chat field (prompt_tokens_details) and the
	// Responses API field (input_tokens_details — NENYA-337; without it the
	// cached share was billed at the full input rate and the /statsz hit
	// rate read a false ZERO for genuinely cached Responses traffic — the
	// anthropic branch always derived the miss, so the ratio denominator
	// was the whole prompt). Gateway Hardening II (9cc28690, agent-router
	// evidence): the same details objects also carry the CREATION side as
	// cache_write_tokens — the ASSUMED semantics (documented in
	// docs/CACHING.md) are that cached_tokens is the READ side excluding
	// writes, the prompt total already includes both, and the derived miss
	// below keeps hit + write + miss == prompt. The gains are billing (the
	// write rate) and the hit-rate denominator. Native flat spellings
	// (prompt_cache_hit_tokens / cache_creation_tokens) and the per-TTL
	// map keep precedence: the details keys fill only the dimensions those
	// left empty. When NATIVE Anthropic cache fields are present the
	// details keys are skipped ENTIRELY — all-or-nothing by design (round
	// 1, probe C): letting the details set the decomposition flag flipped
	// such shapes from the anthropic fold to the OpenAI branch, silently
	// dropping the native reads; per-dimension filling would need a
	// separate flag-suppression rule, not worth it for a mixed-dialect
	// shape, so a details-only write alongside native cache fields is
	// dropped (the anthropic fields own the cache dims there).
	ttlCreation := f.cacheCreation5m + f.cacheCreation1h
	if f.nativeCacheRead == 0 && f.nativeCacheCreation == 0 && ttlCreation == 0 {
		for _, detailsKey := range []string{"prompt_tokens_details", "input_tokens_details"} {
			details, ok := usage[detailsKey].(map[string]interface{})
			if !ok {
				continue
			}
			if cached := ToInt(details["cached_tokens"]); cached > 0 && f.cacheHit == 0 {
				f.cacheHit = cached
				f.openAICacheDecomposition = true
			}
			if write := ToInt(details["cache_write_tokens"]); write > 0 && f.cacheCreation == 0 {
				f.cacheCreation = write
				f.openAICacheDecomposition = true
			}
		}
	}
	return f
}

func (f usageFields) hasGemini() bool {
	return f.geminiPrompt != 0 || f.geminiCandidates != 0 || f.geminiThoughts != 0
}

// ambiguousCacheSemantics reports that the object carries an OpenAI-style input
// total together with the Anthropic-native cache field names and no OpenAI
// style decomposition: the cache semantics can only be inferred.
//
// NOTE (NENYA-337): a raw Responses usage object (input_tokens/output_tokens)
// ALSO routes through anthropicInputSemantics — numerically correct today
// only because Responses never carries native cache_read/creation fields
// (the fold adds nothing; the cache share comes from the
// input_tokens_details read). A future Responses-native cache field would be
// double-folded into Prompt and needs its own branch.
func (f usageFields) ambiguousCacheSemantics() bool {
	if f.nativeInput != 0 || f.nativeOutput != 0 || f.openAICacheDecomposition {
		return false
	}
	if f.nativeCacheRead == 0 && f.nativeCacheCreation == 0 {
		return false
	}
	// Only an input total can be folded into; an output-only object carries
	// nothing to misinterpret.
	return f.openAIInput != 0
}

// anthropicInputSemantics reports whether the object's input field EXCLUDES the
// cache dimensions (Anthropic semantics). That holds for the native field
// names, and also for the OpenAI key names when the object carries the native
// cache fields without an OpenAI-style decomposition — the shape a gateway in
// front of Anthropic produces when it passes the Anthropic input semantics
// through under prompt_tokens.
func (f usageFields) anthropicInputSemantics() bool {
	if f.nativeInput != 0 || f.nativeOutput != 0 {
		return true
	}
	if f.openAICacheDecomposition {
		return false
	}
	return f.nativeCacheRead != 0 || f.nativeCacheCreation != 0
}

// anthropicTotals folds the cache dimensions into the input total, which
// excludes them in the Anthropic shape, and publishes the uncached remainder as
// the cache miss so the three cache counters always sum to the input total
// (the hit-rate invariant documented in docs/CACHING.md).
func (f usageFields) anthropicTotals(totals UsageTotals) UsageTotals {
	baseInput := f.nativeInput
	if baseInput == 0 {
		baseInput = f.openAIInput
	}
	baseOutput := f.nativeOutput
	if baseOutput == 0 {
		baseOutput = f.openAIOutput
	}
	totals.Prompt = baseInput + f.nativeCacheRead + f.nativeCacheCreation
	totals.Completion = baseOutput
	totals.Total = totals.Prompt + totals.Completion
	// The native fields describe the excluded cache dimensions; an OpenAI-style
	// decomposition may describe the same tokens under the inclusive reading,
	// so take whichever value is present and derive the miss as the remainder,
	// keeping hit + miss + creation == prompt.
	totals.CacheHit = max(f.nativeCacheRead, f.cacheHit)
	totals.CacheCreation = max(f.nativeCacheCreation, f.cacheCreation)
	totals.CacheMiss = max(0, totals.Prompt-totals.CacheHit-totals.CacheCreation)
	totals.AmbiguousCacheSemantics = f.ambiguousCacheSemantics()
	return totals
}

// geminiTotals maps the Gemini-native shape: candidatesTokenCount excludes
// thoughtsTokenCount, so the thought tokens are added to the completion total
// (they are a subset of completion in the OpenAI shape).
func (f usageFields) geminiTotals(totals UsageTotals) UsageTotals {
	totals.Prompt = f.geminiPrompt
	totals.Completion = f.geminiCandidates + f.geminiThoughts
	totals.Total = f.geminiTotal
	totals.TotalReported = f.geminiTotal != 0
	totals.CacheHit = f.geminiCached
	totals.CacheMiss = max(0, f.geminiPrompt-f.geminiCached)
	return totals
}

// openAITotals maps the OpenAI-compatible shape, where the input total already
// includes the cache dimensions; the native cache fields are then only
// observability duplicates and must not be folded in again.
func (f usageFields) openAITotals(totals UsageTotals) UsageTotals {
	totals.Prompt = f.openAIInput
	totals.Completion = f.openAIOutput
	totals.Total = f.openAITotal
	totals.TotalReported = f.openAITotal != 0
	// AUD-28 (NENYA-240): keep the hit-rate invariant — when the upstream
	// decomposes the cache dimensions but reports no explicit miss, derive
	// the miss as the uncached remainder of Prompt (hit + miss + creation
	// == prompt), exactly like the anthropic and gemini branches. An
	// explicitly reported miss always wins (it is the provider's own
	// number). Pre-fix CacheMiss stayed 0 for OpenAI-shape decompositions
	// without an explicit miss, so miss counters and hit-rate ratios read
	// 100% hits for partially-cached traffic. With no decomposition there
	// is nothing to derive and nothing reported: both stay zero.
	if f.cacheMiss == 0 && (totals.CacheHit > 0 || totals.CacheCreation > 0) {
		totals.CacheMiss = max(0, totals.Prompt-totals.CacheHit-totals.CacheCreation)
	}
	return totals
}
