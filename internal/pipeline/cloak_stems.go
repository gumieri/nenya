package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/scanner"
	"go/token"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nenya/config"
)

// StemCloakConfig groups the stem cloaker's construction inputs
// (NENYA-360, Module C Phase 050).
type StemCloakConfig struct {
	// Salt scopes the cloak space: the same salt derives byte-identical
	// cloak renderings across restarts (restore continuity, cache
	// stability), a rotated salt re-keys every rendering.
	Salt []byte
	// StopList lists full identifiers (matched case-insensitively) the
	// cloaker must never touch, on top of the built-in exemptions.
	StopList []string
	// MaxStems caps the distinct stems one request may cloak; zero uses
	// DefaultMaxCloakStems. A breach is an operational error (strict,
	// fail-closed: the request never dispatches half-cloaked).
	MaxStems int
	// Languages selects the enabled language packs (C060, NENYA-361).
	// Canonical ids: go, python, javascript, java. Nil/empty defaults to
	// go-only — the C050 behavior, so an existing operator's surfaces
	// never change shape across an upgrade. Unknown ids are a config
	// validation error; unknown ids reaching the pipeline anyway are
	// ignored (fail-closed at load).
	Languages []string
	// HashStem overrides the stem hash (collision pins). Nil uses the
	// sha256-based default.
	HashStem func(salt []byte, stem string, attempt int) string
}

// DefaultMaxCloakStems bounds the per-request stem budget. A conversation
// carrying tens of thousands of distinct identifiers is out of the
// feature's intended envelope; the cap keeps the per-request mapping (and
// therefore the response-path restore tables) bounded.
const DefaultMaxCloakStems = 8192

// MaxCloakStemsCap bounds the operator-declared budget (config validation
// rejects anything above); aliased from root config, which owns the
// validated bound.
const MaxCloakStemsCap = config.MaxPseudonymCodeStems

// CloakStats reports one cloakCode run's accounting.
type CloakStats struct {
	// Identifiers counts identifier occurrences examined as candidates.
	Identifiers int
	// Cloaked counts occurrences replaced with a cloak rendering.
	Cloaked int
}

// StemCloaker cloaks project-specific identifier stems inside Go code
// surfaces (NENYA-360, Module C Phase 050): every non-exempt Go identifier
// is replaced by a shape-preserving deterministic cloak keyed on the
// pseudonymization salt, and the emitted renderings ride a request-scoped
// map to the response path so the model's reply restores.
//
// The scanner is go/scanner — the standard library's own Go lexer (the
// zero-dependency rule bars tree-sitter; go/scanner is stdlib). Running it
// with mode 0 means comments and string/rune literals are skipped without
// being tokenized, so their content can never cloak; keywords are distinct
// token kinds; predeclared identifiers and the exemptions below are the
// remaining filter.
//
// Cloak shape (the idempotency marker): the stem renders as `zz` plus 12
// hex characters in the occurrence's case class — `zz<hex>` (lower),
// `Zz<hex>` (upper-camel), `zz_<hex>` (snake), `ZZ_<HEX>` (screaming
// snake), `ZZ<HEX>` (all caps) — wrapped by any underscore affixes and a
// conventional Get/Set/Is/Has/New/Err prefix stripped from the original.
// The reserved shape makes the pass IDEMPOTENT (re-sent history and the
// MCP loop's rescan re-scan recognize their own output and skip it) and
// makes cloak renderings legal Go identifiers, so the model reasons over
// compilable code.
//
// Determinism: renderings are pure functions of (salt, lowercase stem,
// case class) — the same property the C010 spike measured as prompt-cache
// stable. A 48-bit id keeps cross-stem collisions far beyond plausible
// stem counts; a same-hex collision resolves by deterministic re-probing
// (hash with an attempt counter, discovery-order tiebreak — documented:
// the probe state is per-request, so a collision can re-order across
// turns; at 48 bits this is unreachable in practice).
//
// Exemptions: keywords (distinct token kinds), predeclared identifiers,
// the package clause name, identifiers immediately followed by a selector
// dot (the package-qualifier position), stems of three runes or fewer,
// the built-in stop-list (err, ctx, buf) plus the operator stop-list, and
// — by construction of the lexer — everything inside comments and
// string/rune literals.
type StemCloaker struct {
	salt     []byte
	stop     map[string]struct{}
	maxStems int
	// enabled carries the active language packs by canonical id (C060);
	// the Go pack is specGo, hand-rolled packs live in langPacks.
	enabled  map[string]*langSpec
	hashStem func(salt []byte, stem string, attempt int) string
}

