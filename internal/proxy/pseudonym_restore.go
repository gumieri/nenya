package proxy

import (
	"strings"

	"github.com/nenya/internal/gateway"
)

// restoreResponseTexts rewrites armed pseudonyms back to their declared
// terms across every model-produced text surface of a buffered response
// (NENYA-357). It runs FIRST among the buffered response defenses — after
// invisible-text normalization (which strips characters that could
// otherwise hide a pseudonym's spelling), before the exfil/canary screens
// — so the screens evaluate the text the client will actually receive.
// Returns the number of restorations applied. A nil/empty mapping is a
// no-op. Streaming responses restore through the egress guard's hold-back
// engine instead (pseudonymRestoreGuardFor).
func restoreResponseTexts(responseMap map[string]interface{}, mapping map[string]string) int {
	if len(mapping) == 0 {
		return 0
	}
	pairs := make([]string, 0, len(mapping)*2)
	for pseudo, canonical := range mapping {
		pairs = append(pairs, pseudo, canonical)
	}
	replacer := strings.NewReplacer(pairs...)
	restored := 0
	walkResponseText(responseMap, func(text string) string {
		n := 0
		for pseudo := range mapping {
			n += strings.Count(text, pseudo)
		}
		if n == 0 {
			return text
		}
		restored += n
		return replacer.Replace(text)
	})
	// Anthropic tool_use INPUT objects are deliberately excluded from the
	// shared walkResponseText (the egress guards treat them as structured
	// tool output, not model prose) — the restore walk visits them
	// separately: a model-produced tool_use input echoing pseudonyms must
	// reach the executing client restored, or the tool runs on pseudonym
	// values (NENYA-357/C030).
	restored += restoreAnthropicToolUseInputs(responseMap, replacer, mapping)
	return restored
}

// mergedRestoreMap merges the gateway's derived declared-term restore map
// with the request-scoped C050 stem-cloak map (NENYA-360). The declared
// map covers every declared-term pseudonym; the stem map covers the cloak
// renderings discovered for THIS request — both arm the same restore
// surfaces (egress hold-back guard, ArgsRestorer, buffered walk). The
// derived map is never mutated by the merge.
func mergedRestoreMap(gw *gateway.NenyaGateway, stemMap map[string]string) map[string]string {
	derived := gw.PseudonymRestoreMap
	switch {
	case len(stemMap) == 0:
		return derived
	case len(derived) == 0:
		return stemMap
	}
	merged := make(map[string]string, len(derived)+len(stemMap))
	for k, v := range derived {
		merged[k] = v
	}
	for k, v := range stemMap {
		merged[k] = v
	}
	return merged
}

// restoreAnthropicToolUseInputs restores pseudonyms in string values of
// Anthropic content[] tool_use input objects (recursively through nested
// objects and arrays). Returns the number of restorations.
func restoreAnthropicToolUseInputs(responseMap map[string]interface{}, replacer *strings.Replacer, mapping map[string]string) int {
	blocks, ok := responseMap["content"].([]interface{})
	if !ok {
		return 0
	}
	restored := 0
	var walkValue func(v interface{}) interface{}
	walkValue = func(v interface{}) interface{} {
		switch t := v.(type) {
		case string:
			n := 0
			for pseudo := range mapping {
				n += strings.Count(t, pseudo)
			}
			if n == 0 {
				return v
			}
			restored += n
			return replacer.Replace(t)
		case []interface{}:
			for i, e := range t {
				t[i] = walkValue(e)
			}
			return t
		case map[string]interface{}:
			for k, e := range t {
				t[k] = walkValue(e)
			}
			return t
		default:
			return v
		}
	}
	for _, b := range blocks {
		block, ok := b.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _ := block["type"].(string); t != "tool_use" {
			continue
		}
		input, _ := block["input"].(map[string]interface{})
		if input == nil {
			continue
		}
		for k, v := range input {
			input[k] = walkValue(v)
		}
	}
	return restored
}
