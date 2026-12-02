package pipeline

import (
	"testing"
)

// The language-pack walkers are hand-rolled scanners over untrusted model
// text — a non-progress loop in any branch hangs the request (the gate's
// 10-minute timeout is the last line of defense, far too late). This fuzz
// harness (seeds run as unit tests in every `go test`, mutation under
// `go test -fuzz`) mechanically exercises the stall class: every input
// must return. Every branch that consumes a construct must advance the
// cursor; the seed corpus pins the truncated/malformed shapes where such
// loops historically hide (an unpaired quote, a lone brace, a keyword at
// a boundary, mixed-language fragments).
func FuzzCloakLangWalksTerminate(f *testing.F) {
	seeds := []string{
		"```python\ndef f(x):\n    return x\n```",
		"```python\nimport a.b as c\nfrom m import (x,  # )\n    y)\n```",
		"```python\nmsg = f\"user {account_name} has {n}\"\n```",
		"```python\nx = 'unterminated\ny = 2\n```",
		"```python\nx = f\"{\n```",
		"```python\nx = f\"{{literal}} {y}\"\n```",
		"```js\nconst re = /acme+[a-z]*/g;\nconst q = `a ${b.c} ${`nested ${d}`} e`;\n```",
		"```js\nconst q = `unterminated ${x\n```",
		"```js\nconst q = `${}`; const s = 'unterminated\n```",
		"```java\nimport com.acme.Tools;\nclass T { T(int x) { this.x = x; } }\n```",
		"```java\nString s = \"unterminated\nclass X {\n```",
		"package com.acme;\nimport java.util.List;\nclass T { List<String> f() { return List.of(); } }\n",
		"#!/usr/bin/env python3\nfrom db import connect\ndef main():\n    pass\n",
		"definitely prose\nclasses of service\nimport duties apply\n",
		"```\nno language tag\n```",
		"```python\nclass\ndef\nimport\nfrom\nif\nfor\nwhile\n```",
		"```python\n___ ____ _\nx__ __x\n```",
		"```js\n$ $$ $_ $1\na$b $c$\n```",
		"```python\n# comment with 'quote and \"double\nx = 1 # trailing )\n```",
		"```java\n// /* unterminated block\nimport a.b;\n```",
		"```python\nx = (\"str\", f\"nested {d['key']}\"), (1, 2)\n```",
		"\x80\x81\x82\xff\xfe\n```python\nx = 1\n```",
		"```python\nx = 1\n```\nunterminated fence ```python\ny = 2\n",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	c := NewStemCloaker(StemCloakConfig{
		Salt:      []byte("fuzz-cloak-salt-0123456789abcdef"),
		Languages: []string{"python", "javascript", "java"},
	})
	f.Fuzz(func(t *testing.T, text string) {
		for _, lang := range []string{"python", "javascript", "java"} {
			spec := c.enabled[lang]
			sess := c.newSession(map[string]string{})
			// Termination IS the assertion; a stall fails the suite via
			// the test timeout. Correctness pins live elsewhere.
			_, _, _ = sess.cloakLangCode(text, spec)
		}
		_, _, _ = cloakTextSurface(text, c.newSession(map[string]string{}))
	})
}
