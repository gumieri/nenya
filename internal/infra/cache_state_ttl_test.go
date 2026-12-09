package infra

import (
	"testing"
	"time"
)

// TestCacheStateTrackerWarmHonorsWriteTTL pins the TTL-aware freshness
// window (Gateway Hardening II, LiteLLM #46084/#42014 analog): a 1h-TTL
// cache write keeps the prefix live an hour, far beyond the fleet
// 10-minute freshness window — the reorder tie-break must not treat the
// target as cold (and switch, re-ingesting the prefix at first-turn rates)
// while a live long-TTL prefix still serves it.
func TestCacheStateTrackerWarmHonorsWriteTTL(t *testing.T) {
	tr := NewCacheStateTracker()
	tr.RecordWarmth("m", "p1", 800, 1000, 3600)

	// 20 minutes after the last hit: stale per CacheWarmMaxAge, live per
	// the 1h write TTL.
	tr.mu.Lock()
	tr.entries[LatencyKey{Model: "m", Provider: "p1"}].lastHitNano.Store(time.Now().Add(-20 * time.Minute).UnixNano())
	tr.mu.Unlock()
	if !tr.Warm("m", "p1") {
		t.Fatal("a 20-minute-old hit behind a 1h cache-write TTL must count as warm")
	}
	snap := tr.Snapshot()["m:p1"]
	if !snap.Warm || snap.CacheWriteTTLSeconds != 3600 {
		t.Fatalf("the snapshot must carry the TTL and agree: %+v", snap)
	}

	// Beyond the TTL the prefix is dead: cold again.
	tr.mu.Lock()
	tr.entries[LatencyKey{Model: "m", Provider: "p1"}].lastHitNano.Store(time.Now().Add(-2 * time.Hour).UnixNano())
	tr.mu.Unlock()
	if tr.Warm("m", "p1") {
		t.Fatal("a hit older than the write TTL must not count as warm")
	}
}

// TestCacheStateTrackerWriteTTLMaxAggregates pins the conservative
// aggregation: a later 5m write never shrinks a window a 1h write opened —
// the cost of staying on a possibly-live prefix is one cheap request, the
// cost of switching off a live one is a full-price re-ingest.
func TestCacheStateTrackerWriteTTLMaxAggregates(t *testing.T) {
	tr := NewCacheStateTracker()
	tr.RecordWarmth("m", "p", 800, 1000, 3600)
	tr.RecordWarmth("m", "p", 100, 1000, 300)
	if got := tr.Snapshot()["m:p"].CacheWriteTTLSeconds; got != 3600 {
		t.Fatalf("CacheWriteTTLSeconds = %v, want the max (3600)", got)
	}
}

// TestCacheStateTrackerNoTTLKeepsFleetWindow pins the default: without an
// observed write TTL the fleet 10-minute freshness window holds unchanged.
func TestCacheStateTrackerNoTTLKeepsFleetWindow(t *testing.T) {
	tr := NewCacheStateTracker()
	tr.Record("m", "p1", 800, 1000)
	tr.mu.Lock()
	tr.entries[LatencyKey{Model: "m", Provider: "p1"}].lastHitNano.Store(time.Now().Add(-CacheWarmMaxAge - time.Minute).UnixNano())
	tr.mu.Unlock()
	if tr.Warm("m", "p1") {
		t.Fatal("without a write TTL the fleet freshness window must hold")
	}
	if got := tr.Snapshot()["m:p1"].CacheWriteTTLSeconds; got != 0 {
		t.Fatalf("CacheWriteTTLSeconds = %v, want 0 (no breakdown observed)", got)
	}
}
