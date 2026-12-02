package pipeline

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// processMessageCodeAndArgs applies the C050 surfaces to one message:
// Go-file/fence cloaking on the content surfaces (when a cloak session is
// armed), and the tool-call arguments pass — JSON string values always
// take the declared-term patch through a proper decode/re-encode (the
// C020 flat-args boundary closed for decode-re-encodeable JSON, the same
// channel C030 already restores; non-JSON arguments degrade to the flat
// patch) plus the cloak when armed. Idempotency: already-cloaked
// identifiers carry the reserved shape and pass through; declared
// pseudonyms contain no declared terms; a changed document re-encodes
// canonically, an unchanged one byte-exact.
func processMessageCodeAndArgs(msg map[string]any, sess *cloakSession, patch func(string) string) (cloaked int, changed bool, err error) {
	cloaked, err = cloakMessageContent(msg, sess)
	if err != nil {
		return cloaked, changed, err
	}
	calls, ok := msg["tool_calls"].([]any)
	if !ok {
		return cloaked, changed, nil
	}
	for _, callRaw := range calls {
		call, ok := callRaw.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := call["function"].(map[string]any)
		if !ok {
			continue
		}
		args, ok := fn["arguments"].(string)
		if !ok || args == "" {
			continue
		}
		// The declared substitutions inside args are counted by the
		// caller's patch closure (the same label-delta accounting as the
		// body pass) — this walk returns only the cloak substitutions.
		out, subs, err := cloakArgsString(args, sess, patch)
		if err != nil {
			return cloaked, changed, err
		}
		if out != args {
			fn["arguments"] = out
			cloaked += subs
			changed = true
		}
	}
	return cloaked, changed, nil
}

// cloakMessageContent cloaks the message's Go code content surfaces — the
// plain-string content and the text parts of multimodal arrays. No-op
// without an armed cloak session.
func cloakMessageContent(msg map[string]any, sess *cloakSession) (int, error) {
	if sess == nil {
		return 0, nil
	}
	subs := 0
	switch c := msg["content"].(type) {
	case string:
		if c == "" {
			return subs, nil
		}
		out, n, err := cloakTextSurface(c, sess)
		if err != nil {
			return subs, err
		}
		if out != c {
			msg["content"] = out
			subs += n
		}
	case []any:
		for _, partRaw := range c {
			part, ok := partRaw.(map[string]any)
			if !ok || part["type"] != "text" {
				continue
			}
			text, ok := part["text"].(string)
			if !ok || text == "" {
				continue
			}
			out, n, err := cloakTextSurface(text, sess)
			if err != nil {
				return subs, err
			}
			if out != text {
				part["text"] = out
				subs += n
			}
		}
	}
	return subs, nil
}

// cloakTextSurface cloaks one text surface: a code-file-shaped whole
// content under any enabled pack (C060 — Go, Java, Python, JS/TS, the
// strongest head signal first), else the interiors of enabled-language
// fences. Prose passes through.
func cloakTextSurface(text string, sess *cloakSession) (string, int, error) {
	if sess != nil && sess.c != nil {
		if spec := detectFileLanguage(text, sess.c.enabled); spec != nil {
			out, st, err := sess.cloakBySpec(spec, text)
			return out, st.Cloaked, err
		}
	}
	return cloakFences(text, sess)
}

// cloakBySpec routes a whole surface to its pack: Go keeps the stdlib
// scanner (go/scanner, mode 0), the hand-rolled packs run the C060 lexer.
func (s *cloakSession) cloakBySpec(spec *langSpec, text string) (string, CloakStats, error) {
	if spec == specGo {
		return s.cloakCode(text)
	}
	return s.cloakLangCode(text, spec)
}

