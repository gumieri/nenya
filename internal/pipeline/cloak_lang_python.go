package pipeline

import (
	"regexp"
	"strings"
)

// specPython is the Python pack (C060, NENYA-361): the hand-rolled lexer
// skips `#` comments and plain/triple strings byte-exact, lexes f-string
// interpolation fields as code (an identifier inside `f"{...}"` is as
// visible to the model as one outside), and never cloaks keywords,
// builtins, the protocol dunders (any `__name__`-shaped identifier —
// the model needs the protocol surface to reason about the code), or
// import-bound qualifiers. Conventional-prefix stripping is a Go claim
// and does not run here: snake_case names never match the camel boundary
// rule, so the shared splitter is a no-op in practice.
var specPython = &langSpec{
	id:             "python",
	fenceTags:      setOf("python", "py", "python3"),
	keywords:       pyKeywords,
	exempt:         pyExempt,
	memberExempt:   pyMemberExempt,
	dunderExempt:   true,
	lineComment:    "#",
	stringPrefixes: true,
	interpolate:    true,
	importKWs:      setOf("import", "from"),
	collectImports: pyCollectImports,
	looksLikeFile:  looksLikePythonFile,
}

var pyKeywords = setOf(
	"False", "None", "True", "and", "as", "assert", "async", "await",
	"break", "class", "continue", "def", "del", "elif", "else", "except",
	"finally", "for", "from", "global", "if", "import", "in", "is",
	"lambda", "nonlocal", "not", "or", "pass", "raise", "return", "try",
	"while", "with", "yield",
	// Soft keywords (match/case/type are identifiers in older grammar
	// positions): never cloaking them is the safe direction.
	"match", "case", "type", "self", "cls",
)

var pyExempt = mergeSets(
	pyKeywords,
	setOf(
		// Builtins (the predeclared analog).
		"abs", "aiter", "all", "anext", "any", "ascii", "bin", "bool",
		"breakpoint", "bytearray", "bytes", "callable", "chr",
		"classmethod", "compile", "complex", "delattr", "dict", "dir",
		"divmod", "enumerate", "eval", "exec", "exit", "filter", "float",
		"format", "frozenset", "getattr", "globals", "hasattr", "hash",
		"help", "hex", "id", "input", "int", "isinstance", "issubclass",
		"iter", "len", "list", "locals", "map", "max", "memoryview",
		"min", "next", "object", "oct", "open", "ord", "pow", "print",
		"property", "quit", "range", "repr", "reversed", "round", "set",
		"setattr", "slice", "sorted", "staticmethod", "str", "sum",
		"super", "tuple", "vars", "zip",
	),
	setOf(pyExemptDecorators...),
)

// pyMemberExempt are the common stdlib method names (list/dict/set/str/
// file/path/regex/requests surfaces) — no project identity, pure API
// knowledge. Member position only.
var pyMemberExempt = lowerSet(
	"append", "extend", "insert", "remove", "pop", "clear", "index",
	"count", "sort", "reverse", "copy", "get", "keys", "values",
	"items", "update", "setdefault", "fromkeys", "add", "discard",
	"difference", "intersection", "union", "issubset", "issuperset",
	"join", "split", "rsplit", "splitlines", "strip", "lstrip",
	"rstrip", "replace", "startswith", "endswith", "find", "rfind",
	"format", "format_map", "encode", "decode", "read", "readline",
	"readlines", "write", "writelines", "close", "flush", "seek",
	"tell", "truncate", "exists", "isdir", "isfile", "mkdir",
	"mkdirs", "rmdir", "unlink", "rename", "resolve", "absolute",
	"relative_to", "glob", "rglob", "iterdir", "with_suffix",
	"with_name", "group", "groups", "groupdict", "search", "match",
	"fullmatch", "sub", "subn", "findall", "finditer", "compile",
	"escape", "isupper", "islower", "isdigit", "isalpha", "isspace",
	"lower", "upper", "title", "capitalize", "casefold", "center",
	"ljust", "rjust", "zfill", "partition", "rpartition", "swapcase",
)

// pyExemptDecorators are the stdlib decorator names a python file's
// protocol surface leans on (round-1 review note: `@dataclass` /
// `@abstractmethod` cloak as bare identifiers — API knowledge the model
// needs; the honest-costs doc records the trade).
var pyExemptDecorators = []string{
	"dataclass", "abstractmethod", "overload", "cached_property",
	"wraps", "lru_cache", "total_ordering", "runtime_checkable",
}

