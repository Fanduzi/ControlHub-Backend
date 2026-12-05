# ControlHub Local BYOA Agent Bridge CLI

`cmd/controlhub-agent-bridge` is the local developer daemon entrypoint backed by `internal/agentbridge`.

## Responsibilities

- Parses loopback binding (`--listen`), allowlisted Console origins (`--allow-origin`), authorized local workspace directories (`--workspace`), optional MCP/adapter configuration (`--mcp-bin`, `--codex-bin`, `--acp-cmd`, `--acp-arg`), pairing TTL (`--pairing-ttl`), and optional TLS certificate/key (`--tls-cert`, `--tls-key`).
- Reads `CONTROLHUB_MCP_URL` and `CONTROLHUB_PERSONAL_TOKEN` strictly from process environment variables without printing secrets to stdout, stderr, HTTP responses, or SSE streams.
- Prints a startup banner to `stderr` containing the bound loopback URL, allowlisted origins, workspace labels, MCP readiness, and the one-time pairing code.
- Handles `SIGINT` / `SIGTERM` gracefully by closing all active agent sessions and draining HTTP/SSE connections cleanly.
