package proxy

import "strings"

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
	return restored
}
