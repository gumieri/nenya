package pipeline

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file implements the C060 language-pack machinery (NENYA-361): the
// identifier-stem cloak extended beyond Go to Python, JavaScript/
// TypeScript, and Java code surfaces. The rendering core (cloakIdentifier,
// the salt-keyed hex assignment, the six case classes, the per-(stem,
// class) canonical) is the language-independent C050 engine; a language
// pack contributes detection (fence tags, file-head shape), a hand-rolled
// lexer (the zero-dependency rule bars tree-sitter and none of these
// languages has a stdlib lexer), and per-language exemptions.
//
// Lexer contract (the mode-0 analog for the hand-rolled packs): comments
// and plain string literals are skipped byte-exact and never tokenize, so
// their content can never cloak; keywords never cloak (renaming one would
// break the code); import/package declarations are copied verbatim and
// their bound names collected for the qualifier exemption (the same rule
// as Go: an identifier followed by a selector dot that names an import
// keeps its name; every other qualifier-position identifier is project
// state and cloaks). The two languages whose string literals EMBED code —
// JavaScript template literals (`${...}`) and Python f-strings (`{...}`) —
// lex their interpolation fields as code (depth-capped; beyond the cap the
// field degrades to a raw brace-counted copy, conservative), because an
// identifier inside an interpolation is as visible to the model as one
// outside. JavaScript regex literals are detected with the standard
// lookahead heuristic (a `/` after a value or `)`/`]` is division, after
// an operator, keyword, or `}` it opens a regex) so regex bodies never
// tokenize.

// langSpec is one language pack. specGo marks the stdlib-scanner Go path;
// the registry below carries the three hand-rolled packs.
type langSpec struct {
	// id is the canonical config name ("go", "python", "javascript",
	// "java").
	id string
	// fenceTags are the lowercase fence tags this pack cloaks.
	fenceTags map[string]struct{}
	// keywords never cloak (the token-kind analog; a keyword filter is
	// the safe direction — a project stem named like a keyword simply
	// keeps its name).
	keywords map[string]struct{}
	// exempt lists builtins/constants/protocol names the cloak must never
	// rename (the predeclared analog; checked like Go's, against the
	// full identifier and the stripped stem, lowercased).
	exempt map[string]struct{}
	// memberExempt lists stdlib METHOD names that carry no project
	// identity but are the model's API surface in member position
	// (`list.append(x)`, `rows.map(fn)`, `catalog.size()`). Scripting
	// languages route nearly every stdlib call through members — cloaking
	// them would inflate the payload and destroy API knowledge while
	// protecting nothing. Checked ONLY in member position (identifier
	// preceded by a selector dot), lowercased; project methods are
	// unaffected and the operator stop_list remains the lever.
	memberExempt map[string]struct{}
	// dunderExempt exempts any `__name__`-shaped identifier (the Python
	// protocol surface — `__init__`, `__repr__`, operator overloads).
	dunderExempt bool
	// lineComment / blockStart / blockEnd are the comment delimiters
	// (block empty when the language has none — Python).
	lineComment          string
	blockStart, blockEnd string
	// dollar allows `$` in identifiers (JS/TS).
	dollar bool
	// stringPrefixes allows Python string-prefix literals (r/b/f/u and
	// combinations) to open strings.
	stringPrefixes bool
	// interpolate enables interpolation-field lexing for the language's
	// template literals (JS backticks, Python f-strings).
	interpolate bool
	// regexLit enables the JavaScript regex-literal heuristic.
	regexLit bool
	// importKWs are the statement keywords that open an import/package
	// declaration ("import"/"from"/"package").
	importKWs map[string]struct{}
	// collectImports parses one declaration's bound names.
	collectImports func(stmt string) []string
	// looksLikeFile reports the conservative file-head shape.
	looksLikeFile func(text string) bool
}

// specGo marks the Go pack: detection and scanning run through
// LooksLikeGoFile and go/scanner (the C050 path, unchanged). Its exempt
// set is the Go predeclared list.
var specGo = &langSpec{id: "go", exempt: predeclaredGoNames}

// langPacks is the registry of hand-rolled packs, keyed by canonical id.
var langPacks = map[string]*langSpec{
	"python":     specPython,
	"javascript": specJS,
	"java":       specJava,
}

