package mcpproxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/pipeline"
)

// ackHost is a fake Host whose canary scan always reports the given
// classification. Only ScanToolArgsCanary is reached on the unknown-tool
// path these pins drive; the embedded nil interface covers the rest.
type ackHost struct {
	Host    // nil-embedded: only ScanToolArgsCanary is reached
	tripped bool
	ack     bool
}

func (h ackHost) ScanToolArgsCanary(canary pipeline.CanarResult, args map[string]any, metrics *infra.Metrics, logger *slog.Logger, tool string) (tripped, ack, refuse bool) {
	return h.tripped, h.ack, false
}

// TestExecuteMCPCallsAcknowledgmentCountedOncePerRequest pins the
// tool-args acknowledgment latch (Plane NENYA-453): one request whose
// tool-call batch carries acknowledgment cues on EVERY call records the
// counter exactly once — the latch is per request, not per tool call.
// Heuristic noise signal — informational only, never an action.
func TestExecuteMCPCallsAcknowledgmentCountedOncePerRequest(t *testing.T) {
	gw := &gateway.NenyaGateway{
		Metrics:      infra.NewMetrics(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCPToolIndex: mcp.NewToolRegistry(),
	}
	calls := []mcpToolCall{
		{ID: "c1", Name: "unknown-one", Arguments: map[string]any{"q": "cue one"}},
		{ID: "c2", Name: "unknown-two", Arguments: map[string]any{"q": "cue two"}},
		{ID: "c3", Name: "unknown-three", Arguments: map[string]any{"q": "cue three"}},
	}
	results := ExecuteMCPCallsWithUnavailable(ackHost{ack: true}, mcpExecOptions{
		Ctx:       context.Background(),
		Calls:     calls,
		GW:        gw,
		AgentName: "agent",
		Canary:    pipeline.CanarResult{Token: "armed"},
	})
	if len(results) != len(calls) {
		t.Fatalf("results = %d, want %d", len(results), len(calls))
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	if !strings.Contains(buf.String(), `nenya_canary_acknowledgments_total{channel="tool_args"} 1`) {
		t.Fatalf("the acknowledgment must be counted exactly once per request:\n%s", buf.String())
	}
}
