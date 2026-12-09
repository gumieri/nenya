package util

import "unicode/utf8"

// RuneSafeTruncate caps s at max bytes, cutting on a UTF-8 rune boundary so
// the result is always valid UTF-8 (a raw byte slice would split multi-byte
// runes and log invalid fragments for non-ASCII input). max <= 0 returns the
// empty string; s within max is returned unchanged.
func RuneSafeTruncate(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// IsSystemChatRole reports whether an OpenAI chat message role is
// SYSTEM-class for the gateway's role policies (hoisting, trim protection,
// agent-prompt injection): "system" and OpenAI's newer "developer"
// system-replacement role. The Responses route already folds developer into
// the system class; the chat funnel shares this predicate so the routes
// cannot disagree (Gateway Hardening II, 7db825aa).
func IsSystemChatRole(role string) bool {
	return role == "system" || role == "developer"
}
