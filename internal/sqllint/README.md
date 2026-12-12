# SQL Change Linter Module (`internal/sqllint`)

Pure-Go deterministic SQL change linter and read-only `EXPLAIN` candidate extractor for MySQL/TiDB and PostgreSQL change requests (ADR-1 / `v1.7.0`).

## Files

| File | Responsibility |
|---|---|
| `types.go` | Closed rule catalog, severities, bounds, `Lint(engine, sql)` pipeline, deduplication, and deterministic risk aggregation |
| `lexer.go` | Quote-, comment-, dollar-quote-, and MySQL executable-comment (`/*!...*/`) aware statement splitter and tokenizer |
| `tautology.go` | Three-valued Boolean constant folder (`tvTrue`/`tvFalse`/`tvUnknown`) for MySQL and PostgreSQL `WHERE` predicates |
| `mysql.go` | Vitess `sqlparser`-based MySQL/TiDB AST analyzer, referenced table extractor, and safe single-table `SELECT 1` candidate builder |
| `pg.go` | `wasilibs/go-pgquery` + `pg_query_go/v6` PostgreSQL AST analyzer, referenced table extractor, and deparsed `SELECT 1` candidate builder |
| `fallback.go` | Fail-closed comment-stripped token scanner invoked when vendor DDL/RCE/malformed syntax fails AST parsing |
| `sqllint_test.go` | Comprehensive unit tests covering every rule code, MySQL executable comment unpacking, PG dollar-quoting, and Boolean non-false-positives |

## Contracts

- Reuses already-pinned `vitess.io/vitess/go/vt/sqlparser` and `github.com/wasilibs/go-pgquery` (via `pgsql.EnsureInitialized()`) with zero new Go dependencies.
- Never executes SQL or connects to any database.
- Bounds input to `<= 64 KiB` (`MaxSQLPrecheckBytes`), `<= 50` statements (`MaxSQLPrecheckStatements`), and `<= 64` findings (`MaxSQLPrecheckFindings`) while computing overall `riskLevel` and `hasCriticalFindings` across all findings prior to truncation.
