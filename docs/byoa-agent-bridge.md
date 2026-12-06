# Local BYOA Agent Bridge (`controlhub-agent-bridge`)

ControlHub supports a **Bring Your Own Agent (BYOA)** copilot workflow without hosting multi-tenant LLMs or storing user AI credentials on the central backend. Developers run `controlhub-agent-bridge` locally on loopback; the ControlHub Console connects directly from the browser over HTTP JSON + Fetch SSE (`controlhub.agent-bridge/v1`), and the bridge manages local stdio agent runtimes (`codex app-server --stdio` or any ACP v1 agent) with optional governed `controlhub-mcp` access.

The central `cmd/server` stays untouched: no server-side LLM hosting, no database migrations, and no OpenAPI contract changes.

## Architecture and zero-trust invariants

```text
ControlHub Console (browser)
  │  HTTP JSON + Fetch SSE (Authorization: Bearer <ephemeral-token>)
  │  Strict Host/Origin/CORS + Chromium Private Network Access (PNA)
  ▼
controlhub-agent-bridge (127.0.0.1:4318 loopback only)
  ├─ CodexAppServerAdapter ──stdio NDJSON──▶ codex app-server --stdio (sandbox=read-only)
  │                                            └─ env-only CONTROLHUB_MCP_* ──▶ controlhub-mcp
  └─ ACPAdapter            ──stdio NDJSON──▶ ACP v1 agent (opencode acp / gemini --acp / claude-code-acp)
                                               └─ session/new mcpServers[] ──▶ controlhub-mcp
```

Every security boundary fails closed:

1. **Loopback-only listener**: `--listen` refuses any non-loopback address (`0.0.0.0`, `[::]`, or external IPs/hostnames) both before bind and post-bind against the OS-assigned socket address. Only `127.0.0.1`, `::1`, and `localhost` are permitted.
2. **DNS-rebinding, Origin, CORS, and PNA defense**:
   - Every HTTP request must carry a loopback `Host` header (`127.0.0.1[:port]`, `[::1][:port]`, `localhost[:port]`). Bracketed non-IPv6 hosts (such as `[localhost]:4318`) are rejected.
   - `--allow-origin` requires exact `scheme://host[:port]` entries with ASCII hostnames or canonical IPv4/IPv6 literals and rejects wildcards (`*`) as well as internationalized/Punycode (`xn--`) origins fail-closed. Default allowlist: `http://localhost:3000,http://localhost:3100`.
   - All pairing and authenticated routes reject requests whose `Origin` is missing, duplicated (multiple `Origin` headers), or outside `--allow-origin` (`403`). `GET /v1/health` allows missing `Origin` for local CLI probes while still rejecting untrusted or duplicate `Origin` values.
   - Preflight `OPTIONS` requests enforce allowlisted `Origin`, allowed `Access-Control-Request-Method` (`GET`, `POST`, `DELETE`), and allowed `Access-Control-Request-Headers` (`Authorization`, `Content-Type`), echoing `Access-Control-Allow-Private-Network: true` when requested.
   - JSON `POST` routes enforce `Content-Type: application/json`, bounded body sizes, a 10-second body read deadline, unknown-field rejection, and exact/case-folded duplicate key rejection.
3. **One-time pairing and memory-only session token**:
   - On startup, the bridge generates a random 128-bit pairing code (`CHB-...`), prints it once to `stderr`, validates it in constant time (`POST /v1/pair`), and consumes it immediately on success.
   - Pairing codes expire after `--pairing-ttl` (default `10m`). Ten failed attempts permanently lock pairing fail-closed (`429 rate_limited`).
   - Successful pairing mints a random 256-bit in-memory bearer token with active absolute (8h) and idle (2h) timers and explicit revocation via `DELETE /v1/auth/session`. Auth expiry or explicit revocation immediately cancels in-flight startups, closes active sessions, and terminates open SSE streams; during graceful bridge shutdown, the bridge immediately rejects new pairing/auth/session requests, closes active sessions (publishing `session.closed`), and allows active SSE streams to drain before closing auth contexts. The browser keeps this token strictly in memory, never in `localStorage` or `sessionStorage`.