// packForFence resolves a fence tag to an ENABLED pack (nil: the tag is
// unknown or its language is not enabled — the interior stays untouched).
func packForFence(tag string, enabled map[string]*langSpec) *langSpec {
	if (tag == "go" || tag == "golang") && enabled["go"] != nil {
		return specGo
	}
	for _, spec := range langPacks {
		if _, ok := spec.fenceTags[tag]; ok && enabled[spec.id] != nil {
			return spec
		}
	}
	return nil
}

// detectFileLanguage returns the pack whose conservative file-head shape
// matches text (strongest signal first: Go's package-clause scan, then
// Java's package/import lines, Python's import/def/class heads,
// JavaScript's import/export heads). nil: prose — the fence walk decides.
func detectFileLanguage(text string, enabled map[string]*langSpec) *langSpec {
	if enabled["go"] != nil && LooksLikeGoFile(text) {
		return specGo
	}
	for _, id := range []string{"java", "python", "javascript"} {
		if enabled[id] != nil && langPacks[id].looksLikeFile(text) {
			return langPacks[id]
		}
	}
	return nil
}

// --- the hand-rolled lexer ---

// langPrev is the previous-token class the JS regex heuristic reads.
type langPrev int

const (
	prevStart   langPrev = iota // start of surface
	prevOp                      // operator / punctuation — regex allowed
	prevKeyword                 // keyword — regex allowed (return /x/)
	prevBrace                   // `}` — regex allowed (block end; JSLint heuristic)
	prevValue                   // identifier / number / string / regex — division context
	prevClose                   // `)` `]` — division context
)

// regexAllowed reports whether a `/` at this position can open a regex
// literal.
func (p langPrev) regexAllowed() bool {
	switch p {
	case prevValue, prevClose:
		return false
	}
	return true
}

// interpDepthCap bounds template/f-string field nesting; beyond it the
// field degrades to a raw brace-counted copy (conservative, documented).
const interpDepthCap = 8

// langWalk carries one cloakLangCode run. Builder watermark discipline
// matches the Go path: pos is the copied prefix; a cloak writes
// text[pos:start] + rendering and advances pos past the identifier;
// uncloaked spans flush on the next cloak write, an explicit skipTo, or
// the final flush.
type langWalk struct {
	spec    *langSpec
	sess    *cloakSession
	text    string
	b       strings.Builder
	pos     int // copied-so-far watermark
	imports map[string]struct{}
	skips   []region
	skipIdx int
	prev    langPrev
	depth   int // interpolation nesting (capped)
}

// cloakLangCode cloaks one code surface under a language pack. Idempotent:
// identifiers already carrying the reserved cloak core pass through.
func (s *cloakSession) cloakLangCode(text string, spec *langSpec) (string, CloakStats, error) {
	if s == nil || s.c == nil || len(text) == 0 {
		return text, CloakStats{}, nil
	}
	names, skips := collectLangImports(spec, text)
	w := &langWalk{spec: spec, sess: s, text: text, imports: names, skips: skips}
	w.b.Grow(len(text) + 16)
	if _, err := w.walkSpan(0, len(text), false); err != nil {
		return text, s.stats(), err
	}
	w.b.WriteString(w.text[w.pos:])
	return w.b.String(), s.stats(), nil
}

// walkSpan walks text[start:end) making cloak decisions. When field is
// true the span is a template interpolation field: a `}` at local depth 0
// closes it and the return is its index (the caller resumes the template's
// literal parts after the brace). When the span ends without closing, the
// return is end. err is operational only (stem cap, collision probes) —
// strict, fail-closed.
func (w *langWalk) walkSpan(start, end int, field bool) (int, error) {
	depth := 0
	i := start
	for i < end {
		// Import/package declarations copy verbatim (their bound names
		// cloak nothing; the paths are language grammar, not project
		// identifiers). A declaration cannot start inside a template
		// field, so only the top-level walk consults the regions.
		if !field {
			if next, atSkip := w.advanceSkips(i); atSkip {
				i = next
				continue
			}
		}
		c := w.text[i]
		// The field close is checked before the generic skips so a
		// brace-shaped byte inside a skipped construct (a string) can
		// never close the field.
		if field && c == '}' && depth == 0 {
			return i, nil
		}
		next, consumed := w.spanSkipAt(i, end)
		if consumed {
			i = next
			continue
		}
		if field && c == '{' {
			depth++
			i++
			continue
		}
		if field && c == '}' {
			depth--
			i++
			continue
		}
		if r, size := utf8.DecodeRuneInString(w.text[i:]); isLangIdentStart(w.spec, r) {
			identEnd, err := w.identAt(i, end)
			if err != nil {
				return identEnd, err
			}
			i = identEnd
			continue
		} else {
			w.prev = langPrevClass(c)
			i += size
		}
	}
	return end, nil
}

