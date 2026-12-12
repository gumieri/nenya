package mcpproxy

// NENYA-396: cache-stable tool declarations. With tool_search on, the
// relevance selection rewrites the injected declaration set per turn, and
// both the set and its order feed the upstream provider prompt-cache
// prefix. StabilizeSelection is the single wire seam: it serializes the
// final set in canonical name order (the constant anchor) and, when a TTL
// window is configured, retains tools injected for the conversation within
// the window (hysteresis) via the infra memo. ConversationFingerprint
// derives the memo key's conversation component.

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/pipeline"
)

// conversationFingerprintMaxBytes caps the hashed prefix of the first user
// message: the fingerprint needs turn-stability, not adversarial
// collision resistance over unbounded payloads.
const conversationFingerprintMaxBytes = 4096

// fingerprintSeed distinguishes an absent fingerprint (no user message in
// the conversation — stabilization fails open to the fresh selection) from
// an empty first user message, which is itself a stable identity.
const fingerprintSeed = "\x00none"

// ConversationFingerprint hashes the first user message into the memo key's
// conversation component: stable across the turns of one conversation
// (earlier messages never change), different across conversations unless
// they open identically — a shared key merges the stability windows, which
// is cache-safe (identical prefixes inject identical sets) and bounded by
// the TTL. Content text is extracted through the pipeline's extractor so
// array content blocks (the OpenCode/Claude wire shape) hash by their text
// instead of collapsing into one shared identity, and the content's wire
// shape tags the hash so a string and an array carrying equal text never
// collide (round-1 finding 1). Empty when no user message exists.
func ConversationFingerprint(messages []any) string {
	for _, msg := range messages {
		m, ok := msg.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			text := pipeline.ExtractContentText(m)
			if len(text) > conversationFingerprintMaxBytes {
				text = text[:conversationFingerprintMaxBytes]
			}
			sum := sha256.Sum256([]byte(fingerprintSeed + contentShape(m) + text))
			return hex.EncodeToString(sum[:])
		}
	}
	return ""
}

// contentShape tags the hashed input with the first user message's content
// wire shape ("s" string, "a" array, "n" none/other): two conversations
// whose openers carry equal text in DIFFERENT shapes keep distinct windows.
func contentShape(msg map[string]any) string {
	raw, ok := msg["content"]
	if !ok {
		return "n:"
	}
	switch raw.(type) {
	case string:
		return "s:"
	case []any:
		return "a:"
	default:
		return "n:"
	}
}

// StabilizeSelection applies the NENYA-396 stability layer to a fresh
// relevance selection: canonical name-asc serialization order (the constant
// anchor — the same set renders byte-identically regardless of relevance
// order) and, when ttl > 0 and a memo is provided, TTL retention of tools
// injected for this conversation within the window (hysteresis — the
// upstream prefix cache survives turn-to-turn set changes; a tool unseen
// for ttl decays, a name the catalog dropped never resurfaces). retainedAny
// reports whether the result carries tools the fresh selection alone would
// not have injected (driving the selected_stable outcome). Nil memo, ttl
// <= 0, or an empty fingerprint with retention requested: canonical order
// only — today's set, deterministically ordered.
func StabilizeSelection(memo *infra.ToolSelectionMemo, agentKey, convHash string, fresh []mcp.Tool, catalog []mcp.Tool, ttl time.Duration) ([]mcp.Tool, bool) {
	// The canonical sort must not reorder the caller's slice: on the
	// memo-skip path `out` would alias the caller's slice (the
	// selected_full_catalog path returns the catalog unchanged), so the
	// copy here owns the ordering (round-1 finding 3).
	out := append([]mcp.Tool(nil), fresh...)
	retainedAny := false
	if memo != nil && ttl > 0 && convHash != "" && len(fresh) > 0 {
		freshNames := make([]string, len(fresh))
		catalogNames := make([]string, len(catalog))
		byName := make(map[string]mcp.Tool, len(catalog))
		for i, tl := range fresh {
			freshNames[i] = tl.Name
		}
		for i, tl := range catalog {
			catalogNames[i] = tl.Name
			byName[tl.Name] = tl
		}
		names := memo.Stabilize(agentKey+"\x00"+convHash, freshNames, catalogNames, ttl)
		tools := make([]mcp.Tool, 0, len(names))
		freshSet := make(map[string]struct{}, len(freshNames))
		for _, n := range freshNames {
			freshSet[n] = struct{}{}
		}
		for _, n := range names {
			tl, ok := byName[n]
			if !ok {
				continue // catalog changed underneath the window: decayed
			}
			tools = append(tools, tl)
			if _, was := freshSet[n]; !was {
				retainedAny = true
			}
		}
		out = tools
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, retainedAny
}
