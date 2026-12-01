package stream

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ArgsRestorer restores pseudonyms on STREAMED tool-call argument
// fragments (NENYA-357/C030). Argument deltas are JSON-string fragments
// that routinely split a pseudonym across chunks; the restorer holds a
// raw tail per call key (the longest mapping key's length minus one, so a
// complete key can never sit wholly held) and rewrites each delta to its
// restored stable prefix. The held tail flushes at the call's completion
// — the composed output (all stables + the flushed tail) equals the fully
// restored document byte-exactly.
//
// The hold is RAW (unrestored) text: each round merges the pending tail
// with the new fragment and restores the merged whole, exactly like the
// egress guard's hold-back merges its pending tail — a pseudonym split
// across any chunking is whole in the merged fresh. One restorer serves
// all of a stream's tool-call keys; keys are independent (parallel blocks
// hold separate tails). The zero value is not usable — build through
// NewArgsRestorer; the nil pointer is a valid disabled restorer.
//
// It is used from the single goroutine calling Read(); no mutex is
// needed. One restorer per reader: failover builds a fresh reader.
type ArgsRestorer struct {
	// keys holds the mapping longest-first so a shared-prefix collision
	// can never shadow the longer key.
	keys   []argsKey
	maxRaw int
	// byByte indexes the keys by first byte (C050: a cloak-enabled
	// conversation arms thousands of renderings — the per-position scan
	// must touch a bucket, not the whole key set).
	byByte  map[byte][]argsKey
	pending map[string]string
}

type argsKey struct {
	raw       string
	canonical string
}

// NewArgsRestorer builds the restorer over the derived pseudonym ->
// canonical-term map. A nil or empty map arms nothing: RestoreDelta
// passes fragments through and FlushKey reports nothing held.
func NewArgsRestorer(mapping map[string]string) *ArgsRestorer {
	if len(mapping) == 0 {
		return &ArgsRestorer{pending: map[string]string{}}
	}
	keys := make([]argsKey, 0, len(mapping))
	maxRaw := 0
	for raw, canonical := range mapping {
		keys = append(keys, argsKey{raw: raw, canonical: canonical})
		if len(raw) > maxRaw {
			maxRaw = len(raw)
		}
	}
	// Longest first: at a shared start the longer key must win (defensive
	// — the standard pseudonym shapes cannot be each other's prefixes).
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && len(keys[j].raw) > len(keys[j-1].raw); j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	byByte := make(map[byte][]argsKey, 8)
	for _, k := range keys {
		byByte[k.raw[0]] = append(byByte[k.raw[0]], k)
	}
	return &ArgsRestorer{
		keys:    keys,
		maxRaw:  maxRaw,
		byByte:  byByte,
		pending: make(map[string]string),
	}
}

// argsMatch is one complete pseudonym occurrence in a merged fresh.
type argsMatch struct {
	rawStart, rawEnd           int
	restoredStart, restoredEnd int
	canonical                  string
}

// restoreOnce replaces every complete pseudonym occurrence in text,
// reporting the restored text and the matches (raw/restored coordinates)
// in ascending order.
func (ar *ArgsRestorer) restoreOnce(text string) (string, []argsMatch) {
	if ar == nil || len(ar.keys) == 0 || text == "" {
		return text, nil
	}
	var matches []argsMatch
	delta := 0 // Σ(len(canonical)-len(raw)) over matches so far
	for i := 0; i < len(text); {
		matched := ""
		canonical := ""
		for _, k := range ar.byByte[text[i]] {
			if i+len(k.raw) <= len(text) && strings.HasPrefix(text[i:], k.raw) {
				matched = k.raw
				canonical = k.canonical
				break
			}
		}
		if matched == "" {
			_, size := utf8.DecodeRuneInString(text[i:])
			i += size
			continue
		}
		matches = append(matches, argsMatch{
			rawStart:      i,
			rawEnd:        i + len(matched),
			restoredStart: i + delta,
			restoredEnd:   i + delta + len(canonical),
			canonical:     canonical,
		})
		delta += len(canonical) - len(matched)
		i += len(matched)
	}
	if len(matches) == 0 {
		return text, nil
	}
	var b strings.Builder
	rawPos := 0
	for _, m := range matches {
		b.WriteString(text[rawPos:m.rawStart])
		b.WriteString(m.canonical)
		rawPos = m.rawEnd
	}
	b.WriteString(text[rawPos:])
	return b.String(), matches
}

