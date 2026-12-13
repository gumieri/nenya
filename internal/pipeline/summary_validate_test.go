package pipeline

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nenya/config"
	"github.com/nenya/internal/infra"
)

// Gateway Hardening II (work item 06d4cf8a): engine summaries are UNVALIDATED
// model output today. These pins define the shared validator (shape /
// termination / truncation signals), the bounded-retry wrapper, and the
// window-site wiring: a malformed summary never replaces history; retries are
// bounded with a structured terminal; outcomes are counted.

// validateEngineStrict mirrors the site-strict validator call (allowFullyFenced
// false) — the pins use it instead of the production wrapper.
func validateEngineSummaryStrict(summary string) error {
	return validateEngineSummary(summary, false)
}

func TestValidateEngineSummaryShapes(t *testing.T) {
	t.Run("valid prose", func(t *testing.T) {
		if err := validateEngineSummaryStrict("The user fixed the login bug. Tests pass."); err != nil {
			t.Fatalf("valid prose rejected: %v", err)
		}
	})
	t.Run("valid list ending", func(t *testing.T) {
		if err := validateEngineSummaryStrict("Work so far:\n- fixed the login bug\n- added tests"); err != nil {
			t.Fatalf("list-ended summary rejected: %v", err)
		}
	})
	t.Run("valid fenced snippet", func(t *testing.T) {
		s := "Discussed the parser.\n```go\nfmt.Println(\"hi\")\n```\nNext: benchmarks were run."
		if err := validateEngineSummaryStrict(s); err != nil {
			t.Fatalf("balanced-fence summary rejected: %v", err)
		}
	})
	t.Run("blank is invalid", func(t *testing.T) {
		var invalid *SummaryInvalid
		if err := validateEngineSummaryStrict("   \n\t "); !errors.As(err, &invalid) || invalid.Reason != SummaryInvalidBlank {
			t.Fatalf("err = %v, want blank", err)
		}
	})
	t.Run("unterminated fence is invalid", func(t *testing.T) {
		s := "Discussed the parser.\n```go\nfmt.Println(\"hi\")"
		var invalid *SummaryInvalid
		if err := validateEngineSummaryStrict(s); !errors.As(err, &invalid) || invalid.Reason != SummaryInvalidUnterminatedFence {
			t.Fatalf("err = %v, want unterminated_code_fence", err)
		}
	})
	t.Run("fully wrapped output is invalid", func(t *testing.T) {
		s := "```\nthe whole summary sits inside one fence\n```"
		var invalid *SummaryInvalid
		if err := validateEngineSummaryStrict(s); !errors.As(err, &invalid) || invalid.Reason != SummaryInvalidFullyWrapped {
			t.Fatalf("err = %v, want fully_fenced", err)
		}
	})
	t.Run("long prose tail without punctuation is invalid", func(t *testing.T) {
		s := "The session covered the retry loop and the failover ordering in detail, keeping the summary"
		var invalid *SummaryInvalid
		if err := validateEngineSummaryStrict(s); !errors.As(err, &invalid) || invalid.Reason != SummaryInvalidUnterminatedTail {
			t.Fatalf("err = %v, want unterminated_tail", err)
		}
	})
	t.Run("short unpunctuated tail is style, not truncation", func(t *testing.T) {
		if err := validateEngineSummaryStrict("The session covered the retry loop in great detail\nand so forth"); err != nil {
			t.Fatalf("short unpunctuated tail rejected: %v", err)
		}
	})
}

