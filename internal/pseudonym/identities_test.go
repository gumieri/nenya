package pseudonym

import (
	"strings"
	"testing"
)

// NENYA-357/C040 pins: the identity layer. Declared identities appear in
// structural variants the exact-value matcher cannot see — separator
// forms of company names (acme-corp, acmecorp), domain label tokens
// (acmecorp.io, acme-community.org), and email/username forms of person
// names (maria.silva@). The layer derives ALIAS terms at table build:
// they match like any declared term but resolve to the PARENT canonical
// value, so they render the parent's pseudonym and restore to the
// declared canonical form (the variant spelling is a recorded fidelity
// loss, like case variants). Ownership is deterministic: the FIRST
// declaration of a lowercase form owns it (a real declared term always
// beats a generated alias).

func identityTable() *Table {
	return NewTable(ExpandIdentities([]Term{
		{Value: "Acme Corp", Kind: KindCompany},
		{Value: "acme.com", Kind: KindDomain},
		{Value: "Maria Silva", Kind: KindPerson},
	}))
}

// The company declared first owns the shared "acme" label: mid-token
// domain labels built on it patch with the COMPANY pseudonym.
func TestIdentityDomainLabels(t *testing.T) {
	p := NewPatcher(identityTable(), []byte("c040-identity-salt-0123456789"))
	text := "sub.acme.com and acmecorp.io plus acme-community.org"
	res := p.Patch(text)
	org := p.PseudonymFor("Acme Corp")
	dom := p.PseudonymFor("acme.com")
	if !strings.Contains(res.Text, "sub."+dom) {
		t.Fatalf("exact subdomain not patched with the domain pseudonym: %s", res.Text)
	}
	if got := strings.Count(res.Text, org); got != 2 {
		t.Fatalf("expected 2 company-owned label occurrences, got %d: %s", got, res.Text)
	}
}

// Company separator identities: hyphenated and concatenated forms of the
// declared company resolve to the company's pseudonym.
func TestIdentityCompanySeparators(t *testing.T) {
	p := NewPatcher(identityTable(), []byte("c040-identity-salt-0123456789"))
	res := p.Patch("acme-corp GmbH, acmecorp shipping, and Acme Corp itself.")
	org := p.PseudonymFor("Acme Corp")
	if got := strings.Count(res.Text, org); got != 3 {
		t.Fatalf("expected 3 company-pseudonym occurrences, got %d: %s", got, res.Text)
	}
	if strings.Contains(strings.ToLower(res.Text), "acme-corp") || strings.Contains(strings.ToLower(res.Text), "acmecorp") {
		t.Fatalf("separator variant survived unpatched: %s", res.Text)
	}
}

// Person email/username identities: dotted and hyphenated forms patch
// with the person's pseudonym; the domain part stays the domain's.
func TestIdentityPersonForms(t *testing.T) {
	p := NewPatcher(identityTable(), []byte("c040-identity-salt-0123456789"))
	res := p.Patch("Contact maria.silva@acme.com or maria-silva@acme.com.")
	per := p.PseudonymFor("Maria Silva")
	dom := p.PseudonymFor("acme.com")
	if got := strings.Count(res.Text, per); got != 2 {
		t.Fatalf("expected 2 person-pseudonym occurrences, got %d: %s", got, res.Text)
	}
	if strings.Count(res.Text, dom) != 2 {
		t.Fatalf("expected 2 domain-pseudonym occurrences: %s", res.Text)
	}
}

// Restore round-trip: every identity variant restores to the DECLARED
// canonical form through the derived mapping (the patcher's own
// CanonicalText rendering is the expected output — the same contract the
// harness's RoundTrip check uses; variant spellings are a recorded
// fidelity loss).
func TestIdentityRestoreRoundTrip(t *testing.T) {
	p := NewPatcher(identityTable(), []byte("c040-identity-salt-0123456789"))
	originals := []string{
		"sub.acme.com and acmecorp.io",
		"acme-corp GmbH and acmecorp",
		"maria.silva@acme.com",
	}
	for _, original := range originals {
		patched := p.Patch(original)
		restored := NewRestorer(p.Mapping()).Restore(patched.Text)
		expected := p.CanonicalText(original)
		if restored.Text != expected {
			t.Fatalf("round-trip broke for %q: got %q, want %q", original, restored.Text, expected)
		}
	}
}

