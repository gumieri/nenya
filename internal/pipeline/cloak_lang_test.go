package pipeline

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
)

// C060 (NENYA-361) language packs: the identifier-stem cloak extended to
// Python, JavaScript/TypeScript, and Java code surfaces. The rendering
// machinery (salt-keyed hex, six case classes, per-(stem,class) canonical,
// reserved-core idempotency) is the C050 core and is language-independent;
// the packs contribute detection (fence tags, file heads), a hand-rolled
// lexer (zero external dependencies — comments/strings never tokenize,
// keywords never cloak), and per-language exemptions (builtins, protocol
// dunders, host globals, import qualifiers).
//
// Contracts shared with the Go pack: import/package DECLARATION lines
// copy verbatim (their bound names feed the qualifier exemption); a bound
// name keeps its name only at QUALIFIER position (followed by a selector
// dot) — a bare from-import usage is project state and cloaks; string
// literal contents never tokenize (module paths stay readable); the
// conventional Get/Set/Is/Has prefix rule is shared, so JS `isValid`
// renders `is`+`zZ<hex>`.

// newLangCloaker builds a pin cloaker with the given language packs armed.
func newLangCloaker(t *testing.T, langs ...string) *StemCloaker {
	t.Helper()
	return NewStemCloaker(StemCloakConfig{
		Salt:      []byte("c060-pin-salt-0123456789abcdef"),
		Languages: langs,
	})
}

// cloakAll runs the content-surface entry point (the production path for
// prose-with-fences and file-shaped content) and returns the output plus
// the emitted renderings.
func cloakAll(t *testing.T, c *StemCloaker, in string) (string, map[string]string) {
	t.Helper()
	mapping := map[string]string{}
	out, _, err := cloakTextSurface(in, c.newSession(mapping))
	if err != nil {
		t.Fatalf("cloak: %v", err)
	}
	return out, mapping
}

// roundTrip replaces every rendering with its restored form and requires
// the original text back byte-exact.
func roundTrip(t *testing.T, in, out string, mapping map[string]string) {
	t.Helper()
	pairs := make([]string, 0, len(mapping)*2)
	for rendering, restored := range mapping {
		pairs = append(pairs, rendering, restored)
	}
	if got := strings.NewReplacer(pairs...).Replace(out); got != in {
		t.Fatalf("round trip not byte-exact:\nwant %q\ngot  %q", in, got)
	}
}

// --- Python ---

