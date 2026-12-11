package stream

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
)

// TestIdentityScreenPrefixHoldWithholdsIntermediateEmit pins the
// prefix-hold's intermediate behavior (aff26600 round 2 [M]): with the
// screen armed, a chunk's emit withholds at least the holdback window
// (the longest marker minus one) — a possible marker head must not
// precede the marker's completion — and Flush releases the withheld tail
// intact. The holdback-off mutation fails this pin (the emit would carry
// the full chunk); the streaming-strip follow-up builds on this
// machinery, so the behavior must stay bound.
func TestIdentityScreenPrefixHoldWithholdsIntermediateEmit(t *testing.T) {
	metrics := infra.NewMetrics()
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, metrics)
	g.DisableURLPolicy()
	marker := "ses_" + strings.Repeat("a", 20) // 24 chars; holdback 23
	g.SetIdentityScreen([]string{marker}, config.IdentityActionLog)

	fresh := strings.Repeat("x", 40) + "see ses_1a2"
	c, _, _ := g.FilterContent(fresh)
	if len(c) > len(fresh)-23 {
		t.Fatalf("the prefix-hold did not withhold the possible marker head: emitted %d of %d bytes", len(c), len(fresh))
	}
	f, _ := g.Flush()
	if got := c + f; got != fresh {
		t.Fatalf("the withheld tail was not released intact:\n%q", got)
	}
}

// TestIdentityScreenStripCoercesToLogOnStreams pins the safe streaming
// action (aff26600): streaming strip requires cross-round span
// bookkeeping that is not built yet (the naive strip produced a corrupted
// double-splice with a fragment leak), so a strip-configured guard
// COERCES to log on streams — content passes untouched, the detection is
// counted, and no corruption occurs. Buffered surfaces and summaries
// strip via inspectIdentityTexts / StripSummaryIdentity (pinned in their
// own packages).
func TestIdentityScreenStripCoercesToLogOnStreams(t *testing.T) {
	metrics := infra.NewMetrics()
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, metrics)
	g.DisableURLPolicy()
	marker := "ses_1a2b3c4d5e6f7g8h9h0i"
	g.SetIdentityScreen([]string{marker}, config.IdentityActionStrip)

	var out strings.Builder
	emit := func(content string) {
		c, action, _ := g.FilterContent(content)
		if action == ActionBlock {
			t.Fatalf("identity screening must never block: %v", action)
		}
		out.WriteString(c)
	}
	emit("the session key is " + marker[:8])
	emit(marker[8:])
	emit(" and nothing else.")
	flush, _ := g.Flush()
	out.WriteString(flush)

	full := out.String()
	if !strings.Contains(full, marker) {
		t.Fatalf("the coerced log action must pass the content intact (any splice is corruption):\n%s", full)
	}
	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	// The LABELED series forms (a bare name matches the unconditional
	// HELP line — the vacuous-assertion trap): the EFFECTIVE action is
	// log, and the detection is counted exactly once (the reported dedupe).
	if !strings.Contains(buf.String(), `action="log"`) {
		t.Fatalf("the effective action is not log:\n%s", buf.String())
	}
	if strings.Count(buf.String(), `nenya_identity_disclosures_total{`) != 1 {
		t.Fatalf("the detection must be counted once:\n%s", buf.String())
	}
}

// TestIdentityScreenLogAction pins the log contract: content passes
// untouched and the detection is counted once.
func TestIdentityScreenLogAction(t *testing.T) {
	metrics := infra.NewMetrics()
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, metrics)
	g.DisableURLPolicy()
	marker := "ses_1a2b3c4d5e6f7g8h9h0i"
	g.SetIdentityScreen([]string{marker}, config.IdentityActionLog)

	c, action, _ := g.FilterContent("session " + marker + " echoed")
	if action != ActionPass {
		t.Fatalf("log action must pass content, got %v", action)
	}
	// The prefix-hold withholds the marker's possible tail — Flush
	// completes the stream and releases it.
	c += func() string { f, _ := g.Flush(); return f }()
	if !strings.Contains(c, marker) {
		t.Fatal("log action must not alter the content (flush included)")
	}
	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `action="log"`) {
		t.Fatalf("the log detection is not recorded:\n%s", buf.String())
	}
}
