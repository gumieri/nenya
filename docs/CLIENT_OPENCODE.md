# OpenCode Compatibility

## Overview

Nenya works as a transparent OpenAI-compatible proxy for OpenCode. Point OpenCode's local endpoint at Nenya to get secret redaction, multi-provider routing, and fallback chains.

## Setup

### 1. Configure OpenCode

Set the local endpoint environment variable:

```bash
export LOCAL_ENDPOINT=http://localhost:8080/v1
export OPENAI_API_KEY=your-nenya-client-token
```

Or in your OpenCode config:

```json
{
  "provider": "openai",
  "model": "gpt-4o",
  "base_url": "http://localhost:8080/v1"
}
```

### 2. Nenya Config

```json
{
  "providers": {
    "openai": {
      "url": "https://api.openai.com/v1/chat/completions",
      "auth_style": "bearer"
    },
    "deepseek": {
      "url": "https://api.deepseek.com/v1/chat/completions",
      "auth_style": "bearer"
    },
    "ollama": {
      "url": "http://localhost:11434/v1/chat/completions",
      "auth_style": "none"
    }
  },
  "agents": {
    "coder": {
      "models": [
        { "provider": "openai", "model": "gpt-4o" },
        { "provider": "deepseek", "model": "deepseek-coder" },
        { "provider": "ollama", "model": "qwen2.5-coder:7b" }
      ],
      "max_retries": 2,
      "cooldown_seconds": 60
    }
  }
}
```
```

Use `coder` as the model name in OpenCode to get automatic fallback across providers.

### 3. Verify

```bash
curl -s http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer your-client-token" \
  -H "Content-Type: application/json" \
  -d '{"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],"stream":true}'
