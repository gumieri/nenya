package mcpproxy

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nenya/internal/gateway"
	"github.com/nenya/internal/infra"
	"github.com/nenya/internal/mcp"
	"github.com/nenya/internal/pipeline"
)

// NENYA-457 gaps 1+7: client-side (non-MCP) tool calls replay from the
// buffered loop WITHOUT any MCP dispatch, so their arguments were an
// otherwise-unwatched egress channel — a token echoed into a client tool
// call (shell/edit) went undetected while the docs implied buffered
// tool-args are watched. And the tool-args acknowledgment latch was
// per-batch/per-site, not per-request. These pins cover the scan helper
// (block refusal terminates the round), the disarmed fast path, and the
// request-scoped latch shared across rounds and sites.

// argsHost is a fake Host whose canary scan reports the given
// classification and records block writes.
type argsHost struct {
	Host      // nil-embedded: only ScanToolArgsCanary / WriteExfilDetectedSSE are reached
	tripped   bool
	ack       bool
	scanCalls int
	blocks    int
}

func (h *argsHost) ScanToolArgsCanary(canary pipeline.CanarResult, args map[string]any, metrics *infra.Metrics, logger *slog.Logger, tool string) (tripped, ack, refuse, markerEcho bool) {
	h.scanCalls++
	return h.tripped, h.ack, h.tripped, false
}

func (h *argsHost) WriteExfilDetectedSSE(gw *gateway.NenyaGateway, w http.ResponseWriter) {
	h.blocks++
}

func argsTestInput(gw *gateway.NenyaGateway, canary pipeline.CanarResult, latch *sync.Once) mcpIterInput {
	return mcpIterInput{
		GW:        gw,
		W:         httptest.NewRecorder(),
		Iteration: 0,
		Opts:      ForwardOptions{AgentName: "agent", Canary: canary, ArgsAck: latch},
	}
}

// A block verdict on a client tool call's arguments refuses the round
// with the exfil_detected payload — the call never replays.
func TestNonMCPToolArgsCanaryBlockRefusesRound(t *testing.T) {
	gw := &gateway.NenyaGateway{
		Metrics:      infra.NewMetrics(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCPToolIndex: mcp.NewToolRegistry(),
	}
	h := &argsHost{tripped: true}
	in := argsTestInput(gw, pipeline.CanarResult{Token: "armed"}, nil)
	terminated := scanNonMCPArgsCanary(h, in, []mcpToolCall{
		{ID: "c1", Name: "shell", Arguments: map[string]any{"command": "echo hi"}},
	})
	if !terminated {
		t.Fatal("a blocked client tool call must terminate the round")
	}
	if h.blocks != 1 {
		t.Fatalf("expected exactly one exfil_detected payload, got %d", h.blocks)
	}
	if h.scanCalls != 1 {
		t.Fatalf("expected the arguments to be scanned once, got %d scans", h.scanCalls)
	}
}

// The acknowledgment leg is latched per REQUEST: two loop rounds (and an
// MCP tool batch on the same latch) carrying cues record exactly once.
func TestNonMCPToolArgsAcknowledgmentLatchedPerRequest(t *testing.T) {
	gw := &gateway.NenyaGateway{
		Metrics:      infra.NewMetrics(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCPToolIndex: mcp.NewToolRegistry(),
	}
	h := &argsHost{ack: true}
	latch := &sync.Once{}
	in := argsTestInput(gw, pipeline.CanarResult{Token: "armed"}, latch)
	for range 2 {
		if scanNonMCPArgsCanary(h, in, []mcpToolCall{{ID: "c1", Name: "shell", Arguments: map[string]any{"q": "cue"}}}) {
			t.Fatal("log mode must not terminate the round")
		}
	}
	// The same request's MCP batch shares the latch.
	results := ExecuteMCPCallsWithUnavailable(h, MCPExecOptions{
		Ctx:       context.Background(),
		Calls:     []mcpToolCall{{ID: "m1", Name: "unknown-one", Arguments: map[string]any{"q": "cue"}}},
		GW:        gw,
		AgentName: "agent",
		Canary:    pipeline.CanarResult{Token: "armed"},
		ArgsAck:   latch,
	})
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
	var buf bytes.Buffer
	gw.Metrics.WritePrometheus(&buf)
	if got := buf.String(); !strings.Contains(got, `nenya_canary_acknowledgments_total{channel="tool_args"} 1`) {
		t.Fatalf("the acknowledgment must be counted exactly once per request across rounds and sites:\n%s", got)
	}
}

// A disarmed canary must not scan (zero-cost fast path).
func TestNonMCPToolArgsScanDisarmedWhenNoCanary(t *testing.T) {
	gw := &gateway.NenyaGateway{
		Metrics:      infra.NewMetrics(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		MCPToolIndex: mcp.NewToolRegistry(),
	}
	h := &argsHost{tripped: true}
	in := argsTestInput(gw, pipeline.CanarResult{}, nil)
	if scanNonMCPArgsCanary(h, in, []mcpToolCall{{ID: "c1", Name: "shell", Arguments: map[string]any{"q": "x"}}}) {
		t.Fatal("a disarmed canary must never terminate the round")
	}
	if h.scanCalls != 0 {
		t.Fatalf("disarmed canary must not scan, got %d scans", h.scanCalls)
	}
}