4. **Authorized workspace allowlist and pre-launch path checks**:
   - Pass `--workspace <dir>` (repeatable) to authorize specific local directories. The bridge resolves symlinks (`filepath.EvalSymlinks`), assigns opaque IDs (`ws-1`, ...), exposes only `{ id, label }` (directory basename) to the browser, and re-verifies `EvalSymlinks` and `os.Lstat` against the canonical startup directory at session creation and right before subprocess `exec`. The browser never submits raw filesystem paths. Note that workspace canonical-directory checks and `controlhub-mcp` SHA-256 checks are best-effort pre-launch path checks: they catch misconfiguration, symlink escapes, and offline binary drift, but cannot eliminate OS-level same-user filesystem TOCTOU swaps between validation and subprocess `exec` (or ACP runtime startup of `controlhub-mcp`).
   - If no `--workspace` is chosen, each session runs inside a clean, empty ephemeral temp directory (`0500` read-only on Unix; best-effort on Windows where directory `Chmod` does not enforce POSIX `0500` write denial) created directly through the bridge-owned private `0700` pool's pinned `*os.Root` (`poolRoot.Mkdir`/`Open`/`OpenRoot` without reopening the pool by pathname), with its directory FD and workspace `*os.Root` pinned immediately before any child process starts. Session cleanup runs strictly after the child process is killed and reaped: it operates iteratively within the pinned `0700` `os.Root` (zero path-based `os.Chmod`, unlimited recursion depth), skips `Lstat`-detected symlinks (unlinking only the symlink itself), restores `0700` on verified directories on Unix via opened-FD `fchmod` (falling back to confined `Root.Chmod` after `Lstat` for unreadable `0000`/`0100` directories) while skipping chmod on non-directories on Unix, and removes all contents bottom-up inside the pinned `os.Root`. On Windows, directories require no chmod for listing or removal, and every file, symlink/reparse point, and directory (including empty workspace and pool directory removal) is unlinked strictly via directory-handle-confined `NtCreateFile` (`FILE_OPEN_REPARSE_POINT`, adding `FILE_NON_DIRECTORY_FILE` for regular files and `FILE_DIRECTORY_FILE` for directories so the kernel atomically enforces entry type on the open handle) + `SetFileInformationByHandle(FileDispositionInfoEx, DELETE|POSIX_SEMANTICS|IGNORE_READONLY_ATTRIBUTE)` with same-handle `FileDispositionInfo` fallback on filesystems lacking extended disposition — never invoking Go's attribute-clearing `os.Root.Remove` or `Root.Chmod`, so external NTFS hard-link attributes are never mutated. For final empty-directory removal inside the bridge-owned private `0700` pool, the bridge verifies `os.SameFile` immediately before best-effort confined removal (noting POSIX has no atomic unlink-by-FD; any `ENOENT` or identity mismatch before or during removal is recorded as a cleanup error rather than suppressed). Pool shutdown (and automatic cleanup when the final in-flight worker completes after a timed-out `CloseAll`, with `CloseAll` waiting for in-flight pool removal when its context permits) likewise verifies `os.SameFile` on its pinned pool directory FD immediately before best-effort confined removal, logging a redacted warning and recording the cleanup failure on any mismatch, `ENOENT`, or OS removal error.
