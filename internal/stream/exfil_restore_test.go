package stream

import (
	"strings"
	"testing"

	"github.com/nenya/config"
)

// NENYA-357 pins: pseudonym restore composed into the egress guard's
// hold-back engine. The guard's pending tail already keeps whitespace-free
// runs whole across deltas, so a restorer attached to the guard sees whole
// pseudonyms — the pins below lock the split-delta, flush, and pass-through
// behavior the streaming path relies on.
func pseudonymRestoreGuard(mapping map[string]string) *ExfilGuard {
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, nil)
	g.SetPseudonymRestore(mapping)
	return g
}

func drainRestore(t *testing.T, g *ExfilGuard, deltas []string, flush bool) string {
	t.Helper()
	out := ""
	for _, d := range deltas {
		got, action, reason := g.FilterContent(d)
		if action == ActionBlock {
			t.Fatalf("unexpected block: %s", reason)
		}
		out += got
	}
	if flush {
		held, action := g.Flush()
		if action == ActionBlock {
			t.Fatalf("unexpected block at flush")
		}
		out += held
	}
	return out
}

// A pseudonym split across deltas restores whole: the hold keeps the
// whitespace-free tail pending, and the completed pseudonym is replaced
// before it ever reaches the client.
func TestExfilGuardRestoreSplitAcrossDeltas(t *testing.T) {
	g := pseudonymRestoreGuard(map[string]string{"PER-5827eb0510d6": "Maria Silva"})
	out := drainRestore(t, g, []string{"Contact PER-5827", "eb0510d6 about", " the invoice."}, true)
	if out != "Contact Maria Silva about the invoice." {
		t.Fatalf("split pseudonym not restored: %q", out)
	}
}

// A pseudonym held all the way into the pending tail restores at Flush
// (the stream ends before the hold releases; nothing after the last
// whitespace ever emitted).
func TestExfilGuardRestoreHeldTailAtFlush(t *testing.T) {
	g := pseudonymRestoreGuard(map[string]string{"ORG-51bc27ec6bd3": "Acme Corp"})
	out := drainRestore(t, g, []string{"Ping ORG-51bc27ec6bd3"}, true)
	if out != "Ping Acme Corp" {
		t.Fatalf("flush-held pseudonym not restored: %q", out)
	}
}

// Pseudonym-free text passes byte-identical, and text carrying an UNKNOWN
// pseudonym-shape token (not in the mapping) is never rewritten.
func TestExfilGuardRestorePassThrough(t *testing.T) {
	g := pseudonymRestoreGuard(map[string]string{"PER-5827eb0510d6": "Maria Silva"})
	out := drainRestore(t, g, []string{"Nothing to restore here. PER-000000000000 stays."}, true)
	if out != "Nothing to restore here. PER-000000000000 stays." {
		t.Fatalf("unknown/absent pseudonyms must pass untouched: %q", out)
	}
}

// Restore composes with the URL policy in a strict order: restore first,
// then the URL scan — the policy evaluates the text the client will
// actually receive. A canonical value that violates the policy is
// stripped (proving the scan ran on RESTORED text), while the pseudonym
// host itself would never trip the default policy.
func TestExfilGuardRestoreBeforeURLScan(t *testing.T) {
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionStrip}, nil)
	g.SetPseudonymRestore(map[string]string{"DOM-34d41aafcd3f.invalid": "10.42.0.7"})
	out := drainRestore(t, g, []string{"See https://DOM-34d41aafcd3f.invalid/billing now."}, true)
	if strings.Contains(out, "10.42.0.7") || strings.Contains(out, "DOM-34d41aafcd3f") {
		t.Fatalf("policy did not evaluate the restored host: %q", out)
	}
	if !strings.Contains(out, exfilStripPlaceholder) {
		t.Fatalf("restored IP-literal host must be stripped by the URL policy: %q", out)
	}
}
