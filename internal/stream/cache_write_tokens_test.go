package stream

import (
	"strings"
	"testing"
)

// Gateway Hardening II (work item 9cc28690, agent-router evidence): an
// Anthropic-relaying aggregator spells the cache dimensions INSIDE
// prompt_tokens_details / input_tokens_details — cached_tokens is the READ
// side and cache_write_tokens is the CREATION side, with the OpenAI prompt
// total already including both (the NENYA-167 prompt-split invariant).
// Pre-fix cache_write_tokens was invisible: warm-prefix writes billed at
// the full input rate, and neither the cache-write TTL extension nor the
// write-side billing ever saw the upstream's report (the read side —
// cached_tokens — was already accepted under both spellings, so the
// NENYA-190 tie-break was unaffected).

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
		// Prompt must stay the native input (80) — the anthropic fold adds
		// only NATIVE cache fields, so the details creation never
		// double-folds; the split sums over the derived miss.
		if got.Prompt != 80 {
			t.Fatalf("Prompt = %d, want the native 80 (details creation never double-folds)", got.Prompt)
		}
		if got.CacheHit != 30 || got.CacheCreation != 10 {
			t.Fatalf("got %+v, want Hit 30 / Creation 10 via input_tokens_details", got)
		}
		if got.CacheHit+got.CacheMiss+got.CacheCreation != got.Prompt {
			t.Fatalf("prompt split broken: %d + %d + %d != %d", got.CacheHit, got.CacheMiss, got.CacheCreation, got.Prompt)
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

// TestDetailsKeysYieldToNativeAnthropicFields pins the round-1 [M] gate:
// when NATIVE Anthropic cache fields are present, the details keys are
// skipped entirely — letting a details-only write set the decomposition
// flag flipped such shapes from the anthropic fold to the OpenAI branch,
// silently dropping the native reads (Prompt 270 → 100).
func TestDetailsKeysYieldToNativeAnthropicFields(t *testing.T) {
	got := NormalizeUsageTotals(map[string]interface{}{
		"prompt_tokens":               100.0,
		"cache_read_input_tokens":     60.0,
		"cache_creation_input_tokens": 110.0,
		"prompt_tokens_details":       map[string]interface{}{"cache_write_tokens": 25.0},
	})
	if got.Prompt != 270 {
		t.Fatalf("Prompt = %d, want the anthropic fold 270 (100 + 60 + 110)", got.Prompt)
	}
	if got.CacheHit != 60 || got.CacheCreation != 110 {
		t.Fatalf("got Hit %d / Creation %d, want the native 60 / 110 (details yield)", got.CacheHit, got.CacheCreation)
	}
}

// TestNativeHitWithDetailsWrite pins the per-dimension independence: a
// native hit field wins the READ side while the details object fills the
// WRITE side.
func TestNativeHitWithDetailsWrite(t *testing.T) {
	got := NormalizeUsageTotals(map[string]interface{}{
		"prompt_tokens":           100.0,
		"prompt_cache_hit_tokens": 60.0,
		"prompt_tokens_details":   map[string]interface{}{"cache_write_tokens": 25.0},
	})
	if got.CacheHit != 60 || got.CacheCreation != 25 {
		t.Fatalf("got Hit %d / Creation %d, want native 60 + details 25", got.CacheHit, got.CacheCreation)
	}
	if got.CacheHit+got.CacheMiss+got.CacheCreation != got.Prompt {
		t.Fatalf("prompt split broken: %d + %d + %d != %d", got.CacheHit, got.CacheMiss, got.CacheCreation, got.Prompt)
	}
}

// TestTTLMapYieldsDetailsWrite pins the ttlCreation gate (round 3): when
// the per-TTL breakdown is present it OWNS the creation side — a details
// cache_write_tokens is dropped rather than contradicting the breakdown
// (which must never exceed the total it decomposes).
func TestTTLMapYieldsDetailsWrite(t *testing.T) {
	got := NormalizeUsageTotals(map[string]interface{}{
		"prompt_tokens":         100.0,
		"prompt_tokens_details": map[string]interface{}{"cached_tokens": 20.0, "cache_write_tokens": 15.0},
		"cache_creation": map[string]interface{}{
			"ephemeral_5m_input_tokens": 40.0,
			"ephemeral_1h_input_tokens": 10.0,
		},
	})
	if got.CacheCreation5m != 40 || got.CacheCreation1h != 10 {
		t.Fatalf("TTL breakdown = %d/%d, want 40/10 (the map owns creation)", got.CacheCreation5m, got.CacheCreation1h)
	}
	if got.CacheCreation != 0 {
		t.Fatalf("CacheCreation = %d, want 0 (the details write yields to the TTL map)", got.CacheCreation)
	}
	if got.CacheHit != 0 {
		t.Fatalf("CacheHit = %d, want 0 (the details keys yield ENTIRELY when the TTL map is present — no partial decomposition flag)", got.CacheHit)
	}
	if got.Prompt != 100 {
		t.Fatalf("Prompt = %d, want 100", got.Prompt)
	}
}

// TestExtractUsage_TTLStateOnlyChunkEmits pins the reader gate extension
// (47a3eff0 round 1): a chunk whose usage object carries ONLY the per-TTL
// breakdown (every scalar dimension zero) must still emit — the callback
// needs the state for the accumulator's high-water.
func TestExtractUsage_TTLStateOnlyChunkEmits(t *testing.T) {
	r := NewSSETransformingReader(strings.NewReader(""), nil, nil)
	var got UsageData
	fired := false
	r.SetOnUsage(func(u UsageData) {
		fired = true
		got = u
	})
	r.extractUsageFromMap(map[string]interface{}{
		"usage": map[string]interface{}{
			"cache_creation": map[string]interface{}{"ephemeral_1h_input_tokens": 10.0},
		},
	})
	if !fired {
		t.Fatal("a TTL-state-only chunk was suppressed (the gate must emit it)")
	}
	if got.CacheCreation1hTokens != 10 {
		t.Fatalf("1h state = %d, want 10", got.CacheCreation1hTokens)
	}
}
