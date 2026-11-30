// Package mcp implements a client for the Model Context Protocol (MCP) over
// the two supported transports: legacy HTTP+SSE (GET /sse + POST /message)
// and Streamable HTTP (JSON-RPC over POST with an Mcp-Session-Id lifecycle,
// NENYA-369). The Transport interface lets a configured server pick its
// wire protocol (mcp_servers.<name>.transport) without client changes. The
// package handles JSON-RPC 2.0 message framing, tool discovery, and tool
// invocation; MCP servers provide external tools (e.g. long-term memory
// search, repository documentation) that are injected into upstream AI
// requests.
package mcp
