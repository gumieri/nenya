package pipeline

import (
	"regexp"
	"strings"

	"github.com/nenya/config"
)

// This file implements the identity-in-prompt hygiene screen (work item
// aff26600): clients disclose session identity to the model inside prompt
// content, and a model that echoes it back hands any downstream observer
// a correlation key (opencode #63718). The collector catalogs identity
// strings disclosed in the outbound prompt; the strippers remove them
// from output surfaces and engine summaries. It extends the canary
// tripwire's scan mechanics (exact substring, chunk-boundary safe on
// concatenated surfaces) with prompt-derived markers instead of an
// injected token.

const (
	// maxIdentityMarkers bounds the per-request marker set: the screen is
	// a correlation-key defense, not an exhaustively indexed search, and
	// the output scan cost is O(markers × surfaces).
	maxIdentityMarkers = 8
	// maxIdentityMarkerLen caps a single marker's length: identity values
	// beyond this are correlation keys no reader needs preserved verbatim.
	// MUST stay below exfilWindowRunes (stream): the prefix-hold's
	// pending-suffix-of-window invariant relies on the holdback (a marker
	// length) fitting the window (aff26600 round 2).
	maxIdentityMarkerLen = 128
	// maxIdentityScanBytes bounds the total prompt text scanned per
	// request: disclosures live in system/context content, not in
	// multi-megabyte attachments.
	maxIdentityScanBytes = 512 << 10

	// IdentityRedactedPlaceholder replaces a stripped identity occurrence.
	IdentityRedactedPlaceholder = "[identity redacted]"
)

