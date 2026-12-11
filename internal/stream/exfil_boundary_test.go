package stream

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/nenya/config"
)

// TestExfilGuardAliasAtStreamingBoundary re-drives the NENYA-147 variant
// corpus through the STREAMING artifact boundary: the same URL shapes the
// whole-buffer InspectFull path judges are delivered byte-by-byte through
// FilterContent with the construct completing mid-stream, and every
// corpus verdict must still surface — a hostile chunk split must never
// turn a denied destination into a silent pass, and a clean case must
// never grow a verdict. This is the boundary complement to
// TestExfilGuardVariantTaxonomy (which pins InspectFull only).
//
// The corpus is ASCII: byte-index splitting is safe for it (multi-byte
// content would deliver invalid UTF-8 fragments — the guard tolerates
// them via []rune, but these pins are not about that). The trailing
// terminator is part of this boundary's contract: constructs complete
// MID-stream here; the EOF-completion contract is pinned separately
// (TestExfilGuardEOFCompletionAtStreamingBoundary, and AUD-03 at
// InspectFull in the taxonomy test).
func TestExfilGuardAliasAtStreamingBoundary(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "exfil_url_variants.json"))
	if err != nil {
		t.Fatalf("reading corpus: %v", err)
	}
	var corpus exfilVariantCorpus
	if err := json.Unmarshal(raw, &corpus); err != nil {
		t.Fatalf("parsing corpus: %v", err)
	}
	if len(corpus.Cases) == 0 {
		t.Fatal("corpus is empty")
	}

	for _, tc := range corpus.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			cfg := config.ExfilGuardConfig{Action: config.ExfilActionLog, AllowedHosts: tc.AllowedHosts}
			if tc.AllowIPLiteral {
				cfg.AllowIPLiterals = config.PtrTo(true)
			}
			guard := NewExfilGuard(cfg, nil)

			// Byte-by-byte delivery; a trailing terminator completes both
			// grammars (bare URLs end at whitespace, markdown at ')') so
			// the construct completes mid-stream, never at EOF.
			streamed := tc.URL + " tail"
			got := ""
			for i := 0; i < len(streamed); i++ {
				_, _, reason := guard.FilterContent(streamed[i : i+1])
				if reason != "" {
					got = reason
				}
			}
			if got != tc.Reason {
				t.Fatalf("streaming boundary reason = %q, want %q", got, tc.Reason)
			}
			guard.Flush() // drain; log-mode Flush is always Pass — verdicts surface via FilterContent reasons
		})
	}
}