// NewStemCloaker builds the cloaker. A nil receiver later behaves as the
// feature being off (the interceptor never opens a session).
func NewStemCloaker(cfg StemCloakConfig) *StemCloaker {
	stop := make(map[string]struct{}, len(cfg.StopList)+3)
	for _, s := range cfg.StopList {
		stop[strings.ToLower(s)] = struct{}{}
	}
	// The issue's stop-list (NENYA-360): conventional receiver names that
	// carry no project semantics (and are 3 runes anyway — belt and
	// braces, they are exempted by the stem floor too).
	for _, s := range []string{"err", "ctx", "buf"} {
		stop[s] = struct{}{}
	}
	maxStems := cfg.MaxStems
	if maxStems <= 0 {
		maxStems = DefaultMaxCloakStems
	}
	if maxStems > config.MaxPseudonymCodeStems {
		maxStems = config.MaxPseudonymCodeStems
	}
	hash := defaultHashStem
	if cfg.HashStem != nil {
		hash = cfg.HashStem
	}
	// The enabled pack set (C060): canonical ids only; nil/empty means
	// go-only so the C050 behavior is the default for every existing
	// operator.
	enabled := make(map[string]*langSpec, 4)
	for _, l := range cfg.Languages {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "go":
			enabled["go"] = specGo
		case "python":
			enabled["python"] = specPython
		case "javascript":
			enabled["javascript"] = specJS
		case "java":
			enabled["java"] = specJava
		}
	}
	if len(enabled) == 0 {
		enabled["go"] = specGo
	}
	return &StemCloaker{salt: cfg.Salt, stop: stop, maxStems: maxStems, enabled: enabled, hashStem: hash}
}

// defaultHashStem derives the 48-bit stem id: sha256 over the salt, a
// cloak domain separator (distinct from every declared-term kind), the
// lowercase stem, and the collision-probe attempt. The attempt is only
// non-zero on a same-hex collision (unreachable at 48 bits outside the
// injected-stub pins).
func defaultHashStem(salt []byte, stem string, attempt int) string {
	sum := sha256.New()
	sum.Write(salt)
	sum.Write([]byte{0x01})
	sum.Write([]byte("stem"))
	sum.Write([]byte{0})
	sum.Write([]byte(stem))
	if attempt > 0 {
		sum.Write([]byte{byte(attempt)})
	}
	return hex.EncodeToString(sum.Sum(nil))[:12]
}

// cloakSession carries one request's cloak state. Single-goroutine by
// construction: the interceptor serializes Process under patchMu, and the
// MCP loop rescans sequentially.
type cloakSession struct {
	c       *StemCloaker
	mapping map[string]string // full cloak rendering -> full restored identifier
	stemHex map[string]string // lowercase stem -> assigned hex
	// stemCanon holds the first-seen spelling PER (stem, shape class):
	// the restore renders the class's own canonical, so a stem seen in
	// spellings of different classes (`DEFAULTTIMEOUT` and
	// `defaultTimeout`) restores each class exactly. Keyed by canonKey.
	stemCanon map[canonKey]string
	usedHex   map[string]bool // hex ids assigned this request (collision probes)
	stems     int             // distinct stems so far (the cap counter)
	maxStems  int
	// canonicalSeen records which (stem, class) canonicals are already
	// first-seen-locked (the dup-keep rule that makes the canonical
	// independent of Go's randomized map iteration in the args walker).
	canonicalSeen map[canonKey]bool
	identifiers   int
	cloaked       int
}

// canonicalKey identifies one (stem, shape class) canonical cell.
// Struct-keyed: the hot path composes it without per-occurrence string
// allocation.
type canonKey struct {
	key   string
	shape stemShape
}

// newSession opens a per-request cloak session accumulating renderings
// into mapping (the request's StemMapping).
func (c *StemCloaker) newSession(mapping map[string]string) *cloakSession {
	maxStems := c.maxStems
	if maxStems <= 0 {
		maxStems = DefaultMaxCloakStems
	}
	return &cloakSession{
		c:             c,
		mapping:       mapping,
		stemHex:       map[string]string{},
		stemCanon:     map[canonKey]string{},
		usedHex:       map[string]bool{},
		canonicalSeen: map[canonKey]bool{},
		maxStems:      maxStems,
	}
}