5. **Secret isolation (`CONTROLHUB_PERSONAL_TOKEN`) and least-privilege MCP enforcement**:
   - `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` (must carry `chmp_` prefix) are read solely from the bridge's process environment. `CONTROLHUB_MCP_URL` requires `https://`; numeric loopback `http://127.0.0.1` / `http://[::1]` is permitted only when `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1` is explicitly set (matching `controlhub-mcp`).
   - Each BYOA action binds `--allowed-tools=<csv>` (CLI arg) on the spawned `controlhub-mcp` process so the MCP server registers only the least-privilege tool subset for that action (failing closed on unknown tool names). At startup, the bridge resolves the exact regular executable file, probes `<mcp-bin> --print-capabilities` (10s timeout, isolated process group + explicit stdout pipe), and pins the probed binary's SHA-256 digest; `mcpConfigured` stays `false` fail-closed if the binary is not a regular file, does not advertise both `supportsAllowedTools: true` and `supportsEnvVarFlags: true`, or changes during the probe, and every Codex/ACP session launch re-verifies that SHA-256 digest right before `exec` as a best-effort pre-launch drift check (cannot eliminate same-user filesystem TOCTOU swaps between validation and runtime `exec`):
     - `query_assist`: `list_targets,describe_table,explain_query,get_pg_lock_evidence` (no `run_readonly_query`, no `save_investigation_draft`)
     - `investigation_draft`: inventory, topology, explain, lock-evidence, investigation reads, and `save_investigation_draft` (no `run_readonly_query`)
     - `topology_qa`: strictly read-only inventory, topology, and investigation reads (no `run_readonly_query`, no `save_investigation_draft`)
   - **Allowlisted child subprocess environment**: Agent (`codex`, ACP) and capability-probe subprocesses NEVER inherit the bridge's arbitrary host environment. `buildChildEnv` filters the parent environment for agent runtimes through a strict allowlist (core OS/locale/path/home/temp/XDG/proxy/TLS-CA/Windows runtime variables plus explicit BYOA model-provider keys/prefixes such as `OPENAI_*`, `CODEX_*`, `ANTHROPIC_*`, `CLAUDE_*`, `GEMINI_*`, `GOOGLE_API_KEY`, `OPENCODE_*`, `OPENROUTER_*`, `AZURE_OPENAI_*`, `DEEPSEEK_*`, `GROQ_*`, `MISTRAL_*`, `XAI_*`, `OLLAMA_*`, `TOGETHER_*`, `FIREWORKS_*`), explicitly excluding backend/host secrets such as `DATABASE_*`, `DB_*`, `PG*`, `MYSQL_*`, `REDIS_*`, `MONGO*`, `CLICKHOUSE_*`, `CONTROLHUB_*`, `CREDENTIAL_*`, `JWT_*`, `SESSION_*`, `AWS_*`, `SSH_*`, and `GH_*`/`GITHUB_*`. Capability probes (`--print-capabilities`) use an even tighter OS-only allowlist (`minimalProbeEnv`: `PATH`, `HOME`, `TMPDIR`/`TMP`/`TEMP`, `SYSTEMROOT`/`WINDIR`/`COMSPEC`, `LANG`/`LC_*`, `TZ`, `LD_LIBRARY_PATH`/`DYLD_*`) with zero model-provider API keys.
   - For Codex, the bridge disables Codex command hooks (`-c features.hooks=false`), clears legacy notification commands (`-c notify=[]`), generates a fresh 12-byte random per-session MCP server key (`controlhub_bridge_<rand>`) and unguessable per-session env var names (`CONTROLHUB_BRIDGE_TOKEN_<rand>`, `CONTROLHUB_BRIDGE_SECRET_URL_<rand>`) so saved `[mcp_servers.controlhub]` tables in `~/.codex/config.toml` or `.codex/config.toml` can never merge, hijack the MCP URL, or steal the personal token. The bridge never overwrites the operator's `shell_environment_policy.exclude` array: standard `CONTROLHUB_*` vars are already stripped from `cmd.Env`, and when MCP is disabled zero `-c shell_environment_policy.*` flags are passed; when MCP is configured, the bridge passes `-c shell_environment_policy.ignore_default_excludes=false` so Codex's built-in `*KEY*`/`*SECRET*`/`*TOKEN*` default exclusions stay active for both `CONTROLHUB_BRIDGE_TOKEN_<rand>` and `CONTROLHUB_BRIDGE_SECRET_URL_<rand>` while preserving all operator-configured `shell_environment_policy` settings. Codex receives TOML-quoted `-c mcp_servers.controlhub_bridge_<rand>.command=...`, `-c mcp_servers.controlhub_bridge_<rand>.args=["--allowed-tools=...", "--token-env=...", "--url-env=..."]` (plus `--allow-insecure-loopback` when enabled, and `--lifecycle-sock=<private-unix-sock>` on Unix when `controlhub-mcp --print-capabilities` advertises `supportsLifecycleSock: true`), `-c mcp_servers.controlhub_bridge_<rand>.env_vars=[...]`, and `-c mcp_servers.controlhub_bridge_<rand>.required=true` on `argv`; ONLY the per-session random env vars (NEVER `CONTROLHUB_PERSONAL_TOKEN` or `CONTROLHUB_MCP_URL`) are injected into Codex's `cmd.Env`, and no secret token value ever appears on `argv` or disk.
   - For ACP v1, the bridge never injects `CONTROLHUB_MCP_*` or `CONTROLHUB_PERSONAL_TOKEN` into the ACP process environment and passes them strictly scoped inside `session/new.mcpServers[0].env` alongside `--allowed-tools=...` in `session/new.mcpServers[0].args` over the private stdin pipe.
   - Bridge-generated opaque `turnId` (`turn_...`) and `optionId` (`opt-1`, ...) identifiers isolate runtime-supplied IDs from HTTP/SSE. Cross-chunk streaming redaction scrubs both `CONTROLHUB_PERSONAL_TOKEN` and `CONTROLHUB_MCP_URL` even when split across consecutive SSE `message.delta` / `reasoning.delta` frames, and all summaries/plan strings are redacted before truncation. Raw child `stderr` and free-form runtime diagnostics never reach browser-facing HTTP or SSE error messages (failed Codex tool items emit fixed safe summaries).