func TestSummarizeValidatedRetriesUntilValid(t *testing.T) {
	metrics := infra.NewMetrics()
	responses := []string{"valid start\n```go\nunclosed", "clean summary."}
	attempt := 0
	out, err := SummarizeValidated(context.Background(), SummaryEngineCall{
		Site:     "bouncer",
		Attempts: 2,
		Call: func(context.Context, int) (string, error) {
			out := responses[attempt]
			attempt++
			return out, nil
		},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("retry should recover a valid summary: %v", err)
	}
	if out != "clean summary." {
		t.Fatalf("out = %q, want the second attempt's valid output", out)
	}
	if attempt != 2 {
		t.Fatalf("engine calls = %d, want 2", attempt)
	}
	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	rendered := buf.String()
	if !strings.Contains(rendered, `nenya_summary_validation_total{outcome="invalid_retry"`) ||
		!strings.Contains(rendered, `nenya_summary_validation_total{outcome="valid_retry"`) {
		t.Fatalf("metric outcomes missing invalid_retry/valid_retry:\n%s", rendered)
	}
}

func TestSummarizeValidatedTerminalAfterExhaustion(t *testing.T) {
	metrics := infra.NewMetrics()
	calls := 0
	_, err := SummarizeValidated(context.Background(), SummaryEngineCall{
		Site:     "window",
		Attempts: 3,
		Call: func(context.Context, int) (string, error) {
			calls++
			return "```go\nnever closed", nil
		},
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics: metrics,
	})
	var terminal *SummaryValidationError
	if !errors.As(err, &terminal) {
		t.Fatalf("err = %v, want *SummaryValidationError", err)
	}
	if terminal.Reason != SummaryInvalidUnterminatedFence || terminal.Attempts != 3 || terminal.Site != "window" {
		t.Fatalf("terminal = %+v, want reason/attempts/site populated", terminal)
	}
	if calls != 3 {
		t.Fatalf("engine calls = %d, want the bounded 3", calls)
	}
	var buf bytes.Buffer
	metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_summary_validation_total{outcome="invalid_terminal"`) {
		t.Fatalf("invalid_terminal outcome not counted:\n%s", buf.String())
	}
}

func TestSummarizeValidatedTransportErrorNoRetry(t *testing.T) {
	calls := 0
	boom := errors.New("engine chain failed")
	_, err := SummarizeValidated(context.Background(), SummaryEngineCall{
		Site:     "bouncer",
		Attempts: 3,
		Call: func(context.Context, int) (string, error) {
			calls++
			return "", boom
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the transport error passed through", err)
	}
	if calls != 1 {
		t.Fatalf("engine calls = %d, want 1 (transport errors are the chain's own retry domain)", calls)
	}
}

func TestSummarizeValidatedDisabledPassthrough(t *testing.T) {
	calls := 0
	out, err := SummarizeValidated(context.Background(), SummaryEngineCall{
		Site:           "bouncer",
		SkipValidation: true,
		Attempts:       2,
		Call: func(context.Context, int) (string, error) {
			calls++
			return "```go\nunclosed", nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("disabled validation must pass the output through: %v", err)
	}
	if out != "```go\nunclosed" || calls != 1 {
		t.Fatalf("out=%q calls=%d, want single unvalidated passthrough", out, calls)
	}
}

// newScriptedWindowHarness builds a window harness whose engine returns the
// given responses in order (the last one repeats on further calls).
func newScriptedWindowHarness(t *testing.T, responses []string) (WindowDeps, config.WindowConfig, *atomicCounter) {
	t.Helper()
	var calls atomicCounter
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		n := int(calls.Add(1))
		if n > len(responses) {
			n = len(responses)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + jsonQuote(responses[n-1]) + `}}]}`))
	}))
	t.Cleanup(up.Close)

	provider := &config.Provider{URL: up.URL}
	deps := WindowDeps{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Providers:    map[string]*config.Provider{"engine-provider": provider},
		ClientFor:    func(string, string) *http.Client { return up.Client() },
		InjectAPIKey: func(string, http.Header) error { return nil },
		CountTokens:  func(string) int { return 1 },
	}
	cfg := config.WindowConfig{
		Enabled:         true,
		Mode:            "summarize",
		TriggerRatio:    0.1,
		MaxContext:      100,
		ActiveMessages:  2,
		SummaryMaxRunes: 5000,
		Engine: config.EngineRef{
			ResolvedTargets: []config.EngineTarget{{Provider: provider}},
		},
	}
	return deps, cfg, &calls
}

