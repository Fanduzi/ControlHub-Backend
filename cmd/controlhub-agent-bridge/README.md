# ControlHub Local BYOA Agent Bridge CLI

`cmd/controlhub-agent-bridge` is the local developer daemon entrypoint backed by `internal/agentbridge`.

## Responsibilities

- Parses loopback binding (`--listen`), allowlisted Console origins (`--allow-origin`), authorized local workspace directories (`--workspace`), optional MCP/adapter configuration (`--mcp-bin`, `--codex-bin`, `--acp-cmd`, `--acp-arg`), pairing TTL (`--pairing-ttl`), and optional TLS certificate/key (`--tls-cert`, `--tls-key`).
- Registers the production `CodexAppServerAdapter` (`codex`) and `ACPAdapter` (`acp`) stdio JSON-RPC 2.0 runtimes via `buildDefaultRuntimes`.
- Reads `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` strictly from process environment variables without printing secrets to stdout, stderr, HTTP responses, or SSE streams.
- Prints a startup banner to `stderr` containing the bound loopback URL, allowlisted origins, adapter availability, workspace labels, MCP readiness, and the one-time pairing code.
- Handles `SIGINT` / `SIGTERM` gracefully by closing all active agent sessions (terminating child process groups cleanly) and draining HTTP/SSE connections.

See [docs/byoa-agent-bridge.md](../../docs/byoa-agent-bridge.md) for setup instructions and the browser mixed-content compatibility matrix.