// RestoreDelta merges one argument fragment with the key's held raw tail
// and returns the restored STABLE prefix (everything but the held tail)
// plus whether the prefix differs from the fragment (the caller must
// rewrite the wire field when it does). The held tail stays raw; a
// pseudonym split across fragments is whole in the merged fresh.
//
// The hold engages ONLY when the merged fresh ends with a proper prefix
// of some mapping key — the only state that can still grow into a
// pseudonym. Clean fragments (JSON closes, prose) hold nothing and pass
// through unsplit, so streams without pseudonyms never re-encode.
func (ar *ArgsRestorer) RestoreDelta(key, fragment string) (string, bool) {
	if ar == nil || len(ar.keys) == 0 {
		return fragment, false
	}
	fresh := ar.pending[key] + fragment
	delete(ar.pending, key)
	restored, matches := ar.restoreOnce(fresh)

	// Hold the longest fresh suffix that is a proper prefix of some key
	// (bounded by maxRaw-1): anything else cannot grow into a pseudonym.
	holdBytes := 0
	limit := len(fresh)
	if limit > ar.maxRaw-1 {
		limit = ar.maxRaw - 1
	}
	for s := limit; s > 0; s-- {
		suffix := fresh[len(fresh)-s:]
		for _, k := range ar.byByte[suffix[0]] {
			if len(suffix) < len(k.raw) && strings.HasPrefix(k.raw, suffix) {
				holdBytes = s
				break
			}
		}
		if holdBytes > 0 {
			break
		}
	}
	rawCut := len(fresh)
	restoredCut := len(restored)
	if holdBytes > 0 {
		rawCut = len(fresh) - holdBytes
		restoredCut = rawCut
		for _, m := range matches {
			if m.rawEnd <= rawCut {
				restoredCut += (m.restoredEnd - m.restoredStart) - (m.rawEnd - m.rawStart)
				continue
			}
			if m.rawStart < rawCut {
				// A complete key straddles the cut: hold its whole raw
				// span so the emitted part never carries half a
				// replacement.
				rawCut = m.rawStart
				restoredCut = m.restoredStart
			}
			break
		}
	}
	if rawCut < len(fresh) {
		ar.pending[key] = fresh[rawCut:]
	}
	stable := restored[:restoredCut]
	return stable, stable != fragment
}

// FlushKey delivers the key's held tail (restored) at the call's
// completion. ok reports whether anything was held.
func (ar *ArgsRestorer) FlushKey(key string) (string, bool) {
	if ar == nil {
		return "", false
	}
	pending, ok := ar.pending[key]
	if !ok {
		return "", false
	}
	delete(ar.pending, key)
	tail, _ := ar.restoreOnce(pending)
	return tail, true
}

// FlushAll drains every held tail (used at stream end for keys whose
// completion frame never carried an explicit flush — the caller keys the
// result by call key).
func (ar *ArgsRestorer) FlushAll() map[string]string {
	if ar == nil || len(ar.pending) == 0 {
		return nil
	}
	out := make(map[string]string, len(ar.pending))
	for key := range ar.pending {
		out[key], _ = ar.FlushKey(key)
	}
	return out
}

// HasHeld reports whether any key still holds a raw tail (the terminal
// composition's safety-net drain consults it before flushing).
func (ar *ArgsRestorer) HasHeld() bool {
	return ar != nil && len(ar.pending) > 0
}

