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

// langBenchFixture builds a ~16 KiB surface of the given language in the
// shape of real tool output (snake_case python, camelCase js with a
// template + regex, java with generics), so each pack's benchmark is
// comparable against the Go one.
func langBenchFixture(lang string) string {
	unit := map[string]string{
		"python": `def process_message(message_map, token_budget):
    if message_map is None or token_budget.exhausted():
        return error_budget_spent
    fragments = message_map.get("content", "").split("\n\n")
    results = []
    for fragment in fragments:
        if not fragment.strip():
            continue
        results.append(fragment.replace("acme", "acme").upper())
    logger.info(f"processed {len(results)} fragments for {message_map}")
    return results

`,
		"javascript": "function processMessage(messageMap, tokenBudget) {\n" +
			"  if (!messageMap || tokenBudget.exhausted()) {\n" +
			"    return errBudgetSpent;\n" +
			"  }\n" +
			"  const fragments = (messageMap.content || \"\").split(\"\\n\\n\");\n" +
			"  const results = fragments.filter((fragment) => fragment.trim().length > 0);\n" +
			"  const pattern = /acme+[a-z]*/gi;\n" +
			"  console.info(`processed ${results.length} fragments ${pattern.source}`);\n" +
			"  return results.map((fragment) => fragment.replace(pattern, \"acme\"));\n" +
			"}\n\n",

		"java": `public List<String> processMessage(Map<String, String> messageMap, TokenBudget tokenBudget) {
    if (messageMap == null || tokenBudget.isExhausted()) {
        return List.of();
    }
    List<String> fragments = List.of(messageMap.getOrDefault("content", "").split("\n\n"));
    List<String> results = new ArrayList<>();
    for (String fragment : fragments) {
        if (!fragment.trim().isEmpty()) {
            results.add(fragment.toUpperCase(Locale.ROOT));
        }
    }
    return results.stream().distinct().collect(Collectors.toList());
}

`,
	}[lang]
	var b strings.Builder
	for b.Len() < 16<<10 {
		b.WriteString(unit)
	}
	return b.String()
}

// BenchmarkCloakStemsPython / Javascript / Java measure the C060 packs
// over the same ~16 KiB reference size (session rebuilt per iteration,
// like the Go benchmark).
func BenchmarkCloakStemsPython(b *testing.B)     { benchLangPack(b, "python") }
func BenchmarkCloakStemsJavascript(b *testing.B) { benchLangPack(b, "javascript") }
func BenchmarkCloakStemsJava(b *testing.B)       { benchLangPack(b, "java") }

func benchLangPack(b *testing.B, lang string) {
	fixture := langBenchFixture(lang)
	c := NewStemCloaker(StemCloakConfig{
		Salt:      []byte("bench-cloak-salt-0123456789ab"),
		Languages: []string{lang},
	})
	spec := c.enabled[lang]
	b.ReportAllocs()
	b.SetBytes(int64(len(fixture)))
	for b.Loop() {
		sess := c.newSession(map[string]string{})
		out, _, err := sess.cloakLangCode(fixture, spec)
		if err != nil {
			b.Fatal(err)
		}
		if out == fixture {
			b.Fatal("nothing cloaked")
		}
	}
}
