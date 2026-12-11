# Data-Flow Threat Model (STRIDE + LINDDUN)

Nenya's data-flow threat model, mapped to the shipped defenses. Scope:
the gateway process and its adjacent channels — the coding-agent client,
the upstream providers, the local engine, MCP servers, and the
operator's surfaces (config, secrets, audit log, metrics). Out of
scope: the client's own trustworthiness (the client is the
authenticated principal), the providers' internal handling (bounded by
the gateway's outbound policy), and host-level security beyond secret
loading (systemd credentials, file modes — see docs/SECURITY.md).

Method: every data flow is enumerated, then walked against STRIDE
(spoofing, tampering, repudiation, information disclosure, denial of
service, elevation of privilege) and LINDDUN (linkability,
identifiability, non-repudiation, detectability, disclosure,
unawareness) — privacy axes for the traffic the gateway exists to
protect. Each threat names the shipped mitigation (with the phase that
shipped it) or an ACCEPTED limitation with its rationale. This document
is the review anchor for the privacy wave (NENYA-343..367); every
"shipped" claim is verifiable at the cited file.

## Flows

F1. Client → gateway (ingress): chat/messages bodies, tool schemas,
    session headers, frame fields, credentials (Bearer key, BYOK
    header).
F2. Gateway → provider (egress): the marshaled upstream body +
    credentials (provider keys, BYOK-injected credential).
F3. Provider → gateway (response): SSE streams, buffered bodies,
    usage/cost fields.
F4. Gateway → client (response): the (possibly rewritten) stream or
    body, structured errors.
F5. Gateway ↔ MCP servers: tool discovery, tool-call dispatch, tool
    results.
F6. Gateway ↔ local engine: summarization/judgment payloads (bouncer,
    window compaction, advisory judgments).
F7. Operator surfaces: config + secrets loading, `/statsz`/`/metrics`,
    the audit log file, the pipeline preview endpoint.

## F1 — Client → gateway ingress

| Threat | Mitigation / status |
|---|---|
| S Spoofing: a stolen or guessed key impersonates a principal | Bearer auth with strength-validated keys (`config/validate.go` — weak/default tokens refuse boot); per-key RBAC roles, agent scoping, endpoint allowlists (`internal/auth/rbac.go`) with expiry and disable enforced at authentication (`internal/proxy/handler.go` authenticateAndAuthorize); denials counted `nenya_auth_denials_total` |
| S Spoofing: browser-origin requests impersonate the agent | Fetch-metadata + Sec-Fetch origin policy with allowlist (`internal/proxy/browserguard.go`) |
| T Tampering: a hostile frame smuggles provider knobs the operator never sanctioned | Request-frame field policy — unknown/forbidden top-level fields audited, stripped, or refused terminal-400 (NENYA-365, `internal/routing/frame_policy.go`); duplicate-param conflicts resolve canonically (NENYA-179/186) |
| T Tampering: injection content rides in messages/tool schemas | Two-tier injection detection (tier-1 deterministic, tier-2 advisory LLM escalation that can only strengthen — `internal/pipeline/injection_interceptor.go`); untrusted-content spotlighting (NENYA-136); harness-envelope exemptions are structurally bounded (NENYA-186) |
| I Information disclosure: secrets in the ingress body leak into logs, cache keys, or the audit trail | Tier-0 redaction across text + JSON-encoded tool arguments (NENYA-348), confusable/hidden-text candidate matching (NENYA-349), literal secret values via secret references (NENYA-350), outbound invisible-text guard (NENYA-351); structured logs never carry payloads (model-label guard on metric labels, NENYA-144); the preview endpoint runs on fresh sink-less instances so simulated redactions never write the audit log (NENYA-364) |
| I Information disclosure: BYOK credential confusion | BYOK credentials are request-scoped, excluded from the shared cache, and take no part in shared breaker/cooldown/billing state (NENYA-195) |
| D Denial of service: oversized bodies, hostile schemas, schema bombs | `http.MaxBytesReader` admission cap + payload budget; tool/`response_format` schema budget checks → 400 (`jsonschema` sanitization + budget, NENYA-172); preview cap 1 MiB (NENYA-364) |
| E Elevation: non-admin access to operator tooling | `/v1/pipeline/preview` requires the admin role in-handler on top of RBAC route auth (NENYA-364); `/statsz`/`/metrics` default to authenticated with a telemetry-exposure switch (NENYA-131) |
| L Linkability: the client's session identity is linkable across providers | Session identity is namespaced, sanitized against transport rejection, and propagated per provider convention (NENYA-143); prompt-cache affinity keys bind per provider (NENYA-158) — ACCEPTED: linkability is the feature the caching economics require; operators opt in per provider |

