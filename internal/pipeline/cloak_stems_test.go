package pipeline

import (
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/nenya/internal/pseudonym"
)

// cloakFixtureGo is a Go excerpt from Nenya's own sources
// (internal/pseudonym/patcher.go, trimmed): real identifiers, a comment,
// a string literal, and conventional shapes — the C050 fixture corpus.
const cloakFixtureGo = `package pseudonym

import (
	"strings"
)

// Runs the fused matcher pass and resolves the accepted-span stream.
// Precedence contract: docs/ARCHITECTURE.md.
func (p *Patcher) mergeSpans(text string) []acceptedSpan {
	if p.exactRe == nil {
		return nil
	}
	const maxSpans = 4096
	locs := p.exactRe.FindAllStringIndex(text, -1)
	spans := make([]acceptedSpan, 0, len(locs))
	for _, loc := range locs {
		_, exact := p.canonicalByLower[strings.ToLower(text[loc[0]:loc[1]])]
		spans = append(spans, acceptedSpan{start: loc[0], end: loc[1], inflected: !exact})
	}
	return spans
}

var errSpansExhausted = errors.New("patcher: spans exhausted")
`

// cloakStemsPinned lists identifiers the fixture must NOT survive with
// (non-exempt, stem > 3 runes). mergeSpans/text appear in the comment, so
// their absence is asserted via code-only tokens instead.
var cloakStemsPinned = []string{
	"Patcher", "acceptedSpan", "exactRe", "maxSpans", "FindAllStringIndex",
	"canonicalByLower", "inflected", "errSpansExhausted", "ToLower", "exact",
}

func newCloakTestInterceptor(salt string) *PseudonymInterceptor {
	ic := NewPseudonymInterceptor(pseudonym.NewTable(nil), []byte(salt), nil)
	ic.SetCodeCloaker(NewStemCloaker(StemCloakConfig{Salt: []byte(salt)}))
	return ic
}

// THE PIN (NENYA-360): today a fenced Go block passes with its identifiers
// intact. With the cloak armed, every non-exempt identifier inside a go
// fence is replaced by a cloak rendering, while keywords, the package
// clause, qualifiers, predeclared identifiers, comments, and the string
// literal survive verbatim.
func TestCloakStemsFencedGoIdentifiersAbsent(t *testing.T) {
	fenced := "Here is the helper:\n\n```go\n" + cloakFixtureGo + "```\nThat is all.\n"
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": fenced},
	})
	ic := newCloakTestInterceptor("cloak-pin-salt-0123456789abcdef")
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process: %v", err)
	}
	out := req.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	for _, id := range cloakStemsPinned {
		if strings.Contains(out, id) {
			t.Errorf("identifier %q survived the cloak (interior of the go fence must be cloaked)", id)
		}
	}
	if !strings.Contains(out, "func (") || !strings.Contains(out, "return ") {
		t.Errorf("code structure was damaged: %q", out)
	}
	if !strings.Contains(out, "docs/ARCHITECTURE.md") || !strings.Contains(out, "patcher: spans exhausted") {
		t.Errorf("comment or string-literal content must stay verbatim: %q", out)
	}
	if !strings.Contains(out, "package pseudonym") || !strings.Contains(out, "strings.") {
		t.Errorf("package clause and qualifier positions are exempt: %q", out)
	}
	if IsCloakIdentifier("") || !IsCloakIdentifier("Zz7f3a9c1d2e4b") {
		t.Fatal("reserved cloak shape not recognized")
	}
	if len(req.StemMapping) == 0 {
		t.Fatal("the request-scoped stem mapping must carry the emitted renderings")
	}
}

// Shape preservation: the case class, underscore affixes, and conventional
// Get/Set/Is/Has/New/Err prefixes survive around a stable stem pseudonym;
// the same stem shares one hex across its spellings.
func TestCloakStemsShapePreserving(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("shape-pin-salt-0123456789ab")})
	sess := c.newSession(map[string]string{})
	in := "NewPatcher GetFoo IsReady hasOwner ErrNoProvider patcher Patcher MY_THING my_thing myThing\n" +
		"_leading trailing_ Errorf Errno getX island FOOBAR NEWX\n"
	out, _, err := sess.cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	// Prefix/affix preserved around a cloaked stem.
	for _, want := range []string{"NewZz", "IsZz", "hasZz", "ErrZz", "_zz", "zz_"} {
		if !strings.Contains(out, want) {
			t.Errorf("shape-preserving rendering %q missing from %q", want, out)
		}
	}
	// Conventional-prefix stripping only at a case boundary; the stem
	// floor (<= 3 runes) keeps short-stemmed getters whole. Prefix
	// lookalikes (Errorf, Errno, island) are normal identifiers — they
	// cloak WHOLE (the boundary rule keeps their stems from splitting,
	// not them from cloaking).
	for _, keep := range []string{"getX", "GetFoo"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q must survive (no boundary strip / stem floor): %q", keep, out)
		}
	}
	for _, gone := range []string{"Errorf", "Errno", "island"} {
		if strings.Contains(out, gone) {
			t.Errorf("whole-word lookalike %q must cloak (no split stems): %q", gone, out)
		}
	}
	// The same stem shares one hex across spellings; `NEWX` is a constant
	// (no conventional prefix at its casing), not a constructor.
	if sess.stemHex["patcher"] == "" || sess.stemHex["mything"] == "" || sess.stemHex["my_thing"] == "" {
		t.Fatalf("stems not registered (case and separator styles are distinct keys): %v", sess.stemHex)
	}
	if strings.Contains(out, "NEWX") {
		t.Errorf("all-caps lookalike without a conventionally-cased prefix must cloak whole (no NEW-prefix split): %q", out)
	}
}

