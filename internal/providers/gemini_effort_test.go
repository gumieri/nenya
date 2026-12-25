package providers

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// TestInjectThinkingForGeminiRouting pins the GATE itself (review round
// 2, blocker): gemini-4* models take the thinkingLevel path. Before the
// fix the gemini-3-prefix-only gate routed the xhigh-capable models
// down the 2.5 budget path, making the xhigh forwarding
// production-dead code that only direct-mapper tests could see.
func TestInjectThinkingForGeminiRouting(t *testing.T) {
	deps := &SanitizeDeps{Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}

	thinkingConfig := func(t *testing.T, payload map[string]interface{}) map[string]interface{} {
		t.Helper()
		injectThinkingForGemini(deps, payload)
		if _, gone := payload["reasoning_effort"]; gone {
			t.Fatal("reasoning_effort must be removed from the payload")
		}
		eb, ok := payload["extra_body"].(map[string]interface{})
		if !ok {
			t.Fatalf("extra_body missing: %v", payload["extra_body"])
		}
		google, ok := eb["google"].(map[string]interface{})
		if !ok {
			t.Fatalf("google missing from extra_body: %v", eb)
		}
		cfg, ok := google["thinking_config"].(map[string]interface{})
		if !ok {
			t.Fatalf("thinking_config missing: %v", google)
		}
		return cfg
	}

	t.Run("xhigh on gemini-4-neon forwards thinkingLevel xhigh", func(t *testing.T) {
		cfg := thinkingConfig(t, map[string]interface{}{"model": "gemini-4-neon", "reasoning_effort": "xhigh"})
		if cfg["thinkingLevel"] != "xhigh" {
			t.Fatalf("thinkingLevel = %v; want xhigh (the gate must route gemini-4 to the level path)", cfg["thinkingLevel"])
		}
		if _, hasBudget := cfg["thinkingBudget"]; hasBudget {
			t.Fatal("a thinkingLevel model must not carry thinkingBudget")
		}
	})

	t.Run("xhigh on gemini-4-carbon downgrades to thinkingLevel high", func(t *testing.T) {
		cfg := thinkingConfig(t, map[string]interface{}{"model": "gemini-4-carbon", "reasoning_effort": "xhigh"})
		if cfg["thinkingLevel"] != "high" {
			t.Fatalf("thinkingLevel = %v; want high (the model's maximum, named downgrade)", cfg["thinkingLevel"])
		}
	})

	t.Run("gemini-2.5 keeps the budget path", func(t *testing.T) {
		cfg := thinkingConfig(t, map[string]interface{}{"model": "gemini-2.5-flash", "reasoning_effort": "xhigh"})
		if cfg["thinkingBudget"] != 24576 {
			t.Fatalf("thinkingBudget = %v; want 24576", cfg["thinkingBudget"])
		}
		if _, hasLevel := cfg["thinkingLevel"]; hasLevel {
			t.Fatal("a budget-path model must not carry thinkingLevel")
		}
	})
}

// docs 2026-12): xhigh is a REAL Gemini thinking level — supported on
// gemini-4-neon, gemini-4-hydrogen and gemini-helium, rejected by the
// API on other models — and must map correctly or to the model's true
// maximum with a NAMED downgrade; a silent medium downgrade is the
// failure this pin exists to prevent. "max" is an alias for the
// highest level the model supports.
func TestReasoningEffortXhighAndMaxMapping(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))

	t.Run("level", func(t *testing.T) {
		cases := []struct {
			name   string
			model  string
			effort string
			want   string
		}{
			{"xhigh on capable model", "gemini-4-neon-preview", "xhigh", "xhigh"},
			{"xhigh on hydrogen", "gemini-4-hydrogen", "XHIGH", "xhigh"},
			{"xhigh on helium", "gemini-helium", "xhigh", "xhigh"},
			{"xhigh on incapable model maps to its maximum, never medium", "gemini-4-carbon", "xhigh", "high"},
			{"xhigh on gemini-3 maps to its maximum", "gemini-3.1-pro-preview", "xhigh", "high"},
			{"max aliases to the highest supported", "gemini-4-neon", "max", "xhigh"},
			{"max on incapable model", "gemini-4-carbon", "max", "high"},
			{"low unchanged", "gemini-4-neon", "low", "low"},
			{"medium unchanged", "gemini-4-carbon", "medium", "medium"},
			{"high unchanged", "gemini-4-hydrogen", "high", "high"},
			{"none maps to minimal", "gemini-4-neon", "none", "minimal"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := mapReasoningEffortToLevel(tc.model, tc.effort, logger)
				if got != tc.want {
					t.Fatalf("level(%s, %q) = %q; want %q", tc.model, tc.effort, got, tc.want)
				}
			})
		}
		// The downgrade WARN must NAME the downgrade (review: a Warn-only
		// medium default was the silent failure; the downgrade to the
		// model's maximum is documented, not silent).
		var buf bytes.Buffer
		warnLogger := slog.New(slog.NewTextHandler(&buf, nil))
		_ = mapReasoningEffortToLevel("gemini-4-carbon", "xhigh", warnLogger)
		if !strings.Contains(buf.String(), "does not support xhigh") {
			t.Fatalf("downgrade must WARN with the reason, got: %s", buf.String())
		}
	})

	t.Run("budget", func(t *testing.T) {
		cases := []struct {
			effort string
			want   int
		}{
			{"none", 0},
			{"low", 1024},
			{"medium", 8192},
			{"high", 24576},
			// Gemini 2.5 budgets have no xhigh tier: xhigh and max cap at
			// the documented maximum budget (never the 8192 medium default).
			{"xhigh", 24576},
			{"max", 24576},
		}
		for _, tc := range cases {
			got := mapReasoningEffortToBudget("gemini-2.5-flash", tc.effort, logger)
			if got != tc.want {
				t.Fatalf("budget(%q) = %d; want %d", tc.effort, got, tc.want)
			}
		}
	})
}
