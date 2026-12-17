# ControlHub Local BYOA Agent Bridge CLI

`cmd/controlhub-agent-bridge` is the local developer daemon entrypoint backed by `internal/agentbridge`.

## Responsibilities

- Parses loopback binding (`--listen`), allowlisted Console origins (`--allow-origin`), authorized local workspace directories (`--workspace`), optional MCP/adapter configuration (`--mcp-bin`, `--codex-bin`, `--pi-bin`, `--acp-cmd`, `--acp-arg`, `--acp-allow-unsandboxed`), pairing options (`--pairing-ttl`, `--bootstrap-pairing-code-file`, `--persistent-pairing`, `--state-dir`), and optional TLS certificate/key (`--tls-cert`, `--tls-key`).
- Registers the production `CodexAppServerAdapter` (`codex`), `PiRPCAdapter` (`pi`), and `ACPAdapter` (`acp`) stdio runtimes via `buildDefaultRuntimes` (ACP remains unavailable unless `--acp-allow-unsandboxed` is explicitly set).
- Reads `CONTROLHUB_MCP_URL`, `CONTROLHUB_PERSONAL_TOKEN`, and optional `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK` strictly from process environment variables, validates the `controlhub-mcp` executable at startup, and enforces action-scoped `--allowed-tools` without ever printing secrets.
- Prints a startup banner to `stderr` containing the bound loopback URL, allowlisted origins, adapter availability, workspace labels, MCP readiness, and the one-time pairing code.
- Handles `SIGINT` / `SIGTERM` gracefully by closing all active agent sessions (terminating child process groups cleanly) and draining HTTP/SSE connections.

See [docs/byoa-agent-bridge.md](../../docs/byoa-agent-bridge.md) for setup instructions and the browser mixed-content compatibility matrix.