// Exemptions: keywords, predeclared identifiers, package qualifiers, the
// package clause, three-rune stems, the stop-list, string literals, and
// comments are left verbatim; non-exempt members still cloak.
func TestCloakStemsExemptions(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{
		Salt:     []byte("exempt-pin-salt-0123456789abc"),
		StopList: []string{"Gateway"},
	})
	sess := c.newSession(map[string]string{})
	in := "package main\n\nimport (\n\t\"context\"\n\t\"fmt\"\n)\n\n" +
		"// The Gateway holds the patcher helper.\n" +
		"func (g *Gateway) Run(ctx context.Context, buf []byte, err error) error {\n" +
		"\tname := \"patcher\"\n" +
		"\tif len(buf) == 0 && err != nil && ctx != nil {\n" +
		"\t\treturn fmt.Errorf(\"len=%d\", len(buf))\n" +
		"\t}\n" +
		"\treturn g.writer.WriteString(name)\n" +
		"}\n"
	out, _, err := sess.cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	for _, keep := range []string{
		"package main", "ctx", "buf", "err", "error",
		"len(buf)", "context.", "fmt.", "\"patcher\"",
		"// The Gateway holds the patcher helper.", "g.", "Gateway", "Run(",
	} {
		if !strings.Contains(out, keep) {
			t.Errorf("exempt surface %q missing from %q", keep, out)
		}
	}
	for _, gone := range []string{"writer", "WriteString", "Errorf", "name"} {
		if strings.Contains(out, gone) {
			t.Errorf("non-exempt identifier %q survived: %q", gone, out)
		}
	}
}