// The parent's pseudonym is shared by every variant and DeriveMapping
// covers the parent entries while skipping alias-only values.
func TestIdentityDerivedMapping(t *testing.T) {
	table := identityTable()
	salt := []byte("c040-identity-salt-0123456789")
	m := DeriveMapping(table, salt).Entries()
	p := NewPatcher(table, salt)
	for _, canonical := range []string{"Acme Corp", "acme.com", "Maria Silva"} {
		if _, ok := m[p.PseudonymFor(canonical)]; !ok {
			t.Fatalf("derived mapping missing the parent pseudonym for %q", canonical)
		}
	}
	if len(m) > 3 {
		t.Fatalf("derived mapping grew beyond the declared set: %d entries", len(m))
	}
}

// Case-insensitive resolution: an alias occurrence in any casing patches
// with the parent pseudonym.
func TestIdentityCaseInsensitive(t *testing.T) {
	p := NewPatcher(identityTable(), []byte("c040-identity-salt-0123456789"))
	res := p.Patch("ACME-Corp GmbH and Maria-SILVA signed.")
	org := p.PseudonymFor("Acme Corp")
	per := p.PseudonymFor("Maria Silva")
	if !strings.Contains(res.Text, org) || !strings.Contains(res.Text, per) {
		t.Fatalf("mixed-case identity variants not patched: %s", res.Text)
	}
}

// A real declared term always wins over a generated alias of the same
// spelling (reals precede aliases in the table).
func TestIdentityRealTermPrecedence(t *testing.T) {
	table := NewTable(ExpandIdentities([]Term{
		{Value: "acme", Kind: KindCompany},
		{Value: "acme.com", Kind: KindDomain},
	}))
	p := NewPatcher(table, []byte("c040-identity-salt-0123456789"))
	res := p.Patch("acme is the company, acme.com the domain.")
	// The standalone "acme" patches as the COMPANY (real declared term,
	// not the domain's SLD alias); "acme.com" patches whole as the domain.
	co := p.PseudonymFor("acme")
	dom := p.PseudonymFor("acme.com")
	if !strings.HasPrefix(res.Text, co) || !strings.Contains(res.Text, dom) {
		t.Fatalf("real term precedence broken: %s", res.Text)
	}
}

// The domain SLD is the SECOND label from the right: a 3-label or
// CC-TLD declaration still yields the brand token.
func TestIdentityDomainSLDMultiLabel(t *testing.T) {
	table := NewTable(ExpandIdentities([]Term{
		{Value: "sub.acme.com", Kind: KindDomain},
	}))
	p := NewPatcher(table, []byte("c040-identity-salt-0123456789"))
	dom := p.PseudonymFor("sub.acme.com")
	res := p.Patch("acme.io and acme-community.org and sub.acme.com")
	if got := strings.Count(res.Text, dom); got != 3 {
		t.Fatalf("expected 3 domain-pseudonym occurrences (brand token + exact), got %d: %s", got, res.Text)
	}
}

// The name-token floor is RUNE-counted (4 runes): a 2-char CJK given name
// generates no alias; a 4-rune Latin token does.
func TestIdentityTokenFloorRunes(t *testing.T) {
	got := ExpandIdentities([]Term{
		{Value: "Otto von Bismarck", Kind: KindPerson},
		{Value: "李雷", Kind: KindPerson},
	})
	aliases := map[string]bool{}
	for _, t := range got {
		if t.Canonical != "" {
			aliases[t.Value] = true
		}
	}
	if !aliases["otto"] {
		t.Fatalf("4-rune first-name token missing from aliases: %v", aliases)
	}
	if aliases["李雷"] {
		t.Fatalf("2-rune CJK token generated an alias (byte floor misalignment): %v", aliases)
	}
	if aliases["von"] {
		t.Fatalf("3-rune particle generated an alias: %v", aliases)
	}
}

// CC-TLD declarations yield the brand token: the second-level suffix word
// steps the extraction one label left.
func TestIdentityDomainSLDCC(t *testing.T) {
	table := NewTable(ExpandIdentities([]Term{
		{Value: "acme.co.uk", Kind: KindDomain},
	}))
	p := NewPatcher(table, []byte("c040-identity-salt-0123456789"))
	dom := p.PseudonymFor("acme.co.uk")
	res := p.Patch("acme.io and sub.acme.co.uk")
	if got := strings.Count(res.Text, dom); got != 2 {
		t.Fatalf("expected 2 domain-pseudonym occurrences (brand + exact), got %d: %s", got, res.Text)
	}
}
