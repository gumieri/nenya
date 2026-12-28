# Architecture

Companion documents: [CONFIGURATION.md](CONFIGURATION.md) (every
operator surface), [SECURITY.md](SECURITY.md) (deployment security),
[ADAPTERS.md](ADAPTERS.md), and the data-flow threat model
[THREAT_MODEL.md](THREAT_MODEL.md) (STRIDE + LINDDUN over the
gateway's channels, with each mitigation mapped to its shipping
phase).

## Package Dependency DAG

```
netutil, jsonschema, tracing, audit, config, pseudonym -> tiktoken, security, version, util, oauth -> infra -> auth -> pipeline -> stream -> resilience -> billing -> mcp -> adapter -> discovery -> providers -> routing -> local -> gateway -> mcpproxy -> proxy
```

Each layer may only import from layers to its left — enforced by `TestDocsDAGMatchesImportOrder` against the runtime import graph (`internal/gateway/docs_dag_test.go`), so this map cannot drift silently. `netutil` (outbound transport policy helpers) and root `config` are the shared foundations; `util` imports root `config`, so it sits right of it. Leaf dependencies (`netutil`, `jsonschema`, `tracing`, `tiktoken`, `security`, `version`) are stdlib-only. `oauth` (b5288a01, part 1) — the upstream MCP OAuth client primitives (RFC 8414 discovery, RFC 7636 PKCE, RFC 7591 DCR, the AES-256-GCM sealed token store) — imports `util`, so it sits right of it in the second layer rather than among the stdlib-only leaves. `jsonschema` sanitizes tool schemas for cross-provider transport (NENYA-172). `tracing` provides OTel-lite request tracing (W3C traceparent propagation + stage spans exported as slog records). `audit` (NENYA-362) is stdlib-only too — the tamper-evident redaction audit log, wired only from the entrypoint, which owns the file path and lifecycle (boot open, reload reuse via the carried gateway field, shutdown close). The `local` package manages Ollama model lifecycles; `auth` (RBAC, account pools, key usage) sits right of `infra`; `billing` builds on `resilience` backoff/retry state. `mcpproxy` (package path `internal/proxy/mcp`, DAG token `mcpproxy`) hosts the MCP subsystem extracted from `proxy` — tool injection, the multi-turn tool loop, the buffered dispatch core, the tool-result vision gate, usage recording — talking to the proxy through the `mcpproxy.Host` seam. Packages outside the runtime DAG by design: `testutil` (test-only helpers) and `ssefixtures` (deterministic SSE/chat fixture corpus for the hot-path benchmarks, 5a8943f0). `pseudonym` — the C010 reversible-pseudonymization package — left the out-of-DAG list in C020 (NENYA-357): it is now a stdlib-only leaf (leftmost layer, like `netutil`/`config`), wired into the pipeline (request-side interceptor, priority 11), the gateway (derived restore map), and the proxy (response-path restore through the egress guard's hold-back engine). The release-contract drift guards that enforce this document's claims live in `internal/gateway` (DAG coverage + import order, `.goreleaser.yml`/`install.sh`/`CONTRACT.md` §7 alignment) and `config` (public-surface JSON tags); the dist-artifact verifier was removed with the releasecontract package (NENYA-334).

## Package Overview

| Package                | Responsibility                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| ---------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `cmd/nenya/`           | Entry point, server bootstrap with graceful shutdown                                                                                                                                                                                                                                                                                                                                                                                                                                                                                            |
| `internal/audit/`      | Tamper-evident redaction audit log (NENYA-362): append-only hash-chained JSONL entries recording THAT redactions happened (agent, surface, count — never content), boot-time chain continuity across restarts/reloads, torn-tail tolerance, chain verifier + `audit-verify` subcommand |
| `internal/util/`       | Shared utilities: overflow-safe integer arithmetic, ID generation, string formatting, error helpers, retry primitive (`DoWithRetry`)                                                                                                                                                                                                                                                                                                                                                                                                            |
| `internal/tiktoken/`   | cl100k_base BPE token counter for prompt token estimation (zero external dependencies)                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `config/`              | Configuration types, JSON loading, model/provider registries, defaults, validation, engine reference resolution                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| `internal/infra/`      | Structured logging, thought signature cache, Prometheus metrics, rate limiter, usage tracker, latency tracker (sorted-buffer median with incremental insertion), response cache, structured errors (`ErrorKind`, `ErrorResponse`)                                                                                                                                                                                                                                                                                                               |
| `internal/discovery/`  | Dynamic model catalog discovery from upstream providers, three-tier merge (config > discovered > static), per-provider response parsers                                                                                                                                                                                                                                                                                                                                                                                                         |
| `internal/stream/`     | SSE transforming reader, sliding window stream filter, ExfilGuard output URL policy, egress canary watcher                                                                                                                                                                                                                                                                                                                                                                                                                                      |
| `internal/pipeline/`   | Client classification, code fence detection, interceptor chain (Redact/Spotlight/Injection/Entropy/TF-IDF/Bouncer — security stages fail closed), tier-0 regex secret redaction, prompt-injection detection with optional LLM escalation, untrusted-content spotlighting, Shannon entropy redaction, TF-IDF relevance-scored truncation, middle-out truncation (code-boundary-aware for IDEs), text compaction, stale tool call pruning, thought pruning, context window compaction, engine calls with fallback chains, canary token generation |
| `internal/jsonschema/` | Stdlib-only tool-schema sanitizer (NENYA-172): dialect-keyword stripping, lossless round-trip, `$ref` inlining with a cycle cap, boolean-subschema normalization, type inference, regex validation (Unicode property escapes dropped), NUL/C0 stripping, depth/property caps, and provider-safe tool-name normalization |
| `internal/mcp/`        | MCP client (HTTP+SSE transport, retry, host pinning) plus the tool-call argument guard: minimal JSON-schema validation, argument size cap, URL destination policy with per-server allowlists, and lossless tool-schema decode + sanitized injection                                                                                                                                                                                                                                                                                                                                                    |
| `internal/resilience/` | Circuit breaker with Closed/Open/HalfOpen states, exponential backoff                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `internal/providers/`  | Provider capability specs (stream_options, auto_tool_choice, content_arrays), per-provider sanitization, response transformers                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `internal/adapter/`    | Provider Adapter pattern: request mutation, auth injection, response mutation, error classification, bidirectional OpenAI↔Anthropic format conversion                                                                                                                                                                                                                                                                                                                                                                                          |
| `internal/routing/`    | Dynamic provider resolution, agent fallback chains, latency-aware reordering with jitter (thundering herd prevention), upstream request transformation, API key injection, format detection                                                                                                                                                                                                                                                                                                                                                     |
| `internal/local/`      | Local Ollama model lifecycle management: GPU load/unload, session tracking with LRU eviction, startup preloading                                                                                                                                                                                                                                                                                                                                                                                                                                |
| `internal/gateway/`    | NenyaGateway struct, HTTP client configuration, token counting, MCP client initialization, MCP tool index                                                                                                                                                                                                                                                                                                                                                                                                                                       |
| `internal/billing/`    | Billing-aware routing: quota tracking, spend limits, account selection                                                                                                                                                                                                                                                                                                                                                                                                                                                                          |
| `internal/auth/`       | Authentication (token validation, RBAC enforcement with agent scoping and endpoint allowlists)                                                                                                                                                                                                                                                                                                                                                                                                                                                  |
| `internal/security/`   | Secure memory: mlock-protected token storage, read-only sealing, core dump prevention                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `internal/version/`    | Build metadata injection: version, commit, build time                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| `internal/proxy/`      | HTTP handlers, content pipeline orchestration, upstream forwarding with retry, transparent SSE streaming, MCP multi-turn tool call loop, buffered SSE response, empty-stream detection with SSE error payload, structured error normalization                                                                                                                                                                                                                                                                                                   |

## Request Lifecycle

```
Client Request
  │
  ├─ POST /v1/chat/completions
  │   ├─ Auth check (Bearer token)
  │   ├─ RBAC enforcement (agent scoping, endpoint allowlists, role-based permissions)
  │   ├─ Parse JSON body, extract model, detect source format (OpenAI/Anthropic)
  │   ├─ Classify client (IDE detection via User-Agent)
  │   ├─ Resolve agent or provider
  │   ├─ Response cache lookup (if enabled)
  │   │   └─ HIT → replay cached SSE, done
  │   ├─ MCP auto-search (if agent has mcp.auto_search, queries MCP server)
  │   │   └─ Inject relevant context as system message before last user message
  │   ├─ MCP tool injection (if agent has MCP servers configured)
  │   │   ├─ Inject MCP tools as OpenAI function tools into request
  │   │   └─ Inject system prompt instructing LLM to use MCP tools for memory retrieval
  │   ├─ Content pipeline (security interceptors fail closed — see Interceptor Chain):
  │   │   ├─ Prefix cache optimizations
  │   │   ├─ Interceptor chain execution (priority order):
  │   │   │   ├─ RedactInterceptor (Priority 10): Tier-0 regex secret redaction (flat on text surfaces; JSON-aware on tool-call arguments — decode-matches escaped secrets, NENYA-348; confusable candidate matching on all surfaces — invisible separators skipped, fullwidth/NBSP/typographic folds, NENYA-349)
  │   │   │   ├─ SpotlightInterceptor (Priority 12): untrusted-content enveloping
  │   │   │   ├─ InjectionInterceptor (Priority 15): prompt-injection detection
  │   │   │   ├─ EntropyInterceptor (Priority 20): Shannon entropy redaction
  │   │   │   ├─ TFIDFInterceptor (Priority 30): TF-IDF relevance-scored truncation
  │   │   │   └─ BouncerInterceptor (Priority 50): 3-tier engine interception (soft/hard limits)
  │   │   ├─ Text compaction (skipped for IDE clients)
  │   │   ├─ Stale tool call pruning (if enabled, skipped for IDE clients)
  │   │   ├─ Thought pruning (if enabled — strip <think.../think> reasoning blocks. reasoning_content field is preserved in shared pipeline and stripped per-target for non-reasoning providers)
  │   │   ├─ Window compaction (if enabled)
  │   │   ├─ Token budget trimming (if enabled, trims oldest messages to fit context window)
  │   │   └─ JSON minification
  │   ├─ MCP routing decision:
  │   │   ├─ Agent has MCP tools → MCP multi-turn loop (see below)
  │   │   └─ No MCP tools → standard forwarding (see below)
  │   └─ Standard forwarding (no MCP):
  │       ├─ Agent fallback loop:
  │       │   ├─ Circuit breaker check (skip if Open/ForceOpen)
  │       │   ├─ Circuit breaker re-check before send (skip if tripped during queue wait)
  │       │   ├─ Rate limiter check
  │       │   ├─ adapter.MutateRequest() (payload transform)
  │       │   ├─ adapter.InjectAuth() (header signing)
  │       │   ├─ HTTP POST to upstream
  │       │   ├─ Error classification (adapter.NormalizeError)
  │       │   │   ├─ ErrorRetryable → exponential backoff, retry
  │       │   │   ├─ ErrorRateLimited → cooldown, retry with delay
  │       │   │   ├─ ErrorQuotaExhausted → long cooldown
  │       │   │   ├─ ErrorContextExceeded → context-limit retry with summarization
  │       │   │   └─ ErrorPermanent → try next target (or return error if no more targets)
  │       │   └─ On success → circuit breaker.RecordSuccess()
  │   └─ MCP multi-turn forwarding:
  │       ├─ Buffer upstream SSE response completely
  │       ├─ Extract tool_calls from response
  │       ├─ Partition into MCP tools vs client tools:
  │       │   ├─ Has MCP tools → execute via MCP client (parallel), append results, re-send
  │       │   ├─ Has client tools only → replay to client
  │       │   └─ Mixed → resolve MCP, re-send (LLM may re-request client tools)
   │       └─ Loop until: content response or max iterations reached
   │           ├─ Content response → replay to client
   │           └─ Max iterations → replay last response
   ├─ SSE stream pipeline:
   │       ├─ stallReader (300s idle timeout, 600s during thinking)
   │       ├─ SSETransformingReader (adapter.MutateResponse per chunk, thinking detection)
   │       ├─ Bidirectional format conversion (OpenAI ↔ Anthropic for Anthropic clients)
   │       ├─ OnContent callback (capture assistant response for memory storage)
   │       ├─ OnThinking callback (extends stall timer during reasoning phases)
   │       ├─ StreamFilter (blocked execution patterns)
   │       ├─ immediateFlushWriter (Flush after every Write)
   │       ├─ sseTeeWriter (capture for response cache)
   │       └─ Empty-stream detection (if enabled, emit SSE error payload on zero-byte response)
   │           └─ Async MCP auto-save (if agent has mcp.auto_save)
   │           └─ POST to MCP server with assistant content (best-effort, tool name configurable)
   ├─ GET /v1/models
  ├─ POST /v1/systemone (System One decision models — non-streaming JSON relay)
  ├─ POST /v1/embeddings
  ├─ POST /v1/responses (transparent passthrough, no content pipeline)
  ├─ /proxy/{provider}/* (arbitrary endpoint passthrough, auth injection, SSE auto-detect)
  ├─ GET /healthz (exempt from the reload-drain refusal — probe-safe, NENYA-215)
  └─ GET /statsz
```

**Streaming usage attribution (8c5722d1):** on streaming dispatches to stream_options-capable OpenAI-shape targets the gateway injects `stream_options.include_usage=true` — usage accounting (billing, statsz, TPM) never depends on client opt-in. OpenAI-shape clients therefore receive the standard terminal usage chunk (empty `choices` + `usage`) even when they did not ask; Anthropic-shape clients are unaffected (the converter consumes the frame), `openai-responses` targets carry usage natively (the injection gate excludes them), and incapable targets keep the strip.

## Interceptor Chain

The interceptor chain (`internal/pipeline/interceptor.go`) implements the **Chain of Responsibility** pattern. Execution is deterministic by priority (lower numbers run first). Failure semantics are per-interceptor: token-saving interceptors fail open (log + continue), security interceptors fail closed (abort the request with a structured error), and enforcement decisions (`RejectError`) always abort regardless of strictness. The chain-level `SetStrictMode` remains as a global fail-closed override for any interceptor error.

### Harness Envelope Exemption (NENYA-186)

Coding-agent harnesses splice imperative scaffolding into their own messages (`<system-reminder>`, `<env>`, `<command-*>`, `<additional_tools>`). `pipeline.ClassifyHarnessEnvelope` recognizes a surface as scaffolding only when its ENTIRE content (whitespace aside) is one or more well-formed envelopes, it arrives as a client-authored plain-string `system`/`user` message, and every detection on it is an imperative-wording category (hidden-text/encoded/custom carriers keep it actionable); the injection interceptor's `harnessExemption` then counts the detections for visibility but excludes the content from the tier-1 action and the tier-2 escalation excerpts — the classifier never judges harness wording as user content, and client instructions are never sanitized. The exemption is structurally bounded so it cannot bypass the scanner: tool-role/`function` output, assistant turns, multimodal arrays, unterminated or attribute-bearing tags, the spotlight-wrapped untrusted envelope, envelopes mixed with real user text, and tool-call arguments (always scanned and rewritten) all remain ordinary untrusted surfaces and still act. Exemptions are counted (`nenya_harness_envelopes_total{kind}`, injection `cleared`/`harness`). The dispatch funnel additionally normalizes harness payload quirks: conflicting duplicate spellings of one knob resolve to the canonical field (`routing.normalizeDuplicateParams` — token caps keep the smaller value and, when a target rule declares `token_field`, survive under that spelling, `nenya_duplicate_params_total{param}`) and top-level fields no format path consumes are reported (`routing.auditRequestFields`, `nenya_unknown_request_fields_total{format}` + a capped Warn log naming the fields).

### Stage Audit: Client-Driven vs Target-Driven (NENYA-179)

Every request-mutating stage in the dispatch funnel is classified by whose state decides it. **Target-driven** (the target's capabilities, provider spec, or executor discipline decide): model resolution and mapping, `applyProviderSanitize` (provider hooks), `SanitizePayload` capability gates (`stream_options`, `tool_choice`, reasoning stripping, content-array flattening), `applyParamCompatSanitize`, cache-key/breakpoint/salt injection, system-prompt hoisting, and the max-output clamp. **Target-agnostic protocol repair**: message ordering, empty-assistant content normalization (`routing.normalizeEmptyAssistantContent` — strict executors reject `content:""`/null beside `tool_calls`; omission is wire-legal everywhere — spec-true; no requires-content executor is known today, and one surfacing would need a param_compat-style opt-out — so the normalization is unconditional, and a bare empty assistant — content is its only field, including the bridges ordering repair itself inserts — keeps it), hop-by-hop header handling. **Pair-driven (client format × target executor)**: the harness normalization — `routing.normalizeTargetParams` resolves the surviving token-cap spelling from `param_compat`'s `token_field` (operator-declared; no built-in rename, because a model-ID prefix is not evidence about the executor behind it), moves a cap onto the field the executor requires (logged), keeps the smaller cap when both spellings arrive, and coerces a JSON-decoded float cap to an integer for executors declaring `int_typed_params`, recording `nenya_param_coercions_total{param,client_format}`. `TransformDeps.SourceFormat` is the client axis and is **recorded, not decisive** (the surviving spelling is decided by the target rule alone); a tolerant target (no matching rule) keeps the client's value shape and spelling untouched. Two cap-plumbing gaps are closed independently of configuration: the Anthropic conversion and `util.EffectiveOutputTokens` read BOTH spellings, so a cap can never be dropped, inflate to the conversion default, or escape the output reservation merely because of its name. The CLIProxyAPI regression class (v8.0.5→v8.0.13) — coercion keyed on the client alone breaking against a strict-typed target — is exactly what the pair keying prevents.

### Interface

```go
type Interceptor interface {
    Name() string
    CanHandle(ctx context.Context, req *InterceptRequest) bool
    Process(ctx context.Context, req *InterceptRequest) (*InterceptResult, error)
    Priority() int
}

// Optional extension: implement to declare fail-closed semantics.
type StrictInterceptor interface {
    Interceptor
    Strict() bool // true: operational Process errors abort the request
}
```

### Registered Interceptors

| Priority | Interceptor            | File                                         | Purpose                                                                                                                                                                                                     | Error semantics                                                                                                                                                                                            |
| -------- | ---------------------- | -------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 10       | `RedactInterceptor`    | `internal/pipeline/redact_interceptor.go`    | Tier-0 regex pattern matching for secrets, tokens, and credentials across the entire payload (the operator's `secrets.secret_values` literal list compiles into exact-match patterns alongside the presets, NENYA-350); the tool-call arguments surface runs the JSON-aware redactor alone (NENYA-348): valid-JSON arguments are escape-decoded for matching and split into their maximal in-literal runs, each run replaced with the label (per-run splitting subsumes the flat semantics for in-literal matches — non-JSON arguments degrade to the flat pass); a rewrite that breaks JSON validity neutralizes the arguments wholesale (existing guard); tool-RESULT content stays flat (documented boundary). Every text surface ALSO runs the confusable candidate pass (NENYA-349): when the text contains invisible separators (zero-width spaces/joiners, direction marks, BOM), fullwidth forms, NBSP/ideographic spaces, or typographic dashes, a normalized candidate (invisibles skipped, foldables mapped to ASCII) is matched instead and each match maps back to the original span — label included, so the evasion characters are removed with the secret; checksum validators judge the folded ASCII (a non-Luhn NBSP-separated sequence stays untouched); clean text pays a fast-path scan only                                                                                                                                                                                                                | **Strict** (fail-closed) — secret redaction must not fail silently                                                                                                                                         |
| 12       | `SpotlightInterceptor` | `internal/pipeline/spotlight_interceptor.go` | Untrusted-content enveloping (`spotlighting`) of tool-role history                                                                                                                                          | **Strict** (fail-closed)                                                                                                                                                                                   |
| 15       | `InjectionInterceptor` | `internal/pipeline/injection_interceptor.go` | Deterministic prompt-injection detection: warn+sanitize by default, per-agent strict rejection (`RejectError`, 403 `injection_detected`); tier-2 escalation failures fall back to the deterministic verdict | **Strict** (fail-closed on unexpected faults)                                                                                                                                                              |
| 20       | `EntropyInterceptor`   | `internal/pipeline/entropy_interceptor.go`   | Shannon entropy redaction — identifies and redacts high-entropy strings (potential secrets)                                                                                                                 | **Strict** (fail-closed)                                                                                                                                                                                   |
| 30       | `TFIDFInterceptor`     | `internal/pipeline/tfidf_interceptor.go`     | TF-IDF relevance scoring — prunes content blocks by relevance to user query when `governance.tfidf_query_source` is set                                                                                     | Fail-open (token-saving)                                                                                                                                                                                   |
| 50       | `BouncerInterceptor`   | `internal/proxy/bouncer_interceptor.go`      | Engine interception: summarization + redaction above the soft limit, trim above the hard limit                                                                                                              | Governed by `bouncer.fail_open` (default `true` = skip on engine failure; `false` = `RejectError` 403 `bouncer_error` — on engine failure/empty output, or oversized rich/non-string last-message content) |

### Execution

`InterceptorChain.Execute()` walks interceptors in priority order. Each successful interceptor mutates the request's `Payload` map in-place. On error: `*RejectError` (policy decision) aborts immediately with 403; an operational error from an interceptor whose `Strict()` is true (or under chain-level `StrictMode`) aborts with `*StrictError`, rendered by the proxy as 503 with `error_kind=internal_error`; other operational errors log a warning and fall through (fail-open). Context cancellation is checked at each interceptor boundary.

### Abort Error Types

- `RejectError` (`{Err, Kind, Message}`) — an enforcement _decision_ (e.g. strict injection rejection, bouncer fail-closed). Rendered as 403 with the producer's `error_kind`. Never carries the interceptor error metric (decisions are not faults).
- `StrictError` (`{Err, Kind, Interceptor, Message}`) — an operational failure under fail-closed semantics. Rendered as 503 `internal_error`; the interceptor error metric IS recorded (faults must be observable).

**Known limitation (closed by NENYA-136):** MCP multi-turn loops append tool-result messages to the conversation and re-dispatch. Those appended messages never pass through the request-time interceptor chain, so the loop re-scans them through the deterministic security subset (`gw.MCPSecurityChain`: redact, entropy, tier-1 injection) before every re-dispatch — `rescanAppendedMessages` in `internal/proxy/mcp_loop.go`. Spotlighting (applied by the MCP path itself) and the canary/exfil egress defenses cover the same surface; token-economy stages (TF-IDF, bouncer) deliberately do not re-run. Strict-mode injection rejections and strict operational failures abort the loop with a structured client error, matching the request-path fail-closed semantics.

### InterceptRequest / InterceptResult

`InterceptRequest` carries the full payload, parsed messages slice, canonical agent identity (`AgentName`, falling back to the payload's `model` field), the resolved agent config (`Agent *config.AgentConfig`, nil-safe), client profile, soft/hard limits, and current token count. `InterceptResult` returns the modified payload, a truncated flag, new token count, reason string, and skip flag.

### Metrics

Each interceptor reports duration, error count, and applied count via Prometheus metrics (`nenya_interceptor_duration_seconds`, `nenya_interceptor_errors_total`, `nenya_interceptor_applied_total`).

## Advisory Judgment Layer

The content pipeline is deterministic by default. On top of it, Nenya exposes a
**typed advisory-judgment layer** (`internal/pipeline/judge.go`): bounded,
fail-closed LLM adjudications at specific ambiguous bands and buffered
checkpoints. The layer never replaces the deterministic tier — it can only
strengthen its verdict.

### Design rules

- **Code-owned, engine-agnostic contracts.** A `JudgmentContract` fixes the
  versioned system prompt and the closed verdict enum; configuration selects
  only the engine and budgets (`governance.judgments.*`, `governance.tfidf_rerank`,
  `governance.spotlight.risk_tiers`). The advisory model is never assumed to
  emit provider-native structured output — the reply is parsed to the contract
  enum (or read structurally on the System One transport) and any parse failure
  is an operational failure.
- **Strengthen-only.** A judgment verdict may tighten (reject, block, datamark,
  keep) a deterministic decision, never loosen it. `OK == false` (engine
  failure, timeout, budget exhaustion, contract violation, truncated excerpt)
  always falls back to the deterministic tier-1 verdict.
- **Placement rule.** Judgments run only at ambiguous bands and buffered
  checkpoints — never per SSE delta. Streaming paths that cannot buffer (the
  raw streaming response, the MCP buffered replay) are deliberately out of
  scope.
- **Fail-closed parsing.** The verdict must be a member of the contract enum;
  a nonzero `Truncated` flag makes a favorable verdict inconclusive (the tail
  was never examined).

### Sites

| Site               | Tier-1 basis                                                     | Judgment role                                                                    |
| ------------------ | ---------------------------------------------------------------- | -------------------------------------------------------------------------------- |
| `summary_fidelity` | window summarization                                             | `insufficient` under `strict` replaces the summary with deterministic truncation |
| `egress_screen`    | ExfilGuard flag, canary hit, entropy redaction, flagged MCP args | `exfil` blocks (strict) or is recorded (log)                                     |
| `tfidf_rerank`     | TF-IDF keep/drop cutoff                                          | `relevant` rescues a borderline dropped block                                    |
| `spotlight_tier`   | marker/plain heuristics                                          | resolves the ambiguous band; fails closed to datamarking                         |
| `injection`        | deterministic detector score band                                | classifier can clear surfaces; never weakens tier-1                              |

### Transports

The Judge drives `CallEngineChainObserved`, so a site can chain multiple
engines (agent alias, `provider/model`, inline). A target whose provider
declares `api_format: "systemone"` receives the contract as a typed `choice`
question (TypeSafe Jev, or a local Laya sidecar) and its typed answer is read
structurally; chat targets in the same chain keep the chat transport. Typed
answers below `escalate_below_confidence` cascade to the next target —
**confidence routes, never decides policy**. The typed state is capped at 2048
bytes and only marks `Truncated` when the System One target answers. See
[SYSTEM_ONE.md](SYSTEM_ONE.md#4-advisory-judgment-transport-shipped).

### Self-loop guard

Because every engine target is an outbound HTTP call, configuration validation
rejects any engine/judgment target — primary URL or any `format_urls` value —
that points at the gateway's own listen address and a `/v1/*` or `/proxy/*`
path (`config.validateSelfLoopGuard`): such a target would make the gateway
proxy to itself and deadlock under load.

### Metrics

`nenya_judgments_total{judgment,verdict,engine}` and
`nenya_judgment_duration_seconds{judgment}` cover all sites; site-specific
outcomes add `nenya_summary_gate_fallbacks_total{action}`,
`nenya_exfil_detections_total{reason,action}`, `nenya_tfidf_rescues_total`,
`nenya_spotlight_tiers_total{tier,source}`, and
`nenya_judgment_cascades_total{judgment}`.

## Context-Limit Retry

When an upstream provider returns an HTTP 400 with a `context_length` or `max_tokens` error, Nenya can automatically retry with a summarized payload (`internal/proxy/retry.go:318`).

### Trigger

The error classification in `handleContextLimitError` (`internal/proxy/retry.go:318`) checks:

1. `util.IsContextLengthError(statusCode, body)` — inspects status code and body for context limit patterns
2. `governance.auto_retry_on_context_limit` — must be enabled (default: true in config)

### Flow

1. **Detection**: Upstream returns 400 with context-limit error body
2. **Summarization**: `attemptContextLimitSummarization` parses the original payload, extracts messages, and calls `summarizeMessages` which invokes `CallEngineChain` with the configured engine targets
3. **Single attempt**: Only one summarization is attempted per request to prevent loops (`summarized` flag on `retryLoop`)
4. **Engine fallback**: Uses the full engine fallback chain (local Ollama → remote provider), same as the Bouncer
5. **Retry**: If summarization succeeds, the summarized payload is re-sent through the standard `retryLoop`. If it fails, the original error is returned to the client

### Configuration

Controlled by `governance.auto_retry_on_context_limit` (boolean, default `false`). Requires at least one configured engine target in `bouncer.engine`.

### Metrics

- `nenya_context_limit_errors_total{agent, provider, model}` — incremented on each context-limit error
- `nenya_summarization_retries_total{agent, provider, model}` — incremented on successful summarization and retry

## Local Engine Lifecycle

The `internal/local/` package manages the lifecycle of local Ollama models, handling load/unload from GPU memory, session tracking, and LRU eviction.

### Architecture

```
EngineManager (internal/local/manager.go:13)
  ├─ SessionManager (internal/local/session.go)
  │   ├─ model-loading/unloading via Ollama API
  │   └─ session state per model (loaded, loading, failed)
  └─ LRU eviction when MaxSessions exceeded
```

### Key Design Decisions

**Standard routing path**: Local models are NOT routed through a separate code path. They flow through the existing `retryLoop` → `prepareAndSend` → `streamResponse` pipeline as standard `UpstreamTarget`s. The `SessionManager` only handles load/unload lifecycle; chat completions are proxied by the existing Ollama provider adapter and `OllamaTransformer`.

**Startup preloading**: `EngineManager.Startup()` (`internal/local/manager.go:37`) loads all models in `config.local_engine.startup_models` sequentially at gateway startup. Failures are logged as warnings — the gateway continues without the local model.

**LRU eviction**: When `MaxSessions` is reached and a new model needs loading, the oldest session is evicted via `evictLRU` (`internal/local/manager.go:106`). Eviction creates a 30s context timeout for unloading.

**Thread safety**: Two mutexes with strict ordering: `EngineManager.mu` is acquired BEFORE `SessionManager.mu` to prevent deadlocks. All exports are goroutine-safe.

**Lock ordering**: `em.mu` (EngineManager) → `sm.mu` (SessionManager). Must be maintained in all methods.

### Configuration

```json
{
  "local_engine": {
    "base_url": "http://localhost:11434",
    "max_sessions": 3,
    "timeout_seconds": 120,
    "startup_models": ["qwen2.5-coder:7b"]
  }
}
```

## Input-Side Final Gate (Dispatch Verification)

Operator tooling: `POST /v1/pipeline/preview` (NENYA-364, admin-only)
dry-runs the deterministic security stages — redact, tier-1 injection,
entropy, production priority order — over a caller-supplied body and
reports per-stage outcomes plus the payload that WOULD be dispatched,
with no upstream call and no engine invocation (tier-2 escalation
stripped from the preview; strict `would_reject` stops the preview
where production would stop). Preview runs use fresh sink-less
interceptor instances, so the production audit log and counters are
never polluted by simulated redactions.

The request-frame field policy (`governance.request_frame`,
NENYA-365) governs the frame itself: top-level fields no format path
consumes and operator-denied known fields (e.g. `metadata`) are
audited (default), stripped before the conversion, or refused with a
terminal 400 — see the CONFIGURATION row. The policy runs before any
gateway injection or conversion reads the frame; the block sentinel
bypasses the transform-failure fallback so the original body is never
dispatched anyway.

The package-hallucination advisory (`governance.package_advisory`,
NENYA-366, default OFF) observes model output on both the streamed
(chunk-wise, with a carried 256-rune tail window so a command split
across chunks still matches) and buffered paths, surfacing
install-command package references — pip/npm/yarn/pnpm/cargo/gem/go/
dotnet/composer — as `nenya_package_advisory_total{ecosystem}` plus a
capped per-request Warn. It is observe-only: output is never mutated,
nothing is blocked, and — the honest boundary — the gateway cannot
verify a package's existence offline; the advisory makes the
slopsquatting risk surface visible for downstream verification. Scope
boundary: model TEXT surfaces only — the tool-call execution channel
is unobserved (documented).

Every dispatch path — chat streaming/buffered, the MCP multi-turn loop's
re-dispatches, embeddings, responses, and the utility round-trips — funnels
through `buildUpstreamRequest` (`internal/proxy/chat.go`). NENYA-363 adds a
final verification pass there, over the MARSHALED body: the bytes that
actually leave the gateway, after every transform (interceptor chain, format
conversion, capability gates, cache injection, MCP tool-result appends).
`governance.dispatch_verify` (default OFF) scans those bytes with the
gateway's compiled secret patterns (presets + `secrets.secret_values`) — a
defense-in-depth net catching anything that survived all earlier structured
stages. Actions: `log` (metric + warn, body unchanged), `redact` (matched
splices the redaction label; a quote-spanning match that would corrupt the
marshaled JSON falls back to `log` — the guard never ships invalid JSON; a
replacement appends a structure-only entry to the NENYA-362 audit log,
surface `dispatch`), or `block` (refusal with `error_kind=dispatch_blocked`
before any upstream call; on the chat retry loop it is TERMINAL — the
content is what is blocked, failover cannot help — the embeddings and
systemone paths run a verification pre-check that short-circuits the
retry budget with the same structured 403 (a deterministic block must
not burn retries), while the MCP buffered
loop sweeps to exhaustion, each dispatch blocked the same way). Matched
text never reaches metrics, logs, or the audit sink (structure only:
counts and pattern indices). The chat loop logs the VERIFIED body at Debug
level, not the pre-verification one. MCP-loop SkipReason mapping boundary:
the buffered loop treats the block as a skip and ends at exhaustion (the
chat loop's terminal 403 is the documented primary behavior).

## Reversible Declared-Term Pseudonymization (NENYA-357)

`governance.pseudonym` (default OFF) wires the C010 spike package into the
runtime: declared terms (`terms[].value`, `terms[].kind`) are replaced with
deterministic pseudonyms in request message text before dispatch and
restored to the declared terms on response text — the model reasons over
`ORG-<hex12>`/`PER-<hex12>`/`DOM-<hex12>.invalid` shapes and never sees the
real values.

**Request side.** `PseudonymInterceptor` (priority 11 — after Tier-0
redaction, before spotlighting; strict: an operational failure aborts 503
rather than forwarding real values) patches message body text with ONE
fused regex pass — the C010 design input: a single automaton whose
alternation order (all exact alternatives longest-first, then all
inflected variants longest-first) reproduces the spike's two-pass merge
precedence exactly under RE2's leftmost-first semantics (a possessive of a
declared term patches the term and keeps `'s` natural; term+suffix
distinct words are counted unresolved and left verbatim; overlapping terms
prefer the longer declaration). The interceptor patches tool-role content
too and joins the MCP loop's deterministic rescan subset, so appended tool
results get the same scrub; tool-call ARGUMENTS are untouched (restore
there is C030). Patching is idempotent within a salt, so a conversation's
patched history is byte-stable across turns.

**Identity layer (C040).** Declared identities appear in structural
variants the exact-value matcher cannot see: `acmecorp.io` and
`acme-community.org` share the brand label of a declared `acme.com`;
`maria.silva@` and `acme-corp GmbH` are separator forms of declared
values. `ExpandIdentities` derives ALIAS terms at table build — separator
forms, domain SLDs, standalone name tokens (≥4 chars) — carrying a
Canonical pointer to their parent: they patch with the parent's
pseudonym (one mapping entry, byte-stable across forms) and restore to
the declared canonical form, so the fused scanner, the derived mapping,
and the response restore work unchanged. Ownership is deterministic
(first declaration of a lowercase form wins; a real term always beats an
alias). Variant spellings restore to the canonical form — a recorded
fidelity loss, like case variants. Accepted over-match boundary: token
aliases patch every word-bounded occurrence of the generated form — a
common-noun last name or generic brand token false-positives on generic
mentions, each restoring to the full canonical; the floors reduce, not
eliminate, this hazard.

**The mapping store is derived, not stored** — the C010 design input's
answer: pseudonyms are pure functions of (salt, kind, lowercase term), so
`pseudonym.DeriveMapping` precomputes the full pseudonym → declared-term
map from the configuration alone. Nothing persists: a restart with the
same salt reconstructs identical pseudonyms (restore continuity for free),
and the mapping is never logged, exported, or written — it shares the
salt's sensitivity and lifetime. Rotating the salt re-keys every pseudonym
and — measured in the C010 live run (0/3712 cached tokens) — wipes the
upstream prompt cache completely: rotation is a planned full re-ingest,
not an incidental cost. Patched prefixes cache exactly like plaintext
(100% cache-read retention turns 2–4, same run): the byte-stability that
makes rotation expensive is the same property that makes steady-state
caching free.

**Response side.** The derived map arms the egress guard's hold-back
engine (`ExfilGuard.SetPseudonymRestore`): restore composes FIRST in
`FilterContent` — on the merged fresh, where a pseudonym split across
deltas is whole — so the window, URL policy, hold, and splice all evaluate
the text the client will receive, and the held tail restores at Flush.
With exfil disabled but pseudonymization on, the guard is built in
hold-only mode (`DisableURLPolicy`, log action): no URL targets are
extracted or evaluated, no egress detections counted — the guard exists
purely to keep whitespace-free runs whole across deltas. Buffered bodies
restore through a walk that runs first among the response defenses (after
invisible-text normalization, before exfil/canary — the screens evaluate
what ships).

**Streamed tool-call arguments (C030).** Argument deltas carry the
pseudonyms the model echoes into tool calls; the executing client must
never see them. `ArgsRestorer` (internal/stream/args_restore.go) rewrites
argument-delta fields in place through a per-call-key hold-back whose hold
engages ONLY while the merged fragment stream ends with a proper prefix of
some mapping key — clean frames hold nothing and never re-encode. The
held raw tail flushes at the call's completion marker (Anthropic
content_block_stop, Responses output_item.done, OpenAI finish_reason —
plus a [DONE]-side safety net for streams that end without any completion
marker) as a synthesized args-delta frame in the stream's own wire shape,
composed ahead of the completion. Buffered bodies restore tool-call
arguments through the body walk (OpenAI arguments via the shared walk,
Anthropic tool_use input via a dedicated recursive visitor). Boundaries:
request-side client-supplied history arguments are NOT patched; the MCP
loop's buffered-SSE replay restores text but not argument frames (the
loop's tool calls execute gateway-side, so client-executable arguments do
not occur on that route — revisit if the loop ever relays
client-executable calls); JSON-escaped echoes don't match (cosmetic);
a stream aborted mid-call loses its held tail (≤23 bytes); a hostile
upstream emitting an early completion marker flushes that key's held tail
early (the same bounded accepted class as NENYA-205's spoofed-terminal
drain — ≤23 bytes orphaned as an unmatched suffix). Declared values are
validated free of quotes, backslashes, and control characters: the
canonical term splices into JSON-encoded tool-call arguments on restore,
and a JSON-special value would corrupt them.

**Accounting.** `nenya_pseudonym_terms_patched_total` (request-side
substitutions) and `nenya_pseudonym_restored_total` (response-side
restorations). Case-variant occurrences restore to the DECLARED casing (a
recorded fidelity loss); a pseudonym spanning a force-floor split of a
>4096-rune whitespace-free run slips through un-restored — cosmetic (the
shape reaches the client, never a real value). The salt is key material:
validation requires ≥16 characters when enabled, and operators treat it
like a credential.

**Route scope.** Pseudonymization runs where the interceptor chain runs:
the chat funnel (`/v1/chat/completions`, `/v1/messages`) and the MCP
loop's re-dispatches. `/v1/responses` (passthrough pipeline — no
interceptor chain) and the raw passthroughs (`/v1/embeddings`, `/proxy/*`,
`/v1/audio/*`, `/v1/images/*`, `/v1/files`, `/v1/moderations`,
`/v1/rerank`, `/v1/a2a`, `/v1/batches`) forward declared terms RAW
upstream while the feature is enabled — operators scope declared terms to
chat-routed traffic or accept the passthrough exposure explicitly (the
CONFIGURATION row documents the boundary alongside the sibling
`tool_egress` knob).

**Identifier-stem cloaking (C050, NENYA-360).** Beyond declared terms,
`governance.pseudonym.code` (default OFF, requires the section's salt;
declared terms are optional when only code cloaking is wanted) cloaks
PROJECT-SPECIFIC IDENTIFIER STEMS inside Go code surfaces, so the source
the model reads carries the project's names nowhere: fenced blocks tagged
`go`/`golang`, whole message content identified as a Go file (a
conservative head scan — comments, build lines, then a `package <name>`
clause before any other code line; a bare snippet needs a fence), and
string values inside tool-call `arguments` that pass the same test. The
scanner is `go/scanner` run with mode 0 — the standard library's own Go
lexer, so comments and string/rune literals are never tokenized (their
content can never cloak), keywords are distinct token kinds, and
fragments/diffs still scan. Fence pairing is cloak-local and starts at
the first fence line: a dangling trailing open fence (a truncated tool
result ending mid-block) extends to EOF and still cloaks, instead of
silently disabling fence coverage; a fence line with trailing tokens
(```go x) is not a fence line and its code does not cloak. Exemptions:
predeclared identifiers, the package clause name, PACKAGE QUALIFIERS —
an identifier whose successor is a selector dot AND that names an import
the surface declares (collected in a first pass; the only reliable
signal at token level, so `strings.Builder` keeps `strings` while a
receiver chain like `p.exactRe.FindAllStringIndex` still cloaks both the
non-import qualifiers and the members) — stems of three runes or fewer,
the `err`/`ctx`/`buf` stop-list plus the operator `stop_list`, and
already cloaked output. Shape preservation: underscore affixes and
conventional `Get/Set/Is/Has/New/Err` prefixes (stripped only at a case
boundary AND only at conventional casing — `ErrNoProvider` splits,
`Errorf`/`Errno`/`island` do not, `NEWX` is a constant, not a
constructor) survive around a deterministic stem rendering: `zz`+12-hex
in the occurrence's case class, SIX mutually distinct classes matching
the common Go casing families — `zz<hex>` (all-lower), `zZ<hex>`
(lower-camel), `Zz<hex>` (upper-camel), `zz_<hex>` (snake), `ZZ_<HEX>`
(screaming), `ZZ<HEX>` (all caps) — a reserved, LEGAL-IDENTIFIER shape
that makes the pass idempotent (re-sent history and the MCP rescan
recognize their own output) and the model's reasoning surface
compilable. The canonical restore spelling locks PER (stem, class), so a
stem seen as `DEFAULTTIMEOUT`, `defaultTimeout`, and `DefaultTimeout`
restores each spelling exactly (round-1 review fix — a single per-stem
canonical restored one class's spelling for every occurrence, producing
nonexistent identifiers). Renderings are pure functions of (salt,
lowercase stem, case class) — the C010 cache-stability property — with
same-hex collisions resolved by deterministic re-probing. Exotic
spellings WITHIN one class (a snake with inner caps, `foo_Bar`) share
the class rendering and restore to its first-seen canonical — the same
recorded fidelity trade as the declared patcher's case variants. The
emitted renderings ride a REQUEST-SCOPED map (`InterceptRequest
.StemMapping` → `ForwardOptions.StemRestoreMap`) merged with the derived
declared map at the three restore arming sites (egress hold-back guard,
`ArgsRestorer`, buffered walk): the response side cannot re-derive it,
but nothing persists — restart with the same salt and re-send the same
code and the same renderings re-derive byte-identically. Restore renders
the class's first-seen spelling in the occurrence's case class, so
exported/unexported never flips. The MCP STREAM-THROUGH path stands
down whenever the cloak stage armed (the renderings map grows mid-loop
as the rescan cloaks appended tool results — a request-start snapshot
cannot see that, so those requests keep the guarded buffered loop).
Recorded route boundary: the MCP loop's model-produced CLIENT-executable
tool-call arguments (the non-MCP partition) replay with the raw upstream
frames — pseudonyms and cloak renderings there reach the executing
client unrestored (the gateway cannot rewrite frames client tools
execute from without desynchronizing them; the chat funnel restores that
channel through the ArgsRestorer). The cloak occurrence count is
`nenya_cloak_stems_total`, and `nenya_cloak_token_inflation` histograms
the dispatched-vs-pre-chain estimate delta (NENYA-157's two measures) on
cloaked requests on BOTH the chat funnel and the MCP loop's dispatches —
the honest whole-chain delta, negative on trimming requests,
canary-inclusive. Measured: ~8.0 MB/s and ~5.3k allocs per ~16 KiB
fixture with the session rebuilt per request (first-seen assignment
included — `BenchmarkCloakStems`), the C020 scanner's band. Honest
limits, documented in the CONFIGURATION row: the model loses API
knowledge for renamed external members (no stdlib symbol table —
`strings.Builder` reads `strings.Zz…`; the `stop_list` is the operator's
lever for kept names); NEW code the model writes may redeclare a real
(cloaked, hence invisible) project name; naming-convention drift
(unconventional names cloak wholesale); a cloak-shaped real identifier
(`zz`+12 hex) would be skipped as already cloaked; an invented
case-class variant of a rendering restores as an unmatched suffix; the
restore tables scale with the rendering count (the guard counts via one
alternation pass above 16 keys — metric-skewed against the per-key
counter on nested renderings, replacement unaffected — the ArgsRestorer
indexes keys by first byte). The C020 flat-args boundary CLOSED with
this phase: JSON-decodeable arguments now take the declared-term patch
on their string values through the decode/re-encode pass (the same
channel C030 already restores), with `json.Number` values byte-verbatim
— a declared domain inside an argument's Go source no longer ships raw
while the identifiers next to it are cloaked. Non-UTF-8 or non-JSON
arguments degrade to the flat patch (a re-encode would persist decoder
U+FFFD repairs into untouched values); non-string `arguments`
(already-object form) skip both passes.

**Language packs (C060, NENYA-361).** `code.languages` extends the cloak
beyond Go to **Python**, **JavaScript/TypeScript** (one pack serves
js/ts/jsx/tsx — TypeScript is a superset at token level), and **Java**.
Absent/empty stays go-only — the C050 behavior is the default for every
existing operator, so surfaces never change shape across an upgrade.
Canonical config ids: `go`, `python`, `javascript`, `java` (the
vocabulary is closed and duplicate-free at load; unknown names reject the
config). The rendering core is untouched: same salt, same 48-bit hex, the
same six case classes and per-(stem, class) canonical restore — one stem
seen in a go fence and a python fence shares its hex (stem identity), and
each occurrence renders/restores in its own case class (python snake_case
renders `zz_<hex>`, JS camelCase `zZ<hex>`, Java PascalCase `Zz<hex>`).
The conventional-prefix rule is shared (JS `isValid` renders
`is`+`zZ<hex>`; snake names never split, so it is inert for python).

Zero external dependencies: the three packs use a HAND-ROLLED lexer
(`internal/pipeline/cloak_lang*.go`; the stdlib has no lexer for these
languages and tree-sitter is barred by the dependency rule). The lexer
contract is go/scanner-mode-0 analog: comments and plain strings skip
byte-exact and never tokenize; keywords never cloak; import/package
declaration lines copy VERBATIM and their bound names feed the Go
qualifier rule — an identifier followed by a selector dot that names an
import keeps its name (`np.zeros` keeps `np`; `acme_tools.registry`
keeps `acme_tools`; Java fully qualified `com.foo.Bar` keeps `com`),
while bare from-import usages are project state and cloak (uniform with
Go, where nothing is used bare). Language-specific: Python f-string
interpolation fields and JS template-literal `${...}` fields lex AS CODE
(depth-capped at 8; beyond the cap the field degrades to a raw
brace-counted copy) — an identifier inside an interpolation is as visible
to the model as one outside, and the delimiters themselves stay literal
syntax; JS regex literals use the standard lookahead heuristic (a `/`
after a value or `)`/`]` is division) so regex bodies never tokenize;
`$` is a JS identifier character; Python protocol dunders (any
`__name__`-shaped identifier) and `self`/`cls` are exempt, as are the
per-language builtin surfaces (Python builtins, JS runtime globals and
global constructors, java.lang types).

**Member-position exemption (C060 addition to the honest-costs
tradeoff).** Scripting languages route nearly every stdlib call through
members — `list.append(x)`, `rows.map(fn)`, `catalog.size()` carry no
project identity but are the model's whole API surface. Each pack
exempts a focused list of common stdlib METHOD names in MEMBER POSITION
only (identifier preceded by a selector dot): a project method named
like a stdlib one still cloaks when bare, and a stdlib spelling used as
a project variable cloaks too. Project members cloak as before; the
operator `stop_list` remains the lever for kept names. This SHRINKS the
C050's API-knowledge loss for the new languages without widening the
privacy surface.

File detection extends the conservative Go head scan, bounded like it
(4 KiB / 64 lines): Python (python shebang; import grammar —
comma-separated dotted paths with optional aliases, EOL-anchored; the
from-form with an EOL-comma name list or a parenthesized list; a `def`
with its paren; a `class` whose colon closes the line or whose base
list stays open; a decorator line only with decorator SHAPE plus a
following def/class — stacked runs allowed), Java (`package …;`,
`import …;`, a type declaration with its clause), JavaScript (import
grammar — a from-clause with a quoted module, a bare quoted module, a
named-import brace, or a multiline brace-open head; `export` only
followed by a declaration keyword or brace; use-strict; node-family
shebang; `require(` assignment). Prose guards (review-hardened, each
pinned with the repro): "@alice please review…" (decorator shape),
"import duties…" / "import the csv files…" (EOL-anchored lists),
"import (and adapt)…" (`import (` is NOT python grammar — only
from-imports parenthesize; the round-1 paren alternative tripped on
prose and package-less Go import blocks, routing them to the python
pack), "export the report…", "class hierarchy: …", "from here import
the config" (name lists are comma-anchored). Detection order is
strongest-first (Go → Java → Python → JS) over ENABLED packs only.
Recorded detection boundaries: sentence shapes that HAPPEN to match the
grammar (a line-initial "from <word> import <word>," followed by a
comma list) still detect; multiline python class bases detect only when
the paren stays open on the head line; js multiline imports detect via
the brace-open head; package-internal RELATIVE imports (`from . import
base`, `from .rel import helper`) do not trip detection — the module
grammar requires a leading identifier, so those files lose the
whole-file bonus surface (fences fully cover them; the conservative
miss is pinned).
Fence tags map per pack (`python`/`py`/`python3`; `js`/`javascript`/
`jsx`/`node`/`mjs`/`cjs`/`ts`/`typescript`/`tsx`/`mts`/`cts`; `java`);
a fence tag whose language is not enabled leaves its interior untouched
— the same surface an operator had before C060. A fence line that
CARRIES a tag is never a close: a truncated ```python block followed by
a ```java line re-pairs there (the python interior extends to just
before the java line, which opens its own block) — pairing is by tag
presence, so a tagless close still ends its block. Recorded boundaries:
string-literal contents never tokenize, so python `__all__ =
["RealName"]` entries, dict keys, and JS module-path strings keep their
names (same class as Go struct tags); `require('m')`-bound names in
CommonJS contribute no qualifier exemption (only ES import statements
parse — their bare usages cloak, conservative); a declaration region
ends at the grammar form's terminator, so a `)` inside a comment within
a parenthesized python from-import could end the verbatim region early
(the remainder cloaks — over-cloaking, never a leak); the exempt and
member surfaces are NAME-based, so a project variable sharing a builtin
or stdlib-method spelling keeps its name (the Go predeclared ambiguity
class — `list = []` in python or `scanner` in java keep their names).
Round-1 honest-costs additions: soft/contextual keywords (`match`,
`case`, `get`, `set`, `from`, `static`, `type`, `var`, `record`,
`yield`…) never cloak — a project identifier sharing a keyword spelling
keeps its name (the safe direction: code must keep working); python
stdlib decorators outside the exempt set (`@pytest.fixture`,
`@app.route`) and java annotations outside it (`@JsonProperty`,
`@Entity`) cloak — framework API knowledge the operator widens via
`stop_list`. Metrics are shared with C050 (`nenya_cloak_stems_total`,
`nenya_cloak_token_inflation` — the stem cap, mapping, restore
machinery, stream-through stand-down, and fail-closed 503 are all
language-independent). Measured per ~16 KiB fixture, session rebuilt
per request: Go ~7.9 MB/s / 5.3k allocs; Python ~9.6 MB/s / 5.1k
allocs; JavaScript ~8.7 MB/s / 7.9k allocs (template + regex fixture);
Java ~8.2 MB/s / 9.1k allocs — the same band as the C010/C020 patch
scanner.

## Output-Side Defenses (Stream Path)

The upstream SSE stream flows through pluggable egress filters before reaching
the client: provider response transformations (adapter system), the optional
**invisible-text guard** (NENYA-351 — running FIRST so stripping normalizes
the surfaces the later guards match against), the optional
**ExfilGuard** URL policy (markdown links/images and bare URLs, sliding-window
over deltas so a construct straddling chunk boundaries is still evaluated;
an optional DNS-reachability probe — `exfil_guard.dns_check`, default off —
flags a hostname that fails to resolve as `dns_unresolvable`, a fabricated
host, with per-host memoization (evicting on overflow) and a bounded
per-lookup timeout; allowlisted hosts are trusted and never probed;
enabling it means Nenya itself issues the DNS query, a tradeoff
documented in CONFIGURATION.md),
and the **canary tripwire** watcher (exact-substring echo of the per-request
marker). Both watch the `stream` and `buffered` channels and the tool-args
surfaces — the MCP request scan and, since NENYA-345, the reassembled
streamed response arguments. Both can terminate the response with a
structured SSE error frame (`error_kind=exfil_blocked` / `exfil_detected`)
or rewrite content in place (`strip` / log-mode scrubbing). The canary's
noise side is informational: vocabulary-only acknowledgments
(`nenya_canary_acknowledgments_total{channel}`) and verbatim reproductions
of the injection-sanitization placeholder
(`nenya_injection_marker_echo_total{channel}`, NENYA-460) are counted per
channel — each latched once per watcher/request — and both noise signals
emit one Info log per latch with kind/channel/agent/model/surface
attribution (no content excerpt). The echo signal rides the armed canary
watcher, so it is dark when the tripwire is disabled.
Buffered (non-streaming) bodies run the same policies via a full-body
inspection. Boundary (NENYA-349): the egress-side stream filter applies
the secret patterns with its own loop + `MatchValidator` and does NOT
yet run the JSON-aware or confusable candidate passes — those are
request-side; composing them on the response stream is tracked as its
own phase. One guard-blind spot is closed for observation: the guards visit
model text, so tool-call arguments delivered as streamed deltas — OpenAI
`delta.tool_calls[].function.arguments`, Anthropic
`input_json_delta.partial_json`, Responses `function_call_arguments.delta` —
reached the client with no observation surface at all (NENYA-344, Module A
Phase 010). The always-on streamed tool-call argument assembler
(`internal/stream/toolargs.go`) reassembles each call's name and arguments
across chunks on the raw provider-native surface (including Gemini's whole
`functionCall` parts and bare-JSON non-`data:` lines; the egress guards
themselves remain scoped to `data:`-framed lines — a pre-existing gap) and
drives a `ToolArgsObserver` with hold-bounded, rune-aligned, non-overlapping
slices plus a per-call completion signal. The 64-byte hold-back is sized to
the longest exact-substring token the guards match (the canary marker);
fragments stay contiguous and the live tail is withheld until completion, so
observers match at completion or retain a ≤hold-byte sliding window (the
mechanism the existing stream guards already use) — cap evictions carry the
withheld tail into the successor accumulator to keep that stream contiguous
across the boundary. It observes only — wire bytes are untouched, and
Phase 010 supports detection, metrics and tripwires, not retroactive
stripping.
Accumulation is bounded on every axis — per call (aligned with the MCP
guard's `max_arg_bytes` when set, clamped under the stream bound), per
stream (enforced on every append), and per concurrently-open call count —
with breaches surfaced (cap-eviction count + saturation Warn). Phase 020
(NENYA-345) registers the enforcing observers on this surface: a dedicated
ExfilGuard and canary watcher — separate sliding windows holding argument
bytes — with the same effective config as their text-path counterparts.
`log` (the default) records detections — the canary on the documented
`tool_args` channel, the URL policy by reason and action — and the stream
continues; `block` terminates the stream mid-detection through the
assembler (`ErrCanaryDetected` / `ErrExfilBlocked`): the detection chunk
and everything after it are suppressed, while bytes of the construct
forwarded in earlier chunks (up to the guard's withheld tail) cannot be
recalled; `strip` records the detection without redacting, because
retroactive redaction of forwarded bytes is impossible (a one-time warning
states it — an operator who needs argument content kept from the client
uses block). Guard tails are EOF-evaluated when the last observed call
completes and at stream end — on a stream read to scanner-done, a tail
verdict becomes the stream's terminal error (terminal framing already
forwarded before the verdict — a `[DONE]` or an injected gateway_error —
precedes it, so a strict client may only see the interruption); on a
canceled request the verdict is recorded but the client is already gone.
See [INJECTION_DEFENSE.md](INJECTION_DEFENSE.md#response-path-controls).

### Responses Endpoint Pipeline (NENYA-346)

The `/v1/responses` passthrough used to copy upstream bytes to the client
untouched — every defense above had an endpoint-shaped blind spot. With the
responses pipeline (default ON; `governance.responses_pipeline.enabled=false`
is the kill switch that restores the raw passthrough):

- **Request side**: a `POST /v1/responses` create request gets the canary
  marker injected into its `instructions` channel (the Responses
  system-context field) before dispatch — the twin of the chat path's
  trailing system message — so the response-side watcher watches a token the
  upstream actually saw. The idempotency key binds the marker-bearing body.
  A body that cannot carry the marker (non-object JSON, non-string
  `instructions`) dispatches unchanged with the tripwire disarmed for that
  request.
- **Streaming 2xx** (`text/event-stream`): the stream relays through the
  transforming reader with the full guard set — the text-path egress guards
  (secret/policy filter, ExfilGuard URL policy, entropy redactor, canary
  watcher on the `stream` channel) scan every frame inline BEFORE it is
  forwarded, and the tool-call argument assembler feeds the dedicated
  enforcing guards (identical A010/A020 wiring; Responses events are a
  first-class assembler feed via `feedResponses`). Responses text deltas
  (`response.output_text.delta` and friends — a TOP-LEVEL string `delta`)
  are first-class guard surfaces; argument deltas are excluded from the text
  surfaces (a mid-argument redaction would corrupt the reassembled JSON) and
  owned by the assembler instead. A guard verdict suppresses the carrying
  frame and terminates the stream with a Responses-shaped `event: error`
  frame (`code`/`error_kind` = `exfil_detected` / `exfil_blocked`); bytes
  already forwarded cannot be recalled. The upstream's own terminal events
  (`response.completed/failed/incomplete`) classify as a clean end — no
  gateway_error injection — and the guard's withheld tail drains after the
  complete terminal as a typed event frame (the raw-terminal drain that
  composes ahead of the converted terminal is reserved for the converting
  transformer path, where the terminal is one frame).
- **Buffered 2xx**: the JSON body's Responses output surfaces — message
  `content[]` parts (`output_text` text, refusal), `function_call`
  `arguments`, reasoning `summary[]` text — are scanned wholesale (strip
  rewrites in place, block replaces the reply with `403
  error_kind=exfil_blocked`; canary block replaces it with `403
  exfil_detected`). Unrewritten bodies are forwarded byte-verbatim; a
  rewrite re-encodes the parsed body. A non-JSON body gets the shape-agnostic
  raw-byte canary scan only. Bodies beyond the request-side body limit are
  refused rather than scanned unbounded; non-2xx error bodies pass through
  unscanned (their fidelity is diagnostic; model text lives in 2xx
  payloads).

Out of scope for this phase, deliberately: the advisory egress screen (LLM
judgment) does not run on this endpoint — the deterministic defenses do;
`function_call_output` items are tool output (untrusted content), not model
text, matching the chat walker's treatment of tool results; the buffered
scan caps at the request-side body limit (a larger response is refused, not
streamed past the guards).

### Content Policy on Non-Chat Endpoints (NENYA-352)

The deterministic security subset (gw.MCPSecurityChain — the same fail-closed
redact/entropy/injection interceptors the MCP loop's re-scan uses, escalation
disabled, nil chain fails open) also covers the non-chat endpoints' text
surfaces: `/v1/embeddings` scans the input string/array BEFORE the token
estimate (the TPM bucket charges the dispatched text); the JSON extension
endpoints (`/v1/audio/speech`, `/v1/moderations`, `/v1/rerank`) scan their
text fields (input, prompt, query, documents — arrays per element);
`/v1/audio/transcriptions` and `/v1/files` uploads scan multipart form
fields and text-decodable file parts (valid UTF-8, no NUL — batch JSONL,
plain text), with binary parts passing through byte-exact and the original
part Content-Type preserved on re-emission. Strict faults render 503,
injection rejections 403, and re-marshal failures fail closed (500) — a
policy-rewritten body never dispatches in the clear. `/v1/batches` create
references an uploaded file id (content scanned at upload; no text surface).
Files/batches remain passthrough for ids (NENYA-189). Recorded gaps:
binary content is never decoded (documented skip), and embeddings'
tokenized int-array inputs have no text surface.

### Tool-Capability Egress Policy (NENYA-353)

The response-side guards (ExfilGuard, canary, stream filter) watch what
flows BACK through the gateway; they cannot see a model copying sensitive
values into a networked tool's arguments — that traffic leaves from the
tool executor and never returns through Nenya. The tool-capability egress
policy closes the request side of that channel: when the interceptor chain
marked a request sensitive (the redaction interceptor matched a secret
pattern — `SecretsRedacted` — or the entropy interceptor redacted
high-entropy spans), the policy acts on the request's NETWORKED tool
declarations (tools that move data off-box: web search/fetch, HTTP
request tools, mail/chat relays) classified by NAME against globs
(`governance.tool_egress.networked_patterns`, `mcp.MatchesToolPattern`
semantics — the same matcher as the per-server tool policy; empty uses
built-in conservative defaults, a non-empty list replaces them). The
policy runs on the chat dispatch path (both wire routes share
`chainChat`) after the content pipeline — the only point where the
sensitivity signal exists — and before dispatch, covering client-declared
and gateway-injected (MCP) tools alike, and BEFORE the token recount so a
strip shrinks the payload the pre-dispatch guards judge. Actions:
`log` (default — warn + `nenya_tool_egress_events_total{action}`, zero
behavior change), `strip` (remove the networked declarations and a
`tool_choice` naming one — an emptied list deletes the `tools` field and
any `tool_choice` with it, since a choice without declarations is a
guaranteed upstream 400; prune the names from the injected-MCP
bookkeeping so the loop's execution gate answers a model-initiated call
to a stripped tool with the structured `[unavailable tool]` refusal —
the NENYA-162 machinery — rather than dispatching it; the injected names
were already advertised in the gateway-authored MCP system prompt, so
the refusal, not the declaration's absence, is what closes the
capability; `nenya_tool_egress_tools_stripped_total`),
`block` (403 `error_kind=exfil_blocked`). `governance.tool_egress.enabled`
is the kill switch (default ON — inert at the default action). Recorded
boundary: `/v1/responses` is not covered — its pipeline (NENYA-346) does
not run the interceptor chain, so it has no sensitivity signal to key on.

## Cost Model (Peak/Off-Peak & Cached Input)

Cost is a first-class, privacy-neutral signal: per-model rate cards
(`config.PricingOverride` → `discovery.PricingEntry`) carry a standard
(off-peak) input/output baseline, an optional peak pair, and an optional
cache-read input rate. Providers may declare peak windows in UTC
(`provider.peak_windows`, half-open, `weekdays_only` supported; DeepSeek
declares two weekday blocks). `CalculateCost(PricingUsage{Input, CachedInput,
Output, Peak})` prices cache hits at the cached rate, the remaining input and
output at the window rate, with per-dimension peak fallback and clamps
(tokens non-negative, cached ≤ input, rates ≥ 0).

Where it is used:

- **Billing** (`internal/proxy/usage.go`, `stream.go`): buffered and streaming
  paths resolve the window at the recording instant and record the split; the
  streaming path prices cumulative usage and records only the delta so chunk
  boundaries cannot misattribute the cached/uncached split.
- **Guard** (`internal/proxy/retry.go`): `max_cost_per_request` estimates at
  the peak rate (worst case, non-configurable).
- **Routing** (`internal/routing/targets.go`): the cost-weight signal uses the
  standard baseline so routing is time-invariant unless the operator sets
  `providers.<name>.peak_routing` (`"deprioritize"`/`"off"`; chat dispatch
  paths only — the guard sits ahead of the retry loop in
  `internal/proxy/peak.go`); peak/cached are display-only averages in
  `/v1/models`. A built-in window without peak rates (zai-coding-plan) still
  labels cost `window=peak` at standard rates inside the window, and built-in
  windows cannot be cleared (empty `peak_windows` inherits the built-in).
- **Discovery** (`internal/discovery/merge.go`): static registry pricing
  surfaces as catalog pricing on every merge path; an attached external feed
  (OpenRouter) overrides the baseline but never wipes static peak/cached.
- **Operator surface**: `nenya_cost_micro_usd_total{model,window}` (the label is the SERVED model when the upstream substituted and a rate card exists), `nenya_model_substitutions_total{requested,served}`,
  `nenya_cached_input_tokens_total{model,window}`, and the `/statsz`
  `cost_model` section.

See [COST_MODEL.md](COST_MODEL.md) for the contract and approximations.

## Structured Error Handling

Nenya uses a typed error system for client-facing diagnostics and internal retry decisions (`internal/infra/errors.go`, `internal/proxy/errors.go`, `internal/proxy/error_normalizer.go`).

### ErrorKind

The `ErrorKind` type (`internal/infra/errors.go:4`) categorizes errors into semantic classes:

| Kind                 | HTTP Mapping                                                                                                                                              | Description                                                                                             |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------- |
| `context_exceeded`   | 400                                                                                                                                                       | Upstream context-length exceeded                                                                        |
| `rate_limited`       | 429                                                                                                                                                       | Rate limit hit                                                                                          |
| `auth_failed`        | 401/403                                                                                                                                                   | Authentication failure                                                                                  |
| `model_not_found`    | 404                                                                                                                                                       | Model unavailable                                                                                       |
| `provider_timeout`   | 504                                                                                                                                                       | Upstream timeout                                                                                        |
| `user_request_timeout` | 408                                                                                                                                                      | Upstream 408: the request was delivered too slowly — the client's pacing fault, request-scoped, never retried or failed over (NENYA-488)                                  |
| `provider_error`     | 502                                                                                                                                                       | Generic upstream failure                                                                                |
| `network_error`      | 502                                                                                                                                                       | Transport-level failure                                                                                 |
| `payload_too_large`  | 413                                                                                                                                                       | Request exceeds size limits                                                                             |
| `invalid_request`    | 400                                                                                                                                                       | Malformed or invalid request                                                                            |
| `unsupported_combination` | 422                                                                                                                                                  | Well-formed request the gateway cannot serve as asked (e.g. an agent with no configured models)          |
| `bouncer_error`      | 403                                                                                                                                                       | Engine interception failure with `bouncer.fail_open=false`, or oversized rich content under fail-closed |
| `injection_detected` | 403                                                                                                                                                       | Strict injection policy rejection (`pipeline.RejectError`)                                              |
| `exfil_blocked`      | 403 buffered; SSE frame on the already-committed 200 for streams                                                                                          | ExfilGuard `block` action                                                                               |
| `exfil_detected`     | 403 buffered; SSE frame on stream; tool-result error (no HTTP status) for refused tool calls                                                              | Canary tripwire `block` action                                                                          |
| `internal_error`     | 503 for strict security-interceptor faults (`pipeline.StrictError`) and service-unavailable paths (shutdown, not initialized, no provider); 500 otherwise | Gateway internal error                                                                                  |

### Token Estimation

`NenyaGateway.CountRequestTokens` (`internal/gateway/gateway.go`) is the seed for the per-target input budget, the interceptor chain's soft/hard-limit comparisons, the window/bouncer triggers, and the pipeline's savings accounting, so it composes everything a request actually sends (NENYA-157):

- **Message text**: the cl100k_base BPE count (`internal/tiktoken`), with image placeholders excluded so an image is priced once.
- **Message framing**: 4 tokens per message (the role/delimiter overhead providers render around every turn).
- **Declarations**: each tool declaration and a `response_format` schema is serialized and counted, plus 8 tokens of framing each — the declarations are forwarded and rendered upstream, and were previously invisible to the estimate.
- **Images**: priced by pixel area with Anthropic's published `(width × height) / 750`, read from the container header inside the inlined base64 (`tiktoken.ImageTokens`: PNG IHDR, JPEG frame header, GIF screen descriptor, WebP VP8X/VP8L and simple-lossy `VP8 `) through a bounded 64 KiB probe — no pixel decode and no network. The result is clamped to `[85, 1590]`, and a remote URL, an unknown container, or an unreadable header (a JPEG whose metadata exceeds the probe) costs the documented default of 1105 rather than zero.

If the embedded vocabulary cannot be loaded, `CountTokens` answers with `tiktoken.EstimateByClass` instead of zero: the class-weighted estimator documented in `internal/tiktoken/doc.go` (letter/digit runs at ~5 characters per token, punctuation runs at ~3, one token per CJK/kana/hangul character, other non-ASCII one per two, emoji three plus one per modifier, space runs one per 20 with single word-separating spaces absorbed, and high-entropy alphanumeric runs — letter/digit-mixed, mostly-digit, or over-long — priced near one per two) that is calibrated against the real encoder. It errs toward over-estimation on the classes where that is achievable (indentation, prose, code, JSON) but is known to UNDER-estimate dense punctuation and some CJK, so it is a safety net, not a budget source of record — the real encoder answers whenever the vocabulary loads. Two further honest limits: `TrimPayload` counts its own text-only message measure (so an image is not priced on that path), and an image behind a remote URL costs the documented default 1105 with no way to measure it, a residual the per-model calibration scalar cannot separate from text traffic. The per-model cl100k drift the estimate still carries is what the calibration loop (NENYA-135, `governance.token_calibration`) corrects on top: the estimate is the pre-dispatch seed, the upstream `usage` payload is the observed truth, and the ratio between them is applied by `CalibratedCountTokens`. The observation the loop records is the same composed measure (not a count of the serialized body), so an inlined base64 image cannot drive the learned ratio to its clamp.

### Untrusted-Schema Input Budget

Client-supplied schemas are untrusted input. Before routing and before any format conversion, `checkSchemaBudget` (`internal/proxy/chat.go`) reads the **raw** body's `tools` field (OpenAI `function.parameters` and Anthropic `input_schema` alike) and its `response_format.json_schema.schema`, and `jsonschema.CheckToolListBudget`/`CheckResponseFormatBudget` (`internal/jsonschema/budget.go`) enforce a hard input budget: 50,000 values per schema (200,000 across a tool list, so the per-schema allowance cannot be multiplied by the tool count), depth 100, and 1 MiB serialized per schema — measured on the decoded schema. The walk is iterative on an explicit stack (no recursion) and accounts for a container in O(1) before pushing its elements, so a hostile deep/wide schema costs one bounded walk and is refused before the sanitizer, the re-serialize and the dispatch; a schema carrying megabytes of text is rejected while that text is visited. A violation is a structured `400 invalid_request` naming the tool and the exceeded dimension, and is counted in `nenya_schema_budget_rejections_total{dimension}` (`nodes`, `payload_nodes`, `depth`, `bytes`). Reading the raw body is deliberate conservatism: the tools subtree is decoded once more than the payload decode (only when the field is present, bounded by `server.max_body_bytes`), and a declaration the conversion would have dropped is still budgeted, because the gateway must not walk unbounded untrusted input on any path. The caps sit far above any realistic toolset, so an ordinary schema passes untouched, and they are deliberately constants rather than configuration: a resource guard over untrusted input, not a policy knob. The Responses-API tool shape, the legacy `functions` field and a nested `response_format` are not covered because the gateway processes none of them (they are forwarded verbatim, bounded by `server.max_body_bytes`).

A condition that the gateway understands but cannot serve as asked — a client-named agent with no configured models, for example — is `422 unsupported_combination` (`ErrorKindUnsupported`), not a 500: it is request-scoped, not retryable, never triggers failover, and never charges provider health. A **deployment** gap (no provider configured for a service kind, a shutting-down gateway) stays `internal_error`/503, so retry-later semantics are preserved. `ErrorKind.HTTPStatus()` is the canonical status for a kind at all call sites.

### GatewayError

The structured `GatewayError` (`internal/proxy/error_normalizer.go:37`) wraps provider errors with:

- **Type**: `provider_error`, `rate_limit_error`, `invalid_request_error`, `authentication_error`, `not_found_error`, `gateway_error`, `bouncer_error`
- **OpenAI-compatible envelope**: `{"error": {"type": ..., "message": ..., "param": ..., "code": ...}}`
- **Provider context**: `Provider` field for multi-provider diagnostics
- **Error classification**: `Retryable()`, `ShouldFailover()`, `Scope()`, and `HTTPStatus()` methods on `ErrorKind` for automated decisions and a closed status taxonomy

### Normalization

`ParseProviderError` (`internal/proxy/error_normalizer.go:189`) converts raw HTTP responses from upstream providers into `GatewayError` instances. It handles:

- Body parsing with 64KB limit (`maxErrorBodySize`)
- OpenRouter wrapper error unwrapping (metadata.raw extraction)
- Provider-specific error details (param, code fields)
- Body redaction for logging (secrets stripped before writing to logs)

### SSE Error Payloads

For streaming requests, `writeGatewayStreamError` (`internal/proxy/error_normalizer.go:369`) emits an OpenAI-compatible error as an SSE event followed by `[DONE]`, ensuring clients receive a properly terminated stream on failure.

## MCP Multi-Turn Tool Call Flow

When an agent has MCP servers configured, the LLM may respond with `tool_calls` targeting MCP tools. Nenya intercepts these locally. Every dispatch (model-initiated, auto-search, auto-save) passes the **argument guard** first — schema validation, argument size cap, and URL destination policy (`governance.mcp_guard`) — and the canary tripwire scans tool-call arguments before they leave. Loop-appended tool results are covered by spotlighting and the egress defenses, and are re-scanned through the deterministic security interceptors (redact/entropy/tier-1 injection) before each re-dispatch (see [INJECTION_DEFENSE.md](INJECTION_DEFENSE.md#honest-limitations)):

```
Request with MCP tools injected
  │
  ├─ Buffer entire SSE response (no streaming to client yet)
  ├─ Parse response for tool_calls
  ├─ Reconstruct assistant message (with content or tool_calls) from buffered SSE
  ├─ No tool_calls → replay buffered response to client, done
  ├─ Only client tool_calls → replay to client, done
  └─ Has MCP tool_calls:
      ├─ Execute MCP tool calls in parallel
      ├─ Append assistant message + tool results to messages
      └─ Re-send to upstream (loop up to max_iterations)
```

**Buffered mode**: When MCP tools are present, responses are buffered in memory rather than streamed to the client. This allows inspection for tool calls before the client sees anything. The final response (with no tool calls) is replayed as a complete SSE stream. Buffer size is bounded by `MaxBodyBytes`.

**Tool name namespacing**: MCP tools are injected with the pattern `server__tool` (e.g., `memory__memory_search`). Non-MCP tool calls (from the client like `file_edit`) pass through unmodified.

**Mixed tool calls**: If the LLM calls both MCP and client tools in the same response, MCP tools are resolved first and the entire response is re-sent. The LLM may re-request client-only tools in the next iteration.

## Capability-Gated Image Blocks (NENYA-149)

Image content is gated on the routed target before it leaves, instead of taking hard 400s from vision-less upstreams:

- **Request side** (`routing.DropUnsupportedVisionContent`, run in `SanitizePayload` with the target format): message content arrays lose image parts the routed model cannot accept — every image when the model lacks the `vision` capability, an image classified by SHAPE as unsendable for the format (Anthropic message-content images are copied verbatim by the adapter and hard-400: reason `format_shape`; a remote URL where the converter only carries `data:`: `format_remote_url`), or an image whose media type is outside the format's table (`openai`: png, jpeg, gif, webp; `gemini`: png, jpeg, webp, heic, heif; `anthropic` tool content: png, jpeg, gif, webp; unknown formats keep the near-universal png+jpeg pair). An array emptied by the filter keeps a visible `[image omitted: ...]` text part instead of a bare empty array, which providers reject.
- **Tool-result side** (`proxy/mcp/mcp_vision.go`, `NewMCPVisionGate`): an MCP tool result's image content blocks ride as OpenAI `image_url` data-URL parts ONLY when the primary target's model has vision AND the format accepts the media type; otherwise the image is dropped, `[image omitted: ...]` is appended to the tool text, and the loop's spotlight step envelopes only the text parts (images are binary and have no envelope home).

Every drop is counted in `nenya_vision_content_dropped_total{site, reason}` (`site`: `request`|`tool_result`; `reason`: `model_no_vision`, `format_media`, `format_remote_url`, `format_shape`, `malformed_image`, `size_limit`, `no_target_context`) and debug-logged — never failing the request. Documented limitations: the tool-result gate resolves the PRIMARY target (a failover to a target with a different capability/format applies the request-side rules on the re-transform), and a drop mutates the shared failover payload in place (the same semantics as window compaction — conservative direction). The gate covers the chat dispatch builder only: `/v1/responses`, `/v1/embeddings`, and `/proxy/*` forward images ungated (pre-existing behavior).

## Idempotency-Key Forwarding (NENYA-165)

A provider declaring `providers.<name>.idempotency_header` (built-in: `anthropic` → `Idempotency-Key`) receives an idempotency key on chat dispatch. Implementation: `proxy/idempotency.go` (`idempotencyKeyForBody` keeps the binding on the inbound header map, `injectIdempotencyKey` sets the declared header, `resetIdempotencyBinding` is called at admission so a client cannot forge the internal binding).

- **Key lifecycle**: the client's `Idempotency-Key` (trimmed, visible ASCII, ≤255 chars) is forwarded for the request's FIRST body; otherwise a synthesized `nenya-<hash>` (body digest + per-request nonce) is used. The key is bound to the dispatched BODY.
- **The invariant**: every attempt that re-sends an identical body — retry-in-place on a retryable failure, failover between accounts of the same provider — presents the SAME key (the double-billing case). A re-dispatch of a MODIFIED body (MCP multi-turn iteration, stream continuation, corrective param-strip/summarization retry) is re-keyed, because a provider rejects a repeated key whose payload differs.
- **Scope**: every dispatch through the shared dispatch builder (chat routes and passthrough endpoints). The engine/judgment dispatches carry no key.
- **Validation**: the header name is validated at load (token, canonical spelling, not a gateway-owned header).

## Bring-Your-Own-Key Credentials (NENYA-195, NENYA-208)

`governance.byok` (default off) lets a caller fund its own traffic: a credential in `governance.byok.header` (default `X-Nenya-Upstream-Key`) replaces the shared provider key for eligible targets.

**Four fail-closed gates** (all must pass): the global switch; the `byok` key permission (`auth.KeyMayBYOK` — admin implicit, others via `permissions.byok: true`; denial is a 403 + `nenya_auth_denials_total{reason="byok"}`); `providers.<name>.allow_byok` (the target list narrows to opt-in providers; none left is 422 `unsupported_combination`, never a silent fallback); and header-only, canonical-name delivery (`config/validate.go:validateBYOKConfig` rejects non-token/non-canonical names and `Authorization`; a malformed value is 400).

**Stand-down list** (a BYOK target writes no shared-account state): `AgentState.ActivateCooldown`/`RecordFailure`/`RecordFailureWithStatus`, the two success sites, `pinSessionTarget`, the billing/spend writes (`recordCostAndBilling`/`recordStreamSpend`), the quota-header marks (`extractQuotaUnlessBYOK`, `proxy/byok.go`), the provider-budget draw (`providerBudgetGate`, `proxy/retry.go`), the breaker gate (`breakerGate` — no half-open probe is consumed), and the pre-dispatch agent-budget and max-cost guards (`checkPreDispatchGuards`; NENYA-208: a caller-funded dispatch draws no shared money, while the rate limiter correctly stays — it is gateway capacity, not money).

**Intent-before-routing ordering**: `applyBYOKCredential` (`proxy/byok.go`) runs BEFORE routing; `filterExhaustedTargets` exempts `allow_byok` providers when `req.BYOKRequested`, and `applyStickyRouting` (`proxy/chat.go`) returns the built order untouched — the session pin is never read or written. The intent is logged when the header is present but the switch is off. The ordering is pinned by `TestBYOKIntentPrecedesStickyReorder` (`proxy/byok_ordering_test.go`), which drives the real `validateChatRequest` sequence and is mutation-checked (reordering the intent after routing flips the pin reorder into a BYOK request).

**Documented exceptions**: the target build still runs the shared account selector for ordering (nothing is charged), and the session-identity affinity store is updated as for any request. Auditing is by provider + key name only (`nenya_byok_requests_total{provider}`); the credential value is never logged or labelled.

## Automatic Prompt-Cache Anchoring (NENYA-185, NENYA-207)

`agents.<name>.auto_cache_breakpoints` (default off) makes the gateway anchor an Anthropic prompt cache when the client sent no marks: `routing.applyAutoCacheBreakpoints` (`routing/transform.go`) injects the gateway's own system + last-stable-history breakpoints (reusing the NENYA-171 machinery and its four-marker cap) only when ALL of: the agent opted in, the deep client-mark scan finds NO `cache_control` anywhere (including `extra_body`/`extra_content`), the request has prior history, `prefix_cache.enabled` is true, and the content pipeline did not window-compact the history (`TransformDeps.WindowCompacted`, threaded from the content pipeline). Every outcome is counted in `nenya_auto_cache_breakpoints_total{outcome}`; an opted-out agent is silent.

**NENYA-207 follow-ups**: the Anthropic→OpenAI reverse conversion HOISTS a flattened block-level `cache_control` onto the message (string/parts flattening would otherwise destroy the client's placement, and the stand-down scan would let the gateway anchor over it while recording `injected`; a client message-level mark wins over a hoisted one), and the adapter's message-marker placement (`AnthropicAdapter.injectMessageCache`, `adapter/anthropic_request.go`) anchors the last CLIENT-STABLE message AHEAD of the canary trailer when one is present — on MCP loop iterations the array continues past the request-varying canary with gateway-produced tool traffic, and the old last-but-one rule would anchor a prefix containing the random canary token (missing the cache every later request).

## Harness Payload Normalization (NENYA-186)

Coding-agent harness quirks are neutralized loudly, never as silent capability loss.

**(1) Client scaffolding exemption**: a `system`/`user` message whose whole plain-string content is one or more well-formed harness envelopes (`<system-reminder>`, `<env>`, `<command-*>`, `<additional_tools>`, or the gateway's exact canary trailer; `pipeline.classifyHarnessEnvelope`, `pipeline/harness.go`) AND whose detections are all imperative-wording categories (never hidden-text/encoded/custom carriers) is scanned for visibility but excluded from the injection action AND the tier-2 escalation excerpts (`InjectionInterceptor.harnessExemptions`, `pipeline/injection_interceptor.go`): the harness's imperative wording is not the user's, so it is never sanitized, never rejected, and never judged as user content (LiteLLM #40599/#40655 class). The boundary is narrow so it cannot bypass the scanner: tool-role/`function` output, assistant turns, multimodal arrays, unterminated or attribute-bearing tags, spotlight-wrapped content, envelopes mixed with real user text, and tool-call arguments (always scanned and rewritten, even on an exempted message) all stay actionable; every exemption taken is counted (`nenya_harness_envelopes_total{kind}` + injection `cleared`/`harness`).

**(2) Duplicate-parameter normalization**: `routing.normalizeDuplicateParams` (`routing/normalize.go`) resolves conflicting duplicate spellings of one knob to the canonical field — `max_tokens`/`max_completion_tokens` keep the SMALLER cap (client budget and model clamp both respected) under the canonical spelling — or the spelling a `param_compat` rule declares for the target — and `stop`/`stop_sequences` keep the canonical; null aliases and agreeing duplicates collapse silently, conflicts are counted (`nenya_duplicate_params_total{param}`) and logged.

**(3) Unknown-field audit**: `routing.auditRequestFields` reports top-level fields no format path consumes (`nenya_unknown_request_fields_total{format}`; field names go to a capped Warn log, never metric labels).

## Engine Reference System

Both `bouncer.engine` and `window.engine` use the `EngineRef` type which supports two JSON forms:

| Form            | Syntax                                          | Resolution                                                                                     |
| --------------- | ----------------------------------------------- | ---------------------------------------------------------------------------------------------- |
| Agent reference | `"engine": "agent-name"`                        | Looks up `agents["agent-name"]`, builds one `EngineTarget` per model in the agent's model list |
| Inline object   | `"engine": {"provider": "...", "model": "..."}` | Single `EngineTarget` using the specified provider/model                                       |

Resolution happens once at config load time (`resolveEngineRefs` in `internal/config/engine_resolve.go`). The resolved `[]EngineTarget` slices are cached on the `EngineRef` struct — zero per-request overhead.

### `CallEngineChain`

`internal/pipeline/engine.go` implements `CallEngineChain` which iterates the target list:

1. For each target, selects the appropriate HTTP client (regular vs Ollama) based on provider `ApiFormat`
2. Applies per-target timeout from `EngineConfig.TimeoutSeconds` (falls back to provider's `timeout_seconds`, then hard default `60`)
3. On failure, logs a structured warning and tries the next target
4. Returns on first success; on all failures, returns the last error

All engine calls log `caller` (`bouncer` or `window`), `agent` name (or `inline`), `provider`, `model`, and `attempt`/`total` for observability.

## Capability Data: Advertised Modalities (NENYA-160)

Discovery payloads often advertise more than an ID. The OpenAI-shaped parser
merges aggregator-structured fields — `architecture.input_modalities` /
`output_modalities` (OpenRouter-style) and `context_length` — into
`DiscoveredModel`: vision/audio capabilities land in `ModelMetadata`
(case-insensitive match on the input modalities; unknown spellings ignored,
never guessed) and the context length rides `MaxContext` (decoded tolerantly —
some aggregators ship it as a string). The record is SEEDED from the model-ID
heuristics in `InferCapabilities` and the modalities overlay it, so an
aggregator advertising only ["text"] cannot erase the tool-calls/reasoning/
streaming capabilities the ID implies; a modality-less entry carries no
metadata record, so an empty record can never mask the heuristics either. Related degradation signal:
`nenya_empty_responses_total{model, provider, kind}` (`kind=stream|buffered`)
counts upstream HTTP-200 responses with no content — the always-on
early-warning signal for provider degradation, recorded at the SSE reader's own
empty-stream handler (flag-independent — it IS the empty-stream handler that
injects the gateway_error) and at both
buffered sites (zero-length body, zero choices; OpenAI-format targets only,
since an Anthropic Messages body has no `choices` key by construction). The
failover on empty streams remains governed by `empty_stream_as_error`.

## Model Discovery

Nenya dynamically fetches model catalogs from upstream providers at startup and on SIGHUP reload, replacing the static ModelRegistry with a three-tier priority system.

### Three-Tier Model Resolution

When resolving a model (for routing, `/v1/models` catalog, or `max_tokens` injection), Nenya uses this priority order:

1. **Config overrides** — Agent model entries with explicit `provider`, `max_context`, or `max_output` fields
2. **Discovered models** — Models fetched from provider `/v1/models` endpoints at startup/reload
3. **Static registry** — Built-in ModelRegistry fallback for known models

This allows:

- Custom local models (Ollama) to be discovered automatically
- Provider-specific overrides without code changes
- Graceful fallback when discovery fails (static registry still works)

### Discovery Process

At startup and on `systemctl reload nenya`:

1. **Concurrent fetch** — For each configured provider with an API key, fetch `/v1/models` in parallel (10s timeout per provider)
2. **Provider-specific parsing** — Each provider has a dedicated parser for its response format:
   - OpenAI-compatible: `{"data": [{"id": "..."}]}`
   - Anthropic: `{"data": [{"id": "...", "display_name": "..."}]}`
   - Gemini: `{"models": [{"name": "models/...", "inputTokenLimit": ..., "outputTokenLimit": ...}]}`
   - Ollama: `{"models": [{"name": "..."}]}`
3. **Merge with static registry** — Discovered models are merged with built-in ModelRegistry (config overrides take precedence)
4. **Update catalog** — The merged catalog is stored in `Gateway.ModelCatalog` and used for all subsequent model resolution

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

### `/v1/models` Endpoint

The `/v1/models` catalog endpoint now returns actual discovered models instead of wildcards:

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

Models are filtered to only show those with valid API keys configured. Agent names are also included as models (for agent-based routing).

### Thread Safety

- **ModelCatalog** — Internal `sync.RWMutex` protects all reads/writes
- **Gateway hot-swap** — `Proxy` uses `atomic.Pointer[gateway.NenyaGateway]` for zero-downtime reloads
- **Concurrent discovery** — Provider fetches run in parallel with proper goroutine lifecycle management and concurrency-limited health checks (configurable, default 5 concurrent)

### Graceful Degradation

If discovery fails for any provider:

- The provider is skipped with a warning log
- Static registry models for that provider still work
- Other providers' discovered models are still used
- `/v1/models` endpoint shows only successfully discovered models

A failed fetch is never reported as an empty catalog. HTTP-layer failures
(non-200 responses, including 401/403 credential rejections, and non-JSON
bodies) surface as `discovery.StatusError` — a warning log carrying the
status, and `nenya_model_discovery_total{provider,status}` counts
`auth_failure` (401/403) distinctly from `error` and from `success` (a
valid, empty catalog). An operator can therefore tell a rotated-out API
key apart from a provider that genuinely lists no models.

This ensures Nenya never breaks due to discovery failures — it's a best-effort enhancement on top of the static registry.

## Circuit Breaker

Each agent+provider+model combination is tracked independently by a circuit breaker.

### States

| State         | Behavior                                                                                                                                                             |
| ------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Closed**    | Normal operation. Tracks consecutive failures with semantic error classification. Trips to Open after `failure_threshold` failures (or immediately for auth errors). |
| **Open**      | All requests skipped. After `cooldown_seconds`, transitions to HalfOpen.                                                                                             |
| **HalfOpen**  | Allows up to `halfOpenMaxRequests` (3) probe requests. All succeed → Closed. Any fail → Open.                                                                        |
| **ForceOpen** | Immediately opened (used for HTTP 429 rate limits). Extends cooldown for quota exhaustion patterns.                                                                  |

### Slow Calls as Failures (NENYA-153)

A breaker that only counts errors never trips on a provider that answers but takes minutes, so traffic keeps pooling on a degraded target. With `governance.slow_call_threshold_seconds` (per-agent override: `agents.<name>.slow_call_threshold_seconds`), a call slower than the threshold is charged with `RecordFailure` **instead of** `RecordSuccess` — the client still receives the answer, only the breaker sees the failure. Ordering is deliberate: a success would clear the consecutive-failure streak, and in HalfOpen it would close the circuit, which is exactly what a slow probe must not do.

The clock is the **time-to-first-effective-output** on streaming paths (NENYA-178), so a slow-thinking model is not punished for reasoning time, and the whole call on buffered paths. The signal is measured once per target attempt: a continuation re-dispatch does not re-measure it, while a failover to another target is a new attempt and is measured on its own (per-target is what the breaker needs). Metric: `nenya_slow_calls_total` (agent/model/provider labels), also counted in `nenya_cb_failures_total{key}`; the resulting circuit state is visible in `/statsz` (the per-circuit `failure_count` is zeroed when the circuit transitions).

The circuit breaker is checked twice per target: once during target list construction (`BuildTargetList`) and again immediately before sending the request (`prepareAndSend`). This prevents sending requests to providers that tripped while queued behind other targets.

### Semantic Error Classification

`model_not_found` (NENYA-168) is checked before the generic 4xx classes: an upstream that does not serve the requested model is a **target** fault, not a malformed client request, so the target is cooled down and locked for that model and the sweep moves on to a provider that has it (the client sees the error when no target remains, or immediately on a `sticky_provider` agent (both lenient and strict stop the sweep on a 4xx-classified failure)). The capacity/overload phrase list is shared with the NENYA-45 bootstrap rejection test (`util.IsOverloadMessage`), so a rejection the breaker treats as overload also releases the bootstrap buffer for failover.

Failures are classified into 7 error classes for appropriate circuit breaker and backoff decisions:

| Error Class  | HTTP Status             | Backoff                               | Lock Behavior                     |
| ------------ | ----------------------- | ------------------------------------- | --------------------------------- |
| `auth`       | 401, 403                | 2 min cooldown                       | Trip to Open                      |
| `rate_limit` | 429                     | Exponential (500ms base, ±5% jitter) | Model-level lock with cooldown    |
| `quota`      | 400/402 (quota messages) | Exponential (60s base)              | Long cooldown, tracked separately |
| `capacity`   | 5xx (capacity/overload) | Exponential (30s base)               | Model-level lock                  |
| `model_not_found` | 404, or a 4xx naming a missing model (NENYA-168) | 60s cooldown | Model-level lock         |
| `server`     | 500, 502, 504           | 1s cooldown                          | Transient, short backoff          |
| `context_limit` | 400/413/422 (overflow patterns) | none                      | No lock (a summarization retry handles it) |
| `unknown`    | any other status        | No backoff                            | unmatched 400/413/422: 5s, no lock; otherwise 30s + lock |

`classifyHTTPError(status, body, backoffLevel)` parses provider-specific error messages for quota/capacity keywords and returns `CooldownDecision` with the appropriate class.

### Exponential Backoff

The `BackoffTracker` manages per-model backoff levels with capped exponential growth:

- **Backoff Levels**: 0–15 (capped at max)
- **Base Delays**: rate_limit=500ms, quota=60s, capacity=30s
- **Jitter**: a jitter range of 10% of the base delay (±5%) to prevent thundering herd
- **Increment**: `RecordFailureWithStatus` calls `cb.Increment(model)` which increments the backoff level
- **Reset**: `RecordSuccessWithModel` calls `cb.Reset(model)` which clears the backoff state
- **Callback**: `SetBackoffIncrementCallback(onIncrement func(key string, level int))` for metrics emission (`nenya_backoff_increments_total`)

### Model-Level Locks

Individual model+provider combinations can be locked (skipped) without tripping the circuit breaker:

| Method                     | Purpose                                 |
| -------------------------- | --------------------------------------- |
| `IsModelLocked(model)`     | Check if model is in cooldown           |
| `GetModelLockUntil(model)` | Get remaining cooldown duration         |
| `UnlockModel(model)`       | Manually clear a model lock             |
| `GetBackoffLevel(model)`   | Query current backoff level for a model |

Model locks are checked during `BuildTargetList` — locked models are skipped before dispatch. Locks are automatically cleared when `RecordSuccessWithModel` is called.

### Observability

- `/statsz` endpoint exposes `circuit_breakers` map with per-key state, plus `model_locks` and `backoff_level` from `SnapshotDetailed`
- State transitions are logged: WARN on trip, INFO on recovery/probe
- Prometheus gauges:
  - `nenya_cb_state{key, state}` — 0/1 for Closed/Open per circuit key
  - `nenya_cb_state_transitions_total{key, from, to}` — state change counter
  - `nenya_backoff_increments_total{key, provider, model, level}` — backoff level distribution

### Configuration

| Field                    | JSON Key                 | Default | Description                                                                                                                                                                     |
| ------------------------ | ------------------------ | ------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `failure_threshold`      | `failure_threshold`      | `5`     | Consecutive failures before circuit trips                                                                                                                                       |
| `success_threshold`      | `success_threshold`      | `1`     | Consecutive successes in HalfOpen to recover                                                                                                                                    |
| `max_retries`            | `max_retries`            | `0`     | Retry budget per request (0 = governance `max_retry_attempts`, default `3`); `N` permits `N` retries beyond the initial attempt, for both error retries and same-target repeats |
| `cooldown_seconds`       | `cooldown_seconds`       | `60`    | Duration to wait before transitioning Open → HalfOpen                                                                                                                           |
| `half_open_max_requests` | `half_open_max_requests` | `3`     | Max probe requests in HalfOpen state                                                                                                                                            |

### Per-Provider Multi-Account Handling

For providers with multiple credential accounts (configured via `accounts[]` in the config), circuit breaker tracking is scoped to `provider + model` only — not the individual account. This allows automatic account rotation when a specific account hits a rate limit, while tracking failures across the entire provider. The `UpstreamTarget` includes the `AccountKey` field for credential selection, but circuit breaker keys omit it.

### Backoff and Threshold Enhancements

The circuit breaker integrates with the `BackoffTracker` for exponential backoff on rate-limit and quota errors. `calculateBackoff` (`internal/proxy/retry.go`) implements base 500ms exponential doubling with ±750ms jitter, capped at 8 seconds. Per-provider `RetryableStatusCodes` allow custom retry policies beyond the built-in defaults (429, 500, 502, 503, 504, 529, and the Cloudflare origin-failure family 520–526, NENYA-168).

### Retry Sweep and Same-Target Retry

Chat dispatch retries by sweeping the agent's target list forward (`retryLoop.Run`, `internal/proxy/retry.go`): a failure advances to the next target, and repeated provider+model entries remain the operator-configured per-provider retry mechanism. When a **retryable** failure at the **final** sweep index (retryable status, adapter-classified retryable, retryable 4xx, network error, a genuinely empty stream, or a corrective retry such as context-limit summarization or param-strip) would otherwise end the request, the loop re-attempts that same target instead of exhausting. In-stream early errors (an error event at the head of a committed stream) are not retried in place — they follow the existing early-error failover path. The budget is the agent's `max_retries` (`N` = `N` retries beyond the initial attempt), or `governance.max_retry_attempts` (default 3) when unset. Retrying the same target is not failover, so the `sticky_provider` gate (which governs advancing to a _different_ target) does not block the repeat; on a `strict` agent a duplicate same-target entry still lives at a non-final index, so strict continues to refuse it. A retryable 4xx that exhausts the budget is relayed with its real status rather than a generic 503.

The built-in 4xx classifier (`isRetryableClientErrorForProvider`, `retryable4xxReasonFor`) treats three body shapes as retryable: built-in transient patterns, provider-configured `retryable_phrases`, and — when `governance.retry_opaque_4xx` is enabled (default) — opaque JSON objects with no error-envelope key (aggregator-relayed failures such as `{"model":"..."}`). The opaque rule only considers `400`/`422`; it excludes `413` because the payload is immutable across an identical retry (the pattern-based classifier still treats a 413 whose body carries a context-length/max*tokens message as retryable). Because an opaque body is only a \_heuristic* signal, a failover re-sends the request to another provider — **this can move a misclassified client-error payload across providers**; set `retry_opaque_4xx: false` to disable it. Opaque failures are recorded on the circuit breaker's request counters but never count toward its failure threshold, so a client provoking an ambiguous body cannot bench a healthy provider. The MCP buffered path (`forwardBuffered`) applies the same retry classification and same-target repeat; its retry budget is `max_retries` (or the governance default) and it does not apply the `sticky_provider` policy, which is a chat-sweep concern.

### Idempotency-Key Forwarding

A provider that declares `providers.<name>.idempotency_header` (built-in: `anthropic` → `Idempotency-Key`, `internal/proxy/idempotency.go`) receives an idempotency key on chat dispatch, so a gateway-initiated retry of the SAME request body is exactly-once where the upstream dedups instead of billed twice. The key is bound to the **dispatched body**, not merely to the client request: the binding (a body digest) rides the inbound header map, which every dispatch of the request reads, so

- every attempt that re-sends an identical body — retry-in-place on a retryable failure, failover between accounts of the same provider — presents the SAME key; and
- a re-dispatch whose body differs — an MCP multi-turn iteration appending tool results, a stream continuation, a corrective retry that strips a parameter or summarizes — is re-keyed, because a provider rejects a repeated key whose payload differs, and that attempt is a different upstream request anyway.

The value is the client's `Idempotency-Key` (trimmed, visible ASCII, ≤255 chars) for the request's first dispatched body, else `nenya-<hash>` synthesized from the body digest plus a per-request nonce (the nonce keeps two byte-identical requests distinct, so a legitimate repeat is not collapsed into a dedup). Admission on the chat routes (`resetIdempotencyBinding`) clears any client-supplied binding, so a client cannot pin a key to a body of its choosing (on the passthrough paths a forged binding can only affect that same client's own key choice). Forwarding is per-provider opt-in: a provider that declares no header never receives one, and the declared name is validated at load (RFC 9110 token, canonical spelling, and not a header the gateway populates itself — auth, transport, tracing, session identity, or a passthrough name). Scope: every dispatch that goes through `buildUpstreamRequest` — the chat routes, the passthrough endpoints (`/v1/embeddings`, `/v1/responses`, `/proxy/*`, files, batches), and the extensions family (`/v1/systemone`, images, audio, moderations, rerank, a2a) alike, since the injection sits in the shared dispatch builder. The engine/judgment dispatches build their own request and carry no key, so those retries are not idempotent.

### Per-Model Concurrency Admission Control

Some providers (notably the Z.AI Coding Plan) rate-limit by **concurrent in-flight requests per model**, not by requests/tokens per minute. Nenya models this with `infra.ConcurrencyLimiter` (`internal/infra/concurrency.go`): lazily-created buffered-channel semaphores keyed `provider/model`. Limits resolve as `model_concurrency[model]` → `max_concurrent_requests` → `governance.max_concurrent_requests` → unlimited (`NenyaGateway.EffectiveConcurrencyLimit`).

In `prepareAndSend` (`internal/proxy/retry.go`) the gateway acquires a slot **before** dispatching and holds it for the **entire SSE stream/response lifetime** (the release is threaded through `upstreamAction` and fired at every terminal path), queueing excess requests with a context-aware wait instead of colliding upstream. Adapter-level classification distinguishes _concurrency_ from _rate limits_: ZAI `1302` maps to a dedicated `ErrorConcurrencyLimited` class that retries with a short ~200ms fixed wait and **does not** activate cooldowns or count circuit-breaker failures (saturation is not provider illness); `1303` (RPM/TPM frequency) keeps the rate-limit path. Rate-limit buckets are keyed by provider name, so same-host providers (e.g. `zai` and `zai-coding-plan`) no longer share a bucket.

Metrics: `nenya_concurrency_inflight{provider,model}`, `nenya_concurrency_wait_seconds`, `nenya_concurrency_rejected_total`, `nenya_concurrency_limited_total`.

The RPM/TPM limiter itself is a token-bucket per provider (`infra.RateLimiter`). The token estimate it checks is refreshed **after** the interceptor chain/trim (NENYA-70), so guards judge the payload actually dispatched. A request whose estimate meets or exceeds the bucket's entire TPM capacity is **admitted and drains the bucket** rather than rejected: the bucket refills to at most `maxTPM`, so rejecting such a request could never be undone by refilling and would permanently starve big-context sessions (`all upstream targets exhausted` with `attempts: 0`). The oversize bypass is TPM-only — RPM rejection still applies. Rate-limit rejections are logged with the dimension (`rpm`/`tpm`), configured limit, remaining bucket, and the request's token count. Per-provider limits resolve per dimension: explicit config value (including `0`, which disables the dimension for that provider) → the provider's built-in default → the governance global. The built-in `zai-coding-plan` entry ships with RPM/TPM disabled because the GLM Coding Plan enforces per-model concurrency and a quota instead.

## Thinking Round-Trip via thinking_blocks (NENYA-489)

Interoperability field for signed-thinking round-trips, following the
LiteLLM-convention `thinking_blocks` shape the agent-router line emits
(blocks `{type: "thinking", thinking, signature}`) and reads back
(`nil`/string tolerated). It closes the fidelity gap NENYA-176 records:
Anthropic `thinking` signatures are an opaque upstream-required blob with no
native OpenAI-shape home, so a reasoning exchange relayed through the
OpenAI shape loses the signature and the NEXT turn's history replay can no
longer carry a valid signed thinking block (an unsigned one is a guaranteed
Anthropic 400 — the reasoning rides as `[reasoning]` text instead).

**Emit (Anthropic upstream → OpenAI client, buffered paths).** With
`governance.thinking_roundtrip` enabled (default OFF), the buffered
conversion emits `message.thinking_blocks` (and the streaming-shape
`delta.thinking_blocks`) alongside the existing `reasoning_content` text:
one entry per `thinking` block carrying a signature and non-empty text. With the knob on, a
carried signature is no longer an unsendable blob — the
`thinking_signature` drop report fires only when a signature could NOT be
carried (knob off, or the streaming path, whose per-delta surface stays
text-only; that recorded NENYA-176 limitation stands). Unsigned thinking
and `redacted_thinking` behave exactly as before (text surfaced / reported).

**Read (OpenAI client → Anthropic upstream, request history).**
Presence-driven, not knob-gated: a client that sends `thinking_blocks`
opts that conversation in; a client that never sends the field sees zero
change. Per assistant message, `thinking_blocks` entries convert ahead of
text/tool_use blocks (Anthropic orders reasoning first):

- `type: "thinking"` with text AND signature → a real signed `thinking`
  block (round-trip intact). The SIGNED text ships VERBATIM: the signature
  was computed over the original string, so the read side never trims it —
  trimming is the emptiness decision only (whitespace-only text takes the
  unsigned path; NENYA-481 precedent applies to plain text, which has no
  signature to invalidate).
- text WITHOUT signature → unsigned; a signed replay would be a guaranteed
  400, so the text surfaces as a visible `[reasoning]` text block (the
  same fallback `reasoning_content` uses).
- signature-only entry → re-binds a same-message `reasoning_content`
  string as the block's thinking text (the agent-router pairing rule); an
  orphan signature with nothing to pair — or an EMPTY signature, which
  would re-bind into an unsigned (guaranteed-400) block that persists in
  the client's history — is dropped with a Warn (an opaque blob has no
  representable form; this direction has no drop-report channel —
  consistent with the forward conversion's other skips). The conversion is
  role-gated to assistant messages: thinking blocks on a system/user
  message are an Anthropic-rejected shape and the field is ignored there.
- `redacted_thinking` entry → projects to `{type, data}` (non-empty data
  required; extras dropped) — the native shape minus anything a client
  added that Anthropic would reject.
- Malformed entries, non-map items, and overflow beyond 64 entries or 1 MiB
  total are skipped (client-controlled input is bounded defensively).

**Interactions.** `X-Nenya-Dropped-Content` (NENYA-176) keeps reporting the
residual loss: with the knob off nothing changes; with it on, carried
signatures stop being reported and only uncarried ones do. The response
cache: the knob joins the NENYA-154 policy scope (a flip re-keys every
fingerprint), while `thinking_blocks` inside a client payload is covered by
the existing canonical-payload hash (NENYA-486) with no key change. No
converted-body reuse is introduced (NENYA-177: the conversion cache design
remains deliberately deferred). The capability question is deliberately an
operator contract: replaying signed blocks to a reasoning-less Anthropic
model is an upstream-rejected request that surfaces as the client's own
input error — model-ID heuristics are not evidence about a target executor
(NENYA-179 precedent).

## Plan/Account-Level Cooldown (NENYA-490)

Target-level cooldown (`agent:provider:model` circuits,
`AgentState.ActivateCooldown`) treats every fault as if it belonged to one
target. A shared-quota 429 from a plan-level pool is the credential's
problem (NENYA-42's account-scoped class) — sibling targets serving the
SAME credential would 429 identically, and (when the operator declares a
plan group) siblings on OTHER credentials of the same billing plan.

**Account identity derivation.** Default: the resolved credential is the
identity — `account:<provider>:<sha256(credential)[0:16]>`. Same key ⇒
same account, zero config, no guessing (a model-ID or name prefix is not
executor evidence — NENYA-179 precedent). Override: operators mapping a
multi-key plan pool declare `providers.<name>.plan_groups`
(`{<accountName>: <groupId>}`, group ids `[A-Za-z0-9_.-]{1,64}`,
validated fail-closed) — mapped accounts additionally cool
`plan:<provider>:<groupId>` so every member of the plan stands down
together. Unmapped accounts cool at account granularity only; nothing is
inferred from key names.

**Key space and charge.** The account/plan keys live in the SAME circuit
registry as target circuits (one state machine, one recovery ladder). A
shared-quota fault — HTTP 429 on the dispatch path (the same trigger the
round-scoped NENYA-41 attempted-set already benches with, now across
requests) — calls `ForceOpen` on the account key and, when mapped, the
plan key, with the target's cooldown duration. Stand-downs: BYOK targets
never charge shared state (NENYA-195), and a target without a resolved
account/credential charges nothing (a provider-level fault stays
target-level). The dispatch-fence (NENYA-483) governs target-circuit
failure/success evidence; a plan-level charge is a NEW event on a separate
axis keyed at the charge instant and needs no fencing. Peak-routing
demotion (NENYA-466) is ordering-only and orthogonal to account cooldown:
the demoted position is assigned in the agent target builder
(buildTargetList, NENYA-466) and the account skip happens later, at
dispatch time (breakerGate's sibling stand-down) — a demoted target that is
also account-cooled occupies its demoted slot in the build order and is
skipped at dispatch, and sticky pin migration semantics are unchanged.

**Consultation.** `breakerGate` extends with non-consuming sibling checks
(`CB.State`, never `Allow` — sibling circuits must not spend half-open
probe slots on a target that was not their evidence): an open account key
skips the target (`account_cooldown`), an open plan key skips it
(`plan_cooldown`) — both join the never-dispatched guard-skip set, so no
cooldown/breaker charge is taken for a target that never ran.

**Observability.** `nenya_account_cooldowns_total{provider, axis}` counts
charges (axis `account` | `plan`); skips surface through the existing
failover telemetry via their skip reasons.

## Provider Adapter Pattern

The `internal/adapter` package implements the Adapter Pattern to manage provider-specific wire format differences. See [`ADAPTERS.md`](ADAPTERS.md) for full details.

### Unsendable-Content Reporting (NENYA-176)

A translation between wire shapes only ever carries what the target shape can represent. Nenya's conversions therefore follow a strict no-silent-drop rule: whatever they cannot represent is (a) surfaced where a faithful representation exists — Anthropic `thinking` text becomes `reasoning_content` on the OpenAI shape in both the response translation and the request-history conversion, and the reverse direction (an OpenAI upstream's `reasoning_content` handed to a Anthropic-native client) rides as visible `[reasoning]` text rather than a synthesized `thinking` block, which would be unsigned and a guaranteed-400 when replayed as history — and (b) otherwise recorded on a per-translation `adapter.DropReport` (`redacted_thinking`, the unrepresentable `signature` blob, `document`, `web_search_tool_result`, any unmapped block type), while `flattenContentArrays` (models without content arrays) marks image and attachment parts inline with `[unsendable content: <type>]`. A non-empty report emits a Warn structured log, increments `nenya_unsendable_content_total{kind}` (requests/translations reporting, kinds deduped per translation; kinds outside the closed allowlist collapse to `other`), and sets the client-visible `X-Nenya-Dropped-Content` header at the buffered reverse-conversion site and the Anthropic native-request parse (merged when several translations of the same request report). A report never fails the request; it annotates fidelity loss instead of hiding it.

**Tool-call integer precision (NENYA-477).** Tool-call `arguments` decode through `util.DecodeJSONPrecise` (`json.Decoder` + `UseNumber` + trailing-token rejection; peer GoModel PR #1822) on both conversion directions, so integers beyond 2^53 survive verbatim instead of rounding through float64 (`9007199254740993` used to arrive as `...992`), and the re-marshals emit every number literally. Consequence to know about: spellings outside float64 range (e.g. `1e400`) now pass through verbatim where older builds silently collapsed the whole arguments object to `{}` — a strict downstream parser may reject the (correct) payload it never used to see.

**Server-side tool search (Gateway Hardening II).** Anthropic's deferred-tool surfaces degrade to visible bracketed markers on the OpenAI shape — `server_tool_use` becomes `[tool search: <name> <compact input>]` and `tool_search_tool_result` becomes `[deferred tools: <bounded name list>]` — each surfaced AND recorded (`server_tool_use`, `tool_search_tool_result` kinds in the closed allowlist). The markers are identical on buffered and streaming paths: streaming accumulates a `server_tool_use`'s `input_json_delta` into its block (payload stays consumed — it is server-internal; accumulation is capped at exactly 64 KiB, writes sliced to the remaining room, and an over-cap payload fails to the name-only marker) and emits the marker at `content_block_stop`; a `tool_search_tool_result` arrives complete at `content_block_start`. A `server_tool_use` block start and its input deltas never start the TTFT/slow-call clocks or release the bootstrap buffer (review round 4: the client-visible byte is the stop-time marker, which is a synthesized downstream frame and does not itself clock — a stream whose only output is the search marker records no TTFT, a recorded measurement gap). The embedded input is rune-safe under 200 bytes and the name list is bounded (≤16 names, each ≤64 bytes, within 200 bytes including the trailing ellipsis) — replayed history is client-controlled and the marker must not inflate arbitrarily. A result with no surviving references degrades to the bare `[deferred tools]` marker on both paths (the buffered surface records the empty degradation on the report; streaming has no per-request report channel — a recorded limitation of the streaming surface, like the thinking-delta caveat above). On the request side, `tool_search_tool_*` definitions in the `tools` array are dropped with a `tool_search_tool_definition` report (an OpenAI upstream cannot serve Anthropic's server-side search; converting one would create a degenerate function tool), while regular tools declared with the anthropic-only `defer_loading` flag ride in full minus the flag; a `tool_choice` pinning a dropped search tool is neutralized to the provider default with a `tool_choice` report — a dangling pin would guarantee an upstream 400 repeating every turn. Anthropic's `any`/`none` tool_choice spellings map to OpenAI `required`/`none` rather than vanishing (a silent drop would release the model from a client-requested constraint) — KNOWN VARIANCE: a few openai-format targets declare `auto_tool_choice: false` (nvidia, qwen free tiers, perplexity) and may reject the mapped `required`; the mapping trades a silent semantic loss for a possible upstream refusal at a rare client+target intersection (review round 4 waiver note). Header consequence: with tool search enabled the `X-Nenya-Dropped-Content` header fires on every turn of the conversation (definitions drop on each request, blocks surface on each history replay) — intended under the placeholder+record precedent, but it is non-discriminative for such conversations rather than a per-turn anomaly signal. The degradation covers the typed `server_tool_use`/`tool_search_tool_result` shapes; Anthropic's sibling server-side shapes (`web_search_tool_use`/`web_search_tool_result`, `mcp_tool_use`, `code_execution`) still take the untyped default (reported, not marked) — same treatment is the follow-up if they appear in real traffic. An unsendable target OMITS the shapes rather than 400ing — the search is an advisory server-side action, and a hard rejection would repeat every turn of a Claude Code conversation.

## Trace Parentage & Usage Attributes (NENYA-187)

`internal/tracing` is OTel-lite (spans as structured slog records, W3C traceparent propagation). Parentage is a policy, not an accident: the **request span adopts** the client's inbound `traceparent` — the request is the client's own work, so the client's trace is continued and propagated upstream with the gateway hop as parent. **Gateway-initiated work roots its own trace and links the client's context** (`StartGatewaySpan`): the MCP multi-turn loop and engine/judgment calls get a fresh trace id, no adopted parent (`ContinuedInbound` false, so inbound tracestate is discarded per W3C §4.2), and `linked_trace_id`/`linked_span_id` on the span record — the current context is preserved for correlation, and gateway-rooted spans always use gateway-generated ids, so a client-supplied traceparent is never adopted as their parent (the link names the innermost span: on the plain request path that span sits on the client's trace; inside the MCP loop it is the loop span, whose own link reaches the client context). A continuation re-dispatch and the model re-dispatch of an MCP tool call inherit their context rather than rooting; calls to MCP servers themselves are outside the trace. The request summary additionally carries GenAI-semconv usage attributes built from the normalized usage totals (`gen_ai.system`, `gen_ai.request.model` — the model the dispatch routed to, with `gen_ai.response.model` added when the upstream served a different one — `gen_ai.usage.input_tokens`/`output_tokens`, and the cache/reasoning details when non-zero), so provider-specific cache field spellings fold into one attribute set on both the streaming and buffered paths.

**Cost double-counting hazard:** the GenAI usage attributes above and the Prometheus `nenya_tokens_*`/`nenya_cost_micro_usd_total` series record the same totals through two channels — a dashboard summing both double-counts every token and every micro-USD. The span attributes are correlation and join keys; the counters are the billing source of record — pick one channel per panel. On gateway-root mode: the `StartGatewaySpan` machinery (rooted gateway trace + client-context link) exists and serves the MCP loop and engine/judgment calls today, but no operator-facing knob exposes gateway-rooting for PLAIN request spans — those always adopt the client's inbound `traceparent`. An opt-in gateway-root mode for request spans would change trace topology dashboards rely on; until such a knob ships and is documented, assume client-parented request traces.

## SSE Streaming Pipeline

The streaming pipeline is built from composable `io.Reader` and `io.Writer` wrappers:

| Component               | Direction                | Purpose                                                                                                                                                                                                                                                                                                                                                                                                     |
| ----------------------- | ------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `LatencyTracker`        | Metrics                  | Per-(model, provider) sample buffers for the upstream response-header latency AND the time-to-first-effective-output of streaming requests (NENYA-178): medians, sample counts, the `/statsz` latency section and the `nenya_ttft_seconds` histogram. The TTFT clock stops at the first protocol-aware output frame (reasoning-only frames only when `governance.ttft_include_reasoning`; a bare/empty block opening or any block close is not output, while a client-visible tool block opening is — a `server_tool_use` opening and its consumed input deltas never clock, Gateway Hardening II; the classification runs on upstream frames pre-transform, so a stream whose ONLY client-visible output is the stop-time search marker records no TTFT — a recorded measurement gap, not a forwarding bug), so a slow-thinking model is not measured as slow-to-first-token. The buffered MCP replay path does not record (it never streams upstream). `TTFT(model, provider)` feeds latency-aware routing; the slow-call breaker (NENYA-153) consumes the same per-request first-output measurement rather than the median. |
| `stallReader`           | Read from upstream       | Aborts after 300s of no data (stall detection), extends to 600s during thinking/reasoning phases when SSETransformingReader detects thinking events (OpenAI `reasoning_content` deltas, Anthropic `content_block_start` with type `thinking` or `content_block_delta` with type `thinking_delta`). Per-provider override available via `providers.<name>.stream_idle_timeout_seconds`.                      |
| client-facing keepalive | Write to client          | With `server.stream_keepalive_interval_seconds` > 0, the stall reader's idle tick emits an SSE comment line (`: keepalive`) to the CLIENT between dispatch and the first effective output so idle-timeout intermediaries do not cut the connection. The frame rides the upstream `stallReader` tick AS READ DATA (scanner-safe — never a sentinel error, the design that leaked in v1); emission stops at the first effective output via the reader's own hook chain (wired independently of the TTFT recorder's install conditions, so continuation attempts stop emitting too), and a keepalive write re-arms the NENYA-155 per-write client deadline deliberately — `client_stalled` then means the client cannot receive even keepalives, while upstream silence stays bounded by the stall timer. Requires `stream_idle_timeout_seconds` > 0; chat streaming routes only (`/v1/responses` and `/proxy/*` SSE are not armed). Capped at `86400` (24h). |
| `SSETransformingReader` | Read from upstream       | Parses SSE frames, calls `adapter.MutateResponse()` per chunk, extracts usage, fires `OnContent` and `OnThinking` callbacks. Owns SSE framing (NENYA-169) and line-terminator/field tolerance (NENYA-197: splits on LF, CRLF and a lone CR; `data:` takes an optional single space): every frame it forwards, synthesizes or injects is a complete event — gateway frames are separated from the previous event by a blank line and the stream's final event is always blank-line terminated (a spec-compliant client discards a pending event at EOF), including when the last line is a frame truncated mid-JSON, so a terminal frame the gateway writes next stays its own event. Handles bidirectional format conversion (OpenAI ↔ Anthropic) when `SourceFormat` is `"anthropic"` via `AnthropicAdapter.ConvertAnthropicToOpenAI()`. Thinking detection via `ExtractThinkingSignal()` prevents false stall positives during extended silent reasoning phases. |
| `StreamFilter`          | Read                     | Kills stream if blocked execution patterns detected                                                                                                                                                                                                                                                                                                                                                         |
| `immediateFlushWriter`  | Write to client          | Wraps `http.ResponseWriter`, calls `Flush()` after every `Write()`                                                                                                                                                                                                                                                                                                                                          |
| `sseTeeWriter`          | Write to client + buffer | Captures response bytes for response cache storage                                                                                                                                                                                                                                                                                                                                                          |
| `emptyStreamSSE`        | Write to client          | Emits SSE error payload when upstream returns 200 with empty body (when `empty_stream_as_error` is enabled)                                                                                                                                                                                                                                                                                                 |

Buffer pooling via `sync.Pool` (32KB buffers) reduces GC pressure under high concurrency.

### Pre-Commit Head Await on /v1/responses and /proxy/* (Gateway Hardening II)

The chat routes commit the 200 only after the stream head is decidable (NENYA-45 bootstrap / first-event probe). The other streaming dispatch paths committed the 200 the moment upstream headers arrived, so a pre-content failure — most importantly an error payload arriving as the FIRST SSE frame of an otherwise-200 response — reached the client as a poisoned 200. Both routes now await the first effective frame before the first client write (LiteLLM #46493/#51358/#50310 evidence):

- **/v1/responses** (`awaitResponsesStreamHead`, wired inside the `DoWithRetryResp` closure): a 200 SSE body is held at the head before the relay runs; an error head closes the body and fails the attempt, so the route's existing retry budget re-dispatches (charged to the guilty provider). On exhaustion the client gets the structured 502 — never a committed 200 carrying the error frame; a REFUSAL-exhausted budget surfaces `error_kind=policy_refusal` (the kind says why, the status says the gateway could not serve).
- **/proxy/*** (`awaitPassthroughStreamHead`, between header copy and `WriteHeader` — headers copy only for the FINAL attempt, so a failed attempt's `Set-Cookie`/rate-limit surfaces never contaminate the retried stream or the 502): the same await with its own retry loop over `executePassthroughUpstream`, paced by the shared `util.CalculateBackoff` schedule (the responses route gets the same pacing from `DoWithRetryResp`). Non-SSE bodies are untouched. Upstream requests are counted on commit only.
- **Charging**: the guilty provider is charged under a route-namespaced, colon-prefixed CoolKey (`:responses:<provider>` / `:proxy:<provider>` — chat breakers key `<agent>:<provider>:<model>`, and agent names are never empty nor contain ':', so the namespaces cannot collide; the model string is deliberately absent — it is client-controlled on /v1/responses and would churn the global CB registry) via the circuit breaker at the routing-default cooldown; `nenya_stream_early_errors_total` records the outcome (model label through the NENYA-144 guard). Policy refusals re-enter the budget WITHOUT the charge (NENYA-191).
- **Verdicts** come from the SHARED bootstrap scanner (`scanBootstrapBuffer`/`classifyBootstrapLine` — the same `stream.HasEffectiveOutput` rules as the chat bootstrap, NENYA-178, so the routes cannot drift): effective output → commit with the buffered bytes replayed ahead of the live stream (`prefixedReadCloser` over the attempt's stall reader); error payload → failover attempt (provider-fault charge); policy refusal terminal → failover attempt WITHOUT the charge; undetermined at a bound → commit the buffered prefix, exactly the old behavior. Bounds: a fixed 64 KiB budget, the dispatch context, the body's own EOF, and the attempt's STALL READER — every head read runs through a `stream_idle_timeout_seconds`-bounded stall reader exactly like the chat bootstrap (a bare `Read` would park the goroutine, the upstream connection and the client request on a headers-then-silent upstream, defeating NENYA-155/156; the reader transfers to the committed response body and stops when the body closes; timeout 0 = stall detection disabled = raw reads, like `pipeSSERaw`). `governance.stream_bootstrap_max_hold_seconds` bounds the VERDICT WAIT as an elapsed wall-clock check BETWEEN reads (round 3: the deadline never rides the reader itself — an earlier build wrapped the reader in a maxHold context, which truncated every committed stream that outlived the ceiling when the ctx died mid-relay). An UNDECIDED head past the ceiling FAILOVERS the attempt into the remaining retry budget (data-safe: nothing was committed; exhaustion surfaces the structured 502 — unlike the chat bootstrap's flush-and-degrade, which has no retry budget to re-enter); a DECIDED verdict always wins, so a committed stream is bounded only by the idle stall timeout. With stall detection disabled (timeout 0) the head reads are raw and the ceiling is inert (nothing watches the clock mid-read). A clean EOF with no effective output (handshake-only streams, keepalive-only) forwards as before — the always-on empty-stream signal stays with NENYA-160; the head await only owns PRE-CONTENT FAILURES. The circuit a charge opens is CONSULTED (`CB.Allow`) before every outer attempt of each route's retry loop — including the initial passthrough dispatch — so a poisoned provider fails fast with zero upstream dispatches instead of receiving full budgets (the passthrough's inner transport budget is not re-gated). The admitted slot's resolution is COMPLETE on every exit: COMMITTED streams (SSE or the degraded non-SSE handback) `RecordSuccess`; provider faults (transport errors, 5xx, an error payload at the head, a failed retry dispatch) `RecordFailure`; NEUTRAL outcomes release the slot without a charge (`ReleaseHalfOpen`) — policy refusals per NENYA-191, request-build failures, and client-fault non-2xx on the responses route (the format-agnostic passthrough resolves any completed non-SSE body as success — a deliberate per-route difference). Without a resolution a leaked slot would stick the circuit HalfOpen forever and refuse every subsequent request from a recovered provider. CLASSIFIER BOUNDARY (recorded, like errors.go's `response.failed` note): an `event: error` with an EMPTY data line, or a non-JSON `data:` error body, classifies undetermined and forwards — real provider shapes (typed error envelopes, nested `error` objects, `response.failed`, capacity phrasing) are covered.

### Policy Refusal Failover (NENYA-191)

A provider can decline generated content without failing: an error payload worded as a content-policy/safeguard rejection, or a stream that terminates cleanly with a refusal-class stop/finish reason (`refusal`, `content_filter`, `safeguard`, `safety`; Gemini `SAFETY`/`PROHIBITED_CONTENT`/`BLOCKLIST`/`SPII`/`IMAGE_SAFETY`/`RECITATION`). Neither is a provider fault, so the phase decides the outcome:

- **Pre-content** (no client-visible output delivered): the NENYA-45 bootstrap scan classifies the refusal terminal (`bootstrapRefusal`) or a policy-worded rejection payload and fails over to the next target synchronously — WITHOUT charging cooldown/breaker (the half-open probe slot is released, never a state write; `nenya_stream_bootstrap_total{outcome="refusal_failover"}`). The /v1/messages route shares the taxonomy (same retry loop). A relayed upstream 4xx body worded as a content-policy rejection (`ParseProviderError`) carries `error_kind=policy_refusal` (request-scoped, failover-eligible, `ShouldFailover` true).
- **Post-content**: once renderable output was delivered (the shared `stream.HasEffectiveOutput` test — an OpenAI `refusal` delta *is* output, so a streamed refusal message is delivered content), the refusal terminal is the outcome: the stream is terminal, never re-dispatched, and (NENYA-27) never cached.
- **Last target**: a pre-content refusal is forwarded so the client sees the refusal, still without a provider-fault charge.

On a `sticky_provider` agent a policy refusal is its own fail reason (`failReasonPolicy`), not a stream-class one: the default policy allows it, `lenient` allows it without requiring the target to be benched (it deliberately is not — the refusal is not a fault), and `strict` still stops the sweep (its contract is summarized-retries only).

## Graceful Shutdown

The gateway supports graceful shutdown with a configurable context deadline:

### Shutdown Process

1. **Signal Handling**: `SIGTERM` / `SIGINT` triggers `Shutdown(ctx)` on the gateway and proxy
2. **In-Flight Requests**: HTTP server accepts new connections for 5s grace period, then stops accepting
3. **Upstream Connections**: In-flight SSE streams complete normally; clients receive full responses
4. **MCP Clients**: `Shutdown` calls `Close()` on all MCP client connections with a 10s timeout
5. **Response Cache**: Background evictor goroutine stops
6. **Metrics**: Final metrics flush before exit

### Implementation

- **Gateway**: `func (g *NenyaGateway) Shutdown(ctx context.Context) error` — closes HTTP client, MCP clients, clears secure memory
- **Proxy**: `func (p *Proxy) Shutdown(ctx context.Context) error` — shuts down HTTP server with grace period
- **Hot Reload**: `Reload()` uses atomic pointer swap (`atomic.StorePointer`) for zero-downtime config changes without shutdown

## Debug Profiling

When `debug.pprof_enabled` is `true` (default: `false`), Nenya exposes Go's `net/http/pprof` endpoints:

| Endpoint                              | Description                |
| ------------------------------------- | -------------------------- |
| `GET /debug/pprof/`                   | Profiling index            |
| `GET /debug/pprof/goroutine`          | Goroutine stack traces     |
| `GET /debug/pprof/heap`               | Heap allocation profile    |
| `GET /debug/pprof/threadcreate`       | Thread creation profile    |
| `GET /debug/pprof/block`              | Goroutine blocking profile |
| `GET /debug/pprof/mutex`              | Mutex contention profile   |
| `GET /debug/pprof/allocs`             | Allocation profile         |
| `GET /debug/pprof/profile?seconds=30` | CPU profile (30s capture)  |

**Security**: All `/debug/pprof/*` endpoints require `Authorization: Bearer <client_token>` or valid API key (same as `/v1/*`).

**Configuration**:

```json
{
  "server": {
    "log_level": "info"
  },
  "debug": {
    "pprof_enabled": false
  }
}
```

Enabling debug profiling is **not recommended for production** — use only during development or performance troubleshooting.

## Response Cache

In-memory LRU cache with deterministic SHA-256 fingerprinting. See [`CONFIGURATION.md`](CONFIGURATION.md#response_cache) for configuration.

- **Cache key**: SHA-256 of canonical JSON subset (`model`, `messages`, `temperature`, `top_p`, `max_tokens`, `tools`, `tool_choice`, `response_format`, `stop`, `stream`)
- **Storage**: Completed SSE streams captured via `sseTeeWriter`
- **Replay**: Cache hits replay the stored SSE stream with `X-Nenya-Cache-Status: HIT`
- **Bypass**: `x-nenya-cache-force-refresh` header forces cache miss
- **Eviction**: Background goroutine sweeps expired entries every `evict_every_seconds`

## Empty-Stream Detection

When an upstream provider returns `200 OK` with a zero-byte body, the SSE stream completes without any data events. If `governance.empty_stream_as_error` is enabled (default: `true`), Nenya treats this condition as a failure:

1. **Detection** — After `copyStream` completes, the number of bytes written is checked. Zero bytes with no error signals an empty stream.
2. **SSE Error Payload** — An SSE error chunk is emitted to the client:
   ```json
   data: {"type":"error","error":{"code":"empty_response","message":"empty upstream SSE"}}
   data: [DONE]
   ```
   This structured payload is recognized by OpenCode's `parseStreamError` as a retryable `APIError`, triggering the client-side retry mechanism.
3. **Metrics** — The counter `nenya_empty_stream_total{model,provider}` is incremented, allowing operators to identify problematic providers.
4. **Circuit Breaker** — The failure is recorded via `AgentState.RecordFailure`, contributing to cooldown and circuit breaker state.

When the flag is disabled, empty streams are treated as a successful response and the client receives a `200 OK` with no SSE events, preserving backward compatibility.

## Early Stream-Error Detection

Some providers return `200 OK` with SSE headers, then immediately emit a terminal error payload inside the stream — e.g. an OpenAI-style `{"error":{"message":"Streaming response failed: [502] ...","type":"server_error"}}` or an Anthropic `event: error` block. Because headers are already committed, Nenya historically forwarded these bytes to the client, interrupting the agent workflow mid-turn instead of failing over. When `governance.early_stream_error_failover` is enabled (default: `true`), Nenya probes the stream head before committing headers:

1. **Probe** — Before `http.Flusher`/`WriteHeader`, the proxy reads the first chunk (up to the body-read buffer size, default 4096 bytes) from the upstream body.
2. **Classification** — `classifyStreamHead` (`internal/proxy/stream_probe.go`) scans the chunk:
   - **Empty** — zero bytes → empty-stream path (see above).
   - **Error** — the first significant line is an OpenAI `{"error":...}`, an `event: error` SSE line, or any data payload carrying a flat `"type"` field ending in `_error` (e.g. `"type":"server_error"`). Content events before the error keep the stream classified as normal.
   - **Normal** — an SSE `data:` payload or any content chunk → treat the stream as healthy.
   - **Undetermined** — a partial JSON fragment that cannot yet be classified (no complete line). The stream is treated as normal and bytes are preserved; a true error would still be surfaced via the observer path below.
3. **Action**
   - **Error + next target exists** → close the upstream body, cancel the request, record a failure via `AgentState.RecordFailure` (feeding cooldown/circuit breaker), increment `nenya_stream_early_errors_total{model,provider,outcome="failover"}`, and return an empty stream result so the retry loop moves to the next target. The client never sees the error bytes.
   - **Error + last target** → the error payload is forwarded to the client unchanged and `nenya_stream_early_errors_total{model,provider,outcome="forwarded_last_target"}` is incremented — no infinite failover loop.
4. **Byte Preservation** — Any bytes read during the probe are replayed through a `prefixedReadCloser` so non-empty/non-error streams are forwarded exactly as received.

**Mid-stream errors (after headers are committed)** are handled separately: `internal/stream/reader.go` classifies data payloads as errors via `IsStreamErrorPayload` (`internal/stream/errors.go`) and notifies the upstream observer with an `"error"` event, so the per-target circuit breaker records failures even when failover at the probe stage already occurred or when the probe was disabled. This keeps cooldown/circuit-breaker state accurate for future requests.

When `early_stream_error_failover` is disabled, the probe still detects empty streams (driven by `empty_stream_as_error`), but SSE error payloads are forwarded to the client untouched.

## Stream Continuation

Providers sometimes truncate an SSE stream mid-generation: the client has received content deltas, but the stream ends without a terminal `finish_reason` and without `data: [DONE]`. Historically this surfaced to the agent as a cut-off assistant message. When `governance.stream_continuation` is enabled (default: `true`), Nenya transparently resumes the interrupted generation:

1. **Detection** — When an upstream stream ends with content already streamed but no terminal event, the recovery layer (`internal/proxy/stream_recovery.go`) classifies the ending. A tool call in flight disables continuation entirely (partial tool-call payloads cannot be safely resumed).
2. **Re-dispatch** — The gateway re-sends the request to the **same target** with the partial assistant message appended to the `messages` array (including partial `reasoning_content` when `stream_continuation.include_reasoning` is set, default `false`). The model continues from where it stopped.
3. **Attempt budget** — `stream_continuation.max_attempts` (default `2`, capped at `5`) bounds the total attempts _including_ the original request, so amplification is bounded.
4. **Transparency** — Continuation chunks are appended to the same SSE stream; the client sees one seamless response.

Metrics: `nenya_stream_interrupts_total{model,provider,reason}` counts interrupted upstream streams (`reason="timeout"`, `"truncated"` for a mid-generation cut, or `"empty"` for a content-less stream — 352a3a99), and `nenya_stream_continuations_total{model,provider,reason}` counts continuations by outcome: `recovered`, `gave_up_no_content`, `gave_up_tool_call`, `gave_up_redispatch`, or `gave_up_exhausted`.

Cross-model fallback resume is opt-in (345cedc3): `stream_continuation.same_model_only` defaults to `true`; an explicit `false` resumes onto the next eligible failover candidate — skipping wire formats that break the transformer carry-over — and falls back to the same target when none exists.

## Sticky Session Routing (SessionRouter)

The `sticky` agent routing strategy (`agents.<name>.strategy`) pins a conversation to a single provider/model so provider-side prefix caches stay warm across turns. Implementation lives in `internal/routing/session.go`:

- **Session key** — SHA-256 over `authenticated caller subject (digest of the API key token) + agent name + system prompt + first user message`. The caller subject binds every session-derived decision (pin, account preference, affinity fork, synthesized session header) to one API key (NENYA-196). Semantically identical conversations map to the same pin; unrelated conversations spread via the agent request counter (same rotation as `round-robin`). Note the capacity implication: the 512-pin LRU is shared by all keys, so a deployment with N active keys holds up to N distinct conversations per slot budget and evicts idle pins sooner.
- **Pin store** — In-memory LRU map capped at 512 pins (shared across API keys; session keys are per key). Each pin records the chosen target, the serving account ID, and a last-seen timestamp; idle pins expire after `sticky_session_ttl_seconds` (default `3600`, max `86400`) and the session re-pins on its next request.
- **Account pinning** — On multi-account providers, target build resolves the pinned account first via `AccountManager.SelectAccountByID` and prefers it over LRU selection for the pinned provider/model entry. Health gates: present in the pool, active, not rate-limited (cooldown), not model-locked, and not billing-exhausted (`BillingTracker.IsExhausted`, checked at the gateway layer). Any miss falls back to the normal LRU path. Single-account (legacy `api_key`) providers are unaffected.
- **Failover behavior** — If the pinned account goes cooling, model-locked, or billing-exhausted mid-session, target build silently selects a sibling account (LRU) for the same provider/model and the pin follows the sibling (recorded as `reason="failover"`). If the whole pinned target is lost (cooling, filtered by billing exhaustion, or no longer context-compatible), the session re-pins to the next healthy target. A pin whose provider/model **and account** still match the served target is never re-pinned; account drift re-pins the session to the served sibling, except when the served target carries no account (resolution failed entirely), in which case the pin is preserved for recovery.
- **Reload survival** — Pins are held outside the agent config objects and survive SIGHUP configuration reloads.

Metrics: `nenya_session_active` (gauge, non-expired pins) and `nenya_session_pin_changes_total{reason}` with reasons `new`, `failover`, `expired` (idle TTL), and `evicted` (LRU cap).

See [Agent Routing Strategies](ROUTING.md#agent-routing-strategies) for configuration.

## Latency Tracker

`infra.LatencyTracker` tracks two per-(model, provider) dimensions: the upstream response-header latency and — for streaming requests — the time-to-first-effective-output (NENYA-178). When `context.auto_reorder_by_latency` is enabled, targets are sorted by historical median latency (fastest first) before routing; the TTFT median (`TTFT(model, provider)`, also exposed in `/statsz` and as `nenya_ttft_seconds`) feeds latency-aware routing, and the slow-call circuit breaker (NENYA-153) consumes the same per-request first-output measurement.

### Implementation

- **Sorted buffer**: Samples are maintained in sorted order via incremental binary-search insertion — O(n) per `Record()` instead of O(n log n) full sort. The median is a direct index lookup (`buf[len/2]`).
- **Sliding window**: At most 100 samples per model/provider key. When the buffer overflows, the oldest sample is dropped via explicit copy to a new slice (prevents the underlying array from leaking memory).
- **Eviction**: Stale entries (no updates for 1 hour) are swept by `Record`/`RecordTTFT`, throttled to at most once per `latencyEvictInterval` so the hot path stays O(1).
- **TTFT clock**: the streaming path starts the clock at dispatch and stops it at the first frame `stream.HasEffectiveOutput` accepts, recorded by `RecordTTFT`; reasoning-only frames are excluded unless `governance.ttft_include_reasoning` is set, a continuation re-dispatch is not measured, and the buffered MCP replay path records nothing (it never streams upstream).
- **Jitter**: `LatencyTracker.SortByLatency` applies ±5% random jitter to median latencies before comparison to prevent thundering herd — all clients hitting the same fastest provider simultaneously. The jitter function is injectable for deterministic testing.

## Graceful Degradation

Nenya is designed to never break the flow between AI coding clients (OpenCode, Aider) and upstream providers. The following mechanisms ensure resilience:

### Best-Effort vs Fail-Closed Content Pipeline

The token-saving stages (prefix cache, compaction, tool-call/thought pruning, window, TF-IDF truncation) and engine interception under `bouncer.fail_open=true` run best-effort: a failure is logged and the request proceeds with the interceptor output.

The **security** stages do not: `RedactInterceptor`, `SpotlightInterceptor`, `InjectionInterceptor`, and `EntropyInterceptor` implement `Strict()` and fail closed on operational faults — the request aborts with `503 error_kind=internal_error` rather than forwarding unprocessed content (see [Interceptor Chain](#interceptor-chain)). Policy decisions always abort too: strict injection rejections and bouncer fail-closed rejections return `403` with their specific `error_kind`.

### Skip on Engine Failure

When `bouncer.fail_open` is `true` (default):

- **Soft limit** (Tier 2): Engine summarization fails → original payload forwarded unchanged
- **Hard limit** (Tier 3): Engine summarization fails → original payload forwarded unchanged (not truncated). When `tfidf_query_source` is set and TF-IDF reduces the payload below `soft_limit`, the engine call is skipped entirely.

This means users without a local Ollama instance can use Nenya purely as a routing proxy with regex-based secret redaction.

### Exhaustive Fallback

For agents with multiple models in a fallback chain, non-retryable errors (e.g., HTTP 400, 401) from one provider still try the next provider before returning an error to the client. Only when all targets are exhausted does the gateway return an error.

### Client Disconnect Cleanup

When a client disconnects during SSE streaming, the upstream connection is aborted and a 5-second timeout ensures the stream copy goroutine doesn't leak indefinitely.

### Empty-Stream Detection

When an upstream provider returns `200 OK` with a zero-byte body, Nenya can optionally treat this as a failure (when `governance.empty_stream_as_error` is enabled, default `true`). A structured SSE error payload is emitted to the client, which OpenCode recognizes as a retryable error, allowing fallback to the next target in the agent chain. This prevents the client from hanging on an empty response and provides observability via the `nenya_empty_stream_total` metric. When disabled, empty streams are treated as successful responses for backward compatibility.

### MCP Graceful Degradation

MCP integration follows the same best-effort philosophy:

- **Server unreachable**: If an MCP server is unreachable at startup, tools from that server are not injected. A warning is logged. Other MCP servers and the request itself proceed normally.
- **Server goes down mid-session**: The MCP client's HTTP+SSE transport detects the disconnection. The tool index is still available from cache, but new tool calls to that server will fail with an error result. The error is returned as a tool result to the LLM, which can decide to retry or inform the user.
- **Timeout**: Each MCP tool call has a 30s timeout (configurable per-server). Timeouts are returned as error results.
- **Max iterations**: The MCP multi-turn loop has a configurable max iteration count (default: 10). When exhausted, the last buffered response is replayed to the client.

## Context Package Usage

Nenya follows Go context best practices for request-scoped values, cancellation, and timeouts:

### Context Propagation

- **Incoming requests**: `r.Context()` from `http.Request` is the root context for each client request
- **Request lifecycle**: Context is threaded through the entire call stack: `handleChatCompletions` → routing → validation → upstream calls
- **Gateway initialization**: Startup/shutdown contexts are created in `main.go` and passed to `gateway.New()` and `Reload()`
- **Validation**: Config/health check validation functions accept `context.Context` to allow cancellation during startup

### Timeout Enforcement

Each outbound call path applies appropriate timeouts:

- **Chat completions**: Uses `provider.TimeoutSeconds` from config (falls back to transport-level timeouts)
- **Embeddings/Responses**: Uses `provider.TimeoutSeconds` from config
- **Passthrough**: Uses `provider.TimeoutSeconds` from config
- **Auto-search**: 10-second timeout to bound MCP search latency
- **Model discovery**: 10-second timeout per provider fetch (concurrent)
- **MCP multi-turn loop**: 5-minute overall deadline to prevent runaway loops
- **MCP tool calls**: 30-second timeout per tool call
- **Health checks**: 5-second timeout for provider availability checks

### Goroutine Lifecycle

All goroutines respect context cancellation or use detached contexts:

- **Stream copying goroutines**: Use request context via `copyStream(ctx, ...)`
- **Discovery goroutines**: Use parent context with per-provider timeout via `context.WithTimeout`
- **Response cache evictor**: Uses `sync.WaitGroup` for clean shutdown on gateway stop
- **MCP auto-save**: Uses `context.Background()` for fire-and-forget semantics (best-effort, outlives request)
- **Background loops**: Use dedicated cancellation channels (`closeCh`, `stopCh`)

### Loop Cancellation

Long-running loops regularly check for cancellation:

- `pipeSSE` → `select { case <-ctx.Done(): }`
- `copyStream` → `if ctx.Err() != nil`
- MCP multi-turn loop → `select { case <-mcpLoopCtx.Done(): }`
- MCP transport loops → `select { case <-closeCh: }`
- Background workers → `select { case <-stopCh: }`

This ensures prompt cleanup during graceful shutdown, client disconnect, or timeout scenarios.

## IDE Compatibility

Nenya detects IDE clients (Cursor, OpenCode) via `User-Agent` header inspection and adapts the content pipeline to preserve code structure. Unknown clients get standard pipeline behavior with zero regression risk.

### Client Classification (`internal/pipeline/client.go`)

`ClassifyClient(headers http.Header)` returns a `ClientProfile{IsIDE, ClientName}`. Inspects multiple headers (`User-Agent`, `Editor-Version`, `Editor-Plugin-Version`). Detection patterns are extensible via the `clientPatterns` registry.

### IDE-Aware Pipeline Behavior

| Stage                    | Non-IDE Clients                                | IDE Clients                                                                                                                                                                     |
| ------------------------ | ---------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| **Secret redaction**     | Regex on entire text                           | Same — redacts unconditionally including inside code fences                                                                                                                     |
| **Text compaction**      | Collapse blank lines, trim whitespace          | **Skipped entirely** — preserves whitespace and line references                                                                                                                 |
| **Tool call pruning**    | Compact old assistant+tool pairs               | **Skipped entirely** — preserves full tool context for IDE agents                                                                                                               |
| **Thought pruning**      | Strip `<think.../think>` reasoning blocks      | Same — reasoning tokens stripped from assistant history. The `reasoning_content` field is preserved in the shared pipeline and stripped per-target for non-reasoning providers. |
| **Truncation**           | Character-boundary middle-out                  | Same — character-boundary middle-out (code-aware paragraph snapping lives on the TF-IDF path below)                                                             |
| **TF-IDF Truncation**    | Same as IDE — when `tfidf_query_source` is set | Same — splits into blocks, scores by relevance, keeps highest-scoring. Pure Go, zero network calls.                                                                             |
| **Engine summarization** | Generic privacy filter prompt                  | Code-preserving prompt — only redacts secrets, never restructures code                                                                                                          |

### Code Fence Detection (`internal/pipeline/code_detect.go`)

`DetectCodeFences(text)` returns `[]CodeSpan{Start, End, Language}` for markdown fenced code blocks (` ``` `). Used by code-boundary-aware truncation and summarization to avoid cutting inside code blocks.

### Structured Content Handling (`internal/gateway/gateway.go`)

`ExtractContentText` handles the full OpenAI content array spec:

- `{type: "text"}` — concatenated as before
- `{type: "image_url"}` — replaced with `[image]` placeholder for token counting
- `{type: "input_json"}` — serialized to JSON for token counting

Tool call fields (`tool_calls`, `tool_call_id`, `function_call`) pass through sanitization unmodified.
