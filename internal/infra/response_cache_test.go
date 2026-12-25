package infra

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestFingerprintUnscoped_Deterministic pins that the no-auth unscoped
// fingerprint (FingerprintPayloadScoped with an empty token and empty policy
// scope) is a pure function of the payload: identical inputs must keep
// sharing entries, or every request would be a cache miss.
func TestFingerprintUnscoped_Deterministic(t *testing.T) {
	payload := map[string]interface{}{
		"model":       "gpt-4",
		"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "hello"}},
		"temperature": 0.7,
	}
	h1 := FingerprintPayloadScoped(payload, "", "")
	h2 := FingerprintPayloadScoped(payload, "", "")
	if h1 == "" {
		t.Fatal("fingerprint returned empty string")
	}
	if h1 != h2 {
		t.Fatalf("same payload produced different fingerprints: %q != %q", h1, h2)
	}
}

func TestFingerprintUnscoped_KeyOrdering(t *testing.T) {
	json1 := `{"messages":[{"role":"user","content":"hi"}],"model":"gpt-4","temperature":0.5}`
	json2 := `{"temperature":0.5,"model":"gpt-4","messages":[{"content":"hi","role":"user"}]}`

	var p1, p2 map[string]interface{}
	if err := json.Unmarshal([]byte(json1), &p1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(json2), &p2); err != nil {
		t.Fatal(err)
	}

	h1 := FingerprintPayloadScoped(p1, "", "")
	h2 := FingerprintPayloadScoped(p2, "", "")
	if h1 != h2 {
		t.Fatalf("different key orderings produced different fingerprints: %q != %q", h1, h2)
	}
}

func TestFingerprintUnscoped_ExcludedFields(t *testing.T) {
	base := map[string]interface{}{
		"model":       "gpt-4",
		"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
		"temperature": 0.5,
		"top_p":       0.9,
	}
	h1 := FingerprintPayloadScoped(base, "", "")

	extra := map[string]interface{}{
		"model":       "gpt-4",
		"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
		"temperature": 0.5,
		"top_p":       0.9,
		"extra":       "should be ignored",
	}
	h2 := FingerprintPayloadScoped(extra, "", "")
	if h1 != h2 {
		t.Fatalf("extra field changed fingerprint: %q != %q", h1, h2)
	}
}

// TestFingerprintPayloadScoped_ResponseAffectingKnobs pins NENYA-486: the
// canonical key covers every response-affecting request knob — payloads
// differing only in one of them must produce DISTINCT fingerprints (they
// genuinely change the answer; the pre-fix ten-field subset served one
// cached answer to different questions), while a difference in a
// non-response-affecting metadata field must not (the exclusion contract —
// unknown top-level fields are audited loudly upstream, NENYA-186).
func TestFingerprintPayloadScoped_ResponseAffectingKnobs(t *testing.T) {
	base := map[string]interface{}{
		"model":    "gpt-4o",
		"messages": []interface{}{map[string]interface{}{"role": "user", "content": "hi"}},
	}
	fingerprint := func(p map[string]interface{}) string {
		return FingerprintPayloadScoped(p, "", "")
	}
	baseFp := fingerprint(base)
	knobs := []struct {
		field string
		value interface{}
	}{
		{"seed", 42},
		{"top_k", 0.7},
		{"frequency_penalty", 0.5},
		{"presence_penalty", 0.3},
		{"logit_bias", map[string]interface{}{"123": 5}},
		{"logprobs", true},
		{"top_logprobs", 3.0},
		{"n", 2.0},
		{"parallel_tool_calls", false},
		{"reasoning_effort", "high"},
		{"reasoning", map[string]interface{}{"effort": "high"}},
		{"thinking", map[string]interface{}{"type": "enabled", "budget_tokens": 1024}},
		// Round-1 MAJOR: known-but-unaudited fields — the fingerprint
		// runs BEFORE dispatch normalization, so the alias spelling
		// itself must key.
		{"max_completion_tokens", 1024},
		{"prediction", map[string]interface{}{"content": "expected"}},
		{"audio", map[string]interface{}{"voice": "alloy", "format": "mp3"}},
		{"modalities", []interface{}{"text", "audio"}},
		{"service_tier", "flex"},
	}
	for _, k := range knobs {
		t.Run(k.field, func(t *testing.T) {
			variant := make(map[string]interface{}, len(base)+1)
			for kk, vv := range base {
				variant[kk] = vv
			}
			variant[k.field] = k.value
			if fingerprint(variant) == baseFp {
				t.Fatalf("a payload differing only in %s must produce a DISTINCT fingerprint (wrong answers served otherwise)", k.field)
			}
		})
	}

	// Exclusion contract: metadata fields stay outside the key.
	metadata := make(map[string]interface{}, len(base)+1)
	for kk, vv := range base {
		metadata[kk] = vv
	}
	metadata["user"] = "someone-else"
	if fingerprint(metadata) != baseFp {
		t.Fatal("a metadata-only difference must NOT change the fingerprint (the exclusion contract)")
	}
	// Determinism control.
	if fingerprint(base) != baseFp {
		t.Fatal("the base fingerprint must be deterministic")
	}
}

