# Local BYOA Agent Bridge (`controlhub-agent-bridge`)

ControlHub supports a **Bring Your Own Agent (BYOA)** copilot workflow without hosting multi-tenant LLMs or storing user AI credentials on the central backend. Developers run `controlhub-agent-bridge` locally on loopback; the ControlHub Console connects directly from the browser over HTTP JSON + Fetch SSE (`controlhub.agent-bridge/v1`), and the bridge manages local stdio agent runtimes (`codex app-server --stdio`, `pi --mode rpc`, or any ACP v1 agent) with optional governed `controlhub-mcp` access.

The central `cmd/server` stays untouched: no server-side LLM hosting, no database migrations, and no OpenAPI contract changes.

## Architecture and zero-trust invariants

```text
ControlHub Console (browser)
  │  HTTP JSON + Fetch SSE (Authorization: Bearer <ephemeral-token>)
  │  Strict Host/Origin/CORS + Chromium Private Network Access (PNA)
  ▼
controlhub-agent-bridge (127.0.0.1:4318 loopback only)
  ├─ CodexAppServerAdapter ──stdio NDJSON──▶ codex app-server --stdio (sandbox=read-only)
  │                                            └─ env-only CONTROLHUB_BRIDGE_* ──▶ controlhub-mcp
  ├─ PiRPCAdapter          ──stdio JSONL───▶ pi --mode rpc --no-session [--no-builtin-tools]
  └─ ACPAdapter            ──stdio NDJSON──▶ ACP v1 agent (opencode acp / gemini --acp / claude-code-acp)
                                               └─ session/new mcpServers[] ──▶ controlhub-mcp
```

Every security boundary fails closed:

1. **Loopback-only listener**: `--listen` refuses any non-loopback address (`0.0.0.0`, `[::]`, or external IPs/hostnames) both before bind and post-bind against the OS-assigned socket address. Only `127.0.0.1`, `::1`, and `localhost` are permitted.
2. **DNS-rebinding, Origin, CORS, and PNA defense**:
   - Every HTTP request must carry a loopback `Host` header (`127.0.0.1[:port]`, `[::1][:port]`, `localhost[:port]`). Bracketed non-IPv6 hosts (such as `[localhost]:4318`) are rejected.
   - `--allow-origin` requires exact `scheme://host[:port]` entries with ASCII hostnames or canonical IPv4/IPv6 literals and rejects wildcards (`*`) and Punycode (`xn--`) origins fail-closed. Default allowlist: `http://localhost:3000,http://localhost:3100`.
   - All pairing and authenticated routes reject requests whose `Origin` is missing, duplicated (multiple `Origin` headers), or outside `--allow-origin` (`403`). `GET /v1/health` allows missing `Origin` for local CLI probes while still rejecting untrusted or duplicate `Origin` values.
   - Preflight `OPTIONS` requests enforce allowlisted `Origin`, allowed `Access-Control-Request-Method` (`GET`, `POST`, `DELETE`), and allowed `Access-Control-Request-Headers` (`Authorization`, `Content-Type`), echoing `Access-Control-Allow-Private-Network: true` when requested.
   - JSON `POST` routes enforce `Content-Type: application/json`, bounded body sizes (`4 KiB` on `/v1/pair` and `/cancel`, `64 KiB` on session/turn/approval routes via `http.MaxBytesReader`), and strict unknown-field rejection (`DisallowUnknownFields`).
