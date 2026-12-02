package pipeline

import (
	"regexp"
	"strings"
)

// specJS is the JavaScript/TypeScript pack (C060, NENYA-361): `//` and
// `/* */` comments plus '...', "...", and `...` strings skip byte-exact;
// template-literal interpolation fields (`${...}`) lex as code (an
// identifier inside a template is as visible to the model as one outside;
// the nested-template recursion is depth-capped and degrades to a raw
// brace-counted copy beyond the cap); regex literals use the standard
// lookahead heuristic so their bodies never tokenize; `$` is an
// identifier character. TypeScript is a superset at token level —
// interface/type/generics lex as ordinary identifiers and operators — so
// one pack serves js/ts/jsx/tsx.
var specJS = &langSpec{
	id:             "javascript",
	fenceTags:      setOf("js", "javascript", "jsx", "node", "mjs", "cjs", "ts", "typescript", "tsx", "mts", "cts"),
	keywords:       jsKeywords,
	exempt:         jsExempt,
	memberExempt:   jsMemberExempt,
	lineComment:    "//",
	blockStart:     "/*",
	blockEnd:       "*/",
	dollar:         true,
	interpolate:    true,
	regexLit:       true,
	importKWs:      setOf("import"),
	collectImports: jsCollectImports,
	looksLikeFile:  looksLikeJSFile,
}

var jsKeywords = setOf(
	"abstract", "any", "as", "asserts", "async", "await", "boolean",
	"break", "case", "catch", "class", "continue", "const", "constructor",
	"debugger", "declare", "default", "delete", "do", "else", "enum",
	"export", "extends", "false", "finally", "for", "from", "function",
	"get", "if", "implements", "import", "in", "infer", "instanceof",
	"interface", "is", "keyof", "let", "namespace", "never", "new",
	"null", "number", "of", "object", "package", "private", "protected",
	"public", "readonly", "return", "satisfies", "set", "static",
	"string", "super", "switch", "symbol", "this", "throw", "true",
	"type", "typeof", "undefined", "unknown", "var", "void", "while",
	"yield",
)

// jsExemptNames are the runtime globals and global constructors that are
// NOT keywords — the predeclared analog: the model needs the host-API
// surface to reason about the code. Stored lowercase (the exempt check
// compares the lowercased identifier).
var jsExemptNames = []string{
	"NaN", "Infinity", "arguments", "globalThis", "console",
	"window", "document", "navigator", "require", "module",
	"exports", "process",
	"Math", "JSON", "Object", "Array", "String", "Number", "Boolean",
	"Promise", "Map", "Set", "WeakMap", "WeakSet", "Date", "RegExp",
	"Error", "Symbol", "BigInt", "Reflect", "Proxy", "URL",
}

var jsExempt = lowerSet(jsExemptNames...)

// jsMemberExempt are the common prototype methods (Array/String/Object/
// Map/Set/JSON/Promise/RegExp surfaces) — pure API knowledge, member
// position only.
var jsMemberExempt = lowerSet(
	"push", "pop", "shift", "unshift", "slice", "splice", "concat",
	"join", "reverse", "sort", "toSorted", "toReversed", "filter",
	"map", "forEach", "reduce", "reduceRight", "find", "findIndex",
	"findLast", "findLastIndex", "some", "every", "includes",
	"indexOf", "lastIndexOf", "keys", "values", "entries", "fill",
	"flat", "flatMap", "at", "toString", "toLocaleString", "valueOf",
	"charAt", "charCodeAt", "codePointAt", "toLowerCase",
	"toUpperCase", "trim", "trimStart", "trimEnd", "split", "replace",
	"replaceAll", "match", "matchAll", "padStart", "padEnd", "repeat",
	"substring", "substr", "toFixed", "toPrecision", "has", "hasOwn",
	"add", "delete", "clear", "set", "get", "then", "catch", "finally",
	"all", "allSettled", "any", "race", "resolve", "reject", "test",
	"exec", "apply", "bind", "call", "stringify", "parse", "assign",
	"create", "defineProperty", "freeze", "from", "fromEntries", "now",
	"isArray", "setTimeout", "setInterval", "log", "error", "warn",
	"info", "debug", "fetch", "json", "text", "blob", "arrayBuffer",
)

// jsCollectImports parses one import declaration's bound names: the
// default binding, `{ a, b as c }` named bindings, and `* as ns`
// namespaces. `import type` (TS) contributes like a plain import. The
// module path string contributes nothing — JS module references are the
// local bindings.
func jsCollectImports(stmt string) []string {
	toks := jsTokens(stmt)
	if len(toks) == 0 || toks[0] != "import" {
		return nil
	}
	var names []string
	j := 1
	if j < len(toks) && toks[j] == "type" {
		j++ // TS import-type marker
	}
	// Default binding (a plain identifier before `,` / `{` / `*`).
	if j < len(toks) && isJSBindingIdent(toks[j]) {
		names = append(names, toks[j])
		j++
	}
	for ; j < len(toks); j++ {
		switch toks[j] {
		case "*":
			// * as ns
			if j+2 < len(toks) && toks[j+1] == "as" {
				names = append(names, toks[j+2])
				j += 2
			}
		case "{":
			name, next := jsNamedBindings(toks, j)
			names = append(names, name...)
			j = next
		case "as", "from":
			return names
		}
	}
	return names
}

