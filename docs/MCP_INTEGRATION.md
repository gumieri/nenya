# MCP Integration (Model Context Protocol)

Nenya integrates with external MCP (Model Context Protocol) servers to give AI agents access to external tools. When configured, agents can discover, inject, and execute MCP tools through a transparent multi-turn loop — all transparently to the client.

## How It Works

```
Client Request (model: "build")
  │
  ├─ Resolve agent → "build" has MCP servers configured
  ├─ MCP Tool Discovery (at startup)
  │   └─ Connect to MCP servers via HTTP+SSE, list all available tools
  ├─ MCP Tool Injection (per-request)
  │   └─ Transform MCP tools into OpenAI function tools, inject into request
  ├─ MCP Auto-Search (optional, per-request)
  │   └─ Query MCP server for relevant context, inject as system message
  ├─ Content Pipeline (redaction, compaction, etc.)
  ├─ Forward to upstream with MCP tools → buffer SSE response
  ├─ Inspect buffered response:
  │   ├─ No tool_calls → replay to client, done
  │   ├─ Client tool_calls only → replay to client, done
  │   ├─ MCP tool_calls → execute via MCP client, append results, re-send
  │   │   ├─ appended tool results are re-scanned through the deterministic
  │   │   │  security interceptors before each re-dispatch (redact / entropy
  │   │   │  / tier-1 injection — NENYA-136)
  │   │   └─ Loop (up to max_iterations)
  │   └─ Max iterations → replay last response
  ├─ Stream response to client
  └─ MCP Auto-Save (optional, async)
      └─ Store assistant response to MCP server (best-effort)
```

### MCP Tool Discovery (At Startup)

1. Nenya reads `mcp_servers` from config
2. For each server, creates an MCP client and connects via HTTP+SSE
3. Sends `initialize` + `notifications/initialized` handshake
4. Calls `tools/list` to discover all available tools
5. Builds a `ToolRegistry` mapping `server__tool` → MCP tool details
6. If a server is unreachable, its tools are silently omitted (warning logged)

### Tool Injection (Per-Request)

1. Nenya checks if the resolved agent has an `mcp` configuration
2. For each referenced server, transforms MCP tools into OpenAI function tool format
3. Tools are namespaced as `server__tool_name` (e.g., `memory__memory_search`)
4. Tools are appended to the request's existing `tools[]` array
5. A system prompt is injected listing the injected tools with neutral usage wording, composed per server (NENYA-371): an agent-level `agents.<x>.mcp.instructions` replaces the per-server sections and server-provided text (trusted, verbatim; the neutral tool-list base is always kept); otherwise each contributing server contributes a section under the precedence chain `mcp_servers.<name>.instructions` (operator override, verbatim) > the server's own `initialize` instructions (remote-controlled text — enveloped as untrusted content when `governance.spotlight.enabled`, **dropped** when it is off, and verbatim only with `mcp_servers.<name>.trust_instructions: true`) > no section. The default path carries no memory-server wording
6. The `prefix_cache.stable_tools` optimization sorts all tools (including MCP) for deterministic ordering; the prompt itself composes deterministically (config order, no timestamps) so it is byte-stable across requests with unchanged config — except that a reconnecting server may announce new `initialize` instructions, which changes the prompt from that point

### Multi-Turn Tool Execution (Per-Request)

1. The upstream response is buffered completely in memory (not streamed to client)
2. The buffered SSE is parsed for `tool_calls` in the response
3. The assistant message (with `tool_calls` or content) is reconstructed from the buffered stream
4. Tool calls are partitioned into MCP tools vs client tools:
    - **MCP tools**: Executed locally via the MCP client (parallel)
    - **Client tools**: Passed through to the client unmodified
5. The reconstructed assistant message is appended to the messages array
6. MCP tool results are appended as `tool` role messages after the assistant message
7. The request is re-sent to the upstream
8. This loops until: content response, client-only tools, or max iterations reached

### Streaming Argument Accumulation

MCP tool call arguments are streamed incrementally by the upstream LLM. Nenya accumulates argument fragments across SSE chunks using the tool call's `index` field, then parses the complete JSON when building the final tool call.

## Configuration

### Server Configuration

MCP servers are configured at the top level:

