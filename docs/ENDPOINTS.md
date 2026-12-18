# Extension API Endpoints

Nenya provides first-class proxy support for several OpenAI-compatible API endpoints beyond chat completions. These endpoints are routed to a configured provider (defaulting to `openai` unless otherwise noted), automatically injecting the provider's API key.

## Authentication

All endpoints require `Authorization: Bearer <client_token>`.

### Response Headers (attribution)

Chat responses carry attribution headers describing what the gateway did while serving the request:

- `X-Nenya-Attempted-Failovers` — the dispatched-and-failed targets, in sweep order, comma-joined as `provider/model` (failover ledger, 88839603). Absent unless at least one dispatched target failed — a first-attempt success carries neither header (a same-target retry that succeeds after a failure still records the failed attempt); streaming responses carry the same attribution as buffered ones.
- `X-Nenya-Failover-Reason` — the failure class of the last dispatched-and-failed target (e.g. `5xx`, `4xx`, `stream`), even when that failure did not lead to another target (exhaustion, same-target retry). Paired with the header above; when the sweep exhausts every target, the structured exhaustion error additionally names `targets_failed` distinctly from `targets_skipped`.
- `X-Nenya-Dropped-Content` — comma-joined kinds of content a format translation could not represent (NENYA-176; e.g. `redacted_thinking`, `thinking_signature`, `document`, `image_url`, `response_format`). Kinds are sanitized and deduped, bounded to 8 distinct kinds per translation report (overflow collapses to `other`; a merged multi-translation header can carry more), and merged across all translations of the same request. Reports are annotations only — they never fail the request — and allowlisted kinds are counted under their own label in `nenya_unsendable_content_total{kind}`; unknown kinds collapse to the `other` metric label (the header still carries the sanitized kind).

## Endpoints

### Pipeline Preview (NENYA-364, admin-only)

```
POST /v1/pipeline/preview
```

Admin-only dry run of the deterministic security pipeline (redact → tier-1 injection → entropy, production priority order) over a ≤1 MiB chat-completions-shaped body. Reports per-stage outcomes (`modified`/`skipped`/`would_reject`) plus the payload that WOULD dispatch — no upstream call is made, no audit entries or counters touched. Strict `would_reject` stops the preview where production aborts; over-cap → 413. Requires `api_keys.roles` to contain `admin` (`read-only`/`user` → 403). Metric: `nenya_pipeline_preview_total{outcome}`. Full contract: `docs/CONFIGURATION.md` §Pipeline preview endpoint.

### Image Generation

```
POST /v1/images/generations
```

Generate images from text prompts. Proxied to the upstream provider's `/v1/images/generations` endpoint.

**Default provider:** `openai`

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"prompt":"A beautiful sunset","n":1,"size":"1024x1024"}' \
  http://localhost:8080/v1/images/generations
```

### Audio Transcription

```
POST /v1/audio/transcriptions
```

Transcribe audio files to text. Sends multipart/form-data to the upstream provider's `/v1/audio/transcriptions` endpoint. The original `Content-Type` (including boundary) is preserved.

**Default provider:** `openai`

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -F "file=@audio.mp3" \
  -F "model=whisper-1" \
  http://localhost:8080/v1/audio/transcriptions
```

### Text-to-Speech

```
POST /v1/audio/speech
```

Generate audio from text. Proxied to the upstream provider's `/v1/audio/speech` endpoint. Returns the audio stream (e.g., `audio/mpeg`) directly.

**Default provider:** `openai`

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"model":"tts-1","input":"Hello world","voice":"alloy"}' \
  http://localhost:8080/v1/audio/speech -o speech.mp3
```

### Content Moderation

```
POST /v1/moderations
```

Classify text for potentially harmful content. Proxied to the upstream provider's `/v1/moderations` endpoint.

**Default provider:** `openai`

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"input":"I want to harm someone"}' \
  http://localhost:8080/v1/moderations
```

### Re-ranking

```
POST /v1/rerank
```

Re-rank documents by relevance to a query. Proxied to the upstream provider's `/v1/rerank` endpoint.

**Default provider:** `cohere` (falls back to any available provider)

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "model":"rerank-english-v2.0",
    "query":"What is the capital of France?",
    "documents":["Paris is the capital.","The Eiffel Tower is in Paris."]
  }' \
  http://localhost:8080/v1/rerank
```

### Anthropic Messages API

```
POST /v1/messages
```

Anthropic Messages API endpoint with bidirectional format conversion between OpenAI and Anthropic wire formats. Supports Anthropic-native clients directly. Proxied to the upstream provider's `/v1/messages` endpoint.

**Default provider:** `anthropic` (falls back to any available provider)

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -H "anthropic-version: 2023-06-01" \
  -d '{
    "model":"claude-3-5-sonnet-20241022",
    "max_tokens":1024,
    "messages":[{"role":"user","content":"Hello"}]
  }' \
  http://localhost:8080/v1/messages
```