func TestCloakStemsPythonFenceCloaks(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "reading tools/extract.py:\n```python\nimport json\nfrom acme_tools import extract_rows\n\ndef extract_rows(source_path, limit=10):\n    results = []\n    for record in load_records(source_path):\n        if record.is_valid:\n            results.append(record.payload)\n    return results[:limit]\n```\n"
	out, mapping := cloakAll(t, c, in)
	// The declaration line copies verbatim; every usage cloaks.
	for _, kept := range []string{"import json", "from acme_tools import extract_rows", "def ", "return ", "for ", "if ", "in "} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing: %q", kept, out)
		}
	}
	for _, gone := range []string{"source_path", "load_records", "record", "payload", "is_valid", "def extract_rows"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived the python fence: %q", gone, out)
		}
	}
	// Snake shape renders in the snake class.
	foundSnake := false
	for rendering := range mapping {
		if strings.Contains(rendering, "zz_") {
			foundSnake = true
		}
	}
	if !foundSnake {
		t.Errorf("no snake-class rendering emitted (python snake_case must render zz_<hex>): %v", mapping)
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsPythonFileDetected(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "#!/usr/bin/env python3\n# tooling for the acme pipeline\n\"\"\"Extract rows for the acme pipeline.\"\"\"\n\nimport pathlib\nfrom acme_db import connect\n\ndef sync_rows(batch_size=100):\n    session = connect()\n    for row in session.fetch(batch_size):\n        pathlib.Path(row.name).touch()\n"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"sync_rows", "batch_size", "def sync_rows"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived the python file cloak: %q", gone, out)
		}
	}
	for _, kept := range []string{"#!/usr/bin/env python3", "import pathlib", "from acme_db import connect", "pathlib."} {
		if !strings.Contains(out, kept) {
			t.Errorf("declaration/qualifier %q must survive: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsPythonProseNotDetected(t *testing.T) {
	c := newLangCloaker(t, "python")
	// Prose whose lines begin with code-lookalike words must not trip the
	// python file detector ("definitely" has no paren; "classes" no brace;
	// "import duties" has no import grammar).
	in := "definitely the plan:\nclasses of service below:\nimport duties apply to all shipments from acme corp\n"
	out, mapping := cloakAll(t, c, in)
	if out != in || len(mapping) != 0 {
		t.Fatalf("prose must pass through untouched: %q (%v)", out, mapping)
	}
}

func TestCloakStemsPythonImportsExempt(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "```python\nimport numpy as np\nfrom acme_db import connect, close_all\nimport acme_tools.registry\n\nmatrix = np.zeros((3, 3))\nhandle = connect(target_dsn)\nacme_tools.registry.register(matrix)\nclose_all(handle)\n```"
	out, mapping := cloakAll(t, c, in)
	for _, kept := range []string{
		"import numpy as np",                     // declaration verbatim
		"from acme_db import connect, close_all", // declaration verbatim
		"import acme_tools.registry",             // declaration verbatim
		"np.",                                    // alias qualifier
		"acme_tools.",                            // module qualifier
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing: %q", kept, out)
		}
	}
	for _, gone := range []string{"matrix", "handle", "target_dsn", "= connect(", ".register(", "close_all(handle)"} {
		if strings.Contains(out, gone) {
			t.Errorf("bare-usage identifier %q must cloak: %q", gone, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsPythonFStringInterpolates(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "```python\nmsg = f\"user {account_name} has {pending_count} items\"\nplain = \"literal {untouched_name}\"\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"account_name", "pending_count"} {
		if strings.Contains(out, gone) {
			t.Errorf("f-string interpolation field must cloak: %q (%q)", gone, out)
		}
	}
	for _, kept := range []string{"untouched_name", `f"user {`, `} has {`, `} items"`, `"literal {untouched_name}"`} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing (braces are literal syntax that stays): %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsPythonDundersAndSelfExempt(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "```python\nclass Session:\n    def __init__(self, store_path):\n        self.store_path = store_path\n\n    def __repr__(self):\n        return f\"{self.store_path!r}\"\n```"
	out, mapping := cloakAll(t, c, in)
	for _, kept := range []string{"__init__", "__repr__", "self.", "class ", "def "} {
		if !strings.Contains(out, kept) {
			t.Errorf("protocol/builtin %q must survive: %q", kept, out)
		}
	}
	for _, gone := range []string{"store_path"} {
		if strings.Contains(out, gone) {
			t.Errorf("project identifier %q must cloak: %q", gone, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// --- JavaScript / TypeScript ---

func TestCloakStemsJSFenceCloaks(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "reading src/extract.ts:\n```js\nimport { formatDate } from './utils';\nimport * as api from './acmeClient';\n\nexport function extractOrders(rawRows, maxCount) {\n  const results = [];\n  for (const row of rawRows) {\n    if (api.isValid(row)) {\n      results.push({ id: row.id, when: formatDate(row.ts) });\n    }\n  }\n  return results.slice(0, maxCount);\n}\n```\n"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"extractOrders", "rawRows", "maxCount", "results", "isValid("} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived the js fence: %q", gone, out)
		}
	}
	for _, kept := range []string{
		"import { formatDate } from './utils';", // declaration verbatim
		"import * as api from './acmeClient';",  // declaration verbatim (path string never tokenizes)
		"export function", "const ", "return ", "for (const ", "of ", "api.", ".slice(",
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsJSFenceTagVariants(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	for _, tag := range []string{"ts", "typescript", "javascript", "jsx", "tsx"} {
		in := "```" + tag + "\nconst orderTotal = computeTotal(cartItems);\n```"
		out, mapping := cloakAll(t, c, in)
		if strings.Contains(out, "orderTotal") || strings.Contains(out, "cartItems") || len(mapping) == 0 {
			t.Errorf("fence tag %q must cloak: %q (%v)", tag, out, mapping)
		}
	}
}

func TestCloakStemsJSTemplateInterpolates(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst line = `user ${accountName} has ${countItems(cart)} things`;\nconst escaped = `literal \\${not_code}`;\nconst nested = `outer ${wrap(`inner ${deepValue}`)} done`;\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"accountName", "countItems", "deepValue", "wrap("} {
		if strings.Contains(out, gone) {
			t.Errorf("template interpolation field must cloak: %q (%q)", gone, out)
		}
	}
	for _, kept := range []string{"not_code", "`user ${", "} has ${", "} things`", `literal \${not_code}`} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing (template delimiters are literal): %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsJSRegexAndDivision(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst token_re = /acme+[a-z]*/g;\nconst half = orderTotal / divisor_count;\nconst flags = row.value.replace(/[^\\w]/g, '');\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"token_re", "orderTotal", "divisor_count"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q around regex/division must cloak: %q", gone, out)
		}
	}
	for _, kept := range []string{"/acme+[a-z]*/g", "[^\\w]"} {
		if !strings.Contains(out, kept) {
			t.Errorf("regex literal body %q must never tokenize: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsTSInterfacesCloak(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```typescript\ninterface OrderRepo {\n  findById(orderId: string): Promise<OrderRow>;\n  saveAll(rows: OrderRow[]): Promise<void>;\n}\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"OrderRepo", "OrderRow", "findById", "saveAll", "orderId"} {
		if strings.Contains(out, gone) {
			t.Errorf("TS declaration identifier %q must cloak: %q", gone, out)
		}
	}
	for _, kept := range []string{"interface ", "string", "Promise<", "void"} {
		if !strings.Contains(out, kept) {
			t.Errorf("TS builtin/type %q must survive: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// --- Java ---

func TestCloakStemsJavaFenceCloaks(t *testing.T) {
	c := newLangCloaker(t, "java")
	in := "```java\nimport com.acme.tools.PartCatalog;\n\npublic class WrenchService {\n    private final PartCatalog catalog;\n\n    public WrenchService(PartCatalog catalog) {\n        this.catalog = catalog;\n    }\n\n    public List<Wrench> findFits(PartSpec spec) {\n        return catalog.matchFits(spec);\n    }\n}\n```\n"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"class WrenchService", "findFits", "PartSpec", "matchFits", "PartCatalog catalog", "WrenchService("} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived the java fence: %q", gone, out)
		}
	}
	for _, kept := range []string{
		"import com.acme.tools.PartCatalog;", // declaration verbatim (path segments never tokenize)
		"public class", "private final", "return ", "this.", "List<",
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsJavaFileDetected(t *testing.T) {
	c := newLangCloaker(t, "java")
	in := "package com.acme.tools;\n\nimport java.util.List;\n\npublic final class BatchRunner {\n    private final int batchSize;\n\n    public BatchRunner(int batchSize) {\n        this.batchSize = batchSize;\n    }\n\n    public List<String> runAll() {\n        return List.of();\n    }\n}\n"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"BatchRunner", "batchSize", "runAll"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived the java file cloak: %q", gone, out)
		}
	}
	for _, kept := range []string{"package com.acme.tools;", "import java.util.List;", "List.of()", "String"} {
		if !strings.Contains(out, kept) {
			t.Errorf("package/stdlib reference %q must survive: %q", kept, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsJavaProseNotDetected(t *testing.T) {
	c := newLangCloaker(t, "java")
	in := "class hierarchy shown below:\nimport duties are levied on acme corp shipments;\npackage handling is manual today\n"
	out, mapping := cloakAll(t, c, in)
	if out != in || len(mapping) != 0 {
		t.Fatalf("prose must pass through untouched: %q (%v)", out, mapping)
	}
}

// Round-1 review pins — detector prose guards (the CRITICAL family):
// ordinary chat prose must never trip file detection when packs are
// armed. Each repro was hex-corrupting 2-7 prose words pre-fix.
func TestCloakStemsProseDetectionGuards(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript", "java")
	for _, tc := range []struct {
		name, in string
	}{
		{"at-mention", "@alice please review the deployment_script in staging\nthanks"},
		{"import-opener", "import the csv files before running the loader"},
		{"export-opener", "export the report to the board by friday"},
		{"class-colon", "class hierarchy: what matters below"},
	} {
		out, mapping := cloakAll(t, c, tc.in)
		if out != tc.in || len(mapping) != 0 {
			t.Errorf("%s: prose must pass through untouched: %q (%v)", tc.name, out, mapping)
		}
	}
	// Positive: a decorator-headed python file still detects (decorator
	// shape + following def/class — the python grammar).
	in := "@dataclass\nclass RowBatch:\n    batch_size: int\n"
	out, mapping := cloakAll(t, c, in)
	if strings.Contains(out, "RowBatch") || len(mapping) == 0 {
		t.Errorf("decorator+class head must detect: %q (%v)", out, mapping)
	}
}

// Round-1 review pin (HIGH): a regex literal's flag list is letters only
// — the number-run byte class swallowed `.member` chains after a regex
// and every chained member escaped the cloak.
func TestCloakStemsRegexFlagBoundary(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst ok = /acme+/.projectValidate(input_value);\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"projectValidate", "input_value"} {
		if strings.Contains(out, gone) {
			t.Errorf("member chained to a regex literal must cloak: %q (%v)", gone, mapping)
		}
	}
	if !strings.Contains(out, "/acme+/") || len(mapping) == 0 {
		t.Errorf("regex body must survive verbatim and the rest cloak: %q", out)
	}
	roundTrip(t, in, out, mapping)
}

// Round-1 review pin (MED): a decimal literal followed by a method chain
// (valid JS) — the number run must stop at the terminating dot.
func TestCloakStemsNumberMethodChain(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst scaled = 3.14.projectCompute(base_value);\n```"
	out, mapping := cloakAll(t, c, in)
	if strings.Contains(out, "projectCompute") || strings.Contains(out, "base_value") {
		t.Errorf("member chained to a decimal literal must cloak: %q (%v)", out, mapping)
	}
	if !strings.Contains(out, "3.14.") || len(mapping) == 0 {
		t.Errorf("the decimal literal and its selector must survive: %q", out)
	}
	roundTrip(t, in, out, mapping)
}

// Round-1 review pin (LOW): a trailing-dot float (`5.`) must not read as
// a selector for the next line's identifiers — `index` sits in the
// member-exempt surface and escaped the cloak.
func TestCloakStemsFloatTrailingDot(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "```python\nscale = 5.\nindex = load_index_data()\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"scale", "index", "load_index_data"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q must cloak (the float's dot is not a selector): %q (%v)", gone, out, mapping)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// Round-1 review pin (MED): python's literal `{{...}}` escape — the
// contract was inverted and the literal text cloaked. The literal text
// MUST survive; only a real field cloaks.
func TestCloakStemsFStringBraceEscape(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "```python\nmsg = f\"{{literal_frame_name}} for {account_name}\"\n```"
	out, mapping := cloakAll(t, c, in)
	for _, kept := range []string{"{{literal_frame_name}}", "f\"", " for "} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing (the {{...}} escape is literal text): %q", kept, out)
		}
	}
	if strings.Contains(out, "account_name") {
		t.Errorf("the real field must cloak: %q", out)
	}
	if len(mapping) != 1 {
		t.Fatalf("exactly one real field must cloak: %v (%q)", mapping, out)
	}
	roundTrip(t, in, out, mapping)
}

// Round-1 review pin (MED): a truncated ```python block followed by a
// ```java line — the tagged line can never be a close; the python
// interior extends to just before it and the java block cloaks too.
func TestCloakStemsTaggedCloseRePairs(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript", "java")
	in := "```python\ndef extract_rows(src):\n    return src\n```java\nclass RowLoader {}\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"extract_rows", "RowLoader"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q survived (tagged fence lines must re-pair): %q (%v)", gone, out, mapping)
		}
	}
	if !strings.Contains(out, "class ") || !strings.Contains(out, "return ") {
		t.Errorf("keywords must survive in both interiors: %q", out)
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// Round-1 review pin (MED): `import static` binds the path's first
// segment, not the static marker (pre-fix it bound "static" and the
// qualifier exemption collapsed for the whole surface). The middle
// segments (`util`) cloak — the documented fully-qualified-reference
// trade. The local binding uses a name clear of the exempt surface
// (a variable named `scanner` keeps its name: the exemption is
// name-based, the accepted predeclared-ambiguity class).
func TestCloakStemsJavaStaticImport(t *testing.T) {
	c := newLangCloaker(t, "java")
	in := "```java\nimport static java.util.Map.of;\n\njava.util.Scanner inputSource = new java.util.Scanner(System.in);\n```"
	out, mapping := cloakAll(t, c, in)
	for _, kept := range []string{
		"import static java.util.Map.of;", // declaration verbatim
		"new java.",                       // the bound qualifier survives
		"Scanner",                         // exempt surface
		"System.in",
	} {
		if !strings.Contains(out, kept) {
			t.Errorf("expected survivor %q missing: %q", kept, out)
		}
	}
	if strings.Contains(out, "inputSource") {
		t.Errorf("the local binding must cloak: %q (%v)", out, mapping)
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// Round-2 review pins — regressions the round-1 fixes introduced.

// N1 [HIGH]: `import (` is NOT python grammar (only from-imports
// parenthesize); the round-1 paren alternative detected invalid python
// and tripped on prose and package-less Go import blocks (routing a Go
// fragment to the python pack and cloaking the `func` keyword).
func TestCloakStemsPythonImportParenNotGrammar(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript", "java")
	for _, tc := range []struct{ name, in string }{
		{"prose-paren", "import (and adapt) the modules below:\nthe loader_helper runs first"},
		{"go-fragment", "import (\n\"net/http\"\n)\n\nfunc handlerFunc(w writer, r request) {\n    serve(w, r)\n}"},
	} {
		out, mapping := cloakAll(t, c, tc.in)
		if out != tc.in || len(mapping) != 0 {
			t.Errorf("%s: must pass through untouched (import-paren is not python grammar): %q (%v)", tc.name, out, mapping)
		}
	}
}

// N2 [HIGH]: walkTemplate's backtick triple-quote guard — a ``` in JS
// code is a fence artifact; pre-fix it opened a bogus "template" that
// swallowed the rest of the surface raw (zero cloaking = leak).
func TestCloakStemsJSBacktickTripleNotTemplate(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst tpl = ```;\nproject_value = normalize_value(tpl);\nconst done_flag = true;\n```"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"project_value", "normalize_value", "done_flag"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q must cloak (a ``` in JS code is not a template open): %q (%v)", gone, out, mapping)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// N3 [MED]: a numeric-literal receiver with an ADJACENT dot keeps its
// member exemption (`3.14.toFixed(2)` — valid JS); only the
// whitespace-separated float-then-line shape loses it.
func TestCloakStemsNumericLiteralMethodCall(t *testing.T) {
	c := newLangCloaker(t, "javascript")
	in := "```js\nconst precise = 3.14.toFixed(2);\nconst scaled = 5.\nindex_value = rescale(scaled);\n```"
	out, mapping := cloakAll(t, c, in)
	if !strings.Contains(out, ".toFixed(") {
		t.Errorf("the adjacent numeric-literal method call must keep its exemption: %q (%v)", out, mapping)
	}
	for _, gone := range []string{"precise", "index_value", "rescale"} {
		if strings.Contains(out, gone) {
			t.Errorf("identifier %q must cloak: %q (%v)", gone, out, mapping)
		}
	}
	roundTrip(t, in, out, mapping)
}

// N4 [MED]: argumented decorators are the canonical flask/click file
// head — the shape regex must allow a balanced-args tail.
func TestCloakStemsPythonArgumentedDecoratorDetects(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "@app.route(\"/users\")\ndef list_users():\n    return render(user_rows)\n"
	out, mapping := cloakAll(t, c, in)
	for _, gone := range []string{"list_users", "user_rows", "render("} {
		if strings.Contains(out, gone) {
			t.Errorf("%q must cloak (an argumented-decorator head must detect the whole file): %q (%v)", gone, out, mapping)
		}
	}
	// The decorator's member (`route`) follows the normal member rule —
	// it is not on the stdlib exempt surface, so it cloaks (the
	// documented framework-API trade; `@app` keeps its name via the
	// stem floor).
	if !strings.Contains(out, "@app.") || !strings.Contains(out, "def ") {
		t.Errorf("decorator skeleton must survive: %q", out)
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// N6 [LOW]: the from-form's name list is EOL-comma-anchored — a
// sentence-initial "from X import Y Z" (space, no comma) is prose.
func TestCloakStemsPythonFromSentenceProse(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript", "java")
	in := "from here import the config\n"
	out, mapping := cloakAll(t, c, in)
	if out != in || len(mapping) != 0 {
		t.Fatalf("prose from-sentence must pass through: %q (%v)", out, mapping)
	}
	// Real heads still detect: comma lists, aliases, paren form.
	for _, tc := range []string{
		"from db import connect\nsession = connect()\n",
		"from acme_db import connect, close_all\nhandle = connect()\n",
		"from json import dumps as to_text\npayload = to_text(row)\n",
		"from config.defaults import (\n    TIMEOUT,\n)\nrun(TIMEOUT)\n",
	} {
		out, mapping := cloakAll(t, c, tc)
		if len(mapping) == 0 {
			t.Errorf("python head %q must detect: %q", tc, out)
		}
	}
}

// N7 [LOW]: the idiomatic shapes the head scan now covers — comma
// imports, stacked decorators, multiline class bases, multiline js
// imports.
func TestCloakStemsHeadScanIdiomaticShapes(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript")
	for _, tc := range []struct{ name, in string }{
		{"comma-imports", "import os, sys\nfrom pathlib import Path\nroot_dir = Path(os.getcwd())\n"},
		{"stacked-decorators", "@cache\n@dataclass\nclass RowBatch:\n    batch_size: int\n"},
		{"multiline-bases", "class WidgetConfig(BaseModel,\n                   metaclass=ConfigMeta):\n    layout_mode: str\n"},
		{"multiline-js-import", "import {\n  formatDate,\n} from './utils';\nconst stamped = formatDate(now_value);\n"},
	} {
		_, mapping := cloakAll(t, c, tc.in)
		if len(mapping) == 0 {
			t.Errorf("%s: the idiomatic head must detect: %q (%v)", tc.name, tc.in, mapping)
		}
	}
}

// Round-3 review pin (LOW, recorded boundary): package-internal
// RELATIVE imports do not trip file detection — the module grammar
// requires a leading identifier, so `from . import base` heads miss the
// whole-file bonus surface (fences fully cover them; the conservative
// miss is documented, not accidental).
func TestCloakStemsPythonRelativeImportBoundary(t *testing.T) {
	c := newLangCloaker(t, "python")
	in := "from . import base\nfrom .rel import helper\nvalue = base.load()\n"
	out, mapping := cloakAll(t, c, in)
	if out != in || len(mapping) != 0 {
		t.Fatalf("the relative-import head must miss detection (recorded boundary): %q (%v)", out, mapping)
	}
	// The same code inside a fence cloaks — the boundary only concerns
	// whole-file detection.
	fenced := "```python\n" + in + "```"
	outF, mappingF := cloakAll(t, c, fenced)
	if len(mappingF) == 0 || strings.Contains(outF, "value = base.load()") {
		t.Errorf("the fenced equivalent must cloak: %q (%v)", outF, mappingF)
	}
}

// --- cross-language invariants ---

func TestCloakStemsLanguagesDefaultGoOnly(t *testing.T) {
	// Default (no languages configured) is exactly the C050 behavior:
	// go surfaces cloak, every other language stays untouched.
	c := newLangCloaker(t)
	inGo := "```go\nfunc ExtractRows(rows []Row) []Row { return rows }\n```"
	outGo, mGo := cloakAll(t, c, inGo)
	if strings.Contains(outGo, "ExtractRows") || len(mGo) == 0 {
		t.Fatalf("go fence must cloak by default: %q", outGo)
	}
	inPy := "```python\ndef extract_rows(rows):\n    return rows\n```"
	outPy, mPy := cloakAll(t, c, inPy)
	if outPy != inPy || len(mPy) != 0 {
		t.Fatalf("python fence must stay untouched by default: %q (%v)", outPy, mPy)
	}
	inJs := "```js\nconst extractRows = (rows) => rows;\n```"
	outJs, mJs := cloakAll(t, c, inJs)
	if outJs != inJs || len(mJs) != 0 {
		t.Fatalf("js fence must stay untouched by default: %q (%v)", outJs, mJs)
	}
}

func TestCloakStemsCrossLanguageSharedStem(t *testing.T) {
	// One request, one stem in a go fence and a python fence: the hex is
	// shared (stem identity, the declared-patcher property) while each
	// occurrence renders in its own case class and restores exactly.
	c := newLangCloaker(t, "go", "python")
	in := "```go\nrows := ExtractRows(source)\n```\n```python\nrows = extract_rows(source)\n```"
	out, mapping := cloakAll(t, c, in)
	if strings.Contains(out, "ExtractRows") || strings.Contains(out, "extract_rows(") {
		t.Fatalf("both occurrences must cloak: %q", out)
	}
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsLangRoundTripAll(t *testing.T) {
	c := newLangCloaker(t, "go", "python", "javascript", "java")
	in := "```go\nserver := NewServer(maxRows)\n```\n```python\nserver = build_server(max_rows)\n```\n```js\nconst server = buildServer(maxRows);\n```\n```java\nvar server = new BatchServer(maxRows);\n```"
	out, mapping := cloakAll(t, c, in)
	roundTrip(t, in, out, mapping)
}

func TestCloakStemsLangIdempotent(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript", "java")
	in := "```python\ndef extract_rows(source_path):\n    return load_rows(source_path)\n```\n```js\nconst extractRows = (sourcePath) => loadRows(sourcePath);\n```\n```java\nList<Row> extractRows(String sourcePath) { return loadRows(sourcePath); }\n```"
	once, _ := cloakAll(t, c, in)
	twice, m2 := cloakAll(t, c, once)
	if twice != once || len(m2) != 0 {
		t.Fatalf("re-cloak must be a no-op (idempotency):\nonce  %q\ntwice %q (%v)", once, twice, m2)
	}
}

// Member position: stdlib METHOD names keep their names (pure API
// knowledge, no project identity), while a project method next to them
// cloaks. Bare identifiers with the same spelling are NOT exempt — the
// exemption is position-scoped.
func TestCloakStemsMemberExemptPosition(t *testing.T) {
	c := newLangCloaker(t, "python", "javascript")
	in := "```python\nmerged = base_rows.extend(extra_rows)\nrows_append(merged)\n```\n```js\nconst sortedRows = allRows.toSorted(compareFn);\nsortRows(allRows);\n```"
	out, mapping := cloakAll(t, c, in)
	for _, kept := range []string{".extend(", ".toSorted("} {
		if !strings.Contains(out, kept) {
			t.Errorf("stdlib method %q must survive in member position: %q", kept, out)
		}
	}
	for _, gone := range []string{"base_rows", "extra_rows", "rows_append", "sortedRows", "allRows", "compareFn", "sortRows"} {
		if strings.Contains(out, gone) {
			t.Errorf("project identifier %q must cloak: %q", gone, out)
		}
	}
	if len(mapping) == 0 {
		t.Fatal("nothing cloaked")
	}
	roundTrip(t, in, out, mapping)
}

// Tool-call argument string values cloak under the same pack detection —
// the C050 args walker is language-independent end to end. The changed
// document re-encodes canonically (the C020 contract), so the round trip
// compares the restored VALUE, not the raw JSON formatting.
func TestCloakStemsLangToolCallArgs(t *testing.T) {
	c := newLangCloaker(t, "python")
	src := "def extract_rows(source_path):\n    return load_rows(source_path)\n"
	args := `{"file_path": "tools/extract.py", "new_source": ` + strconv.Quote(src) + `, "note": "plain prose"}`
	sess := c.newSession(map[string]string{})
	out, subs, err := cloakArgsString(args, sess, func(s string) string { return s })
	if err != nil {
		t.Fatalf("cloakArgsString: %v", err)
	}
	if subs == 0 {
		t.Fatal("nothing cloaked in args")
	}
	if strings.Contains(out, "extract_rows") || strings.Contains(out, "load_rows") || strings.Contains(out, "source_path") {
		t.Errorf("Go-shaped python source inside args must cloak: %q", out)
	}
	if !strings.Contains(out, "plain prose") || !strings.Contains(out, "tools/extract.py") {
		t.Errorf("non-code string values and keys must survive: %q", out)
	}
	// The restored value must be the original source, byte-exact.
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("re-encoded args are not valid JSON: %v", err)
	}
	pairs := make([]string, 0, len(sess.mapping)*2)
	for rendering, restored := range sess.mapping {
		pairs = append(pairs, rendering, restored)
	}
	got := strings.NewReplacer(pairs...).Replace(doc["new_source"].(string))
	if got != src {
		t.Fatalf("restored new_source not byte-exact:\nwant %q\ngot  %q", src, got)
	}
}
