package pipeline

import (
	"strings"
	"testing"
)

// cloakBenchFixture builds a ~16 KiB Go surface in the shape of real
// gateway source (many camelCase identifiers, strings, comments) so the
// cloak benchmark is comparable against the C010 patch benchmarks
// (internal/pseudonym/bench_test.go).
func cloakBenchFixture() string {
	var b strings.Builder
	b.WriteString("package pipeline\n\nimport (\n\t\"strings\"\n\t\"sync\"\n)\n\n")
	b.WriteString("// processPayload rewrites every message surface in place; the\n")
	b.WriteString("// concurrency contract mirrors the interceptor budget doc.\n")
	body := strings.Repeat(`func (w *payloadWalker) processMessage(msg map[string]interface{}, budget tokenBudget) error {
	if w.panicGuard == nil || budget.exhausted() {
		return errBudgetSpent
	}
	walkerMu.Lock()
	defer walkerMu.Unlock()
	fragments := strings.Split(msg["content"], "\n\n")
	for _, fragment := range fragments {
		if strings.TrimSpace(fragment) == "" {
			continue
		}
		if err := w.accumulate(fragment); err != nil {
			return errBudgetSpent
		}
	}
	return nil
}

`, 16)
	b.WriteString(body)
	b.WriteString("// The fixture ends with a literal carrying an identifier-shaped word:\n")
	b.WriteString("// errBudgetSpent must stay verbatim inside strings.\n")
	return b.String()
}

// BenchmarkCloakStems measures the C050 cloak over one ~16 KiB Go surface
// (the interceptor-budget reference size the C010/C020 benchmarks use).
// The session rebuilds per iteration so the figure includes first-seen
// stem assignment and collision bookkeeping — the honest per-request
// cost, not a warm-cache best case.
func BenchmarkCloakStems(b *testing.B) {
	fixture := cloakBenchFixture()
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("bench-cloak-salt-0123456789ab")})
	b.ReportAllocs()
	b.SetBytes(int64(len(fixture)))
	for b.Loop() {
		sess := c.newSession(map[string]string{})
		out, _, err := sess.cloakCode(fixture)
		if err != nil {
			b.Fatal(err)
		}
		if out == fixture {
			b.Fatal("nothing cloaked")
		}
	}
}