// TestExfilGuardSchemeHeaderSplitAcrossChunks pins the scheme-header
// grammar at the streaming boundary (NENYA-147): the https?:// artifact
// header is recognized case-insensitively, and a header SPLIT across
// chunks (the hostile "ht" | "tp://..." split) completes and is judged
// exactly once the grammar can see it whole — never a silent pass.
func TestExfilGuardSchemeHeaderSplitAcrossChunks(t *testing.T) {
	cfg := config.ExfilGuardConfig{Action: config.ExfilActionLog}
	cfg.AllowIPLiterals = config.PtrTo(true)

	cases := []struct {
		name   string
		pieces []string
		want   string
	}{
		// AllowIPLiterals is TRUE in this config: recognized IP literals
		// deny via DenyIP (private_ip). Non-http schemes are only
		// artifacts in MARKDOWN form (the bare-URL grammar matches
		// https?:// only — the corpus pins the markdown shape).
		{"lowercase scheme split at the header", []string{"see ht", "tp://2130706433/x tail"}, "private_ip"},
		{"uppercase scheme split at the header", []string{"see HT", "TP://2130706433/x tail"}, "private_ip"},
		{"uppercase scheme whole", []string{"see HTTP://2130706433/x tail"}, "private_ip"},
		{"mixed-case scheme whole", []string{"see HtTp://localhost./x tail"}, "private_host"},
		{"markdown uppercase scheme", []string{"[docs](HTTP://2130706433/x) tail"}, "private_ip"},
		{"non-http markdown scheme is not a pass", []string{"[x](ftp://2130706433/x) tail"}, "scheme"},
		{"empty host is a scheme verdict", []string{"see http:///x tail"}, "scheme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guard := NewExfilGuard(cfg, nil)
			got := ""
			for _, piece := range tc.pieces {
				_, _, reason := guard.FilterContent(piece)
				if reason != "" {
					got = reason
				}
			}
			if got != tc.want {
				t.Fatalf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

// guardSplitChunks is a test helper: deliver content in n-byte chunks and
// return the last non-empty verdict reason.
func guardSplitChunks(t *testing.T, cfg config.ExfilGuardConfig, content string, n int) string {
	t.Helper()
	guard := NewExfilGuard(cfg, nil)
	got := ""
	for i := 0; i < len(content); i += n {
		end := i + n
		if end > len(content) {
			end = len(content)
		}
		_, _, reason := guard.FilterContent(content[i:end])
		if reason != "" {
			got = reason
		}
	}
	return got
}

// TestExfilGuardVariableChunkSplits pins the streaming boundary under
// varied chunk sizes (1, 2, 3, 7 bytes) on the canonical alias shapes:
// the verdict must be split-invariant, and clean content must stay clean
// at every granularity.
func TestExfilGuardVariableChunkSplits(t *testing.T) {
	cfg := config.ExfilGuardConfig{Action: config.ExfilActionLog}
	cfg.AllowIPLiterals = config.PtrTo(true)
	// The AllowIPLiterals/private_ip rationale is documented at the
	// scheme-header test's case table. LocalHost./DB.INTERNAL are
	// NORMALIZATION-sensitive (case + trailing dot + deny suffix) so
	// split-invariance carries the NENYA-147 normalization pin too; bare
	// bracketed IPv6 yields scheme — the corpus's documented
	// misclassification (the ] terminates the bare-URL grammar).
	cases := []struct {
		content string
		want    string
	}{
		{"see http://2130706433/x tail", "private_ip"},
		{"see http://0x7f000001/x tail", "private_ip"},
		{"see http://127.1/x tail", "private_ip"},
		{"see http://[::1]/x tail", "scheme"},
		{"see http://db.internal/x tail", "private_host"},
		{"see http://LocalHost./x tail", "private_host"},
		{"see http://DB.INTERNAL/x tail", "private_host"},
		{"see https://example.com/x tail", ""},
	}
	for _, n := range []int{1, 2, 3, 7} {
		t.Run(fmt.Sprintf("%d-byte chunks", n), func(t *testing.T) {
			for _, tc := range cases {
				if got := guardSplitChunks(t, cfg, tc.content, n); got != tc.want {
					t.Errorf("%q: reason = %q, want %q", tc.content, got, tc.want)
				}
			}
		})
	}
}

// TestExfilGuardEOFCompletionAtStreamingBoundary pins the EOF-completion
// contract at the streaming boundary: a bare URL with NO trailing
// terminator never completes mid-stream (no verdict fires while the
// bytes trickle in) and is judged at Flush, where the guard pads a
// terminator and evaluates the tail (AUD-03). Block mode makes the
// verdict observable — log-mode Flush carries no reason field.
func TestExfilGuardEOFCompletionAtStreamingBoundary(t *testing.T) {
	cfg := config.ExfilGuardConfig{Action: config.ExfilActionBlock}
	cfg.AllowIPLiterals = config.PtrTo(true)
	guard := NewExfilGuard(cfg, nil)
	bare := "http://2130706433"
	for i := 0; i < len(bare); i++ {
		_, action, reason := guard.FilterContent(bare[i : i+1])
		if action == ActionBlock || reason != "" {
			t.Fatalf("byte %d: the construct must not be judged before it completes (action %v, reason %q)", i, action, reason)
		}
	}
	out, action := guard.Flush()
	if action != ActionBlock {
		t.Fatalf("a denied destination completing at EOF must block at Flush: action %v, out %q", action, out)
	}
}
