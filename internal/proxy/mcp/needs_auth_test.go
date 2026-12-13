package mcpproxy

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/mcp/oauth"
)

// TestMarkMCPNeedsAuthFencedOnly pins the runtime needs_auth flip
// (409): a DEFINITIVE auth state — a fenced refresh grant
// (oauth.ErrGrantFenced) or a tokenless session (oauth.ErrNeedsAuth) —
// flips the server status to needs_auth (the boot asymmetry resolves
// here: arming failure = unavailable[], a RUNTIME dead grant =
// needs_auth, never failed); a bare credential rejection (a tool-ACL
// 403, a transient 401 the client heal may still clear) must NOT flip
// it — the NENYA-183 unavailable cooldown handles those.
func TestMarkMCPNeedsAuthFencedOnly(t *testing.T) {
	gw := &gateway.NenyaGateway{}

	markMCPNeedsAuth(gw, "srv", fmt.Errorf("tools/call failed: %w", oauth.ErrGrantFenced))
	entry, ok := gw.MCPServerStatus("srv")
	if !ok || entry.Status != gateway.MCPServerStatusNeedsAuth {
		t.Fatalf("a fenced grant must flip needs_auth: %+v ok=%v", entry, ok)
	}

	markMCPNeedsAuth(gw, "srv2", fmt.Errorf("no tokens: %w", oauth.ErrNeedsAuth))
	entry2, ok2 := gw.MCPServerStatus("srv2")
	if !ok2 || entry2.Status != gateway.MCPServerStatusNeedsAuth {
		t.Fatalf("a tokenless session must flip needs_auth: %+v ok=%v", entry2, ok2)
	}

	gw2 := &gateway.NenyaGateway{}
	markMCPNeedsAuth(gw2, "plain", errors.New("plain transport error"))
	markMCPNeedsAuth(gw2, "bare401", fmt.Errorf("x: %w", mcp.ErrAuthRejected))
	for _, name := range []string{"plain", "bare401"} {
		if _, ok := gw2.MCPServerStatus(name); ok {
			t.Fatalf("%s: a non-fence error must not flip needs_auth", name)
		}
	}
}
