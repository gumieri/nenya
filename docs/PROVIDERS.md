# Provider Reference

Nenya works with any provider that implements the OpenAI Chat Completions API endpoint (`POST /v1/chat/completions`). For the providers listed below, we ship built-in adapters that handle wire format differences, authentication, and error classification.

## Compatibility Tiers

### Tier 1: Full Adapter
Providers with custom wire formats requiring request/response transformation:
- **Anthropic** - Bidirectional OpenAI↔Anthropic format conversion
- **Gemini** - Thought signature preservation, orphaned tool_call cleanup, model aliasing
- **z.ai** - Orphaned tool message removal, user message merging
- **z.ai Coding Plan** - Same ZAIAdapter, coding-specific endpoint
- **Ollama** - Local-first, optional auth, conservative error classification

### Tier 2: Adapter with Tweaks
OpenAI-compatible with specific adjustments for auth, headers, or capabilities:
- **OpenRouter** - Adds `HTTP-Referer` and `X-Title` headers
- **Azure OpenAI** - Uses `api-key` header instead of `Authorization: Bearer`
- **Perplexity** - Does not support function calling (`tool_choice` stripped)
- **Cohere** - Content arrays flattened to strings
- **DeepInfra** - Standard capabilities

### Tier 3: Drop-in OpenAI-Compatible
Zero-config integration for providers using the standard OpenAI wire format:
- **DeepSeek**, **Mistral**, **xAI**, **Groq**, **Together**, **SambaNova**, **Cerebras**, **NVIDIA**, **GitHub**, **Qwen**, **MiniMax**, **Moonshot**, **OpenCode Zen**

## Per-Model Wire Format (`format` attribute)

Nenya supports the `format` attribute on model entries, enabling per-model wire format routing independent of the provider. This is useful for multi-format gateways like OpenCode Zen that serve models from different API families through a single provider endpoint.

| Format | Description | Request Body | Response SSE |
|--------|-------------|--------------|--------------|
| `"openai"` (default) | OpenAI Chat Completions + standard SSE | Passthrough | Passthrough |
| `"anthropic"` | Anthropic Messages API | OpenAI → Anthropic conversion | Anthropic → OpenAI conversion |
| `"gemini"` | Gemini API | URL routing only* | See note* |

> *Gemini format conversion is handled by the existing Gemini provider adapter (`bearer+x-goog` auth style). Setting `format: "gemini"` on a model only affects URL routing (selects the Gemini endpoint from `FormatURLs["gemini"]`). Request body sanitization and SSE response transformation are performed by the Gemini provider's own `ProviderSpec` hooks, not by the format pipeline.

When a model has `format: "anthropic"`:
1. **URL routing**: The request is sent to the provider's `FormatURLs["anthropic"]` endpoint (e.g., `/v1/messages`)
2. **Body conversion**: The OpenAI-format request is automatically converted to Anthropic Messages API format
3. **Response transformation**: Anthropic SSE events (`content_block_delta`, `message_delta`) are converted to OpenAI SSE format

This enables providers like OpenCode Zen to serve Claude models (format: `"anthropic"`) and OpenAI-compatible models (format: `"openai"`) through a single provider entry with zero user configuration.

Providers can declare multiple format endpoints via `FormatURLs` in their registry entry:
```json
{
  "providers": {
    "zen": {
      "url": "https://opencode.ai/zen/v1/chat/completions",
      "format_urls": {
        "anthropic": "https://opencode.ai/zen/v1/messages"
      }
    }
  }
}
```

## Provider Reference Table

