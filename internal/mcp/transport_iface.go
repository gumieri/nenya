package mcp

import (
	"context"

	"github.com/nenya/internal/infra"
)

// Supported values for the MCP server transport selection
// (mcp_servers.<name>.transport).
const (
	// TransportSSE is the legacy HTTP+SSE transport (GET /sse + POST
	// /message). The empty value selects it for backward compatibility.
	TransportSSE = "sse"
	// TransportStreamable is the MCP Streamable HTTP transport (JSON-RPC
	// over POST with an optional Mcp-Session-Id lifecycle).
	TransportStreamable = "streamable"
	// TransportAuto probes Streamable HTTP first and falls back to the
	// legacy SSE transport when the server rejects the POST handshake
	// (404/405 before any session exists).
	TransportAuto = "auto"
)

// Transport carries JSON-RPC messages between the gateway and one MCP
// server. Two implementations exist: HTTPTransport (legacy HTTP+SSE) and
// StreamableTransport (Streamable HTTP). The Client depends on this
// interface, never on either concrete type, so a configured server selects
// its transport without client changes.
//
// Lifecycle: Connect establishes the transport-level session (for SSE the
// live GET stream; for Streamable HTTP the URL validation only — the MCP
// initialize handshake is transport-agnostic), then the Client runs the
// initialize handshake over SendRequest. A SendRequest failure after a
// working session triggers the Client's single-flight Recover, which
// rebuilds the transport (newTransport) and replays the call once.
//
// Implementations must be safe for concurrent use.
type Transport interface {
	// Connect establishes the transport-level session. It must be
	// idempotent-safe: concurrent or repeated calls return an error instead
	// of duplicating state.
	Connect(ctx context.Context) error
	// SendRequest sends one JSON-RPC request and blocks until the matching
	// response arrives, ctx is canceled, or the request timeout elapses.
	SendRequest(ctx context.Context, method string, params any) (*Response, error)
	// SendNotification sends one JSON-RPC notification (no response).
	SendNotification(ctx context.Context, method string, params any) error
	// Close tears the session down (SSE stream close; Streamable HTTP
	// DELETE when a session id was established). It must be safe to call
	// on a never-connected transport.
	Close() error
	// Ready reports whether the transport can carry a request right now.
	Ready() bool
	// SetGatewayMetrics attaches the gateway metrics instance (MCP
	// goroutine tracking). Must be called before Connect; retained so
	// session recovery re-attaches it to the rebuilt transport.
	SetGatewayMetrics(metrics *infra.Metrics)
}

// Compile-time proof that the legacy SSE transport satisfies the interface.
var _ Transport = (*HTTPTransport)(nil)
