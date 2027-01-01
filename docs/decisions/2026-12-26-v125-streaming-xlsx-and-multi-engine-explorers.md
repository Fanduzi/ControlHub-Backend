# ADR: Zero-Dependency Streaming OOXML `.xlsx` Exports & Authority-Exact Multi-Engine Object Explorers (`v1.25.0`–`v1.25.2`)

- **Status:** Accepted
- **Date:** 2026-12-26
- **Scope:** ControlHub Backend (`v1.25.0`, `v1.25.1`, `v1.25.2`)

## Context

Operators requested native Excel (`.xlsx`) outputs from governed Data Export tickets alongside rich interactive object explorers for Redis, MongoDB, and ClickHouse inside the Query Workbench. Adding third-party spreadsheet libraries would bloat the `< 16 MiB` single binary and widen supply-chain risk, while naïve multi-engine metadata browsing (such as `SCAN *`, unfiltered `listIndexes`, or unverified `system.parts` reads) can leak unapproved key spaces, hidden PII field names, or masked partition values.

## Decisions

1. **Zero-Dependency Streaming OOXML `.xlsx` Inside 12 MiB Vault-Sealed ZIPs (`internal/service/data_export_xlsx.go`, `migrations/00077`)**:
   - `xlsxStreamWriter` streams minimal valid OOXML workbooks (`[Content_Types].xml`, `_rels/.rels`, `xl/workbook.xml`, `xl/_rels/workbook.xml.rels`, `xl/styles.xml`, `xl/worksheets/sheet1.xml`) directly into the existing deterministic 12 MiB Vault-sealed ZIP export pipeline using only Go stdlib `archive/zip` and `encoding/xml`, with `2s`-truncated UTC timestamps and inline strings (`t="inlineStr"`)—avoiding a shared-strings table so memory stays bounded.
   - **Formula & XML Safety**: The writer never emits `<f>` formula elements and strips illegal XML 1.0 control characters (`sanitizeXML10String`) **before** applying `NeutralizeCSVFormula` so leading NUL/control bytes (e.g. `\x00=HYPERLINK(...)`) cannot smuggle spreadsheet formulas. Cells exceeding Excel's `32,767` UTF-16 code-unit limit fail closed with `ErrDataExportTooLarge` rather than silently truncating.
   - **Lossless 64-Bit Integer & NULL Semantics**: SQL `NULL` omits the `<c>` element (true empty Excel cell). Numeric `<c t="n">` cells are emitted **only** for non-masked finite plain decimals with at most `15` significant digits and no leading zeros (except `"0"` / `"0.xxx"`), keeping `> 15`-digit 64-bit integer IDs (such as Snowflake IDs) and leading-zero codes lossless as `inlineStr`.

2. **Authority-Exact Redis Prefix Tree & Per-Leaf Command Scoping (`internal/service/redis_key_search.go`)**:
   - `GET /query-targets/{id}/redis/keys?mode=tree` never executes `SCAN *` outside approved `searchPrefixes`: requests above approved scope return scope-safe virtual folders synthesized strictly from the caller's approved prefixes (`synthesizeRedisVirtualFolders`).
   - Within an approved prefix, stateless continuation cursors (`<scanCursor>` or `<scanCursor>:<skipOffset>`, `skipOffset <= 512`) partition scanned keys into folders and leaves enriched with clean-socket pipelined `TYPE`/`TTL` metadata that degrades gracefully on `-NOPERM` without ever reading values. `annotateRedisTreeLeaves` (`v1.25.2`) attaches optional `allowedCommands` and deterministic `defaultHashField` (preferring the lexicographically smallest `raw_copy_allowed` field) strictly from the caller's resolved `redisApproval` under `additionalProperties: false`.

3. **MongoDB Redacted Index & Collection Explorer (`internal/service/mongo_collections.go`)**:
   - `GET /query-targets/{id}/mongo/collections` enumerates only approved collections and scalar fields, setting `filterable` strictly per `parseMongoFilter` (flat single-segment `raw_copy_allowed` fields) and preserving ordered `bson.D` index key specifications.
   - `filterMongoIndexes` omits any index whose key fields (other than `_id`) **or** `partialFilterExpression` reference an unapproved field or unsupported operator (`$expr`, `$where`, `$jsonSchema`), exposing only `hiddenUnapprovedIndexCount` so unapproved field names never leak through index definitions. Both `listIndexes` and `collStats` degrade cleanly on MongoDB Code `13` (`Unauthorized`).

4. **ClickHouse UUID-Verified Schema & `max_result_rows`-Clamped Partition Explorer (`internal/service/clickhouse_explorer.go`)**:
   - `GET /query-targets/{id}/clickhouse/schema` and `/partitions` re-verify `system.tables.uuid` equality and `engine == 'MergeTree'` on every request (`403 query_result_disclosure_blocked` on table swap/drift) and sanitize `sorting_key`/`partition_key`/`primary_key` expressions against approved columns.
   - Active `system.parts` summaries are suppressed (`partitionsAvailable: false`) whenever `partition_key` references unapproved or non-`raw_copy_allowed` columns (and `minTime`/`maxTime` are withheld if any hidden or masked temporal column exists). Queries clamp `LIMIT` strictly below the server's `max_result_rows` ceiling and degrade cleanly on ClickHouse error `497` (`ACCESS_DENIED`).

## Consequences

- Governed `.xlsx` exports and rich Redis/MongoDB/ClickHouse object explorers ship with **zero** new Go dependencies, strict memory bounds, and identical fail-closed disclosure guarantees across all 6 engines.
- Migration `00077_data_export_xlsx_format.sql` (`76 -> 77`) widens only `chk_data_exp_format` with zero seed rows and guarded rollback `guard_v125_down`.