### Token Counting (6e4343be)

```
POST /v1/messages/count_tokens
POST /v1/chat/completions/count_tokens
```

Gateway-consistent token estimation for Claude Code-class clients (no provider round-trip): the response is `{"input_tokens": N}` where `N` is the NENYA-157 composition the pipeline itself budgets with — message text (cl100k BPE), 4 tokens of framing per message, serialized tool/`response_format` declarations (+8 framing each), and each image by pixel area. The body is counted as-received (shape-agnostic: the composition reads `messages`/`tools`/images from either wire shape), so estimates are gateway-consistent by construction (NENYA-135 calibrates this same composed measure per model). No upstream call, no cache interaction, no engine call.

**Roles:** `user`/`admin` (the user-endpoint family; `read-only` is denied by method). Malformed JSON → `400` `invalid_request`; over-cap body → `413` `payload_too_large`.

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"model":"claude-3-5-sonnet-20241022","max_tokens":16,"messages":[{"role":"user","content":"Hello"}]}' \
  http://localhost:8080/v1/messages/count_tokens
# → {"input_tokens": 12}
```

### Files

```
POST   /v1/files
GET    /v1/files
GET    /v1/files/{file_id}
DELETE /v1/files/{file_id}
```

File management operations for uploading, listing, retrieving, and deleting files. Proxied to the upstream provider's files endpoints.

**Default provider:** `openai` (falls back to any available provider)

**Example (upload):**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -F "file=@document.pdf" \
  -F "purpose=assistants" \
  http://localhost:8080/v1/files
```

### Batch Operations

```
POST /v1/batches
```

Batch API operations for processing multiple requests asynchronously. Proxied to the upstream provider's `/v1/batches` endpoint.

**Default provider:** `openai` (falls back to any available provider)

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "input_file_id":"file-abc123",
    "endpoint":"/v1/chat/completions",
    "completion_window":"24h"
  }' \
  http://localhost:8080/v1/batches
```

### Responses API

```
POST /v1/responses
```

Responses API passthrough endpoint. Proxied to the upstream provider's `/v1/responses` endpoint.

**Default provider:** `openai` (falls back to any available provider)

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "input":"What is the capital of France?",
    "model":"gpt-4o"
  }' \
  http://localhost:8080/v1/responses
```

## Agent-to-Agent (A2A)

```
POST /v1/a2a
```

Agent-to-Agent communication protocol (Google A2A). Proxied to the upstream provider's `/v1/a2a` endpoint.

**Default provider:** `gemini` (falls back to any available provider)

**Example:**
```bash
curl -X POST -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"agent_id":"agent-123","message":"Hello from agent A"}' \
  http://localhost:8080/v1/a2a
```

## RBAC Enforcement

All `/v1/*` endpoints enforce role-based access control (RBAC) when using API keys:

- **Roles**: `admin` (unrestricted access), `user` (all endpoints except admin-only), `read-only` (GET requests only)
- **Agent Scoping**: API keys can be restricted to specific agents via `allowed_agents` list (empty = all agents; the names are validated against `agents` at load, and on `/v1/responses` the list is matched against the request's `model`). A chat request that omits `model` is rejected with `400` rather than skipping scoping.
- **Endpoint Allowlists**: API keys can define `allowed_endpoints` for fine-grained access control (HTTP method + path)
- **Key Validation**: Keys must be enabled and not expired
- **Primary Token**: The primary token (`NENYA_PRIMARY_TOKEN`) bypasses RBAC restrictions


`/v1/responses` notes: the create endpoint (`POST /v1/responses`) requires a model that can be read as a non-empty string, and request paths are canonicalized (percent-decoding to a fixed point, then cleaning; trailing slashes on sub-paths are normalized) before both the safety check and the upstream URL. When the model is absent or does not resolve to a configured provider, the request falls back to a deterministic default provider (the first of `deepseek`, `openai`, `anthropic`, `openrouter` with a key, else the alphabetically first keyed provider) — there is no rotation on that fallback path.
See the main documentation for RBAC configuration details.

## Provider Selection

For each endpoint, the gateway selects a provider in this order:

1. Preferred provider (named above) — if configured and has an API key
2. Any configured provider with an API key (first found)

To configure a specific provider for an extension endpoint, add it to your config's `providers` section with the desired name.

## Custom Endpoint URLs via FormatURLs

Providers can override the upstream URL for any extension endpoint using the `format_urls` map in the provider configuration:

```json
{
  "providers": {
    "my-openai": {
      "url": "https://api.my-openai.com/v1/chat/completions",
      "format_urls": {
        "images/generations": "https://images.my-openai.com/v1/images/generations",
        "moderations": "https://moderation.my-openai.com/v1/moderations"
      }
    }
  }
}
```
