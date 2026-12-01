# Non-production ClickHouse table preview

The workbench offers an approved user a table picker, column selection and a 1–20 row preview. Free SQL execution remains separately governed. The HTTP surface is `GET` (catalog) and `POST` (preview) on `/query-targets/{id}/clickhouse-preview`. Catalog GET accepts a fresh user session or an active personal token under its owner’s approval and budget. Preview POST requires a fresh user session. The catalog carries an opaque generation that the POST must echo. A changed approval or generation CA invalidates the selection. The target list advertises `availableActions.clickHousePreview` only for an approved user and target. The result contains only disclosed values and is released after the MySQL history/audit transaction commits.

This guide covers the optional picker, fixed count, and [developer-authored SQL in the shared worksheet](#developer-authored-sql-in-the-worksheet). The [engine integration roadmap](superpowers/specs/2026-06-20-query-workbench-roadmap.md#engine-integration-acceptance) defines acceptance for each slice.

## Supported installation

Use a single, local, controller-owned non-production instance with a private state directory on a local filesystem supporting Unix `flock`. The controller owns the ClickHouse instance, certificates, all DDL and its credential configuration. The serving phase has read-only SQL users, a local TLS listener, no external maintenance access, no configuration hot reload by other operators, and one fixed database. Shared servers, other DDL writers, multiple hosts, remote endpoints and production targets fall outside this implementation's isolation guarantee.

1. Set `CONTROLHUB_ENVIRONMENT=nonproduction` and `CONTROLHUB_CH_PREVIEW_DIR` to the absolute private state directory at backend startup. An absent directory setting keeps the feature closed. `lease` is a permanent regular file. Previews hold a shared lock through result preparation and committed audit. Maintenance must acquire an exclusive lock on **the same inode**, remove `active.json`, drain/replace the old instance, then install its new approval and CA before releasing the lock. Never replace the lease inode. A failed transition leaves `active.json` absent. Use a fresh CA per generation. The backend needs read access only, and must not have access to the controller's private signing key.
2. Register a ClickHouse database instance profile in `Staging`, `Development` or `Test`, with the exact loopback IP and TLS port. Use the existing admin credential endpoint for this target, with an enabled credential and `environmentPolicy=non_prod_only`. Resolve its reference using `CONTROLHUB_QUERY_CREDENTIAL_<REF>` with the form `clickhouses://<reader>:<url-encoded-password>@<loopback>:<tls-port>/<database>` and no query parameters. Only the backend receives this value. Install the generation's trusted PEM in `ca.pem`; TLS verifies the server's IP SAN.
3. Grant only SELECT on the approved ordinary stored columns. Configure immutable `readonly=1`, `allow_ddl=0`, execution deadline at most 5 s, read cap at most 100,000 rows, result cap at most 1 MiB, memory cap at most 128 MiB, result rows capped at 4,096, and `throw` overflow modes for read, result and timeout. Keep the host/instance under the exclusive maintenance controller. Set per-column disclosure policies via the existing admin endpoints, scoped to resource, database, empty schema, table and column.
4. Under the exclusive lease, publish `active.json` atomically. The following illustrative IDs and table UUID must be replaced with the actual approved identities.

```json
{
  "TargetID": 42, "Environment": "Staging", "Address": "127.0.0.1:9440",
  "Database": "analytics", "User": "preview_reader", "CredentialRef": "CH_PREVIEW_RO",
  "Users": [17], "Tables": {
    "events": {"UUID": "c9990000-0000-4000-8000-000000000001", "Columns": ["id", "label"]}
  }
}
```

Only local `MergeTree` base tables and ordinary `UInt32`, `UInt64`, `Date`, `DateTime` (including a declared timezone), `String`, or `Nullable(String)` columns are admitted. `UInt64` values, including `count()`, travel as decimal strings; `Date` travels as `YYYY-MM-DD` and `DateTime` as an RFC 3339 UTC instant at second precision. Identifiers use ASCII letters, digits and underscores and start with a letter or underscore. The preview admits up to eight columns, validates UTF-8, rejects cells over 1 KiB and JSON replies over 64 KiB, and discards partial rows. There is no sorting guarantee. A terminal server response and a client disconnect carry different remote-state evidence. When the target's end state cannot be confirmed, history records `unknown`. Removing `active.json` under the exclusive lock closes admission. Leaving `CONTROLHUB_CH_PREVIEW_DIR` unset at startup closes the whole facility.

## Last seven days by UTC day

To allow counting all matching rows in an approved table, add the time column to both `Columns` and `DailyCountColumns` in that table's controller approval, under the exclusive maintenance lease. The time column must be `Date` or `DateTime` and have current `raw_copy_allowed` disclosure. Existing approvals opt into no aggregates. Catalog responses advertise eligible `dailyCountColumns` per table; the server rechecks them on every request, including after policy revocation.

POST `{"generation":"<catalog generation>","table":"events","dailyCountColumn":"observed_at"}` to the preview endpoint. This request accepts no preview column list, limit, predicate, SQL or client clock. The server filters and groups by the same approved column and returns seven ascending `day`/`count` rows, including zeros for empty days. For a timestamp, the interval starts at 00:00 UTC six calendar days ago and ends at the request's UTC second (inclusive); a date column includes today's date. One matching table row counts once. The normal read budgets, terminal-result checks and atomic evidence commit still apply. No pagination or export is introduced.

## Developer-authored SQL in the worksheet

To enable worksheet Run for an approved base table, add `"Worksheet": true` to that table in `active.json` under the controller's exclusive lease. Existing preview and `DailyCountColumns` approvals alone leave SQL Run closed. This permission includes counting table rows. The target catalog supplies `clickHouseGeneration` to the approved user or personal token. The ordinary `POST /query-targets/{id}/execute` rechecks the approval, generation, table identity, credential and disclosure policies. A personal-token execution uses the owner’s budget and records the machine principal.

In `/query`, select the target, expand an approved table in the object browser and type a query in the worksheet. For example, run `SELECT request_id FROM events WHERE request_id = 42 LIMIT 10`, edit the ID and run again. `SELECT request_id, count() AS hits FROM events GROUP BY request_id ORDER BY hits DESC LIMIT 5` uses the same editor and result grid. The query reads a single table in the fixed database. The `AfterShip/clickhouse-sql-parser` dialect AST supplies the structure; ControlHub binds only the single-table operations it can govern. Supported forms include explicit plain column names, column-to-literal comparisons (`=`, `==`, `!=`, `<>`, `<`, `<=`, `>`, `>=`), inclusive `BETWEEN`/`NOT BETWEEN`, `AND`/`OR` and parentheses, `count()`/`count(*)` with an optional alias, a single group column, ordering by a projected column or count, and an optional unsigned `LIMIT`. Up to 32 typed filter values can be bound in one attempt. For example, type `SELECT request_date, count() AS requests FROM http_log WHERE request_date >= '2026-11-13' AND request_date < '2026-11-20' GROUP BY request_date ORDER BY request_date` and edit either date to change the result. Date filters use ISO dates; timestamp filters use whole-second RFC 3339 instants. Unsigned integers remain exact through binding and result transport. End-of-statement semicolon is optional. Predicate values are typed Native parameters. Projection masks still apply; filtering, grouping and sorting on a source column require raw disclosure. Unsupported syntax receives a controlled refusal.

The smaller of the user's limit, `maxRows` and the 20-row platform budget governs delivery. Results preserve types and masks, suppress partial output on failure, and commit one history/audit pair before delivery. Evidence contains a literal-free digest; SQL text is not restorable. A worksheet request omits keys, database/schema overrides and machine credentials. Worksheet clients may send `pagination` when `availableActions.clickHousePaging` is true. Page numbers start at 1. A 5-row page over `ORDER BY request_id LIMIT 12` returns 5, 5 and 2 rows. Each page, including a previous-page read, reexecutes under the original approval generation and current column policies, then commits its own evidence. A page starting outside the permitted window returns `400 page_out_of_range`; page 1 of `LIMIT 0` returns an empty result. `hasNextPage` requires an observed extra row inside the window. At the end of a platform-limited window, `truncated` indicates the row budget was reached. Omit `pagination` to retain the single-response behavior. Use a unique `ORDER BY` for reproducible order on unchanged data; page reads have no shared snapshot. Team-shared ClickHouse saved queries remain outside this slice. The optional preview and fixed count remain available alongside the editor.

### Explain the worksheet statement

Click **Explain** on a worksheet-approved ClickHouse target. The backend checks the current approval generation, target binding, table UUID and every referenced column with Run's compiler. The worksheet plans the first-page window using its current row cap and page size. It sends only `EXPLAIN PLAN json=1, indexes=1` for the bounded SELECT. User-supplied EXPLAIN, ANALYZE and writes are refused. Explain uses the separate `query.explain` audit path and creates no execution history or result rows.

The card and text views show the engine's reported read, filter, aggregation and sort steps. On a MergeTree read, a pair such as **2 of 64 granules selected** describes the planner's PrimaryKey pruning stage. It measures neither actual rows read nor elapsed execution time. Absent, inconsistent or ambiguous counts are omitted. Unknown steps remain unknown; conditions, literals, key lists, free-form descriptions and raw plan JSON stay on the backend. In the accompanying 512-row synthetic fixture, adding a half-open date range changes the planned selection from 64/64 to 2/64; the counts for other tables depend on their data and index granularity.

### Export the current worksheet page

An approved worksheet user can use the shared result grid's **Export CSV** action after a successful Run. The browser serializes the column headers and the currently displayed page, using the disclosure and cell-truncation evidence delivered with that execution. Every column must be `raw_copy_allowed` with `copyAllowed=true`, and every cell must be complete. A single masked column disables export for the entire page. A clean page can be exported even when further pages exist. The download preserves the decimal digits of `UInt64` values and does not issue another query. Export uses the delivered page's policy snapshot; subsequent queries recheck live policy. Preview-only targets do not advertise the worksheet export action.

### Save a personal query

In **Saved sheets**, choose **Save current statement as personal**, enter a name and save. Loading it later returns to the editor on the same target. The current approval generation and the same statement and column checks as Run govern save and edit. Saving does not run the SQL. The SQL is stored verbatim by this explicit action in the existing personal saved-query store with create/update/delete audit events. Only the owner can list, edit or delete it. Listing and loading personal SQL do not grant access to results; every Run checks the target's current generation and column policies. Implicit execution-history retention and SQL restoration remain unchanged.

Parameterized personal queries use the same form. Enter this SQL and declare `start_date` and `end_date` as **String**.

```sql
SELECT request_date, count() AS requests
FROM http_log
WHERE request_date >= :start_date AND request_date < :end_date
GROUP BY request_date
ORDER BY request_date
```

Each `:name` must appear exactly once as a comparison value or `BETWEEN` bound in `WHERE`. Declare **String** for `String`, `Nullable(String)`, ISO `Date` or whole-second RFC 3339 `DateTime` columns. Declare **Integer** for unsigned integer columns. The browser accepts integers through `9007199254740991` and the API accepts JSON integers within the signed 64-bit range and the column's unsigned range. The backend uses the column's type to validate and bind each value over Native TLS.

Load the saved query, fill the two date values and click **Run**. Change the dates and run again to see how the result changes. The same grid pages through the selected range. Run and each page reread the owner's saved statement and recheck the approval generation and disclosure policy. Runtime values stay in memory and are excluded from saved SQL, execution history and audit. Explain is available for ordinary worksheet SQL with literal input.

## Verification

`go test -tags=integration -count=1 -v -run '^TestClickHousePreviewHTTP$' ./internal/integration` starts disposable MySQL and ClickHouse. Requires Docker, Python 3, and OpenSSL. It covers default-off behavior, binding, fresh users, maintenance exclusion, policy lookup, the Native driver over verified TLS, cancellation, budgets, masking, stale approvals and atomic audit. The fixture forcibly releases only its own containers and volume.

For the real Chromium path set `CONTROLHUB_CH_BROWSER_CHECKOUT` to the companion frontend checkout (with the prescribed Node version, `npm ci` and Playwright Chromium installed) and run the same command. The test starts the actual console/BFF on loopback, logs in through the UI and previews real rows. PostgreSQL rollout and persistent infrastructure are independent of these tests.