// advanceSkips advances the skip-region cursor to the region covering i,
// flushing the covered span verbatim. Returns (region end, true) when i
// sits inside a declaration region, (i, false) otherwise.
func (w *langWalk) advanceSkips(i int) (int, bool) {
	for w.skipIdx < len(w.skips) && i >= w.skips[w.skipIdx].end {
		w.skipIdx++
	}
	if w.skipIdx < len(w.skips) && i >= w.skips[w.skipIdx].start {
		w.skipTo(w.skips[w.skipIdx].end)
		w.skipIdx++
		return w.pos, true
	}
	return i, false
}

// spanSkipAt consumes the non-identifier constructs at text[i] —
// whitespace, comments, strings/templates, regex literals, number runs —
// updating the regex-heuristic state. Returns (next, true) when the byte
// was consumed, (i, false) when it is identifier material (the caller's
// ident branch handles it).
func (w *langWalk) spanSkipAt(i, end int) (int, bool) {
	c := w.text[i]
	if isWhitespaceByte(c) {
		return i + 1, true
	}
	if next, ok := w.spanSkipLexical(i, end); ok {
		return next, true
	}
	if c >= '0' && c <= '9' {
		return w.spanSkipNumber(i, end), true
	}
	return i, false
}

// spanSkipLexical consumes comments, strings, templates, and regex
// literals at text[i]. Returns (next, true) when consumed.
func (w *langWalk) spanSkipLexical(i, end int) (int, bool) {
	c := w.text[i]
	if w.spec.lineComment != "" && strings.HasPrefix(w.text[i:], w.spec.lineComment) {
		return w.skipLineComment(i), true
	}
	if w.spec.blockStart != "" && strings.HasPrefix(w.text[i:], w.spec.blockStart) {
		return w.skipBlockComment(i), true
	}
	if c == '"' || c == '\'' || (w.spec.dollar && c == '`') {
		next, _ := w.skipQuoteAt(i, end)
		return next, true
	}
	if w.spec.regexLit && c == '/' && w.prev.regexAllowed() {
		w.prev = prevValue
		return w.skipRegex(i, end), true
	}
	return i, false
}

// skipQuoteAt consumes the string/template opening at text[i] and
// updates the regex-heuristic state. A multi-backtick run is a fence
// artifact, not a template open (round-2 fix: ``` opened a bogus
// template that swallowed the rest of the surface raw, uncloaked).
func (w *langWalk) skipQuoteAt(i, end int) (int, bool) {
	c := w.text[i]
	if w.spec.interpolate && c == '`' {
		run := i
		for run+1 < end && w.text[run+1] == '`' {
			run++
		}
		if run > i {
			w.prev = prevOp
			return run + 1, true
		}
		stopped, err := w.walkTemplate(i, end)
		if err != nil {
			return stopped, true
		}
		w.prev = prevValue
		return stopped, true
	}
	w.prev = prevValue
	return w.skipString(i, end), true
}

// spanSkipNumber consumes the number run at text[i] (hex, exponents,
// separators, suffixes — one atom whose letters never yield identifier
// candidates: `1e5`, `0xFF`, `1_000`, `10L`). A `.` continues the run
// ONLY when a digit follows (`3.14`), so a decimal literal followed by a
// method chain (`3.14.projectCompute(x)` — valid JS) leaves the selector
// to the walk (round-1 review fix: the greedy run swallowed `.member`
// chains and every chained member escaped the cloak).
func (w *langWalk) spanSkipNumber(i, end int) int {
	j := i
	for j < end && isNumberRunByte(w.text[j]) {
		if w.text[j] == '.' && (j+1 >= end || !isASCIIDigit(w.text[j+1])) {
			break
		}
		j++
	}
	w.prev = prevValue
	return j
}

