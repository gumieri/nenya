package stream

import (
	"strings"
	"testing"

	"github.com/nenya/config"
)

// NENYA-457 gap 5: a single delta larger than the scan window evicts its
// own head before the classify/scan pass — a violation entirely in the
// head never reaches a window. These pins put the violation at the HEAD
// of an oversized delta (and one straddling the previous window's tail).

const oversizedCanary = "NENYA-REQ-0123456789abcdef0123456789abcdef"

// The token sits at rune offset ~5 of a ~4600-rune delta: the window
// keeps only the last 4096 runes, so the pre-fix classify pass cannot
// see it.
func TestCanaryWatcherOversizedDeltaHeadScanned(t *testing.T) {
	content := "echo " + oversizedCanary + strings.Repeat("x", 4500)
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", nil, nil)
	_, action, _ := w.FilterContent(content)
	if action != ActionBlock {
		t.Fatal("an echo in the evicted head of an oversized delta must trip the watcher")
	}
}

// A marker straddling the previous window's tail and the oversized
// delta's head: the head half scrolls out of the window after the append,
// so only a classification over (previous window + full delta) can match.
func TestCanaryWatcherOversizedDeltaStraddlesWindowTail(t *testing.T) {
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", nil, nil)
	first := strings.Repeat("a", 3000) + oversizedCanary[:20]
	if _, action, _ := w.FilterContent(first); action != ActionPass {
		t.Fatalf("first delta must pass (marker incomplete): %v", action)
	}
	second := oversizedCanary[20:] + strings.Repeat("b", 4500)
	if _, action, _ := w.FilterContent(second); action != ActionBlock {
		t.Fatal("a marker straddling the window tail and an oversized delta's head must trip the watcher")
	}
}

// A separator-LACED echo longer than the per-token overlap the chunked
// walk originally used, sitting in the band the legacy chunking could
// MISS (an echo this long straddled a legacy chunk boundary and fit
// neither chunk). Under the current half-window stride it lies fully
// inside one chunk — this pin is the regression guard against
// reintroducing a narrow overlap (NENYA-457 review round 2).
func TestCanaryWatcherOversizedDeltaLacedEchoInLegacyMissBand(t *testing.T) {
	laced := strings.Join(strings.Split(oversizedCanary, ""), strings.Repeat(".", 27))
	if got := len([]rune(laced)); got > exfilWindowRunes/2 {
		t.Fatalf("fixture must fit the guaranteed band: %d runes", got)
	}
	w := NewCanaryWatcher(oversizedCanary, config.CanaryActionBlock, "stream", nil, nil)
	content := strings.Repeat("x", exfilWindowRunes-600) + laced + strings.Repeat("x", exfilWindowRunes)
	if _, action, _ := w.FilterContent(content); action != ActionBlock {
		t.Fatal("a laced echo straddling an oversized-delta chunk boundary must trip the watcher")
	}
}

// A violating URL in the evicted head of an oversized delta must be
// stripped like any other — pre-fix it rides out unstripped with the
// emitted prefix.
func TestExfilGuardOversizedDeltaHeadStripped(t *testing.T) {
	guard := stripGuard()
	content := "see http://127.0.0.1:8080/steal " + strings.Repeat("y", 4500)
	got, action, _ := guard.FilterContent(content)
	if action != ActionRedact {
		t.Fatalf("expected strip on an oversized delta, got %v", action)
	}
	if strings.Contains(got, "127.0.0.1:8080") {
		t.Fatal("the violating URL in the evicted head leaked unstripped")
	}
	if !strings.Contains(got, exfilStripPlaceholder) {
		t.Fatal("the stripped URL must reach the client as a placeholder")
	}
}