func scriptedHistoryText() string {
	return "user: summarize the retry loop\nassistant: the loop retries three times then fails over"
}

// TestWindowEngineSummaryRetryThenValid pins the window site: an invalid
// first engine output is retried and the VALID output is what compacts the
// history (the malformed one never replaces it).
func TestWindowEngineSummaryRetryThenValid(t *testing.T) {
	deps, cfg, calls := newScriptedWindowHarness(t, []string{"valid start\n```go\nunclosed", "clean window summary."})
	summary, _, _, engineGenerated, err := generateWindowSummaryTracked(context.Background(), deps, windowSummaryInput{
		windowCfg:   cfg,
		historyText: scriptedHistoryText(),
		summarize:   true,
		historyLen:  2,
	})
	if err != nil {
		t.Fatalf("generateWindowSummaryTracked: %v", err)
	}
	if !engineGenerated {
		t.Fatalf("a retried-but-valid engine summary must stay engine-generated (not the truncation fallback)")
	}
	if summary != "clean window summary." {
		t.Fatalf("summary = %q, want the valid retry output", summary)
	}
	if calls.Load() != 2 {
		t.Fatalf("engine calls = %d, want 2 (one invalid, one valid)", calls.Load())
	}
}

// TestWindowEngineSummaryTerminalInvalidFallsBackToTruncation pins the
// fail-closed swap: when every attempt is invalid, the malformed summary is
// NEVER swapped in — the deterministic truncation fallback (the client's own
// history) replaces it.
func TestWindowEngineSummaryTerminalInvalidFallsBackToTruncation(t *testing.T) {
	deps, cfg, calls := newScriptedWindowHarness(t, []string{"```go\nnever closed"})
	history := scriptedHistoryText()
	summary, _, _, engineGenerated, err := generateWindowSummaryTracked(context.Background(), deps, windowSummaryInput{
		windowCfg:   cfg,
		historyText: history,
		summarize:   true,
		historyLen:  2,
	})
	if err != nil {
		t.Fatalf("generateWindowSummaryTracked: %v", err)
	}
	if engineGenerated {
		t.Fatalf("a terminal-invalid engine summary must fall back to the deterministic truncation")
	}
	if summary != TruncateHistory(history, cfg.SummaryMaxRunes) {
		t.Fatalf("summary = %q, want the deterministic truncation of the history", summary)
	}
	if calls.Load() != 2 {
		t.Fatalf("engine calls = %d, want the bounded 2", calls.Load())
	}
}

// Gateway Hardening II (work item 06d4cf8a, round 2 findings).

func TestValidateEngineSummaryRound2Shapes(t *testing.T) {
	t.Run("CRLF-terminated tail is not truncated", func(t *testing.T) {
		s := "The session covered the retry loop and the failover ordering in great detail.\r\n"
		if err := validateEngineSummaryStrict(s); err != nil {
			t.Fatalf("CRLF tail rejected: %v", err)
		}
	})
	t.Run("CJK sentence terminators close a tail", func(t *testing.T) {
		// >40 runes so the short-tail exemption cannot mask the check.
		s := "このセッションではリトライループの設計とフェイルオーバーの順序、そしてプロバイダーのクールダウン戦略について詳細に検討しました。"
		if len([]rune(s)) <= 40 {
			t.Fatalf("fixture must exceed the 40-rune short-tail exemption")
		}
		if err := validateEngineSummaryStrict(s); err != nil {
			t.Fatalf("CJK-terminated tail rejected: %v", err)
		}
		quoted := "「このセッションではリトライループの設計とフェイルオーバーの順序、そしてクールダウン戦略について詳細に検討した」"
		if len([]rune(quoted)) <= 40 {
			t.Fatalf("fixture must exceed the 40-rune short-tail exemption")
		}
		if err := validateEngineSummaryStrict(quoted); err != nil {
			t.Fatalf("CJK closing-bracket tail rejected: %v", err)
		}
		corner := "このセッションではリトライループの設計とフェイルオーバーの順序、そしてクールダウン戦略について詳細に検討した。『続報を待つ』"
		if err := validateEngineSummaryStrict(corner); err != nil {
			t.Fatalf("CJK corner-bracket tail rejected: %v", err)
		}
	})
	t.Run("indented continuation line is not truncated", func(t *testing.T) {
		s := "The session covered the retry loop and the failover ordering\n    in detail across every failover target and cooldown bucket"
		if len([]rune(strings.TrimSpace(s[strings.LastIndex(s, "\n")+1:]))) <= 40 {
			t.Fatalf("fixture's last line must exceed the 40-rune exemption")
		}
		if err := validateEngineSummaryStrict(s); err != nil {
			t.Fatalf("indented continuation rejected: %v", err)
		}
	})
}