6. **Read-only sandbox, explicit approval, and process cleanup**:
   - Codex threads start with `sandbox: "read-only"`, `approvalPolicy: "on-request"`, `approvalsReviewer: "user"`, and `ephemeral: true`, and the bridge verifies the effective `ThreadStartResponse` policy and canonical workspace `cwd` directly against the immutable startup directory before admitting the session. By default, Codex's baseline `read-only` sandbox enforces zero filesystem writes and zero shell network access while filesystem reads follow the local developer's OS user permissions (it is not an OS chroot isolating other user-readable files on the developer's workstation); explicit human approval of a `fileChange` request can authorize a file change outside the baseline read-only sandbox, whereas declining or canceling keeps zero writes. Command and file-change approvals validate `threadId`/`turnId`, auto-decline non-command or network-escalation variants (`kind != "command"` or `networkApprovalContext != null`), and fail closed (`decline` / `cancel`) on timeout or close. Sandbox escalation requests (`item/permissions/requestApproval`) are denied fail-closed immediately (`{"permissions":{}}`).
   - Because external ACP CLI binaries enforce their own sandboxing rather than bridge-enforced OS read-only isolation, ACP sessions require explicit opt-in via `--acp-allow-unsandboxed` alongside `--acp-cmd`. ACP v1 sessions advertise `clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false }`, enforce strict `"jsonrpc": "2.0"` framing, validate `sessionId` and offered permission options before publishing, never silently escalate `decline` to `reject_always`, reply `{ outcome: { outcome: "cancelled" } }` on `session/cancel` or approval timeout, and fail closed on session close (canceling pending permission waits and tearing down the transport; the external agent may observe transport closure before a `cancelled` wire reply arrives).
   - **Unix vs Windows vs non-Unix process cleanup**: On Unix (`//go:build unix`), each agent subprocess runs in its own process group (`Setpgid: true`). Teardown sends `SIGTERM` to `-pid`, waits up to the grace window (`2s`) for leader exit (via non-reaping `waitid(WNOWAIT)` on Linux or `kqueue` on Darwin/BSD, falling back to `-pgid` polling on watcher failure or other Unix targets), sends `SIGKILL` to `-pid` strictly before `cmd.Wait()`, and then reaps the direct child via `cmd.Wait()` (on Linux, reaping immediately once the leader has exited via `waitid` so unreaped zombies never stall cleanup; on Darwin/BSD, polling `-pgid` up to `1s` after `SIGKILL`). Because newer Codex releases spawn stdio MCP helpers in a separate process group (`process_group(0)`), when `controlhub-mcp --print-capabilities` advertises `supportsLifecycleSock: true`, Codex sessions on Unix also open a short private (`0700` dir / `0600` socket) Unix domain socket passed via `--lifecycle-sock`; during session close or unexpected Codex exit, the bridge half-closes (`CloseWrite`) every connected `controlhub-mcp` peer so it cancels active upstream HTTP calls and stdio serving immediately, performs a bounded wait (up to `2s`) for `controlhub-mcp` to close its socket after serving returns, and removes the private socket directory before workspace cleanup runs. On Windows (`//go:build windows`), each spawned agent and capability-probe process is started with `CREATE_SUSPENDED`, assigned strictly BEFORE resuming its primary thread (`ResumeThread` via Toolhelp thread enumeration) to a Win32 Job Object configured with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` (stdlib `syscall` `kernel32.dll`), failing closed (immediately killing and reaping the suspended process without resuming it) if Job Object creation, configuration, process opening, assignment, or thread resumption fails; an `OpenProcess(SYNCHRONIZE)` + `WaitForSingleObject` watcher detects unexpected leader exit without reaping, capability probes terminate and close the Job Object immediately on leader exit so descendants holding stdout open cannot stall EOF, stdin closure runs non-blockingly so a stalled Windows anonymous pipe `Close()` (`golang/go#64482`) cannot deadlock ahead of `TerminateJobObject`, and teardown calls `TerminateJobObject` and closes the Job Object handle so the child and all ordinary descendants (including `controlhub-mcp` helpers) are terminated together before `cmd.Wait()`. On other non-Unix platforms (`//go:build !unix && !windows`), cleanup terminates the direct child leader (`Process.Kill()`).
7. **Human-in-the-loop action boundaries and SSE reliability**:
   - `query_assist`: drafts and diagnoses read-only SQL for explicit **"Insert into worksheet"** review — never automatically executes SQL.
   - `investigation_draft`: correlates telemetry and local code while respecting `executionRedacted` privacy boundaries and `investigations:draft` token scopes.
   - `topology_qa`: reasons over canonical numeric resource IDs and topology edges (`subject.displayName` is rejected).
   - SSE event streams retain up to 512 events / 2 MiB per session, and active live sessions cap concurrent subscribers at 4 (`429 rate_limited`). Closed sessions retain a bounded replay buffer for the owning auth session (up to 16 per auth session / 128 global / 5m TTL, purged immediately on auth session expiry, explicit auth revocation via `DELETE /v1/auth/session`, or bridge shutdown — NOT on SSE client disconnects) so disconnected SSE clients can replay retained terminal events through `session.closed` cleanly without occupying active subscriber or concurrency quota slots; active-session mutations (`POST /turns`, `POST /cancel`, `POST /approvals/:id`, `DELETE /sessions/:id`) and cross-auth subscriptions on closed sessions still return `404`. Omitting `afterSeq` or passing `afterSeq=0` replays from the oldest retained event without `410`; positive `afterSeq > 0` returns HTTP `410 Gone` (`error: "replay_gap"`) only when an event after `afterSeq` was already evicted (`afterSeq < oldestRetainedSeq - 1`, whereas `afterSeq == oldestRetainedSeq - 1` still succeeds because no subsequent event was lost). Duplicate, malformed, or future `afterSeq` returns `400 bad_request`. Unexpected subprocess termination emits `turn.failed` (`code: "process_exited"`), completes transport/workspace teardown, releases the active concurrency quota slot (`MaxSessionsPerAuth`) atomically when transitioning into closed replay strictly before publishing `session.closed`, and closes the stream.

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

### Option B: ACP v1 agent (`opencode`, `gemini`, `claude-code-acp`)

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
| `--codex-bin` | `codex` | Binary name or path for Codex CLI |
| `--acp-cmd` | *(disabled)* | Optional ACP v1 agent executable |
| `--acp-arg` | *(none)* | Argument forwarded to `--acp-cmd` (repeatable) |
| `--acp-allow-unsandboxed` | `false` | Required explicit opt-in before `--acp-cmd` reports available (external ACP CLI manages its own sandbox) |
| `--pairing-ttl` | `10m` | One-time pairing code expiration window |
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
