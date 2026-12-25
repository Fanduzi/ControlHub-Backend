# ControlHub Local BYOA Agent Bridge CLI

`cmd/controlhub-agent-bridge` is the local developer daemon entrypoint backed by `internal/agentbridge`.

## Responsibilities

- Parses loopback binding (`--listen`), allowlisted Console origins (`--allow-origin`), authorized local workspace directories (`--workspace`), optional MCP/adapter configuration (`--mcp-bin`, `--mcp-env-file`, `--codex-bin`, `--pi-bin`, `--acp-cmd`, `--acp-arg`, `--acp-allow-unsandboxed`), pairing options (`--pairing-ttl`, `--bootstrap-pairing-code-file`, `--persistent-pairing`, `--state-dir`), and optional TLS certificate/key (`--tls-cert`, `--tls-key`).
- Registers the production `CodexAppServerAdapter` (`codex`), `PiRPCAdapter` (`pi`), and `ACPAdapter` (`acp`) stdio runtimes via `buildDefaultRuntimes` (ACP remains unavailable unless `--acp-allow-unsandboxed` is explicitly set).
- Loads `CONTROLHUB_MCP_URL`, `CONTROLHUB_PERSONAL_TOKEN`, and optional `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK` from process environment variables with fallback to `--mcp-env-file` (defaulting to `<state-dir>/mcp.env` when `--persistent-pairing` is enabled; requires a regular file with owner-only `0600` permissions on Unix, unlike `paired-tokens.json` which stores only SHA-256 bearer token hashes). Supports authenticated hot-reload (`POST /v1/mcp/configure`, atomic `0600` write) and clear/delete (`DELETE /v1/mcp/configure`), validates `controlhub-mcp` availability, and enforces action-scoped `--allowed-tools` (or all 42 governed read-only/draft tools for `console_assistant`, including `get_incident_forensics`, `get_db_workload_attribution`, `get_db_health_profile`, `get_table_lifecycle_timeline`, `get_db_maintenance_status`, and `run_change_preflight`, bounded by personal token scopes) without ever printing secrets.
- Prints a startup banner to `stderr` containing the bound loopback URL, allowlisted origins, adapter availability, workspace labels, MCP readiness, and the one-time pairing code.
- Handles `SIGINT` / `SIGTERM` gracefully by closing all active agent sessions (terminating child process groups cleanly) and draining HTTP/SSE connections.

See [docs/byoa-agent-bridge.md](../../docs/byoa-agent-bridge.md) for setup instructions and the browser mixed-content compatibility matrix.