3. **One-time pairing and ephemeral or optional persistent origin-bound session tokens**:
   - On startup, the bridge generates a random 128-bit pairing code (`CHB-...`) — or, when `--bootstrap-pairing-code-file <path>` points to an existing file, reads the one-time code (>= 16 chars) and immediately unlinks the file on disk — prints it once to `stderr`, validates it in constant time (`POST /v1/pair`), and consumes it immediately on success.
   - Pairing codes expire after `--pairing-ttl` (default `10m`). Ten failed attempts permanently lock pairing fail-closed (`429 rate_limited`).
   - By default (`--persistent-pairing=false`), successful pairing mints a random 256-bit memory-only bearer token with active absolute (8h) and idle (2h) timers. When `--persistent-pairing` is explicitly enabled, the bridge persists only the token's SHA-256 hash, exact paired `Origin`, and timestamps to `<state-dir>/paired-tokens.json` (`0700` dir / `0600` atomic write, 30-day sliding idle TTL) so previously paired browsers reconnect automatically across restarts while rejecting tokens presented from any other `Origin`. Explicit revocation via `DELETE /v1/auth/session` invalidates the token in memory and removes it from disk, immediately canceling in-flight startups, closing active sessions, and terminating open SSE streams.
   - Authenticated `POST /v1/rescan` re-probes local `codex`, `pi`, and `acp` runtimes as well as `controlhub-mcp` executable availability, returning refreshed `BridgeCapabilities` (including probed `cliVersion`, `mcpConfigured`, `mcpBinaryAvailable`, `mcpToolCount`, and per-adapter feature flags).
4. **Authorized workspace allowlist**:
   - Pass `--workspace <dir>` (repeatable) to authorize specific local directories. At startup, the bridge resolves paths (`filepath.Abs` + `filepath.EvalSymlinks`), deduplicates them, assigns opaque IDs (`ws-1`, ...), and exposes only `{ id, label }` (directory basename) to the browser. The browser never submits raw filesystem paths.
   - If no `--workspace` is chosen, each session runs inside a clean, empty ephemeral temp directory (`os.MkdirTemp("", "controlhub-agent-ws-*")`) that is removed (`os.RemoveAll`) when the session closes.
