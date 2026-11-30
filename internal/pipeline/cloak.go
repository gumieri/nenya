package pipeline

import (
	"bytes"
	"encoding/json"
	"strings"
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
func processMessageCodeAndArgs(msg map[string]any, sess *cloakSession, patch func(string) string) (cloaked, declared int, err error) {
	cloaked, err = cloakMessageContent(msg, sess)
	if err != nil {
		return cloaked, 0, err
	}
	calls, ok := msg["tool_calls"].([]any)
	if !ok {
		return cloaked, declared, nil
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
		out, subs, declaredSubs, err := cloakArgsString(args, sess, patch)
		if err != nil {
			return cloaked, declared, err
		}
		if out != args {
			fn["arguments"] = out
			cloaked += subs
			declared += declaredSubs
		}
	}
	return cloaked, declared, nil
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

// cloakTextSurface cloaks one text surface: a Go-file-shaped whole
// content, else the interiors of go/golang fences. Prose passes through.
func cloakTextSurface(text string, sess *cloakSession) (string, int, error) {
	if LooksLikeGoFile(text) {
		out, st, err := sess.cloakCode(text)
		return out, st.Cloaked, err
	}
	return cloakGoFences(text, sess)
}

// cloakGoFences cloaks the interiors of the text's go/golang-tagged
// fences, leaving prose and non-Go fences byte-exact.
func cloakGoFences(text string, sess *cloakSession) (string, int, error) {
	spans := DetectCodeFences(text)
	if len(spans) == 0 {
		return text, 0, nil
	}
	var b strings.Builder
	b.Grow(len(text))
	pos := 0
	subs := 0
	for _, span := range spans {
		if span.Language != "go" && span.Language != "golang" {
			continue
		}
		if span.InteriorStart < pos || span.InteriorEnd > len(text) {
			continue
		}
		b.WriteString(text[pos:span.InteriorStart])
		out, st, err := sess.cloakCode(text[span.InteriorStart:span.InteriorEnd])
		if err != nil {
			return text, subs, err
		}
		b.WriteString(out)
		subs += st.Cloaked
		pos = span.InteriorEnd
	}
	b.WriteString(text[pos:])
	return b.String(), subs, nil
}

// cloakArgsString processes one tool-call arguments string: JSON
// documents decode once, every string value takes the declared-term patch
// and (when Go-shaped) the cloak, and a changed document re-encodes
// canonically (SetEscapeHTML off, json.Number values verbatim — no int64
// precision loss). Non-JSON arguments degrade to the flat declared patch
// (no cloak: Go cannot be identified safely there).
func cloakArgsString(args string, sess *cloakSession, patch func(string) string) (out string, cloaked, declared int, err error) {
	if trimmed := strings.TrimLeft(args, " \t\r\n"); !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		// Not a JSON document: the flat declared patch (the C020
		// flat-degrade; never a rejection — arguments are untrusted
		// input, not gateway state).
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
	changed, cloaked, declared, err := walkArgsValues(doc, sess, patch)
	if err != nil {
		return args, 0, 0, err
	}
	if !changed {
		return args, 0, 0, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return args, 0, 0, err
	}
	return strings.TrimRight(buf.String(), "\n"), cloaked, declared, nil
}

// flatPatchArgs applies the flat declared patch to a non-JSON arguments
// string.
func flatPatchArgs(args string, patch func(string) string) (string, int, int, error) {
	if patched := patch(args); patched != args {
		return patched, 0, 0, nil
	}
	return args, 0, 0, nil
}

// walkArgsValues applies the declared patch and (when armed) the cloak to
// every string value of a decoded arguments document, in place. changed
// reports whether any value was rewritten.
func walkArgsValues(doc any, sess *cloakSession, patch func(string) string) (changed bool, cloaked, declared int, err error) {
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
				declared++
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
	return changed, cloaked, declared, walkErr
}