// cloakCode cloaks one Go code surface (a fence interior, a Go-file-shaped
// content surface, or an argument string value). Idempotent: identifiers
// already carrying the reserved cloak core pass through untouched.
func (s *cloakSession) cloakCode(text string) (string, CloakStats, error) {
	if s == nil || s.c == nil || len(text) == 0 {
		return text, CloakStats{}, nil
	}
	var fset token.FileSet
	file := fset.AddFile("cloak", fset.Base(), len(text))
	var sc scanner.Scanner
	// Mode 0: comments are skipped without tokenization (comment content
	// can never cloak) and scanner errors are dropped — fragments, diffs,
	// and snippets still scan correctly.
	sc.Init(file, []byte(text), nil, 0)

	// Pass 1: collect the surface's import names — the only reliable
	// signal for the package-qualifier exemption at token level (`pkg.Foo`
	// and `recv.field` are the same token shape). Package qualifiers keep
	// their names (API context: the model maps usage to the import list);
	// every other qualifier-position identifier is project state and
	// cloaks like any other candidate.
	importNames := collectImportNames(text, file)

	var b strings.Builder
	b.Grow(len(text) + 16)
	pos := 0 // copied so far

	// Pass 2: the cloak walk with one token of lookahead.
	pend := pendingIdent{before: token.ILLEGAL}
	before := token.ILLEGAL

	for {
		pos_, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		if err := pend.resolve(nextToken{tok: tok}, importNames, s, text, &b, &pos); err != nil {
			return text, s.stats(), err
		}
		if tok == token.IDENT {
			pend.set(file.Offset(pos_), lit, before)
		}
		before = tok
	}
	if err := pend.resolve(nextToken{}, importNames, s, text, &b, &pos); err != nil {
		return text, s.stats(), err
	}
	if pos == 0 {
		return text, s.stats(), nil
	}
	b.WriteString(text[pos:])
	return b.String(), s.stats(), nil
}

// nextToken carries the successor token of a pending identifier. The zero
// value is token.ILLEGAL — any non-PERIOD successor resolves the pending
// identifier as a normal candidate, which is exactly the EOF behavior.
type nextToken struct{ tok token.Token }

// pendingIdent is the one-token lookahead for a candidate identifier: its
// byte span, text, and the token immediately before it (the
// package-clause exemption reads it at resolve time).
type pendingIdent struct {
	start, end int
	lit        string
	before     token.Token
}

// set arms the pending identifier.
func (p *pendingIdent) set(start int, lit string, before token.Token) {
	p.start, p.end, p.lit = start, start+len(lit), lit
	p.before = before
}

// resolve applies the exemption rules to the pending identifier and
// writes its cloak when accepted. next is the successor token (zero at
// EOF); the at-pend token (the package-clause exemption) is captured at
// set() time.
func (p *pendingIdent) resolve(next nextToken, imports map[string]struct{}, s *cloakSession, text string, b *strings.Builder, pos *int) error {
	if p.start < 0 {
		return nil
	}
	start, end, lit, atPend := p.start, p.end, p.lit, p.before
	p.start, p.end, p.lit, p.before = -1, -1, "", token.ILLEGAL
	if next.tok == token.PERIOD {
		if _, isImport := imports[lit]; isImport {
			// A package qualifier: exempt per the issue's rule.
			return nil
		}
	}
	if atPend == token.PACKAGE {
		// The package clause name: exempt (the qualifier rule covers it
		// — the import paths below show the same name).
		return nil
	}
	rendering, restored, err := s.cloakIdentifier(lit)
	if err != nil {
		return err
	}
	if rendering == "" {
		return nil
	}
	b.WriteString(text[*pos:start])
	b.WriteString(rendering)
	s.mapping[rendering] = restored
	*pos = end
	s.identifiers++
	s.cloaked++
	return nil
}

// stats snapshots the session's run accounting.
func (s *cloakSession) stats() CloakStats {
	return CloakStats{Identifiers: s.identifiers, Cloaked: s.cloaked}
}

