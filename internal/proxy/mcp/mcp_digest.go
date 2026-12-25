package mcpproxy

import (
	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/mcp"
)

// Tool digest actions (NENYA-487). "drop" (the default) drops the
// mismatching tool only; "drop_all" refuses the server's ENTIRE tool set
// for the request — for operators who treat any drift as server
// compromise. An empty spelling means "drop"; the config loader
// validates the closed set, and an unknown spelling at runtime falls
// back to "drop" (defense in depth).
const (
	ToolDigestActionDrop    = "drop"
	ToolDigestActionDropAll = "drop_all"
)

// ToolDigestVerdict reports what one verification pass did (NENYA-487):
// Dropped names the tools removed under the "drop" action (mismatch or
// compute failure); Refused marks a "drop_all" action that removed the
// whole set.
type ToolDigestVerdict struct {
	Dropped []string
	Refused bool
}

// VerifyToolDigests checks live tool definitions against the server's
// configured digests (NENYA-487): a tool WITH a configured digest is
// re-digested and compared — a mismatch drops it ("drop") or refuses the
// whole set ("drop_all"); a digest-compute failure drops (fail closed);
// a tool WITHOUT a configured digest passes (opt-in per tool). With no
// configured digests the set passes through untouched. The comparison is
// the operator's trust decision made at load time, so equality — not
// secrecy — is the property compared.
func VerifyToolDigests(tools []mcp.Tool, digests map[string]string, action string) ([]mcp.Tool, ToolDigestVerdict) {
	if len(digests) == 0 {
		return tools, ToolDigestVerdict{}
	}
	dropAll := action == ToolDigestActionDropAll
	var kept []mcp.Tool
	var verdict ToolDigestVerdict
	for _, tool := range tools {
		want, configured := digests[tool.Name]
		if !configured {
			kept = append(kept, tool)
			continue
		}
		got, err := mcp.ToolDigest(tool)
		if err != nil || got != want {
			verdict.Dropped = append(verdict.Dropped, tool.Name)
			continue
		}
		kept = append(kept, tool)
	}
	if dropAll && len(verdict.Dropped) > 0 {
		return nil, ToolDigestVerdict{Refused: true}
	}
	return kept, verdict
}

// filterToolDigests applies one server's tool_digests config to the
// granted tools (NENYA-487), at injection time — every request re-verifies
// the live catalog, so a definition that drifted since discovery never
// reaches the upstream. An unconfigured server has no digests: the set
// passes through untouched (zero verdict). Mismatches WARN and count
// nenya_mcp_tool_digest_mismatch_total{server, action}. The verdict lets
// the caller distinguish "the digest filter acted" from "nothing to do".
func filterToolDigests(gw *gateway.NenyaGateway, serverName, agentName string, granted []mcp.Tool) ([]mcp.Tool, ToolDigestVerdict) {
	server, ok := gw.Config.MCPServers[serverName]
	if !ok || len(server.ToolDigests) == 0 {
		return granted, ToolDigestVerdict{}
	}
	action := server.DigestAction
	if action == "" {
		action = ToolDigestActionDrop
	}
	kept, verdict := VerifyToolDigests(granted, server.ToolDigests, action)
	if len(verdict.Dropped) == 0 {
		return kept, verdict
	}
	if verdict.Refused {
		gw.Logger.Warn("MCP tool digest mismatch; refusing the server's whole tool set",
			"server", serverName, "agent", agentName, "action", action, "mismatched", verdict.Dropped)
		gw.Metrics.RecordToolDigestMismatch(serverName, ToolDigestActionDropAll)
		return nil, verdict
	}
	gw.Logger.Warn("MCP tool definition drifted from its configured digest; dropping the tool",
		"server", serverName, "agent", agentName, "action", action, "dropped", verdict.Dropped)
	gw.Metrics.RecordToolDigestMismatch(serverName, ToolDigestActionDrop)
	return kept, verdict
}