// cloakFences cloaks the interiors of the text's enabled-language-tagged
// fences, leaving prose and non-enabled fences byte-exact. Pairing is
// cloak-local and starts at the FIRST fence line: a dangling trailing
// open fence (a truncated tool result ending mid-block — a common real
// shape) extends to EOF, so its code still cloaks instead of silently
// disabling fence coverage for the whole surface (the shared
// DetectCodeFences keeps its strict pairing — TF-IDF block splitting
// depends on it — pinned). Recorded boundary: a fence line with trailing
// tokens (```go x) is not a fence line to either scanner; its code does
// not cloak.
func cloakFences(text string, sess *cloakSession) (string, int, error) {
	regions := fenceRegions(text, sess.c.enabled)
	if len(regions) == 0 {
		return text, 0, nil
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	subs := 0
	for _, r := range regions {
		if r.start < pos {
			continue
		}
		b.WriteString(text[pos:r.start])
		out, st, err := sess.cloakBySpec(r.spec, text[r.start:r.end])
		if err != nil {
			return text, subs, err
		}
		b.WriteString(out)
		subs += st.Cloaked
		pos = r.end
	}
	b.WriteString(text[pos:])
	return b.String(), subs, nil
}

// fenceRegion is one cloakable byte range of a surface plus the pack that
// owns it.
type fenceRegion struct {
	region
	spec *langSpec
}

// fenceRegions resolves the cloakable fence interiors of text (the
// cloak-local pairing: paired language-tagged fences, plus a dangling
// trailing open fence extending to EOF — the truncated-tool-result
// shape), each with its enabled pack; unknown or disabled tags yield no
// region. Round-1 review fix: a fence line that CARRIES a language tag
// can never be a close — a truncated ```python block followed by a
// ```java line re-pairs there (the python interior extends to just
// before the java line, which opens its own block), instead of the java
// line silently terminating the python block and disabling the java
// interior's cloak.
func fenceRegions(text string, enabled map[string]*langSpec) []fenceRegion {
	matches := fenceRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	var regions []fenceRegion
	fenceLine := func(m []int) (*langSpec, bool) {
		// Submatch index pairs: [0,1] whole match, [2,3] the backtick
		// run, [4,5] the language word. Tagged: the line names a
		// language (a fence OPEN — never a close).
		if m[4] == -1 || m[5] == -1 {
			return nil, false
		}
		return packForFence(strings.ToLower(text[m[4]:m[5]]), enabled), true
	}
	var pending []int // current open match (nil: none)
	for _, m := range matches {
		spec, tagged := fenceLine(m)
		if !tagged {
			// A tagless line closes a pending open.
			if pending != nil {
				closePending(&regions, text, pending, m[0], enabled)
				pending = nil
			}
			continue
		}
		// An open line: a pending open is an unterminated block
		// extending to just before this line.
		if pending != nil {
			closePending(&regions, text, pending, m[0], enabled)
		}
		if spec != nil {
			pending = m
		} else {
			pending = nil
		}
	}
	// A dangling trailing open fence: its interior extends to EOF.
	if pending != nil {
		closePending(&regions, text, pending, len(text), enabled)
	}
	return regions
}

// closePending emits the region for a pending fence open, ending at end.
func closePending(regions *[]fenceRegion, text string, pending []int, end int, enabled map[string]*langSpec) {
	if p := packForFenceAt(text, pending, enabled); p != nil {
		add := func(start, e int, spec *langSpec) {
			if start < 0 || e > len(text) || spec == nil {
				return
			}
			if len(*regions) > 0 && start < (*regions)[len(*regions)-1].end {
				return
			}
			*regions = append(*regions, fenceRegion{region{start, e}, spec})
		}
		add(interiorStart(text, pending[1]), end, p)
	}
}

// packForFenceAt resolves the pack for a pending fence-open match.
func packForFenceAt(text string, m []int, enabled map[string]*langSpec) *langSpec {
	if m[4] == -1 || m[5] == -1 {
		return nil
	}
	return packForFence(strings.ToLower(text[m[4]:m[5]]), enabled)
}

// region is one cloakable byte range of a surface.
type region struct{ start, end int }

// interiorStart steps past the fence line's newline (the greedy \s* in
// the fence regex backtracks to the $ before it).
func interiorStart(text string, openEnd int) int {
	if openEnd < len(text) && text[openEnd] == '\n' {
		return openEnd + 1
	}
	return openEnd
}

// cloakArgsString processes one tool-call arguments string: JSON
// documents decode once, every string value takes the declared-term patch
// (counted by the caller's closure) and (when a code-shaped surface) the
// cloak under its detected pack, and a changed document re-encodes
// canonically (SetEscapeHTML off, json.Number values verbatim — no int64
// precision loss). Non-JSON or non-UTF-8 arguments degrade to the flat
// declared patch (no cloak and no re-encode: code cannot be identified
// safely there, and a re-encode of a document the decoder repaired would
// persist U+FFFD corruption into untouched values). Non-string
// `arguments` (already-object form) skip both passes (documented
// boundary — the walker never structurally rewrites arguments objects).
func cloakArgsString(args string, sess *cloakSession, patch func(string) string) (out string, cloaked int, err error) {
	trimmed := strings.TrimLeft(args, " \t\r\n")
	isJSON := strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")
	if !isJSON || !utf8.ValidString(args) {
		return flatPatchArgs(args, patch)
	}
	dec := json.NewDecoder(strings.NewReader(args))
	dec.UseNumber()
	var doc any
	if decodeErr := dec.Decode(&doc); decodeErr != nil {
		return flatPatchArgs(args, patch)
	}
	// The declared patch runs with or without an armed cloak session; the
	// Go-value cloak is inert without one (walkArgsValues skips it).
	changed, cloaked, err := walkArgsValues(doc, sess, patch)
	if err != nil {
		return args, 0, err
	}
	if !changed {
		return args, 0, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return args, 0, err
	}
	return strings.TrimRight(buf.String(), "\n"), cloaked, nil
}

// flatPatchArgs applies the flat declared patch to a non-JSON arguments
// string.
func flatPatchArgs(args string, patch func(string) string) (string, int, error) {
	if patched := patch(args); patched != args {
		return patched, 0, nil
	}
	return args, 0, nil
}

// walkArgsValues applies the declared patch (accounted by the caller's
// closure) and (when armed) the cloak to every string value of a decoded
// arguments document, in place. changed reports whether any value was
// rewritten.
func walkArgsValues(doc any, sess *cloakSession, patch func(string) string) (changed bool, cloaked int, err error) {
	var walkErr error
	var walkValue func(v any) any
	walkValue = func(v any) any {
		if walkErr != nil {
			return v
		}
		switch t := v.(type) {
		case string:
			mod := patch(t)
			if mod != t {
				changed = true
			}
			if sess == nil {
				return mod
			}
			res, st, err := cloakTextSurface(mod, sess)
			if err != nil {
				walkErr = err
				return t
			}
			if res != mod {
				changed = true
				cloaked += st
			}
			return res
		case []any:
			for i := range t {
				t[i] = walkValue(t[i])
			}
			return t
		case map[string]any:
			for k, e := range t {
				t[k] = walkValue(e)
			}
			return t
		default:
			return v
		}
	}
	walkValue(doc)
	return changed, cloaked, walkErr
}