```json
{
  "mcp_servers": {
    "memory": {
      "url": "http://localhost:6060",
      "timeout": 30
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `url` | string | (required) | URL of the MCP server endpoint (e.g., `http://host:port`). With the legacy SSE transport the negotiated POST endpoint must stay on the configured origin; with Streamable HTTP every message POSTs to this exact URL. |
| `transport` | string | `"sse"` | MCP wire protocol: `sse` (legacy HTTP+SSE, the default when omitted), `streamable` (MCP Streamable HTTP — what modern remote MCP servers such as Z.AI zread serve: JSON-RPC over POST with an `Mcp-Session-Id` lifecycle; each response may be JSON or SSE-framed), or `auto` (probe Streamable HTTP once and fall back to legacy SSE when the server rejects the POST handshake; the fallback is recorded, so session rebuilds do not re-probe). Both transports share the same security posture: origin-bound redirects, transport security defaults, bounded response reads, and 401/403 → the server is marked unavailable fail-closed. |
| `timeout` | int | `30` | Per-tool-call timeout in seconds |
| `keep_alive_interval` | int | `4` | SSE keepalive ping interval in seconds. Must be shorter than the server's idle timeout. (Legacy SSE transport only.) |
| `headers` | object | (none) | Additional HTTP headers sent to the MCP server (e.g., auth) |

### Agent Configuration

MCP integration is enabled per-agent:

