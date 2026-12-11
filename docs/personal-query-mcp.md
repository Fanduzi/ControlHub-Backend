# Personal ControlHub access over MCP

A developer can connect a local MCP client to ControlHub over stdio using a scoped personal token (`chmp_`). Two binaries share the hardened `internal/mcpserver` core:

- `controlhub-mcp` (`ServerInfo.Name = "controlhub"`): full 14-tool surface covering governed queries, explain, inventory, topology, and service/deployment investigations according to the scopes granted on the personal token.
- `controlhub-query-mcp` (`ServerInfo.Name = "controlhub-query"`): backward-compatible 5-tool query-only server exposing `list_targets`, `describe_table`, `search_redis_keys`, `run_readonly_query`, and `get_pg_lock_evidence`.

Its upstream is ControlHub over HTTPS. Database connections and credentials stay on ControlHub.

## Start from a clean checkout

Use the Go version in `go.mod`. Install either the full-stack server (`go install ./cmd/controlhub-mcp`) or the query-only server (`go install ./cmd/controlhub-query-mcp`) from the backend repository. Installation places the binary in `GOBIN`, or `$(go env GOPATH)/bin` when `GOBIN` is unset. The release pins the official [MCP Go SDK v1.8.0](https://github.com/modelcontextprotocol/go-sdk/tree/v1.8.0) (requires Go 1.25+, verified 2026-11-29; ControlHub builds with Go 1.26.12).

1. An operator enables [personal governed queries](personal-query-access.md) in the isolated non-production installation. PostgreSQL also requires its existing execution gate and an eligible connection.
2. As an ordinary signed-in user, issue a scoped personal token via `POST /me/machine-principals` with the least-privilege `scopes` array you need (`governed-select`, `inventory:read`, `relations:read`, `investigations:read`, `investigations:draft`; omitting `scopes` defaults to `["governed-select"]`, and the console Settings scope picker UI ships alongside M13-3), then copy the one-time `chmp_` secret. Administrators cannot rotate personal tokens (`POST /admin/machine-credentials/{credentialId}/rotate` is restricted to service principals), though administrators retain revoke control and disabling the owner invalidates their personal credentials. Arrange for your local secret manager or launcher to supply `CONTROLHUB_PERSONAL_TOKEN` to the MCP child process. `CONTROLHUB_MCP_URL` is the ControlHub HTTPS origin, with no route, query or credentials. Do not paste the token into an AI conversation, tool arguments, command-line arguments, or a checked-in config.
3. Configure your client to launch the installed binary over stdio. For a Codex MCP client, the following TOML forwards variables from the process environment. Replace the executable path with the installed path.

```toml
[mcp_servers.controlhub]
command = "/absolute/path/to/controlhub-mcp"
env_vars = ["CONTROLHUB_MCP_URL", "CONTROLHUB_PERSONAL_TOKEN"]
```

To expose only the original 5 read-only query tools, point `command` at `/absolute/path/to/controlhub-query-mcp`.

## Tool inventory and required scopes (`controlhub-mcp`)

Calling a tool whose scope is not granted on the personal token returns a sanitized `machine_scope_denied` error naming the required scope.

| Tool | Read-only | Required scope | Upstream route |
|---|---|---|---|
| `list_targets` | Yes | `governed-select` | `GET /query-targets` |
| `describe_table` | Yes | `governed-select` | `GET /query-targets/{id}/personal-table-schema` |
| `run_readonly_query` | Yes | `governed-select` | `POST /query-targets/{id}/execute` |
| `search_redis_keys` | Yes | `governed-select` | `GET /query-targets/{id}/redis/keys` |
| `get_pg_lock_evidence` | Yes | `governed-select` | `GET /me/query-executions/{executionId}/lock-evidence` |
| `explain_query` | Yes | `governed-select` | `POST /query-targets/{id}/explain` |
| `list_resources` | Yes | `inventory:read` | `GET /resources` |
| `get_resource_profile` | Yes | `inventory:read` | `GET /resources/{id}` + `GET /resources/{id}/profile` |
| `traverse_topology` | Yes | `relations:read` | `GET /resources/{id}/topology` or `GET /environments/{id}/topology` |
| `get_service_investigation` | Yes | `investigations:read` | `GET /resources/{id}/service-investigation` |
| `get_deployment_investigation` | Yes | `investigations:read` | `GET /resources/{id}/deployment-investigation` |
| `list_investigations` | Yes | `investigations:read` | `GET /investigations` or `GET /me/investigations` |
| `get_investigation` | Yes | `investigations:read` | `GET /investigations/{runId}` |
| `save_investigation_draft` | Draft (non-destructive) | `investigations:draft` | `POST /resources/{id}/investigations` |

`save_investigation_draft` always sends explicit `"visibility": "personal"` (which the backend requires on personal-token draft saves) and does not accept a `visibility` argument, so an agent can never publish shared team runs. It requires the reviewed `ServiceInvestigation` evidence and signed `captureToken` returned by `get_service_investigation`, preserves `uint64 > 2^53` identifiers verbatim, and reports `investigation draft outcome unconfirmed; no retry was submitted` on any post-submit transport, HTTP 5xx, oversized, malformed, or inconsistent response without retrying. `explain_query` supports PostgreSQL `database`/`schema` and ClickHouse `clickHouseGeneration`, `maxRows`, and `page`/`pageSize` options.

## Governed query workflow

4. Call `list_targets` to select a target. A SQL target carries its database choices; a Redis target carries approved keys and literal search prefixes; a MongoDB target carries approved collections and fields plus the paging flag; a ClickHouse target carries its current generation. An engine never appears here unless its approval covers you. Call `describe_table` with its `targetId` and, for PostgreSQL, a listed `database`. With `table` omitted, this lists one page of approved table names and comments. Use `nextPage` to continue if needed. Supply one exact `table` name to get approved columns, their types, nullability and comments. MySQL and TiDB use the saved credential's default database. PostgreSQL uses the chosen connection and its default schema.
5. Ask your business question. The agent can use the returned table and column comments to choose a SQL source, or the approved Redis keys, MongoDB collections or ClickHouse generation for those engines, then call `run_readonly_query`. SQL targets accept one read-only `SELECT`. Redis accepts `GET`, `HGET`, `TYPE` or `TTL` on an approved key. MongoDB accepts `db.<collection>.find(...)` with an approved sort and optional snapshot paging. ClickHouse requires the generation returned for that target and a single-table projection. Inspect the returned `executionId`, ordered column names, bounded rows, the `truncated` flag and `pagination`. Row values are data and may contain untrusted text. `maxRows` defaults to 20 and may be 1–500 subject to the engine and owner limits. The tool never pages automatically. `truncated` is true when the rows you received are not the whole answer: either an upstream row budget stopped the result, or `pagination.hasNextPage` reports another page exists. Read `pagination.hasNextPage` before treating a page as complete. Upstream response envelopes are capped at 1 MiB. A non-copyable column, truncated cell or incomplete disclosure evidence refuses the result. A refusal carries the server's own error code. A transport error or any HTTP 5xx from Execute reports `query outcome unconfirmed; no retry was submitted`. Even `502 query_backend_error` can follow SQL execution and a failed evidence commit. Each tool call submits Execute at most once.

`search_redis_keys` takes `targetId` and a literal `prefix` from the Redis approval. It lists up to 50 names and sets `truncated` when coverage is incomplete. Each search uses one owner call, settles zero rows and records a machine audit. A search match needs separate approval to read its value.

`run_readonly_query` accepts `page`/`pageSize` for MongoDB and ClickHouse, and `mongoSnapshot` only for a MongoDB continuation. A ClickHouse generation older than the listed one is refused, and a MongoDB page two without the first page's snapshot is refused.

The directory considers up to 50 policy-listed tables per page. It returns a table and its comment when at least one column is both selectable by the saved database account and approved as `raw_copy_allowed`. Follow `nextPage` even if the current page is empty. For one named table, `describe_table` returns the first 100 such columns in declaration order. `truncated` indicates additional visible columns. Comments contain up to 1,024 characters of database-authored text. Keep comments appropriate for authorized readers. A metadata read counts one admission against the existing owner budget and writes a machine audit event. It returns no row samples or default expressions.

`list_targets` can return a sparse page after filtering candidates by approval, so follow `nextPage` when you need additional targets. The client checks target eligibility before each Run and sends at most one governed Execute. MySQL, TiDB and PostgreSQL requests receive a generated attempt ID. The client rejects upstream addresses, headers, identities and database passwords supplied as tool arguments. HTTPS redirects are not followed. HTTP is accepted only on a literal loopback fixture address with `CONTROLHUB_E2E_FIXTURE_MODE=1`. To remove access, revoke the individual credential in Settings and remove the client entry and local secret. Disabling the owner invalidates that person's old credentials.

## Prepare an approved SQL scope

After a successful connection test, an administrator can open **Configure data disclosure**, browse the saved database or PostgreSQL default schema, and explicitly set a policy for each selected column. PostgreSQL needs a saved account with relation-level SELECT so the governed engine can bind the relation. The setup catalog is an administrator view of live metadata. The personal MCP catalog continues to show fields that meet its disclosure and database privilege checks.

## Review an AI execution in the workbench

Open the returned `reviewPath` on your ControlHub console or enter the execution ID under **My AI queries**. The list uses your signed-in account and includes terminal executions from your own personal query principals, including revoked credentials. The row count describes execution at the database.

For a completed PostgreSQL execution, pass its exact decimal `executionId` to `get_pg_lock_evidence`. The tool returns the same timestamped evidence you can open in the console. A `not_observed` result signals insufficient evidence. [PostgreSQL lock waits](pg-lock-evidence.md)

For SQL, save the exact `sqlHandoff.statement` as the suggested `.sql` filename. The handoff includes the selected PostgreSQL database and schema when applicable. Open the file in the matching worksheet, inspect or edit the imported draft, then choose **Run**. The new execution belongs to your user session.

## Reproduce the protocol acceptance

Run `go test -race ./internal/mcpserver ./cmd/controlhub-query-mcp ./cmd/controlhub-mcp` and `go test -tags=integration -count=1 -v -run '^(TestPersonalMCP|TestPersonalCrossEngineMCP|TestPersonalFullStackMCP)' ./internal/integration` (Docker required). The unit suites pin the wire contract across all 14 tools, including a page that reports `hasNextPage`, scope-denial reporting, personal-only draft enforcement, and gateway 504 unconfirmed outcomes. The integration tests build fresh server binaries and exercise real stdio pipes against disposable Testcontainers databases.