// walkTemplate walks a template literal (JS backtick / Python f-string)
// whose opening quote is at open, splicing cloak renderings into its
// interpolation fields. Returns the index just past the closing quote (or
// end on an unterminated template — copied raw, the dangling-fence
// behavior).
func (w *langWalk) walkTemplate(open, end int) (int, error) {
	text := w.text
	quote := text[open]
	// Python triple-quoted f-strings open with three quotes. A backtick
	// never triples (a ``` in JS code is a fence artifact, not a
	// template open — round-2 fix: walkTemplate still read it as one and
	// swallowed the rest of the surface raw, uncloaked).
	qrun := 1
	if quote != '`' && open+2 < len(text) && text[open+1] == quote && text[open+2] == quote {
		qrun = 3
	}
	closeRun := strings.Repeat(string(quote), qrun)
	j := open + qrun
	for j < end {
		if text[j] == '\\' {
			j += 2
			continue
		}
		if text[j] == quote && strings.HasPrefix(text[j:], closeRun) {
			return j + qrun, nil
		}
		advance, isField := w.templateFieldAt(j, end)
		if isField {
			next, err := w.walkFieldSpan(advance, end)
			if err != nil {
				return next, err
			}
			j = next
			continue
		}
		// advance is the next scan position: 1 for an ordinary literal
		// byte, j+2 for python's literal `{{` escape (round-1 review
		// fix — the escape contract was inverted and `f"{{name}}"`
		// cloaked the literal text).
		j = advance
	}
	return end, nil
}

// templateFieldAt classifies text[j] inside a template literal's parts:
// (body start, true) when it opens an interpolation field, (skip target,
// false) otherwise — 1 for an ordinary byte, j+2 for python's literal
// `{{` escape.
func (w *langWalk) templateFieldAt(j, end int) (int, bool) {
	if w.spec.id == "javascript" && w.text[j] == '$' && j+1 < end && w.text[j+1] == '{' {
		return j + 2, true
	}
	if w.spec.id == "python" && w.text[j] == '{' {
		if j+1 < end && w.text[j+1] == '{' {
			return j + 2, false
		}
		return j + 1, true
	}
	return j + 1, false
}

// walkFieldSpan walks one interpolation field body [start, ...): the
// literal part up to the field flushes verbatim, the field body walks as
// code (depth-capped — beyond interpDepthCap the field degrades to a raw
// brace-counted copy), and the field's closing brace stays in the output.
// Returns the index just past the field (end on an unterminated field).
func (w *langWalk) walkFieldSpan(start, end int) (int, error) {
	// The literal part up to the field flushes verbatim.
	w.b.WriteString(w.text[w.pos:start])
	w.pos = start
	var stopped int
	var err error
	w.depth++
	if w.depth > interpDepthCap {
		stopped = w.rawBraceSkip(start, end)
	} else {
		stopped, err = w.walkSpan(start, end, true)
	}
	w.depth--
	if err != nil {
		return stopped, err
	}
	if stopped >= end {
		return end, nil // unterminated field: raw to EOF
	}
	// Flush the field's uncloaked tail AND its closing brace — the
	// `${...}` / `{...}` delimiters are literal syntax that stays.
	w.b.WriteString(w.text[w.pos : stopped+1])
	w.pos = stopped + 1
	return stopped + 1, nil
}

// rawBraceSkip flushes text[pos:ret] verbatim through the brace that
// closes an over-deep interpolation field (the depth-cap fallback) and
// returns the closing brace's index.
func (w *langWalk) rawBraceSkip(start, end int) int {
	depth := 0
	i := start
	for i < end {
		switch w.text[i] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				w.skipTo(i)
				return i
			}
			depth--
		}
		i++
	}
	return end
}

