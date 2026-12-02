package pipeline

import (
	"regexp"
	"strings"
)

// javaExemptNames are the java.lang/java.util surface the model needs
// bare (wrappers, collections, Object, System, Math, exceptions, the
// built-in annotation trio, common I/O types) — stored lowercase like
// every exempt surface. Round-1 review note: the java.util/IO chunk is
// bigger than Go's predeclared surface; the honest-costs doc records the
// trade (the stop_list is the lever, and the compiler-facing cost is
// over-cloaking, never a leak).
var javaExemptNames = []string{
	"String", "Object", "Integer", "Long", "Double", "Float", "Boolean",
	"Character", "Byte", "Short", "Number", "Math", "System",
	"Iterable", "Comparable", "Cloneable", "Runnable", "Thread",
	"Record", "CharSequence", "AutoCloseable", "Exception",
	"RuntimeException", "IllegalArgumentException", "IllegalStateException",
	"List", "ArrayList", "Map", "HashMap", "LinkedHashMap", "Set",
	"HashSet", "TreeMap", "Queue", "Deque", "Optional", "Stream",
	"Override", "Deprecated", "FunctionalInterface", "SuppressWarnings",
	"Scanner", "Iterator", "Comparator", "Arrays", "Objects",
	"IOException", "File", "Files", "Paths", "Pattern", "Matcher",
	"StringBuilder", "StringBuffer", "BigInteger", "BigDecimal",
}

// javaMemberExempt are the common collection/string/stream methods —
// pure API knowledge, member position only.
var javaMemberExempt = lowerSet(
	"size", "get", "add", "addAll", "set", "remove", "removeAll",
	"removeIf", "contains", "containsKey", "containsValue", "isEmpty",
	"iterator", "clear", "getOrDefault", "put", "putAll", "putIfAbsent",
	"keySet", "values", "entrySet", "stream", "forEach", "length",
	"charAt", "substring", "indexOf", "lastIndexOf", "split",
	"replace", "trim", "strip", "toLowerCase", "toUpperCase",
	"equals", "equalsIgnoreCase", "hashCode", "toString", "compare",
	"compareTo", "format", "valueOf", "parseInt", "parseLong",
	"parseDouble", "of", "ofNullable", "empty", "map", "filter",
	"collect", "count", "sorted", "distinct", "limit", "skip",
	"toList", "isPresent", "orElse", "orElseThrow", "ifPresent",
	"append", "insert", "delete", "deleteCharAt", "close", "flush",
	"read", "readLine", "write", "nextInt", "nextLine", "hasNext",
	"getKey", "getValue", "orElseGet", "min", "max", "sum", "abs",
	"round", "ceil", "floor", "sqrt", "pow", "random",
)

// specJava is the Java pack (C060, NENYA-361): `//` and `/* */` comments
// plus "..." (and `"""` text blocks) skip byte-exact — Java strings never
// embed code, so no interpolation lexing. Keywords (including the
// contextual module/record forms) never cloak; `package`/`import`
// declarations copy verbatim and contribute their dotted path's FIRST
// segment to the qualifier exemption (fully qualified `com.foo.Bar`
// references keep `com`; the middle segments and simple class names are
// project state and cloak, the same rule as Go's non-import qualifiers).
var specJava = &langSpec{
	id:             "java",
	fenceTags:      setOf("java"),
	keywords:       javaKeywords,
	exempt:         lowerSet(javaExemptNames...),
	memberExempt:   javaMemberExempt,
	lineComment:    "//",
	blockStart:     "/*",
	blockEnd:       "*/",
	importKWs:      setOf("import", "package"),
	collectImports: javaCollectImports,
	looksLikeFile:  looksLikeJavaFile,
}

var javaKeywords = setOf(
	"abstract", "assert", "boolean", "break", "byte", "case", "catch",
	"char", "class", "const", "continue", "default", "do", "double",
	"else", "enum", "exports", "extends", "false", "final", "finally",
	"float", "for", "goto", "if", "implements", "import", "instanceof",
	"int", "interface", "long", "module", "native", "new", "null",
	"open", "opens", "package", "permits", "private", "protected",
	"provides", "public", "record", "requires", "return", "sealed",
	"short", "static", "strictfp", "super", "switch", "synchronized",
	"this", "throw", "throws", "to", "transient", "transitive", "true",
	"try", "uses", "var", "void", "volatile", "while", "with", "yield",
)

// javaCollectImports parses one package/import declaration: the dotted
// path's FIRST segment is the qualifier a fully qualified reference uses
// (`com.foo.Bar` keeps `com`). Java imports carry no alias. The
// `static` marker (round-1 review fix: `import static java.util.Map.of`
// bound the name "static", collapsing the qualifier exemption entirely)
// contributes nothing — the path's first segment binds.
func javaCollectImports(stmt string) []string {
	toks := javaTokens(stmt)
	if len(toks) < 2 {
		return nil
	}
	switch toks[0] {
	case "package", "import":
		seg := toks[1]
		if seg == "static" && len(toks) > 2 {
			seg = toks[2]
		}
		if isPyTokenByte(seg[0]) {
			return []string{seg}
		}
	}
	return nil
}

// javaTokens tokenizes a package/import declaration: identifiers (kept),
// everything else (dots, stars, semicolons, the static/type markers,
// strings — none in the grammar forms) dropped.
func javaTokens(stmt string) []string {
	var toks []string
	i := 0
	for i < len(stmt) {
		c := stmt[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '.' || c == '*' || c == ';':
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

var (
	javaRePackage = regexp.MustCompile(`^package\s+[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*;\s*$`)
	javaReImport  = regexp.MustCompile(`^import\s+(?:static\s+)?[A-Za-z_]\w*(?:\.[A-Za-z_]\w*)*(?:\.\*)?\s*;`)
	javaReType    = regexp.MustCompile(`^(?:public\s+|final\s+|abstract\s+|sealed\s+|non-sealed\s+)*(?:class|interface|enum|record)\s+[A-Za-z_]\w*\s*(?:\{|extends|implements|<)`)
)

// looksLikeJavaFile reports the conservative Java file head: past
// comments and blanks, a first code line that is a package declaration,
// an import, or a type declaration with its opening brace / clause
// (word-shaped prose — "class hierarchy shown below" — does not match:
// the type name must be followed by a brace, extends/implements, or a
// generic parameter).
func looksLikeJavaFile(text string) bool {
	inBlock := false
	for _, line := range strings.Split(text, "\n") {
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
		return javaRePackage.MatchString(trimmed) || javaReImport.MatchString(trimmed) ||
			javaReType.MatchString(trimmed)
	}
	return false
}