func TestFingerprintUnscoped_EmptyPayload(t *testing.T) {
	h := FingerprintPayloadScoped(map[string]interface{}{}, "", "")
	if h == "" {
		t.Fatal("empty payload should still produce a fingerprint")
	}
}

func TestResponseCache_CacheMetrics(t *testing.T) {
	metrics := NewMetrics()
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, 1*time.Hour, metrics, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "key1", "m", false, []byte("response1"), nil)

	data, ok, _ := cache.Lookup(context.Background(), "key1", "", false, nil)
	if !ok || string(data) != "response1" {
		t.Fatal("cache hit should return value")
	}

	_, ok, _ = cache.Lookup(context.Background(), "nonexistent", "", false, nil)
	if ok {
		t.Fatal("nonexistent key should not be found")
	}

	buf := &strings.Builder{}
	metrics.WritePrometheus(buf)
	output := buf.String()

	if !strings.Contains(output, `nenya_cache_hit_total{`) || !strings.Contains(output, `type="exact"`) {
		t.Error("expected cache hit metric, got:", output)
	}
	if !strings.Contains(output, `nenya_cache_miss_total{`) || !strings.Contains(output, `type="exact"`) {
		t.Error("expected cache miss metric, got:", output)
	}
}

func TestResponseCache_StoreAndLookup(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "key1", "m", false, []byte("response1"), nil)
	cache.Store(context.Background(), "key2", "m", false, []byte("response2"), nil)

	data, ok, _ := cache.Lookup(context.Background(), "key1", "", false, nil)
	if !ok || string(data) != "response1" {
		t.Fatalf("expected response1, got %q, ok=%v", string(data), ok)
	}

	data, ok, _ = cache.Lookup(context.Background(), "key2", "", false, nil)
	if !ok || string(data) != "response2" {
		t.Fatalf("expected response2, got %q, ok=%v", string(data), ok)
	}

	_, ok, _ = cache.Lookup(context.Background(), "nonexistent", "", false, nil)
	if ok {
		t.Fatal("nonexistent key should not be found")
	}
}

func TestResponseCache_TTLExpiration(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 100*time.Millisecond, 50*time.Millisecond, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "key1", "m", false, []byte("response1"), nil)

	data, ok, _ := cache.Lookup(context.Background(), "key1", "", false, nil)
	if !ok || string(data) != "response1" {
		t.Fatal("should find entry immediately")
	}

	time.Sleep(150 * time.Millisecond)

	_, ok, _ = cache.Lookup(context.Background(), "key1", "", false, nil)
	if ok {
		t.Fatal("expired entry should not be found")
	}

	if cache.Len() != 0 {
		t.Fatalf("expected 0 entries after expiration, got %d", cache.Len())
	}
}

func TestResponseCache_LRU_Eviction(t *testing.T) {
	cache := NewResponseCache(3, 1<<20, 1*time.Hour, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "key1", "m", false, []byte("a"), nil)
	cache.Store(context.Background(), "key2", "m", false, []byte("b"), nil)
	cache.Store(context.Background(), "key3", "m", false, []byte("c"), nil)

	if cache.Len() != 3 {
		t.Fatalf("expected 3 entries, got %d", cache.Len())
	}

	cache.Store(context.Background(), "key4", "m", false, []byte("d"), nil)

	if cache.Len() != 3 {
		t.Fatalf("expected 3 entries after eviction, got %d", cache.Len())
	}

	_, ok, _ := cache.Lookup(context.Background(), "key1", "", false, nil)
	if ok {
		t.Fatal("oldest entry (key1) should have been evicted")
	}

	data, ok, _ := cache.Lookup(context.Background(), "key2", "", false, nil)
	if !ok || string(data) != "b" {
		t.Fatal("key2 should still exist")
	}

	data, ok, _ = cache.Lookup(context.Background(), "key4", "", false, nil)
	if !ok || string(data) != "d" {
		t.Fatal("key4 should exist")
	}
}

func TestResponseCache_MaxEntryBytes(t *testing.T) {
	cache := NewResponseCache(10, 100, 1*time.Hour, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "small", "m", false, []byte("hello"), nil)
	data, ok, _ := cache.Lookup(context.Background(), "small", "", false, nil)
	if !ok || string(data) != "hello" {
		t.Fatal("small entry should be stored")
	}

	largeData := strings.Repeat("x", 200)
	cache.Store(context.Background(), "large", "m", false, []byte(largeData), nil)

	_, ok, _ = cache.Lookup(context.Background(), "large", "", false, nil)
	if ok {
		t.Fatal("oversized entry should not be stored")
	}

	if cache.Len() != 1 {
		t.Fatalf("expected 1 entry, got %d", cache.Len())
	}
}