// pyDunderRe matches the Python protocol-dunder shape.
var pyDunderRe = regexp.MustCompile(`^__[^_]+(?:_[^_]+)*__$`)

// pyCollectImports parses one Python import declaration's bound names:
// `import a.b [as x]` binds the alias when declared, else the FIRST path
// segment (`import a.b` binds `a`); `from m import (n [as y], ...)` binds
// the module's first segment plus each listed name.
func pyCollectImports(stmt string) []string {
	toks := pyTokens(stmt)
	if len(toks) == 0 {
		return nil
	}
	if toks[0] == "from" {
		return pyFromFormNames(toks)
	}
	return pyPlainFormNames(toks)
}

// pyFromFormNames parses `from <path> import <names>`: the module path's
// first segment is the qualifier (`a.b.c.x`), then each listed name binds
// its alias when declared.
func pyFromFormNames(toks []string) []string {
	var names []string
	if len(toks) > 1 {
		names = append(names, toks[1])
	}
	imp := -1
	for j := 2; j < len(toks); j++ {
		if toks[j] == "import" {
			imp = j
			break
		}
	}
	for j := imp + 1; j < len(toks); j++ {
		switch {
		case toks[j] == "*" || toks[j] == ".":
			j++ // star import / relative dots bind nothing more
		case j+1 < len(toks) && toks[j+1] == "as" && j+2 < len(toks):
			names = append(names, toks[j+2])
			j += 2
		default:
			names = append(names, toks[j])
		}
	}
	return names
}

// pyPlainFormNames parses `import <dotted> [as alias], ...` (the
// tokenizer drops commas, so path heads are adjacent tokens): the alias
// binds when declared, else the path's first segment.
func pyPlainFormNames(toks []string) []string {
	var names []string
	j := 1
	for j < len(toks) {
		head := toks[j]
		k := j + 1
		for k+1 < len(toks) && toks[k] == "." {
			k += 2 // dot + path segment
		}
		if k < len(toks) && toks[k] == "as" && k+1 < len(toks) {
			names = append(names, toks[k+1])
			j = k + 2
			continue
		}
		names = append(names, head)
		j = k
	}
	return names
}

// pyTokens tokenizes an import declaration: identifiers (kept), dots
// (kept), and everything else (parens, commas, comments, whitespace)
// dropped. Import declarations carry no strings, so the raw walk is exact
// once comments are skipped.
func pyTokens(stmt string) []string {
	var toks []string
	i := 0
	for i < len(stmt) {
		c := stmt[i]
		switch {
		case c == '#':
			i = pySkipComment(stmt, i)
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ',' || c == '(' || c == ')' || c == ';':
			i++
		case c == '.':
			toks = append(toks, ".")
			i++
		case isPyTokenByte(c):
			start := i
			for i < len(stmt) && isPyTokenByte(stmt[i]) {
				i++
			}
			toks = append(toks, stmt[start:i])
		default:
			i++
		}
	}
	return toks
}

// pySkipComment returns the index past the `#` comment starting at i.
func pySkipComment(stmt string, i int) int {
	if j := strings.IndexByte(stmt[i:], '\n'); j >= 0 {
		return i + j
	}
	return len(stmt)
}

// isPyTokenByte reports whether b continues a Python identifier in an
// import statement (ASCII letters, digits, underscore).
func isPyTokenByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