// Idempotency on re-sent history: cloaking already-cloaked code is a
// no-op, and re-running the interceptor over its own output reproduces the
// exact same payload bytes.
func TestCloakStemsIdempotent(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("idem-pin-salt-0123456789abcde")})
	sess := c.newSession(map[string]string{})
	once, _, err := sess.cloakCode(cloakFixtureGo)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	sess2 := c.newSession(map[string]string{})
	twice, _, err := sess2.cloakCode(once)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if twice != once {
		t.Fatalf("cloak is not idempotent:\n%q\n%q", once, twice)
	}

	// Interceptor-level: Process mutates in place; a second Process over
	// the mutated request must leave it unchanged (MCP rescan subset).
	// Covers the body-fence surface AND a JSON arguments doc carrying Go
	// source (the decode/re-encode path must be idempotent too).
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "tool", "content": "```go\n" + cloakFixtureGo + "```\n"},
		{"role": "assistant", "content": "", "tool_calls": []any{
			map[string]any{"type": "function", "function": map[string]any{
				"name":      "write_file",
				"arguments": `{"path":"a.go","content":"package a\n\nfunc EmitterRun() { panic(\"no\") }\n"}`,
			}},
		}},
	})
	ic := newCloakTestInterceptor("idem-pin-salt-0123456789abcde")
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process 1: %v", err)
	}
	first := req.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	firstArgs := req.Payload["messages"].([]any)[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if strings.Contains(firstArgs, "EmitterRun") {
		t.Fatalf("Go source inside the argument value was not cloaked: %q", firstArgs)
	}
	if _, err := ic.Process(context.Background(), req); err != nil {
		t.Fatalf("Process 2: %v", err)
	}
	second := req.Payload["messages"].([]any)[0].(map[string]any)["content"].(string)
	secondArgs := req.Payload["messages"].([]any)[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if first != second || firstArgs != secondArgs {
		t.Fatalf("interceptor re-run mutated the payload:\n%q vs %q\n%q vs %q", first, second, firstArgs, secondArgs)
	}
}

// Determinism: the same salt derives byte-identical cloaks across
// instances (restore continuity, prompt-cache stability); a rotated salt
// re-keys every rendering.
func TestCloakStemsDeterministic(t *testing.T) {
	c1 := NewStemCloaker(StemCloakConfig{Salt: []byte("det-pin-salt-0123456789abcdef")})
	m1 := map[string]string{}
	out1, _, err := c1.newSession(m1).cloakCode(cloakFixtureGo)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	c2 := NewStemCloaker(StemCloakConfig{Salt: []byte("det-pin-salt-0123456789abcdef")})
	m2 := map[string]string{}
	out2, _, err := c2.newSession(m2).cloakCode(cloakFixtureGo)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if out1 != out2 {
		t.Fatal("same salt produced divergent cloaks")
	}
	if !reflect.DeepEqual(m1, m2) {
		t.Fatal("same salt produced divergent renderings")
	}
	c3 := NewStemCloaker(StemCloakConfig{Salt: []byte("rotated-salt-0123456789abcdefgh")})
	m3 := map[string]string{}
	out3, _, err := c3.newSession(m3).cloakCode(cloakFixtureGo)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if out1 == out3 {
		t.Fatal("a rotated salt must re-key every rendering")
	}
	if reflect.DeepEqual(m1, m3) {
		t.Fatal("a rotated salt must derive a disjoint rendering map")
	}
}

// Round-trip fidelity: restoring the emitted renderings over the cloaked
// text reproduces the original byte-exactly (all case classes, prefixed
// forms included).
func TestCloakStemsRoundTrip(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("round-pin-salt-0123456789abcde")})
	mapping := map[string]string{}
	in := "type Patcher struct{}\nfunc newPatcher() *Patcher { return &Patcher{} }\n" +
		"var defaultPatcher = NewPatcher()\nconst MAX_SPANS = 4096\n" +
		"func loadConfig(cfgPath string) (*config, error) { return nil, nil }\n" +
		"type myThing struct{ Value int }\n"
	out, _, err := c.newSession(mapping).cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if out == in {
		t.Fatal("nothing was cloaked")
	}
	pairs := make([]string, 0, len(mapping)*2)
	for rendering, restored := range mapping {
		pairs = append(pairs, rendering, restored)
	}
	got := strings.NewReplacer(pairs...).Replace(out)
	if got != in {
		t.Fatalf("round trip not byte-exact:\nwant %q\ngot  %q", in, got)
	}
}

// Collisions resolve deterministically: two stems hashing to the same hex
// (injected stub) get probe-ordered distinct renderings, and the same
// input reproduces the same assignment.
func TestCloakStemsCollisionResolution(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{
		Salt: []byte("coll-pin-salt-0123456789abcdef"),
		// Every stem hashes to the same hex on attempt 0; the probe
		// assigns distinct hexes in deterministic order.
		HashStem: func(salt []byte, stem string, attempt int) string {
			if attempt == 0 {
				return "aabbccddeeff"
			}
			return fmt.Sprintf("%012x", attempt)
		},
	})
	mapping := map[string]string{}
	in := "type alpha struct{}\ntype bravo struct{}\nvar useAlpha = alpha{}\n"
	out, _, err := c.newSession(mapping).cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if !strings.Contains(out, "000000000001") {
		t.Fatalf("collision probe did not assign a probe hex: %q", out)
	}
	if len(mapping) < 3 {
		t.Fatalf("renderings missing: %v", mapping)
	}
	mapping2 := map[string]string{}
	out2, _, err := c.newSession(mapping2).cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode 2: %v", err)
	}
	if out2 != out || !reflect.DeepEqual(mapping, mapping2) {
		t.Fatal("collision resolution is not deterministic for the same input")
	}
}

// The per-request stem cap fails closed: the interceptor returns an
// operational error (strict -> 503) instead of dispatching half-cloaked.
func TestCloakStemsCapFailClosed(t *testing.T) {
	ic := NewPseudonymInterceptor(pseudonym.NewTable(nil), []byte("cap-pin-salt-0123456789abcdef"), nil)
	ic.SetCodeCloaker(NewStemCloaker(StemCloakConfig{
		Salt:     []byte("cap-pin-salt-0123456789abcdef"),
		MaxStems: 2,
	}))
	req := pseudonymTestRequest()
	setMessages(req, []map[string]any{
		{"role": "user", "content": "```go\nalpha bravo charlie\n```\n"},
	})
	if _, err := ic.Process(context.Background(), req); err == nil {
		t.Fatal("exceeding max_stems must fail the request (strict), not half-cloak")
	}
}