// Identity marker patterns. Each captures the identity VALUE (group 1
// when the pattern has a capture). Compiled once; matching is bounded by
// the scan budget above.
var (
	// ses_-prefixed session tokens (the session-id format the coding
	// clients emit, e.g. opencode's ses_ ids) — word-anchored so a word
	// ENDING in ses_ (phrases_generator2) is not a marker.
	identitySesToken = regexp.MustCompile(`\bses_[0-9a-zA-Z]{10,}`)
	// labeled ids: session/conversation/thread/trace id or uuid := value
	// (round 2: the uuid spelling restored — the id-suffix tightening had
	// silently dropped "session uuid is <uuid>" disclosures).
	identityLabeledID = regexp.MustCompile(`(?i)\b(?:session|conversation|thread|trace)[-_ ]?(?:id|uuid)s?["']?\s*[:=]\s*["']?([A-Za-z0-9][A-Za-z0-9_-]{7,63})`)
	// W3C traceparent: 00-<trace-id>-<span-id>; the trace id is the
	// correlation key (version-hex prefix retained for uniqueness).
	identityTraceparent = regexp.MustCompile(`(?i)traceparent["']?\s*[:=]\s*["']?[0-9]{2}-([0-9a-f]{16,32})-[0-9a-f]{16}`)
	// canonical UUID on a line mentioning an identity KIND WITH ITS id or
	// uuid suffix (bare "trace" alone would fingerprint every request
	// trace UUID).
	identityUUIDLine = regexp.MustCompile(`(?i)\b(?:session|conversation|thread|trace)[-_ ]?(?:id|uuid)s?\b.{0,80}([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)
)

// CollectIdentityMarkers walks the payload's message contents and returns
// the deduplicated session-identity strings disclosed there — bounded to
// maxIdentityMarkers entries, each capped at maxIdentityMarkerLen, in
// first-seen order (deterministic). A nil or disabled cfg returns nil:
// the screen is opt-in and its scan cost is not paid otherwise.
func CollectIdentityMarkers(cfg *config.IdentityScreenConfig, payload map[string]interface{}) []string {
	if !cfg.EffectiveEnabled() {
		return nil
	}
	messages, ok := payload["messages"].([]interface{})
	if !ok {
		return nil
	}
	var (
		markers []string
		seen    = map[string]bool{}
		budget  = maxIdentityScanBytes
	)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || len(v) > maxIdentityMarkerLen || seen[v] {
			return
		}
		if len(markers) >= maxIdentityMarkers {
			return
		}
		seen[v] = true
		markers = append(markers, v)
	}
	scan := func(text string) {
		if budget <= 0 || text == "" {
			return
		}
		if len(text) > budget {
			text = text[:budget]
		}
		budget -= len(text)
		for _, m := range identitySesToken.FindAllString(text, 4) {
			add(m)
		}
		scanLabeledIDs(text, add)
		for _, m := range identityTraceparent.FindAllStringSubmatch(text, 2) {
			add(m[1])
		}
		for _, m := range identityUUIDLine.FindAllStringSubmatch(text, 2) {
			add(m[1])
		}
	}
	walkIdentityPromptText(messages, scan)
	return markers
}

// scanLabeledIDs extracts labeled identity values (aff26600 round 1):
// the capture extends over the full value run — the pattern caps at 64
// chars, and stripping only a captured prefix would leave the tail
// dangling after the placeholder (a partial correlation-key leak) — and
// word-shaped values are filtered (identityValuePlausible). A capture
// longer than maxIdentityMarkerLen is rejected wholesale: cataloging a
// capped prefix would strip only the prefix and leave the tail dangling
// after the placeholder (the round-1 partial-leak finding), so an
// over-long value ships unredacted instead — accepted tradeoff.
func scanLabeledIDs(text string, add func(string)) {
	for _, loc := range identityLabeledID.FindAllStringSubmatchIndex(text, 4) {
		if len(loc) < 4 || loc[2] < 0 {
			continue
		}
		end := loc[3]
		for end < len(text) && isIdentityValueByte(text[end]) {
			end++
		}
		v := text[loc[2]:end]
		if identityValuePlausible(v) {
			add(v)
		}
	}
}

// isIdentityValueByte reports whether b continues an identity value run
// (the labeled-id value class).
func isIdentityValueByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_'
}

// identityValuePlausible filters labeled-id captures that are plainly
// words (round 1 [M]): "session id: password" must not make "password" a
// strip key. A value is plausible when it carries a digit, is long enough
// to be an opaque id (16+), or uses separator shape.
func identityValuePlausible(v string) bool {
	if len(v) >= 16 {
		return true
	}
	for i := 0; i < len(v); i++ {
		if v[i] >= '0' && v[i] <= '9' {
			return true
		}
	}
	return strings.ContainsAny(v, "-_")
}

// walkIdentityPromptText visits each message's text — string content or
// content-array text parts — under the caller's budget.
func walkIdentityPromptText(messages []interface{}, visit func(string)) {
	for _, msg := range messages {
		m, ok := msg.(map[string]interface{})
		if !ok {
			continue
		}
		switch content := m["content"].(type) {
		case string:
			visit(content)
		case []interface{}:
			for _, part := range content {
				p, ok := part.(map[string]interface{})
				if !ok {
					continue
				}
				if t, ok := p["text"].(string); ok {
					visit(t)
				}
			}
		}
	}
}

// IdentityMarkersTripped reports whether any cataloged marker appears in
// content — exact substring match, chunk-boundary safe when callers scan
// the concatenation of adjacent chunks (the same contract as
// CanaryTripped).
func IdentityMarkersTripped(markers []string, content string) bool {
	for _, m := range markers {
		if m != "" && strings.Contains(content, m) {
			return true
		}
	}
	return false
}

// StripSummaryIdentity strips cataloged markers from an engine-generated
// summary (aff26600): the covered history disclosed session identity and
// the summary must never carry it verbatim. Returns the (possibly
// rewritten) summary and whether anything changed. A disabled screen, no
// markers, or an unchanged summary returns the input untouched.
func StripSummaryIdentity(cfg *config.IdentityScreenConfig, summary string, coveredHistory []interface{}) (string, bool) {
	if summary == "" {
		return summary, false
	}
	markers := CollectIdentityMarkers(cfg, map[string]interface{}{"messages": coveredHistory})
	if len(markers) == 0 {
		return summary, false
	}
	stripped, changed := StripIdentityMarkers(summary, markers)
	if !changed {
		return summary, false
	}
	return stripped, true
}

// StripIdentityMarkers replaces every occurrence of every cataloged
// marker with IdentityRedactedPlaceholder and reports whether anything
// changed.
func StripIdentityMarkers(text string, markers []string) (string, bool) {
	changed := false
	for _, m := range markers {
		if m == "" || !strings.Contains(text, m) {
			continue
		}
		text = strings.ReplaceAll(text, m, IdentityRedactedPlaceholder)
		changed = true
	}
	return text, changed
}