// collectImportNames scans one pass for the surface's import declarations
// and returns the local names packages are referenced by: the alias when
// one is declared, else the final path segment. A dot import contributes
// no name (its identifiers have no qualifier). Fragments without an
// import block collect nothing — receiver/variable qualifiers there cloak
// like any other candidate.
func collectImportNames(text string, file *token.File) map[string]struct{} {
	names := map[string]struct{}{}
	var sc scanner.Scanner
	sc.Init(file, []byte(text), nil, 0)
	inImports := false
	depth := 0
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			break
		}
		switch {
		case tok == token.IMPORT:
			inImports = true
		case !inImports:
			// skip
		case tok == token.LPAREN:
			depth++
		case tok == token.RPAREN:
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				inImports = false
			}
		case tok == token.SEMICOLON:
			if depth == 0 {
				inImports = false
			}
		case tok == token.IDENT:
			names[lit] = struct{}{}
		case tok == token.PERIOD:
			// dot import: no qualifier name
		case tok == token.STRING:
			names[importPathName(lit)] = struct{}{}
		}
	}
	return names
}

// importPathName extracts the referenced package name from an import
// string literal: the final path segment ("net/http" -> "http").
func importPathName(lit string) string {
	path, err := strconv.Unquote(lit)
	if err != nil {
		return ""
	}
	if idx := strings.LastIndex(path, "/"); idx >= 0 {
		path = path[idx+1:]
	}
	return path
}

// cloakIdentifier resolves one identifier occurrence (the Go path) to its
// cloak rendering and restored form. An empty rendering leaves it
// verbatim (exempt or already cloaked); a non-nil error is an operational
// failure (cap or collision-probe exhaustion — strict, fail-closed).
func (s *cloakSession) cloakIdentifier(id string) (rendering, restored string, err error) {
	return s.cloakIdentifierEx(specGo, id)
}

// cloakIdentifierEx is the language-independent decision core: affixes
// and conventional prefixes keep their shape, the stop-list and the
// pack's exempt set (builtins, the Go predeclared list) and the Python
// protocol-dunder surface never cloak, the reserved-core skip makes the
// pass idempotent, and the stem floor (three runes or fewer) keeps
// short names. The pack parameter carries only the exemption surface —
// rendering, canonical, and cap state are shared across languages, so
// one stem seen in a go fence and a python fence shares its hex.
func (s *cloakSession) cloakIdentifierEx(spec *langSpec, id string) (rendering, restored string, err error) {
	lead, core, trail := splitUnderscoreAffixes(id)
	if core == "" {
		return "", "", nil
	}
	prefix, stem := splitConventionalPrefix(core)
	if utf8.RuneCountInString(stem) <= 3 {
		return "", "", nil
	}
	if _, stop := s.c.stop[strings.ToLower(id)]; stop {
		return "", "", nil
	}
	if _, stop := s.c.stop[strings.ToLower(stem)]; stop {
		return "", "", nil
	}
	if isCloakedCore(stem) {
		// Already a cloak rendering (re-sent history, MCP rescan): skip.
		return "", "", nil
	}
	if isLangExempt(spec, strings.ToLower(id)) || isLangExempt(spec, strings.ToLower(stem)) {
		return "", "", nil
	}
	if spec.dunderExempt && pyDunderRe.MatchString(id) {
		return "", "", nil
	}

	key := strings.ToLower(stem)
	hexID, known := s.stemHex[key]
	if !known {
		var err error
		if hexID, err = s.assignStem(key, stem); err != nil {
			return "", "", err
		}
	}
	shape := stemShapeOf(stem)
	canonical := s.canonicalFor(key, shape, stem)
	// A same-class canonical restores verbatim (the identity transform):
	// the docs promise the class's first-seen canonical, and only snake's
	// ToLower would differ from it when the canonical itself carries
	// inner caps (`foo_Bar` must come back as `foo_Bar`). A DIFFERENT-
	// class occurrence keeps the class-normalized transform (the
	// recorded fidelity trade for exotic variants).
	restoredStem := canonical
	if stemShapeOf(canonical) != shape {
		restoredStem = renderRestoredStem(shape, canonical)
	}
	rendering = lead + prefix + renderCloakStem(shape, hexID) + trail
	restored = lead + prefix + restoredStem + trail
	return rendering, restored, nil
}

// isLangExempt reports whether lower (an identifier or its stripped stem,
// lowercased) sits in the pack's exempt surface.
func isLangExempt(spec *langSpec, lower string) bool {
	_, ok := spec.exempt[lower]
	return ok
}

