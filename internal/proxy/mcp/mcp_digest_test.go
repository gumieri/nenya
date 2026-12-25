package mcpproxy

import (
	"regexp"
	"testing"

	"github.com/nenya/internal/mcp"
)

// NENYA-487 pins: per-server tool-definition integrity digests — a
// definition that drifts between discovery and a later injection is
// dropped (or the whole server's set refused under drop_all), tools
// without a configured digest pass (opt-in), and a digest-compute
// failure drops (fail closed).

// digestTool builds a deterministic fixture tool.
func digestTool(name, desc string) mcp.Tool {
	return mcp.Tool{
		Name:        name,
		Description: desc,
		InputSchema: mcp.InputSchema{
			Type:       "object",
			Properties: map[string]any{"path": map[string]any{"type": "string"}},
			Required:   []string{"path"},
		},
	}
}

// digestsFor computes the correct digests for the given tools.
func digestsFor(t *testing.T, tools ...mcp.Tool) map[string]string {
	t.Helper()
	out := make(map[string]string, len(tools))
	for _, tool := range tools {
		d, err := mcp.ToolDigest(tool)
		if err != nil {
			t.Fatalf("digest(%s): %v", tool.Name, err)
		}
		out[tool.Name] = d
	}
	return out
}

// TestToolDigestCanonical pins the digest itself: 64-char lowercase hex,
// deterministic across equal-but-distinct schema maps (Go sorts map
// keys, so key order in the source JSON cannot change the digest), and
// sensitive to every covered field (name, description, schema).
func TestToolDigestCanonical(t *testing.T) {
	t.Parallel()
	hexRe := regexp.MustCompile(`^[0-9a-f]{64}$`)

	a := digestTool("read", "Reads a file")
	aAgain := digestTool("read", "Reads a file")
	da, err := mcp.ToolDigest(a)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	db, err := mcp.ToolDigest(aAgain)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if da != db {
		t.Fatal("two equal definitions must produce the same digest")
	}
	if !hexRe.MatchString(da) {
		t.Fatalf("digest = %q, want 64-char lowercase hex", da)
	}

	for name, variant := range map[string]mcp.Tool{
		"description": digestTool("read", "Reads a file NOW"),
		"name":        digestTool("write", "Reads a file"),
		"schema": {Name: "read", Description: "Reads a file", InputSchema: mcp.InputSchema{
			Type:       "object",
			Properties: map[string]any{"path": map[string]any{"type": "string"}, "flag": map[string]any{"type": "boolean"}},
			Required:   []string{"path"},
		}},
	} {
		d, err := mcp.ToolDigest(variant)
		if err != nil {
			t.Fatalf("digest(%s variant): %v", name, err)
		}
		if d == da {
			t.Fatalf("a %s change must alter the digest", name)
		}
	}
}

// TestVerifyToolDigests pins the injection-time verification.
func TestVerifyToolDigests(t *testing.T) {
	t.Parallel()
	read := digestTool("read", "Reads a file")
	write := digestTool("write", "Writes a file")
	both := []mcp.Tool{read, write}
	allDigests := digestsFor(t, read, write)

	t.Run("no configured digests passes everything through", func(t *testing.T) {
		kept, verdict := VerifyToolDigests(both, nil, "")
		if len(kept) != 2 || verdict.Refused || len(verdict.Dropped) != 0 {
			t.Fatalf("kept=%d refused=%v dropped=%v, want an unconditional pass", len(kept), verdict.Refused, verdict.Dropped)
		}
	})

	t.Run("matching digests keep everything", func(t *testing.T) {
		kept, verdict := VerifyToolDigests(both, allDigests, "drop")
		if len(kept) != 2 || verdict.Refused || len(verdict.Dropped) != 0 {
			t.Fatalf("kept=%d refused=%v dropped=%v, want both kept", len(kept), verdict.Refused, verdict.Dropped)
		}
	})

	t.Run("a drifted definition drops only that tool", func(t *testing.T) {
		// write's advertised definition drifted after discovery: the
		// configured digest (read's) no longer matches the live tool.
		drifted := map[string]string{"read": allDigests["read"], "write": allDigests["read"]}
		kept, verdict := VerifyToolDigests(both, drifted, "drop")
		if len(kept) != 1 || kept[0].Name != "read" {
			t.Fatalf("kept = %v, want only read", names(kept))
		}
		if verdict.Refused || len(verdict.Dropped) != 1 || verdict.Dropped[0] != "write" {
			t.Fatalf("verdict = %+v, want write dropped and no refusal", verdict)
		}
	})

	t.Run("drop_all refuses the whole set on any mismatch", func(t *testing.T) {
		drifted := map[string]string{"read": allDigests["read"], "write": allDigests["read"]}
		kept, verdict := VerifyToolDigests(both, drifted, "drop_all")
		if len(kept) != 0 {
			t.Fatalf("kept = %v, want the whole set refused", names(kept))
		}
		if !verdict.Refused {
			t.Fatal("verdict.Refused = false, want true")
		}
	})

	t.Run("undigested tools pass (opt-in)", func(t *testing.T) {
		kept, verdict := VerifyToolDigests(both, map[string]string{"read": allDigests["read"]}, "drop")
		if len(kept) != 2 || verdict.Refused || len(verdict.Dropped) != 0 {
			t.Fatalf("kept=%d refused=%v dropped=%v, want read verified and write passed", len(kept), verdict.Refused, verdict.Dropped)
		}
	})

	t.Run("a compute failure drops (fail closed)", func(t *testing.T) {
		// A value json.Marshal cannot render: only constructible in Go
		// (wire-decoded JSON is always marshalable), which is exactly
		// the point — the compute-failure path must be pinned.
		broken := mcp.Tool{
			Name:        "broken",
			Description: "unmarshalable schema",
			InputSchema: mcp.InputSchema{
				Type:       "object",
				Properties: map[string]any{"ch": make(chan int)},
			},
		}
		if _, err := mcp.ToolDigest(broken); err == nil {
			t.Fatal("ToolDigest must fail on an unmarshalable schema")
		}
		kept, verdict := VerifyToolDigests([]mcp.Tool{broken}, map[string]string{"broken": "0"}, "drop")
		if len(kept) != 0 || len(verdict.Dropped) != 1 || verdict.Dropped[0] != "broken" {
			t.Fatalf("kept=%v dropped=%v, want the compute failure to drop the tool", names(kept), verdict.Dropped)
		}
	})
}

// names renders kept tool names for assertion messages.
func names(tools []mcp.Tool) []string {
	out := make([]string, 0, len(tools))
	for _, tool := range tools {
		out = append(out, tool.Name)
	}
	return out
}