// argsRestoreChunk walks one parsed chunk's STREAMED tool-call argument
// deltas, restores pseudonyms per call key through the restorer, and
// rewrites the delta fields in place. It returns whether anything was
// rewritten and the keys whose completion marker the chunk carried (their
// held tails must flush in a synthesized frame composed ahead of the
// completion). Shapes: OpenAI chat (choices[].delta.tool_calls[].function.
// arguments), Anthropic (content_block_delta input_json_delta partial_json,
// completed by content_block_stop), Responses (response.function_call_
// arguments.delta, completed by output_item.done), Gemini whole-part
// functionCall objects (inline restore of their string values — the args
// arrive complete, no hold). OpenAI has no per-call completion marker:
// its keys flush when any choice carries a finish_reason.
func argsRestoreChunk(ar *ArgsRestorer, parsed map[string]interface{}) (bool, []string) {
	if ar == nil || len(ar.keys) == 0 || parsed == nil {
		return false, nil
	}
	var completed []string
	changed := false
	switch {
	case parsed["choices"] != nil:
		changed = argsRestoreOpenAI(ar, parsed, &completed)
	case parsed["type"] == "content_block_delta":
		changed = argsRestoreAnthropicDelta(ar, parsed)
	case parsed["type"] == "content_block_stop":
		if key := anthropicBlockKey(parsed); key != "" {
			completed = append(completed, key)
		}
	case parsed["type"] == "response.function_call_arguments.delta":
		changed = argsRestoreResponsesDelta(ar, parsed)
	case parsed["type"] == "output_item.done":
		if id := responsesItemID(parsed); id != "" {
			completed = append(completed, id)
		}
	case parsed["candidates"] != nil:
		changed = argsRestoreGemini(ar, parsed)
	}
	return changed, completed
}

// argsRestoreOpenAI restores choices[].delta.tool_calls[].function.
// arguments fragments; a finish_reason on any choice completes all keys.
func argsRestoreOpenAI(ar *ArgsRestorer, parsed map[string]interface{}, completed *[]string) bool {
	choices, ok := parsed["choices"].([]interface{})
	if !ok {
		return false
	}
	changed := false
	for ci, c := range choices {
		choice, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if fr := choiceStringValue(choice, "finish_reason"); fr != "" {
			*completed = append(*completed, openAIChoiceKeys(ar, ci)...)
			continue
		}
		delta, _ := choice["delta"].(map[string]interface{})
		if delta == nil {
			continue
		}
		calls, ok := delta["tool_calls"].([]interface{})
		if !ok {
			continue
		}
		for ti, tc := range calls {
			call, ok := tc.(map[string]interface{})
			if !ok {
				continue
			}
			fn, _ := call["function"].(map[string]interface{})
			if fn == nil {
				continue
			}
			args, _ := fn["arguments"].(string)
			if args == "" {
				continue
			}
			stable, mut := ar.RestoreDelta(openAIArgsKey(ci, ti), args)
			if mut {
				fn["arguments"] = stable
				changed = true
			}
		}
	}
	return changed
}