```json
{
  "agents": {
    "build": {
      "strategy": "fallback",
      "mcp": {
        "servers": ["memory"],
        "max_iterations": 10,
        "auto_search": true,
        "auto_save": true
      },
      "models": ["gemini-2.5-flash", "deepseek-reasoner"]
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `servers` | []string | (none) | Names of MCP servers from the top-level `mcp_servers` config |
| `max_iterations` | int | `10` | Maximum MCP tool call rounds per request |
| `stream_through` | bool | `false` | Stream-through tool loop (NENYA-370): upstream frames are forwarded to the client as they arrive instead of being withheld until the loop ends. The first MCP-named tool-call delta stops forwarding (the loop executes and re-dispatches; the client sees the content prefix followed by the next round — the splice is documented, not hidden). Ineligible requests keep the buffered loop: egress-guard- or canary-active agents, Anthropic/Gemini/Responses client formats (their replay is a format conversion), and rounds served by non-OpenAI-format targets. |
| `auto_search` | bool | `false` | Automatically search MCP servers for relevant context before forwarding |
| `auto_save` | bool | `false` | Automatically store assistant responses to MCP server after streaming |
| `search_tool` | string | (auto) | MCP tool name for auto-search. Auto-discovers a tool prefixed with `search` if not set. |
| `save_tool` | string | (auto) | MCP tool name for auto-save. Auto-discovers a tool prefixed with `add` or `save` if not set. |

## Running an MCP Server

MCP servers run behind an HTTP+SSE proxy. Nenya connects to the proxy via:
- `GET /sse` — SSE connection for receiving the session endpoint
- `POST /message` — JSON-RPC 2.0 endpoint for tool calls

See [MCP Server Examples](#mcp-server-examples) below for specific setup instructions.

## Tool Name Namespacing

MCP tools are injected with the pattern `server__tool_name` to avoid collisions across servers:

| MCP Server | MCP Tool | Injected Name |
|-------------|----------|--------------|
| `memory` | `memory_search` | `memory__memory_search` |
| `memory` | `add_entry` | `memory__add_entry` |
| `files` | `read_file` | `files__read_file` |

Non-MCP tool calls (from the client like `file_edit`, `bash`) pass through unmodified.

## Graceful Degradation

MCP integration follows the same best-effort philosophy as the rest of Nenya:

- **Server unreachable at startup**: Tools from that server are silently omitted. A warning is logged. The request proceeds normally without those tools.
- **Server goes down mid-session**: The keepalive ping detects the dead connection and marks the transport as not-ready. Tool calls fail with error results that are returned to the LLM as tool result messages. The LLM can inform the user or try a different approach.
- **Timeout**: Each MCP tool call has a configurable timeout (default 30s per-server). Timeouts return error results.
- **Max iterations**: The multi-turn loop has a configurable max iteration count (default 10). When exhausted, the last buffered response is replayed to the client.
- **Argument policy rejection**: A call whose arguments fail the guard (schema, size cap, URL policy) is returned to the model as an error tool result — the multi-turn loop can correct itself and the client response is unaffected. Auto-search rejections surface as a failed search; auto-save rejections fall back to the next server.
- **No MCP configured**: Zero overhead — no allocation, no goroutine, no tool injection.

## Security Considerations

The full anti-poisoning stack (input interceptors, argument guard, output
egress controls, canary tripwires) is documented in
[INJECTION_DEFENSE.md](INJECTION_DEFENSE.md).

- MCP servers run on the local network. Ensure they are trusted before connecting.
- The `headers` field allows passing authentication to MCP proxies that require it.
- Tool schemas are sanitized for cross-provider transport (NENYA-172): a
  discovered tool's `inputSchema` is decoded without loss (composition keywords,
  `items`, `patternProperties`, an object-valued `additionalProperties`, and
  every constraint survive) and normalized before it is injected — dialect/meta
  keywords (`$schema`, `$id`, `$anchor`, `$comment`, ...) and the `$defs`/
  `definitions` table are dropped, local `$ref` pointers are inlined (with a
  cycle cap; an unresolvable pointer becomes the empty schema), bare boolean
  subschemas are widened to `{}` (a boolean `additionalProperties` is preserved,
  since `false` is a real constraint), the declared `type` is lowercased and
  inferred from `properties`/`items` when absent, regexes in `pattern`/
  `patternProperties` that do not compile or that use a Unicode property escape
  are dropped, and NUL/C0 control characters are stripped from every string. A
  parameterless tool gets the minimal `{"type":"object","properties":{}}` schema
  instead of `{"type":""}`. The walker visits every subschema position it knows
  (there is no fast path) — properties, patternProperties, additionalProperties,
  items/prefixItems/additionalItems, contains, propertyNames, not/if/then/else,
  allOf/anyOf/oneOf, dependentSchemas, unevaluated*, contentSchema — with depth,
  node, and property caps, so a hostile schema cannot turn into a sanitizer-caused
  400, an unbounded request body, or a CPU blowup (`$ref` expansion is memoized
  with a hop cap and a total-node budget). The sanitizer is total (a nil, boolean,
  non-object, or string-encoded schema becomes the minimal object schema) and its
  root is always `{"type":"object", ...}`: tool arguments are a JSON object, and
  providers require `input_schema.type == "object"`. A declared type outside the
  JSON Schema set (an unknown, empty, whitespace-only, or control-only name) is
  dropped rather than forwarded as `"type": ""`/`"foo"`, and a `required` name
  with no matching declared property is pruned (except when the `properties`
  table is absent or empty — a required list is legal on its own, and pruning it
  there would make the sanitizer non-idempotent). Out of scope: a regex that RE2
  accepts but a provider's flavor rejects (forwarded, so the provider answers with
  its own 400), a nested `$ref` pointing into a definition table that is not in
  scope (resolved against the nearest enclosing table; otherwise the node becomes
  `{}`), and the draft-07 tuple form of `items` (kept as an array).
- The argument guard still enforces only its documented subset
  (type/enum/required/properties/items) and fails closed when a declaration nests
  deeper than its own cap (16): a schema that cannot be validated in full is
  rejected rather than partially checked.
- MCP tool names are hygienic (NENYA-172): the `server__tool` namespacing is
  charset-sanitized to the provider function-name set, capped at the strictest
  provider limit (64 characters) with a deterministic digest suffix so two long
  names cannot collide after truncation, and a name already claimed by a
  different server/tool pair gets a deterministic disambiguating suffix. A reload
  of the same server keeps its names, so the request prefix does not churn.
- Tool call arguments are guarded before dispatch (`governance.mcp_guard`, default enabled): arguments are validated against the tool's declared `inputSchema` (minimal validator: `type`, `enum`, `required`, `properties`, `items`; unknown keywords ignored per JSON Schema spec), size-capped (`max_arg_bytes`, default 1 MiB), and string arguments are checked against the destination policy (NENYA-147: every whitespace-separated token is a candidate, not just the first, so a URL embedded in a command line or a flag assignment is seen; any `scheme://` and the scheme-relative `//host` form are accepted, and a URL embedded in a larger token — a markdown link, a quoted string — is extracted and judged; a token that *starts* with a scheme but has no parseable host is rejected as malformed, fail-closed, while an unparseable *embedded* URL falls back to the scheme-less judgement so templates and format strings are not rejected) (`url_policy`: `deny_private` rejects private/loopback/link-local/CGNAT/NAT64 hosts in every spelling — including the legacy integer IPv4 forms and IPv6 zone identifiers — plus localhost variants and `.internal`/`.local` suffixes; a scheme-less token is judged when it is the whole value or destination-shaped (an IP literal anywhere, or a special-use name with an explicit port or path), so prose that merely mentions `printer.local` or a public host is not rejected; `log` records only; `off` disables). Per-server `allowed_hosts` entries (exact hostname or `"*.suffix"`) grant exceptions for trusted internal tools. Rejected calls return a structured error result to the model (the loop can correct and retry) — the client response is unaffected. Limitations: the check is string-only — DNS names that resolve to private addresses, and DNS rebinding between the guard check and the MCP server's own fetch, are not detected; the guard applies to Nenya-managed tool dispatches including the auto-search and auto-save paths.
- This guard applies to Nenya-managed MCP servers only. Client-side MCP setups (opencode/crush) talk to their servers directly; their tool results transit the gateway as message history and are covered by spotlighting/injection detection (Phases 020/030).
- MCP server responses (tool results) are injected into the LLM conversation as tool messages. When `governance.spotlight.enabled` is set, results are enveloped in `<untrusted-content>` provenance tags and size-capped (`max_tool_result_bytes`, default 512KiB), and tool descriptions are marked untrusted — see [CONFIGURATION.md](CONFIGURATION.md#governance). Without spotlighting, results are injected unmodified.
- Timeout values prevent hanging connections to slow MCP servers.

## MCP Server Examples

### Memory Server (example)

Any MCP server exposing a search/save tool pair works. Example with a generic memory server proxied over HTTP:

```bash
mcp-proxy --port 6060 -- memory-server
```

```json
{
  "mcp_servers": {
    "memory": {
      "url": "http://localhost:6060"
    }
  },
  "agents": {
    "build": {
      "mcp": {
        "servers": ["memory"],
        "auto_search": true,
        "auto_save": true
      }
    }
  }
}
```

The example server exposes tools like `memory_search` and `add_entry`. Nenya auto-discovers them by scanning tool names for `search` and `add`/`save` substrings.

### mem0

[mem0](https://github.com/mem0ai/mem0) provides long-term AI memory. Expose it as an MCP server:

```bash
pip install mem0ai mcp-proxy
mcp-proxy --port 8081 -- mem0-mcp-server
```

```json
{
  "mcp_servers": {
    "mem0": {
      "url": "http://localhost:8081",
      "headers": {
        "Authorization": "Bearer your-mem0-api-key"
      }
    }
  }
}
```

Set `search_tool` and `save_tool` explicitly when your server's tool names do not match the auto-discovery substrings:

```json
{
  "agents": {
    "build": {
      "mcp": {
        "servers": ["mem0"],
        "auto_search": true,
        "auto_save": true,
        "search_tool": "mem0_search",
        "save_tool": "mem0_add"
      }
    }
  }
}
```

### GitHub MCP Server

The official [GitHub MCP Server](https://github.com/github/github-mcp-server) provides GitHub API access (issues, PRs, repos, etc.):

```bash
npx -y @modelcontextprotocol/server-github
```

```json
{
  "mcp_servers": {
    "github": {
      "url": "http://localhost:3001",
      "headers": {
        "Authorization": "Bearer ghp_..."
      }
    }
  },
  "agents": {
    "build": {
      "mcp": {
        "servers": ["github"],
        "max_iterations": 5
      }
    }
  }
}
```

GitHub MCP tools (e.g., `create_issue`, `search_repositories`) are injected as `github__create_issue`, `github__search_repositories`. No auto-search/auto-save — these are explicit LLM-initiated tool calls.

### Combining Multiple Servers

Agents can reference multiple MCP servers. Tools from all servers are injected simultaneously:

```json
{
  "mcp_servers": {
    "memory": { "url": "http://localhost:6060" },
    "github": { "url": "http://localhost:3001", "headers": { "Authorization": "Bearer ghp_..." } }
  },
  "agents": {
    "build": {
      "mcp": {
        "servers": ["memory", "github"],
        "auto_search": true,
        "auto_save": true
      }
    }
  }
}
```

## Auto-Search and Auto-Save Conventions

The `auto_search` and `auto_save` features use configurable tool names with automatic discovery:

| Feature | Config Field | Auto-Discovery | Arguments |
|---------|-------------|----------------|-----------|
| `auto_search` | `search_tool` | Any tool name containing `search` | `{"query": <string>, "limit": 5}` |
| `auto_save` | `save_tool` | Any tool name containing `add`, then `save` | `{"wing": <agent>, "room": "conversation", "content": <string>, "added_by": "nenya"}` |

- If not set, Nenya scans the server's tool list for names containing the prefix substring.
- For **multi-server agents**, `auto_search` uses the first server that returns a non-empty result. `auto_save` uses the first server with a matching tool.
- The default `save_tool` payload uses a drawer-style schema (`wing`/`room`/`content`/`added_by` keys). Servers with different schemas should accept these keys or expose a tool that maps them.

## Transport Details

Nenya connects to MCP servers via HTTP+SSE (Server-Sent Events). Two transport modes are supported:

### Direct Mode (HTTP 200)

The MCP server returns JSON-RPC responses directly in the POST response body with `HTTP 200`. This is the simpler mode used by some MCP implementations.

### Proxy Mode (HTTP 202 + SSE)

The `mcp-proxy` (from `@modelcontextprotocol/sdk`) uses a different pattern:

1. `GET /sse` — Opens a long-lived SSE connection. Returns an `endpoint` event with the session URL (e.g., `/messages?sessionId=UUID`).
2. `POST /messages?sessionId=...` — Returns `HTTP 202 Accepted` with body `Accepted`. The actual JSON-RPC response arrives via the SSE stream as an `event: message`.
3. The SSE connection must remain open for the session to stay alive. Closing the SSE connection destroys the session.

Nenya handles both modes transparently in the transport layer. If the POST returns 202, it waits for the response on the SSE event dispatch channel. If the POST returns 200, it parses the body directly.