| Provider | Auth Style | Stream Options | Auto Tool Choice | Content Arrays | Tool Calls | Reasoning | Vision |
|----------|------------|----------------|------------------|----------------|------------|-----------|--------|
| **Anthropic** | `anthropic` | ❌ | ✅ | ❌ | ✅ | ✅ | ✅ |
| **Gemini** | `bearer+x-goog` | ❌ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **z.ai** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **z.ai Coding Plan** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Ollama** | `none` | ❌ | ✅ | ❌ | ✅ | ✅ | ❌ |
| **OpenRouter** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Azure OpenAI** | `api-key` | ❌ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Perplexity** | `bearer` | ❌ | ❌ | ✅ | ❌ | ❌ | ✅ |
| **Cohere** | `bearer` | ❌ | ✅ | ✅ | ✅ | ❌ | ✅ |
| **DeepInfra** | `bearer` | ❌ | ✅ | ✅ | ✅ | ❌ | ✅ |
| **DeepSeek** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| **Mistral** | `bearer` | ❌ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **xAI** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Groq** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Together** | `bearer` | ❌ | ✅ | ✅ | ❌ | ✅ | ✅ |
| **SambaNova** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Cerebras** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| **NVIDIA** | `bearer` | ❌ | ❌ | ✅ | ✅ | ❌ | ✅ |
| **GitHub** | `bearer` | ❌ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **Qwen** | `bearer` | ✅ | ❌ | ✅ | ✅ | ✅ | ❌ |
| **MiniMax** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ❌ |
| **Moonshot** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **OpenAI** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |
| **OpenCode Zen** | `bearer` | ✅ | ✅ | ✅ | ✅ | ✅ | ✅ |

> ✅ = Supported | ❌ = Not Supported

## Special Behaviors

### DeepSeek v4 (`deepseek-flash`, `deepseek-v4-pro`)

**Model IDs.** `deepseek-flash` is the canonical API ID for DeepSeek-V4.1-Flash (released 2026-09-10); prefer it in new configs. For compatibility DeepSeek still resolves the legacy `deepseek-v4-flash` and `deepseek-v4.1-flash` IDs (both registered with the same rate card) as V4.1-Flash, and `deepseek-v4-flash-vision-exp` is retired upstream and not registered. `deepseek-chat` and `deepseek-reasoner` are DeepSeek's generic API aliases — not Nenya aliases of `deepseek-flash`. Neither is in the static registry, so reference them with the object form (`{"provider": "deepseek", "model": "deepseek-reasoner"}`) rather than the string shorthand, which requires a static-registry entry. `deepseek-v4-pro` remains a valid ID.

**V4-Pro serving (since 2026-09-14).** DeepSeek serves every `deepseek-v4-pro` request with V4.1-Flash at Flash rates until V4.1-Pro launches, so the `deepseek-v4-pro` rate card overstates current spend. See [COST_MODEL.md](COST_MODEL.md).

DeepSeek v4 models support a **thinking mode** controlled by the `thinking` parameter and return structured `reasoning_content` in assistant messages.