// identAt handles the identifier at text[i]: string-prefix literals,
// keywords, the import-qualifier exemption, and the cloak decision.
// Returns the scan position after the identifier (or after the string it
// prefixes) and any operational error.
func (w *langWalk) identAt(i, end int) (int, error) {
	text := w.text
	start := i
	for i < end {
		r, size := utf8.DecodeRuneInString(text[i:])
		if !isLangIdentPart(w.spec, r) {
			break
		}
		i += size
	}
	id := text[start:i]
	// Python string-prefix literals: the identifier is immediately
	// followed by a quote and is a valid prefix combination — the string
	// opens there (f-templates walk their fields; plain strings skip).
	if w.spec.stringPrefixes && i < end && (text[i] == '"' || text[i] == '\'') && isPyStringPrefix(id) {
		return w.prefixStringAt(i, end, id)
	}
	if _, kw := w.spec.keywords[id]; kw {
		w.prev = prevKeyword
		return i, nil
	}
	if exempt, next := w.resolvableAt(start, i, id, end); exempt {
		return next, nil
	}
	rendering, restored, err := w.sess.cloakIdentifierEx(w.spec, id)
	if err != nil {
		return i, err
	}
	if rendering != "" {
		w.b.WriteString(text[w.pos:start])
		w.b.WriteString(rendering)
		w.sess.mapping[rendering] = restored
		w.pos = i
		w.sess.identifiers++
		w.sess.cloaked++
	}
	w.prev = prevValue
	return i, nil
}

// prefixStringAt handles a Python string-prefix identifier followed by
// its quote: f-templates walk their interpolation fields, everything
// else skips as a plain string.
func (w *langWalk) prefixStringAt(i, end int, prefix string) (int, error) {
	if w.spec.interpolate && strings.Contains(strings.ToLower(prefix), "f") {
		stopped, err := w.walkTemplate(i, end)
		if err != nil {
			return stopped, err
		}
		w.prev = prevValue
		return stopped, nil
	}
	w.prev = prevValue
	return w.skipString(i, end), nil
}

// resolvableAt applies the position-based exemptions for the identifier
// [start,i): the member-position stdlib-method surface and the Go
// qualifier rule (an identifier followed by a selector dot that names an
// import this surface declares keeps its name). exempt=true means the
// identifier stays verbatim (next is the resume position).
func (w *langWalk) resolvableAt(start, i int, id string, end int) (exempt bool, next int) {
	// Stdlib method names in member position carry no project identity.
	if w.atMember(start) {
		if _, ok := w.spec.memberExempt[strings.ToLower(id)]; ok {
			w.prev = prevValue
			return true, i
		}
	}
	if w.peekDot(i, end) {
		if _, isImport := w.imports[id]; isImport {
			w.prev = prevValue
			return true, i
		}
	}
	return false, i
}

// peekDot reports whether the next non-whitespace byte after i is a
// selector dot (capped lookahead — a dot on a continuation line is still a
// qualifier; statements never start with one at top level).
func (w *langWalk) peekDot(i, end int) bool {
	seen := 0
	for j := i; j < end && seen < 64; j++ {
		switch w.text[j] {
		case ' ', '\t', '\n', '\r':
			seen++
		case '.':
			return true
		default:
			return false
		}
	}
	return false
}

// atMember reports whether the identifier starting at start sits in
// member position: a selector dot behind it (across whitespace — a
// continuation-line member is still a member). A dot preceded by a DIGIT
// is a decimal point rather than a selector — but only when whitespace
// separates it from this identifier (round-2 refinement: the adjacent
// form `3.14.toFixed(2)` is a valid numeric-literal method call and must
// keep its member exemption; the separated form `5.\nindex` — a trailing
// float, then a new line — is not a member; round-1 fix for the escape).
func (w *langWalk) atMember(start int) bool {
	seen := 0
	crossedSpace := false
	for j := start - 1; j >= 0 && seen < 64; j-- {
		switch w.text[j] {
		case ' ', '\t', '\n', '\r':
			seen++
			crossedSpace = true
		case '.':
			if crossedSpace && j > 0 && isASCIIDigit(w.text[j-1]) {
				return false
			}
			return true
		default:
			return false
		}
	}
	return false
}

// skipTo flushes text[pos:n] verbatim and advances the watermark to n.
func (w *langWalk) skipTo(n int) {
	if n > w.pos {
		w.b.WriteString(w.text[w.pos:n])
	}
	w.pos = n
}

// skipLineComment returns the index past the line comment starting at i.
func (w *langWalk) skipLineComment(i int) int {
	j := strings.IndexByte(w.text[i:], '\n')
	if j < 0 {
		return len(w.text)
	}
	return i + j
}

// skipBlockComment returns the index past the block comment starting at i
// (an unterminated comment runs to EOF — the dangling-fence behavior).
func (w *langWalk) skipBlockComment(i int) int {
	j := strings.Index(w.text[i+len(w.spec.blockStart):], w.spec.blockEnd)
	if j < 0 {
		return len(w.text)
	}
	return i + len(w.spec.blockStart) + j + len(w.spec.blockEnd)
}