// openAIChoiceKeys enumerates the restorer's held keys for one choice
// index (the finish chunk carries no tool_calls array to enumerate).
func openAIChoiceKeys(ar *ArgsRestorer, ci int) []string {
	prefix := "c" + strconvInt(ci) + "t"
	var out []string
	for key := range ar.pending {
		if strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	sortStrings(out)
	return out
}

// argsRestoreAnthropicDelta restores one input_json_delta fragment.
func argsRestoreAnthropicDelta(ar *ArgsRestorer, parsed map[string]interface{}) bool {
	delta, _ := parsed["delta"].(map[string]interface{})
	if delta == nil {
		return false
	}
	if t, _ := delta["type"].(string); t != "input_json_delta" {
		return false
	}
	frag, _ := delta["partial_json"].(string)
	if frag == "" {
		return false
	}
	stable, mut := ar.RestoreDelta(anthropicBlockKey(parsed), frag)
	if !mut {
		return false
	}
	delta["partial_json"] = stable
	return true
}

// anthropicBlockKey keys an Anthropic content block by its index.
func anthropicBlockKey(parsed map[string]interface{}) string {
	idx, ok := parsed["index"].(float64)
	if !ok {
		return ""
	}
	return "b" + strconvInt(int(idx))
}

// argsRestoreResponsesDelta restores one Responses argument delta.
func argsRestoreResponsesDelta(ar *ArgsRestorer, parsed map[string]interface{}) bool {
	frag, _ := parsed["delta"].(string)
	if frag == "" {
		return false
	}
	id := responsesItemID(parsed)
	if id == "" {
		return false
	}
	stable, mut := ar.RestoreDelta(id, frag)
	if !mut {
		return false
	}
	parsed["delta"] = stable
	return true
}

// responsesItemID keys a Responses argument surface by its item id.
func responsesItemID(parsed map[string]interface{}) string {
	id, _ := parsed["item_id"].(string)
	return id
}

// argsRestoreGemini restores string values inside a whole-part
// functionCall args object (the args arrive complete — inline restore, no
// hold).
func argsRestoreGemini(ar *ArgsRestorer, parsed map[string]interface{}) bool {
	candidates, ok := parsed["candidates"].([]interface{})
	if !ok {
		return false
	}
	changed := false
	for _, cand := range candidates {
		cm, ok := cand.(map[string]interface{})
		if !ok {
			continue
		}
		content, _ := cm["content"].(map[string]interface{})
		if content == nil {
			continue
		}
		parts, ok := content["parts"].([]interface{})
		if !ok {
			continue
		}
		for _, p := range parts {
			pm, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			fc, _ := pm["functionCall"].(map[string]interface{})
			if fc == nil {
				continue
			}
			args, _ := fc["args"].(map[string]interface{})
			for k, v := range args {
				s, ok := v.(string)
				if !ok {
					continue
				}
				if restored, _ := ar.restoreOnce(s); restored != s {
					args[k] = restored
					changed = true
				}
			}
		}
	}
	return changed
}

// strconvInt formats a small int (avoids importing strconv for two call
// sites).
func strconvInt(n int) string {
	return strconv.Itoa(n)
}

// sortStrings sorts in place (insertion — the key sets are tiny).
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// openAIArgsKey keys an OpenAI tool-call fragment by (choice index, call
// index).
func openAIArgsKey(ci, ti int) string {
	return "c" + strconvInt(ci) + "t" + strconvInt(ti)
}

// parseOpenAIArgsKey decomposes a key built by openAIArgsKey.
func parseOpenAIArgsKey(key string) (ci, ti int, ok bool) {
	if !strings.HasPrefix(key, "c") {
		return 0, 0, false
	}
	rest := key[1:]
	t := strings.Index(rest, "t")
	if t < 0 {
		return 0, 0, false
	}
	ci, err1 := strconv.Atoi(rest[:t])
	ti, err2 := strconv.Atoi(rest[t+1:])
	return ci, ti, err1 == nil && err2 == nil
}

// keyIndex decomposes an Anthropic block key b{N}.
func keyIndex(key string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(key, "b"))
	return n
}

// choiceStringValue reads a string field off a choice map.
func choiceStringValue(choice map[string]interface{}, field string) string {
	s, _ := choice[field].(string)
	return s
}

// argsShapeOf records the provider-native wire shape a stream carries its
// argument deltas in (the synthesized tail frames blend into it).
func argsShapeOf(parsed map[string]interface{}) string {
	if parsed == nil {
		return ""
	}
	if _, ok := parsed["choices"]; ok {
		return "openai"
	}
	if t, _ := parsed["type"].(string); strings.HasPrefix(t, "response.") || t == "output_item.done" {
		return "responses"
	}
	if t, _ := parsed["type"].(string); strings.HasPrefix(t, "content_block_") {
		return "anthropic"
	}
	return ""
}

