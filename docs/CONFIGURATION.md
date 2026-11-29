# Configuration Reference

Nenya reads its configuration from a JSON file or directory (default: `/etc/nenya/`). See [`PROVIDERS.md`](PROVIDERS.md) for the full provider reference and [`ARCHITECTURE.md`](ARCHITECTURE.md) for request flow and internal components.

## Table of Contents

- [Environment variables](#environment-variables)
- [HTTP endpoints (summary)](#http-endpoints-summary)
- [Configuration file structure](#configuration-file-structure)
- [Top-Level Sections](#top-level-sections)
  - [Server](#server)
  - [Context](#context)
  - [Governance](#governance)
  - [Bouncer](#bouncer)
  - [Prefix Cache](#prefix-cache)
  - [Compaction](#compaction)
  - [Window](#window)
  - [Response Cache](#response_cache)
  - [Agents](#agents)
  - [Discovery](#discovery)
  - [Providers](#providers)
- [Context-management decision guide](#context-management-decision-guide)
- [Multi-File Configuration (Directory Mode)](#multi-file-configuration-directory-mode)
- [Hot Reload](#hot-reload)

## Environment variables

| Variable            | Effect                                                                                                                                                                                                                                                              |
| ------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `PORT`              | Listening port (overrides `server.listen_addr` port). Validated via `net.LookupPort` with IPv6 support.                                                                                                                                                             |
| `HOST`              | Optional bind address (e.g. `127.0.0.1`). Only used when combined with `PORT`.                                                                                                                                                                                      |
| `NENYA_CONFIG_DIR`  | Config root directory (`config.d/` or `config.json` inside it). Same idea as `-config-dir`. Default `/etc/nenya/` when no file mode is selected.                                                                                                                    |
| `NENYA_CONFIG_FILE` | Single JSON config file. Same idea as `-config`. **If set, directory mode is not used** — this takes precedence over `NENYA_CONFIG_DIR`.                                                                                                                            |
| `NENYA_SECRETS_DIR` | Secrets merge directory (`*.json` files) or a single JSON file; replaces the `/run/secrets/nenya` default (CONTRACT.md §6.1 sources 3/4). In directory mode `<config-root>/secrets.json` is searched last (source 5). See [`SECRETS_FORMAT.md`](SECRETS_FORMAT.md). |

After flags are parsed, `NENYA_CONFIG_DIR` and `NENYA_CONFIG_FILE` **override** `-config-dir` and `-config` if set. If both env vars are set, `NENYA_CONFIG_FILE` still wins at load time (single-file mode).

## Configuration file structure

All `/v1/*` and `/proxy/*` routes require `Authorization: Bearer <client_token>` from secrets.

When a **directory** is specified, all `*.json` files (excluding `secrets.json`) are loaded in alphabetical order and merged per the drop-in merge semantics below: struct-valued map entries merge per FIELD, other values are last-file-wins. Defaults are applied once after the merge.

**`config.json` vs `config.d/`:** Under the config root directory, `config.json` (when present) is the **base**, and `config.d/*.json` files are merged over it in ascending filename order (later files win). With no `config.d/`, `config.json` alone is used. **Drop-in merge semantics:** a drop-in augments the base per FIELD for struct-valued map entries (`agents`, `providers`, `mcp_servers`): a later file's `providers.<name>` entry that sets only `timeout_seconds` keeps the base entry's `url`, `non_chat_models`, and every other field it doesn't mention (NENYA-203), A field a drop-in mentions wins only when its value is **non-zero/non-empty** (the merge convention everywhere: zero scalars, empty lists, and absent fields leave the base value; `null` pointer fields leave it too). Consequently a drop-in can OVERRIDE a base field with a different value but cannot RESET or CLEAR one — rewriting the base file remains the way to remove a setting. Scalars, slices, and pointers to scalars are last-file-wins (a later non-empty list replaces a base list). A drop-in adding a new entry works as before. The same rules govern `governance.judgments` entries (`"site": null` is a no-op that keeps the base entry).

When a **file** is specified, only that file is loaded (single-file mode, unchanged behavior).

**Important**: Configuration format changed from TOML to JSON with semantic grouping. Old `interceptor`, `ollama`, `ratelimit`, and `filter` sections are now unified under `governance` and `bouncer` with engine abstraction.

## Top-Level Sections

| Section        | JSON key         | Description                                              |
| -------------- | ---------------- | -------------------------------------------------------- |
| Server         | `server`         | Listen address, body limits, token estimation            |
| Context        | `context`        | Truncation, TF-IDF relevance scoring, context management |
| Governance     | `governance`     | Rate limiting, retries, routing policy                   |
| Bouncer        | `bouncer`        | PII redaction, entropy detection, engine interception    |
| Prefix Cache   | `prefix_cache`   | System prompt and tool caching                           |
| Compaction     | `compaction`     | JSON minification, whitespace collapse, tool pruning     |
| Window         | `window`         | Sliding context window with summarization                |
| Response Cache | `response_cache` | Response caching with LRU eviction                       |
| Agents         | `agents`         | Model lists, strategies, circuit breakers, MCP config    |
| Discovery      | `discovery`      | Dynamic model discovery, auto-agents                     |
| Providers      | `providers`      | Upstream API endpoints, per-provider network overrides   |
| Network        | `network`        | Fleet-wide CA bundle and egress proxy defaults (NENYA-137) |

## Multi-File Configuration (Directory Mode)

When directory mode is selected (`-config-dir`, or the default `/etc/nenya/`), Nenya loads all `*.json` files in `config.d/` in sorted order and merges them. `-config` selects single-file mode and must point at a file:

```
/etc/nenya/
 ├── 00-server.json          # server, governance, bouncer, compaction
├── 10-providers.json       # provider URL or auth overrides
├── 20-agents.json          # agent definitions
└── secrets.json            # ignored by the config merge; secrets load via CONTRACT §6.1 (incl. <config-root>/secrets.json, source 5)
```

**Merge rules:**

| Field Type                                       | Behavior                                                                                                   |
| ------------------------------------------------ | ---------------------------------------------------------------------------------------------------------- |
| `agents` (map)                                   | Per-key merge — later files add or override individual agents                                              |
| `providers` (map)                                | Per-key merge — later files add or override individual providers                                           |
| `mcp_servers` (map)                              | Per-key merge                                                                                              |
| `server`, `governance`, `bouncer`, etc. (struct) | Last file wins — if multiple files set the same field, the last one in alphabetical order takes precedence |

This lets you split configuration however makes sense for your deployment — e.g., separate files for server settings, provider credentials, and agent definitions managed by different teams.

### Example: `00-server.json`

```json
{
  "server": {
    "listen_addr": ":8080"
  },
  "bouncer": {
    "enabled": true,
    "engine": {
      "provider": "ollama",
      "model": "qwen2.5-coder:7b"
    }
  }
}
```

### Example: `20-agents.json`

```json
{
  "agents": {
    "plan": {
      "strategy": "fallback",
      "models": ["deepseek-reasoner"]
    },
    "build": {
      "strategy": "fallback",
      "models": ["gemini-2.5-flash"]
    }
  }
}
```

## Hot Reload

```bash
systemctl reload nenya
```

- Reloads config from the same path used at startup
- Re-discovers model catalogs from all configured providers
- Validates config structure (patterns, enums) without pinging providers
- Preserves UsageTracker, Metrics, and ThoughtSignatureCache across reloads
- On validation failure: logs error, continues serving with old config

## `server`

| Field                       | Type   | Default            | Description                                                                                                                                                                                                                                                     |
| --------------------------- | ------ | ------------------ | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `listen_addr`               | string | `"127.0.0.1:8080"` | Bind address and port. Loopback by default (NENYA-131); bind `":8080"` explicitly when exposing via a container port mapping or reverse proxy.                                                                                                                  |
| `max_body_bytes`            | int    | `10485760` (10 MB) | Maximum incoming request body size                                                                                                                                                                                                                              |
| `log_level`                 | string | `"info"`           | Log level: `"debug"`, `"info"`, `"warn"`, or `"error"`. The `-verbose` flag overrides this to `"debug"`.                                                                                                                                                        |
| `secure_memory_required`    | bool   | `true`             | Require mlock-backed secure memory for tokens. When `true`, gateway fails to start if `mlock` is unavailable. Set to `false` to allow heap fallback (e.g., macOS development).                                                                                  |
| `user_agent`                | string | `"nenya/1.0"`      | User-Agent header sent to upstream providers                                                                                                                                                                                                                    |
| `stream_stall_timeout_seconds` | int | `60` | Per-write client-stall deadline on the streaming routes (NENYA-155). The deadline is re-armed before every write/flush via `http.ResponseController`, so only a write that cannot complete within the window — a client that stopped reading while the provider keeps producing — trips it; a slow provider with idle gaps never does (a deadline only bites a write in progress). On a breach the upstream dispatch is cancelled through the existing client-disconnect path: no provider cooldown or breaker charge, only `nenya_client_stalled_total` telemetry. `0` disables (the server-wide `WriteTimeout` stays 0). Capped at `86400` (24h). |
| MCP server status surfacing (NENYA-152) | — | on | `/statsz` `mcp.<server>` carries the last discovery outcome: `status` (`ok`/`discovering`/`failed`), `last_error` (when failed), and `status_since` (RFC3339). Outcomes are recorded at startup/SIGHUP discovery in `gateway.buildMCPToolIndex` — a dead server stays skipped but is visible without grepping logs — and each attempt (including the `discovering` transition) counts `nenya_mcp_server_status_total{server, status}`. A reload rebuilds the status map with the new gateway. `ready` is LIVE state (a server that recovers at request time via the reconnect backoff flips it back to `true`), while `status` is only the LAST DISCOVERY OUTCOME and can read `failed` next to `ready: true` until the next startup/SIGHUP. |
| `/statsz` output formats (NENYA-144) | — | `?format=json` (default) | `/statsz` negotiates its output format: `json` (the default; the historical payload, byte-shape stable) or `text` — the same snapshot rendered as deterministic, sorted `dotted.path: value` lines for agent/CLI consumers (`Content-Type: text/plain`). Auth rules are identical for both; an unknown `format` fails closed with a structured 400. Pagination is N/A by design: the snapshot is bounded (the per-model series family is capped by the label guard below), so it always fits one response. Model label cardinality guard: caller-controlled model strings (passthrough endpoints forward them unvalidated) collapse to `_invalid_` (charset/length violations; ≤64 chars of the model-id grammar) or `_overflow_` (new distinct ids past a 512-series budget) before entering Prometheus label maps or `/statsz` per-model sections, with collapses counted in `nenya_model_label_violations_total{kind}` and `/statsz` `models.label_violations` — hostile model names cannot explode label cardinality.
| `telemetry_unauthenticated` | bool   | `false`            | Restore legacy no-auth `/statsz` + `/metrics` (NENYA-131 opt-out). In this mode `/statsz` omits per-key usage and auth metrics replace `key_name` labels with `redacted`. Intended for loopback-only listeners only; a warning fires on non-loopback listeners. |

## `context`

Unified configuration for context management and truncation.

The interceptor implements a 3-tier pipeline for the last user message content, with limits derived from the target model's `max_context` (characters, not tokens). If the model has no `max_context`, fallback defaults of 4000/24000 are used.

- **Tier 1** (pass-through): content below `soft_limit` runes
- **Tier 2** (engine summarization): content between `soft_limit` and `hard_limit` runes
- **Tier 3** (truncation + engine): content above `hard_limit` runes. Truncation uses the strategy selected by `truncation_strategy`:
  - `"middle-out"` (default): positional — keeps first/last percentages, discards middle
  - When `tfidf_query_source` is set: **TF-IDF scoring** — splits content into blocks (paragraphs + code fences), scores each block's relevance to the user's prior messages or the start of the current message, and greedily keeps the most relevant blocks within budget. First/last blocks are pinned as a safety net. If TF-IDF reduces the payload below `soft_limit`, the engine call is skipped entirely (zero network overhead). Each message's keep/drop decision is memoized (bounded LRU, keyed by content + scope + budget) on first scoring and reused on later turns, so repeated or retried content keeps the same selection across turns even as the `prior_messages` query evolves. This trades query adaptivity for prompt-cache stability: the first decision for a given content and budget is final. (The window `tfidf` mode is stabilized separately by conversation lineage — see the `window` section — because its joined-history input grows every turn and a content key would not repeat.)

| Field                       | Type   | Default         | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| --------------------------- | ------ | --------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `truncation_strategy`       | string | `"middle-out"`  | Truncation method. `"middle-out"` (positional) or any value — TF-IDF is activated by setting `tfidf_query_source` instead.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `truncation_keep_first_pct` | float  | `15.0`          | Percentage of blocks to pin from the start when truncating (safety net for both middle-out and TF-IDF)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `truncation_keep_last_pct`  | float  | `25.0`          | Percentage of blocks to pin from the end when truncating (safety net for both middle-out and TF-IDF)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `tfidf_query_source`        | string | `""` (disabled) | Enable TF-IDF relevance-scored truncation for Tier 3. `""` = disabled (use middle-out). `"prior_messages"` = use previous user messages as query terms. `"self"` = use first 500 runes of the massive message as query terms. When enabled, if TF-IDF reduces the payload below `soft_limit`, the engine call is skipped entirely. For cache-rich providers prefer `"self"` (a pure function of the message); `"prior_messages"` scores against the evolving conversation, so identical historical content can be pruned differently across turns (the Phase 014 memo freezes the first decision per content+budget, so repeated/retried content stays stable). |
| `auto_context_skip`         | bool   | `false`         | Automatically skip models that do not meet context requirements for the current request. When enabled, models with `max_context` smaller than the request's input token count are excluded from routing, preventing errors and improving latency.                                                                                                                                                                                                                                                                                                                                                                                                               |
| `auto_reorder_by_latency`   | bool   | `false`         | Dynamically sort targets based on historical response times. When enabled, targets are reordered by median latency (fastest first) with ±5% jitter to prevent thundering herd. Requires `infra.LatencyTracker` to be initialized.                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `auto_reorder_prefer_warm_cache` | bool | `false`    | **NENYA-190**, requires `auto_reorder_by_latency`. Breaks latency NEAR-TIES in the reorder in favor of targets whose prompt cache is observed warm (hit ratio ≥ 0.5, last hit ≤ 10 min — `infra.CacheStateTracker`, recorded at the usage sites). Cold-switch cost penalty: a switch to a cold-cache target re-ingests the whole conversation prefix at first-turn input rates (often 10-25× the cached-read rate), so when two targets' medians differ by within the ±5% jitter band the warm one serves the conversation cheaper at indistinguishable latency. Outside the band latency stays primary. Observed warmth is exported in `/statsz` `cache_state.<model>:<provider>` (`hit_ratio`, `input_tokens`, `last_hit_age_seconds`, `warm`). |
| `auto_reorder_warm_cache_band_pct` | float | `5.0`     | **NENYA-202 follow-up**: the width of the near-tie band, in percent of the larger raw median, inside which `auto_reorder_prefer_warm_cache` may reorder. The default matches the reorder jitter band (a wider gap is real latency signal, not noise). An explicit `0` disables the near-tie reorder (only exact median ties tie-break); values above 100 are rejected at load. |
| `auto_reorder_warm_cache_min_tokens` | int | `8192`    | **NENYA-202 follow-up**: the request-size floor below which the warm-cache tie-break stands down — a small prompt has nothing worth re-ingesting, so chasing affinity only adds ordering churn (production-stack's `kv_aware_threshold` lesson). `0` disables the floor (always apply); negative values are rejected at load. |
| `hard_limit_tokens`         | int    | `0` (auto)      | Hard token limit — if payload exceeds this after all pipeline steps, trim by dropping oldest non-system messages and apply middle-out truncation. `0` (default) derives the limit per model as `min(max_context / 4 * 3, max_context - effective_output)`, reserving the request's effective output (the smaller of any client `max_tokens` and the model's `max_output`) so input + output fit the window. Falls back to `max_context / 4 * 3` when the output cap is unknown or not smaller than the context window. Non-zero values set an absolute token budget and override the derivation.                                                                |
| `soft_limit_tokens`         | int    | `0` (auto)      | Absolute summarization threshold. `0` (default) derives it per model as `max_context / 8`. A positive value overrides that derivation (clamped to the hard limit, so soft never exceeds hard), letting you tune the bouncer trigger without changing `max_context` (which also feeds the window and TF-IDF budgets). Ignored when the model's `max_context` is unknown, where proactive truncation (and thus the bouncer trigger) is disabled. **Cache impact:** on a cache-rich provider, raising this trades earlier summarization (prefix churn) for fewer bouncer rewrites.                                                                                 |

## `governance`

Rate limiting, routing weights, circuit breaker configuration, and the
anti-poisoning stack. For the threat model, layer interactions, rollout
guidance, and limitations, see
[INJECTION_DEFENSE.md](INJECTION_DEFENSE.md).

| Field                                   | Type     | Default                                                                     | Description |
| ---------------------------------------- | --------- | ---------------------------------------------------------------------------- | ------------------------------------------------------------- |
| `ratelimit_max_tpm`                     | int      | `250000`                                                                    | Max tokens per minute per upstream provider (0 = disabled). Should exceed your largest expected single request: a request at or above the limit is admitted and drains the bucket for the remainder of the minute (NENYA-70) instead of being rejected forever. Enforcement per endpoint (NENYA-336): the chat path checks the pre-dispatch input estimate; `/v1/systemone` checks the full buffered-body estimate at admission and trues the bucket up to the response's real input total afterwards; `/v1/embeddings` debits the pre-dispatch input estimate at admission (pre-tokenized int-array inputs are uncountable and estimate 0) and trues the bucket up to the real input usage afterwards — the delta-only charges never refund. Every other endpoint (`/v1/responses`, `/v1/files`, `/v1/batches`, `/v1/images/generations`, `/v1/audio/*`, `/v1/a2a`, the moderations/rerank extensions, and `/proxy/*`) remains RPM-only (no reliable token usage at either point); checks and charges share the provider bucket, so embeddings usage is visible to subsequent chat admissions on the same provider. |
| `ratelimit_max_rpm`                     | int      | `15`                                                                        | Max requests per minute per upstream provider (0 = disabled) |
| `max_concurrent_requests`               | int      | `0` (disabled)                                                              | Global fallback cap on in-flight requests per provider+model, applied when the provider config sets no limit of its own. Excess requests queue until a slot frees (bounded by the client context), instead of hitting the upstream's concurrency limit. |
| `routing_strategy`                      | string   | `""` (latency)                                                              | Routing strategy when `auto_reorder_by_latency` is enabled. `""` or `"latency"` = latency-only sorting. `"balanced"` = weighted scoring using latency, cost, capability matching, and per-model score bonus. |
| `routing_latency_weight`                | float64  | `1.0`                                                                       | Weight for latency normalization in balanced scoring (0.0-10.0). Higher = prioritize faster models. |
| `routing_cost_weight`                   | float64  | `0.0`                                                                       | Weight for cost normalization in balanced scoring (0.0-10.0). Higher = prioritize cheaper models. |
| `max_cost_per_request`                  | float64  | `0` (disabled)                                                              | Maximum allowed cost in USD per request. 0 = no limit. Logged but not yet enforced.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `retryable_status_codes`                | []int    | `[429, 500, 502, 503, 504, 529, 520–526]`                                                 | HTTP status codes that trigger fallback to the next model in an agent chain. **Warning: setting this field REPLACES the built-in defaults entirely.** You must include all codes you want retryable (including the standard ones). Per-provider override available via `providers.<name>.retryable_status_codes` (provider-level replaces global for that provider).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `empty_stream_as_error`                 | bool     | `true`                                                                      | Treat upstream responses with `200 OK` and zero-byte body as errors. When enabled, an SSE error payload is emitted to the client (code: `empty_response`), which OpenCode recognizes as a retryable error, allowing fallback to the next target. The metric `nenya_empty_stream_total` is incremented. Set to `false` to preserve backward compatibility (empty streams treated as successful responses, resulting in empty assistant messages).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `early_stream_error_failover`           | bool     | `true`                                                                      | Treat SSE error events arriving mid-stream (after headers are committed) as failures and fail over to the next target in the agent chain. Applies to providers that return `200 OK` with SSE headers, then emit terminal error payloads like `{"error":{"message":"...","type":"server_error"}}` (OpenAI format) or `event: error` (Anthropic format). When enabled and another target exists, the stream is aborted and retried; the metric `nenya_stream_early_errors_total` is incremented with `outcome=failover`. On the last target, the error is forwarded to the client with `outcome=forwarded_last_target`. Set to `false` to forward all SSE errors to the client without failing over.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `auto_retry_on_context_limit`           | bool     | `false`                                                                     | Automatically retry the request with reduced max_tokens when the upstream provider returns a context limit exceeded error. When enabled, the gateway halves the max_tokens value and retries up to `max_retry_attempts` times before giving up. This is useful for models with variable context windows or when token estimation is imprecise. Opt-in only (default `false`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `token_calibration`                     | object   | enabled, warm-up 50 tokens, decay 0.99, clamps 0.5–4.0                      | **NENYA-135**: cl100k drift-correction loop. The gateway learns a per-model `actual/estimated` token ratio from real upstream usage payloads and applies it to budget-critical estimates (per-target context-window trimming and input budgets in the dispatch path). cl100k_base drifts against non-OpenAI tokenizers (Gemini, CJK-heavy DeepSeek/Mistral payloads); the loop corrects systematically short/long estimates without per-family tokenizers. Sub-keys: `enabled` (bool, default `true`), `min_observations` (int, decaying estimate-token mass a model needs before its ratio applies — below it the ratio is exactly 1.0), `decay` (float in (0,1), per-record EMA retain factor; window ≈ 1/(1−decay) records), `ratio_clamp_min`/`ratio_clamp_max` (bounds on the applied multiplier). Per-process state: each replica calibrates from its own traffic. Observed state is served by `/statsz` under `token_calibration` (ratio, token sums, record count, calibrated flag per model). Estimates used for soft/hard-limit decisions before target resolution (interceptor pipeline) and model-agnostic call sites stay raw. Known bias: failed dispatches (network errors, non-retryable 4xx) leave unpaired estimates that deflate ratios for failure-prone models; `max_cost_per_request` and rate limiting keep raw estimates.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `tracing`                               | object   | enabled (`true`)                                                            | **NENYA-140/187**: OTel-lite request tracing over the standard library. Parentage policy (NENYA-187): the **request span adopts** the client's inbound W3C `traceparent` (continuing that trace; the active `traceparent` is echoed on the response and propagated upstream with the gateway hop as parent), while **gateway-initiated work** — the MCP multi-turn loop (`upstream.mcp_loop`) and engine/judgment calls (`engine.call`) — **roots its own gateway trace** and records the client's context as a LINK (`linked_trace_id`/`linked_span_id`) instead of adopting it, so gateway-rooted spans always use gateway-generated ids and a client-supplied traceparent is never adopted as their parent (the link names the current span; on the plain request path that span sits on the client's trace). A continuation re-dispatch or MCP tool-call sub-dispatch inherits its context. Spans are emitted as structured Debug records plus one Info-level `request trace` summary per request carrying **GenAI-semconv usage attributes** (`gen_ai.system`, `gen_ai.request.model` — the model the dispatch routed to, plus `gen_ai.response.model` when the served one differs — `gen_ai.usage.input_tokens`, `gen_ai.usage.output_tokens`, and, when non-zero, `gen_ai.usage.cached_tokens` / `gen_ai.usage.cache_creation_input_tokens` / `gen_ai.usage.reasoning_tokens`) built from the normalized usage totals — provider-specific cache spellings (`prompt_tokens_details.cached_tokens`, `cache_read_input_tokens`, `prompt_cache_hit_tokens`, …) fold into ONE attribute set, on both the streaming and buffered paths. Sub-keys: `enabled` (bool, default `true`). No collector required — spans are log records. |
| `param_compat`                          | []object | `[]`                                                                        | Parameter-compatibility rules for new model generations that reject parameters their predecessors accepted (NENYA-32). Each rule: `model_prefix` (matched segment-aware against the model ID), `drop_params` (top-level params to remove), `min_reasoning_effort` (clamp floor for `reasoning_effort`, e.g. `"low"` — unknown values are never rewritten), `relax_forced_tool_choice` (rewrite `"required"`/forced-function `tool_choice` to `"auto"`), `token_field` (the token-cap spelling this target requires — `"max_tokens"` or `"max_completion_tokens"`; empty keeps the canonical OpenAI spelling), and `int_typed_params` (parameters this target requires as integer-typed JSON numbers — a JSON-decoded float is coerced, and each coercion is recorded in `nenya_param_coercions_total{param,client_format}`). Config rules are matched first and shadow the built-in table (Gemini 3: sampling params + `candidate_count`); first match wins. `token_field`/`int_typed_params` are operator-declared only — no built-in rename ships, because a model-ID prefix is not evidence about the executor behind it (an aggregator relaying a `gpt-5*` model may accept only `max_tokens`); a typo in `token_field` is rejected at load. **Pair semantics (NENYA-179):** these rules are the TARGET axis. A mutation that both the client's wire shape and the target's typing discipline constrain (numeric coercion of a token cap, the surviving spelling of a duplicated parameter) is keyed on the (client format, target executor) pair — the client format comes from the request's source format, the target executor from this rule — so the same client payload dispatched to two targets yields the correctly normalized variant for each, and a tolerant target (no matching rule) keeps the client's value shape untouched. Applied per-dispatch in the transform pipeline; `nenya_param_reject_strips_total{param,source="table"}` counts drops.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `auto_retry_on_param_reject`            | bool     | `false`                                                                     | Safety-net strip-and-retry for parameter rejections the `param_compat` table did not anticipate (NENYA-32). When a 400 error body names a well-known chat parameter that is present in the payload, the gateway strips it and retries once (consumes the next sweep slot, like the context-limit retry). Metrics: `nenya_param_reject_strips_total{source="retry"}` and `nenya_param_reject_retries_total`. Opt-in only (default `false`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `retry_opaque_4xx`                      | bool     | `true`                                                                      | Treat a `400`/`422` response whose body is a JSON object **without** a recognized error-envelope key (`error`/`errors`/`detail`/`details`/`message`/`type`/`code`/`title`/`reason`/`status`) as retryable. Aggregators and gateways relay upstream failures in this opaque shape (e.g. `{"model":"deepseek-v4.1-flash"}`); retrying or failing over is cheaper than surfacing a misclassified client error. Enveloped client errors stay non-retryable; `413` is excluded from this rule because an immutable oversized payload would fail again. Note this is a heuristic: with a multi-target chain a retry may re-send the request to another provider, so a genuinely client-scoped error could be misrouted. Set `false` to opt out.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `allowed_browser_origins`               | []string | `[]`                                                                        | DNS-rebinding allowlist (NENYA-34, evidence GHSA-2qr4-ww3x-mq4g). Requests carrying browser fetch metadata (`Origin` or `Sec-Fetch-*`, unforgeable by page JS) are refused with 403 on **every** route — including `/healthz` and (when `telemetry_unauthenticated` is set) the legacy no-auth `/statsz` and `/metrics` surfaces — unless the origin matches an entry. Comparison canonicalizes scheme/host and strips default ports (80/443); a rebound hostname that matches the request Host gains nothing, because the allowlist — never the request Host — decides. Default empty = deny all browser-context requests (nenya serves non-browser clients; browser users should reverse-proxy instead). Metadata-free requests (curl, opencode, IDE clients) are unaffected. The sentinel entry `"*"` additionally allows **Origin-less** metadata-only requests — needed by non-browser HTTP clients that emit `Sec-Fetch-*` as a side effect (Node's undici sends `Sec-Fetch-Mode: cors`). This stays safe against rebinding because a rebound page's cross-origin `fetch` always sends `Origin`, and that path is still decided by the origin allowlist; only origin-less hints are relaxed.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `cost_mode`                             | string   | `"balanced"`                                                                | Cost optimization strategy for balanced routing: `"economy"` (cheapest first), `"balanced"` (default tradeoff), or `"quality"` (quality/scoring priority). Controls cost weight scaling.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `billing_economy_scale`                 | float64  | `1.5`                                                                       | Multiplier for cost weight in `"economy"` mode. Applied when `cost_mode` is `"economy"` to prioritize cheaper models.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `billing_quality_scale`                 | float64  | `0.0`                                                                       | Multiplier for cost weight in `"quality"` mode. Applied when `cost_mode` is `"quality"` to reduce cost prioritization.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `upstream_timeout_seconds`              | int      | `300`                                                                       | HTTP client timeout (in seconds) for all upstream provider requests, including SSE body reading. Set to `0` for unlimited (relies on `stream_idle_timeout_seconds` for stall detection only). Capped at `86400` (24h). The startup log displays both `timeout` (Go time.Duration format) and `timeout_h` (decimal hours for human readability).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `stream_idle_timeout_seconds`           | int      | `300`                                                                       | Stall detection timeout (in seconds) for upstream SSE streams. Fires when NO data arrives from the upstream for the configured duration; resets on every successful read. Set to `0` to disable stall detection entirely (not recommended for production). Models with long thinking phases (e.g. GLM-4.7, DeepSeek-R1) may have natural SSE gaps during reasoning transitions that require a higher value. When a stall is detected after bytes are committed to the client, Nenya emits a structured `gateway_error` SSE event carrying `error_kind=provider_timeout` (Retryable + ShouldFailover) followed by `[DONE]` (NENYA-156) — terminal, since committed bytes must never be failed over — with a target cooldown charge and no cache write (NENYA-27). A pre-commit stall (still inside the stream-head probes/bootstrap hold) has committed nothing and still fails over to the next target. The framing is OpenAI-format on both chat routes (an Anthropic-format client sees the OpenAI-framed terminal). The same structured terminal and telemetry apply to `/proxy/` passthrough streams, which have no fallback chain. Capped at `86400` (24h). Can be overridden per-provider via `providers.<name>.stream_idle_timeout_seconds`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `thinking_stream_idle_timeout_seconds`  | int      | `600`                                                                       | Extended stall detection timeout (in seconds) during thinking/reasoning phases for `/v1/chat/completions` and `/v1/messages` endpoints. When the proxy detects thinking events (OpenAI `reasoning_content` deltas, Anthropic `content_block_start` with type `thinking`, or `content_block_delta` with type `thinking_delta`), it automatically extends the stall timer to this value. This prevents false stall positives during extended silent periods when models are reasoning without streaming events. Set to `0` to disable thinking-aware extension (reverts to base `stream_idle_timeout_seconds` at all times). Capped at `86400` (24h). Does NOT apply to `/proxy/` passthrough endpoints (no SSE parser).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `stream_bootstrap_max_hold_seconds` | int      | `0` (off) | Optional TIME ceiling for stream bootstrap buffering (NENYA-174): when the handshake is still undecided after this many seconds, buffering degrades to unbuffered streaming (buffered prefix flushes, verdict abandoned). INERT unless `stream_bootstrap_buffer_bytes` > 0 (the bootstrap path is opt-in via that budget); global-only (no per-provider override). A silently-stalling provider is bounded by the stall reader, not this ceiling. Capped at 86400. Counted in the same `nenya_stream_bootstrap_total{outcome}` series as `hold-timeout`. |
| `filter_private_sse_events`       | bool     | `false`    | Drop SSE data frames whose parsed event `type` names a provider-private/telemetry channel — `otel*`, `telemetry*`, `debug*`, `ping*` prefixes (NENYA-174). Real generation events are never matched. Data-frame-level and chat-route-scoped: `/proxy/` byte passthrough has no SSE parser and forwards regardless. |
| `stream_bootstrap_buffer_bytes`         | int      | `0` (off)                                                                   | Stream bootstrap buffering (NENYA-45). When >0, streaming responses hold handshake events (up to this many bytes) until the stream is decidable: a frame carrying effective output (the shared `stream.HasEffectiveOutput` test, NENYA-178 — OpenAI content/tool-call/refusal/audio deltas, an Anthropic `content_block_delta` with text or tool input or a tool block opening, a Gemini part bearing text/functionCall/inlineData; reasoning deltas count here, unlike the TTFT clock) flushes the buffer and commits the stream unchanged; an in-stream rejection (error payloads, `response.failed`) fails over to the next target synchronously before the 200 is committed, as does a policy refusal/safeguard terminal before any output — the latter and policy-worded rejections WITHOUT a breaker charge, since the model declining content is not a provider fault (NENYA-191). A handshake exceeding the budget degrades to unbuffered streaming (post-commit errors are typed stream errors, no retry). Targets upstreams that smuggle capacity rejections after metadata frames (e.g. Codex `server_is_overloaded`) — the first-event probe cannot see those. Capped at 1MiB. Metrics: `nenya_stream_bootstrap_total{outcome}`and`nenya_stream_bootstrap_hold_seconds`. Per-provider opt-in/out via `providers.<name>.stream_bootstrap_buffer_bytes`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `slow_call_threshold_seconds`           | `*int`   | `unset` (off)                                                                 | Slow-call circuit breaking (NENYA-153). When set, a call slower than this counts as a circuit-breaker **failure** while the answer still reaches its caller: only the breaker sees the slowness, so a provider that answers but takes minutes stops pooling traffic on a degraded target. The streaming clock is the **time-to-first-effective-output** (NENYA-178), so a slow-thinking model is not punished for reasoning time; buffered calls use the whole call (dispatch to body read). A slow call never closes a half-open circuit — it re-opens it. `0` or absent disables. Agents override via `agents.<name>.slow_call_threshold_seconds`. Capped at `86400` (24h). Metrics: `nenya_slow_calls_total` (labels `agent`, `model`, `provider` in exposition order; plus `nenya_cb_failures_total{key}`); the resulting circuit state is visible in `/statsz`. A negative value is rejected at boot. The charge lands on the shared `agent:provider:model` circuit, so one slow caller benches that target for every key using the agent — set the threshold well above the agent's normal p95. Only the chat paths (streaming and buffered) and the buffered MCP replay path charge slow calls — the remaining passthrough endpoints record no breaker outcome. |
| `min_quota_cooldown_seconds`            | int      | `10`                                                                        | Floor (in seconds) for quota-class cooldowns. Some upstreams send sub-second `Retry-After` values on quota errors; honoring them literally produces zero-wait retry storms against the same exhausted account. Quota cooldowns below this value are raised to it. Set to a negative value to disable the floor entirely. Capped at `86400` (24h).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `injection`                             | object   | `{"enabled": false}`                                                        | Deterministic prompt-injection detector. When enabled, all message surfaces (string content, multimodal text parts, tool-call arguments) are scanned for instruction-override phrasing, role forgery (ChatML/`<system>` tags), hidden-text carriers (invisible formatting characters, instruction-bearing HTML comments), and base64/hex blobs whose decoding carries imperative intent. Detections are **sanitized**: matched spans are replaced with `[NENYA: INJECTION NEUTRALIZED]` and counted in `nenya_injection_detections_total{action,category}`. Sub-fields: `enabled` (bool, default `false`), `strict` (bool, default `false` — reject the request with `403 error_kind=injection_detected` instead of sanitizing; the payload is left pristine), `extra_patterns` (additional regexes, category `custom`), `ignore_patterns` (regex allowlist suppressing all detection on a matching surface — keep narrow: one match disables every detector for that surface). Optional two-tier escalation: `escalation` (`enabled` bool default `false`, `engine` — agent reference, `provider/model` shorthand, or inline object resolved through the engine chain, `min_score` default `1` / `max_score` default `3` — detection counts in `[min_score, max_score)` consult the classifier before the tier-1 verdict applies; at/above `max_score` acts immediately, below `min_score` passes; `max_bytes` default `8192` per-surface excerpt cap; `per_request_limit` default `1`). The classifier answers a fixed JSON contract (`{"verdict":"injection"                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           | "benign"}`) over an untrusted-content envelope of the surface excerpt; the excerpt is delimited and the system prompt instructs the classifier to ignore embedded instructions (the only LLM-reachable suppression path). A benign verdict on a TRUNCATED excerpt is treated as inconclusive (tier-1 applies — the unexamined tail could carry the payload). Malformed output, engine failure, timeout, budget exhaustion, and summarized traffic (tokens at/above the soft limit, approximated by the pre-chain token snapshot) all fall back to the deterministic verdict — a benign verdict can only clear surfaces, never act. Latency envelope: one classifier hop per budgeted surface, each bounded by the engine target timeout (default 60s) times the chain length. Outcomes counted in `nenya_injection_escalations_total{verdict}`+`nenya_injection_escalation_duration_seconds{verdict}`. Per-agent overrides: `agents.<name>.injection`supports`enabled`/`strict` only (per-agent pattern/escalation fields are rejected by config validation). Accepted limitations: per-surface scanning cannot catch payloads split across adjacent content parts; ZWNJ/ZWJ (U+200C/U+200D) are exempt from hidden-text detection (legitimate typography). |
| `spotlight`                             | object   | `{"enabled": false}`                                                        | Untrusted-content spotlighting (Microsoft spotlighting, arXiv:2403.14720). Enabled surfaces envelope Nenya-managed MCP results, memory context, and tool descriptions; `history_enabled` (defaults to `enabled`) additionally envelopes incoming role:"tool" messages — the primary defense surface for client-side MCP setups. Sub-fields: `mode` (`delimiters` default; `datamarking` character-interleaving for Nenya-managed MCP results only), `max_tool_result_bytes` (default 512KiB). `risk_tiers` (default off = blanket delimiters, byte-identical to the historical behavior) replaces blanket history enveloping with risk-tiered marking: concrete markers (instruction-override phrasing, credential shapes, transcript-forgery headers) force the **high** tier (datamarking inside the envelope — a deliberate carve-out from "never datamark history", applied only when content looks instruction-bearing); plain local output stays **low** (plain delimiters); web sources and messages over `size_threshold_bytes` (default 32KiB) are the ambiguous band, resolved by the advisory `spotlight_tier` judgment (one per request, engine inherits escalation→bouncer; `escalate_below_confidence` cascades low-confidence System One answers to the next target) and failing **closed to high** on inconclusive, failure, truncated excerpts, missing judge, or exhausted budget. Metrics: `nenya_spotlight_tiers_total{tier,source}`. Per-agent overrides: `agents.<name>.spotlight` supports `enabled`/`history_enabled` only. Note: with tiering enabled the envelope is no longer deterministic across turns (judge verdicts vary) — provider prompt-cache prefixes may shift.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `secret_resolution_timeout_seconds`     | int      | `2` (max 60)                                                                 | Time bound on each `env:`/`file:` secret-reference read (NENYA-166): a hanging source (an open FIFO with no writer) must never wedge boot, reload, or shutdown. `0`/absent = the 2s default; negative or above 60 is rejected at load. |
| `reload_drain_timeout_seconds`          | int      | `30` (max 600)                                                               | Time bound on a SIGHUP reload's wait for the replaced gateway's in-flight requests to finish before its resources close (NENYA-215): SecureMem (provider keys), MCP clients, the response cache and the quota fetcher are not torn down under live requests — the swap completes first, then the old gateway refuses new admissions (503 with `Retry-After`) and closes when its in-flight requests drain. `GET /healthz` is exempt from the refusal so orchestrator probes do not fail during a drain. On expiry the close proceeds anyway (Warn-logged with the residual count) — a stream that never ends must not pin the old gateway forever. `0`/absent = the 30s default; negative or above 600 is rejected at load. |
| `byok`                                  | object   | `{"enabled": false}`                                                        | Per-request bring-your-own-key credential overrides (NENYA-195). Sub-fields: `enabled` (bool, default `false`), `header` (default `X-Nenya-Upstream-Key`; must be a canonical HTTP header name and must not be `Authorization`). A caller presents its own upstream credential in that header; it is used only when the presented API key holds the `byok` permission (admin implicitly, others via `permissions.byok: true`) and only for providers declaring `allow_byok`. A BYOK request is narrowed to opt-in providers (none → `422`), excluded from the response cache, exempted from the shared account's exhaustion/budget/breaker gates, and writes no shared-account breaker/cooldown/session-pin/billing/quota state (and takes no part in session affinity). The credential is never logged or metric-labelled; usage is counted in `nenya_byok_requests_total{provider}`. See [SECURITY.md](SECURITY.md#bring-your-own-key-byok-nenya-195). |
| `exfil_guard`                           | object   | `{"enabled": false}`                                                        | Deterministic output-side egress control (lethal-trifecta leg 3): URL policy applied to model-produced markdown images/links and bare http(s) URLs on the response path (streaming deltas via sliding window + buffered bodies). Checks: scheme must be http/https, the host normalized (lowercase, every trailing dot, IPv6 zone cut), IP-literal hosts denied (any spelling, including the legacy integer forms `2130706433`/`0x7f000001`/`0177.0.0.1`/`127.1`; private/loopback/link-local/CGNAT/multicast/broadcast/NAT64-embedded denied even when `allow_ip_literals` is set; the `::ffff:0:0/96` translated form, 6to4 and Teredo are not covered), special-use hostnames (`localhost`, `.local`, `.internal`) denied with reason `private_host` (an `allowed_hosts` entry overrides it, and it is reported before `host_not_allowed`; an allowlist entry does *not* override the IP-literal rules), host allowlist (exact or subdomain match; empty = all public hosts), query-string length above `max_query_chars` (default `256`; `0` applies the default), Shannon entropy above 5.0 bits/char for queries ≥16 chars (data-smuggling channel), and — OPTIONAL, `dns_check` (NENYA-354, default OFF) — hostname resolution: a host that fails to resolve within `dns_check.timeout_ms` (default `1000`, capped at `5000`) is flagged `dns_unresolvable` (a fabricated host — hallucinated links can then be stripped while real content passes; verdicts memoize per host per stream with eviction on overflow so a distinct host costs one resolution (modulo overflow eviction under adversarial link-table floods, which trade 1:1 against the attacker's own spend), cheap checks run first so query-violating URLs never spend a resolution, IP literals never resolve, and ALLOWLISTED hosts are trusted and never resolved — the allowlist is an explicit legitimacy statement, often an internal name a public resolver cannot answer). By enabling `dns_check` the operator accepts: Nenya itself performs a DNS query per checked hostname (a URL encoding data in subdomains makes the RESOLUTION the exfil channel — enable only with a resolver setup you accept querying), a bounded per-unique-host stall on the response path (the timeout; worst case one per unique HOST per stream), and transient resolver failures flagging real hosts (pair with `log` before `strip`/`block`). Actions: `log` (default — metric only), `strip` (remove the link/image, `[NENYA: EXFIL LINK REMOVED]` placeholder; the whitespace-free tail of the stream is withheld until the construct completes, so a construct within the detection window (4096 runes) split across deltas is removed whole — NENYA-205), `block` (stream terminated with a structured `error_kind=exfil_blocked` SSE frame — OpenAI-shaped even on `/v1/messages` Anthropic-format streams, an accepted limitation — / buffered reply replaced with `403 error_kind=exfil_blocked`). Violations counted in `nenya_exfil_detections_total{reason,action}`. Sub-fields: `enabled` (bool), `action`, `allowed_hosts` (array of hostnames), `max_query_chars` (int), `allow_ip_literals` (bool, default `false`), `dns_check` (object: `enabled` bool default `false`, `timeout_ms` int default `1000` cap `5000`; global-only, like the host list). Accepted limitations: STREAMING tool-call argument deltas (function-arguments fragments) are not guarded (the buffered path is); bare URLs are only evaluated once TERMINATED by whitespace/delimiter in-stream (at stream end, EOF stands in for the terminator — NENYA-205); angle-bracket autolinks `[x](<url>)` over-block as `scheme` (fail-closed); URLs containing unencoded parentheses (wiki-style) are truncated at the first `)` for query checks (host checks intact); a markdown construct's inert prefix before its URL (e.g. alt-text words) may stream ahead of the strip — the URL itself is withheld whole within the detection window (NENYA-205; block still fires); a construct larger than the window never becomes fully visible and can still expose its head; on Anthropic-format streams the drained tail arrives after `content_block_stop`/`message_stop` (a late text_delta strict clients may drop). Tuning note: long/high-entropy LEGITIMATE URLs (S3 presigned links) trip query checks — raise `max_query_chars` or use `allowed_hosts` before switching to `block`. Per-agent overrides: `agents.<name>.exfil_guard` supports `enabled`/`action` only (host list, query cap, and IP policy are global-only; requires `governance.exfil_guard` to exist). |
| `judgments`                             | object   | `{}` (inert)                                                                | Advisory typed-judgment sites for the judgment layer: bounded LLM adjudications with code-owned contracts (versioned system prompt + closed verdict enum) and fail-closed parsing. Each named entry selects the engine and budgets — `engine` (agent alias, `provider/model` shorthand, or inline object; omitted = inherit the enabled injection-escalation engine, else the bouncer engine), `max_bytes` (excerpt cap; 0 = code default 8192; ≥64 when set), `timeout_seconds` (total adjudication bound; 0 = per-target timeouts), `escalate_below_confidence` (System One targets only; 0 = off — typed answers below it cascade to the next chain target), `enabled` (default `false` — the site is off even when the entry exists), `action` (for gates with reject semantics: `log` default, or `strict` — apply the deterministic fallback). The `summary_fidelity` site judges freshly generated window summaries: `insufficient` under `strict` replaces the summary with deterministic truncation for that turn (never cached); everything else fails open. The `egress_screen` site adjudicates output that already tripped a deterministic egress signal (ExfilGuard flag incl. log mode, canary hit, inbound entropy redaction, flagged MCP tool arguments) at the buffered-response and tool-args checkpoints only — streaming deltas and the MCP buffered replay are not screened. An `exfil` verdict strengthens the outcome — structured `exfil_detected` block under `strict` (one judgment per request across all checkpoints), recorded detection (`nenya_exfil_detections_total{reason="llm_screen",action="log                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     | block"}`) otherwise; it never weakens a deterministic verdict. Entries without consumers are inert; names must match `^[a-z0-9_]+$`. The advisory layer can only strengthen deterministic verdicts — operational failure always falls back to the deterministic decision. Outcomes counted in `nenya_judgments_total{judgment,verdict,engine}`, `nenya_judgment_duration_seconds{judgment}`, and `nenya_summary_gate_fallbacks_total{action}`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `tfidf_rerank`                          | object   | `{}` (inert)                                                                | Advisory TF-IDF rerank judgment (strengthen-only): borderline dropped blocks — scoring within `band` below the deterministic keep cutoff, capped by `max_blocks` and `max_bytes` — are batched into one judgment call per pruning pass (query terms + numbered excerpts); a per-block `relevant` verdict rescues the block into leftover budget in original order. TF-IDF stays tier-1 and authoritative: failures and `not_relevant` verdicts keep the deterministic pruning, and nothing is ever additionally dropped. Keys: `enabled` (default `false`), `band` (default `0.10`), `max_blocks` (default `8`), `max_bytes` (excerpt cap; 0 = judgment default; ≥64 when set), `timeout_seconds`, `engine` (omitted = inherit the enabled injection-escalation engine, else the bouncer engine). Map contracts do not support System One targets. While armed, the deterministic greedy pass reserves headroom (`budget/4`, capped by `max_bytes/3`) so rescues have room — a pass with a persistently failing engine keeps up to that reserve less content until the engine recovers. Requires a non-empty relevance query (empty queries never consult the judge). Metrics: `nenya_judgments_total{judgment="tfidf_rerank",verdict}` and `nenya_tfidf_rescues_total`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `mcp_guard`                             | object   | `{"enabled": true, "max_arg_bytes": 1048576, "url_policy": "deny_private"}` | Nenya-managed MCP tool-call argument guard (applied before every `CallTool` dispatch): JSON-schema validation against the tool's declared input schema (supported keywords: `type`, `enum`, `required`, `properties`, `items`; unknown keywords ignored; depth-capped), argument size cap, and URL destination policy for URL-shaped content in string arguments — every whitespace-separated token is checked (a URL embedded in a command line or a flag assignment is seen), any `scheme://` and the scheme-relative `//host` form are accepted, IP literals are recognized in every spelling including the legacy integer forms and IPv6 zone identifiers, and a destination-shaped bare token (IP literal, `host:port`, `host/path`, `localhost`, `.internal`/`.local`) is judged too (a standalone `8080`/`2025`/`0644` is not an address; a bare `localhost` counts only as the whole value or with a port/path). `deny_private` rejects private/loopback/link-local/CGNAT/multicast/NAT64-embedded/`.internal`/`.local` hosts (both IP families, v4-mapped IPv6 included), `log` records only, `off` disables. Per-server exceptions: `mcp_servers.<name>.allowed_hosts` (exact host or `"*.suffix"`). Rejections return a structured error result to the model, not the client.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `canary`                                | object   | `{"enabled": false}`                                                        | Egress canary-token tripwire (near-zero false positives, deterministic): a per-request random marker (`NENYA-CANARY-` + 32 hex chars, crypto/rand) is injected as an inconspicuous system-context marker AFTER the content pipeline (never counted against token budgets, never redacted/compacted), and every egress channel is watched for its exact appearance: the output stream (both wire formats), buffered response bodies, and MCP tool-call arguments. A detection means the model reproduced gateway-injected context into an egress channel — the signature of successful injection-driven exfiltration. Actions: `block` (default — stream terminated with `error_kind=exfil_detected`, buffered reply replaced with 403, tool call refused with an error result) or `log` (metric + log only; output continues, including tool calls). The block SSE frame is OpenAI-shaped even on `/v1/messages` Anthropic-format streams (accepted limitation, as for `exfil_guard`). Detections counted in `nenya_exfil_events_total{channel}` (`stream`, `buffered`, `tool_args`). Failure mode to be aware of: the tripwire fires on ANY verbatim echo of the marker, including benign ones — agents whose task is reproducing or summarizing system context (e.g. compaction/summarization agents routed through the gateway) will trip repeatedly, and the default `block` hard-fails those requests (set `log` globally, or disable — the canary surface is global-only, there is no per-agent override). Known limitations (tripwire, not a guarantee): detection is exact-substring — encoded (base64/hex) dumps of the marker evade; URL-escaped tool arguments are normalized by JSON marshaling but other encodings evade; streaming tool-call argument deltas are not watched (the buffered tool-args path is); log-mode scrubbing of the marker applies only to buffered paths (MCP replay + non-stream bodies; the live stream never scrubs) and is best-effort per frame (a token straddling delta frames is DETECTED but its fragments may remain in output); an instructed model may alter the marker before echoing.                                                                                                                                                                                                                   |
| `responses_pipeline`                    | object   | `{"enabled": true}`                                                         | Security pipeline on the `/v1/responses` passthrough (NENYA-346, default ON — the knob is a kill switch; `enabled: false` restores the raw passthrough). Request side: `POST /v1/responses` create requests get the canary marker injected into the `instructions` channel (the Responses system-context field) before dispatch, so the response-side watcher watches a token the upstream actually saw; a body that cannot carry the marker dispatches unchanged with the tripwire disarmed for that request. Response side, 2xx only (error bodies pass through unscanned — their fidelity is diagnostic): streaming bodies relay through the same guard set the chat path uses — secret/policy filter, `exfil_guard` URL policy (Responses text deltas are first-class surfaces; `function_call_arguments.delta` is excluded from the text surfaces and owned by the tool-args assembler + its guards instead), entropy redactor, and the canary watcher; a verdict suppresses the carrying frame and terminates the stream with a Responses-shaped `event: error` frame. Buffered bodies are scanned wholesale over the Responses output surfaces (message `output_text`/`refusal`, `function_call.arguments`, reasoning summary text) — strip rewrites in place (unrewritten bodies stay byte-verbatim), block replaces the reply with a structured 403; a non-JSON body gets the raw-byte canary scan only; bodies beyond the request-side body limit are refused rather than scanned unbounded. The advisory egress screen (LLM judgment) deliberately does not run on this endpoint — the deterministic defenses do. See [ARCHITECTURE.md](ARCHITECTURE.md#responses-endpoint-pipeline-nenya-346). |
| `tool_egress`                           | object   | `{"enabled": true, "action": "log"}`                                        | Tool-capability egress policy (NENYA-353, request-side lethal-trifecta complement to `exfil_guard`): when the interceptor chain marked a request sensitive (secret-pattern or entropy redactions fired) and the request declares NETWORKED tools (data-leaving capabilities: web search/fetch, HTTP tools, mail/chat relays) classified by tool NAME against globs (`*`/`?` matcher, same semantics as the per-server `tool_include`/`tool_exclude` globs), the configured action applies on the chat dispatch path (both `/v1/chat/completions` and `/v1/messages`; client-declared and injected MCP tools alike, before the token recount): `log` (default — WARN log + counter, dispatch unchanged), `strip` (networked declarations removed from `tools`; a `tool_choice` naming a removed tool is dropped, and an emptied list deletes the `tools` field together with any `tool_choice` — a choice without declarations is a guaranteed upstream 400, and the MCP injection sets `tool_choice:"auto"` on every successful injection; the names are also pruned from the injected-MCP bookkeeping so the MCP loop's execution gate refuses a model-initiated call to a stripped tool with the structured `[unavailable tool]` result — note the injected names were already advertised in the gateway-authored MCP system prompt; counted in `nenya_tool_egress_tools_stripped_total`), `block` (403 `error_kind=exfil_blocked`). Firings counted in `nenya_tool_egress_events_total{action}`. Sub-fields: `enabled` (bool, default `true` — kill switch; inert at the default action), `action`, `networked_patterns` (array of globs; empty/nil = built-in conservative defaults `web_*`, `*web_search*`, `*web_fetch*`, `fetch`, `fetch_*`, `*fetch_url*`, `search_web`, `browse*`, `browser*`, `http_request*`, `send_email*`, `send_message*`, `slack_*`, `post_to_*`; a non-empty list REPLACES the defaults entirely — extend deliberately, a glob like `fetch_*` also matches local helpers so tune before opting into `strip`). Not covered: `/v1/responses` (its pipeline does not run the interceptor chain, so it has no sensitivity signal). |
| `invisible_text`                        | object   | `{"enabled": false}`                                                        | Outbound invisible-text guard (NENYA-351, default OFF — an output-mutating guard is operator opt-in): hidden/format characters in MODEL OUTPUT are counted (`log`, default — metric only, output bytes UNCHANGED) or removed (`strip`) before the downstream consumer sees them, on every model-text surface of the streaming path and buffered bodies. Character sets: `narrow` (default) strips the zero-width/direction-format set (ZWSP/LRM/RLM, directional overrides, the word-joiner family, BOM — legitimate Persian/Indic text and emoji ZWJ sequences untouched); `extended` additionally strips the soft hyphen, ZWNJ/ZWJ, Hangul fillers, variation selectors (LEGITIMATE emoji modifiers — opt-in), and the Unicode tag block. The guard runs FIRST in the egress chain, so stripping normalizes the surfaces the secret filter, ExfilGuard, and canary watcher match against (detection-improving, never weakening). Sub-fields: `enabled` (bool), `action` (`log`|`strip`), `set` (`narrow`|`extended`). Counted in `nenya_invisible_text_total{action}` + `nenya_invisible_text_chars_total`. Global-only. |
| `pseudonym`                             | object   | `{"enabled": false}`                                                        | Reversible declared-term pseudonymization (NENYA-357, default OFF): declared terms are replaced with deterministic pseudonyms (`ORG-<hex12>`, `PER-<hex12>`, `DOM-<hex12>.invalid`, `SEC-<hex12>`, `TERM-<hex12>`) in request message text before dispatch and RESTORED to the declared terms on response text, so the model never sees the real values while the conversation stays coherent. Request side: an interceptor at priority 11 (after Tier-0 redaction, before spotlighting), strict (an operational failure aborts 503 rather than forwarding real values), patching message body text (system/user/assistant/tool content, including MCP tool results via the MCP loop's rescan subset) with ONE fused regex pass; tool-call ARGUMENTS are deliberately untouched (their restore is a later phase). Response side: the DERIVED mapping (pseudonym → declared term — a pure function of salt+terms, so nothing is persisted: restarts with the same salt restore identically) arms the egress guard's hold-back engine on the streaming path (split-across-delta pseudonyms are held whole and restored; unknown pseudonym shapes pass untouched) and walks buffered bodies first among the response defenses (after invisible-text normalization, before exfil/canary — the screens evaluate the text the client receives). CACHING (measured, C010 spike): deterministic pseudonyms are byte-stable across turns, so patched prefixes cache exactly like plaintext (100% cache-read retention turns 2–4 on the measured GLM route); ROTATING THE SALT re-keys every pseudonym AND wipes the upstream prompt cache completely (0/3712 measured) — rotation is a full re-ingest, planned, not incidental. The `salt` is KEY MATERIAL (with it, pseudonyms map back to every declared value): at least 16 characters, stable across restarts, never logged or exported. Sub-fields: `enabled` (bool), `terms` (array of `{value, kind}`; kind ∈ `company`|`person`|`domain`|`identifier`|`custom` — at least one term REQUIRED when enabled), `salt` (string, REQUIRED when enabled). Counted in `nenya_pseudonym_terms_patched_total` + `nenya_pseudonym_restored_total`. Accepted limitations: inflected variants ("Acme Corps") are counted unresolved and left verbatim; case-variant occurrences restore to the DECLARED casing (a recorded fidelity loss); response tool-call arguments keep pseudonyms (C030); a pseudonym spanning a force-floor split of a >4096-rune whitespace-free run slips through un-restored (cosmetic — the shape reaches the client, never a real value). Not covered: `/v1/responses` (its pipeline does not run the interceptor chain — declared terms dispatch raw upstream and its response text is not restored), and the raw passthroughs `/v1/embeddings`, `/proxy/*`, `/v1/audio/*`, `/v1/images/*`, `/v1/files`, `/v1/moderations`, `/v1/rerank`, `/v1/a2a`, `/v1/batches` (declared terms in those bodies reach the upstream untouched — scope them out of your declared terms or route them through a chat agent). Global-only. |
| `redaction_audit`                       | object   | `{"enabled": false}`                                                        | Tamper-evident redaction audit log (NENYA-362, default OFF): every request-side redaction event appends a hash-chained JSONL entry recording THAT it happened — `seq`, UTC timestamp, agent identity, surface (`body`|`args`|`dispatch`), replacement count — chained by SHA-256 so any edit, injection, or deletion breaks verification at the first affected line. NO content is ever recorded: the pipeline sink interface receives identities and counts only, and the file is pinned for content absence. The writer opens once at boot (a failed open aborts startup — an operator who armed the log must not silently run without it), survives SIGHUP reloads via the carried gateway field (a reload never forks the chain), TRUNCATES ONLY a torn crash tail (a valid entry always ends with its newline) and REFUSES complete-but-invalid entries — a restart never heals over tampering; run `nenya audit-verify` before restarting a suspect instance and archive the file to proceed —, and clips agent identities to 256 bytes of `[A-Za-z0-9._-]`. Write failures count `nenya_redaction_audit_entries_total{outcome="failed"}` + WARN — the request itself is never failed by the audit path, but the chain will show the gap. Verify with `nenya audit-verify [--json] <file>` (exit 1 on a broken chain, torn tail reported but non-fatal). Sub-fields: `enabled` (bool), `path` (file — REQUIRED when enabled; validation rejects an armed log with no destination). Accepted limitation: pure truncation of the file tail is undetectable without an external anchor (verify reports what exists; pair with off-host copy or the entry count for anchoring). Global-only. |
| `dispatch_verify`                       | object   | `{"enabled": false}`                                                        | Dispatch verification pass (NENYA-363, default OFF — it scans every dispatched body): a final defense-in-depth scan of the MARSHALED upstream body — after every transform — for secret patterns that survived all earlier structured stages. Patterns are the gateway's compiled secret set (the `redact_preset`/`redact_patterns` compile plus `secrets.secret_values` literals), so no new pattern configuration exists. Actions: `log` (default — `nenya_dispatch_verify_total{action="log"}` + a Warn naming only match count and pattern indices, body unchanged), `redact` (matched spans replaced with `bouncer.redaction_label` — validation rejects a label containing quotes/backslashes; a quote-spanning match that would corrupt the marshaled JSON falls back to `log` — the guard never ships invalid JSON — and each effective replacement appends a structure-only entry to the `redaction_audit` log, surface `dispatch`), or `block` (refusal with `error_kind=dispatch_blocked`, 403, BEFORE any upstream call; on the chat retry loop it is TERMINAL — the content is what is blocked, so failover cannot help — on the embeddings/systemone paths a verdict-only probe short-circuits the retry budget with the same structured 403 — while the MCP buffered loop sweeps to exhaustion with every dispatch blocked). Matched text never reaches metrics, logs, or the audit sink. The chat path logs the VERIFIED body at Debug level. Sub-fields: `enabled` (bool), `action` (`log`|`redact`|`block`). Covers every `buildUpstreamRequest` funnel path (chat, MCP re-dispatch, embeddings, responses, utility round-trips). Global-only. |
| `request_frame`                         | object   | `{"mode": "audit"}`                                                         | Request-frame field policy (NENYA-365): what happens to top-level request fields that no format path consumes (unknown fields) and to operator-forbidden known fields, evaluated at the top of the dispatch transform before any conversion. Modes: `audit` (default — the NENYA-186 behavior: unknown fields counted in `nenya_unknown_request_fields_total` + a capped Warn, body untouched), `strip` (violating fields DELETED before the conversion — the shared failover payload is restored between attempts, so a re-applied strip is idempotent), or `block` (the dispatch is refused with a terminal 400 `invalid_request` naming the offending fields — never the transform-failure fallback, and no failover: every target would refuse the same frame). `allow` lists unknown-field names exempt from the policy (operator-known passthrough fields); `deny` lists fields stripped/refused REGARDLESS of whether a format path consumes them — the privacy case is `metadata` (the client-supplied `metadata.user_id` identity channel). Validation: mode ∈ audit|strip|block; a field cannot be both allowed and denied; `model`/`messages` cannot be denied (every dispatch requires them). Violating fields Warn once per logical request (`nenya_request_frame_policy_total{action}` counts strip/block verdicts; audit mode changes nothing and keeps the NENYA-186 counter). Applies to the chat funnel; the passthrough endpoints forward their bodies unframed. Global-only. |
| `package_advisory`                      | object   | `{"enabled": false}`                                                        | Package-hallucination advisory (NENYA-366, default OFF): install instructions in MODEL OUTPUT (`pip install X`, `npm i @scope/pkg`, `cargo add X`, `go install M`, `gem install`, `dotnet add package`, `composer require`, `yarn add`/`dlx`, `pnpm add`/`dlx`) are surfaced — `nenya_package_advisory_total{ecosystem}` + a capped Warn (≤ 8 per request) naming ecosystem and package — on both the streamed and buffered output paths, deduped per request, carried across chunk boundaries by a 256-rune tail window. NEVER mutates output and NEVER blocks. HONEST BOUNDARY: offline the gateway cannot verify a package's existence — the advisory surfaces the hallucination-squatting RISK (models recommending packages an attacker may have pre-registered); pair it with downstream registry verification. SCOPE BOUNDARY: model TEXT surfaces only — the tool-call execution channel (an agent running `pip install …` through a tool) is a different walker and is UNOBSERVED. Sub-fields: `enabled` (bool). Global-only. |
| `stream_continuation.enabled`           | `*bool`  | `true`                                                                      | When `true` and an upstream SSE stream ends mid-generation (content streamed, no `finish_reason`, no `[DONE]`), Nenya re-dispatches the same target with the partial assistant message appended to the messages array, allowing the model to resume where it left off. Skipped when a tool call is in flight. Explicit `false` disables continuation (field is a tristate pointer; unset defaults to `true`).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `stream_continuation.max_attempts`      | int      | `2`                                                                         | Total continuation attempts including the original request. `2` means one continuation retry. Capped at `5`. Applies only when `stream_continuation.enabled` is `true`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `stream_continuation.same_model_only`   | `*bool`  | `true`                                                                      | Restricts continuation to the same provider/model target. Continuation currently only re-dispatches the same target (cross-model fallback resume is not implemented), so an explicit `false` opts out of continuation entirely.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `stream_continuation.include_reasoning` | bool     | `false`                                                                     | Append partial `reasoning_content` to the continuation payload so reasoning models resume with full context. Applies only to reasoning-capable models.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `ttft_include_reasoning`                | bool     | `false`                                                                     | Whether reasoning/thinking-only frames count as effective output for the **time-to-first-effective-output** measurement (NENYA-178). The clock stops at the first frame a client would render — the first OpenAI choice's content/tool-call delta, an Anthropic `content_block_delta` carrying text or tool input, or a `content_block_start` opening a tool block (`tool_use`/`server_tool_use`/`mcp_tool_use`), a Gemini candidate part bearing text/functionCall/inlineData/executableCode/codeExecutionResult/fileData — and never at a keepalive, an empty delta, a bare/empty block opening, a block close, a role-only handshake, or a usage/metadata frame. With this `true`, the first reasoning delta also stops it (measuring the true first byte of any generation); the default keeps a slow-thinking model from looking slow-to-first-token (which would de-prioritize it in latency-aware routing and charge its slow-call breaker, NENYA-153). Recorded per model+provider on the chat streaming paths only (the buffered MCP replay path, `/v1/responses` and `/proxy/*` wire no TTFT recorder, so they record none — the responses pipeline's transforming reader is guard-only, NENYA-346), exposed in `/statsz` (`latency.<model>:<provider>.median_ttft_ms` / `ttft_sample_size`) and as the `nenya_ttft_seconds` histogram. |

> **Self-loop guard.** Every engine and judgment target is an outbound HTTP
> call. Validation rejects any target whose primary URL **or any** > `format_urls` value points at the gateway's own `listen_addr` and a `/v1/*`
> or `/proxy/*` path (`config.validateSelfLoopGuard`), since such a target
> would make the gateway proxy to itself and deadlock under load. Same host on
> a different port, non-gateway paths, and third-party hosts remain allowed.

## `bouncer`

Tier-0 regex-based secret redaction runs on every request, before any other pipeline step. Includes configurable engine for privacy filtering and optional Shannon entropy detection for unknown high-entropy tokens.

**Cache impact.** Tier-0 regex redaction is deterministic per message, so it does not churn the prefix. Engine summarization, by contrast, rewrites the oversized message. It still pays when the goal is PII/secret redaction or rescuing a giant dump that would otherwise exceed the context limit; if the only benefit is token/latency cost on a cache-rich provider, raising `context.soft_limit_tokens` can be cheaper. See the [context-management decision guide](#context-management-decision-guide).

| Field                  | Type             | Default       | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| ---------------------- | ---------------- | ------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `enabled`              | bool             | `true`        | Enable/disable the filter. Defaults to `true` if `redact_patterns` are provided but field omitted.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `redact_patterns`      | []string         | (10 built-in) | Custom regex patterns. Replaces built-in patterns if set. Built-in patterns match: AWS keys, GitHub tokens, Google OAuth, sk- API keys, PEM private keys, AWS credential file lines, password/key assignments, Docker tokens, SendGrid keys, JWTs.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `redact_preset`        | string           | (empty)       | Shorthand selecting a built-in pattern set when `redact_patterns` is unset: `credentials` (the 10 built-in patterns above), `pii` (email, SSN, card-shaped digits, phone), `financial` (checksum-validated: Luhn-gated card numbers, mod-97-gated IBANs — contiguous or single-space separated, case-insensitive, check-digit-gated CPF/CNPJ), or `pii-regional` (NENYA-355: checksum-gated national identifiers — Aadhaar gated by Verhoeff, the Chinese resident identity card gated by ISO 7064 MOD 11-2, the Japanese My Number gated by MOD 11 weights; 12-digit numbers are checked against every validator in the pack, so a benign order number must fail ALL of them before it is treated as benign). Checksum gates keep false positives out — e.g. an arbitrary 16-digit order number is not redacted, a Luhn-valid card is; uniform dummy sequences (`0000...`, `111.111.111-11`) are rejected. SWIFT/BIC codes are deliberately excluded (public bank-branch identifiers, high false-positive risk on uppercase tokens). Accepted Tier-0 limitation: patterns are word-boundary anchored, so identifiers embedded inside adjacent word characters (`x4111111111111111`) are not matched. A custom `redact_patterns` list always takes precedence; an unknown preset name logs a warning and falls back to `credentials`. Tool-call ARGUMENTS strings (JSON-encoded documents in the request history) are redacted JSON-aware since NENYA-348: the escape-decoded text is matched and the original escape span is replaced with the label, so `--password=\"hunter2secret\"` and `password=\u0022...\u0022` shapes are caught while the document's structure and key order stay byte-identical outside the replaced spans; every match is split into its maximal in-literal runs and each run is redacted independently — a pattern whose quoting spans JSON structure (e.g. an escaped quote aligning with the literal's structural terminator, or a `key":"value` shape) redacts each literal fragment it touched (for the natural shapes, the whole secret) and no replacement ever touches structural bytes; a rewrite that breaks JSON validity anyway (e.g. a custom label carrying a quote) neutralizes the arguments wholesale (existing guard). Tool-RESULT content remains flat (documented boundary — the redaction-variants corpus pins the args surface explicitly). Since NENYA-349 EVERY redacted surface also runs the confusable candidate pass: text carrying invisible separators (zero-width spaces/joiners/direction marks/BOM), fullwidth forms, NBSP/ideographic spaces, or typographic dashes is matched in normalized-candidate form (invisibles skipped, foldables mapped to ASCII — checksum validators judge the folded digits, so a non-Luhn NBSP-separated number stays untouched) and each match is replaced at its original span including the evasion characters; confusable-free text pays only a fast-path rune scan. |
| `redaction_label`      | string           | `[REDACTED]`  | Replacement string for matched secrets                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `redact_output`        | bool             | `false`       | Enable stream output filtering (secret redaction and execution policy blocking on responses)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `redact_output_window` | int              | `4096`        | Sliding window size (in chars) for cross-chunk pattern matching in output streams                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `fail_open`            | bool             | `true`        | When the engine (Ollama/cloud) is unreachable, skip summarization and forward the original payload (fail-open). If `false`, a failed/empty engine summarization REJECTS the request with 403 `error_kind=bouncer_error` — oversized content must not reach upstream unsummarized. The same fail-closed contract rejects oversized payloads whose last message carries only rich (content-array/multipart) content, which summarization cannot process (missing/null/empty-string content still skips). With `fail_open=false` and no engine configured, the interceptor stays registered and every oversized request with summarizable (string) last-message content is rejected; a warning is logged at startup.                                                                                                                                                                                                                                                        |
| `entropy_enabled`      | bool             | `false`       | Enable Shannon entropy-based secret detection. Catches high-entropy tokens that don't match regex patterns (JWTs, opaque API keys, base64 credentials).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `entropy_threshold`    | float64          | `4.5`         | Shannon entropy threshold in bits/character. Tokens above this value are redacted. English text: ~3.5, hex secrets: ~4.0, base64 tokens: ~5.5, random API keys: ~4.5-5.5.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `entropy_min_token`    | int              | `20`          | Minimum token length (in characters) to evaluate for entropy. Shorter tokens are skipped to reduce false positives.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `engine`               | string or object | (see below)   | Agent name reference or inline engine configuration                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |

### Engine Configuration (`engine`)

Both `bouncer.engine` and `window.engine` support two forms:

#### Form 1: Agent Reference (string)

References a named agent by name. The agent's model list becomes the engine's fallback chain. The agent's `system_prompt` / `system_prompt_file` are used as defaults (overridable by inline fields on the `EngineRef`).

```json
{
  "bouncer": {
    "engine": "summarizer"
  }
}
```

The agent `"summarizer"` must exist in the `agents` section with at least one model.

#### Form 2: Inline Configuration (object)

Directly specifies the engine model, identical to the previous `EngineConfig` format:

```json
{
  "bouncer": {
    "engine": {
      "provider": "ollama",
      "model": "qwen2.5-coder:7b",
      "timeout_seconds": 600
    }
  }
}
```

#### Engine Fields

| Field                | Type   | Default              | Description                                                                                                                               |
| -------------------- | ------ | -------------------- | ----------------------------------------------------------------------------------------------------------------------------------------- |
| `provider`           | string | `"ollama"`           | Provider name from the `providers` registry (inline mode only)                                                                            |
| `model`              | string | `"qwen2.5-coder:7b"` | Model identifier (inline mode only)                                                                                                       |
| `system_prompt`      | string | `""`                 | Inline system prompt. Highest priority.                                                                                                   |
| `system_prompt_file` | string | `""`                 | Path to system prompt file. Falls back to built-in prompt if empty.                                                                       |
| `timeout_seconds`    | int    | `60`                 | Timeout for individual engine API calls. Falls back to the provider's `timeout_seconds` if not explicitly set, then to hard default `60`. |

**Prompt priority**: `system_prompt` (inline) > `system_prompt_file` > agent's `system_prompt` > built-in default.

**Note**: `system_prompt_file` supports `%d` placeholder for window summarization (replaced with active message count).

#### Agent-as-Engine: Fallback Chain

When an agent reference is used, the engine inherits the agent's full model list as a fallback chain. If the primary model fails, the next model in the list is tried automatically. This provides resilience for engine calls (e.g., Ollama down → fall back to a cloud provider).

```json
{
  "agents": {
    "summarizer": {
      "strategy": "fallback",
      "system_prompt": "You are a privacy filter...",
      "models": [
        { "provider": "ollama", "model": "qwen2.5-coder:7b" },
        { "provider": "deepseek", "model": "deepseek-chat" }
      ]
    }
  },
  "bouncer": {
    "engine": "summarizer"
  },
  "window": {
    "engine": "summarizer"
  }
}
```

**Structured logging**: Engine calls log the `caller` (`bouncer` or `window`), `agent` name (or `inline`), `provider`, `model`, and `attempt`/`total` for observability.

## `prefix_cache`

Optimizations to improve upstream provider prefix cache hit rates by stabilizing the prompt structure.

| Field                      | Type   | Default             | Description                                                                                                                                                                                                       |
| -------------------------- | ------ | ------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`                  | bool   | `true` (auto)       | Master toggle. Auto-enabled when any sub-field is explicitly set to `true`.                                                                                                                                       |
| `cache_mode`               | string | `"explicit"`        | Breakpoint strategy: `"explicit"` (block-level `cache_control` markers) or `"automatic"` (single top-level `cache_control`; forces `cache_system`/`cache_tools`/`cache_messages` to `false`).                     |
| `pin_system_first`         | bool   | `true`              | Reorder all `system` role messages to the top of the messages array                                                                                                                                               |
| `stable_tools`             | bool   | `true`              | Sort `tools[]` array by `function.name` for deterministic ordering                                                                                                                                                |
| `cache_system`             | bool   | `true`              | Enable Anthropic `cache_control` marker on the system block (overridden by `cache_mode: automatic`)                                                                                                               |
| `cache_tools`              | bool   | `true`              | Enable `cache_control` marker on the tools block (overridden by `cache_mode: automatic`)                                                                                                                          |
| `cache_messages`           | bool   | `true`              | Enable `cache_control` marker on the messages block (overridden by `cache_mode: automatic`)                                                                                                                       |
| `cache_control_ttl`        | string | `"ephemeral"`       | Default TTL for all breakpoints. Allowed: `"ephemeral"` (5m) or `"1h"`.                                                                                                                                           |
| `cache_system_ttl`         | string | `cache_control_ttl` | Per-breakpoint TTL override for the system block (`"ephemeral"` or `"1h"`)                                                                                                                                        |
| `cache_tools_ttl`          | string | `cache_control_ttl` | Per-breakpoint TTL override for the tools block (`"ephemeral"` or `"1h"`)                                                                                                                                         |
| `cache_messages_ttl`       | string | `cache_control_ttl` | Per-breakpoint TTL override for the messages block (`"ephemeral"` or `"1h"`)                                                                                                                                      |
| `openai_breakpoint`        | bool   | `true`              | Inject `prompt_cache_breakpoint` for GPT-5.6+/GPT-5.7 models                                                                                                                                                      |
| `openai_mode`              | string | `"implicit"`        | GPT-5.6+ breakpoint mode: `"implicit"` (block breakpoint only) or `"explicit"` (adds top-level `prompt_cache_options`)                                                                                            |

**TTL ordering rule**: TTLs must appear in non-increasing order (longer TTLs before shorter). A global `cache_control_ttl` of `"1h"` with any per-breakpoint TTL of `"ephemeral"` is rejected.

## `compaction`

Text compaction applied to all message content (both string and multi-part content arrays).

| Field                      | Type   | Default       | Description                                                                                                                                                                                                                                                                                                                                                                             |
| -------------------------- | ------ | ------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`                  | bool   | `true` (auto) | Master toggle. Auto-enabled when any sub-field is explicitly set to `true`.                                                                                                                                                                                                                                                                                                             |
| `normalize_line_endings`   | bool   | `true`        | Convert CRLF to LF                                                                                                                                                                                                                                                                                                                                                                      |
| `trim_trailing_whitespace` | bool   | `true`        | Remove trailing spaces/tabs from each line                                                                                                                                                                                                                                                                                                                                              |
| `collapse_blank_lines`     | bool   | `true`        | Collapse runs of 3+ blank lines to max 2                                                                                                                                                                                                                                                                                                                                                |
| `compaction_preset`        | string | `""`          | Compaction preset: `"aggressive"` (all features), `"balanced"` (whitespace + JSON minify), or `"minimal"` (disabled). Individual fields override preset values. `balanced` is byte-stable across turns; `aggressive` additionally enables history-relative pruning (`prune_stale_tools`/`prune_thoughts`, bounded by `mutation_window`), so prefer `balanced` for cache-rich providers. |
| `json_minify`              | bool   | `true`        | Minify the final JSON body with `json.Compact`                                                                                                                                                                                                                                                                                                                                          |
| `prune_stale_tools`        | bool   | `false`       | Compact old assistant+tool response pairs into summary placeholders                                                                                                                                                                                                                                                                                                                     |
| `tool_protection_window`   | int    | `4`           | Number of most recent messages to protect from tool call pruning                                                                                                                                                                                                                                                                                                                        |
| `mutation_window`          | int    | `64`          | Number of most recent messages eligible for history mutations (tool and thought pruning). Older messages are left byte-identical so the upstream prompt-cache prefix survives across turns.                                                                                                                                                                                             |
| `prune_thoughts`           | bool   | `false`       | Strip reasoning blocks from assistant messages to save context tokens                                                                                                                                                                                                                                                                                                                   |

Compaction runs after redaction, before engine interception. JSON minify runs at the very end of the pipeline.

**Cache impact.** Whitespace/JSON normalization is idempotent: the same message compacts to the same bytes every turn, so it preserves the prefix. History-relative pruning (`prune_stale_tools`/`prune_thoughts`) mutates older messages and can invalidate the prefix — though Phase 013 bounds it to the last `mutation_window` messages, so the stable prefix survives. See the [context-management decision guide](#context-management-decision-guide).

### Stale Tool Call Pruning

When `prune_stale_tools` is enabled, the gateway scans the messages array backwards (from newest to oldest) for completed tool execution pairs: an `assistant` message containing `tool_calls`, immediately followed by one or more `tool` messages with the results. When such a pair is found outside the protection window, both the assistant message and its tool responses are replaced with a single summary message:

```
[System] Tool 'tool_name' was executed previously. Result compacted to save context window.
```

The tool name is extracted from the first tool call's `function.name` field. If unavailable, the `tool_call_id` is used as a fallback.

**Protection window**: The last `tool_protection_window` messages (default: 4) are never modified, preserving the LLM's immediate reasoning context including the most recent tool calls.

**Mutation window**: Pruning only considers the last `mutation_window` messages (default: 64), excluding the newest `tool_protection_window` protected messages. Tool exchanges older than that are left byte-identical, so the stable prefix — and the upstream prompt-cache prefix — survives as the conversation grows. A `mutation_window` no larger than `tool_protection_window` guarantees no pruning; in general pruning is data-dependent, because a pair only compacts when the pair and all of its tool results fit inside the eligible window `[n - mutation_window, n - tool_protection_window)`.

**Safety**: Orphaned tool calls (assistant with `tool_calls` but missing corresponding `tool` response, e.g., due to stream interruption) are left untouched. The pruning is skipped entirely for IDE clients.

### Thought Pruning

When `prune_thoughts` is enabled, the gateway strips reasoning blocks from `assistant` messages within the last `mutation_window` messages (default: 64). Older assistant messages are left byte-identical so the prompt-cache prefix survives. This targets `<think.../think>` tags used by reasoning models (DeepSeek, OpenRouter, Groq, Gemini):

**Text tag pruning:** Inside the `content` string, the gateway looks for the `<think` opening tag and `</think` closing tag. When found:

- Both tags and everything between them are removed.
- The removed block is replaced with `[Reasoning pruned by gateway]`.
- If the opening tag exists but the closing tag is missing (stream interruption), everything from `<think` to the end of the string is replaced.
- Multiple reasoning blocks in a single message are all pruned.

The structured `reasoning_content` field is **not** stripped by thought pruning. It is preserved in the shared pipeline and stripped per-target during request sanitization — only for providers that do not support reasoning.

Uses `strings.Index` (not regex) for zero-allocation scanning of large payloads.

## `window`

Sliding window conversation compaction for long conversations. When the estimated token count exceeds `max_context * trigger_ratio`, older messages are summarized (or truncated) and replaced with a single system summary message.

**Cache impact.** `summarize` and `tfidf` both replace the older history region with a compacted head. Both heads are cached by conversation lineage, so the compacted prefix stays byte-identical as the history grows by appends and only regenerates once growth passes `summary_regen_ratio` (NENYA-24 for summaries; the `tfidf` head additionally invalidates when a message's content inside the frozen prefix changes). The first application still rewrites the head, and each regeneration churns it again; for cache-rich or 1M-context agents leave `enabled: false` and let the provider cache (or [`cache_aware`](#agents)) do the work. When a window is required, `truncate`/`tfidf` rewrite less than `summarize`. See the [context-management decision guide](#context-management-decision-guide).

| Field                 | Type             | Default       | Description                                                                                                                                         |
| --------------------- | ---------------- | ------------- | --------------------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`             | bool             | `false`       | Master toggle (off by default)                                                                                                                      |
| `mode`                | string           | `"summarize"` | `"summarize"` (engine), `"truncate"` (hard cut), or `"tfidf"` (relevance-scored, zero network calls)                                                |
| `active_messages`     | int              | `6`           | Number of recent messages to preserve unchanged                                                                                                     |
| `trigger_ratio`       | float            | `0.8`         | Trigger when tokens exceed `max_context * ratio` (0.0-1.0)                                                                                          |
| `summary_max_runes`   | int              | `4000`        | Maximum length of the generated summary                                                                                                             |
| `max_context`         | int              | `128000`      | Context window size. Overridden by agent model `max_context` when routing through agents.                                                           |
| `engine`              | string or object | (see below)   | Agent name reference or inline engine configuration for window summarization                                                                        |
| `summary_regen_ratio` | float            | `0.25`        | Hysteresis for cached heads (`summarize` and the `tfidf` head): reuse the head and append the delta verbatim until the history grows by this ratio. |
| `summary_cache_size`  | int              | `512`         | Maximum conversation lineages cached per head cache.                                                                                                |

## Context-management decision guide

Every history-mutating stage — TF-IDF truncation, window compaction, tool/thought pruning, and bouncer summarization — rewrites message content. On a provider with prompt-prefix caching, a rewrite can invalidate the cached prefix from the mutation point onward. A cached read reuses a previously billed prefix, so its price is far below the miss price. DeepSeek declares it in the static registry (off-peak Flash ≈1/50, Pro ≈1/30 of the miss rate; at peak the ratio is ≈1/100 / ≈1/60 because the miss rate doubles while the cached rate is fixed), and it is the only provider whose cache discount the static registry models — others need a `PricingOverride.CachedInputCostPer1M` entry in `config/registry.go` before their discount appears in `/statsz` cost. A rewrite that saves a few thousand tokens but drops a 100k-token cached prefix is usually net-negative. Token savings and cache savings pull in opposite directions; choose per provider class.

### Provider-class decision matrix

| Scenario                                                                   | `tfidf_query_source` | `compaction_preset` | `window`                                | `soft_limit_tokens` / bouncer          | `sticky_provider` | `cache_aware` |
| -------------------------------------------------------------------------- | -------------------- | ------------------- | --------------------------------------- | -------------------------------------- | ----------------- | ------------- |
| **Cache-rich + large context** (deepseek-flash, Claude 1h TTL, 1M agents)  | `self` (or unset)    | `balanced`          | `false` (default; `auto` also skips it) | leave auto unless PII/oversize demands | `lenient`         | `auto`        |
| **Cache-poor + small context** (aggregator/free tiers, small local models) | `prior_messages`     | `aggressive`        | `summarize` or `tfidf`                  | lower to summarize early               | `off`             | `off`         |
| **Mixed chain** (cache-rich and cache-poor targets in one agent)           | `self`               | `balanced`          | `false`                                 | leave auto                             | `lenient`         | `off`/`force` |

`cache_aware: auto` keys on the resolved **primary** target (see [`agents`](#agents)); in a mixed chain prefer `off`/`force` so the skip decision matches the target that actually serves.

### Cost of misconfiguration

A history rewrite invalidates the provider cache from the mutation point to the end of the prompt. At these hit-vs-miss discounts, the token savings from a mid-history compaction can cost more than they save. Before enabling aggressive history mutation on a cache-rich provider:

- Watch the derived `cache_hit_ratio` per model on `/statsz` (numerator/denominator from `nenya_cache_read_tokens_total`, `nenya_cache_miss_tokens_total`, and `nenya_cache_creation_tokens_total`). The ratio is diagnostic only for providers that report misses/creation (DeepSeek, Anthropic); OpenAI-style hit-only usage reads `1.0` regardless, so compare the raw token counters there.
- If the hit ratio falls after enabling a rewrite stage, that stage is paying more cache than it saves.
- The per-agent [`cache_aware`](#agents) policy (`auto`) skips the history-wide window compaction and the tail TF-IDF prune while the payload fits the hard limit, leaving the cached prefix intact.

### Recommended config (deepseek-flash, 1M context)

```json
{
  "context": {
    "hard_limit_tokens": 600000,
    "tfidf_query_source": "self"
  },
  "compaction": {
    "compaction_preset": "balanced"
  },
  "window": {
    "enabled": false
  },
  "prefix_cache": {
    "enabled": true,
    "pin_system_first": true,
    "stable_tools": true
  },
  "agents": {
    "deepseek-1m": {
      "strategy": "fallback",
      "sticky_provider": "lenient",
      "cache_aware": "auto",
      "models": ["deepseek-flash"]
    }
  }
}
```

`hard_limit_tokens: 600000` keeps proactive trimming well inside the 1M window; `window: false` avoids rewriting history; `balanced` compaction is byte-stable across turns; `sticky_provider: lenient` keeps failover on the warm provider; `cache_aware: auto` skips history-wide rewrites entirely while the payload fits. A matching scenario file lives at [`examples/cache-aware-deepseek.config.json`](../examples/cache-aware-deepseek.config.json).

## `response_cache`

In-memory LRU cache for deterministic response caching. Responses are cached by fingerprint of the Bearer token plus a SHA-256 of the request payload (per-key isolation, NENYA-189 — see [CACHING.md](CACHING.md)). On cache hit, the stored SSE stream is replayed to the client with `X-Nenya-Cache-Status: HIT` header.

| Field                  | Type   | Default                         | Description                                       |
| ---------------------- | ------ | ------------------------------- | ------------------------------------------------- |
| `enabled`              | bool   | `false`                         | Master toggle (off by default)                    |
| `max_entries`          | int    | `512`                           | Maximum number of cached responses (LRU eviction) |
| `max_entry_bytes`      | int    | `1048576` (1 MB)                | Maximum size per cached response                  |
| `ttl_seconds`          | int    | `3600` (1 hour)                 | Time-to-live for cached entries                   |
| `evict_every_seconds`  | int    | `300` (5 minutes)               | Background eviction sweep interval                |
| `force_refresh_header` | string | `"x-nenya-cache-force-refresh"` | HTTP header name that bypasses cache when present |

**Cache key**: `"auth:" + hex(sha256(bearer token)) + ":" + hex(sha256(canonical fields))` (or `"p:" + hex(sha256(canonical fields))` without auth) computed from `model`, `messages`, `temperature`, `top_p`, `max_tokens`, `tools`, `tool_choice`, `response_format`, `stop`, `stream`. The semantic index is partitioned per bearer token and per model — cross-key semantic hits are misses by design.

**Bypass**: Send any non-empty value for the configured `force_refresh_header` to force a cache miss.

## `agents`

Named agent definitions with model fallback chains and optional system prompts. When a request specifies `model: "<agent_name>"`, the gateway routes through the agent's model list.

### Model Shorthand

Models listed in the built-in **Model Registry** can be specified as plain strings. Provider and `max_context` are resolved automatically:

```json
{
  "agents": {
    "build": {
      "strategy": "fallback",
      "models": ["gemini-2.5-flash", "deepseek-reasoner"]
    }
  }
}
```

#### Model Object Notation

For custom or local models (not in the registry), or to override registry defaults, use full objects:

```json
{
  "agents": {
    "build": {
      "strategy": "fallback",
      "models": [
        "gemini-2.5-flash",
        {
          "provider": "ollama",
          "model": "qwen2.5-coder:7b",
          "max_context": 32000,
          "url": "http://localhost:11434/v1/chat/completions"
        },
        {
          "provider": "zen",
          "model": "claude-opus-4-7",
          "format": "anthropic",
          "max_context": 200000
        },
        {
          "provider": "openai",
          "model": "gpt-6-luna",
          "format": "openai-responses",
          "reasoning_effort": "medium",
          "max_context": 272000
        }
      ]
    }
  }
}
```

Both styles can be mixed in the same `models` array.

#### Model Selector Syntax

Model entries support flexible selectors that expand at runtime against the discovery catalog. You can select models by provider name, model name, or regex patterns — in any combination:

```json
{
  "agents": {
    "all-deepseek": {
      "models": [{ "provider": "deepseek" }]
    },
    "all-gemini-flash": {
      "models": [{ "provider": "gemini", "model_rgx": ".*flash.*" }]
    },
    "all-gpt4": {
      "models": [{ "model_rgx": "^gpt-4.*$" }]
    }
  }
}
```

**Selector rules:**

| Fields set                        | Behavior                                                              |
| --------------------------------- | --------------------------------------------------------------------- |
| `provider` only                   | All discovered models from that provider                              |
| `model` only                      | All providers offering that exact model (deferred provider expansion) |
| `provider` + `model`              | Static entry, pinned to exactly one provider+model                    |
| `provider` + `model_rgx`          | All models matching the regex from that provider                      |
| `provider_rgx` only               | All models from providers matching the regex                          |
| `model_rgx` only                  | All models matching the regex across all providers                    |
| `provider_rgx` + `model_rgx`      | All catalog entries matching both regexes                             |
| String shorthand (`"model-name"`) | Deferred provider expansion — all providers offering the model        |

Static fields (`provider`, `model`) act as exact filters. Regex fields (`provider_rgx`, `model_rgx`) act as pattern matchers. When both are set on the same dimension (e.g., `provider` + `provider_rgx`), both must match (AND logic).

#### Regex Patterns

Model entries can use regex patterns to dynamically match against the discovery catalog. This enables auto-updating agent model lists when new models appear at providers without manual config changes.

```json
{
  "agents": {
    "all-flash": {
      "strategy": "round-robin",
      "models": [
        { "provider_rgx": "^gemini$", "model_rgx": "^gemini-2\\.5-flash" },
        { "provider": "anthropic", "model_rgx": "^claude-3\\.5-sonnet" }
      ]
    },
    "mixed": {
      "strategy": "fallback",
      "models": [
        "claude-sonnet-4-20250514",
        { "provider_rgx": "^deepseek$", "model": "deepseek-chat" }
      ]
    }
  }
}
```

**Precedence rules:**

- `provider` only — expands to all models from that provider (catalog first, then ModelRegistry fallback)
- `model` only — expands to all providers offering that exact model (deferred provider expansion)
- `provider` + `model` — static entry, used as-is
- `provider` + `model_rgx` — static provider, regex model from that provider's catalog
- `provider_rgx` + `model` — regex provider match, static model name
- `provider_rgx` + `model_rgx` — full regex, expands to all matching catalog entries
- `provider_rgx` only — all models from providers matching the regex
- `model_rgx` only — all models matching the regex across all providers

Static fields always win over regex when both are present on the same key. When both static and regex are set on the same dimension (e.g., `provider` + `provider_rgx`), both conditions must be satisfied (AND logic).

> **Note:** If both static and regex fields are set on the same entry (e.g., both `provider` and `provider_rgx`), a warning is logged at startup. The dynamic field takes precedence — but the config is likely a mistake.

**Resolution:**

1. For each model entry with `provider_rgx` or `model_rgx`, expand against the discovery catalog
2. Static entries (no regex) pass through unchanged
3. Results are cached per-agent keyed on catalog timestamp and regex hash
4. If discovery catalog is unavailable, static entries are used as-is

| Field                        | Type    | Default         | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| ---------------------------- | ------- | --------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `strategy`                   | string  | `"round-robin"` | Routing across the model chain: `"round-robin"` (rotate per request), `"fallback"` (always start at index 0), or `"sticky"` (pin sessions to a provider/model for prefix-cache warmth). See [Agent Routing Strategies](ROUTING.md#agent-routing-strategies).                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `sticky_session_ttl_seconds` | int     | `3600`          | Idle timeout (max `86400`) for session pins. Validated for **every** strategy (NENYA-196): `fallback`/`round-robin` agents still use the pin for credential-only affinity, so the TTL applies to them too. Enforced at boot, on `-validate`, and on SIGHUP reload. Non-positive falls back to the default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `sticky_provider`            | string  | `off`           | Cache-affinity failover policy for the agent's target sweep: `off` fails over freely; `lenient` fails over only on a 5xx status, a target whose circuit was open, or a context-limit summarization retry; `strict` never fails over to another target (same-target repeats run only at the final sweep index, so a duplicate same-target entry at a non-final index is refused). Repeated provider+model entries in `models` remain the manual per-provider retry mechanism in every mode when they occupy the final index. For cache-rich chains (deepseek/anthropic), `lenient` keeps a failed request on the warm provider instead of failing over to a cache-cold one and losing the cached prefix. **Pin hold (NENYA-202 follow-up):** for a session-pinned agent that resolves `cache_aware`, a TRANSIENT bench of the pinned target (breaker-open Cooling entry, or a model lock) no longer migrates the pin — the fallback serves the turn and the session snaps back to the warm target when the bench lifts (the old unconditional promotion converted a 60s cooldown into a TTL-length migration off the warm target). Exhaustion, credential drops, and config removal still migrate; the idle TTL bounds the hold. |
| `cache_aware`                | string  | `off`           | Prefix-preserving dispatch: `off` runs the full content pipeline; `auto` skips the history-wide window compaction and the tail TF-IDF prune when the resolved primary provider caches prompt prefixes automatically (built-in deepseek, anthropic, openai) and the payload fits the hard limit; `force` skips them regardless of provider capability. Security interceptors (redact/spotlight/injection/entropy) always run. `auto` keys on the provider name (renamed/custom cache-rich providers should use `force`), and gating uses the primary target (agents mixing provider classes should use a stable strategy). Per-agent automatic breakpoint anchoring for clients that send no marks: `agents.<name>.auto_cache_breakpoints` (see docs/CACHING.md).                                                                               |
| `auto_cache_breakpoints`     | bool    | `false`         | Opt-in automatic Anthropic prompt-cache anchoring (NENYA-185): when the client sent **no** `cache_control` mark anywhere (a deep scan covers system blocks, message content blocks, tools, and the `extra_body`/`extra_content` escape hatches) and the request has prior history, the gateway injects its own breakpoints at the stable prefix — the end of the leading system run and the last stable history message — so a cooperating client is not required. Stands down (with telemetry) on any client mark, on one-shot requests (no stable anchor), when `prefix_cache.enabled` is false, and when the content pipeline window-compacted the history (the compacted head is a gateway-produced region, not a client-stable prefix). Requires the target to be Anthropic-format. Outcomes: `nenya_auto_cache_breakpoints_total{outcome}` (`injected`, `skipped_client_marks`, `skipped_one_shot`, `skipped_windowed`, `skipped_disabled`). An Anthropic-ingress client's block-level marks survive the reverse conversion as message-level `cache_control` (the flattening cannot keep the position; the presence is hoisted so the stand-down scan stays honest — NENYA-207). The gateway's own message breakpoint anchors the last CLIENT-STABLE message ahead of the canary trailer; the trailer matcher is SHAPE-based (`[internal-ref] <marker>` in string or block content) and therefore forge-tolerant by design: a client forging the shape only shifts the anchor one message earlier (its content is client-stable), and the canary still ships unmarked. |
| `cooldown_seconds`           | int     | `60`            | Seconds to skip a model after a retryable error                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `slow_call_threshold_seconds` | `*int`  | inherited       | Slow-call circuit breaking for this agent (NENYA-153): overrides `governance.slow_call_threshold_seconds`. Absent inherits the global value; `0` disables it for this agent. A negative value is rejected at boot; values above `86400` (24h) are rejected too                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `failure_threshold`          | int     | `5`             | Circuit breaker: consecutive failures before tripping to Open state. Per agent (NENYA-204): resolved per circuit key (`agent:provider:model`); `0`/omitted inherits the default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `success_threshold`          | int     | `1`             | Circuit breaker: consecutive successes in HalfOpen to recover to Closed state. Per agent (NENYA-204): resolved per circuit key; `0`/omitted inherits the default.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `max_retries`                | int     | `0`             | Retry budget per request (0 = governance `max_retry_attempts`, default `3`). `N` permits `N` retries beyond the initial attempt, applied uniformly to error retries and same-target repeats. When a retryable failure has no later dispatchable target, the same target is re-attempted instead of exhausting; with a later target available the forward sweep still prefers failover.                                                                                                                                                                                                                                                                                                                  |
| `system_prompt`              | string  | `""`            | Inline system prompt injected as the first message (only if no existing system message, unless `force_system_prompt` is true).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `system_prompt_file`         | string  | `""`            | Path to system prompt file. Lower priority than `system_prompt`.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                        |
| `force_system_prompt`        | bool    | `false`         | If true, always inject the agent's system prompt as the first message, even if the request already contains a system message. The client's system message is preserved after the forced prompt.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `mcp`                        | object  | (none)          | Optional Model Context Protocol server integration. See [MCP Integration](MCP_INTEGRATION.md) for details.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `models`                     | array   | (required)      | List of model entries (strings or objects) to try in order. Strings are looked up from the model registry. Objects can be static (`provider`+`model`) or dynamic (`provider_rgx`/`model_rgx` for catalog expansion).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `budget_limit_usd`           | float64 | `0` (disabled)  | Per-agent cumulative budget limit in USD. 0 = no limit. Logged but not yet enforced.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    |
| `cache_salt`                 | string  | `""`            | Tenant isolation salt injected as `cache_salt` for vLLM/OpenAI-compatible providers. Used when the API key has no `cache_salt`. Max 64 characters (validation applied).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |

Each model entry (object form):

| Field                   | Type     | Description                                                                                                                                                                                                                                                                                                                     |
| ----------------------- | -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `provider`              | string   | Provider name (must match a key in `providers` or a built-in). If set without `model`, expands to all models from that provider.                                                                                                                                                                                                |
| `model`                 | string   | Model identifier sent to the upstream API. If set without `provider`, expands to all providers offering this model (deferred provider expansion).                                                                                                                                                                               |
| `format`                | string   | (optional) Override wire format for this model. `"openai"` (default), `"anthropic"` (full request body + SSE response conversion to Anthropic Messages API), `"gemini"` (URL routing only; body/SSE conversion handled by Gemini provider adapter), `"openai-responses"` (NENYA-337: the request converts to an OpenAI **Responses API** create request and dispatches to the provider's `format_urls` entry — `https://api.openai.com/v1/responses` on the built-in `openai` provider; the Responses reply converts back to the client's shape, streaming or buffered). Use it for models that reject function tools + `reasoning_effort` on `/v1/chat/completions` (e.g. gpt-6-luna, gpt-6.2-sol): the agent keeps `reasoning_effort` and tools — the effort rides as `reasoning:{effort}` and tool definitions are flattened to the Responses shape, with chat-only parameters (`stop`, `logprobs`, penalties, `n`, …) dropped and surfaced on `X-Nenya-Dropped-Content`/logs. When set, takes precedence over catalog and static registry resolution.     |
| `provider_rgx`          | string   | Regex pattern to match provider names from the discovery catalog. Expands to all models from matching providers.                                                                                                                                                                                                                |
| `model_rgx`             | string   | Regex pattern to match model names from the discovery catalog. Expands to all models matching the pattern.                                                                                                                                                                                                                      |
| `url`                   | string   | (optional) Override provider URL for this specific model                                                                                                                                                                                                                                                                        |
| `max_context`           | int      | Context window size for token budgeting and window compaction                                                                                                                                                                                                                                                                   |
| `max_output`            | int      | Maximum output tokens for this model                                                                                                                                                                                                                                                                                            |
| `required_capabilities` | []string | (optional) Required model capabilities. Models without matching capabilities are skipped. Values: `"vision"`, `"tool_calls"`, `"reasoning"`, `"content_arrays"`, `"stream_options"`, `"auto_tool_choice"`. Capabilities are determined from provider API responses, static registry entries, or heuristic model name inference. |

**String shorthand**: If the entry is a string, it must exist in the built-in Model Registry. The registry resolves `provider` and `max_context` automatically. If the model is not found, configuration loading fails with an error.

**System prompt injection**: If `system_prompt` or `system_prompt_file` is set, the prompt is injected as the first message in the array only when no existing system message is present. If `force_system_prompt` is true, the agent's system prompt is always injected first, even if the request already contains a system message (the client's system message is preserved after the forced prompt).

## `providers`

Upstream LLM provider registry. Built-in providers are automatically loaded from the internal Provider Registry.

### Secret references (env:/file:, NENYA-166)

A `secrets.json` `provider_keys` value may be a live reference instead of a literal credential:

```json
{"provider_keys": {"openai": "env:OPENAI_API_KEY", "anthropic": "file:/run/secrets/anthropic.key"}}
```

References are resolved at boot and RE-RESOLVED on every SIGHUP reload, so rotating the underlying secret requires no restart. `env:NAME` reads the environment (missing/empty refuses); `file:PATH` reads a trimmed file (absolute, or relative under the config root in directory mode — a relative path escaping the root is rejected, and the check covers SYMLINKS: a link inside the root pointing outside is rejected on the resolved real path, while a config root that is itself a symlink still works (NENYA-297; symlinked-root and `/`-root containment corrected post-release); an empty or unreadable file refuses). Every read is bounded by `governance.secret_resolution_timeout_seconds`; a hanging source is refused, never wedging boot, reload, or shutdown. A resolution failure fails the whole load (and thus the reload), and the RESOLVED value gets the same strength validation as a literal — a rotation that became weak refuses instead of serving. Literal provider keys are unaffected; `client_token` and `api_keys` values are never references.

`nenya config set` notes when a write targets a provider credential leaf — `providers.<name>.api_key` (NENYA-300): an `env:`/`file:` value prints a note that it is written VERBATIM — reference resolution runs only over secrets.json `provider_keys`, never the config file, so a live reference belongs there (a LITERAL api_key here is a valid serving credential via the provider's default account); a JSON `null` prints a note that it removes this config-file credential — the `provider_keys` credential is unaffected, and if this leaf was the serving credential, serving falls back to it.

### Literal-value redaction list (secrets.secret_values, NENYA-350)

`secrets.json` `secret_values` is a list of literal secrets redacted VERBATIM from every redacted surface — request content, tool-call arguments, MCP tool results, the response stream, and upstream error logs — in addition to the bouncer's pattern presets, WITHOUT disabling preset expansion (the way a custom `bouncer.redact_patterns` list does). Entries may be `env:`/`file:` references (resolved at boot and re-resolved on every SIGHUP reload exactly like provider keys, fail-closed: a resolution failure fails the whole load; errors name the list index, never the value) or inline literals (discouraged — an inline value lives in secrets.json, which the operator already holds):

```json
{"secret_values": ["env:DEPLOY_WEBHOOK_TOKEN", "file:/run/secrets/internal-api-key"]}
```

Values compile as exact-literal patterns (`regexp.QuoteMeta` — metacharacters are inert, so a value matches only itself), are never logged, and participate in every downstream consumer of the compiled secret patterns (the interceptor chain, the output-stream filter, MCP tool-result redaction, upstream error-log redaction). Scope notes: the output-stream filter matches within its fixed detection window (4096 runes), so a literal longer than the window never matches on the response stream (content/args/log surfaces are unaffected), and multi-line literals match only within one window on the stream. Validation rejects an empty entry, a value shorter than 8 bytes (a short literal redacts noise, not secrets — the length gate measures the RESOLVED value; raw `env:`/`file:` references are exempt until resolution), and lists beyond 256 entries. Scope note: the literal list is operator tooling — the DEFAULT pattern presets' quoted-value gap (the redaction-variants corpus pins it as an accepted limitation) remains permanent.



### Per-provider network settings (NENYA-137)

Every provider accepts two outbound transport overrides for corporate
TLS-intercepting proxies and egress proxies:

| Field             | Default                     | Description                                                                                                                                                                                                                          |
| ----------------- | --------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `ca_bundle`       | `network.ca_bundle` (empty) | Path to a PEM certificate bundle appended to the system roots for this provider's TLS connections — a private CA grants trust without disabling system trust. Validated at startup (readable + parseable PEM).                          |
| `proxy_url`       | `network.proxy_url` (empty) | Egress proxy for dispatches to this provider (`http`, `https`, `socks5`, or `socks5h`). Validated at startup.                                                                                                                                     |

Fleet-wide defaults live in the `network` section: `{"network": {"ca_bundle": "/etc/nenya/corp-ca.pem", "proxy_url": "http://egress:3128"}}`. When neither the provider nor the network section sets a proxy, the standard `HTTPS_PROXY`/`NO_PROXY` environment variables apply (loopback is always direct under the environment default). An explicit `proxy_url` routes ALL hosts including loopback — the ollama provider is special-cased to never inherit the fleet proxy, so local engines stay direct unless explicitly overridden. Model discovery traverses the same fleet policy; Ollama engines (by name or `api_format`) are discovered through the ollama-specific client, which never inherits the fleet proxy. Known limitation: per-provider `ca_bundle`/`proxy_url` overrides apply to dispatches and validation pings, but non-ollama discovery fetches use the fleet-default client.

### MCP tool-surface policy (NENYA-162)

Server-pattern table (under each `mcp_servers.<name>` entry):

| Field           | Default | Description |
| --------------- | ------- | ----------- |
| `tool_include`  | —       | Patterns over the server's OWN tool names (the raw name, the same one `allowed_tools` grants — not the advertised `server__tool`): `*`/`?` globs, or an exact name when neither appears. When non-empty, ONLY matching tools are injected. |
| `tool_exclude`  | —       | Patterns (same grammar and name space); matching tools are never injected. Exclude always wins over include. |

Agent knobs (`agents.<name>.mcp`):

| Field              | Default | Description |
| ------------------ | ------- | ----------- |
| `tool_search`      | `0`     | Opt-in relevance-based tool selection, applied PER SERVER (a multi-server agent injects up to N tools per server, and the outcome metric counts once per server per request): instead of injecting EVERY granted tool (token bloat on large servers), the granted tools are scored against the conversation's own terms (name hits 1.5× description hits, scaled by inverse document frequency) and only the top N (clamped to the catalog size, so a typo cannot panic or over-allocate) plus `tool_search_floor` are injected. Same terms → same set (score desc, name-asc tiebreak), so the upstream surface is stable per conversation. `0`/absent = the full granted set (previous behavior); a request with no extractable terms also gets the full granted set, since selection has nothing to discriminate against (`selected_full_catalog`). |
| `tool_search_floor`| —       | Tools ALWAYS injected when `tool_search` is enabled, regardless of relevance. Entries are EXACT server tool names (raw, not `server__tool`); a glob or a name no configured server exposes is rejected/warned. Rejected at load when `tool_search` is off. |

Loop correctness: a model calling an MCP tool that was NOT injected in that session gets a structured `[unavailable tool: <name>]` error result inside the tool loop — never a silent drop, never an upstream dispatch on a guessed name. Outcomes: `nenya_mcp_tool_search_total{outcome}` (`selected`, `selected_full_catalog`, `noninjected_call_refused`, plus a defensive `other` bucket for unrecognized values). `tool_search_floor` entries are exact tool names (glob metacharacters are rejected at load, since the floor matches by equality).

### Pipeline preview endpoint (/v1/pipeline/preview, NENYA-364)

`POST /v1/pipeline/preview` — admin-only (`api_keys.roles` must contain
`admin`; the primary token qualifies), no upstream call, no engine call.
The body is a chat-completions-shaped JSON object (≤ 1 MiB); the response
reports each deterministic security stage (`redact` → `injection`
tier-1 → `entropy`, production priority order) as
`modified`/`skipped`/`would_reject`, plus the payload that WOULD be
dispatched and `"upstream_dispatched": false`. Purpose: an operator
red-teams the pipeline — see exactly what redaction/injection gating
does to a payload before real traffic. The preview never invokes the
engine chain (bouncer/TF-IDF/tier-2 escalation are excluded by design —
the deterministic verdict is what it reports, and a strict
`would_reject` stops the preview at that stage, mirroring production).
Simulated redactions run on fresh sink-less interceptor instances: the
production audit log and `nenya_pipeline_redactions_total` are never
polluted (`nenya_pipeline_preview_total{outcome}` counts the preview
itself; non-admin attempts also count
`nenya_auth_denials_total{reason="admin_required"}`).

### Built-in providers

| Name           | URL                                                                        | Auth Style      |
| -------------- | -------------------------------------------------------------------------- | --------------- |
| `gemini`       | `https://generativelanguage.googleapis.com/v1beta/openai/chat/completions` | `bearer+x-goog` |
| `deepseek`     | `https://api.deepseek.com/chat/completions`                                | `bearer`        |
| `moonshot`     | `https://api.moonshot.cn/v1/chat/completions`                              | `bearer`        |
| `zai`          | `https://api.z.ai/api/paas/v4/chat/completions`                            | `bearer`        |
| `groq`         | `https://api.groq.com/openai/v1/chat/completions`                          | `bearer`        |
| `together`     | `https://api.together.xyz/v1/chat/completions`                             | `bearer`        |
| `anthropic`    | `https://api.anthropic.com/v1/messages`                                    | `anthropic`     |
| `mistral`      | `https://api.mistral.ai/v1/chat/completions`                               | `bearer`        |
| `xai`          | `https://api.x.ai/v1/chat/completions`                                     | `bearer`        |
| `perplexity`   | `https://api.perplexity.ai/chat/completions`                               | `bearer`        |
| `cohere`       | `https://api.cohere.com/v1/chat/completions`                               | `bearer`        |
| `deepinfra`    | `https://api.deepinfra.com/v1/chat/completions`                            | `bearer`        |
| `openrouter`   | `https://openrouter.ai/api/v1/chat/completions`                            | `bearer`        |
| `nvidia_free`  | `https://integrate.api.nvidia.com/v1/chat/completions`                     | `bearer`        |
| `qwen_free`    | `https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions`       | `bearer`        |
| `minimax_free` | `https://api.minimax.chat/v1/chat/completions`                             | `bearer`        |
| `sambanova`    | `https://api.sambanova.ai/v1/chat/completions`                             | `bearer`        |
| `cerebras`     | `https://api.cerebras.ai/v1/chat/completions`                              | `bearer`        |
| `github`       | `https://models.inference.ai.azure.com/chat/completions`                   | `bearer`        |
| `moonshot`     | `https://api.moonshot.cn/v1/chat/completions`                              | `bearer`        |
| `ollama`       | `http://127.0.0.1:11434/v1/chat/completions`                               | `none`          |
| `zen`          | `https://opencode.ai/zen/v1/chat/completions`                              | `bearer`        |

To add or override a provider:

```json
{
  "providers": {
    "openai": {
      "url": "https://api.openai.com/v1/chat/completions",
      "auth_style": "bearer"
    },
    "ollama": {
      "url": "http://127.0.0.1:11434/v1/chat/completions",
      "timeout_seconds": 300
    }
  }
}
```

| Field                             | Type              | Description                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| --------------------------------- | ----------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `url`                             | string            | Upstream chat completions endpoint                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `auth_style`                      | string            | `"bearer"`, `"bearer+x-goog"` (Gemini), `"anthropic"` (Anthropic), `"azure"` (Azure OpenAI), or `"none"` (Ollama)                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `format_urls`                     | map[string]string | Maps wire format to endpoint URL override. Enables per-model wire format routing (e.g., `{"anthropic": "https://opencode.ai/zen/v1/messages"}`). See Per-Model Wire Format section.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                              |
| `peak_windows`                    | []object          | Peak pricing windows (UTC) for time-of-day rate cards: `[{"start":"01:00","end":"04:00","weekdays_only":true}]`. The interval is half-open `[start, end)`; `weekdays_only` restricts it to Mon–Fri. Any number of windows; empty inherits the built-in (DeepSeek declares two). Every other hour is off-peak. See [COST_MODEL.md](COST_MODEL.md).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `timeout_seconds`                 | int               | Per-provider timeout in seconds. Applies as a request context deadline for non-streaming dispatches (chat completions, embeddings, responses, passthrough). Also sets the HTTP transport's `ResponseHeaderTimeout` (time-to-first-byte bound, including streaming) when `response_header_timeout_seconds` is not set — for the `ollama` provider this has always been the case. Also used as a fallback for engine calls (`bouncer.engine`, `window.engine`) when the engine's own `timeout_seconds` is not explicitly set. Default: `30` (transport-level).                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `response_header_timeout_seconds` | int               | Per-provider transport-level time-to-first-byte bound (HTTP `ResponseHeaderTimeout`) in seconds. Applies to **all** dispatches including streaming, whose context is otherwise unbounded — raise this for providers whose prefill on large payloads exceeds the 30s default (e.g. `zai-coding-plan` with ~60k-token requests). Resolution: explicit value → `timeout_seconds` → `30`. Capped at `86400` (24h). A dedicated client with a cloned transport is built per provider that needs a non-default value; other providers share the base connection pool.                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `stream_idle_timeout_seconds`     | int               | Per-provider stall detection timeout override (in seconds). When set and greater than 0, overrides the global `governance.stream_idle_timeout_seconds` for this provider only. Useful for reasoning providers that require longer timeouts without affecting all providers. When 0, uses the global default (300s). Capped at `86400` (24h). Applies to both `/v1/chat/completions`/`/v1/messages` (with SSE parser) and `/proxy/` passthrough (byte-level stall detection).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| `stream_bootstrap_buffer_bytes`   | int               | Per-provider stream bootstrap buffering opt-in (NENYA-45). `nil`/unset inherits `governance.stream_bootstrap_buffer_bytes`; `0` force-disables for this provider; `>0` enables with that byte budget regardless of the global. Capped at 1MiB.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                   |
| `allow_byok`                      | bool              | Accept a caller-supplied upstream credential for this provider (NENYA-195). Requires `governance.byok.enabled` and the `byok` key permission; see [SECURITY.md](SECURITY.md#bring-your-own-key-byok-nenya-195).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `session_sticky_keys`             | bool              | Per-provider opt-out of session-sticky credential pinning (NENYA-29). Sessions (keyed by authenticated API key + agent + system prompt + first user message) deterministically reuse one multi-account credential so upstream per-key prompt caches stay warm; different sessions spread across accounts via LRU, and sessionless traffic keeps rotating. Default `true` (enabled). Set `false` to force this provider to always rotate per request (e.g. when the provider's cache is not key-scoped). Applies to all agent strategies: `sticky` additionally reorders the target chain to the pinned provider/model, while `fallback`/`round-robin` use the pin for credential selection only, leaving the operator-defined order intact.                                                                                                                                                                                                                                                              |
| `thought_signature_policy`        | string            | Gemini unsigned-signature policy (NENYA-50): `strip` (default) removes unsigned tool calls with their paired tool responses from history before dispatch on Gemini 3+ models; `placeholder` keeps the turn and injectates the upstream-tolerated `skip_thought_signature_validator` placeholder instead; `passthrough` forwards unsigned history verbatim (Gemini 3 will 400 — the error surfaces through normal retry classification; note deterministic single-target chains resend the identical body, so pair passthrough with a fallback target). Pre-Gemini-3 models keep their history under every policy (signatures are advisory there). Clients echoing Google's flat `thought_signature`/`thoughtSignature` keys on tool_calls are normalized into the canonical `extra_content.google.thought_signature` form before the policy evaluates. The passthrough endpoints (`/v1/responses`, `/proxy/`) never apply this policy — they forward history verbatim by design. |
| `idle_conn_timeout_seconds`       | int               | `90`                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             | Transport-level keep-alive pool idle timeout for this provider, in seconds (NENYA-47). Providers terminate idle pooled connections at their own horizons (Google Frontend: ~240s) — reusing a pooled connection near/after that horizon gets RST mid-request and looks like an upstream flake. The 90s default is deliberately conservative below every known horizon. For google providers, an explicit `210` (30s buffer below the 240s cutoff) is recommended. Providers with a non-default value get a dedicated cloned transport. Additionally, whenever a 429 quota exhaustion puts an account into cooldown, the gateway proactively drops that provider's pooled idle connections (exhausted accounts' connections are dead weight). |
| `retryable_status_codes`          | []int             | Provider-level override for retryable status codes. **Replaces** both global and built-in defaults for this provider. If not set, falls back to `governance.retryable_status_codes`, then the built-in defaults `[429, 500, 502, 503, 504, 529, 520, 521, 522, 523, 524, 525, 526]` (the 520–526 range is Cloudflare's transient origin-failure family, NENYA-168).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `ratelimit_max_rpm`               | int               | Per-provider override for max requests per minute. Buckets are keyed by provider name. Resolution: explicit value → the provider's built-in default (if it ships one) → global `governance.ratelimit_max_rpm` (default 15). An explicit `0` **disables** RPM limiting for this provider.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `ratelimit_max_tpm`               | int               | Per-provider override for max tokens per minute, resolved like `ratelimit_max_rpm`. An explicit `0` **disables** TPM limiting for this provider. When limiting is active, the limit must exceed the largest expected single request — a request at/above the limit is admitted and drains the bucket (NENYA-70), not rejected. The built-in `zai-coding-plan` entry ships with both dimensions disabled (the GLM Coding Plan enforces per-model concurrency and a quota, not RPM/TPM).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `max_concurrent_requests`         | int               | Provider-wide cap on in-flight requests. Requests over the cap queue (ctx-aware) until a slot frees instead of colliding with the upstream's concurrency limit. `0`/omitted = unlimited.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |
| `model_concurrency`               | map[string]int    | Per-model overrides for `max_concurrent_requests`, keyed by model ID (e.g. `{"glm-5.3": 5}`). Resolution: model override → provider cap → `governance.max_concurrent_requests`. An explicit `0` means unlimited for that model. Limits are plan/account-specific — copy them from your provider account's rate-limits page (e.g. Z.AI Coding Plan enforces per-model concurrency, not RPM).                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `idempotency_header`              | string (tri-state) | The request header this provider accepts an idempotency key on (NENYA-165), e.g. the built-in `anthropic` default `"Idempotency-Key"` (the Messages API replays the original response for a repeated key). Unset (`null`/omitted) inherits the built-in default; an explicit `""` declares the provider supports none and the header is never forwarded; any other value is the header name to set. The value forwarded is the client's `Idempotency-Key` (trimmed, visible ASCII, ≤255 chars) when it is usable and this is the request's first dispatched body, else `nenya-<hash>` synthesized from the body digest plus a per-request nonce (the nonce keeps byte-identical requests distinct, so a legitimate repeat is not collapsed into a dedup). The key is bound to the BODY: every attempt that re-sends an identical body — retry-in-place, failover between accounts of the same provider — presents the same key, while a re-dispatch of a modified body (MCP multi-turn iteration, stream continuation, corrective param-strip/summarization retry) is re-keyed, because a provider rejects a repeated key whose payload differs. Scope: every dispatch through the shared dispatch builder — the chat routes (`/v1/chat/completions`, `/v1/messages`), the passthrough endpoints (`/v1/embeddings`, `/v1/responses`, `/proxy/*`, files, batches), the extensions family (`/v1/systemone`, images, audio, moderations, rerank, a2a); the engine/judgment dispatches build their own request and carry no key. The header name is validated at load (RFC 9110 token, canonical spelling, and not a header the gateway populates itself). |
| `cache_affinity`                  | string            | Where the provider's prompt-cache affinity key rides (NENYA-158): `body` (default for xai/openai) injects the `prompt_cache_key` body field; `header` maps the per-conversation session identity onto the `Session-Id` request header (Codex-class upstreams route their prompt cache on the session id and ignore the body field). The key derives from the per-conversation session identity — a warm turn shares turn 1's key; distinct conversations differ — and a client-supplied `prompt_cache_key` always wins. |
| `models_hidden`                   | []string          | RE2 patterns identifying canonical model IDs excluded from `/v1/models` while remaining fully routable (NENYA-200) — internal spellings, retired IDs kept for compatibility, alias keys the operator does not want advertised. Same matching style as `allowed_models`; agent pseudo-models always list. Listing-only visibility: a hidden ID still surfaces in `/statsz` and `/metrics` once used. The Anthropic dialect ignores pagination parameters (`limit`/`before_id`/`after_id`) and always reports `has_more: false`. |
| `header_filters`                  | map[string]object  | Per-target filtering of individual values inside multi-value request headers at dispatch to this provider (NENYA-201). Key = header name (case-insensitive, e.g. `"anthropic-beta"`); value = `{"allow": [...], "deny": [...]}` with case-insensitive substring patterns matched against each comma-separated value. `allow` applies first (only matching values survive), then `deny`. A header left with no values is removed; every stripped value is counted in `nenya_header_values_filtered_total{provider,header}`. Use to strip a versioned beta flag one backend rejects while keeping it for others. A `header_filters` drop-in replaces the whole map (maps are last-file-wins in config.d layering). The filter runs on the COMPLETE outbound set (client passthrough, session identity, `Anthropic-Beta`, tracing, and the injected auth), so an `allow` on an auth header whose patterns do not match the secret strips the credential — never filter `Authorization`/`X-Api-Key`. Header names must be canonical (`Anthropic-Beta`, not `anthropic-beta`); once any value is stripped the survivors are re-serialized as trimmed `", "`-joined values. |
|  `model_aliases`                    | map[string]string   Per-provider model ID rewriting at dispatch time (NENYA-22): key = canonical ID (what clients send / `/v1/models` lists), value = physical ID (what the upstream receives). Exact match on the canonical ID; overrides built-in spec model mappings. Use when a gateway/provider expects a different spelling of the same model (e.g. `{"claude-haiku-4.5": "claude-haiku-4-5"}` for dashed-slug gateways). The rewrite happens after routing and before sanitize hooks, so accounting, cache keys, and catalog entries stay on the canonical ID. Opaque IDs — containing `/`, `:` or `.` (Bedrock ARNs, slashed gateway IDs, dotted spellings) — are matched EXACTLY everywhere and never case-normalized (NENYA-146); the built-in spec maps are exact-only for opaque IDs too, so a case-variant dotted spelling (`GEMINI-3.5-FLASH`) passes through instead of mapping. |
| `api_key`                         | string            | Legacy single API key. Deprecated in favor of `accounts` for multi-account support. Placeholder/template values refuse boot (see [SECRETS_FORMAT "Weak-Credential Refusal"](SECRETS_FORMAT.md)); the check is skipped when `accounts` are present.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                             |
| `accounts`                        | []AccountConfig   | Multi-account credential pool with LRU selection and error classification. See Multi-Account Per-Provider Keys below.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `thinking`                        | ThinkingConfig    | Per-provider thinking/reasoning mode configuration for reasoning-capable models. See Thinking Configuration below.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                               |
| `allowed_models`                  | []string          | RE2 regex patterns for model allowlist filtering on this provider. Models that do not match any pattern are excluded from `/v1/models` discovery and blocked in routing (400 error). Empty/omitted = all models allowed. Use `^…$` anchoring for exact pinning.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `non_chat_models`                 | []string          | RE2 regex patterns classifying models that are **not** served by the chat-completions endpoint (e.g. TypeSafe Jev System One decision models on OpenCode Zen). Matching models are excluded from `/v1/models` and the merged catalog, and chat requests naming one fail fast with `400 error_kind=invalid_request` (NENYA-180). **Built-in provider-agnostic defaults**: when the field is **omitted** the provider inherits `["^jev-"]` (the known TypeSafe Jev / System One decision family), so a decision-only model discovered on ANY provider — OpenRouter, TypeSafe direct, another reseller — is never chat-routable without operator action; the built-in `zen` entry declares the same default. **Presence matters**: an explicit list **replaces** the defaults (it is never unioned), so `"non_chat_models": []` (or a pattern that matches nothing, e.g. `^$`) opts that provider out — useful for a provider that legitimately serves a chat model named `jev-…`. Coverage is the Jev/System One family; another typed-decision family needs an explicit provider pattern. Each drop is counted in `nenya_non_chat_models_dropped_total{provider}` (classification events, cumulative across discovery runs) and logged at debug. Note the guard decides a model ID across *all* providers that serve it, so opting out for one provider does not make an ID chat-routable when another provider classifies it. In a layered `config.d/` setup the opt-out semantics follow the drop-in merge rules: an explicit list REPLACES a base list only when non-empty, so the `"non_chat_models": []` opt-out works where the provider is FIRST declared (or in single-file mode) — a drop-in cannot clear a base list, it can only replace it with a different non-empty list. Use `^…$` anchoring for exact pinning.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         |

**Note**: The `BaseURL` field is automatically derived from `url` by stripping the path component. This is used by the `/proxy/{provider}/*` passthrough endpoint to construct arbitrary provider URLs. For example, if `url` is `https://api.anthropic.com/v1/messages`, the derived `BaseURL` is `https://api.anthropic.com`, allowing passthrough to `/proxy/anthropic/v1/models`.

API keys are loaded from the secrets file via `provider_keys` (keyed by provider name). See [`SECRETS_FORMAT.md`](SECRETS_FORMAT.md).

**Per-key rate limits & token budgets (NENYA-20):** entries under `secrets.json` → `api_keys` accept `ratelimit_max_rpm` (requests/minute, fixed window, enforced after auth — denial `429 rate_limited`, metric `nenya_auth_denials_total{reason="rate_limited"}`), `token_budget_daily` (per-key UTC-day token budget; pre-dispatch estimates are non-refundable reservations), and `budget_tier` (`always` default | `fill`). Providers accept `token_budget_daily` (UTC-day provider budget): once exhausted, a target is **skipped** for `fill`-tier keys (the sweep advances to a later target with headroom; the provider budget is re-checked on every dispatch, including the MCP tool loop and stream continuations) while `always` keys are served. When no target reached a provider because every one was skipped for that reason, the client gets `429` with reason `provider_budget` (a later target that was dispatched still reports its own outcome). The per-key budget is reserved once per logical request and a denial is terminal (`429`, reason `key_budget`) because failing over cannot help the caller's own budget (NENYA-188). Both budgets are enforced on the chat path (including its MCP tool loop); the passthrough endpoints (`/v1/embeddings`, `/v1/responses`, `/proxy/*`) do not reserve. The key-scoped charge is the pre-dispatch reservation only: end-of-stream usage is accounted per model/provider (cost, spend, Stats), so no end-of-stream writer can charge a different key than the authenticated one (the usage callbacks are built per attempt and carry no key). Per-key/per-provider usage is exposed additively under `key_usage` in `/statsz`. All counters are in-memory (single-process); externalize behind `auth.KeyUsageTracker` for multi-process deployments.

### Gemini `auth_style: "bearer+x-goog"`

Gemini requires both `Authorization: Bearer <key>` and `x-goog-api-key: <key>` headers. The `bearer+x-goog` auth style sets both automatically.

### Anthropic `auth_style: "anthropic"`

Anthropic uses `x-api-key` header instead of `Authorization: Bearer`. The adapter performs full OpenAI↔Anthropic format conversion automatically — send standard OpenAI-format requests and Nenya handles the rest.

### Azure `auth_style: "azure"`

Azure OpenAI uses `api-key` header instead of `Authorization: Bearer`.

### Gemini `extra_content` (Thought Signatures)

Gemini 3 models include `extra_content.google.thought_signature` in tool_calls responses. Nenya preserves this field (it is required for multi-turn function calling with Gemini 3) and adds the missing `index` field to comply with the OpenAI spec.

### Multi-Account Per-Provider Keys

For high-volume providers with multiple API keys or credentials, configure a multi-account pool for automatic LRU selection with error classification and exponential backoff.

**Configuration:**

```json
{
  "providers": {
    "openai": {
      "url": "https://api.openai.com/v1/chat/completions",
      "accounts": [
        {
          "id": "account-1",
          "type": "apikey",
          "credential": "sk-proj-xxxxx"
        },
        {
          "id": "account-2",
          "type": "apikey",
          "credential": "sk-proj-yyyyy",
          "weight": 3
        }
      ],
      "ratelimit_max_rpm": 500,
      "ratelimit_max_tpm": 2000000
    }
  }
}
```

**AccountPool Behavior:**

- **Weighted LRU Selection**: Least-recently-used selection with mutex-protected access; per-account `weight` (default 1) proportions traffic via weighted-fair-queuing clock advance — a weight-3 account receives ~3x the traffic of a weight-1 account. Selection is over account identity, never filtered-slice position, so retries, cooldowns, and exclusions cannot re-seat rotation and skew load (fairness verified by regression harness: ≤1.2x busiest-to-quietest under random filtering)
- **Error Classification**: classifier branches on auth (401/403), rate_limit (429), server (5xx), and unknown status classes with semantic cooldowns. **Cooldown scope follows the upstream signal (NENYA-170)**: a 429 whose body scopes the limit to a specific model (per-model quota fields, the model named in the message) locks only that model on the account (`model_locks`), leaving sibling models servable; any unrecognized signal fails safe to the account scope and benches the whole credential. Repeated model-scoped 429s escalate through a per-model backoff level (`model_backoff_levels`), lengthening the scoped lock without charging the account-level backoff
- **Exponential Backoff**: Rate-limited and quota-exceeded accounts receive exponentially increasing backoff (±5% jitter)
- **Model Locks**: Failed models on an account are locked until cooldown expires (tracked in `model_locks`)
- **Graceful Degradation**: If multi-account is unavailable, falls back to legacy single-key path

**Account Status Management:**

Account state is persisted in `<provider>.accounts.json` files in the config directory (deadlines serialize as RFC3339 wall time — Go's monotonic clock reading never survives the round-trip, and an expired-on-load deadline reconciles to servable):

```json
[
  {
    "id": "account-1",
    "credential_type": "apikey",
    "credential": "sk-proj-xxxxx",
    "status": "active",
    "rate_limited_until": "0001-01-01T00:00:00Z",
    "last_used": "2025-05-19T12:00:00Z",
    "model_locks": {},
    "backoff_level": 0,
    "created_at": "2025-05-19T10:00:00Z"
  }
]
```

**Supported Credential Types:**

| Type     | Description                       |
| -------- | --------------------------------- |
| `apikey` | Standard API key (most providers) |
| `oauth`  | OAuth bearer token                |
| `cookie` | Cookie-based authentication       |

**Account Status:**

| Status     | Behavior                                                 |
| ---------- | -------------------------------------------------------- |
| `active`   | Normal operation, eligible for selection                 |
| `error`    | Last request failed (short cooldown)                     |
| `disabled` | Permanently excluded from rotation (manual intervention) |

See [`SECRETS_FORMAT.md`](SECRETS_FORMAT.md) for detailed account management and error classification.

### Thinking Configuration

Configure thinking/reasoning mode for reasoning-capable models (e.g., DeepSeek v4, z.ai GLM, Gemini). This controls how models return structured reasoning tokens (`reasoning_content` field).

**Per-Provider Configuration:**

```json
{
  "providers": {
    "zai": {
      "url": "https://api.z.ai/api/paas/v4/chat/completions",
      "thinking": {
        "enabled": true,
        "clear_thinking": false
      }
    },
    "deepseek": {
      "url": "https://api.deepseek.com/chat/completions",
      "thinking": {
        "enabled": true,
        "clear_thinking": false
      }
    }
  }
}
```

**ThinkingConfig Fields:**

| Field            | Type | Default | Description                                                                                                                             |
| ---------------- | ---- | ------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| `enabled`        | bool | `true`  | Enable thinking mode for reasoning-capable models on this provider.                                                                     |
| `clear_thinking` | bool | `false` | Strip `reasoning_content` from responses when thinking is enabled. When `true`, only the final text response is returned to the client. |

> **Note:** Per-model thinking metadata (`min`, `max`, `zero_allowed`, `dynamic_allowed`, `levels`) is defined in the internal `ModelRegistry` and configured on a per-model basis. These values are not user-configurable via `providers.<name>.thinking` — they affect model behavior at the registry level.

**Integration:**

- **z.ai**: Auto-activates thinking for GLM-4.6/4.7 models; temperature defaults to 1.0 when thinking is enabled.
- **DeepSeek**: `reasoning_content` is mandatory in multi-turn conversations with tool calls — the gateway preserves this field for reasoning providers and strips it for others.
- **Request Sanitization**: `reasoning_content` is preserved in the shared pipeline and stripped per-target during request sanitization for providers that do not support reasoning.

### Billing Configuration

Billing-aware routing configuration per provider, enabling scenarios like using only free models when credits run out.

**BillingConfig Fields:**

| Field                       | Type     | Description                                                                     |
| --------------------------- | -------- | ------------------------------------------------------------------------------- |
| `model`                     | string   | Billing model: `"subscription"`, `"credit"`, `"free"`, or `"mixed"`.            |
| `period`                    | string   | Billing period: `"weekly"` or `"monthly"`.                                      |
| `period_hours`              | int      | Period length in hours (for period reset automation).                           |
| `included_usd`              | float64  | Included credit amount for computing utilization ratio.                         |
| `balance_usd`               | float64  | Static balance (used only if `quota_source: none`).                             |
| `quota_source`              | string   | Quota source: `"none"`, `"api"`, or `"headers"`.                                |
| `quota_url`                 | string   | URL to fetch quota (for `api` source).                                          |
| `quota_interval`            | string   | Poll interval (e.g., `"1h"`, `"30m"`).                                          |
| `quota_timeout_seconds`     | int      | Timeout for quota fetch (default: 10s).                                         |
| `quota_backoff_max_seconds` | int      | Max backoff delay on consecutive quota fetch failures (default: 300s).          |
| `quota_extraction`          | object   | Extraction config for parsing quota responses. See BILLING.md for full details. |
| `free_models`               | []string | List of model patterns to treat as free tier.                                   |

See [`docs/BILLING.md`](BILLING.md) for full documentation on quota fetchers, extraction modes, and provider-specific configuration.

## Model Registry

The static registry (`config/registry.go`) backs string-shorthand references, cost math, and context budgets; dynamic discovery merges over it. Refresh procedure: [REGISTRY_REFRESH.md](REGISTRY_REFRESH.md).

Built-in models that can be referenced as string shorthand in agent `models` arrays. Each entry maps to a provider and includes a default `max_context` (in tokens, measured via `tiktoken`/`cl100k_base`) and optionally a `format` for per-model wire format routing.

For the current catalog, query the `/v1/models` endpoint or enable [dynamic discovery](#model-discovery). Models not in this registry (e.g., local Ollama models, custom endpoints) must be specified as full objects with explicit `provider` and `model` fields.

### Model Reference Table

`—` in the price columns means no pricing is configured for that model in the static registry.

DeepSeek rows quote the standard (off-peak) rate; peak hours (01:00–04:00 and 06:00–10:00 UTC Mon–Fri) bill at exactly 2×, and cache-hit input bills at the model's `cached_input_cost_per_1m` ($0.003 for V4.1-Flash, $0.022 for V4-Pro). See [COST_MODEL.md](COST_MODEL.md). `deepseek-flash` is the canonical V4.1-Flash ID; `deepseek-v4-flash` and `deepseek-v4.1-flash` remain as legacy static-registry entries. Since 2026-09-14 every `deepseek-v4-pro` request is served by V4.1-Flash at Flash rates until V4.1-Pro launches, so the pro row (†) overstates current spend.

| Model ID                        | Provider        | Max Context (tokens) | Max Output (tokens) | Input Price | Output Price |
| ------------------------------- | --------------- | -------------------: | ------------------: | ----------: | -----------: |
| `gemini-3.1-flash-lite-preview` | gemini          |            1,048,576 |              65,536 |    $0.075/M |      $0.30/M |
| `gemini-3-flash-preview`        | gemini          |            1,048,576 |              65,536 |    $0.075/M |      $0.30/M |
| `gemini-2.5-flash-lite`         | gemini          |            1,048,576 |              65,536 |    $0.075/M |      $0.30/M |
| `gemini-2.5-flash`              | gemini          |            1,048,576 |              65,536 |    $0.075/M |      $0.30/M |
| `deepseek-v4-pro` †             | deepseek        |            1,000,000 |             384,000 |     $0.66/M |      $1.98/M |
| `deepseek-v4-flash`             | deepseek        |            1,000,000 |             384,000 |     $0.15/M |      $0.60/M |
| `deepseek-v4.1-flash`           | deepseek        |            1,000,000 |             384,000 |     $0.15/M |      $0.60/M |
| `deepseek-flash`                | deepseek        |            1,000,000 |             384,000 |     $0.15/M |      $0.60/M |
| `glm-5.1`                       | zai             |              200,000 |             128,000 |     $1.40/M |      $4.40/M |
| `glm-5.2`                       | zai             |            1,000,000 |             128,000 |     $1.40/M |      $4.40/M |
| `glm-5.3`                       | zai-coding-plan |            1,000,000 |             128,000 |     $1.40/M |      $4.40/M |
| `glm-5.3-flash`                 | zai-coding-plan |            1,000,000 |             128,000 |     $0.15/M |      $0.50/M |
| `glm-5-turbo`                   | zai             |              200,000 |             128,000 |     $1.20/M |      $4.00/M |
| `glm-5v-turbo`                  | zai             |              200,000 |             128,000 |     $1.20/M |      $4.00/M |
| `glm-5`                         | zai             |              200,000 |             128,000 |     $1.00/M |      $3.20/M |
| `glm-4.7`                       | zai             |              200,000 |             128,000 |     $0.60/M |      $2.20/M |
| `glm-4.7-flash`                 | zai             |              200,000 |             128,000 |           — |            — |
| `glm-4.7-flashx`                | zai             |              200,000 |             128,000 |     $0.07/M |      $0.40/M |
| `glm-4.6`                       | zai             |              200,000 |             128,000 |     $0.60/M |      $2.20/M |
| `glm-4.6v`                      | zai             |              128,000 |              32,768 |     $0.30/M |      $0.90/M |
| `glm-4.5`                       | zai             |              128,000 |              96,000 |     $0.60/M |      $2.20/M |
| `glm-4.5-air`                   | zai             |              128,000 |              96,000 |     $0.20/M |      $1.10/M |
| `glm-4.5-flash`                 | zai             |              128,000 |              96,000 |           — |            — |
| `glm-4.5v`                      | zai             |               64,000 |              16,384 |     $0.60/M |      $1.80/M |
| `glm-4.5-airx`                  | zai             |              128,000 |              96,000 |     $1.10/M |      $4.50/M |
| `glm-4.5-x`                     | zai             |              128,000 |              96,000 |     $2.20/M |      $8.90/M |
| `glm-4.6v-flash`                | zai             |              200,000 |             128,000 |           — |            — |
| `glm-4.6v-flashx`               | zai             |              200,000 |             128,000 |     $0.04/M |      $0.40/M |
| `glm-4-32b-0414-128k`           | zai             |              128,000 |              16,000 |     $0.10/M |      $0.10/M |
| `nemotron-3-super`              | nvidia_free     |                4,000 |               1,024 |     $0.10/M |      $0.10/M |
| `qwen-3.6-plus`                 | qwen_free       |                8,000 |               8,192 |     $0.10/M |      $0.10/M |
| `minimax-m2.5`                  | minimax_free    |                8,000 |               4,096 |     $0.10/M |      $0.10/M |
| `llama-3.3-70b-versatile`       | groq            |              131,072 |               8,192 |     $0.59/M |      $0.79/M |
| `mixtral-8x7b-32768`            | groq            |               32,768 |               8,192 |     $0.27/M |      $0.27/M |
| `llama-3.1-405b-instruct`       | sambanova       |              128,000 |               4,096 |     $0.10/M |      $0.10/M |
| `llama-3.3-70b`                 | cerebras        |                8,192 |               8,192 |     $0.10/M |      $0.10/M |
| `gpt-4o`                        | github          |                8,000 |               4,096 |     $2.50/M |     $10.00/M |
| `phi-3.5-mini-instruct`         | github          |              128,000 |               4,096 |     $0.10/M |      $0.10/M |
| `qwen2.5-72b-turbo`             | together        |               32,768 |               4,096 |     $0.90/M |      $0.90/M |
| `claude-opus-4-5`               | anthropic       |              200,000 |              64,000 |     $5.00/M |     $25.00/M |
| `claude-opus-4-0`               | anthropic       |              200,000 |              32,000 |    $15.00/M |     $75.00/M |
| `claude-sonnet-4-5`             | anthropic       |              200,000 |              64,000 |     $3.00/M |     $15.00/M |
| `claude-sonnet-4-0`             | anthropic       |              200,000 |              64,000 |     $3.00/M |     $15.00/M |
| `claude-haiku-4-5`              | anthropic       |              200,000 |              64,000 |     $1.00/M |      $5.00/M |
| `claude-3-7-sonnet-20250219`    | anthropic       |              128,000 |               8,192 |     $3.00/M |     $15.00/M |
| `claude-3-5-sonnet-20241022`    | anthropic       |              200,000 |              64,000 |     $3.00/M |     $15.00/M |
| `claude-3-5-haiku-latest`       | anthropic       |              200,000 |               8,192 |     $0.25/M |      $1.25/M |
| `mistral-large-latest`          | mistral         |              256,000 |             262,144 |     $4.00/M |     $12.00/M |
| `mistral-small-latest`          | mistral         |              256,000 |             256,000 |     $0.20/M |      $0.60/M |
| `mistral-medium-latest`         | mistral         |              256,000 |              16,384 |     $2.70/M |      $8.10/M |
| `codestral-latest`              | mistral         |              128,000 |               4,096 |     $0.30/M |      $0.30/M |
| `devstral-medium-latest`        | mistral         |              256,000 |             262,144 |     $0.20/M |      $0.60/M |
| `magistral-medium-latest`       | mistral         |              128,000 |              16,384 |     $2.50/M |      $7.50/M |
| `pixtral-large-latest`          | mistral         |              128,000 |             128,000 |     $0.20/M |      $0.60/M |
| `grok-4`                        | xai             |              256,000 |              64,000 |     $5.00/M |     $15.00/M |
| `grok-4-fast`                   | xai             |            2,000,000 |              32,000 |     $0.50/M |      $5.00/M |
| `grok-3`                        | xai             |              131,072 |               8,192 |     $3.00/M |     $12.00/M |
| `grok-3-fast`                   | xai             |              131,072 |               8,192 |     $0.50/M |      $5.00/M |
| `grok-3-mini`                   | xai             |              131,072 |               8,192 |     $0.50/M |      $5.00/M |
| `sonar-pro`                     | perplexity      |              200,000 |               8,192 |     $3.00/M |     $15.00/M |
| `sonar-reasoning-pro`           | perplexity      |              128,000 |               4,096 |     $2.00/M |      $8.00/M |
| `sonar-deep-research`           | perplexity      |              128,000 |              32,768 |     $2.00/M |      $8.00/M |
| `sonar`                         | perplexity      |              128,000 |               4,096 |     $1.00/M |      $1.00/M |
| `qwen3.5-plus`                  | zen             |              131,072 |               8,192 |           — |            — |
| `minimax-m2.7`                  | zen             |              200,000 |               8,192 |           — |            — |
| `minimax-m2.5-free`             | zen             |              200,000 |               8,192 |           — |            — |
| `kimi-k2.6`                     | zen             |              262,144 |              65,536 |           — |            — |
| `kimi-k2.5`                     | zen             |              131,072 |              32,768 |           — |            — |
| `big-pickle`                    | zen             |              200,000 |               8,192 |           — |            — |
| `ling-2.6-flash-free`           | zen             |              200,000 |               8,192 |           — |            — |
| `hy3-preview-free`              | zen             |              131,072 |               8,192 |           — |            — |
| `nemotron-3-super-free`         | zen             |                4,000 |               1,024 |           — |            — |
| `gpt-5-nano`                    | zen             |              200,000 |               8,192 |           — |            — |
| `claude-opus-4-1-20250805`      | anthropic       |              200,000 |              32,000 |    $15.00/M |     $75.00/M |
| `gemini-3.5-flash`              | gemini          |            1,048,576 |              65,536 |    $0.075/M |      $0.30/M |
| `gemini-2.5-pro`                | gemini          |            1,048,576 |              65,536 |     $1.25/M |     $10.00/M |
| `gemini-3.1-pro-preview`        | gemini          |            1,048,576 |              65,536 |     $2.00/M |     $15.00/M |
| `gpt-5.2`                       | openai          |              400,000 |             128,000 |           — |            — |
| `gpt-5.3-codex`                 | openai          |              400,000 |             128,000 |           — |            — |
| `gpt-5.3-codex-spark`           | openai          |              128,000 |             128,000 |           — |            — |
| `gpt-5.4`                       | openai          |            1,050,000 |             128,000 |           — |            — |
| `gpt-5.4-mini`                  | openai          |              400,000 |             128,000 |           — |            — |
| `gpt-5.5`                       | openai          |              272,000 |             128,000 |           — |            — |
| `codex-auto-review`             | openai          |              272,000 |             128,000 |           — |            — |
| `kimi-k2-thinking`              | zen             |              131,072 |              32,768 |           — |            — |
| `kimi-k2`                       | moonshot        |              131,072 |              32,768 |           — |            — |
| `claude-opus-4-7`               | anthropic       |            1,000,000 |             128,000 |     $5.00/M |     $25.00/M |
| `claude-opus-4-6`               | anthropic       |            1,000,000 |             128,000 |     $5.00/M |     $25.00/M |
| `claude-sonnet-4-6`             | anthropic       |              200,000 |              64,000 |     $3.00/M |     $15.00/M |

## Model Discovery

Nenya dynamically fetches model catalogs from upstream providers at startup and on SIGHUP reload. This enables automatic discovery of custom models (e.g., Ollama) and reduces the need for manual registry updates.

### Discovery Process

1. **Startup/Reload** — For each configured provider with an API key, fetch `/v1/models` in parallel (10s timeout per provider)
2. **Provider-specific parsing** — Each provider has a dedicated parser for its response format
3. **Three-tier merge** — Discovered models are merged with static registry (config overrides take precedence)
4. **Catalog update** — The merged catalog is used for all subsequent model resolution

### Three-Tier Model Resolution

When resolving a model (for routing, `/v1/models` catalog, or `max_tokens` injection):

| Priority | Source            | Description                                                                                   |
| -------- | ----------------- | --------------------------------------------------------------------------------------------- |
| 1        | Config overrides  | Agent model entries with explicit `provider`, `max_context`, `max_output`, or `format` fields |
| 2        | Discovered models | Models fetched from provider `/v1/models` endpoints at startup/reload                         |
| 3        | Static registry   | Built-in ModelRegistry fallback for known models                                              |

This allows:

- Custom local models (Ollama) to be discovered automatically
- Provider-specific overrides without code changes
- Graceful fallback when discovery fails (static registry still works)

### Security Hardening

The discovery package enforces strict security boundaries:

- **Response body limits** — 10 MB max per provider response (DoS protection)
- **JSON decode limits** — 10 MB max with `DisallowUnknownFields` (malformed JSON rejection)
- **Content-type validation** — Only `application/json` responses are parsed
- **Model ID sanitization** — Max 256 chars, printable characters only (XSS prevention)
- **Per-provider timeouts** — 10s context timeout per fetch (no hanging)
- **Panic recovery** — Goroutines have defer/recover to prevent crashes
- **Auth header injection** — Gemini uses `x-goog-api-key` header (not query params)
- **Shared HTTP client** — Reused with proper TLS timeouts (no resource leaks)

### Graceful Degradation

If discovery fails for any provider:

- The provider is skipped with a warning log
- Static registry models for that provider still work
- Other providers' discovered models are still used
- `/v1/models` endpoint shows only successfully discovered models

### Debug Logging

When `server.log_level` is set to `"debug"`, the discovery process logs detailed information:

- **Per-provider fetch results**: `"discovered models"` log shows model count per provider
- **Full catalog dump**: `"discovery catalog"` debug log shows all discovered models with:
  - Provider name
  - Model ID
  - Context window (`ctx=`)
  - Max output tokens (`out=`)
  - Capabilities (`caps=`): comma-separated list (e.g., `vision,tools,reasoning`)
  - Pricing (`pricing=`): `input_per_1m/output_per_1m` if available, or `false`

Example debug log output:

```
DEBUG discovery catalog providers=[anthropic:3 gemini:5 openrouter:42] models=[
  anthropic/claude-opus-4-5 ctx=200000 out=64000 caps=vision,tools,reasoning pricing=15.00/75.00
  gemini/gemini-2.5-flash ctx=128000 out=8192 caps=vision,tools,reasoning pricing=0.08/0.30
  openrouter/llama-3.3-70b ctx=131072 out=8192 caps=tools pricing=0.59/0.79
]
```

### `/v1/models` Endpoint

The `/v1/models` catalog endpoint returns actual discovered models instead of wildcards:

```json
{
  "object": "list",
  "data": [
    {
      "id": "gemini-2.5-flash",
      "object": "model",
      "owned_by": "google",
      "context_window": 128000,
      "max_tokens": 8192
    },
    {
      "id": "deepseek-chat",
      "object": "model",
      "owned_by": "deepseek",
      "context_window": 128000,
      "max_tokens": 4096
    }
  ]
}
```

## `local_engine`

Ollama session management for engine calls (bouncer, window). When configured, the gateway maintains LRU-managed model sessions to minimize load time for repeated engine invocations.

| Field             | Type     | Default                    | Description                                                                                                                                                                                                               |
| ----------------- | -------- | -------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `base_url`        | string   | `"http://127.0.0.1:11434"` | Ollama API endpoint (base URL without `/v1/...` paths)                                                                                                                                                                    |
| `timeout_seconds` | int      | `120`                      | Per-operation timeout in seconds for engine calls (load, generate)                                                                                                                                                        |
| `max_sessions`    | int      | `3`                        | Maximum number of loaded models to cache simultaneously. LRU eviction unloads least-recently-used models when this limit is exceeded. Set to `0` for unlimited sessions (not recommended for memory-constrained systems). |
| `auto_load`       | bool     | `false`                    | Automatically load models at startup. When `true`, models listed in `startup_models` are pre-loaded before serving requests.                                                                                              |
| `startup_models`  | []string | `[]`                       | List of models to load at startup when `auto_load` is `true`. Models are loaded in sequence; load failures are logged but do not prevent gateway startup. Example: `["qwen2.5-coder:7b", "deepseek-coder:6.7b"]`.         |

### Session Management

When `local_engine` is configured, engine calls use the Ollama session API (`/api/generate`) instead of the standard `/v1/chat/completions` endpoint. This allows:

- **Warm models**: Models remain loaded in memory across requests, reducing first-token latency
- **LRU eviction**: When `max_sessions` is exceeded, the least-recently-used model is unloaded
- **Startup warm-up**: `auto_load` + `startup_models` pre-loads frequently-used models

**Configuration Example**:

```json
{
  "local_engine": {
    "base_url": "http://127.0.0.1:11434",
    "timeout_seconds": 120,
    "max_sessions": 3,
    "auto_load": false,
    "startup_models": ["qwen2.5-coder:7b"]
  }
}
```

**Fallback Behavior**: If Ollama is unreachable or a model fails to load, the gateway logs a warning and proceeds with the original payload (fail-open). The `bouncer.fail_open` setting does not apply to local engine errors — those always fail-open to preserve gateway availability.

## Auto-Agents

When `discovery.auto_agents` is enabled, Nenya automatically generates agent definitions from discovered models. These agents group models by capability and context size, providing convenient routing targets without manual configuration.

### Usage

```json
{ "model": "auto_reasoning" }
```

### Categories

| Agent            | Filter                               | Strategy    | Description             |
| ---------------- | ------------------------------------ | ----------- | ----------------------- |
| `auto_fast`      | ≤32k context, ≤4k output             | round-robin | Low-latency models      |
| `auto_reasoning` | reasoning capability + ≥128k context | fallback    | Chain-of-thought models |
| `auto_vision`    | vision capability                    | round-robin | Image analysis models   |
| `auto_tools`     | tool_calls capability                | round-robin | Function calling models |
| `auto_large`     | ≥200k context                        | fallback    | Long context models     |
| `auto_balanced`  | 32k–128k context                     | round-robin | General purpose models  |
| `auto_coding`    | tool_calls + coding model prefix     | fallback    | Code-optimized models   |

### Per-Category Configuration

```json
{
  "discovery": {
    "enabled": true,
    "auto_agents": true,
    "auto_agents_config": {
      "fast": { "enabled": true },
      "reasoning": { "enabled": true },
      "coding": { "enabled": true }
    }
  }
}
```

When `auto_agents_config` is present, only explicitly enabled categories are generated. When omitted, all categories are enabled (default).

### User Override

User-defined agents in the `agents` config section take precedence. If you define an agent named `auto_reasoning`, your definition replaces the auto-generated one.

### Capability Resolution

Auto-agent filters use model-level metadata only. Capabilities are inferred from model name patterns (e.g., `claude-` → vision+tool_calls, `gemini-2` → vision+tool_calls+reasoning). Models without matching capability rules are excluded from capability-based agents.

### Example Log Output

Auto-agent logs are emitted at debug level. Enable debug logging with `server.log_level: "debug"` or the `-verbose` flag:

```
DEBUG generated auto-agent agent=auto_reasoning description="Reasoning models with large context windows (≥128k context, supports reasoning)" strategy=fallback models=[claude-opus-4-5 deepseek-v4-pro gemini-2.5-flash]
DEBUG generated auto-agent agent=auto_coding description="Code-optimized models with tool calling capability" strategy=fallback models=[codestral-latest deepseek-v4-pro qwen2.5-72b-turbo]
DEBUG auto-agents summary total_agents=2 agents=[auto_coding auto_reasoning]
```

## Balanced Routing

When `auto_reorder_by_latency` is enabled and `routing_strategy` is `"balanced"`, targets are scored using a multi-dimensional formula:

```
score = (latency_normalized * latency_weight)
      - (cost_normalized * cost_weight)
      + model.score_bonus
      + capability_boost
```

- **latency_normalized**: `(maxLat - modelLatency) / (maxLat - minLat)` — higher = faster
- **cost_normalized**: `(modelCost - minCost) / (maxCost - minCost)` — lower = cheaper
- **score_bonus**: Per-model override from static registry or discovered metadata
- **capability_boost**: +0.1 per matching capability (tool_calls, reasoning, vision, content_arrays), -0.1 per mismatched capability

### Cost Tracking

When the OpenRouter provider is configured, pricing data is fetched from its `/v1/models` endpoint at startup. Static registry pricing (including time-of-day peak/cached rates) is merged into the catalog independently, so statically-priced models are billed and guarded without an external feed. Per-request costs are calculated from usage data (input/output/cached tokens) using `PricingEntry.CalculateCost()` — standard (off-peak) baseline by default, the peak pair inside a provider's `peak_windows`, and cache-hit tokens at the model's `cached_input_cost_per_1m` — and recorded in `CostTracker` (microUSD internal precision). The `max_cost_per_request` guard estimates at the peak rate (worst case). See [COST_MODEL.md](COST_MODEL.md).

Cost data is also exposed via the `/statsz` endpoint (`cost_model` section plus per-model totals) and in the `/v1/models` response; the per-window split is in `nenya_cost_micro_usd_total{model,window}`.

## `/v1/models` Response Fields

The model catalog endpoint includes capability and pricing metadata when available:

```json
{
  "id": "claude-sonnet-4-5",
  "object": "model",
  "owned_by": "anthropic",
  "context_window": 200000,
  "max_tokens": 8192,
  "supports_vision": true,
  "supports_tool_calls": true,
  "supports_reasoning": false,
  "input_cost_per_1m": 3.0,
  "output_cost_per_1m": 15.0,
  "peak_input_cost_per_1m": 6.0,
  "peak_output_cost_per_1m": 30.0,
  "cached_input_cost_per_1m": 0.3
}
```

## Processing Pipeline Order

| Step | Action                             | Condition                                                                                                                                                                                    |
| ---- | ---------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 1    | **Response cache lookup**          | if enabled (bypass entire pipeline on hit)                                                                                                                                                   |
| 2    | **MCP auto-search**                | if agent has `mcp.auto_search`                                                                                                                                                               |
| 3    | **MCP tool injection**             | if agent has MCP servers                                                                                                                                                                     |
| 4    | **Prefix cache optimizations**     | pin system messages, sort tools                                                                                                                                                              |
| 5    | **Agent system prompt injection**  | if agent has prompt and no system message exists                                                                                                                                             |
| 6    | **Tier-0 regex redaction**         | secret patterns via `bouncer` (interceptor priority 10)                                                                                                                                      |
| 6a   | **Untrusted-content spotlighting** | if `governance.spotlight.enabled` (priority 12)                                                                                                                                              |
| 6b   | **Prompt-injection detection**     | if `governance.injection.enabled` (priority 15; sanitize or strict reject, optional tier-2 escalation)                                                                                       |
| 6c   | **Shannon entropy redaction**      | if `bouncer.entropy_enabled` (priority 20)                                                                                                                                                   |
| 7    | **Text compaction**                | normalize, trim, collapse blanks                                                                                                                                                             |
| 8    | **Stale tool call pruning**        | if `prune_stale_tools` enabled                                                                                                                                                               |
| 9    | **Thought pruning**                | if `prune_thoughts` enabled                                                                                                                                                                  |
| 10   | **Window compaction**              | if enabled and threshold exceeded                                                                                                                                                            |
| 11   | **Engine interception**            | 3-tier summarization: redact → entropy → TF-IDF relevance → engine summarization (with fallback chain); priority 50, governed by `bouncer.fail_open`                                         |
| 12   | **Token budget trimming**          | if the hard limit (explicit `hard_limit_tokens` or the derived `min(max_context / 4 * 3, max_context - effective_output)`) is exceeded (drop oldest messages, truncate next with middle-out) |
| 13   | **Format-aware body conversion**   | if model has `format: "anthropic"`                                                                                                                                                           |
| 14   | **JSON minification**              | final body compaction                                                                                                                                                                        |
| 15   | **Response cache store**           | if enabled                                                                                                                                                                                   |
| 16   | **MCP auto-save**                  | if agent has `mcp.auto_save` (async)                                                                                                                                                         |

### Best-Effort Pipeline

The content pipeline (steps 2–9) is best-effort **by default**: if a token-saving step fails (e.g., TF-IDF scoring), the gateway logs a warning and proceeds. Security preprocessing is fail-closed: the redaction/entropy/spotlight/injection interceptors declare `Strict()` — an operational fault in one of them aborts the request with 503 `error_kind=internal_error` rather than forwarding unprocessed content, and enforcement decisions (`RejectError`) always return 403 with their specific `error_kind`. The bouncer engine call follows `bouncer.fail_open`: `true` (default) forwards the original payload when the engine fails; `false` rejects the request with 403 `error_kind=bouncer_error` — oversized content must not reach upstream unsummarized.

## Configuration Notes

- **JSON with Comments**: Configuration files support `//` and `/* */` comments
- **External Prompts**: System prompts can be inline (`system_prompt`) or external files (`system_prompt_file`). Relative paths resolve against the working directory; absolute paths are validated against the config root (the loaded config file's directory, overridable with `CONFIG_DIR`) and rejected when outside it
- **API Format Abstraction**: Supports `"ollama"` (native `/api/generate`) and `"openai"` (compatible `/v1/chat/completions`) formats
- **Provider Adapters**: Provider-specific wire format differences are handled by the adapter system. See [`ADAPTERS.md`](ADAPTERS.md) for details.
- **Circuit Breaker**: Each agent+provider+model combination has an independent circuit breaker. See [`ARCHITECTURE.md`](ARCHITECTURE.md#circuit-breaker) for the state machine.

## Configuration Validation

Run `nenya -validate` to validate the configuration file or directory without starting the server:

- Checks required fields (server, providers, agents)
- Validates JSON syntax and field types (string for url, integer for ports, boolean for flags)
- Validates enum fields (truncation_strategy, routing_strategy, cost_mode, auth_style, etc.)
- Reports file-level errors (invalid JSON files, missing files)
- Does not ping providers or validate API keys (requires secrets)

### Example:

```bash
./nenya -validate
```

## `mcp_servers`

MCP server connections for tool integration. Each key defines a named MCP server endpoint.

```json
{
  "mcp_servers": {
    "memory": {
      "url": "http://localhost:6060",
      "timeout": 30,
      "keep_alive_interval": 30
    }
  }
}
```

| Field                 | Type   | Default  | Description                        |
| --------------------- | ------ | -------- | ---------------------------------- |
| `url`                 | string | required | MCP server HTTP+SSE endpoint. Validated at boot/`-validate`/reload (NENYA-183): must be absolute `http`/`https` with a host and no embedded credentials, and plaintext `http` is refused for non-local hosts (loopback, private, `localhost`, and the unspecified `0.0.0.0`/`::` bind addresses are allowed; link-local/metadata ranges are not "local"). Redirects are followed only within the configured origin and scheme, and the negotiated SSE endpoint must match the configured origin and scheme. Validation refuses any URL userinfo outright; `nenya describe --json` additionally redacts userinfo it finds in a stale or invalid document (NENYA-295). |
| `headers`             | object | —        | Static headers sent on every MCP request (the credential surface). Values are redacted from `nenya describe --json`; `config set` preserves a file's existing permissions (new files default to `0644`), so `chmod 600` the config file if it carries a token. |
| `required_headers`    | array  | —        | Header names that must carry a non-blank value for this server to be usable (NENYA-183). A server missing one is never connected, and a request whose agent selects it fails closed with `503 error_kind=mcp_unavailable` instead of silently running without its tools (a key whose `allowed_tools` grant cannot reach the server is unaffected). A credential the server refuses at runtime (401/403) marks it unusable for a 60-second cooldown; `/statsz` lists the unusable servers and the reason. |
| `timeout`             | int    | `30`     | Request timeout in seconds         |
| `keep_alive_interval` | int    | `30`     | SSE keep-alive interval in seconds |
| `allowed_hosts`       | array  | —        | Tool-argument URL-policy exceptions (`mcp_guard`); it does not relax the server's own origin policy. |

## Migration Guide

### Migrating from `security_filter` (pre-v1.0)

| Old Key                  | New Key                |
| ------------------------ | ---------------------- |
| `security_filter`        | `bouncer`              |
| `patterns`               | `redact_patterns`      |
| `output_enabled`         | `redact_output`        |
| `output_window_chars`    | `redact_output_window` |
| `skip_on_engine_failure` | `fail_open`            |

The engine no longer defaults to `ollama`/`qwen2.5-coder`.

Validate your configuration without starting the gateway:

```bash
./nenya -validate
```

This checks:

1. Ollama engine health (if `bouncer` is enabled and engine is `ollama`)
2. Provider API endpoint reachability
3. API key validity
4. Model registry integrity (validates every `ModelRegistry` entry has a non-empty provider and non-negative limits)

> **Note**: On hot reload (`systemctl reload nenya`), only config structure is validated — provider reachability checks are skipped to prevent transient issues from blocking reloads.

## Secrets

API keys and client tokens are loaded from a JSON file via systemd credentials (`CREDENTIALS_DIRECTORY`). See [`SECRETS_FORMAT.md`](SECRETS_FORMAT.md) for the full format.
