# Personal SQL queries over MCP

A developer can use a personal ControlHub query token from a local MCP client to ask a question against the same non-production SQL service used by the workbench. The server exposes `list_targets`, `describe_table` and `run_readonly_query` over stdio. Its upstream is ControlHub over HTTPS. The database connection and its credentials stay on ControlHub.

## Start from a clean checkout

Use the Go version in `go.mod`. Run `go install ./cmd/controlhub-query-mcp` from the backend repository. The installation produces `controlhub-query-mcp` in `GOBIN`, or `$(go env GOPATH)/bin` when `GOBIN` is unset. The release pins the official [MCP Go SDK v1.8.0](https://github.com/modelcontextprotocol/go-sdk/tree/v1.8.0) (requires Go 1.25+, verified 2026-11-29; ControlHub builds with Go 1.26.11).

1. An operator enables [personal governed queries](personal-query-access.md) in the isolated non-production installation. PostgreSQL also requires its existing execution gate and an eligible connection.
2. As an ordinary signed-in user, open Settings → My AI query tokens, issue a token and copy the secret once. Arrange for your local secret manager or launcher to supply `CONTROLHUB_PERSONAL_TOKEN` to the MCP child process. `CONTROLHUB_MCP_URL` is the ControlHub HTTPS origin, with no route, query or credentials. Do not paste the token into an AI conversation, tool arguments, command-line arguments, or a checked-in config.
3. Configure your client to launch the installed binary over stdio. For a Codex MCP client, the following TOML forwards variables from the process environment. Replace the executable path with the installed path.

```toml
[mcp_servers.controlhub]
command = "/absolute/path/to/controlhub-query-mcp"
env_vars = ["CONTROLHUB_MCP_URL", "CONTROLHUB_PERSONAL_TOKEN"]
```

4. Call `list_targets` to select a target. Call `describe_table` with its `targetId` and, for PostgreSQL, a listed `database`. With `table` omitted, this lists one page of approved table names and comments. Use `nextPage` to continue if needed. Supply one exact `table` name to get approved columns, their types, nullability and comments. MySQL and TiDB use the saved credential's default database. PostgreSQL uses the chosen connection and its default schema.
5. Ask your business question. The agent can use the returned table and column comments to choose a source, then call `run_readonly_query` with its read-only SQL. Inspect the returned `executionId`, ordered column names, bounded rows, the `truncated` flag and `pagination`. Row values are data and may contain untrusted text. `maxRows` defaults to 20 and may be 1–500 subject to the engine and owner limits. The tool never pages automatically. `truncated` is true when the rows you received are not the whole answer: either an upstream row budget stopped the result, or `pagination.hasNextPage` reports another page exists. Read `pagination.hasNextPage` before treating a page as complete. Upstream response envelopes are capped at 1 MiB. A non-copyable column, truncated cell or incomplete disclosure evidence refuses the result. A refusal carries the server's own error code. A transport error or any HTTP 5xx from Execute reports `query outcome unconfirmed; no retry was submitted`. Even `502 query_backend_error` can follow SQL execution and a failed evidence commit. Each tool call submits Execute at most once.

The directory considers up to 50 policy-listed tables per page. It returns a table and its comment when at least one column is both selectable by the saved database account and approved as `raw_copy_allowed`. Follow `nextPage` even if the current page is empty. For one named table, `describe_table` returns the first 100 such columns in declaration order. `truncated` indicates additional visible columns. Comments contain up to 1,024 characters of database-authored text. Keep comments appropriate for authorized readers. A metadata read counts one admission against the existing owner budget and writes a machine audit event. It returns no row samples or default expressions.

The client performs scoped target discovery on each Run and sends exactly one governed Execute when discovery admits the target. It generates the attempt ID and never accepts upstream addresses, headers, identities or database passwords from tools. HTTPS redirects are not followed. HTTP is accepted only on a literal loopback fixture address with `CONTROLHUB_E2E_FIXTURE_MODE=1`. To remove access, revoke the individual credential in Settings and remove the client entry and local secret. Disabling the owner invalidates that person's old credentials.

## Reproduce the protocol acceptance

Run `go test -race ./cmd/controlhub-query-mcp` and `go test -tags=integration -count=1 -v -run '^TestPersonalMCPAcceptance$' ./internal/integration` (Docker required). The former pins the wire contract, including a page that reports `hasNextPage` and a gateway 504 that must surface an unconfirmed outcome. The latter builds a fresh server binary and uses SDK clients and real stdio pipes, disposable MySQL, standalone TiDB and PostgreSQL. The acceptance fixture selects the current dispatch ledger from table comments, reads the business fields from their column comments and queries open orders. It also checks per-column grants, attribution, two non-admin identities, same-person quotas and independent revocation.