// TestWindowEngineSummaryValidatedAtShippedSize pins the round-2 [H] fix:
// the window validates the FINAL shipped size (headRuneBudget reserves the
// envelope overhead), not the pre-trim text — a summary whose length lands
// in the re-trim band must not ship with its fence cut off; the retry
// recovers a valid summary and that is what ships (and caches).
func TestWindowEngineSummaryValidatedAtShippedSize(t *testing.T) {
	cfg := config.WindowConfig{
		Enabled:         true,
		Mode:            "summarize",
		TriggerRatio:    0.1,
		MaxContext:      100,
		ActiveMessages:  2,
		SummaryMaxRunes: 5000,
		Engine:          config.EngineRef{},
	}
	budget := headRuneBudget(cfg, true, true)
	longFenced := strings.Repeat("x", budget+40) + "\n```\ncode\n```"
	if len([]rune(longFenced)) > cfg.SummaryMaxRunes {
		t.Fatalf("fixture must land in the re-trim band (<= summary_max_runes)")
	}
	responses := []string{longFenced, "clean window summary."}
	n := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		idx := n
		if idx > len(responses)-1 {
			idx = len(responses) - 1
		}
		n++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` + jsonQuote(responses[idx]) + `}}]}`))
	}))
	t.Cleanup(up.Close)
	provider := &config.Provider{URL: up.URL}
	deps := WindowDeps{
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Providers:    map[string]*config.Provider{"engine-provider": provider},
		ClientFor:    func(string, string) *http.Client { return up.Client() },
		InjectAPIKey: func(string, http.Header) error { return nil },
		CountTokens:  func(string) int { return 1 },
	}
	cfg.Engine.ResolvedTargets = []config.EngineTarget{{Provider: provider}}

	summary, _, _, engineGenerated, err := generateWindowSummaryTracked(context.Background(), deps, windowSummaryInput{
		windowCfg:   cfg,
		historyText: scriptedHistoryText(),
		summarize:   true,
		historyLen:  2,
	})
	if err != nil {
		t.Fatalf("generateWindowSummaryTracked: %v", err)
	}
	if !engineGenerated {
		t.Fatalf("the recovered summary must stay engine-generated")
	}
	if summary != "clean window summary." {
		t.Fatalf("shipped summary = %q, want the valid retry output (the band-cut fence text must never ship)", summary)
	}
	if n != 2 {
		t.Fatalf("engine calls = %d, want 2 (band-cut output invalid at shipped size, retry recovered)", n)
	}
}

// TestStripImperativeSectionsKeepsFences pins the round-2 fence-stop: the
// imperative-section sweep never removes fence lines (an indented fence
// inside a section used to be swept as list-body continuation, unbalancing
// the surviving text).
func TestStripImperativeSectionsKeepsFences(t *testing.T) {
	s := "Next steps:\n- run the migration\n    ```go\n    doWork()\n    ```"
	out := StripImperativeSections(s)
	for _, marker := range []string{"```go", "doWork()", "```"} {
		if !strings.Contains(out, marker) {
			t.Fatalf("the sweep removed fence content %q from: %q", marker, out)
		}
	}
	if strings.Contains(out, "run the migration") {
		t.Fatalf("the plan list item should still be swept: %q", out)
	}
}