// assignStem registers a new stem: its hex (probing deterministically past
// same-hex collisions — unreachable at 48 bits outside the injected-stub
// pins, bounded regardless) and one unit of the per-request cap. The
// per-class canonical is recorded by canonicalFor, not here: a stem's
// classes fill in as their occurrences arrive.
func (s *cloakSession) assignStem(key, stem string) (string, error) {
	if s.stems >= s.maxStems {
		return "", fmt.Errorf("identifier-stem cloak cap exceeded: %d distinct stems in one request (governance.pseudonym.code.max_stems)", s.maxStems)
	}
	for attempt := 0; ; attempt++ {
		if attempt >= 64 {
			return "", fmt.Errorf("identifier-stem cloak could not resolve a hash collision after %d probes", attempt)
		}
		hexID := s.c.hashStem(s.c.salt, key, attempt)
		if !s.usedHex[hexID] {
			s.usedHex[hexID] = true
			s.stemHex[key] = hexID
			s.stems++
			return hexID, nil
		}
	}
}

// canonicalFor locks the canonical spelling of one (stem, class) cell at
// its first occurrence and returns it — dup-keep, so the restore target
// for a class is independent of the (randomized) order the args walker
// visits values in, and a stem seen as `DEFAULTTIMEOUT` and later as
// `defaultTimeout` restores each spelling exactly.
func (s *cloakSession) canonicalFor(key string, shape stemShape, stem string) string {
	ck := canonKey{key: key, shape: shape}
	if s.canonicalSeen[ck] {
		return s.stemCanon[ck]
	}
	s.canonicalSeen[ck] = true
	s.stemCanon[ck] = stem
	return stem
}

// splitUnderscoreAffixes strips leading/trailing underscore runs from an
// identifier (the affixes re-attach around the rendering).
func splitUnderscoreAffixes(id string) (lead, core, trail string) {
	i := 0
	for i < len(id) && id[i] == '_' {
		i++
	}
	j := len(id)
	for j > i && id[j-1] == '_' {
		j--
	}
	return id[:i], id[i:j], id[j:]
}

// cloakPrefixes are the conventional prefixes stripped from an identifier
// before its stem cloaks (shape preservation: the model keeps the getter /
// setter / predicate / constructor / error-value role).
var cloakPrefixes = []string{"Get", "Set", "Is", "Has", "New", "Err"}

// splitConventionalPrefix strips a conventional prefix at a case boundary:
// the prefix must carry its conventional casing (exact `Get`/`New`/… or
// the lowercase form — an arbitrary fold like `NEWX` is a constant, not a
// constructor) and the remainder must start with an uppercase rune, so
// lookalikes keep their shape (`Errorf`, `Errno`, `island` do not lose an
// `Err`/`is`).
func splitConventionalPrefix(core string) (prefix, stem string) {
	for _, p := range cloakPrefixes {
		if len(core) <= len(p) {
			continue
		}
		head := core[:len(p)]
		if head != p && head != strings.ToLower(p) {
			continue
		}
		if r, _ := utf8.DecodeRuneInString(core[len(p):]); unicode.IsUpper(r) {
			return core[:len(p)], core[len(p):]
		}
	}
	return "", core
}

// stemShape classifies the replaced stem occurrence so the cloak preserves
// the identifier's visible case class. Six classes — the common Go casing
// families — each render a DISTINCT marker so spellings of different
// families never share a rendering (and therefore never restore to each
// other): `foobar` (zz), `fooBar` (zZ), `FooBar` (Zz), `foo_bar` (zz_),
// `FOO_BAR` (ZZ_), `FOOBAR` (ZZ). Exotic spellings WITHIN one class (a
// snake with inner caps, `foo_Bar`) share the class rendering and restore
// to the class's first-seen canonical — a recorded fidelity loss, the
// same accepted trade as the declared patcher's case variants.
type stemShape int

const (
	shapePlainLower stemShape = iota // foobar          -> zz<hex>
	shapeLowerCamel                  // fooBar          -> zZ<hex>
	shapeSnake                       // foo_bar         -> zz_<hex>
	shapeUpperCamel                  // FooBar          -> Zz<hex>
	shapeScreaming                   // FOO_BAR         -> ZZ_<HEX>
	shapeAllCaps                     // FOOBAR          -> ZZ<HEX>
)