func TestResponseCache_StoreUpdate(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "key1", "m", false, []byte("v1"), nil)
	cache.Store(context.Background(), "key1", "m", false, []byte("v2"), nil)

	if cache.Len() != 1 {
		t.Fatalf("expected 1 entry after update, got %d", cache.Len())
	}

	data, ok, _ := cache.Lookup(context.Background(), "key1", "", false, nil)
	if !ok || string(data) != "v2" {
		t.Fatalf("expected v2, got %q", data)
	}
}

func TestResponseCache_EmptyKeyAndData(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "", "m", false, []byte("data"), nil)
	if cache.Len() != 0 {
		t.Fatal("empty key should not be stored")
	}

	cache.Store(context.Background(), "key", "m", false, nil, nil)
	if cache.Len() != 0 {
		t.Fatal("nil data should not be stored")
	}

	cache.Store(context.Background(), "key", "m", false, []byte{}, nil)
	if cache.Len() != 0 {
		t.Fatal("empty data should not be stored")
	}
}

func TestResponseCache_BackgroundEvictor(t *testing.T) {
	cache := NewResponseCache(100, 1<<20, 200*time.Millisecond, 100*time.Millisecond, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	for i := 0; i < 50; i++ {
		cache.Store(context.Background(), fmt.Sprintf("key%d", i), "m", false, []byte(fmt.Sprintf("val%d", i)), nil)
	}

	if cache.Len() != 50 {
		t.Fatalf("expected 50 entries, got %d", cache.Len())
	}

	time.Sleep(350 * time.Millisecond)

	if cache.Len() != 0 {
		t.Fatalf("expected 0 entries after background eviction, got %d", cache.Len())
	}
}

func TestResponseCache_Stop(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, 50*time.Millisecond, nil, nil, false, 0.9, nil)

	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(200 * time.Millisecond)
		cache.Stop()
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop should complete without hanging")
	}
}

func TestResponseCache_ConcurrentAccess(t *testing.T) {
	cache := NewResponseCache(100, 1<<20, 10*time.Minute, 1*time.Hour, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			key := fmt.Sprintf("key%d", idx)
			cache.Store(context.Background(), key, "m", false, []byte(fmt.Sprintf("val%d", idx)), nil)
			time.Sleep(time.Microsecond * time.Duration(idx%5))
			cache.Lookup(context.Background(), key, "", false, nil)
			cache.Lookup(context.Background(), "nonexistent", "", false, nil)
		}(i)
	}
	wg.Wait()

	expected := 100
	if cache.Len() != expected {
		t.Fatalf("expected %d entries after concurrent access, got %d", expected, cache.Len())
	}
}

func TestResponseCache_BackgroundEvictorRemovesExpiredFirst(t *testing.T) {
	cache := NewResponseCache(5, 1<<20, 50*time.Millisecond, 20*time.Millisecond, nil, nil, false, 0.9, nil)
	defer cache.Stop()

	cache.Store(context.Background(), "expires-soon", "m", false, []byte("a"), nil)
	cache.Store(context.Background(), "expires-soon-2", "m", false, []byte("b"), nil)

	time.Sleep(70 * time.Millisecond)

	for i := 0; i < 3; i++ {
		cache.Store(context.Background(), fmt.Sprintf("fresh%d", i), "m", false, []byte(fmt.Sprintf("f%d", i)), nil)
	}

	time.Sleep(40 * time.Millisecond)

	_, ok, _ := cache.Lookup(context.Background(), "expires-soon", "", false, nil)
	if ok {
		t.Fatal("expired entries should be cleaned up by background evictor")
	}
	_, ok, _ = cache.Lookup(context.Background(), "expires-soon-2", "", false, nil)
	if ok {
		t.Fatal("expired entries should be cleaned up by background evictor")
	}

	for i := 0; i < 3; i++ {
		_, ok, _ := cache.Lookup(context.Background(), fmt.Sprintf("fresh%d", i), "", false, nil)
		if !ok {
			t.Fatalf("fresh entry fresh%d should still exist", i)
		}
	}
}

// Stop must be idempotent (AUD-07 review): gateway disposal can reach Stop
// from more than one path (reload drain, process shutdown), and a second
// close(stopCh) would panic. The explicit postcondition: after the double
// stop the cache is inert but readable (a Get on the empty cache is a miss,
// not a panic).
func TestResponseCache_StopIdempotent(t *testing.T) {
	cache := NewResponseCache(10, 1<<20, 1*time.Hour, time.Hour, nil, nil, false, 0.9, nil)
	cache.Stop()
	cache.Stop() // must not panic
	if n := cache.Len(); n != 0 {
		t.Fatalf("a stopped cache must stay readable: Len = %d, want 0", n)
	}
}
