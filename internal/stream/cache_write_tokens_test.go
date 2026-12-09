package stream

import "testing"

// Gateway Hardening II (work item 9cc28690, agent-router evidence): an
// Anthropic-relaying aggregator spells the cache dimensions INSIDE
// prompt_tokens_details / input_tokens_details — cached_tokens is the READ
// side and cache_write_tokens is the CREATION side, with the OpenAI prompt
// total already including both (the NENYA-167 prompt-split invariant).
// Pre-fix cache_write_tokens was invisible: warm-prefix writes billed at
// the full input rate and the NENYA-190 warm-cache tie-break never saw the
// warmth the upstream reported.

// TestPromptTokensDetailsCacheWriteAccepted pins the accepted spellings and
// the split arithmetic.
func TestPromptTokensDetailsCacheWriteAccepted(t *testing.T) {
	t.Run("chat spelling folds write into creation with derived miss", func(t *testing.T) {
		got := NormalizeUsageTotals(map[string]interface{}{
			"prompt_tokens":         100.0,
			"completion_tokens":     20.0,
			"total_tokens":          120.0,
			"prompt_tokens_details": map[string]interface{}{"cached_tokens": 60.0, "cache_write_tokens": 25.0},
		})
		if got.Prompt != 100 || got.CacheHit != 60 || got.CacheCreation != 25 {
			t.Fatalf("got %+v, want Prompt 100 / Hit 60 / Creation 25", got)
		}
		if got.CacheMiss != 15 {
			t.Fatalf("derived CacheMiss = %d, want 15 (100 - 60 - 25)", got.CacheMiss)
		}
		if got.CacheHit+got.CacheMiss+got.CacheCreation != got.Prompt {
			t.Fatalf("prompt split broken: %d + %d + %d != %d", got.CacheHit, got.CacheMiss, got.CacheCreation, got.Prompt)
		}
	})
	t.Run("responses spelling accepted too", func(t *testing.T) {
		got := NormalizeUsageTotals(map[string]interface{}{
			"input_tokens":         80.0,
			"input_tokens_details": map[string]interface{}{"cached_tokens": 30.0, "cache_write_tokens": 10.0},
		})
		if got.CacheHit != 30 || got.CacheCreation != 10 {
			t.Fatalf("got %+v, want Hit 30 / Creation 10 via input_tokens_details", got)
		}
	})
	t.Run("write-only details still decompose", func(t *testing.T) {
		got := NormalizeUsageTotals(map[string]interface{}{
			"prompt_tokens":         50.0,
			"prompt_tokens_details": map[string]interface{}{"cache_write_tokens": 20.0},
		})
		if got.CacheCreation != 20 || got.CacheMiss != 30 {
			t.Fatalf("got %+v, want Creation 20 with derived Miss 30", got)
		}
	})
	t.Run("native creation spelling wins over details", func(t *testing.T) {
		got := NormalizeUsageTotals(map[string]interface{}{
			"prompt_tokens":         100.0,
			"cache_creation_tokens": 8.0,
			"prompt_tokens_details": map[string]interface{}{"cache_write_tokens": 25.0},
		})
		if got.CacheCreation != 8 {
			t.Fatalf("CacheCreation = %d, want the native 8 to win", got.CacheCreation)
		}
	})
	t.Run("explicit miss wins over the derived remainder", func(t *testing.T) {
		got := NormalizeUsageTotals(map[string]interface{}{
			"prompt_tokens":            100.0,
			"prompt_cache_miss_tokens": 5.0,
			"prompt_tokens_details":    map[string]interface{}{"cached_tokens": 60.0, "cache_write_tokens": 25.0},
		})
		if got.CacheMiss != 5 {
			t.Fatalf("CacheMiss = %d, want the provider-reported 5", got.CacheMiss)
		}
	})
}