var (
	// pyReImport is EOL-anchored import GRAMMAR: comma-separated dotted
	// paths with optional aliases (round-2 hardening: prose "import the
	// csv files…" fails at the space-without-comma; `import os, sys`
	// detects). NOTE: `import (` is NOT python grammar — only the
	// from-form parenthesizes; the round-1 `^import\s*\(` alternative
	// (removed) detected invalid python and tripped on prose and
	// package-less Go import blocks (routed whole files to the python
	// pack and cloaked the Go `func` keyword).
	pyReImport = regexp.MustCompile(`^import\s+[A-Za-z_][\w.]*(?:\s+as\s+[A-Za-z_]\w*)?(?:\s*,\s*[A-Za-z_][\w.]*(?:\s+as\s+[A-Za-z_]\w*)?)*\s*(?:#.*)?$`)
	// pyReFrom is the from-form with an EOL-anchored comma name list
	// (round-2 hardening: "from here import the config" — a space
	// without a comma — fails; `from db import connect` and alias
	// clauses detect), plus the parenthesized multiline form.
	pyReFrom  = regexp.MustCompile(`^from\s+[A-Za-z_][\w.]*\s+import\s+(?:\(|\*(?:\s+.+)?|[A-Za-z_*][\w.]*?(?:\s+as\s+[A-Za-z_]\w*)?(?:\s*,\s*[A-Za-z_*][\w.]*?(?:\s+as\s+[A-Za-z_]\w*)?)*\s*(?:#.*)?$)`)
	pyReDef   = regexp.MustCompile(`^def\s+[A-Za-z_]\w*\s*\(`)
	pyReClass = regexp.MustCompile(`^class\s+[A-Za-z_]\w*(?:\([^)]*\))?:\s*(?:#.*)?$`)
	// pyReClassOpen covers multiline bases (`class WidgetConfig(BaseModel,` —
	// the paren does not close on the head line).
	pyReClassOpen = regexp.MustCompile(`^class\s+[A-Za-z_]\w*\([^)]*$`)
	// pyReDecorat matches decorator SHAPE: a dotted name with an
	// optional balanced-args tail (round-2 fix: `@app.route("/users")`
	// — argumented decorators are the canonical flask/click head), then
	// EOL or a comment. Args never contain a `)` at depth 0 in the
	// head-line approximation (a nested-paren decorator head defeats
	// detection — conservative).
	pyReDecorat = regexp.MustCompile(`^@[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*(?:\([^)]*\))?\s*(?:#.*)?$`)
)

// looksLikePythonFile reports the conservative Python file head: a python
// shebang, or — past comments, a leading docstring, and blanks — head
// code lines with import/def/class GRAMMAR (round-1 review hardening:
// prose like "import duties…", "class hierarchy: …", "@alice please…"
// cannot trip; round-2 hardening: the from-form's name list is
// EOL-comma-anchored so "from here import the config" fails, comma
// import lists and multiline class bases detect, and argumented
// decorators (`@app.route("/users")`) match their shape). A decorator
// line requires a def/class after it (stacked decorator runs allowed) —
// python grammar: a decorator is only valid attached to one.
func looksLikePythonFile(text string) bool {
	lines := strings.Split(headText(text), "\n")
	if pyShebang(lines) {
		return true
	}
	code := pyHeadCodeLines(lines)
	if len(code) == 0 {
		return false
	}
	if pyReDecorat.MatchString(code[0]) {
		// A decorator only heads a python file attached to a def/class
		// (a run of stacked decorators may precede it).
		for _, l := range code[1:] {
			if pyReDef.MatchString(l) || pyReClass.MatchString(l) || pyReClassOpen.MatchString(l) {
				return true
			}
			if !pyReDecorat.MatchString(l) {
				return false
			}
		}
		return false
	}
	return pyReImport.MatchString(code[0]) ||
		pyReFrom.MatchString(code[0]) || pyReDef.MatchString(code[0]) ||
		pyReClass.MatchString(code[0]) || pyReClassOpen.MatchString(code[0])
}

// pyShebang reports a python shebang line.
func pyShebang(lines []string) bool {
	return len(lines) > 0 && strings.HasPrefix(lines[0], "#!") && strings.Contains(lines[0], "python")
}

// pyHeadCodeLines returns the head's code lines (past blanks, comments,
// and a leading docstring), capped at four (stacked decorator runs need
// up to four: decorator, decorator, class, guard).
func pyHeadCodeLines(lines []string) []string {
	var code []string
	inDoc := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "", strings.HasPrefix(trimmed, "#"):
			continue
		case inDoc != "":
			if strings.Contains(trimmed, inDoc) {
				inDoc = ""
			}
			continue
		case strings.HasPrefix(trimmed, `"""`) || strings.HasPrefix(trimmed, `'''`):
			delim := trimmed[:3]
			if strings.Count(trimmed, delim) >= 2 && len(trimmed) > 3 {
				continue // single-line docstring
			}
			inDoc = delim
			continue
		}
		code = append(code, trimmed)
		if len(code) >= 4 {
			break
		}
	}
	return code
}

// headText bounds file-head scans (the Go detector's documented shape:
// at most 4 KiB and 64 lines) so a huge surface never pays a full Split.
func headText(text string) string {
	const maxHeadBytes = 4 << 10
	const maxHeadLines = 64
	if len(text) > maxHeadBytes {
		text = text[:maxHeadBytes]
	}
	lines := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			lines++
			if lines >= maxHeadLines {
				return text[:i+1]
			}
		}
	}
	return text
}