// skipString skips the plain string literal opening at i (escapes honor
// the backslash; Python triple quotes and Java text blocks check first).
// Returns the index past the closing quote (EOF on unterminated). A
// single-quoted string stops at a newline — it cannot span lines outside
// templates, and an unterminated fragment must not eat the surface.
func (w *langWalk) skipString(i, end int) int {
	text := w.text
	quote := text[i]
	// Triple-quoted runs: Python docstrings and Java text blocks. A
	// backtick never triples (a ``` in JS code is a fence artifact, not
	// a template open — round-1 review nit).
	qrun := 1
	if quote != '`' && i+2 < len(text) && text[i+1] == quote && text[i+2] == quote {
		qrun = 3
	}
	if qrun == 3 {
		// Triple-quoted (Python docstring/text block, Java text block):
		// spans lines, closes on the triple run.
		if j := strings.Index(text[i+qrun:end], strings.Repeat(string(quote), 3)); j >= 0 {
			return i + qrun + j + 3
		}
		return end
	}
	j := i + 1
	for j < end {
		switch {
		case text[j] == '\\':
			j += 2
			continue
		case text[j] == quote:
			return j + 1
		case text[j] == '\n' && quote != '`':
			// Backticks span lines (JS template); '"' and '\'' do not.
			return j
		}
		j++
	}
	return end
}

// skipRegex skips the regex literal opening at i (the heuristic already
// decided regex-over-division). A newline aborts the literal (unterminated
// — the `/` degrades to an operator, copying raw). Returns the index past
// the flags.
func (w *langWalk) skipRegex(i, end int) int {
	text := w.text
	j := i + 1
	inClass := false
	for j < end {
		switch text[j] {
		case '\\':
			j += 2
			continue
		case '\n':
			return i + 1 // unterminated: operator
		case '[':
			inClass = true
		case ']':
			inClass = false
		case '/':
			if !inClass {
				// Flags are ASCII letters only (round-1 review fix:
				// the number-run byte class swallowed `.member`
				// chains after a regex literal — every member chained
				// to a regex escaped the cloak).
				k := j + 1
				for k < end && isRegexFlagByte(text[k]) {
					k++
				}
				return k
			}
		}
		j++
	}
	return i + 1
}

// isRegexFlagByte reports whether b can continue a regex literal's flag
// list (ASCII letters only).
func isRegexFlagByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// isASCIIDigit reports whether b is an ASCII digit.
func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

// langPrevClass classifies one punctuation byte for the regex heuristic.
func langPrevClass(c byte) langPrev {
	switch c {
	case ')', ']':
		return prevClose
	case '}':
		return prevBrace
	}
	return prevOp
}

// isNumberRunByte reports whether b continues a numeric literal run or a
// regex flag list (ASCII alphanumerics, separator, decimal point, suffix).
func isNumberRunByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_' || b == '.' || b == '$'
}

// isLangIdentStart reports whether r can begin an identifier in the pack.
func isLangIdentStart(spec *langSpec, r rune) bool {
	return r == '_' || (spec.dollar && r == '$') || unicode.IsLetter(r)
}

// isLangIdentPart reports whether r can continue an identifier.
func isLangIdentPart(spec *langSpec, r rune) bool {
	return isLangIdentStart(spec, r) || unicode.IsDigit(r)
}

const pyStringPrefixRunes = "bfru"

// lowerSet lowercases every member (the exempt surface is matched against
// the lowercased identifier, so capitalized runtime names — Promise,
// String, NaN — must store lowercase).
func lowerSet(items ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		m[strings.ToLower(s)] = struct{}{}
	}
	return m
}

// setOf builds a string set from the listed members.
func setOf(items ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		m[s] = struct{}{}
	}
	return m
}

// mergeSets unions the listed sets into one.
func mergeSets(sets ...map[string]struct{}) map[string]struct{} {
	n := 0
	for _, s := range sets {
		n += len(s)
	}
	m := make(map[string]struct{}, n)
	for _, s := range sets {
		for k := range s {
			m[k] = struct{}{}
		}
	}
	return m
}

