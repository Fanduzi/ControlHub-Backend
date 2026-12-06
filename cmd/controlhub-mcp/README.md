# Full-stack ControlHub MCP server

`main.go` launches the stdio MCP server (`ServerInfo.Name = "controlhub"`, `Version = "1.0.0"`) backed by `internal/mcpserver.NewFullServerWithOptions`.

Optional flags:

- `--allowed-tools <csv>`: restricts registered tools to an explicit least-privilege subset (overrides `CONTROLHUB_MCP_ALLOWED_TOOLS`; fails closed on empty or unknown tool names).
- `--token-env <name>`: environment variable name holding the ControlHub personal token (default `CONTROLHUB_PERSONAL_TOKEN`; validated as `^[A-Za-z_][A-Za-z0-9_]*$`, never accepts token values on `argv`).
- `--url-env <name>`: environment variable name holding the ControlHub origin URL (default `CONTROLHUB_MCP_URL`; validated as `^[A-Za-z_][A-Za-z0-9_]*$`).
- `--allow-insecure-loopback`: allows numeric loopback `http://127.0.0.1` / `http://[::1]` origins (also honored via `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1`).
- `--lifecycle-sock <path>`: optional Unix domain socket path used by `controlhub-agent-bridge` to coordinate clean teardown (half-closing the socket cancels active upstream HTTP calls and stdio serving, and `controlhub-mcp` closes its socket only after serving returns).
- `--print-capabilities`: prints `{"supportsAllowedTools":true,"supportsEnvVarFlags":true,"supportsLifecycleSock":true}` JSON and exits 0 (used by `controlhub-agent-bridge` to verify fail-closed tool scoping, env-var indirection, and lifecycle-socket teardown support).

It exposes all 14 governed personal-token tools across five scopes:

- `governed-select`: `list_targets`, `describe_table`, `run_readonly_query`, `search_redis_keys`, `get_pg_lock_evidence`, `explain_query`
- `inventory:read`: `list_resources`, `get_resource_profile`
- `relations:read`: `traverse_topology`
- `investigations:read`: `get_service_investigation`, `get_deployment_investigation`, `list_investigations`, `get_investigation`
- `investigations:draft`: `save_investigation_draft` (always forces `visibility: "personal"`, never retries unconfirmed writes)

[Installation, scopes, and protocol acceptance](../../docs/personal-query-mcp.md)
