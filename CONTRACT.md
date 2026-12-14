# Nenya Consumer Contract

**Contract version: `1`** · Status: **spec-first** (normative target)

This document is the interface contract between Nenya and any external manager or
tooling that installs, configures, or observes it — primarily
[nenyactl](https://github.com/gumieri/nenyactl).

The rule is one-directional:

> **Nenya owns the mechanism. The consumer owns the invocation.**

An external tool must be able to operate correctly **without reading Nenya's
source code**. Every fact it needs is in this document, exposed through a
versioned CLI surface and machine-readable JSON.

The contract is implemented with the Go standard library only; it does not
weaken Nenya's zero-dependency guarantee.

## How to read the status column

Every surface is tagged:

| Tag          | Meaning                                                                                                     |
| ------------ | ----------------------------------------------------------------------------------------------------------- |
| **stable**   | Implemented and guaranteed today.                                                                           |
| **target**   | Normative in contract v1, to be implemented. Consumers may code against it; until it ships, feature-detect. |
| **internal** | Explicitly **not** contract. May change at any time.                                                        |

---

## Table of contents

1. [Scope and stability](#1-scope-and-stability)
2. [Contract versioning](#2-contract-versioning)
3. [CLI surface (stable)](#3-cli-surface-stable)
4. [CLI surface (target)](#4-cli-surface-target)
5. [On-disk layout and precedence](#5-on-disk-layout-and-precedence)
6. [Secrets](#6-secrets)
7. [Release artifacts](#7-release-artifacts)
8. [Service units and lifecycle](#8-service-units-and-lifecycle)
9. [HTTP surface for consumers](#9-http-surface-for-consumers)
10. [Change process](#10-change-process)
11. [Appendix A — JSON shapes](#appendix-a--json-shapes)
12. [Appendix B — status matrix](#appendix-b--status-matrix)

---

## 1. Scope and stability

### 1.1 What is contract

- The CLI flags, subcommands, and JSON outputs listed in this document.
- Environment variables listed in this document.
- On-disk config and secrets layout **and precedence** (§5, §6).
- Release artifact names and archive member names (§7).
- Service unit semantics and reload behavior (§8).
- The HTTP endpoints and auth rules listed in §9.
- Signal handling and process exit codes (§3.4 and §8.3).

### 1.2 What is not contract (`internal`)

Consumers MUST NOT depend on any of the following; they may change in any
release without a contract bump:

- Go package paths, exported types, functions, or structs.
- The `github.com/nenya/...` module and its internal packages.
- Config field **ordering**, log message text, and log field names.
- Prometheus metric names/labels beyond those explicitly listed in `README.md`.
- `/statsz` payload shape (it is an operator view, not a machine API).
- The exact contents of the shipped config example.

---

## 2. Contract versioning

- The contract is identified by an integer `contract_version`, currently **`2`**.
- It is surfaced by `nenya version --json` and `nenya describe --json`
  (`contract_version` field), and **target** as `nenya --contract-version`.
- Additive changes (new fields, new commands) keep the same version.
- Removing or renaming a field, or changing its meaning/type, **BUMPS** the
  version.
- Consumers MUST declare the range they support and fail fast with an
  actionable message when the installed Nenya is out of range.
  Recommended consumer constant: `SupportedContract = [1, 1]`.

---

## 3. CLI surface (stable)

### 3.1 Invocation

```
nenya [flags]
```

Nenya is a long-running server. It has no subcommands in the current release;
the target surface in §4 adds inspection commands that exit immediately.

### 3.2 Flags

| Flag                   | Type   | Default                   | Contract meaning                                                   |
| ---------------------- | ------ | ------------------------- | ------------------------------------------------------------------ |
| `-config <path>`       | string | —                         | Single-file config mode. `<path>` MUST be a file, not a directory. |
| `-config-dir <path>`   | string | `/etc/nenya/` (effective) | Directory config mode (see §5).                                    |
| `-verbose`             | bool   | `false`                   | Debug-level logging.                                               |
| `-validate`            | bool   | `false`                   | Validate config + secrets, then exit.                              |
| `-print-config-schema` | bool   | `false`                   | Print the config JSON Schema to stdout, then exit.                 |

The literal flag default for `-config-dir` is empty; `/etc/nenya/` is the
effective fallback when neither a directory nor a file is selected.

**Mode selection:** file mode if `-config`/`NENYA_CONFIG_FILE` is set;
otherwise directory mode. `-config` pointing at a directory is an error.

**Unknown flags fail closed:** the parser rejects unknown flags and malformed
values, writes usage to stderr, and exits `2`. This prevents a typo (for
example in `-config-dir`) from silently starting the server against the default
config.

### 3.3 Environment variables

| Variable                | Effect                                           | Precedence                                                                                                          |
| ----------------------- | ------------------------------------------------ | ------------------------------------------------------------------------------------------------------------------- |
| `NENYA_CONFIG_FILE`     | Single config file path                          | Overrides `-config`; forces file mode                                                                               |
| `NENYA_CONFIG_DIR`      | Config root directory                            | Overrides `-config-dir`                                                                                             |
| `NENYA_SECRETS_DIR`     | Secrets directory                                | Overrides the default `/run/secrets/nenya`, but **not** `CREDENTIALS_DIRECTORY`                                     |
| `CREDENTIALS_DIRECTORY` | systemd credential dir                           | Highest-priority secrets source                                                                                     |
| `CONFIG_DIR`            | Config root used for prompt-file path validation | —                                                                                                                   |
| `PORT`                  | Listening port                                   | Replaces `server.listen_addr` with `:<PORT>`; a host in `server.listen_addr` is discarded unless `HOST` is also set |
| `HOST`                  | Bind address                                     | Only applied together with `PORT`                                                                                   |

`NENYA_CONFIG_FILE` wins over `NENYA_CONFIG_DIR` when both are set.

### 3.4 Exit codes

| Code | Meaning                                                                                                                  |
| ---- | ------------------------------------------------------------------------------------------------------------------------ |
| `0`  | Clean exit: validation passed, or the server shut down gracefully.                                                       |
| `1`  | Any failure: config/secrets load error, validation failure, listener error, server error, or a timed-out drain/shutdown. |
| `2`  | Command-line usage error: unknown flag or malformed value. `-h`/`-help` prints usage and exits `0`.                      |

Machine-readable output (JSON from `-print-config-schema`, and all §4 commands)
is written to **stdout**. Diagnostics and errors are written to **stderr**.

---

## 4. CLI surface (target)

These commands are normative in contract v1. Consumers MUST feature-detect
(e.g. by attempting the command and checking exit status) until they ship.

### 4.1 `nenya version --json` — status: stable

`nenya version --json` exits `0` and prints a single JSON object (Appendix A.1).
`nenya version` and the conventional `nenya --version` print the bare version
string (e.g. `0.15.0`) and exit `0`, so scripts (including `install.sh`) can
parse it directly. This closes the prior defect where `nenya --version` fell
through to server startup because unknown flags were ignored.

### 4.2 `nenya paths --json` — status: stable

Prints the resolved filesystem contract (Appendix A.2): config dir/file,
`config.d`, secrets dir/file, and socket path. Resolution MUST match what the
server actually uses for the same flags/environment. `secrets_dir` is the
secrets merge directory (`NENYA_SECRETS_DIR` or `/run/secrets/nenya`);
`secrets_file` (additive in contract v1; consumers SHOULD feature-detect it) is
the **preferred** single secrets file (`NENYA_SECRETS_DIR`
itself when it names an existing file, else `<NENYA_SECRETS_DIR>/secrets.json`,
else `<config-root>/secrets.json` in directory mode, else `null` when no
preferred target exists — file mode with the env var unset, where `secret set`
falls back to `/run/secrets/nenya/secrets.json`, §4.7). In directory mode it is
the file the shipped unit wires via `LoadCredential`. It names the conventional
target, not
proof of which source the loader picks: `secret set` fails closed when a
higher-priority source would shadow it (§4.7). `mode` is `file` when
`-config`/`NENYA_CONFIG_FILE` selects a single file (only `config_file` is read)
and `directory` otherwise; `paths` never loads config or secrets, so it is safe
to run before either exists.

### 4.3 `nenya describe --json` — status: stable

Prints the effective state a manager needs to render UI and take decisions
(Appendix A.3): resolved paths, effective merged config, secrets sources
searched and the one that won, provider/model catalog, diagnostics, and
`contract_version`.

`describe` is the **single source of truth** for "what config is actually in
effect". A consumer MUST NOT reproduce the merge logic itself. The catalog is
the static registry merged with config (no network discovery), so the output is
deterministic and offline. `describe` is a diagnostic surface and does not fail
when state is absent: a missing config is reported as a `config_not_found`
diagnostic and the effective `config` falls back to defaults, while missing or
invalid secrets are reported as `secrets_not_found`/`secrets_invalid`.

### 4.4 `nenya example-config` — status: stable

Prints the canonical example config (JSONC) to stdout. Consumers MUST use this
instead of embedding a copy. The example MUST load successfully under the
current schema; it is the packaged `examples/example.config.json`, and a test
enforces that it parses (no unknown fields) and loads.

### 4.5 `nenya service-unit` — status: stable

Prints a service unit to stdout so consumers never parse unit files out of a
release archive.

| Flag             | Default                   | Meaning                                        |
| ---------------- | ------------------------- | ---------------------------------------------- |
| `--init`         | `systemd`                 | `systemd` or `launchd`                         |
| `--exec-path`    | `/usr/bin/nenya`          | Absolute path to the installed binary          |
| `--config-dir`   | `/etc/nenya`              | Config root the unit should pass to the binary |
| `--secrets-file` | `/etc/nenya/secrets.json` | Credential source wired into the unit          |

The emitted unit MUST be valid for the requested init system and MUST reference
the supplied paths. With the default flags the output is byte-identical to the
shipped `deploy/nenya.service` / `deploy/nenya.plist`; a non-default
`--config-dir` adds an explicit `--config-dir` argument to the systemd
`ExecStart`, and the launchd unit wires config/secrets through
`NENYA_CONFIG_DIR`/`NENYA_SECRETS_DIR`.

### 4.6 `nenya config set <dotted.key> <value>` — status: stable

Sets a config value using Nenya's own precedence, writing to the canonical
location (§5). `<value>` is parsed as JSON when valid, otherwise as a string.
Writes are atomic; the command prints the path it modified. Because the write
is an atomic rename, a symlinked target is replaced by a regular file rather
than followed — point the command at the real path when the target is a link
into a managed store. This is a **single writer**: consumers MUST call it rather
than editing config files directly, and MUST serialize concurrent invocations
against the same target.

The write target is: the selected single file in file mode (`-config` /
`NENYA_CONFIG_FILE`), otherwise the managed drop-in
`<config-root>/config.d/99-nenya.json`. The `99-` prefix sorts after the
conventional `00-`/`20-` drop-ins, so a written value takes effect; a drop-in
sorting after it still wins, so consumers SHOULD verify the result with
`nenya describe`. The drop-in is created (with `config.d/`) when absent and
unrelated keys already present in the target file are preserved. The rewrite
preserves the target file's existing permissions, and a newly created file uses
the conventional `0644` (§5.4): the shipped systemd unit runs a dynamic user, so
forcing `0600` on a root-owned drop-in would make it unreadable to the service.
A config file that carries MCP header values (the only credential surface the
config accepts) can therefore be made private by the operator once (`chmod 600`)
and the mode is kept.

**Write-preservation guarantee (NENYA-175):** `nenya config set` never silently
destroys operator-owned configuration. Unrelated keys are preserved wherever
they sit — foreign top-level keys, foreign keys inside known sections, and
existing provider/agent entries all survive a write against a nested path or a
top-level key (pinned by round-trip tests). A credential-typed value under
`providers.<name>` additionally passes the boot-time strength check, so the
writer cannot produce a config the gateway refuses to start with (NENYA-192).
When the target key does not exist in the config schema, the command prints a
warning naming the key (typo protection, mirroring the loader's NENYA-19
unknown-field diagnostic; provider, agent, and MCP-server NAMES are map keys
and never warn) — the warning is advisory: the write proceeds unless another
gate (the credential strength check, NENYA-192) rejects the value, and unknown
keys are preserved on disk and ignored at load, because lenient decoding
always wins.

Examples:

```
nenya config set server.listen_addr '":9090"'
nenya config set discovery.auto_agents true
```

### 4.7 `nenya secret set …` — status: stable

The secrets single writer.

| Form                                           | Effect                             |
| ---------------------------------------------- | ---------------------------------- |
| `nenya secret set --provider <name> <api-key>` | Sets `provider_keys[name]`         |
| `nenya secret set --client-token [<token>]`    | Sets (or generates) `client_token` |

Files are created with mode `0600` (the parent directory is created `0755`);
existing unrelated keys are preserved. As with `config set`, the atomic rename
replaces a symlinked target with a regular file rather than following it.

The same write-preservation guarantee applies (NENYA-175): `nenya secret set`
only ever rewrites the one key it names — unrelated `provider_keys` entries,
the `client_token`, and any foreign keys an operator added to `secrets.json`
survive every write (pinned by tests).

The write target is, in order:

1. `NENYA_SECRETS_DIR` itself when it names an existing file, else
   `<NENYA_SECRETS_DIR>/secrets.json`, when `NENYA_SECRETS_DIR` is set;
2. otherwise, in **directory mode**, `<config-root>/secrets.json` — the single
   file the shipped unit wires via `LoadCredential` and the loader searches
   (§6.1 source 5), so the written value is the one actually loaded;
3. otherwise, in **file mode**, `/run/secrets/nenya/secrets.json`.

`--config-dir`/`--config` select the config root that rule 2 uses (the same
flags and environment as the server, §3.3).

The command **fails closed** (exit `1`) rather than write a file the loader
would not read, when:

- a systemd credential source is active (§6.1 sources 1–2) — manage it via
  systemd instead;
- the target is inside a merge directory and another `*.json` sorts after
  `secrets.json`, so the §6.2 last-wins merge would override the written keys;
- a populated `/run/secrets/nenya` (source 4) would shadow a config-root write
  (source 5).

A generated `client_token` is `nk-` followed by 32 random bytes (hex). A
`secret set --provider` write to a document that has no `client_token`
generates one, so the result is always a valid secrets document (§6.2).

### 4.8 `nenya secret get …` — status: stable

The secrets single reader, so consumers resolve the effective secrets through
Nenya instead of reimplementing the §6.1 search order or the §6.2 merge.

| Form                                 | Effect                              |
| ------------------------------------ | ----------------------------------- |
| `nenya secret get --client-token`    | Prints the effective `client_token` |
| `nenya secret get --provider <name>` | Prints `provider_keys[name]`        |

Exactly one selector is required. The command resolves the same sources and
precedence the server uses; `--config-dir`/`--config` select the config root
used for §6.1 source 5 and the `secret set` config-root write target (§4.7) —
both directory-mode only. The selected document must pass
the same validation as the server (in particular `client_token` is required),
so an invalid document fails the read even when the requested provider key is
itself present. It prints only the requested value to stdout, exits `1` when no
source resolves or the provider key is absent, and never logs the value.

### 4.9 `nenya audit-verify [--json] <audit-file>` — status: stable

The redaction-audit chain verifier (NENYA-362). Walks a
`governance.redaction_audit` JSONL file and reports whether its hash
chain is intact.

| Exit | Meaning                                                  |
| ---- | -------------------------------------------------------- |
| `0`  | Chain intact (a torn crash tail is reported, not fatal)  |
| `1`  | Chain broken — the first bad line and reason are printed |
| `2`  | Usage error                                              |

`--json` emits `{"ok":bool,"entries":n,"first_bad":n,"reason":"…","torn_tail":bool,"file_error":bool}`
with the failure fields omitted when zero/empty. Verification detects
edits and injections (`chain_mismatch`), deletions (`seq_gap`), a
replaced genesis anchor (`bad_genesis`), and malformed lines; a
non-newline-terminated tail is a crash remnant (`torn_tail`), never
tampering; an unreadable file is `file_error`.

**Restart semantics (evidence preservation):** the gateway's audit
writer truncates only a torn crash tail. Complete but invalid entries
make the next `Open` REFUSE the file (fatal at boot) instead of
healing over them — the tamper evidence survives for the operator.
Run `audit-verify` before restarting a suspect instance, and archive
(move) the file once investigated to let the gateway start.

---

## 5. On-disk layout and precedence

### 5.1 Directory mode (default)

```
<config-root>/                 (default /etc/nenya/)
├── config.json                # single-file form
└── config.d/                  # multi-file form
    ├── 00-server.json
    ├── 20-agents.json
    └── …
```

**Precedence (`stable`):** `config.json`, when present, is the **base**;
`config.d/*.json` (excluding `secrets.json`) are merged over it in ascending
filename order (later files win). With no `config.d/`, `config.json` alone is
used. A drop-in augments the base — it never discards it.

> This replaces the previous `config.d`/`config.json` XOR, under which a
> non-empty `config.d/` caused `config.json` to be ignored entirely and a
> single drop-in silently discarded the base. The rule is re-stated here as
> part of contract version 1 (spec-first, unreleased).

Merge semantics across `config.d/*.json`:

- Map fields (`agents`, `providers`, `mcp_servers`) merge per key; a present
  key's value is replaced wholesale.
- Struct fields merge field by field, and pointers to structs deep-merge. Every
  other field follows last-wins: a non-zero scalar, a non-empty slice, or a
  non-nil map overrides the base, while fields backed by an explicit `*WasSet`
  marker (for example `server.secure_memory_required`, the governance bools,
  `bouncer.enabled`/`bouncer.fail_open`) treat an explicit `false`/`0` as
  last-file-wins.
- The merge is structural over the whole config type, so newly added fields
  participate automatically.
- `secrets.json` inside `config.d/` is ignored.

### 5.2 File mode

`-config <file>` / `NENYA_CONFIG_FILE` loads exactly one file. `config.d` is not
consulted.

### 5.3 Format

- JSON with `//` and `/* */` comments stripped before decoding.
- Unknown fields are **warned about**, never fatal.
- The authoritative schema is `nenya -print-config-schema` (JSON Schema).

### 5.4 File modes (conventional)

| Path             | Mode   |
| ---------------- | ------ |
| config directory | `0755` |
| config files     | `0644` |
| secrets files    | `0600` |

These are install-time conventions; **the loader does not set or enforce them**.
`nenya config set` (§4.6) preserves the mode of the file it rewrites. The secrets
modes are always security-relevant; a config file mode is security-relevant when
the file carries MCP header values (the only credential surface the config
accepts — see `docs/SECRETS_FORMAT.md`), and it is the responsibility of
the installing tool (and `nenya secret set`, §4.7).

---

## 6. Secrets

### 6.1 Sources (first match wins)

| Priority | Source                                                                                               |
| -------- | ---------------------------------------------------------------------------------------------------- |
| 1        | `$CREDENTIALS_DIRECTORY/secrets` (single file)                                                       |
| 2        | `$CREDENTIALS_DIRECTORY/secrets.d/*.json` (merged by name)                                           |
| 3        | `$NENYA_SECRETS_DIR/*.json` or, when that is unset, `/run/secrets/nenya/*.json` (merged by name)     |
| 4        | `/run/secrets/nenya/*.json` (source 3's default; not searched again when `NENYA_SECRETS_DIR` is set) |
| 5        | `<config-root>/secrets.json` (single file, directory mode only)                                      |

Sources 3 and 4 are the same probe: `NENYA_SECRETS_DIR` replaces the
`/run/secrets/nenya` default rather than adding a second directory.
`NENYA_SECRETS_DIR` may name a single JSON file instead of a directory; a
`config.json` found inside a secrets directory is skipped (it is configuration,
not secrets). Source 5 is
the deployment's conventional secrets file: the shipped systemd unit wires it
via `LoadCredential` (which then wins as source 1), and it is `secret set`'s
default target in directory mode (§4.7). Searching it last makes an interactive
`nenya -config-dir <root>` resolve the same secrets the unit would load, without
changing precedence for sources 1–4.

A missing candidate falls through to the next source. A read error on the
single `$CREDENTIALS_DIRECTORY/secrets` file is also treated as absent; a
stat/read failure on a directory source (including a permission error) is
**fatal**. A stat/read failure on the source-5 single file (other than
not-exist) is likewise **fatal**; a _directory_ at the source-5 path is skipped
as not-a-file (source 5 is a single file). Once a source is selected, a parse or
validation failure is fatal — Nenya does not fall through to the next source.

### 6.2 Shape

```jsonc
{
  "client_token": "nk-…", // required, used for /v1/* bearer auth
  "provider_keys": { "gemini": "AIza…" },
  "api_keys": {/* per-key RBAC, see docs/SECRETS_FORMAT.md */},
}
```

`client_token` is required (`contract_version` 1). At boot, credentials are
additionally strength-checked (fail-closed): the `client_token` and
`api_keys` entry tokens are refused when empty, publicly known placeholders,
unexpanded templates/variables, trivial word+digit values, repeated single
characters, or below 16 characters; provider keys are checked for the
placeholder/template/empty-as-placeholder classes only (an empty provider key
means "no credential for this upstream"); config-file credentials
(`providers.<name>.api_key`, `accounts[].credential`) are checked for the
placeholder/template/empty classes only. See
docs/SECRETS_FORMAT.md "Weak-Credential Refusal". Multiple files merge
per top-level key: `provider_keys` merges per provider, the last non-empty
`client_token` wins, and `api_keys` entries are replaced per key — a later entry
overrides an earlier one only when it is `enabled: true`.

Files in a secrets directory merge in ascending filename order (byte-wise, the
`os.ReadDir` order) and the later file wins for every key it defines. That order
is normative: §4.7's sibling-shadow guard refuses a write whose target a
later-sorting file would override, so consumers reimplementing the merge must
sort the same way.

### 6.3 Not contract

Whether a given deployment stores secrets on disk, via systemd credentials, or
via a container secret mount — only the **source priority order** above is
contract.

---

## 7. Release artifacts

### 7.1 Archives

| Artifact                                      | Platform |
| --------------------------------------------- | -------- |
| `nenya_<version>_linux_{amd64,arm64}.tar.gz`  | Linux    |
| `nenya_<version>_darwin_{amd64,arm64}.tar.gz` | macOS    |

Archive members, as stored in the tarball:

| Member                                        | Present on |
| --------------------------------------------- | ---------- |
| `nenya`                                       | all        |
| `deploy/nenya.service`, `deploy/nenya.socket` | linux      |
| `deploy/nenya.plist`                          | darwin     |
| `examples/example.config.json`                | linux      |

Consumers **MUST** extract the `nenya` member by exact name. Unit files are
present under `deploy/`, but consumers **MUST NOT** depend on parsing them out
of the archive (their location may change); use `nenya service-unit` (§4.5).
The linux archive additionally ships `examples/example.config.json`, which the
`nenya-bin` AUR package installs to `/etc/nenya/config.json.example`; it is a
packaging input, not a consumer surface — interactive consumers use
`nenya example-config` (§4.4).

### 7.2 Integrity

| Artifact                      | Meaning                                       |
| ----------------------------- | --------------------------------------------- |
| `checksums.txt`               | SHA-256 of every release artifact             |
| `checksums.txt.sigstore.json` | cosign `sign-blob` bundle for `checksums.txt` |
| `*.spdx.json`                 | SPDX SBOMs (release + per-container-arch)     |

A consumer that downloads and installs a Nenya binary **MUST**:

1. download `checksums.txt` and its sigstore bundle,
2. verify the bundle against the expected release identity, and
3. verify the archive's SHA-256 against `checksums.txt`
   **before** extracting or installing.

Installing an unverified binary is a contract violation.

The reference `install.sh` always verifies the archive's SHA-256 against
`checksums.txt` and, when `cosign` is available, verifies the bundle against the
release workflow identity before extracting; it warns and continues when cosign
or the bundle is absent. Manager tooling (`nenyactl`) SHOULD require cosign and
fail closed instead.

### 7.3 Packages and images

| Channel       | Identifier                                                                               |
| ------------- | ---------------------------------------------------------------------------------------- |
| Debian/Ubuntu | `nenya_<version>_linux_{amd64,arm64}.deb`                                                |
| Fedora/RHEL   | `nenya_<version>_linux_{amd64,arm64}.rpm`                                                |
| Arch          | `nenya_<version>_linux_{amd64,arm64}.pkg.tar.zst`, AUR `nenya`, `nenya-git`, `nenya-bin` |
| Nix           | `gumieri/nur-packages` → `nenya`                                                         |
| Container     | `ghcr.io/gumieri/nenya:<version>` and `:latest`                                          |

Package install paths (`/usr/bin/nenya`, unit drop-in locations) are documented
by each packaging script and are **not** part of this filesystem contract.

---

## 8. Service units and lifecycle

### 8.1 Unit names

| Init system | Unit                                            |
| ----------- | ----------------------------------------------- |
| systemd     | `nenya.service` (socket unit: `nenya.socket`)   |
| launchd     | file `nenya.plist`, `Label` `com.gumieri.nenya` |

### 8.2 Credential wiring

The shipped systemd unit loads secrets via:

```ini
LoadCredential=secrets:/etc/nenya/secrets.json
```

Consumers using a different config root **MUST** regenerate the unit with
`nenya service-unit --secrets-file …` rather than editing the shipped file
blindly.

### 8.3 Signals

| Signal              | Behavior                                                                                                                                                                                      |
| ------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `SIGHUP`            | Reload config + secrets, re-discover models. On validation failure: log and **keep serving the old config**. If the interceptor chain cannot be rebuilt, the process exits `1` (fail-closed). |
| `SIGTERM`, `SIGINT` | Graceful shutdown: HTTP drain (up to 30s, new requests get `503`), then bounded teardown. Exit `0` on clean drain, `1` on timeout.                                                            |

Drain semantics (NENYA-181, audited against upstream immediate-close
variants): the drain window rejects NEW work promptly (`503` + `Retry-After`
before any routing) while an IN-FLIGHT dispatch keeps its request context
through body-read completion — `http.Server.Shutdown` waits for active
handlers instead of canceling them, so a mid-flight stream runs to its
natural end or until the drain bound expires; a timed-out drain surfaces in
the exit code rather than hanging the process. Nenya deliberately drains
(bounded) instead of closing downstream connections immediately on stop;
this is pinned by `TestDrain_InFlightStreamSurvives`.

Reload MUST be the supported way to apply config changes; consumers SHOULD NOT
restart for config edits.

---

## 9. HTTP surface for consumers

Default listen address `127.0.0.1:8080` (override via `server.listen_addr`,
`PORT`, or `HOST`+`PORT`).

### 9.1 Unauthenticated

| Path           | Purpose                                                                    |
| -------------- | -------------------------------------------------------------------------- |
| `GET /healthz` | Health probe. **Consumers MUST poll `/healthz`** (not `/health`), no auth. |

### 9.2 Authenticated

`GET /statsz` (operator view, not contract shape) and `GET /metrics`
(Prometheus exposition) require authentication — any role; `read-only`
suffices. Since contract version 2 (NENYA-131) these endpoints are no longer
unauthenticated. Operators MAY restore the legacy unauthenticated behavior
with `server.telemetry_unauthenticated: true` — intended only for
loopback-only listeners; in that mode `/statsz` omits per-key usage
(`key_usage` becomes `{"providers": {...}, "keys_redacted": true}` instead of
`{"keys": {...}, "providers": {...}}`) and auth metrics drop API key names
from their `key_name` labels.

All `/v1/*` and `/proxy/*` routes require
`Authorization: Bearer <client_token|api_key_token>`. API keys additionally
enforce RBAC (roles, agent scoping, endpoint allowlists). See `README.md` and
`docs/SECRETS_FORMAT.md`.

Primary consumer endpoint: `GET /v1/models` (model catalog) and
`POST /v1/chat/completions` (SSE).

`GET /debug/pprof/*` requires bearer auth and is disabled unless
`debug.pprof_enabled` is set.

---

## 10. Change process

1. Any change to §3–§9 is reviewed against this document.
2. Additive changes leave `contract_version` unchanged and are noted in
   `CHANGELOG.md`.
3. Breaking changes bump `contract_version` in the same release.
4. Deprecations are announced for at least one minor release before removal.
5. Consumers that discover an unsupported `contract_version` MUST fail with a
   message naming the installed and supported versions.

## 10a. Go package surface: `config/` (stable)

Root package `config` is a declared **public API surface** for Go consumers
(nenyactl and future tooling import it as `github.com/nenya/config` to
read, validate, and construct Nenya configuration programmatically — the
same facts §5/§6 expose on disk, at the type level).

Guarantees:

1. **JSON shape stability.** The `json` tags of exported fields on the
   types below are contract: renaming or removing a tag is a breaking
   change (contract version bump); adding a field with an `omitempty` tag
   is additive.
2. **Type preservation.** Exported fields keep their Go types; type changes
   are breaking.
3. **Constructor/validation API.** The exported loading and validation
   entry points keep their names and roles: the `*Provider`/
   `*GovernanceConfig`/`*NetworkConfig` resolver methods named below are
   pinned by the `config/config_surface_test.go` guard; `Load*`/`Validate*`
   helpers and `PtrTo` are guaranteed by name.
4. **Defaults drift guard.** Default constants move only with a CHANGELOG
   note; the resolver methods always return a valid value for zero-value
   configs.
5. **Declared opt-outs.** An exported field tagged `json:"-"` is
   internal-grade runtime state (e.g. resolved targets) — exempt from the
   JSON guarantee by declaration.
6. **Everything else in the package is `internal`-grade**: unexported
   fields, helper structs, and non-listed types may change without notice.

Contract types (non-exhaustive enumeration of the guaranteed roots):
`Config` (+ every section type it references: `ServerConfig`,
`GovernanceConfig`, `ContextConfig`, `BouncerConfig`, `TracingConfig`,
`TokenCalibrationConfig`, `NetworkConfig`, `AgentConfig`, `ProviderConfig`,
`Provider`, `LocalEngineConfig`, `DiscoveryConfig`, …), `SecretsConfig`,
`ApiKey`, `SecretsConfig.ProviderKeys`.

Enforcement: `config/config_surface_test.go` carries
`TestConfigPublicSurfaceJSONTags` (every exported field of the contract
roots must carry a non-empty `json` tag) and
`TestConfigPublicSurfaceMethods` (the guaranteed resolver methods exist
with expected names) so the surface cannot erode silently.

---

## Appendix A — JSON shapes

Field names below are normative once the command is `stable`. Machine-readable
JSON Schemas live in [`docs/contract/`](docs/contract/) (`version.schema.json`,
`paths.schema.json`, `describe.schema.json`) with example fixtures under
`docs/contract/examples/`. The `cmd/nenya` conformance tests
(`contract_schema_test.go`) validate both the fixtures and the live
`version --json` output against these schemas, so a schema cannot drift from the
command it documents.

### A.1 `nenya version --json`

```json
{
  "version": "0.15.0",
  "commit": "a80e0cf8ce05176fc1159d03d0fc5685c934ebaa",
  "build_time": "2026-09-26T03:08:44Z",
  "contract_version": 1
}
```

### A.2 `nenya paths --json`

```json
{
  "mode": "directory",
  "config_dir": "/etc/nenya",
  "config_file": "/etc/nenya/config.json",
  "config_d": "/etc/nenya/config.d",
  "secrets_dir": "/run/secrets/nenya",
  "secrets_file": "/etc/nenya/secrets.json",
  "socket_path": null,
  "platform": "linux"
}
```

`mode` is `"file"` or `"directory"`. Paths are absolute. `socket_path` is
`null` unless a Unix-domain socket is configured — the shipped socket unit uses
TCP (`ListenStream=8080`), in which case the process consumes `LISTEN_FDS`
rather than a path.

### A.3 `nenya describe --json`

```json
{
  "contract_version": 1,
  "version": { "version": "…", "commit": "…", "build_time": "…" },
  "paths": {/* same as A.2 */},
  "secrets": {
    "active_source": "/run/secrets/nenya",
    "searched": [
      "<CREDENTIALS_DIRECTORY>/secrets",
      "<CREDENTIALS_DIRECTORY>/secrets.d",
      "<NENYA_SECRETS_DIR or /run/secrets/nenya>",
      "<config-root>/secrets.json"
    ]
  },
  "config": {/* effective merged config, per -print-config-schema */},
  "providers": {
    "configured": ["gemini", "deepseek"],
    "catalog": [/* {provider, model, context_window, max_output} */]
  },
  "diagnostics": [
    {
      "level": "warn",
      "code": "unknown_field",
      "message": "…",
      "source": "config.d/20-agents.json"
    }
  ]
}
```

The `searched` list names the candidate sources considered, in §6.1 priority
order (it is the search order, not a log of which were probed);
`CREDENTIALS_DIRECTORY` is
platform-provided. `config` is the effective configuration after merge and
defaults, and is the authoritative answer to "what is in effect". Its shape is
defined by the schema from `nenya -print-config-schema`; only
`contract_version`, `paths`, `secrets`, and `diagnostics` are individually
guaranteed here. Credential-bearing values are redacted: `providers.<name>.api_key`,
`providers.<name>.accounts[].credential`, the userinfo of `network.proxy_url`
and `providers.<name>.proxy_url`, and every `mcp_servers.<name>.headers.<name>`
value are reported as `"[REDACTED]"` (field and header names remain visible),
so the document is safe to share (NENYA-183).

---

## Appendix B — status matrix

| Surface                                                                   | Status                           |
| ------------------------------------------------------------------------- | -------------------------------- |
| `-config`, `-config-dir`, `-verbose`, `-validate`, `-print-config-schema` | stable                           |
| Environment variables (§3.3)                                              | stable                           |
| Directory/file mode precedence (§5.1)                                     | stable (base + drop-in layering) |
| Secrets source order (§6.1)                                               | stable                           |
| Release archive members (§7.1)                                            | stable                           |
| Checksums + cosign bundle (§7.2)                                          | stable                           |
| Signals + reload semantics (§8.3)                                         | stable                           |
| `/healthz`, auth rules (§9)                                               | stable                           |
| `version --json` / `--version` (§4.1)                                     | stable                           |
| `paths --json` (§4.2)                                                     | stable                           |
| `describe --json` (§4.3)                                                  | stable                           |
| `example-config` (§4.4)                                                   | stable                           |
| `service-unit` (§4.5)                                                     | stable                           |
| `config set` (§4.6)                                                       | stable                           |
| `secret set` (§4.7)                                                       | stable                           |
| `secret get` (§4.8)                                                       | stable                           |
| `--contract-version` (§2)                                                 | **target**                       |