// jsNamedBindings parses the `{ a, b as c }` brace list starting at open,
// returning the bound names and the index of the closing brace.
func jsNamedBindings(toks []string, open int) ([]string, int) {
	var names []string
	for j := open + 1; j < len(toks) && toks[j] != "}"; j++ {
		switch {
		case toks[j] == "type":
			// TS named type-import marker
		case j+1 < len(toks) && toks[j+1] == "as" && j+2 < len(toks) && toks[j+2] != "}":
			names = append(names, toks[j+2])
			j += 2
		default:
			names = append(names, toks[j])
		}
	}
	for ; open < len(toks); open++ {
		if toks[open] == "}" {
			return names, open
		}
	}
	return names, len(toks) - 1
}

// isJSBindingIdent reports whether tok is a plain identifier binding (not
// punctuation or a keyword marker).
func isJSBindingIdent(tok string) bool {
	if tok == "" || tok == "{" || tok == "}" || tok == "*" {
		return false
	}
	return true
}

// jsTokenPunct is the punctuation set jsTokens drops.
const jsTokenPunct = " \t\n\r,;()."

// jsTokens tokenizes an import declaration: identifiers (kept), braces
// and `*` (kept), everything else (commas, semicolons, parens, strings,
// dots) dropped.
func jsTokens(stmt string) []string {
	var toks []string
	i := 0
	for i < len(stmt) {
		c := stmt[i]
		switch {
		case strings.IndexByte(jsTokenPunct, c) >= 0:
			i++
		case c == '"' || c == '\'' || c == '`':
			i = jsSkipString(stmt, i)
		case c == '{' || c == '}' || c == '*':
			toks = append(toks, string(c))
			i++
		case isPyTokenByte(c) || c == '$':
			start := i
			for i < len(stmt) && (isPyTokenByte(stmt[i]) || stmt[i] == '$') {
				i++
			}
			toks = append(toks, stmt[start:i])
		default:
			i++
		}
	}
	return toks
}

// jsSkipString returns the index past the string opening at i (escape
// aware; unterminated runs to the end).
func jsSkipString(stmt string, i int) int {
	q := stmt[i]
	j := i + 1
	for j < len(stmt) {
		if stmt[j] == '\\' {
			j += 2
			continue
		}
		if stmt[j] == q {
			return j + 1
		}
		j++
	}
	return len(stmt)
}

var (
	// jsReImport matches IMPORT grammar: a from-clause with a quoted
	// module, a bare quoted module, or a named-import brace (prose
	// "import the csv files before running…" cannot trip).
	jsReImport = regexp.MustCompile(`^import\s+(?:type\s+)?(?:(?:[\w$]+\s*,\s*)?(?:\{|\*\s+as\s+[\w$]+)[^;]*?from\s*['"]|[\w$]+\s+from\s*['"]|['"])`)
	// jsReImportOpen matches a multiline named-import head (`import {` /
	// `import type {` / `import d, {` with the list on the following
	// lines — round-2 addition for the idiomatic prettier shape).
	jsReImportOpen = regexp.MustCompile(`^import\s+(?:type\s+)?(?:[\w$]+\s*,\s*)?\{\s*$`)
	// jsReExport matches an EXPORT followed by a declaration keyword or
	// a brace (prose "export the report to the board…" cannot trip).
	jsReExport      = regexp.MustCompile(`^export\s+(?:default\b|const\b|let\b|var\b|function\b|class\b|interface\b|type\b|enum\b|abstract\b|async\b|declare\b|\{|\*)`)
	jsReUseStrict   = regexp.MustCompile(`^(?:'|"|)use strict(?:'|");?\s*$`)
	jsReNodeShebang = regexp.MustCompile(`^#!.*\b(?:node|deno|bun)\b`)
	jsReRequireHead = regexp.MustCompile(`^(?:const|let|var)\s+[A-Za-z_$][\w$]*\s*=\s*require\s*\(`)
)

// looksLikeJSFile reports the conservative JS/TS file head: past comments
// and blanks, a first code line with import grammar, an export followed
// by a declaration keyword or brace, a use-strict directive, a
// node-family shebang, or a require assignment.
func looksLikeJSFile(text string) bool {
	inBlock := false
	for _, line := range strings.Split(headText(text), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case inBlock:
			if strings.Contains(trimmed, "*/") {
				inBlock = false
			}
			continue
		case trimmed == "", strings.HasPrefix(trimmed, "//"):
			continue
		case strings.HasPrefix(trimmed, "/*"):
			if !strings.Contains(trimmed, "*/") {
				inBlock = true
			}
			continue
		}
		return jsReImport.MatchString(trimmed) || jsReImportOpen.MatchString(trimmed) ||
			jsReExport.MatchString(trimmed) ||
			jsReUseStrict.MatchString(trimmed) || jsReNodeShebang.MatchString(trimmed) ||
			jsReRequireHead.MatchString(trimmed)
	}
	return false
}