## F2 — Gateway → provider egress

| Threat | Mitigation / status |
|---|---|
| I Disclosure: credentials leak into upstream URLs or third parties | Provider keys injected header-only (`routing.InjectAPIKeyWithGatewayCtx`); URL userinfo is redacted on first-party surfaces (AUD-68); secrets never appear in metric labels (NENYA-144 label guard) |
| I Disclosure: secrets SURVIVE every transform into the final body | Dispatch verification pass over the marshaled body — log/redact/block, audit-log integration (NENYA-363, `internal/proxy/dispatch_verify.go`); matched text never leaves the verifier |
| I Disclosure: client identity channels the operator forbids | Frame-policy `deny` strips e.g. `metadata.user_id` (NENYA-365) |
| T Tampering: the transformed body drifts from the reviewed semantics | Single funnel `buildUpstreamRequest`; the transform-failure fallback can never bypass the frame-policy sentinel (NENYA-365 pins) or the dispatch verifier (NENYA-363 pins); idempotency keys bind to the DISPATCHED body (NENYA-165) |
| R Repudiation: no record that a secret left the building | The tamper-evident redaction audit log — hash-chained, restarts never heal over tampering (NENYA-362); `audit-verify` + the operator runbook |
| D DoS: provider slowness/hangs exhaust resources | Per-write re-armed stall deadline (NENYA-155), inter-chunk idle timeout, bounded retries (`util.DoWithRetry`), circuit breakers, concurrency limiter |
| L Linkability: the body fingerprint identifies the client across providers | ACCEPTED: prompt-cache stability REQUIRES stable transforms (NENYA-9/177 discipline); the frame policy's strip mode reduces client-controlled distinctiveness (NENYA-365) |

## F3/F4 — Provider response → client

| Threat | Mitigation / status |
|---|---|
| I Disclosure: the model echoes secrets (from injected context or its own generation) | Output-side: ExfilGuard URL policy with optional DNS-reachability (NENYA-345/354), canary tripwire on every egress channel (the egress canary phase, `internal/pipeline/canary.go` + `internal/stream/exfil.go`), secret stream filter with hold-back, invisible-text guard stripping hidden characters FIRST so later guards match normalized text (NENYA-351), streamed tool-call argument assembly + guard (NENYA-344/345) |
| T Tampering: the stream mutates mid-transit (injection INTO output) | Content-policy refusal failover (NENYA-191 class), mid-stream error classification; egress guards hold tails so cross-chunk constructs are evaluated (ExfilGuard) |
| T Tampering: a hallucinated package lures the operator into a slopsquatting install | Package-hallucination advisory — install commands in model output surfaced per ecosystem (NENYA-366). ACCEPTED: offline the gateway cannot verify existence; the advisory is a risk surface, not a verdict, and the tool-call execution channel is unobserved this phase |
| I Disclosure: hidden characters smuggle content past human review | Invisible-text guard strips/logs the narrow/extended ignorable sets (NENYA-351) |
| R Repudiation: "the gateway altered my output" | Egress mutations are counted (`nenya_invisible_text_total`, `nenya_exfil_events_total`, tool-args guards) and the audit log records redaction events structurally (NENYA-362); the chat path logs the VERIFIED body at Debug (NENYA-363) |
| D DoS: slow clients / cut streams | Stall deadline + stream continuation (NENYA-7/155); the reader pools buffers so a stream cannot retain them |
| U Unawareness (LINDDUN): the client cannot tell the gateway altered its output | Rewrites are visible-by-design markers (`[image omitted]`, `[unsendable content]`, redaction labels) and counters (`nenya_invisible_text_total`, `nenya_exfil_events_total`, tool-args guards); the chat path logs the VERIFIED body at Debug (NENYA-363); ACCEPTED: marker transparency favors awareness over stealth |

## F5 — MCP flows

