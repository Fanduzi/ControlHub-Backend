# Shared MCP server core

`internal/mcpserver` provides the hardened stdio MCP client and tool handlers shared by `cmd/controlhub-query-mcp` and `cmd/controlhub-mcp`.

- `upstream.go`: enforces `CONTROLHUB_MCP_URL` HTTPS-only origins (loopback HTTP only when `CONTROLHUB_E2E_FIXTURE_MODE=1`), `CONTROLHUB_PERSONAL_TOKEN` (`chmp_`, `<=512`, rejecting all Unicode whitespace and control characters), no proxy, no redirects, 12-second timeout, 1 MiB response cap, raw plus recursive decoded JSON token-leak checks (blocking `\u0063` unicode escapes in values and map keys), strict JSON decoding with EOF checks on both success and error envelopes, unconfirmed-outcome preservation on write tools, and per-server error/strictness modes.
- `raw_tool.go`: registers tools directly via `Server.AddTool` with explicit JSON Schemas (`additionalProperties: false`), `UseNumber()` + `DisallowUnknownFields()` decoding, exact `uint64 > 2^53` preservation (avoiding SDK `float64` remarshaling), and a final token-leak check on outbound MCP output text.
- `server.go`: constructs `NewQueryServer` (`controlhub-query`, 5 read-only query tools, exact legacy `machine_scope_denied` wording) and `NewFullServer` (`controlhub`, 14 tools across query, inventory, topology, explain, and investigation workflows, strict SQL envelope decoding, and scope-naming denial hints).
- `query_tools.go`, `worksheet_query.go`, `describe_table.go`, `search_redis_keys.go`, `pg_lock_evidence.go`: governed target discovery, SQL schema inspection, read-only execution across SQL/Redis/MongoDB/ClickHouse, Redis key search, and PostgreSQL lock evidence.
- `inventory_tools.go`: `list_resources`, `get_resource_profile`, and `traverse_topology`.
- `explain_tool.go`: `explain_query` (non-executing governed EXPLAIN with PostgreSQL `database`/`schema` and ClickHouse `clickHouseGeneration`/`maxRows`/`page`/`pageSize`).
- `investigation_tools.go`: `get_service_investigation`, `get_deployment_investigation`, `list_investigations`, `get_investigation`, and personal-only `save_investigation_draft` (never exposes `visibility`, preserves `uint64 > 2^53` lexemes inside signed evidence, and never retries unconfirmed writes).
