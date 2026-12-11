package stream

import (
	"bytes"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/pipeline"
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

// TestIdentityScreenStripStripsOnStreams pins the LIVE streaming strip
// (4f045b72): the marker is stripped from the client-visible output —
// including the corruption scenario that forced the aff26600 coercion
// (the marker SPLIT across chunks: the hold re-assembles it and the
// splice removes it whole — no double-splice, no fragment leak) — and
// the detection is counted once with the strip action.
func TestIdentityScreenStripStripsOnStreams(t *testing.T) {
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
	if strings.Contains(full, marker) {
		t.Fatalf("the strip action must not leak the marker:\n%s", full)
	}
	if strings.Count(full, pipeline.IdentityRedactedPlaceholder) != 1 {
		t.Fatalf("exactly one redaction placeholder expected:\n%s", full)
	}
	if !strings.Contains(full, "the session key is") || !strings.Contains(full, " and nothing else.") {
		t.Fatalf("the surrounding text must survive:\n%s", full)
	}
	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	// The LABELED series forms (a bare name matches the unconditional
	// HELP line — the vacuous-assertion trap): the EFFECTIVE action is
	// strip, and the detection is counted exactly once (the reported dedupe).
	if !strings.Contains(buf.String(), `action="strip"`) {
		t.Fatalf("the effective action is not strip:\n%s", buf.String())
	}
	if strings.Count(buf.String(), `nenya_identity_disclosures_total{`) != 1 {
		t.Fatalf("the detection must be counted once:\n%s", buf.String())
	}
}

// TestIdentityScreenStripWholeMarkerImmediate pins the complete-marker
// fast path: the whole marker in one chunk splices immediately
// (extendCompletedSpans streams the placeholder without holding).
func TestIdentityScreenStripWholeMarkerImmediate(t *testing.T) {
	metrics := infra.NewMetrics()
	g := NewExfilGuard(config.ExfilGuardConfig{Action: config.ExfilActionLog}, metrics)
	g.DisableURLPolicy()
	marker := "ses_1a2b3c4d5e6f7g8h9h0i"
	g.SetIdentityScreen([]string{marker}, config.IdentityActionStrip)

	c, action, _ := g.FilterContent("session " + marker + " echoed")
	if action != ActionRedact {
		t.Fatalf("the strip action must redact, got %v", action)
	}
	if strings.Contains(c, marker) {
		t.Fatalf("the marker must not survive in the emit:\n%s", c)
	}
	f, _ := g.Flush()
	full := c + f
	if strings.Count(full, pipeline.IdentityRedactedPlaceholder) != 1 {
		t.Fatalf("exactly one placeholder expected:\n%s", full)
	}
	if !strings.Contains(full, "session") || !strings.Contains(full, "echoed") {
		t.Fatalf("the surrounding text must survive:\n%s", full)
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
