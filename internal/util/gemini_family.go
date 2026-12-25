package util

import (
	"strings"
)

// Gemini model-family predicates, single-sourced here (NENYA-495): the
// providers sanitize layer and the adapter layer must answer "is this a
// modern Gemini?" identically — duplicated predicates diverged (the
// adapter missed the 4-family in its ID-forwarding and signature-policy
// gates), resurrecting the multi-answer problem the gates were meant to
// eliminate. Both layers delegate to these; neither re-implements the
// matching.

// IsGemini3OrNewer reports whether the model ID indicates a Gemini 3.x
// model (the "gemini-3" prefix). The NARROW 3-only family — gemini-4*
// and gemini-helium do NOT match; use IsModernGeminiFamily for the
// 3-and-newer semantics most generation-behavior gates guard.
func IsGemini3OrNewer(model string) bool {
	return strings.HasPrefix(strings.ToLower(model), "gemini-3")
}

// IsGemini35OrNewer reports whether the model ID indicates a Gemini 3.5
// or 4 model (including gemini-helium). These models return unique
// function-call id fields and require echoing them in the function
// response. Deliberately NARROWER than IsModernGeminiFamily: gemini-3.0
// does not require ID forwarding.
func IsGemini35OrNewer(model string) bool {
	modelLower := strings.ToLower(model)
	return strings.Contains(modelLower, "gemini-3.5") || strings.Contains(modelLower, "gemini-4") ||
		strings.Contains(modelLower, "gemini-helium")
}

// IsModernGeminiFamily reports whether the model ID indicates the modern
// Gemini family: Gemini 3 (prefix) or the Gemini 4 family including
// gemini-helium. This is the family the generation-behavior gates guard —
// the temperature=1.0 anti-loop default and the thought-signature strip
// policy both intend 3-and-newer semantics, which the 4-family is
// (NENYA-495).
func IsModernGeminiFamily(model string) bool {
	if IsGemini3OrNewer(model) {
		return true
	}
	m := strings.ToLower(model)
	return strings.Contains(m, "gemini-4") || strings.Contains(m, "gemini-helium")
}