// isPyStringPrefix reports whether id is a valid Python string prefix
// (r, b, f, u and the two-letter combinations).
func isPyStringPrefix(id string) bool {
	if len(id) == 0 || len(id) > 2 {
		return false
	}
	for _, r := range strings.ToLower(id) {
		if !strings.ContainsRune(pyStringPrefixRunes, r) {
			return false
		}
	}
	return true
}

// --- import collection (pass 1) ---

// collectLangImports scans the pack's import/package declarations: the
// bound names for the qualifier exemption, plus the byte ranges the cloak
// walk copies verbatim. Comments and strings are skipped per the lexer
// contract; declarations are recognized at statement position only.
func collectLangImports(spec *langSpec, text string) (map[string]struct{}, []region) {
	names := map[string]struct{}{}
	var skips []region
	scratch := &langWalk{spec: spec, text: text}
	i := 0
	lineStart := true
	for i < len(text) {
		next, skipped := collectorSkipAt(spec, scratch, text, i)
		if skipped {
			if text[i] == '\n' {
				lineStart = true
			} else if !isWhitespaceByte(text[i]) {
				lineStart = false
			}
			i = next
			continue
		}
		c := text[i]
		if c >= '0' && c <= '9' {
			for i < len(text) && isNumberRunByte(text[i]) {
				i++
			}
			lineStart = false
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if !isLangIdentStart(spec, r) {
			i += size
			lineStart = false
			continue
		}
		declStart := i
		end := scanLangIdent(spec, text, i)
		if end == i {
			// Defensive: a zero-width scan can never progress.
			i++
			lineStart = false
			continue
		}
		id := text[i:end]
		i = end
		wasLineStart := lineStart
		lineStart = false
		if _, kw := spec.keywords[id]; kw {
			// A declaration keyword must win over the keyword filter
			// (import/from/package ARE keywords), but only at
			// statement position — a mid-line keyword is code.
			if _, isDecl := spec.importKWs[id]; !isDecl || !wasLineStart {
				continue
			}
			stmtEnd := importStatementEnd(spec, text, end)
			skips = append(skips, region{start: declStart, end: stmtEnd})
			for _, name := range spec.collectImports(text[declStart:stmtEnd]) {
				names[name] = struct{}{}
			}
			i = stmtEnd
		}
	}
	return names, skips
}

// scanLangIdent returns the end of the identifier starting at i.
func scanLangIdent(spec *langSpec, text string, i int) int {
	for i < len(text) {
		r, s := utf8.DecodeRuneInString(text[i:])
		if !isLangIdentPart(spec, r) {
			return i
		}
		i += s
	}
	return i
}

// isWhitespaceByte reports the byte set the collector treats as layout.
func isWhitespaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// collectorSkipAt consumes the collector's non-identifier constructs at
// text[i] (whitespace, comments, strings incl. templates): returns
// (next, true) when consumed, (i, false) otherwise.
func collectorSkipAt(spec *langSpec, scratch *langWalk, text string, i int) (int, bool) {
	c := text[i]
	switch {
	case isWhitespaceByte(c):
		return i + 1, true
	case spec.lineComment != "" && strings.HasPrefix(text[i:], spec.lineComment):
		return scratch.skipLineComment(i), true
	case spec.blockStart != "" && strings.HasPrefix(text[i:], spec.blockStart):
		return scratch.skipBlockComment(i), true
	case c == '"' || c == '\'' || (spec.dollar && c == '`'):
		// A template literal cannot contain a declaration at statement
		// position; the raw skip is conservative.
		return scratch.skipString(i, len(text)), true
	}
	return i, false
}

// importStatementEnd finds the end of an import/package declaration whose
// keyword ends at i: Python runs to a top-level `)` (the parenthesized
// from-import form), EOL, or `;`; JavaScript to `;` or EOL (ASI); Java to
// `;`. Comment/strings inside a declaration are impossible in the grammar
// forms scanned, so the raw byte walk is exact for them.
func importStatementEnd(spec *langSpec, text string, i int) int {
	end := len(text)
	paren := false
	for ; i < end; i++ {
		switch text[i] {
		case '\\':
			i++
		case '\n':
			if spec.id == "java" || paren {
				continue
			}
			return i
		case ';':
			if !paren {
				return i + 1
			}
		case '(':
			paren = true
		case ')':
			paren = false
			if spec.id == "python" {
				return i + 1
			}
		}
	}
	return end
}