// flushHeldArgsRestoreTails flushes every still-held key into the stash
// at STREAM END (the safety net for keys whose completion marker never
// arrived — an OpenAI stream ending [DONE] without a finish_reason
// chunk). Per-chunk callers must NOT do this: flushing mid-stream would
// emit every mid-key hold immediately and defeat the hold entirely.
func (r *SSETransformingReader) flushHeldArgsRestoreTails() {
	if r == nil || r.argsRestore == nil || !r.argsRestore.HasHeld() {
		return
	}
	if r.argsRestoreTails == nil {
		r.argsRestoreTails = make(map[string]string)
	}
	for key, tail := range r.argsRestore.FlushAll() {
		if _, dup := r.argsRestoreTails[key]; !dup {
			r.argsRestoreTails[key] = tail
		}
	}
}

// drainArgsRestoreTails builds the synthesized args-delta frames for the
// STASHED tails (flushed by completion markers) and clears the stash.
// Empty when nothing is stashed. Called per chunk (composePreTerminal)
// and at stream end; the NOT-yet-flushed held tails drain only at stream
// end through flushHeldArgsRestoreTails — per-chunk flushing would emit
// every mid-key hold immediately and defeat the hold entirely.
func (r *SSETransformingReader) drainArgsRestoreTails() []byte {
	if r == nil {
		return nil
	}
	if len(r.argsRestoreTails) == 0 {
		return nil
	}
	keys := make([]string, 0, len(r.argsRestoreTails))
	for k := range r.argsRestoreTails {
		keys = append(keys, k)
	}
	sortStrings(keys)
	var b []byte
	for _, key := range keys {
		tail := r.argsRestoreTails[key]
		delete(r.argsRestoreTails, key)
		frame := r.argsRestoreSynthFrame(key, tail)
		if frame == nil {
			continue
		}
		// The synth pass routes the frame through the full pipeline with
		// the args stage suppressed (its content is already-restored
		// text; letting the stage see it would re-hold its own tail and
		// loop forever).
		r.argsRestoreSynthPass = true
		out := r.transformSSEData(append([]byte("data: "), frame...))
		r.argsRestoreSynthPass = false
		if r.transformer == nil && r.argsRestoreShape == "responses" {
			out = append([]byte("event: response.function_call_arguments.delta\n"), out...)
		}
		b = append(b, out...)
		b = append(b, '\n')
	}
	return b
}

// argsRestoreSynthFrame builds the RAW provider-native args-delta frame
// carrying a flushed tail for one key. The WIRE SHAPE is whatever the
// restorer saw first (recorded by the pipeline stage on the reader), so
// the synthetic frame blends into the stream that carried the fragments.
// Returns nil when the shape is unknown or the key cannot render.
func (r *SSETransformingReader) argsRestoreSynthFrame(key, tail string) []byte {
	shape := ""
	if r != nil {
		shape = r.argsRestoreShape
	}
	if tail == "" {
		return nil
	}
	var payload map[string]interface{}
	switch shape {
	case "openai":
		ci, ti, ok := parseOpenAIArgsKey(key)
		if !ok {
			return nil
		}
		payload = map[string]interface{}{
			"choices": []interface{}{map[string]interface{}{
				"index": ci,
				"delta": map[string]interface{}{
					"tool_calls": []interface{}{map[string]interface{}{
						"index":    ti,
						"function": map[string]interface{}{"arguments": tail},
					}},
				},
			}},
		}
	case "anthropic":
		payload = map[string]interface{}{
			"type":  "content_block_delta",
			"index": keyIndex(key),
			"delta": map[string]interface{}{"type": "input_json_delta", "partial_json": tail},
		}
	case "responses":
		payload = map[string]interface{}{
			"type":    "response.function_call_arguments.delta",
			"item_id": key,
			"delta":   tail,
		}
	default:
		return nil
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil
	}
	return encoded
}