```

## Supported Endpoints

| Endpoint | Status | Notes |
|----------|--------|-------|
| `POST /v1/chat/completions` | Full support | Content pipeline, streaming, tool calls |
| `GET /v1/models` | Supported | OpenCode doesn't call this (hardcoded models), but available |
| `POST /v1/responses` | Passthrough | Available if needed |
| `POST /v1/embeddings` | Passthrough | Available if needed |
| `POST /v1/systemone` | Supported | TypeSafe Jev decision models via an MCP tool such as `@jkudish/jev-mcp` in compatible mode — see [SYSTEM_ONE.md](SYSTEM_ONE.md) |

> **Decision-model judgments in a coding agent.** Jev is not a chat model, so it
> is not selectable as an OpenCode model. Reach it as an MCP judgment tool
> (`jev_gate`, `jev_verify`, `jev_screen`, …) pointed at Nenya's
> `/v1/systemone`; the Nenya client token stays in the tool environment and the
> provider key never leaves the gateway.

## Client Detection

OpenCode uses the official OpenAI Go SDK which sets its own `User-Agent`. In Copilot mode, OpenCode sends identifying headers:

| Header | Value |
|--------|-------|
| `User-Agent` | `OpenCode/1.0` (Copilot mode) or OpenAI SDK UA (standard mode) |
| `Editor-Version` | `OpenCode/1.0` (Copilot mode) |
| `Editor-Plugin-Version` | `OpenCode/1.0` (Copilot mode) |

Nenya detects OpenCode via any of these headers containing "opencode". When detected, IDE-aware pipeline behavior activates automatically.

**Note**: When OpenCode uses the standard OpenAI SDK (non-Copilot mode), the `User-Agent` is set by the SDK and does not contain "opencode". In this case, Nenya treats it as a standard client with full pipeline processing. To force IDE detection, set `Editor-Version: OpenCode/1.0` in your provider config or middleware.

## Session Headers (namespaced + legacy set)

OpenCode Zen/Go requires a stable per-conversation session ID on chat requests for routing and prompt caching ([OpenCode Go docs](https://opencode.ai/docs/go/#where-can-i-use-it)). Without it, Zen/Go backends reject the request with a `MissingSessionID` error.

Nenya treats the whole session-header set as ONE logical identity (NENYA-143). Namespaced headers (OpenCode v1.18.34+, PR #52370) take precedence over the legacy names, and the identity is emitted on every current name so provider-side affinity cannot see two identities for one conversation:

| Header | Role | Precedence |
|--------|------|------------|
| `x-opencode-session-id` | Namespaced session identity | 1 (wins) |
| `x-opencode-session` | Provider-scoped canonical identity (OpenCode sends it on the Zen/Go branch) | 2 |
| `X-Session-Id` | Identity name used on the non-Zen branch | 3 |
| `X-Session-Affinity` | Identity name used on the non-Zen branch | 4 |
| `x-opencode-parent-session-id` | Namespaced parent conversation (sub-agent sessions) | relationship, never synthesized |
| `X-Parent-Session-Id` | Legacy parent conversation | relationship, never synthesized |

A given client sends one branch, not all six. Note that `X-Session-Id` and `X-Session-Affinity` are generic names: a client (or intercepting middleware) that sets them for an unrelated purpose will have that value treated as the conversation identity — a per-request value there defeats provider-side affinity for that client. The opencode-specific names are the safe ones.

Nenya guarantees the identity on every chat dispatch (both `/v1/chat/completions` and `/v1/messages`) when a session key is derivable:

| Scenario | Behavior |
|----------|----------|
| Client sends any usable identity header | The chosen value (first usable in precedence order — namespaced wins) is mirrored onto both `x-opencode-session` and `x-opencode-session-id` and forwarded, together with the affinity spellings (`x-session-id`, `x-session-affinity`, `x-grok-conv-id` — the latter two clamped to 64 chars) so every provider family sees one identity. An unusable higher-precedence value falls through to a usable lower-precedence one rather than discarding the client's real id |
| Client omits all of them (or sends an unusable value) | Nenya synthesizes `nenya-<hash16>` on both names, derived from the authenticated API key + agent (or model) name + system prompt + first user message (the same identity as [sticky routing](ROUTING.md#agent-routing-strategies); two keys derive different ids for the same conversation) |
| Client sends a usable parent header | Adopted onto `x-opencode-parent-session-id` and forwarded (a legacy-only parent still reaches upstream) |
| Client sends an unusable parent header | Dropped (never synthesized — the parent states a client-side relationship) |

**Affinity lowering (Gateway Hardening II).** Since the affinity wave, dispatches carry the identity under every provider family's spelling so server-side cache affinity engages on each: `x-session-id` (generic alias), `x-session-affinity` (Vercel AI Gateway / Fireworks), and `x-grok-conv-id` (xAI), all holding the same one identity. The affinity spellings clamp to the documented 64-char upstream bound (deterministic truncation — per-provider affinity stays stable across turns); the OpenCode canonical pair forwards verbatim. Providers that read none of these simply ignore the extra headers.

The synthesized value is stable across the turns of a conversation, distinct between conversations, and distinct per API key, preserving provider-side prefix-cache affinity for session-unaware clients. Requests without a derivable key (no message text) are dispatched with the client header only when it is a valid header value; an unusable value is dropped rather than failing mid-dispatch.

Scope: client-supplied values are forwarded on all upstream dispatch paths (chat, embeddings, responses, passthrough), where unusable values are dropped before the allowlist copies them; synthesis runs on the two chat routes only, since only they carry a conversation.

## Pipeline Behavior

When OpenCode is detected as an IDE client:

| Stage | Behavior |
|-------|----------|
| **Secret redaction** | Regex redaction skips code inside markdown fences. Prose outside code blocks is still redacted. |
| **Text compaction** | **Skipped**. Preserves whitespace and line-number references in code payloads. |
| **Truncation** | Code-boundary aware — cuts at blank-line boundaries. When `tfidf_query_source` is set, uses TF-IDF relevance scoring instead. |
| **Engine summarization** | Uses code-preserving prompt — only redacts secrets in prose, never restructures code. |
| **Tool calls** | `tool_calls`, `tool_call_id`, `function_call` pass through unmodified. |
| **Injection & exfiltration defense** | Applies to all clients: detection, spotlighting, output ExfilGuard, and canary tripwires. See [INJECTION_DEFENSE.md](INJECTION_DEFENSE.md), including the client-composition section on what OpenCode's own MCP path does and does not cover. |

## Tool Use

OpenCode sends tools in standard OpenAI format. Multi-turn tool conversations work through Nenya:

```json
{
  "tools": [{ "type": "function", "function": { "name": "bash", "parameters": { ... } } }],
  "messages": [
    { "role": "user", "content": "list files" },
    { "role": "assistant", "tool_calls": [{ "id": "call_1", "type": "function", "function": { "name": "bash", "arguments": "{\"cmd\":\"ls\"}" } }] },
    { "role": "tool", "tool_call_id": "call_1", "content": "file1.go\nfile2.go" },
    { "role": "assistant", "content": "Here are your files..." }
  ]
}
```

## Content Arrays

OpenCode sends user messages as content arrays (not plain strings):

```json
{
  "content": [{ "type": "text", "text": "explain this code" }]
}
```

This is compatible with Nenya's content array handling. For providers without content array support, text is extracted and flattened.

## Reasoning Models

OpenCode sends `reasoning_effort` and `max_completion_tokens` for models with `CanReason: true` (o1, o3, DeepSeek v4). These pass through Nenya untouched:

```json
{
  "model": "o3-mini",
  "reasoning_effort": "medium",
  "max_completion_tokens": 16384,
  "messages": [...]
}
```

## Stream Options

OpenCode requests `stream_options: { include_usage: true }` to get token usage in the final SSE chunk. This is stripped by the adapter for providers that don't support it (e.g., OpenAI, Groq, Nvidia) and preserved for providers that do (e.g., DeepSeek, OpenRouter).

## Agent Fallback Example

Define a resilient agent that tries multiple providers:

```json
{
  "agents": {
    "smart-coder": {
      "models": [
        { "provider": "openai", "model": "gpt-4o", "max_context": 128000 },
        { "provider": "deepseek", "model": "deepseek-coder", "max_context": 64000 },
        { "provider": "ollama", "model": "qwen2.5-coder:7b", "max_context": 32000 }
      ],
      "max_retries": 2,
      "cooldown_seconds": 120,
      "strategy": "round-robin"
    }
  }
}
```

Use `"model": "smart-coder"` in OpenCode. If OpenAI rate-limits (429), Nenya automatically falls back to DeepSeek, then to local Ollama. Circuit breakers prevent hammering a tripped provider.

For multi-turn coding sessions where provider-side prefix caching matters (fewer `cache_creation` tokens, lower per-turn latency), set `"strategy": "sticky"`. Sessions are pinned to one provider/model and stay there for the lifetime of the conversation (`sticky_session_ttl_seconds`, default 1h). New conversations still spread across providers. See [Agent Routing Strategies](ROUTING.md#agent-routing-strategies).
