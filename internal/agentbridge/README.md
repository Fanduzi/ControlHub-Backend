# Local BYOA Agent Bridge Core

`internal/agentbridge` implements the zero-trust loopback daemon core and stdio JSON-RPC 2.0 runtime adapters for the ControlHub Bring Your Own Agent (BYOA) protocol (`controlhub.agent-bridge/v1`).

## Key Components

- `security.go`: loopback-only listen validation (`127.0.0.1`, `::1`, `localhost`), post-bind listener verification, DNS-rebinding `Host` header guard, strict exact-origin allowlist, CORS + Chromium Private Network Access (`Access-Control-Allow-Private-Network: true`) preflight handling, and secret redaction for `CONTROLHUB_PERSONAL_TOKEN`.
- `auth.go`: random 128-bit single-use pairing code (`CHB-...`) with constant-time comparison, 10-failure lockout (`429 rate_limited`), and in-memory 256-bit bearer session tokens with absolute (8h) and idle (2h) TTLs plus explicit revocation.
- `workspace.go`: canonicalized (`filepath.Abs` + `filepath.EvalSymlinks`) and deduplicated `--workspace` allowlist exposing only opaque `ws-N` IDs and basename labels, plus clean per-session ephemeral temp directories when no workspace is selected.
- `validation.go`: strict scoped action validation (`query_assist`, `investigation_draft`, `topology_qa`), `AgentContextEnvelopeV1` validation, deterministic per-action developer instructions, and `CONTROLHUB_MCP_URL` / `CONTROLHUB_PERSONAL_TOKEN` / `controlhub-mcp` binary resolution.
- `events.go`: bounded per-session ring buffer (512 events) and monotonically sequenced SSE fan-out hub with gap-free `afterSeq` replay.
- `sessions.go`: `Runtime` and `SessionHandle` orchestration, per-auth concurrent session limit (default 4), single-active-turn enforcement (`409 turn_in_progress`), interactive approval round-trip with fail-closed timeout/cancel/close semantics, and lifecycle cleanup.
- `server.go`: stdlib `net/http` `/v1` router, strict bounded JSON body decoding (`4 KiB` on `/v1/pair`, `64 KiB` on session/turn/approval bodies), SSE streaming with 15s keepalive heartbeats, and graceful shutdown.
- `jsonrpc_stdio.go` & `procgroup_*.go`: direct no-shell subprocess launcher with Unix process-group (`Setpgid`) SIGTERM→SIGKILL termination, bounded 4 MiB NDJSON framing (accepting `"2.0"` or omitted `"jsonrpc"` on incoming Codex messages while rejecting other versions), ordered synchronous notification dispatch, bounded concurrent server-request dispatch, and 8 KiB chunk-boundary-safe redacted stderr capture.
- `codex_adapter.go`: `CodexAppServerAdapter` (`codex app-server --stdio`) with read-only sandbox threads, TOML-quoted `-c mcp_servers.controlhub.*` args + env-only token forwarding, v2 notification mapping, interactive command/file-change approvals, fail-closed sandbox escalation denial (`{"permissions":{}}`), and `turn/interrupt`.
- `acp_adapter.go`: `ACPAdapter` (ACP v1 stdio) with `protocolVersion: 1` handshake, non-null `mcpServers` array injection (stdio entry without `"type"`), asynchronous `session/prompt` turn streaming over `session/update`, option-validated `session/request_permission` handling, and `session/cancel` with pending-permission cancellation.
