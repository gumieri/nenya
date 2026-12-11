package routing

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nenya/config"
)

// TestInjectPromptCacheKeyClampsClientSupplied pins the body-side lowering
// clamp (Gateway Hardening II, opencode #67397): a client-supplied
// prompt_cache_key longer than the documented 64-char bound is clamped at
// lowering; the synthesized key keeps its 16-hex shape; short client values
// forward verbatim.
func TestInjectPromptCacheKeyClampsClientSupplied(t *testing.T) {
	cfg := &config.Config{}
	cfg.PrefixCache.Enabled = true
	deps := TransformDeps{Config: cfg, SessionIdentity: "nenya-aaaa", AgentName: "agent-a"}

	payload := map[string]interface{}{"prompt_cache_key": strings.Repeat("k", 80)}
	injectPromptCacheKey(deps, payload, "openai", "gpt-4")
	if got, _ := payload["prompt_cache_key"].(string); len(got) != MaxAffinityKeyLen {
		t.Errorf("client-supplied prompt_cache_key = %d chars, want the %d-char clamp", len(got), MaxAffinityKeyLen)
	}

	short := map[string]interface{}{"prompt_cache_key": "client-key"}
	injectPromptCacheKey(deps, short, "openai", "gpt-4")
	if got := short["prompt_cache_key"]; got != "client-key" {
		t.Errorf("short client key = %v, want verbatim", got)
	}

	synthesized := map[string]interface{}{}
	injectPromptCacheKey(deps, synthesized, "openai", "gpt-4")
	if got, _ := synthesized["prompt_cache_key"].(string); len(got) != 16 {
		t.Errorf("synthesized key = %v, want the 16-hex shape", synthesized["prompt_cache_key"])
	}

	// Header convention does NOT bypass the clamp: a client-supplied field
	// rides the body on every convention, so the bound applies before the
	// convention gate.
	headerConv := map[string]interface{}{"prompt_cache_key": strings.Repeat("h", 90)}
	headerDeps := deps
	headerDeps.CacheAffinity = "header"
	injectPromptCacheKey(headerDeps, headerConv, "openai", "gpt-4")
	if got, _ := headerConv["prompt_cache_key"].(string); len(got) != MaxAffinityKeyLen {
		t.Errorf("header-convention client key = %d chars, want the %d-char clamp", len(got), MaxAffinityKeyLen)
	}

	// Rune safety: multi-byte truncation lands on a valid rune boundary.
	// 22 three-byte runes = 66 bytes, so the 64-byte cut STRADDLES a rune
	// — a plain s[:64] (verified by mutation) yields invalid UTF-8 and
	// fails this pin; rune-safe truncation yields 63 bytes.
	multi := map[string]any{"prompt_cache_key": strings.Repeat("日", 22)}
	injectPromptCacheKey(deps, multi, "openai", "gpt-4")
	if got, _ := multi["prompt_cache_key"].(string); !utf8.ValidString(got) || len(got) != 63 {
		t.Errorf("multi-byte key = %d bytes (valid=%v), want the 63-byte rune-safe truncation", len(got), utf8.ValidString(got))
	}

	// Boundary: exactly MaxAffinityKeyLen forwards verbatim.
	exact := map[string]interface{}{"prompt_cache_key": strings.Repeat("e", MaxAffinityKeyLen)}
	injectPromptCacheKey(deps, exact, "openai", "gpt-4")
	if got, _ := exact["prompt_cache_key"].(string); len(got) != MaxAffinityKeyLen {
		t.Errorf("exact-bound key = %d chars, want verbatim", len(got))
	}
}