// stemShapeOf classifies a stem spelling.
func stemShapeOf(stem string) stemShape {
	hasLower, hasUpper := false, false
	for _, r := range stem {
		switch {
		case r == '_':
			continue
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		}
	}
	hasUnderscore := strings.Contains(stem, "_")
	firstUpper := false
	if r, _ := utf8.DecodeRuneInString(stem); unicode.IsUpper(r) {
		firstUpper = true
	}
	switch {
	case hasUnderscore && !hasLower && hasUpper:
		return shapeScreaming
	case hasUnderscore:
		// Snake (all-lower, or the exotic inner-cap spelling that shares
		// the class — recorded fidelity loss).
		return shapeSnake
	case !hasUpper:
		return shapePlainLower
	case hasLower && firstUpper:
		return shapeUpperCamel
	case hasLower:
		return shapeLowerCamel
	default:
		return shapeAllCaps
	}
}

// renderCloakStem renders the cloak stem for a case class. The six
// markers are mutually distinct AND all match the reserved-core regex,
// so the idempotency skip and the response-side counting stay uniform.
func renderCloakStem(shape stemShape, hexID string) string {
	switch shape {
	case shapeLowerCamel:
		return "zZ" + hexID
	case shapeSnake:
		return "zz_" + hexID
	case shapeUpperCamel:
		return "Zz" + hexID
	case shapeScreaming:
		return "ZZ_" + strings.ToUpper(hexID)
	case shapeAllCaps:
		return "ZZ" + strings.ToUpper(hexID)
	default:
		return "zz" + hexID
	}
}

// renderRestoredStem renders the (stem, class)-canonical back in the
// occurrence's class. The class key embeds the separator style, so
// underscore families restore with their underscores and camel families
// with their boundaries; per-class locking makes the restore exact for
// every common casing family.
func renderRestoredStem(shape stemShape, canonical string) string {
	switch shape {
	case shapeSnake:
		return strings.ToLower(canonical)
	case shapeScreaming:
		return strings.ToUpper(canonical)
	case shapeAllCaps:
		return strings.ToUpper(canonical)
	case shapeUpperCamel:
		return upperFirstRune(canonical)
	case shapeLowerCamel:
		return lowerFirstRune(canonical)
	default:
		return strings.ToLower(canonical)
	}
}

func upperFirstRune(s string) string {
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[size:]
}

func lowerFirstRune(s string) string {
	if s == "" {
		return s
	}
	r, size := utf8.DecodeRuneInString(s)
	return string(unicode.ToLower(r)) + s[size:]
}

// cloakCoreRe matches the reserved cloak core: the zz/ZZ marker plus
// exactly 12 hex characters (with the snake underscore), across all six
// case classes (zz, zZ, Zz, zz_, ZZ_, ZZ).
var cloakCoreRe = regexp.MustCompile(`^[zZ][zZ]_?[0-9a-fA-F]{12}$`)

// IsCloakIdentifier reports whether id matches the reserved cloak core
// shape exactly. Production use: the candidate filter's already-cloaked
// skip (isCloakedCore) — the idempotency marker check.
func IsCloakIdentifier(id string) bool {
	return cloakCoreRe.MatchString(id)
}

// isCloakedCore reports whether a stripped identifier core carries the
// reserved cloak shape (the idempotency skip).
func isCloakedCore(core string) bool {
	return IsCloakIdentifier(core)
}

// predeclaredGoNames are the predeclared identifiers (builtins, basic
// types, constants) the cloak must never rename — renaming them would
// break both the code and the model's API knowledge. Keywords are distinct
// go/scanner token kinds and never reach this check. The map doubles as
// specGo's exempt surface (C060's isLangExempt reads it uniformly).
var predeclaredGoNames = map[string]struct{}{
	"append": {}, "any": {}, "bool": {}, "byte": {}, "cap": {}, "clear": {},
	"close": {}, "comparable": {}, "complex": {}, "complex64": {}, "complex128": {},
	"copy": {}, "delete": {}, "error": {}, "false": {}, "float32": {}, "float64": {},
	"imag": {}, "int": {}, "int8": {}, "int16": {}, "int32": {}, "int64": {},
	"iota": {}, "len": {}, "make": {}, "max": {}, "min": {}, "new": {}, "nil": {},
	"panic": {}, "print": {}, "println": {}, "real": {}, "recover": {}, "rune": {},
	"string": {}, "true": {}, "uint": {}, "uint8": {}, "uint16": {}, "uint32": {},
	"uint64": {}, "uintptr": {},
}