// Round-1 review pin (HIGH): a stem seen in spellings of DIFFERENT shape
// classes restores each class exactly — the review's
// DEFAULTTIMEOUT/defaultTimeout/DefaultTimeout scenario plus the
// non-ASCII pair. A single canonical per stem restored one class's
// spelling for every occurrence, producing nonexistent identifiers.
func TestCloakStemsCrossShapeRoundTrip(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("cross-pin-salt-0123456789abc")})
	mapping := map[string]string{}
	in := "const DEFAULTTIMEOUT = 5\nfunc f() { y := defaultTimeout; z := DefaultTimeout; _ = y; _ = z }\n" +
		"var fööbar = 1\nvar FööBar = 2\n" +
		"const MAX_SPANS = 4096\nvar maxSpans = MAX_SPANS\n"
	out, _, err := c.newSession(mapping).cloakCode(in)
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	pairs := make([]string, 0, len(mapping)*2)
	for rendering, restored := range mapping {
		pairs = append(pairs, rendering, restored)
	}
	got := strings.NewReplacer(pairs...).Replace(out)
	if got != in {
		t.Fatalf("cross-shape round trip not byte-exact:\nwant %q\ngot  %q", in, got)
	}
	// The mapping must not carry a wrong-class restoration (the round-1
	// defect rendered `dEFAULTTIMEOUT` for the lower-camel occurrence).
	for rendering, restored := range mapping {
		if strings.HasPrefix(restored, "dEFAULT") || strings.HasPrefix(restored, "föö") && strings.Contains(rendering, "zZ") {
			t.Errorf("rendering %q restores to wrong-class spelling %q", rendering, restored)
		}
	}
}

// Round-1 review pin (MED): a dangling trailing open fence — a truncated
// tool result ending mid-block — still cloaks its code (pairing starts at
// the first fence; the tail extends to EOF) instead of silently
// disabling fence coverage for the whole surface.
func TestCloakStemsDanglingFenceCloaks(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("dangle-pin-salt-012345678ab")})
	sess := c.newSession(map[string]string{})
	in := "reading internal/x/emitter.go:\n```go\nfunc (e *Emitter) Flush(buf []Span) error {\n\treturn e.spanWriter.Write(buf)\n"
	// The C050 content-surface entry point: LooksLikeGoFile is false (the
	// prose head is a code-looking line), so the fence scan owns the text.
	out, _, err := cloakTextSurface(in, sess)
	if err != nil {
		t.Fatalf("cloakTextSurface: %v", err)
	}
	for _, gone := range []string{"Emitter", "spanWriter"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived in the unterminated fence: %q", gone, out)
		}
	}
	if !strings.Contains(out, "func (e *") || !strings.Contains(out, "reading internal/x/emitter.go:") {
		t.Errorf("exempt/prose content must survive: %q", out)
	}
}

// Round-2 review pin (LOW): a snake canonical WITH inner caps restores
// verbatim — the class's first-seen canonical is the documented restore
// target, and snake's ToLower transform would have returned `foo_bar`
// for the user's `foo_Bar`. A different-class occurrence keeps the
// class-normalized transform (the recorded fidelity trade).
func TestCloakStemsExoticSnakeCanonicalRestores(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("snake-pin-salt-012345678abc")})
	sess := c.newSession(map[string]string{})
	_, _, err := sess.cloakCode("var foo_Bar = 4\n")
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	found := false
	for rendering, restored := range sess.mapping {
		found = true
		if restored != "foo_Bar" {
			t.Errorf("rendering %q restored %q, want the canonical verbatim %q", rendering, restored, "foo_Bar")
		}
	}
	if !found {
		t.Fatal("nothing was cloaked")
	}
}

// Every emitted rendering is a legal Go identifier whose stripped core
// matches the reserved cloak shape (the idempotency marker).
func TestCloakRenderingsAreIdentifiers(t *testing.T) {
	c := NewStemCloaker(StemCloakConfig{Salt: []byte("render-pin-salt-012345678abcd")})
	mapping := map[string]string{}
	_, _, err := c.newSession(mapping).cloakCode("alpha bravo Charlie deltaEcho ECHO_TEAM TEAM\n")
	if err != nil {
		t.Fatalf("cloakCode: %v", err)
	}
	if len(mapping) == 0 {
		t.Fatal("no renderings emitted")
	}
	legal := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	for rendering := range mapping {
		if !legal.MatchString(rendering) {
			t.Errorf("rendering %q is not a legal Go identifier", rendering)
		}
		// The rendering's stripped core must carry the reserved shape:
		// strip the conventional prefix and underscore affixes the cloak
		// preserves, then check.
		_, core, _ := splitUnderscoreAffixes(rendering)
		_, stem := splitConventionalPrefix(core)
		if !IsCloakIdentifier(stem) {
			t.Errorf("rendering %q does not carry the reserved cloak core", rendering)
		}
	}
	if IsCloakIdentifier("zz7f3a9c1d2e4b5") || IsCloakIdentifier("zz7f3a9c1d2e") {
		t.Error("near-miss shapes must not count as cloak renderings")
	}
}
