# Shared MCP server core

`internal/mcpserver` provides the hardened stdio MCP client and tool handlers shared by `cmd/controlhub-query-mcp` and `cmd/controlhub-mcp`.

- `upstream.go`: enforces `CONTROLHUB_MCP_URL` HTTPS-only origins (loopback HTTP only when `CONTROLHUB_E2E_FIXTURE_MODE=1`), `CONTROLHUB_PERSONAL_TOKEN` (`chmp_`, `<=512`, no whitespace), no proxy, no redirects, 12-second timeout, 1 MiB response cap, fail-closed token-leak detection on payloads and errors, strict JSON decoding, and scope-naming `machine_scope_denied` errors.
- `server.go`: constructs `NewQueryServer` (`controlhub-query`, 5 read-only query tools) and `NewFullServer` (`controlhub`, 14 tools across query, inventory, topology, explain, and investigation workflows).
- `query_tools.go`, `worksheet_query.go`, `describe_table.go`, `search_redis_keys.go`, `pg_lock_evidence.go`: governed target discovery, SQL schema inspection, read-only execution across SQL/Redis/MongoDB/ClickHouse, Redis key search, and PostgreSQL lock evidence.
- `inventory_tools.go`: `list_resources`, `get_resource_profile`, and `traverse_topology`.
- `explain_tool.go`: `explain_query` (non-executing governed EXPLAIN).
- `investigation_tools.go`: `get_service_investigation`, `get_deployment_investigation`, `list_investigations`, `get_investigation`, and personal-only `save_investigation_draft` (never exposes `visibility` and never retries unconfirmed writes).