| Threat | Mitigation / status |
|---|---|
| S Spoofing: a malicious MCP server feeds instructions | Spotlighting envelopes untrusted tool output (NENYA-136); injection re-scan of appended tool results (NENYA-136 deterministic subset); tool-result vision gate (NENYA-149) |
| I Disclosure: tool args carry secrets upstream | The args surface is redacted JSON-aware (NENYA-348) with checksum-validated gate and the confusable pass (NENYA-349); the tool-args egress guard (NENYA-345) |
| T Tampering: hostile tool schemas | Schema sanitization + budget (`jsonschema` package, NENYA-172; the sanitization-hardening phase `f3e3f457`) |
| E Elevation: over-broad MCP tool surface | Per-server include/exclude globs + relevance-based tool selection (NENYA-162); permission capping tracked (backlog) |
| D DoS: dead MCP servers wedge dispatch | Discovery failures surface (`nenya_mcp_server_status_total`, NENYA-152); a mid-session outage serves the last-known catalog marked stale (bounded, `nenya_mcp_stale_catalog_serves_total`, c255b375) instead of blanking the surface, and a provably removed endpoint (404/410 handshake) hard-drops with `error_kind=mcp_unavailable`; tool-search reduces injected surface |

## F6 — Local engine flows

| Threat | Mitigation / status |
|---|---|
| I Disclosure: payloads sent to the summarization engine leak secrets the request path redacted | The engine receives POST-pipeline payloads; engine callers are fail-closed on the same contracts (judgment layer); the startup self-loop guard prevents engine→gateway→engine loops (the engine self-loop phase, `1aaa1457`) |
| S Spoofing: a malicious "engine" target is a provider that stores data | Engine targets are config-declared; the systemone/discovery hardening phases bound decision-only models (`e244dc55`/`3b9fce36`) |
| T Tampering: a summary itself becomes an injection vector | Summary fidelity gate on window compaction (judgment `summary_fidelity`, fail-closed) |

## F7 — Operator surfaces

| Threat | Mitigation / status |
|---|---|
| T Tampering: the audit log is edited to hide redaction events | Hash chain + verify + REFUSAL to open a corrupted file (evidence preserved; restarts never heal over tampering — NENYA-362). ACCEPTED: pure tail truncation is undetectable without an off-host anchor |
| I Disclosure: the preview endpoint leaks pipeline internals | Admin-only (role gate in-handler + RBAC), no upstream call, no engine call, no audit/counter pollution (NENYA-364) |
| I Disclosure: secrets in config land on disk unguarded | Secret references (env:/file:) keep the plaintext off disk entirely — the secrets document holds only the reference — with strength validation on the RESOLVED value and reload continuity (NENYA-166); literals via `secrets.secret_values` compile alongside the presets without disabling preset expansion (NENYA-350) |
| R Repudiation: "the gateway never told me" | `/statsz` machine-readable + text formats (NENYA-144), cost model explainability (NENYA-121..130), the audit log |
| E Elevation: config injection via include patterns | Config.d layering + JSONC loader hardening (NENYA-339 class); unknown fields audited (NENYA-186) |

## Accepted limitations (the honest list)

1. Offline package verification is impossible — the package advisory is
   a risk surface, not a verdict (NENYA-366), and the tool-call
   execution channel is unobserved.
2. Audit-log tail truncation is undetectable without an off-host
   anchor; pair the log with an external copy (NENYA-362).
3. The package advisory's window fuses chunk boundaries — synthetic
   fusion across independent surfaces can produce advisory-only noise
   (never a miss); observe-only by design (NENYA-366).
4. Frame-policy strip/block covers the chat funnel; passthrough
   endpoints forward unframed bodies (NENYA-365).
5. The package advisory and dispatch verifier are per-attempt counters
   (restored failover payloads re-fire); the NENYA-365 frame-policy
   warn gates once-per-request, while the NENYA-363 dispatch-verify
   Warn is per-attempt like its counter (NENYA-363/365).
6. Word-boundary-anchored redaction patterns miss identifiers embedded
   in adjacent word characters (`x4111…`) — accepted since the
   financial presets (Tier-0 limitation).
7. Engine (local summarizer) visibility into payloads is inherent to
   summarization; the engine is a config-declared trust boundary.

## Docs sync

- `docs/CONFIGURATION.md` — every defense's operator surface
  (`redact_preset`/`secret_values`, `exfil_guard`, `canary`,
  `invisible_text`, `tool_egress`, `dns_check`, `dispatch_verify`,
  `request_frame`, `package_advisory`, `redaction_audit`, preview
  endpoint).
- `docs/ARCHITECTURE.md` — the input-side final gate, output-side
  defenses, egress chain order, and this document's mitigations at
  file level.
- `AGENTS.md` §6 — the error-kind taxonomy (`dispatch_blocked`) and
  the core-workflow entries the waves shipped.
