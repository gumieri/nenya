package pseudonym

import (
	"strings"
	"testing"
)

// NENYA-357 pin: the derived mapping. Production wiring (C020) answers the
// mapping-store design input with derivation: pseudonyms are pure functions
// of (salt, kind, lowercase term), so the restorer's reverse map is rebuilt
// from the declared-term table and the salt alone — no patch run, no
// persistent store, no cross-stage threading. The mapping shares the salt's
// sensitivity, so "derived, never stored" is the whole store policy.
func TestDeriveMappingMatchesPatchRun(t *testing.T) {
	table := NewTable([]Term{
		{Value: "Acme Corp", Kind: KindCompany},
		{Value: "acme.com", Kind: KindDomain},
		{Value: "Maria Silva", Kind: KindPerson},
		{Value: "sk-live-9f4a7b2c", Kind: KindIdentifier},
	})
	salt := []byte("derive-pin-salt-0123456789")

	derived := DeriveMapping(table, salt)
	if derived == nil {
		t.Fatal("DeriveMapping returned nil for a non-empty table")
	}
	entries := derived.Entries()
	if len(entries) != 4 {
		t.Fatalf("derived mapping has %d entries, want 4 (one per declared term)", len(entries))
	}

	// Every pseudonym a patch run produces must be present in the derived
	// mapping, and both must agree on the canonical term.
	p := NewPatcher(table, salt)
	text := "Maria Silva founded Acme Corp; billing runs on acme.com with key sk-live-9f4a7b2c."
	run := p.Patch(text)
	runEntries := p.Mapping().Entries()
	for pseudo, canonical := range runEntries {
		got, ok := entries[pseudo]
		if !ok {
			t.Fatalf("derived mapping missing run pseudonym %q", pseudo)
		}
		if got != canonical {
			t.Fatalf("derived mapping disagrees for %q: %q vs run %q", pseudo, got, canonical)
		}
	}

	// Restoring response text through a restorer built from the DERIVED
	// mapping must equal restoring through the run's own mapping: the
	// response path never needs the request's patch run.
	fromDerived := NewRestorer(derived).Restore(run.Text)
	fromRun := NewRestorer(p.Mapping()).Restore(run.Text)
	if fromDerived.Text != fromRun.Text {
		t.Fatalf("derived restore diverged:\n got %q\nwant %q", fromDerived.Text, fromRun.Text)
	}
	if !strings.Contains(fromDerived.Text, "Maria Silva") || strings.Contains(fromDerived.Text, "PER-") {
		t.Fatalf("derived restore did not restore the person term: %q", fromDerived.Text)
	}
	if fromDerived.Restored != fromRun.Restored {
		t.Fatalf("restore count diverged: %d vs %d", fromDerived.Restored, fromRun.Restored)
	}
}

// Derivation must honor the salt: a rotated salt derives a disjoint
// pseudonym space (the measured rotation = full re-ingest property).
func TestDeriveMappingSaltRotated(t *testing.T) {
	table := NewTable([]Term{{Value: "Acme Corp", Kind: KindCompany}})
	a := DeriveMapping(table, []byte("salt-epoch-one-0123456789")).Entries()
	b := DeriveMapping(table, []byte("salt-epoch-two-0123456789")).Entries()
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("derived mappings: %d and %d entries, want 1 and 1", len(a), len(b))
	}
	for pseudo := range a {
		if _, clash := b[pseudo]; clash {
			t.Fatalf("rotated salt derived the same pseudonym %q — rotation must produce a disjoint space", pseudo)
		}
	}
}

// An empty table derives an empty (non-nil) mapping: the response path can
// arm a no-op restorer without special cases.
func TestDeriveMappingEmptyTable(t *testing.T) {
	m := DeriveMapping(NewTable(nil), []byte("salt-empty-table-0123456789"))
	if m == nil {
		t.Fatal("DeriveMapping returned nil for an empty table")
	}
	if len(m.Entries()) != 0 {
		t.Fatalf("empty table derived %d entries, want 0", len(m.Entries()))
	}
}
