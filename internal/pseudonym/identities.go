package pseudonym

import (
	"strings"
	"unicode/utf8"
)

// ExpandIdentities derives the C040 identity-layer alias terms for a
// declared-term set: structural variants of the declared identities that
// the exact-value matcher cannot see — separator forms of multi-word
// names (acme-corp, acmecorp, maria.silva), domain label tokens (the SLD
// of a declared domain), and standalone name tokens of sufficient length.
//
// Aliases match like any declared term but carry a Canonical pointer to
// their parent value: they resolve to the PARENT canonical (and
// therefore the parent's pseudonym) at patch time and restore to the
// declared value. Ownership is deterministic — the FIRST declaration of
// a lowercase form owns it, and a real declared term always beats a
// generated alias (reals precede aliases in the returned slice, and
// NewTable's first-wins dedupe keeps them).
//
// The expansion is applied by the production wiring (the gateway's
// pseudonym state) — the spike harness passes declared terms through
// NewTable unexpanded, so the C010 corpus semantics stay untouched.
func ExpandIdentities(terms []Term) []Term {
	out := make([]Term, 0, len(terms)*3)
	seen := make(map[string]bool, len(terms)*2)
	for _, t := range terms {
		key := strings.ToLower(t.Value)
		if t.Value != "" && !seen[key] {
			seen[key] = true
		}
		out = append(out, t)
	}
	for _, t := range terms {
		if t.Value == "" {
			continue
		}
		for _, alias := range identityVariants(t) {
			key := strings.ToLower(alias.Value)
			if seen[key] {
				// A real declared term (or an earlier alias) owns this
				// form — first declaration wins.
				continue
			}
			seen[key] = true
			out = append(out, alias)
		}
	}
	return out
}

// identityVariants generates the alias set of one declared term (all
// lowercase; matching is case-insensitive). Empty when no structural
// variant applies.
func identityVariants(t Term) []Term {
	kind := t.Kind
	if kind == "" {
		kind = KindCustom
	}
	tokens := strings.Fields(t.Value)
	if len(tokens) == 0 {
		return nil
	}
	joined := strings.ToLower(strings.Join(tokens, ""))
	hyphenated := strings.ToLower(strings.Join(tokens, "-"))
	dotted := strings.ToLower(strings.Join(tokens, "."))
	under := strings.ToLower(strings.Join(tokens, "_"))

	candidates := make([]string, 0, 8)
	if len(tokens) > 1 {
		candidates = append(candidates, joined, hyphenated, dotted, under)
	}
	switch kind {
	case KindDomain:
		// The brand label: the second label from the right ("acme" for
		// both "acme.com" and "sub.acme.com" and "acme.co.uk") — the
		// token that reappears across unrelated TLDs and labels.
		if sld := domainSLD(t.Value); len(sld) >= 3 {
			candidates = append(candidates, sld)
		}
	case KindCompany, KindPerson:
		// Standalone first/last name tokens (people are referenced by one
		// name; companies by their brand token). Floor: at least 4
		// RUNES — skips initials and short particles without
		// byte-misaligning non-Latin names (a 2-char CJK name is 6 bytes
		// but 2 runes).
		for _, tok := range tokens {
			if utf8.RuneCountInString(tok) >= 4 {
				candidates = append(candidates, strings.ToLower(tok))
			}
		}
	}
	out := make([]Term, 0, len(candidates))
	for _, c := range candidates {
		if c == strings.ToLower(t.Value) || c == "" {
			continue
		}
		out = append(out, Term{Value: c, Kind: kind, Canonical: t.Value})
	}
	return out
}

// domainSLD returns the brand label of a dotted domain: the second label
// from the right, stepping one further left over a KNOWN second-level
// suffix ("co", "com", "org", "net", "gov", "edu", "ac", "or", "ne") —
// "acme" for "acme.com", "sub.acme.com", and "acme.co.uk". Multi-part
// suffixes outside the fixed set are a recorded limitation: the label
// before them is a floor-filtered non-brand ("acme.ab.uk" → "ab",
// filtered; no brand alias).
// Returns "" when the value has fewer than two labels.
func domainSLD(domain string) string {
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return ""
	}
	idx := len(labels) - 2
	if idx > 0 && knownSecondLevel(labels[idx]) {
		idx--
	}
	return strings.ToLower(labels[idx])
}

// knownSecondLevel reports whether a label is one of the small fixed set
// of second-level suffix words above a country label — deliberately NOT
// a full public-suffix list.
func knownSecondLevel(label string) bool {
	switch strings.ToLower(label) {
	case "co", "com", "org", "net", "gov", "edu", "ac", "or", "ne":
		return true
	}
	return false
}
