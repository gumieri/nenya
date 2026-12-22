package mcpproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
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
	Host       // nil-embedded: only ScanToolArgsCanary is reached
	tripped    bool
	ack        bool
	markerEcho bool
}

func (h ackHost) ScanToolArgsCanary(canary pipeline.CanarResult, args map[string]any, metrics *infra.Metrics, logger *slog.Logger, tool string) (tripped, ack, refuse, markerEcho bool) {
	return h.tripped, h.ack, false, h.markerEcho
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

// TestScanToolArgsCanaryMarkerEcho pins the NENYA-460 tool-args echo
// latching: a request whose batches ALL carry the sanitize placeholder
// records nenya_injection_marker_echo_total{channel="tool_args"}
// exactly once via the request-scoped ArgsEcho latch (mirroring
// ArgsAck), and the two noise latches are INDEPENDENT — a batch
// carrying both the cue and the placeholder counts both families.
// refuse stays false (never an action).
func TestScanToolArgsCanaryMarkerEcho(t *testing.T) {
	placeholder := "[NENYA: INJECTION NEUTRALIZED]"

	t.Run("latched once per request across batches", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Metrics:      infra.NewMetrics(),
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			MCPToolIndex: mcp.NewToolRegistry(),
		}
		var argsAck, argsEcho sync.Once
		opts := mcpExecOptions{
			Ctx:       context.Background(),
			GW:        gw,
			AgentName: "agent",
			Canary:    pipeline.CanarResult{Token: "armed"},
			ArgsAck:   &argsAck,
			ArgsEcho:  &argsEcho,
		}
		for _, batch := range [][]mcpToolCall{
			{{ID: "c1", Name: "unknown-one", Arguments: map[string]any{"q": placeholder + " one"}}},
			{{ID: "c2", Name: "unknown-two", Arguments: map[string]any{"q": placeholder + " two"}}},
		} {
			opts.Calls = batch
			results := ExecuteMCPCallsWithUnavailable(ackHost{markerEcho: true}, opts)
			for _, r := range results {
				// Unknown-tool results are IsError by design; the pin
				// asserts the EGRESS refusal never appears (the canary
				// is fake-armed with refuse=false here).
				if r != nil && strings.Contains(fmt.Sprint(r.Content), "blocked by egress policy") {
					t.Fatalf("log-mode echo must not refuse the call: %v", r.Content)
				}
			}
		}
		var buf bytes.Buffer
		gw.Metrics.WritePrometheus(&buf)
		if !strings.Contains(buf.String(), `nenya_injection_marker_echo_total{channel="tool_args"} 1`) {
			t.Fatalf("the echo must latch once per request across batches:\n%s", buf.String())
		}
	})

	t.Run("echo and ack latches are independent", func(t *testing.T) {
		gw := &gateway.NenyaGateway{
			Metrics:      infra.NewMetrics(),
			Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
			MCPToolIndex: mcp.NewToolRegistry(),
		}
		var argsAck, argsEcho sync.Once
		results := ExecuteMCPCallsWithUnavailable(ackHost{ack: true, markerEcho: true}, mcpExecOptions{
			Ctx:       context.Background(),
			Calls:     []mcpToolCall{{ID: "c1", Name: "unknown-one", Arguments: map[string]any{"q": "canary " + placeholder}}},
			GW:        gw,
			AgentName: "agent",
			Canary:    pipeline.CanarResult{Token: "armed"},
			ArgsAck:   &argsAck,
			ArgsEcho:  &argsEcho,
		})
		if len(results) != 1 {
			t.Fatalf("results = %d, want 1", len(results))
		}
		var buf bytes.Buffer
		gw.Metrics.WritePrometheus(&buf)
		out := buf.String()
		if !strings.Contains(out, `nenya_canary_acknowledgments_total{channel="tool_args"} 1`) ||
			!strings.Contains(out, `nenya_injection_marker_echo_total{channel="tool_args"} 1`) {
			t.Fatalf("both noise families must count independently:\n%s", out)
		}
	})
}
