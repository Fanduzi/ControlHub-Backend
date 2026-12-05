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
   - Every HTTP request must carry a loopback `Host` header (`127.0.0.1[:port]`, `[::1][:port]`, `localhost[:port]`).
   - `--allow-origin` requires exact `scheme://host[:port]` entries and rejects wildcards (`*`). Default allowlist: `http://localhost:3000,http://localhost:3100`.
   - All pairing and authenticated routes reject requests whose `Origin` is missing or outside `--allow-origin` (`403`). `GET /v1/health` allows missing `Origin` for local CLI probes while still rejecting untrusted `Origin` values.
   - Preflight `OPTIONS` requests echo the allowlisted origin and `Access-Control-Allow-Private-Network: true` for Chromium Private Network Access.
3. **One-time pairing and memory-only session token**:
   - On startup, the bridge generates a random 128-bit pairing code (`CHB-...`), prints it once to `stderr`, validates it in constant time (`POST /v1/pair`), and consumes it immediately on success.
   - Pairing codes expire after `--pairing-ttl` (default `10m`). Ten failed attempts permanently lock pairing fail-closed (`429 rate_limited`).
   - Successful pairing mints a random 256-bit in-memory bearer token (8h absolute TTL, 2h idle TTL, explicitly revocable via `DELETE /v1/auth/session`). The browser keeps this token strictly in memory, never in `localStorage` or `sessionStorage`.
4. **Authorized workspace allowlist**:
   - Pass `--workspace <dir>` (repeatable) to authorize specific local directories. The bridge resolves symlinks (`filepath.EvalSymlinks`), assigns opaque IDs (`ws-1`, ...), and exposes only `{ id, label }` (directory basename) to the browser. The browser never submits raw filesystem paths.
   - If no `--workspace` is chosen, each session runs inside a clean, empty ephemeral temp directory that is deleted when the session closes.
5. **Secret isolation (`CONTROLHUB_PERSONAL_TOKEN`)**:
   - `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` are read solely from the bridge's process environment.
   - For Codex, the bridge passes only TOML-quoted `-c mcp_servers.controlhub.command=...` and `-c mcp_servers.controlhub.env_vars=["CONTROLHUB_MCP_URL","CONTROLHUB_PERSONAL_TOKEN"]` on `argv`; the secret token itself is injected exclusively via child `cmd.Env` and never appears on `argv` or disk.
   - For ACP v1, the bridge strips `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` from the ACP process's inherited environment and passes them strictly scoped inside `session/new.mcpServers[0].env` over the private stdin pipe.
   - Captured child `stderr` (bounded to the latest 8 KiB), HTTP error envelopes, and SSE event payloads are scrubbed to redact `CONTROLHUB_PERSONAL_TOKEN`.
6. **Read-only sandbox, explicit approval, and process-group cleanup**:
   - Codex threads start with `sandbox: "read-only"`, `approvalPolicy: "on-request"`, and `ephemeral: true`. Command and file-change approvals surface interactively in the browser; timeouts and session closes fail closed (`decline` / `cancel`). Sandbox escalation requests (`item/permissions/requestApproval`) are denied fail-closed immediately (`{"permissions":{}}`).
   - ACP v1 sessions advertise `clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false }`. Permission requests (`session/request_permission`) validate operator-selected `optionId` values against the agent's offered options and cancel pending prompts (`{ outcome: { outcome: "cancelled" } }`) on `session/cancel`, timeout, or close.
   - Each agent subprocess runs in its own OS process group (`Setpgid: true` on Unix). Closing a session signals `SIGTERM` (then `SIGKILL` after 2s) to the entire process group (`-pid`), ensuring no orphan `controlhub-mcp` or helper child processes survive.
7. **Human-in-the-loop action boundaries**:
   - `query_assist`: drafts and diagnoses read-only SQL for explicit **"Insert into worksheet"** review — never automatically executes SQL.
   - `investigation_draft`: correlates telemetry and local code while respecting `executionRedacted` privacy boundaries and `investigations:draft` token scopes.
   - `topology_qa`: reasons over canonical numeric resource IDs and topology edges.

## Quickstart

Install the bridge and (optionally) the personal MCP binary from the backend repository using the Go version in `go.mod`:

```bash
go install ./cmd/controlhub-agent-bridge
go install ./cmd/controlhub-mcp
```

Issue a least-privilege personal token (`chmp_...`) as described in [personal ControlHub access over MCP](personal-query-mcp.md), then export `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` via your local secret manager or launcher. Both MCP variables are optional — omitting them runs the bridge with workspace + context-pack assistance only (`mcpConfigured: false`).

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

Pass `--acp-cmd` and repeatable `--acp-arg` flags (executed directly without a shell):

```bash
# OpenCode ACP
CONTROLHUB_MCP_URL="https://controlhub.internal" \
CONTROLHUB_PERSONAL_TOKEN="<your-chmp-token>" \
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --workspace "/path/to/your-service-repo" \
  --acp-cmd opencode \
  --acp-arg acp

# Gemini CLI ACP
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --acp-cmd gemini \
  --acp-arg --acp

# Claude Code ACP adapter
controlhub-agent-bridge \
  --allow-origin "http://localhost:3000" \
  --acp-cmd claude-code-acp
```

Copy the one-time `CHB-...` pairing code printed on `stderr` into the ControlHub Console BYOA Copilot drawer to pair.

### CLI flags reference

| Flag | Default | Description |
|------|---------|-------------|
| `--listen` | `127.0.0.1:4318` | Loopback bind address (`127.0.0.1`, `::1`, or `localhost` only) |
| `--allow-origin` | `http://localhost:3000,http://localhost:3100` | Allowlisted browser Console origins (repeatable or comma-separated; wildcards forbidden) |
| `--workspace` | *(none)* | Authorized local repository directory (repeatable) |
| `--mcp-bin` | *(auto-discover `controlhub-mcp`)* | Explicit path to `controlhub-mcp` binary |
| `--codex-bin` | `codex` | Binary name or path for Codex CLI |
| `--acp-cmd` | *(disabled)* | Optional ACP v1 agent executable |
| `--acp-arg` | *(none)* | Argument forwarded to `--acp-cmd` (repeatable) |
| `--pairing-ttl` | `10m` | One-time pairing code expiration window |
| `--tls-cert` | *(none)* | Optional TLS certificate PEM path for HTTPS loopback |
| `--tls-key` | *(none)* | Optional TLS private key PEM path for HTTPS loopback |

## Browser loopback mixed-content compatibility matrix

When the ControlHub Console runs on `http://localhost:3000`, all browsers can connect to `http://127.0.0.1:4318`. When the Console is served over `https://`, browsers treat `http://127.0.0.1` differently:

| Browser | Console on `http://localhost` → `http://127.0.0.1` | Console on `https://` → `http://127.0.0.1` | Console on `https://` → `https://127.0.0.1` (`--tls-cert`/`--tls-key`) |
|---------|----------------------------------------------------|--------------------------------------------|-----------------------------------------------------------------------|
| **Chrome / Chromium / Edge** | Supported | Supported (bridge sends `Access-Control-Allow-Private-Network: true`) | Supported (with locally trusted cert) |
| **Firefox** | Supported | Supported (treats `127.0.0.1` / `localhost` as potentially trustworthy) | Supported (with locally trusted cert) |
| **Safari / WebKit** | Supported | **Blocked** (Safari treats insecure loopback from HTTPS as mixed content) | Supported (enable `--tls-cert` + `--tls-key` with a locally trusted cert such as `mkcert`) |

To run the bridge over HTTPS for Safari against an `https://` Console origin:

```bash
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
