package infra

// NENYA-396: cache-stable MCP tool declarations. When relevance-based tool
// selection (tool_search) rewrites the injected declaration set on every
// turn, the upstream provider prefix cache — which keys on the serialized
// request prefix including the tools array — is invalidated turn-to-turn.
// The memo remembers, per conversation key, when each tool name was last
// freshly selected so the chat wiring can retain tools for a TTL window
// (hysteresis): the injected set is stable across turns and decays only
// after the window. Dependency-free by design (name strings only): the
// proxy layer maps names back to declarations.

import (
	"sync"
	"time"
)

// toolStabilityMaxEntries bounds the memo registry: a gateway serving many
// conversations cannot grow the map without bound. Entries are evicted
// lazily when the cap is hit — expired first, then the oldest-updated.
// Mirrors the resilience model-lock registry's lazy-prune pattern.
const toolStabilityMaxEntries = 1024

// ToolSelectionMemo remembers when each MCP tool name was last freshly
// selected per conversation key, for the NENYA-396 TTL-preservation layer.
// All methods are nil-safe and safe for concurrent use; the clock is
// injectable for deterministic tests (nil means time.Now).
type ToolSelectionMemo struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*toolStabilityEntry
}

// toolStabilityEntry is one conversation's retention state: the instant each
// tool name was last FRESHLY selected (retained tools keep their old stamp —
// otherwise they would never decay) and the entry's last touch, used for
// pruning.
type toolStabilityEntry struct {
	lastSelected map[string]time.Time
	updatedAt    time.Time
}

// NewToolSelectionMemo returns an empty memo. The now function is injectable
// for deterministic tests; nil selects time.Now.
func NewToolSelectionMemo(now func() time.Time) *ToolSelectionMemo {
	if now == nil {
		now = time.Now
	}
	return &ToolSelectionMemo{
		now:     now,
		entries: make(map[string]*toolStabilityEntry),
	}
}

// Stabilize returns the names to inject for key's next request: the fresh
// selection plus every catalog name whose last fresh selection is within
// ttl (hysteresis, NENYA-396). Fresh names refresh their stamps; retained
// names keep theirs, so a tool disappears ttl after its last fresh
// selection. Names no longer in catalogNames decay immediately (a server's
// catalog changed underneath the window). The result is deduplicated but
// ORDERED by the caller (the canonical serialization order lives at the
// wire seam). Nil memo, ttl <= 0, or an empty fresh selection returns
// freshNames unchanged — stabilization never invents tools and never runs
// without an enabled window.
func (m *ToolSelectionMemo) Stabilize(key string, freshNames, catalogNames []string, ttl time.Duration) []string {
	if m == nil || ttl <= 0 || len(freshNames) == 0 {
		return freshNames
	}
	catalogSet := make(map[string]struct{}, len(catalogNames))
	for _, n := range catalogNames {
		catalogSet[n] = struct{}{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	entry := m.entries[key]
	if entry == nil {
		if len(m.entries) >= toolStabilityMaxEntries {
			m.pruneLocked(now, ttl)
		}
		entry = &toolStabilityEntry{lastSelected: make(map[string]time.Time)}
		m.entries[key] = entry
	}
	out := make([]string, 0, len(freshNames)+len(entry.lastSelected))
	taken := make(map[string]struct{}, len(freshNames)+len(entry.lastSelected))
	for _, n := range freshNames {
		if _, dup := taken[n]; dup {
			continue
		}
		taken[n] = struct{}{}
		out = append(out, n)
		entry.lastSelected[n] = now
	}
	for n, stamp := range entry.lastSelected {
		if _, dup := taken[n]; dup {
			continue
		}
		if now.Sub(stamp) >= ttl {
			// Past the window: decay. Deleting here is the housekeeping
			// pass; a live re-selection re-adds the stamp below.
			delete(entry.lastSelected, n)
			continue
		}
		if _, ok := catalogSet[n]; !ok {
			// The catalog no longer carries the name: the retention
			// window cannot resurrect a removed declaration.
			delete(entry.lastSelected, n)
			continue
		}
		taken[n] = struct{}{}
		out = append(out, n)
	}
	entry.updatedAt = now
	return out
}

// pruneLocked evicts expired entries first, then the oldest-updated, until
// the registry is under the cap. Called with mu held.
func (m *ToolSelectionMemo) pruneLocked(now time.Time, ttl time.Duration) {
	for k, e := range m.entries {
		if now.Sub(e.updatedAt) > ttl {
			delete(m.entries, k)
		}
	}
	for len(m.entries) >= toolStabilityMaxEntries {
		oldestKey := ""
		var oldest time.Time
		for k, e := range m.entries {
			if oldest.IsZero() || e.updatedAt.Before(oldest) {
				oldestKey, oldest = k, e.updatedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(m.entries, oldestKey)
	}
}