- **`deepseek-v4-pro`**: Thinking mode is **on by default**.
- **`deepseek-flash`**: Thinking mode is **on by default**. To disable, send `thinking: {"type": "disabled"}`.
- **Reasoning effort**: `reasoning_effort: "high"` (default) or `"max"`. For complex agent requests (Claude Code, OpenCode), DeepSeek auto-escalates to `max`.
- **Multi-turn**: `reasoning_content` from assistant messages is passed back verbatim. When tool calls were performed, this field is **mandatory** — the API returns 400 if missing. The gateway preserves it for reasoning providers and strips it for others.
- **Ignored params**: In thinking mode, `temperature`, `top_p`, `presence_penalty`, `frequency_penalty` are silently ignored. The gateway strips these for DeepSeek when thinking is enabled.
- **Prefix caching**: DeepSeek uses automatic disk-based KV caching with exact prefix matching; cache-hit input bills far below the miss rate (Flash: $0.003 vs $0.15 per 1M input ≈ 1/50). The gateway marks DeepSeek as a cache-rich provider for the per-agent [`cache_aware`](CONFIGURATION.md#agents) policy, and `prefix_cache` pins system messages first and sorts tools deterministically. Prefer `cache_aware: auto` and `sticky_provider: lenient` for DeepSeek agents; see the [context-management decision guide](CONFIGURATION.md#context-management-decision-guide).
- **Limits**: 1M context, 384K max output.

### Anthropic
- **Request**: Converts OpenAI format to Anthropic native format
  - Messages: `system` → `user`/`assistant` pair, `tool` → `user` with `tool_result` content block
  - Consecutive OpenAI tool messages are coalesced into a single Anthropic user message with multiple `tool_result` content blocks
  - Each `tool_call_id` is validated against `tool_use` IDs in the preceding assistant message; orphaned tool results are dropped with a warning
  - Assistant messages with `tool_calls` are converted to `tool_use` content blocks inside the content array (required by Anthropic API — the `tool_calls` field is rejected)
  - Empty content falls back to minimal text block to satisfy API requirements
  - Tools: OpenAI `function` tools → Anthropic tool format (with `input_schema`)
  - `tool_choice`: `"auto"` → `{"type":"auto"}`, `"required"` → `{"type":"required"}`, named tool → `{"type":"tool","name":"..."}`
  - Parameters mapped: `max_tokens`, `temperature`, `top_p`, `stop` → `stop_sequences`, `user` → `metadata.user_id`
- **Response**: Converts Anthropic format back to OpenAI:
  - Content blocks: `text` → `delta.content`, `tool_use` → `delta.tool_calls`
  - `stop_reason`: `end_turn` → `stop`, `tool_use` → `tool_calls`, `max_tokens` → `length`
  - Usage: `input_tokens`/`output_tokens` → OpenAI usage format
- **Auth**: `x-api-key` header + `anthropic-version: 2023-06-01`
- **Error**: 529 treated as rate-limited (Anthropic overloaded)
- **Tool ID Matching**: Uses positional ID matching to ensure `tool_use.id` from Anthropic responses matches correctly when clients modify `tool_call_id` format
- **Whitespace Handling**: Whitespace-only content blocks are trimmed to prevent empty text blocks (rejected by Anthropic API)

### Gemini
- **Request**: 
  - Model name aliasing (e.g., `gemini-flash` → `gemini-2.5-flash`)
  - Orphaned tool_call cleanup (strips tool_calls missing `extra_content`/`thought_signature` plus their paired tool messages)
  - Thought signature cache injection
- **Response**: 
  - Injects missing `index` field on `tool_calls[]`
  - Caches `extra_content` for multi-turn
- **Auth**: `bearer+x-goog` (both `Authorization: Bearer <key>` and `x-goog-api-key: <key>`)
- **Error**: Gemini-specific retryable patterns (`resource_exhausted`, `quota exceeded`, `the response was blocked`, `content has no parts`)

### z.ai (Zhipu)

z.ai has two provider variants:

| Variant | Provider Name | Endpoint URL |
|---------|---------------|--------------|
| **Standard** | `zai` | `https://api.z.ai/api/paas/v4/chat/completions` |
| **Coding Plan** | `zai-coding-plan` | `https://api.z.ai/api/coding/paas/v4/chat/completions` |

Both variants share the same `ZAIAdapter` at runtime, providing identical request sanitization and error classification. They differ only in endpoint URL (the coding plan variant uses a subscription-specific path).

**Shared properties:**
- The validation endpoint (`/v1/models`) is shared: both resolve to `https://api.z.ai/v1/models`.
- Spec-level sanitization comes from the `ProviderSpec.SanitizeRequest` hook (`zaiSanitize`, defined in `internal/providers/zai.go`): thinking injection, temperature defaults, message cleanup (orphaned tool removal, merging, bridge insertion). `ZAIAdapter.MutateRequest` additionally re-applies the message cleanup at the adapter level (a no-op when messages are already normalized), so it runs regardless of the spec hook.

**Request sanitization (both variants):**
  - Orphaned tool message removal
  - Consecutive user message merging
  - User bridge insertion between consecutive assistant messages
  - System bridge prepending
  - Thinking mode auto-activation for reasoning-capable models (e.g., GLM-5)
  - Model-specific temperature defaults (GLM-4.6/4.7 → 1.0)
- **Thinking mode**: Auto-enabled when the model supports reasoning. Configurable per-provider via `thinking.enabled` in the provider config:
  ```json
  "zai": {
    "url": "https://api.z.ai/v1/chat/completions",
    "thinking": null
  }
  ```
  - `null` (omitted) → auto mode (enabled for reasoning models only)
  - `{"enabled": true}` → force enable for all models
  - `{"enabled": false}` → force disable
- **Auth**: `bearer`
- **Error**: Zhipu error codes (1302 → concurrency-limited, 1303 → rate-limited, 1308/1310 → quota exhausted, 1312 → retryable, 1311/1313 → permanent) + `model_context_window_exceeded` → retryable

**Concurrency limits (per model):**
The Coding Plan (and the Z.AI platform generally) enforces rate limits as a **per-model concurrency cap** — the number of in-flight requests — not RPM/TPM (see your account's "Current Rate Limits" page; limits vary by plan tier). Exceeding it yields error `1302`. Configure matching caps so Nenya queues excess requests instead of colliding upstream:

```json
"zai-coding-plan": {
  "url": "https://api.z.ai/api/coding/paas/v4/chat/completions",
  "max_concurrent_requests": 5,
  "model_concurrency": {
    "glm-5.3": 5,
    "glm-5.3-flash": 50
  }
}
```

Resolution order: `model_concurrency[model]` → `max_concurrent_requests` → `governance.max_concurrent_requests` → unlimited. Queued requests wait (bounded by the client context) and the slot is held for the entire stream lifetime. When a `1302` still slips through (e.g. misconfigured limit), Nenya classifies it as `concurrency_limited`: no provider cooldown, no circuit-breaker failure, short ~200ms retry. Values in the example are illustrative — copy real values from your plan's rate-limits page.

**Peak hours and `peak_routing`:**
`zai-coding-plan` ships a built-in peak window — Mon–Fri 14:00–18:00 Singapore time (UTC+8), i.e. 06:00–10:00 UTC (verified against the z.ai peak-hours documentation, 2026-12). During those hours the Legacy Plan V2 quota burns at 3×, and credit plans bill 1× instead of 0.5×. Nenya uses the window for time-of-day cost labels (`window=peak`, billed at the standard rates — the Coding Plan publishes no peak rates) and, optionally, for routing:

```json
"zai-coding-plan": {
  "peak_routing": "deprioritize"
}
```

- `"deprioritize"` orders the provider's targets behind every other target while the request instant is inside the window (a session pinned to a demoted target migrates and stays migrated); `"off"` skips the provider's targets entirely at dispatch — when every target ends up skipped, the request fails `503` with `error_kind=quota_exhausted` and a `Retry-After` header naming the seconds until the earliest window end. BYOK requests ignore the policy (the caller funds its own traffic).
- Change the window with `peak_windows` (UTC, half-open `[start, end)`, `weekdays_only`); an empty list inherits the built-in — declare an explicit list to replace it, or unset `peak_routing` to opt out entirely. See [CONFIGURATION.md](CONFIGURATION.md#peak-hour-routing-peak_routing) for the full surface.

**Rate limits (RPM/TPM):**
The two variants face different Z.AI enforcement models, so their built-in defaults differ:

- `zai` (standard, pay-per-token) inherits the global `governance.ratelimit_max_rpm` / `ratelimit_max_tpm` limits.
- `zai-coding-plan` ships with **both dimensions disabled** (built-in `0`): the Coding Plan enforces per-model concurrency (above) and a monthly quota, not request/token rates, so global RPM/TPM defaults would only cause spurious local skips.

Per-dimension resolution is: explicit provider value → built-in default (if the provider ships one) → global governance limit. An explicit `0` in the provider config always disables that dimension. A typical split config:

```json
{
  "zai": {
    "ratelimit_max_rpm": 60,
    "ratelimit_max_tpm": 500000
  },
  "zai-coding-plan": {
    "max_concurrent_requests": 5,
    "model_concurrency": {
      "glm-5.3": 5,
      "glm-5.3-flash": 50
    }
  }
}
```

Operators who still want backstops on the Coding Plan (e.g. to protect the quota from runaway clients) can set explicit values — they override the built-in `0`:

**GLM-5.3 family:**
<!-- Volatile external fact: re-verify glm-5.3/glm-5.3-flash availability on the standard zai API against Z.ai docs. -->
- `glm-5.3` and `glm-5.3-flash` are served via the **Coding Plan** endpoint (`zai-coding-plan`) only; they are not yet available on the standard `zai` API.
- Reasoning is **always enabled** for these models per Z.ai documentation (`thinking.type` only supports `enabled`; effort levels: `low`, `high`, `max`, documented default `max`). Z.ai reports that disabling thinking — via provider config `thinking.enabled: false` or a client-sent `thinking: {type: "disabled"}` — causes upstream 400 errors for these models. The gateway itself does not enforce this: client `thinking` objects are passed through unvalidated, so client-sent disabled thinking will surface as an upstream error. Operators who want to prevent it can set `thinking.enabled: true` (force mode), which overrides the client object entirely.
- Effort level selection (`low`/`high`/`max`) is client-side: the gateway never validates effort levels (the registry `Levels` field is internal metadata, not advertised to clients).
- Caution: an explicit provider `thinking` config overrides the client's `thinking` object entirely — force-enabled mode (`thinking.enabled: true`) replaces it with `{type: "enabled", clear_thinking: ...}`, silently dropping client-specified effort levels. In auto mode (no explicit provider config) the client's object is preserved.
- `glm-5.3` accepts text-only input; `glm-5.3-flash` adds native vision (image content blocks).
<!-- Volatile external fact: re-verify the promo end date and prices against Z.ai docs near 2026-09-09. -->
- Reference pricing: `glm-5.3` $1.40/$4.40 per 1M tokens (input/output); `glm-5.3-flash` $0.15/$0.50 standard price. A 50% promotional discount ($0.075/$0.25) runs until 2026-09-09; the registry registers the standard (post-promo) price.

### OpenCode Zen
- **Multi-format gateway** — Claude models auto-convert to Anthropic wire format
- Supports both `format: "openai"` and `format: "anthropic"` per model
- See [Per-Model Wire Format](#per-model-wire-format-format-attribute) for details
- **System One decision endpoint** — `format_urls.systemone = https://opencode.ai/zen/v1/systemone` serves TypeSafe Jev models (`jev-1.13`,
  `jev-1.13-free`) through `POST /v1/systemone`. These are not chat models: `non_chat_models` keeps them out of `/v1/models` and chat routing. The built-in default is
  `["^jev-"]` and, since NENYA-180, it is **provider-agnostic** — every provider whose `non_chat_models` is omitted inherits it,
  so the same decision-only family is classified on any provider (OpenRouter, TypeSafe direct). An explicit list replaces the
  defaults (`[]` opts a provider out; in a layered `config.d/` setup, declare it in the last file that mentions the provider). **Jev is Zen-credit-billed, not Go-funded**: the Go subscription covers the `/zen/go/v1/*` model list, which
  does not include Jev, so a Go plan with no Zen balance can call only `jev-1.13-free`. A disabled entitlement returns `403 Model access is
  disabled`; an enabled-but-unfunded paid model returns `402 Insufficient account funds` (Nenya relays both verbatim, no retry). See
  [SYSTEM_ONE.md](SYSTEM_ONE.md).

### Ollama
- **Request**: Strips unsupported `tool_choice` field from request body
- **Auth**: Optional Bearer (only if API key is non-empty)
- **Error**: Conservative — only 429/5xx are retryable
- **Discovery**: Enriches model metadata via `/api/show` for accurate context length and capabilities (vision, tools, thinking, audio)


### GPT-5.6

OpenAI GPT-5.6+ models have distinct behaviors for caching and multistep reasoning:
- **Cache breakpoints**: GPT-5.6+ requests get explicit `prompt_cache_breakpoint` markers on the stable prefix (second-to-last message block). `openai_mode: "explicit"` also sets `prompt_cache_options`; `implicit` (default) only sets the block breakpoint.
- **Max tokens**: Up to 212,864. Note: when using explicit breakpoints, `prompt_cache_options.max_tokens` should stay below the model's max (212,864).

### Z.AI (Zhipu)

Z.AI (GLM models) implements caching and thinking-oriented defaults:
- **Cached tokens**: Z.AI returns cache usage in `usage.prompt_tokens_details.cached_tokens` (nested format). This is mapped to cache-hit token accounting (see CACHING.md).
- **Temperature**: GLM-4.6/4.7 default to `1.0` (vs Nenya's global `0.7`) — implemented in the Z.AI transformer.
- **Thinking**: `type: enabled` thinking injection with `clear_thinking: false` for GLM reasoning models.

### xAI

xAI (Grok models) supports reasoning effort configuration:
- **Reasoning effort**: For reasoning-capable Grok models (e.g., grok-4.3 with `thinking.levels` configured), Nenya injects `reasoning_effort: "medium"` by default when the client does not set one. Accepted values: `low`, `medium`, `high`, `none`.

### OpenAI

OpenAI supports prompt caching on request bodies with stable prefixes:
- **Prompt cache key**: For OpenAI and xAI, Nenya injects a deterministic `prompt_cache_key` — SHA256 of the per-conversation session identity (the same identity as sticky routing and the synthesized session headers), first 16 hex chars — so a warm turn shares turn 1's key (NENYA-158). Conversations with identical openers (api-key subject + agent + system prompt + first user message) share one key until the affinity fork disambiguates — the same semantics as sticky routing, and benign: providers cache key+prefix, so only prefix-identical content can hit. Client-supplied keys are preserved; without a session identity the legacy SHA256(agent:model) fallback applies. Providers whose convention is a header instead of the body field set `providers.<name>.cache_affinity: header` (Codex-class upstreams route their prompt cache on the session id): the identity rides the session header (`Session-Id` plus the underscore spelling, best-effort) with the same sanitation as the session machinery; header injection follows `prefix_cache.enabled`.
- **GPT-5.6+ breakpoints**: see GPT-5.6 section above.

#### Function tools + reasoning_effort: the openai-responses format (NENYA-337)

OpenAI's newer models (gpt-6-luna, gpt-6.2-sol) reject requests that combine function tools with `reasoning_effort` on `/v1/chat/completions` — the exact shape every coding agent sends (its built-in tools plus the effort it auto-sets for reasoning-capable models). The remedy is the Responses API: set `"format": "openai-responses"` on the agent's model entry. Nenya then dispatches to `https://api.openai.com/v1/responses` (the built-in `openai` provider's `format_urls` entry) with the request converted — `messages` → `input` items (assistant `tool_calls` → `function_call`, tool results → `function_call_output`, so the MCP tool loop works unchanged), tool definitions flattened, `reasoning_effort` → `reasoning:{effort}`, the token cap → `max_output_tokens` — and converts the reply back to the chat shape the client speaks (streaming deltas or buffered body), including usage remapping (`input_tokens`/`output_tokens` + cached/reasoning details → `prompt_tokens`/`completion_tokens` + `*_details`), so token accounting, calibration, and cache-state tracking keep working. Chat-only parameters without a Responses equivalent (`stop`, `logprobs`, `top_logprobs`, `logit_bias`, penalties, `n`, `seed`, `stream_options`, `user`) are dropped and surfaced (structured Warn, `nenya_unsendable_content_total`, and the `X-Nenya-Dropped-Content` header on buffered replies). The `/v1/responses` gateway endpoint remains a separate passthrough surface — the new format is about the *upstream* leg of chat-routed agents.

### Anthropic (Streaming)

Summary of streaming-specific behaviors for Anthropic:
- **Cache_control injection**: `cache_control` markers on system/tools/messages via `prefix_cache` (see CONFIGURATION.md).
- **Adaptive thinking**: newer Anthropic models map `reasoning_effort` to a thinking budget range (`budgetForEffort`).
- **Token counting**: `prompt_tokens = cache_read + cache_creation + input`; per-TTL creation breakdowns (`ephemeral_5m`, `ephemeral_1h`) and `iterations` array captured.
- **Refusal skip**: streaming cache skip for `refusal`/`content_filter` stop reasons.
- **529**: non-standard `529` (Provider Overloaded) treated as retryable, like 429.

### Multi-Account Key Selection

Providers support multiple API keys with **LRU-based selection per model**. When a provider is configured with multiple accounts, the gateway selects the least-recently-used key for each model, distributing load and providing automatic failover on rate limits or errors.

Configured via the `accounts` field in provider config (not `provider_keys` in secrets):

```json
{
  "providers": {
    "openai": {
      "accounts": [
        {"id": "acct-1", "type": "apikey", "credential": "sk-..."},
        {"id": "acct-2", "type": "apikey", "credential": "sk-..."}
      ]
    }
  }
}
```

Key behaviors:
- **LRU rotation**: The account used longest ago is selected first
- **Per-model tracking**: Selection is independent per model
- **Error classification**: Rate-limited accounts are cooled down, not retried
- **Exponential backoff**: Accounts with persistent errors get progressively longer cooldowns
- **Graceful degradation**: Falls back to the legacy `provider_keys` path when no accounts are configured

See [`CONFIGURATION.md`](CONFIGURATION.md#multi-account-per-provider-keys) for full details.

## Adding Custom Providers

### OpenAI-Compatible Providers (Zero Code Changes)
Most providers use the OpenAI wire format. Add them via JSON config only:

```json
{
  "providers": {
    "fireworks": {
      "url": "https://api.fireworks.ai/inference/v1/chat/completions",
      "auth_style": "bearer"
    }
  }
}
```

The adapter registry falls back to `OpenAIAdapter` with conservative capabilities for unknown providers.

### Alien-Format Providers (Requires Go Code)
For providers with fundamentally different wire formats (Bedrock, Vertex, Anthropic v1, Cohere v1), create a new adapter file in `internal/adapter/`:

1. Define a struct implementing `ProviderAdapter`
2. Register it in `registry.go` via `Register()`
3. Handle auth, request/response mutation, and error classification

See `gemini.go` or `zai.go` for examples.

## Auth Styles Reference

| Style | Header(s) | Used By |
|-------|-----------|---------|
| `bearer` | `Authorization: Bearer <key>` | OpenAI, DeepSeek, Groq, Together, SambaNova, Cerebras, GitHub, z.ai, z.ai Coding Plan, Mistral, xAI, Perplexity, Cohere, DeepInfra, Moonshot, Qwen |
| `bearer+x-goog` | `Authorization: Bearer <key>` + `x-goog-api-key: <key>` | Gemini |
| `anthropic` | `x-api-key: <key>` + `anthropic-version: 2023-06-01` | Anthropic |
| `azure` | `api-key: <key>` | Azure OpenAI |
| `none` | (no auth) | Ollama |

> **Multi-account support**: All auth styles support multi-account credential pools via the `accounts` provider config field. See [Multi-Account Key Selection](#multi-account-key-selection) above.

## Model Allowlists (`allowed_models`)

The `allowed_models` field on a provider config restricts which models are usable for that provider via RE2 regex matching:

```json
{
  "providers": {
    "anthropic": {
      "allowed_models": ["^claude-", "opus-4"]
    }
  }
}
```

**Semantics:**

- Patterns are unanchored `regexp.MatchString` — `claude-` matches any model ID containing `claude-`; anchor with `^…$` for exact pinning (e.g. `^claude-3-7-sonnet$`).
- Empty or omitted `allowed_models` = all models allowed.
- **Discovery filtering**: during `/v1/models` discovery, models that don't match any pattern are dropped (`filterDiscoveredModels`). When an allowlist is set, matching static-registry models are *re-added* even if discovery omitted them (`backfillStaticModels`).
- **Routing block**: a model that doesn't match the provider's `allowed_models` is unresolvable → the gateway returns a `400 model_not_found` error rather than dispatching upstream.
- The compiled list is matched at startup merge time; invalid regex patterns fail config validation.

Auth style resolution priority:
1. Adapter-specific `InjectAuth()` (for registered providers)
2. `ProviderConfig.AuthStyle` from JSON config (for dynamic providers)
3. Default `BearerAuth` fallback

## Capabilities Architecture

Nenya uses a two-layer capabilities system:

### Provider-Level: Service Kinds

Each provider declares which endpoint types it supports via `ProviderSpec.ServiceKinds`:

| Service Kind | Endpoint |
|-------------|----------|
| `ServiceKindLLM` | `/v1/chat/completions` |
| `ServiceKindEmbedding` | `/v1/embeddings` |
| `ServiceKindTTS` | `/v1/audio/speech` |
| `ServiceKindSTT` | `/v1/audio/transcriptions` |
| `ServiceKindAudio` | `/v1/audio/*` (TTS + STT) |
| `ServiceKindImage` | `/v1/images/generations` |
| `ServiceKindRerank` | `/v1/rerank` |
| `ServiceKindWebSearch` | `/v1/search` |

See `internal/providers/kinds.go` for all constants and `internal/providers/defaults.go` for per-provider assignments.

### Model-Level: Wire Format Capabilities

Model-specific features are inferred dynamically from model IDs via `discovery.InferCapabilities()` and stored in `ModelMetadata`:

| Capability | Description |
|------------|-------------|
| `CapToolCalls` | Model supports function/tool calling |
| `CapReasoning` | Model returns reasoning tokens (`reasoning_content` field) |
| `CapVision` | Model accepts image inputs |
| `CapAudio` | Model supports audio (TTS/STT endpoints) |
| `CapContentArrays` | Model supports complex content arrays |
| `CapStreamOptions` | Model supports `stream_options.include_usage` |
| `CapAutoToolChoice` | Model supports `tool_choice: "auto"` |

> **Dynamic enrichment**: For providers that return capability data via model discovery (e.g., Ollama's `/api/show`), these capabilities are merged with static registry metadata and inference rules. Discovery-provided capabilities take precedence over static rules.

These are used for routing decisions, request sanitization, fallback scoring, and `/v1/models` metadata. See `internal/discovery/capabilities.go` for inference rules.

### Adapter-Level: Request Field Stripping

Provider-specific wire format handling (stripping unsupported fields from requests) is managed separately by the adapter system in `internal/adapter/`. See `docs/ADAPTERS.md` for details.

## Model Discovery Support

Nenya automatically fetches model catalogs from configured providers at startup and on SIGHUP reload. Discovery support varies by provider:

| Provider | Discovery Support | Endpoint | Response Format |
|----------|-------------------|----------|-----------------|
| **Anthropic** | Full | `api.anthropic.com/v1/models` | `{"data": [{"id": "..."}]}` |
| **Gemini** | Full | `generativelanguage.googleapis.com/v1beta/models` | `{"models": [{"name": "models/...", "inputTokenLimit": ...}]}` |
| **Ollama** | Full | `127.0.0.1:11434/api/tags` | `{"models": [{"name": "..."}]}` |
| **OpenAI-compatible** | Full | `{provider_url}/v1/models` | `{"data": [{"id": "..."}]}` |
| **Others** | Default | Derived from chat endpoint | OpenAI format fallback |

Discovery is automatic — no configuration required. Models are merged with the static registry using three-tier priority (config overrides > discovered > static). Providers without API keys are skipped. See [Configuration > Model Discovery](CONFIGURATION.md#model-discovery) for details.