5. **Secret isolation (`CONTROLHUB_PERSONAL_TOKEN`), `--mcp-env-file`, and least-privilege MCP enforcement**:
   - `CONTROLHUB_MCP_URL`, `CONTROLHUB_PERSONAL_TOKEN` (must carry `chmp_` prefix), and `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK` are loaded at startup from process environment variables with fallback to the optional local MCP env file (`--mcp-env-file <path>`, defaulting to `<state-dir>/mcp.env` when `--persistent-pairing` is enabled). Process environment variables always take precedence over `mcp.env` at startup. `CONTROLHUB_MCP_URL` requires `https://`; numeric loopback `http://127.0.0.1` / `http://[::1]` is permitted only when `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1` (or `allowInsecureLoopback: true`) is explicitly set (matching `controlhub-mcp`).
   - **Credential storage boundaries & permissions**: Unlike `<state-dir>/paired-tokens.json` (which stores only SHA-256 hashes of browser bearer tokens), `mcp.env` stores the plaintext `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` needed to authenticate local `controlhub-mcp` child processes. Startup loading enforces that `mcp.env` (when present) is a regular file and, on Unix, rejects any group/other permission bits (`0600` owner-only required). Authenticated `POST /v1/mcp/configure` validates the inputs, writes `mcp.env` atomically with `0600` permissions (when a path is configured), and hot-reloads live MCP config for subsequent sessions without restarting the bridge. Authenticated `DELETE /v1/mcp/configure` clears in-memory MCP config immediately and deletes `mcp.env` from disk; already-running child sessions retain their launch-time configuration until closed.
   - Each BYOA action binds `--allowed-tools=<csv>` on the spawned `controlhub-mcp` process (or leaves it unset for `console_assistant`) so the MCP server registers only the scoped tool subset for that action (failing closed on unknown tool names):
     - `query_assist`: `list_targets,describe_table,explain_query,get_pg_lock_evidence` (no `run_readonly_query`, no `save_investigation_draft`)
     - `investigation_draft`: inventory, topology, explain, lock-evidence, `get_db_workload_attribution`, investigation reads, and `save_investigation_draft` (no `run_readonly_query`)
     - `topology_qa`: strictly read-only inventory, topology, and investigation reads (no `run_readonly_query`, no `save_investigation_draft`)
     - `incident_triage`: read-only SRE operations (including `get_incident_forensics` and `get_db_workload_attribution`), blast-radius, dry-run runbooks, SLOs, investigations, and private `save_postmortem_draft`
     - `console_assistant` (paired with `page_assistant` context): leaves `--allowed-tools` unset so `controlhub-mcp` exposes all 40 governed read-only and draft tools (including `get_incident_forensics`, `get_db_workload_attribution`, `get_db_health_profile`, and `get_table_lifecycle_timeline`, strictly bounded server-side by the operator's personal token scopes, with zero direct database write or approval execution tools; slow-query evidence comes from supplied page context when no dedicated slow-query digest MCP tool exists)
   - **Allowlisted child subprocess environment**: Agent subprocesses NEVER inherit the bridge's arbitrary host environment. `buildChildEnv` filters the parent environment through a strict allowlist (core OS/locale/path/home/temp/XDG/proxy/TLS-CA/Windows runtime variables plus explicit BYOA model-provider keys/prefixes such as `OPENAI_*`, `CODEX_*`, `ANTHROPIC_*`, `CLAUDE_*`, `GEMINI_*`, `GOOGLE_API_KEY`, `OPENCODE_*`, `OPENROUTER_*`, `AZURE_OPENAI_*`, `DEEPSEEK_*`, `GROQ_*`, `MISTRAL_*`, `XAI_*`, `OLLAMA_*`, `TOGETHER_*`, `FIREWORKS_*`), explicitly excluding backend/host secrets such as `DATABASE_*`, `DB_*`, `PG*`, `MYSQL_*`, `REDIS_*`, `MONGO*`, `CLICKHOUSE_*`, `CONTROLHUB_*`, `CREDENTIAL_*`, `JWT_*`, `SESSION_*`, `AWS_*`, `SSH_*`, and `GH_*`/`GITHUB_*`.
   - For Codex, the bridge disables Codex command hooks (`-c features.hooks=false`), clears legacy notification commands (`-c notify=[]`), generates a fresh 12-byte random per-session MCP server key (`controlhub_bridge_<rand>`) and unguessable per-session env var names (`CONTROLHUB_BRIDGE_TOKEN_<rand>`, `CONTROLHUB_BRIDGE_SECRET_URL_<rand>`) passed via `--token-env`/`--url-env` so saved `[mcp_servers.controlhub]` tables in `~/.codex/config.toml` or `.codex/config.toml` can never merge or hijack credentials. When MCP is configured, the bridge passes `-c shell_environment_policy.ignore_default_excludes=false` so Codex's default `*KEY*`/`*SECRET*`/`*TOKEN*` excludes drop both per-session env vars from shell commands, and passes `-c mcp_servers.controlhub_bridge_<rand>.required=true`. ONLY the per-session random env vars (never `CONTROLHUB_PERSONAL_TOKEN` or `CONTROLHUB_MCP_URL`) are injected into Codex's `cmd.Env`, and no secret value ever appears on `argv` or disk.
   - For Pi Coding Agent with MCP configured, the bridge creates an ephemeral `0700` `--agent-dir` containing a `0600` `mcp.json` that references the randomized per-session server name and `${ENV}` placeholders (never writing raw tokens or URLs into `mcp.json`), stages a sanitized `0600` `settings.json` (stripping `packages`, `extensions`, `skills`, `prompts`, and `themes` while preserving provider/model/thinking/auth defaults so Pi never runs `npm install` or `git clone` into the temp dir), copies `models.json` and `keybindings.json` as private `0600` session files (protecting legacy Pi profiles from in-place startup migrations), symlinks `auth.json` to preserve OAuth refreshes (falling back to a private `0600` regular copy if symlink creation fails), and deletes the temporary directory on session close.
   - For ACP v1, the bridge never injects `CONTROLHUB_MCP_*` or `CONTROLHUB_PERSONAL_TOKEN` into the ACP process environment and passes them strictly scoped inside `session/new.mcpServers[0].env` alongside `--allowed-tools=...` in `session/new.mcpServers[0].args` over the private stdin pipe.
   - Bridge-generated opaque `turnId` (`turn_...`) and `optionId` (`opt-1`, ...) identifiers isolate runtime-supplied IDs from HTTP/SSE. Streaming redaction (`strings.NewReplacer` + `(maxSecretLen - 1)` holdback window) scrubs both `CONTROLHUB_PERSONAL_TOKEN` and `CONTROLHUB_MCP_URL` across SSE events, HTTP errors, and stderr — including when split across consecutive `message.delta` / `reasoning.delta` frames. Raw child `stderr` never reaches browser-facing HTTP or SSE responses.
6. **Read-only sandbox, explicit approval, and process cleanup**:
   - Codex threads start with `sandbox: "read-only"`, `approvalPolicy: "on-request"`, `approvalsReviewer: "user"`, and `ephemeral: true` by default (callers may pass `"ephemeral": false` on `POST /v1/sessions` to retain a session in the local Codex sidebar, plus optional validated `model` and `effort` in `low|medium|high|xhigh`), and the bridge verifies the effective `thread/start` policy and canonical workspace `cwd` before admitting the session. Command and file-change approvals validate `threadId`/`turnId`, auto-decline non-command or network-escalation variants (`kind != "command"` or `networkApprovalContext != null`), decline legacy v1 approvals (`execCommandApproval` / `applyPatchApproval`), auto-deny sandbox escalation requests (`item/permissions/requestApproval` → `{"permissions":{}}`), and fail closed (`decline` / `cancel`) on timeout, cancel, or close.
   - Pi Coding Agent sessions run `pi --mode rpc --no-session` (adding `--no-extensions`, `--extension builtin:mcp` when `--agent-dir` is active, `--no-skills`, `--no-prompt-templates`, and `--no-themes` in ephemeral `--agent-dir` or workspace sessions, plus `--no-builtin-tools` when no explicit `--workspace` is selected and optional validated `--model` and `--thinking`) over strict LF-delimited JSONL framing, automatically canceling any interactive `extension_ui_request` dialogs fail-closed so the subprocess never blocks waiting for terminal input.
   - Because external ACP CLI binaries enforce their own sandboxing rather than bridge-enforced OS read-only isolation, ACP sessions require explicit opt-in via `--acp-allow-unsandboxed` alongside `--acp-cmd`. ACP v1 sessions advertise `clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false }`, enforce `"jsonrpc": "2.0"` framing, validate `sessionId` and offered permission options before publishing, default `approve` to `allow_once` and `decline` to `reject_once` (never silently escalating to `*_always`), and fail closed (`{ outcome: { outcome: "cancelled" } }`) on timeout, cancel, or close.
   - **Cross-OS process cleanup**: On Unix (`//go:build unix`), each agent subprocess runs in its own process group (`Setpgid: true`); teardown sends `SIGTERM` to `-pid`, waits up to the grace window (`2s`) on `cmd.Wait()`, and escalates to `SIGKILL` on `-pid`. On Windows (`//go:build windows`), each child process is assigned to a Win32 Job Object (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`) and terminated via `TerminateJobObject` before `cmd.Wait()`. On other platforms, teardown calls `Process.Kill()` + `cmd.Wait()`.
7. **Human-in-the-loop action boundaries and SSE reliability**:
   - `query_assist`: drafts and diagnoses read-only SQL for explicit **"Insert into worksheet"** review — never automatically executes SQL.
   - `investigation_draft`: correlates telemetry and local code while respecting `executionRedacted` privacy boundaries and `investigations:draft` token scopes.
   - `topology_qa`: reasons over canonical numeric resource IDs and topology edges (`subject.displayName` is rejected).
   - Each authenticated session allows up to 4 concurrent agent sessions (`429 session_limit_reached`), one active turn per session (`409 turn_in_progress`), bounded 512-event / 2 MiB SSE ring buffers with `afterSeq` replay (`410 replay_gap` when evicted, `400 bad_request` when malformed/future), and up to 4 concurrent SSE subscribers per session (`429 rate_limited`). Unexpected subprocess termination emits `turn.failed` (`code: "process_exited"`), cleans up the workspace, releases the session slot, and emits `session.closed`.

## Quickstart

Install the bridge and (optionally) the personal MCP binary from the backend repository using the Go version in `go.mod`:

```bash
go install ./cmd/controlhub-agent-bridge
go install ./cmd/controlhub-mcp
```

Issue a least-privilege personal token (`chmp_...`) as described in [personal ControlHub access over MCP](personal-query-mcp.md), then export `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` via your local secret manager or launcher. Both MCP variables are optional — omitting them disables only the **bridge-managed** ControlHub MCP server (`mcpConfigured: false`), leaving workspace + context-pack assistance active (local Codex or ACP runtimes may still load MCP servers configured in the developer's own local agent config).

### Option A: Codex (`codex app-server --stdio`)

```bash
CONTROLHUB_MCP_URL="https://controlhub.internal" \
CONTROLHUB_PERSONAL_TOKEN="<your-chmp-token>" \
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --workspace "/path/to/your-service-repo"
```

By default `--codex-bin` looks up `codex` on `PATH`. Pass `--codex-bin /abs/path/to/codex` if installed outside `PATH`.

### Option B: Pi Coding Agent (`pi --mode rpc`)

```bash
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --workspace "/path/to/your-service-repo"
```

By default `--pi-bin` looks up `pi` on `PATH`. Pass `--pi-bin /abs/path/to/pi` if installed outside `PATH`. Sessions without an explicit `--workspace` run in a clean ephemeral directory with `--no-builtin-tools`.

### Option C: ACP v1 agent (`opencode`, `gemini`, `claude-code-acp`)

Pass `--acp-cmd`, repeatable `--acp-arg` flags (executed directly without a shell), and `--acp-allow-unsandboxed` to explicitly opt in (because external ACP binaries enforce their own sandboxing rather than bridge-enforced OS read-only isolation):

```bash
# OpenCode ACP
CONTROLHUB_MCP_URL="https://controlhub.internal" \
CONTROLHUB_PERSONAL_TOKEN="<your-chmp-token>" \
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --workspace "/path/to/your-service-repo" \
  --acp-cmd opencode \
  --acp-arg acp \
  --acp-allow-unsandboxed

# Gemini CLI ACP
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --acp-cmd gemini \
  --acp-arg --acp \
  --acp-allow-unsandboxed

# Claude Code ACP adapter
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --acp-cmd claude-code-acp \
  --acp-allow-unsandboxed
```

Copy the one-time `CHB-...` pairing code printed on `stderr` into the ControlHub Console BYOA Copilot drawer to pair.

### CLI flags reference

| Flag | Default | Description |
|------|---------|-------------|
| `--listen` | `127.0.0.1:4318` | Loopback bind address (`127.0.0.1`, `::1`, or `localhost` only) |
| `--allow-origin` | `http://localhost:3000,http://localhost:3100` | Allowlisted browser Console origins (repeatable or comma-separated; ASCII hostnames or IP literals only; wildcards and `xn--` Punycode forbidden) |
| `--workspace` | *(none)* | Authorized local repository directory (repeatable) |
| `--mcp-bin` | *(auto-discover `controlhub-mcp`)* | Explicit path to `controlhub-mcp` binary |
| `--mcp-env-file` | *(`<state-dir>/mcp.env` when `--persistent-pairing` is set)* | Optional owner-only (`0600`) regular env file storing plaintext `CONTROLHUB_MCP_URL`, `CONTROLHUB_PERSONAL_TOKEN`, and `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK`; process env overrides it at startup, and `POST`/`DELETE /v1/mcp/configure` persist or delete it |
| `--codex-bin` | `codex` | Binary name or path for Codex CLI |
| `--pi-bin` | `pi` | Binary name or path for Pi Coding Agent CLI |
| `--acp-cmd` | *(disabled)* | Optional ACP v1 agent executable |
| `--acp-arg` | *(none)* | Argument forwarded to `--acp-cmd` (repeatable) |
| `--acp-allow-unsandboxed` | `false` | Required explicit opt-in before `--acp-cmd` reports available (external ACP CLI manages its own sandbox) |
| `--pairing-ttl` | `10m` | One-time pairing code expiration window |
| `--bootstrap-pairing-code-file` | *(none)* | Optional file containing a one-time pairing code (>= 16 chars); read and immediately deleted on startup |
| `--persistent-pairing` | `false` | Persist origin-bound SHA-256 paired token hashes in `<state-dir>/paired-tokens.json` (`0600`, 30-day idle TTL) and default `mcp.env` to `<state-dir>/mcp.env` |
| `--state-dir` | `~/.config/controlhub-agent-bridge` | State directory for persistent pairing token hashes (`paired-tokens.json`) and default MCP env file (`mcp.env`) when `--persistent-pairing` is enabled |
| `--tls-cert` | *(none)* | Optional TLS certificate PEM path for HTTPS loopback |
| `--tls-key` | *(none)* | Optional TLS private key PEM path for HTTPS loopback |

## Browser Local Network Access (LNA) and mixed-content compatibility matrix

When the ControlHub Console runs on `http://localhost:3000`, browsers can connect to `http://127.0.0.1:4318`. When the Console is served from a remote `https://` origin, modern browsers gate loopback access behind **Local Network Access (LNA)** user-permission prompts and/or mixed-content rules.

> **Important**: Responding with `Access-Control-Allow-Private-Network: true` (legacy Chromium PNA preflight header) is still emitted by the bridge for backward compatibility, **but PNA headers alone do not bypass browser Local Network Access user-permission prompts**. Users must explicitly grant the browser's loopback/local-network permission prompt for the Console origin when prompted.

| Browser | Console on `http://localhost` → `http://127.0.0.1` | Console on `https://` → `http://127.0.0.1` | Console on `https://` → `https://127.0.0.1` (`--tls-cert`/`--tls-key`) |
|---------|----------------------------------------------------|--------------------------------------------|-----------------------------------------------------------------------|
| **Chrome / Chromium (142+, 145+ split loopback)** | Supported | Supported after user approves the **Local Network Access (LNA)** prompt (Chrome 142 introduced LNA permission gating; Chrome 145 split loopback access into its own loopback-network permission prompt; PNA headers alone do not bypass the prompt) | Supported after user approves LNA prompt (with locally trusted cert) |
| **Microsoft Edge (143+)** | Supported | Supported after user approves the **Edge 143+ Local Network Access (LNA)** permission prompt (PNA headers alone do not bypass the prompt) | Supported after user approves LNA prompt (with locally trusted cert) |
| **Firefox (153+)** | Supported | Supported; Firefox treats `127.0.0.1` / `localhost` as potentially trustworthy, and **Firefox 153+** gates remote-to-local requests behind local network permissions that the user must approve | Supported after user approves local network permission (with locally trusted cert) |
| **Safari / WebKit** | Supported | **Blocked** (Safari treats `https://` → `http://127.0.0.1` as mixed content regardless of PNA headers) | Supported (enable `--tls-cert` + `--tls-key` with a locally trusted cert such as `mkcert`) |

To run the bridge over HTTPS for Safari against an `https://` Console origin, install `mkcert`'s local CA into the system trust store once (`mkcert -install`) so Safari trusts the generated loopback certificate:

```bash
mkcert -install
mkcert 127.0.0.1 localhost ::1
controlhub-agent-bridge \
  --allow-origin "https://controlhub.internal" \
  --tls-cert ./127.0.0.1+2.pem \
  --tls-key ./127.0.0.1+2-key.pem
```

## Verification and protocol tests

Hermetic unit, security, fake-stdio subprocess, process-group cleanup, and HTTP+SSE end-to-end tests require no external agent binaries:

```bash
go test -race -count=1 ./internal/agentbridge ./cmd/controlhub-agent-bridge
```

When `codex` and/or `opencode` are installed locally, you can also run the opt-in live handshake smoke tests (verifies real `initialize` + `thread/start` / `session/new` + clean process shutdown without issuing any LLM turn):

```bash
CONTROLHUB_BRIDGE_LIVE_SMOKE=1 go test -race -count=1 -v -run '^TestLive' ./internal/agentbridge
```
