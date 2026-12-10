# Config Module

Environment variable and .env file loading with sensible defaults.

## Files
| File | Responsibility |
|------|---------------|
| config.go | LoadDotEnv (.env loader), Load (reads env vars into Config), Config struct with HTTPAddress helper, ValidateJWTSecret (rejects blank/whitespace/short/placeholder signing secrets), parsePGHTTPEntries (strict release-gate parsing) |
| config_test.go | Config loading and signing-secret validation tests |

## Exports
- `LoadDotEnv() error` — loads .env (graceful if missing)
- `Load() (Config, error)` — reads APP_PORT, DATABASE_DSN, JWT_SECRET, CONTROLHUB_PG_HTTP_ENTRIES from environment; returns `ErrQueryExecutionTokenMaxAgeRejected` if the removed QUERY_EXECUTION_TOKEN_MAX_AGE env var is present (even if empty), and `ErrInvalidPGHTTPEntries` when the release gate holds any value outside the exact accepted set
- `Config` struct with `HTTPAddress()` method
- `ValidateJWTSecret(string) error` — rejects blank, whitespace-only, secrets shorter than 32 UTF-8 bytes, and known placeholders (change-me, changeme, secret, your-secret-key, override-secret, <generated-hex-value>); fixed error text never echoes the secret
- `ErrInvalidJWTSecret` — sentinel error returned by ValidateJWTSecret
- `ErrQueryExecutionTokenMaxAgeRejected` — sentinel error returned by Load when the removed QUERY_EXECUTION_TOKEN_MAX_AGE env var is supplied; the eight-hour freshness bound is a fixed backend contract (Issue #21)
- `ErrInvalidPGHTTPEntries` — sentinel error returned by Load when CONTROLHUB_PG_HTTP_ENTRIES is misspelled or uses a loose form; the production PostgreSQL HTTP gate fails closed at startup rather than guessing at a typo

## CONTROLHUB_REDIS_WORKSHEET_CONFIG

The Redis worksheet requires an absolute approval file path (single-target mode) or private directory of `*.json` approval files (multi-target mode, up to 32 targets) and `CONTROLHUB_ENVIRONMENT=nonproduction`. Unset leaves Redis execution closed. [Configuration](../../docs/redis-worksheet.md#enable-a-target)

## CONTROLHUB_MONGO_WORKSHEET_CONFIG

The MongoDB worksheet requires an absolute approval file path (single-target mode) or private directory of `*.json` approval files (multi-target mode, up to 32 targets) and `CONTROLHUB_ENVIRONMENT=nonproduction`. Unset leaves MongoDB execution closed. [Configuration](../../docs/mongo-worksheet.md#enable-a-target)

## CONTROLHUB_CH_PREVIEW_DIR

An absolute controller state directory (single-target directory or multi-target root directory containing up to 32 target subdirectories) enables ClickHouse preview and worksheet execution only alongside `CONTROLHUB_ENVIRONMENT=nonproduction`. Omitting the directory closes the capability. [Configuration and isolation requirements](../../docs/clickhouse-preview.md)

## Personal query access

`CONTROLHUB_PERSONAL_QUERY_TOKENS` accepts `on`, `off`, or an empty value. It defaults to off. Enabling it also requires `CONTROLHUB_ENVIRONMENT=nonproduction`. See the [owner budget and eligibility contract](../../docs/personal-query-access.md).

## CONTROLHUB_CATALOG_COLLECTOR_ID

A positive dedicated Machine Principal ID activates the staging service catalog route in a process with `CONTROLHUB_ENVIRONMENT=nonproduction`. Leaving it unset keeps the route disabled. [Setup](../../docs/git-service-catalog.md)

## CONTROLHUB_CONSOLE_DIR

Optional absolute path to a built static Console SPA `dist/` directory. When unset (and not built with `-tags console_embed`), `cmd/server` runs API-only. When Console hosting is active, `internal/consolebff` fails closed at startup unless `CONTROLHUB_BFF_SESSION_KEY` and `CONTROLHUB_BFF_CONSOLE_ORIGIN` satisfy the production BFF contract. See [ADR 2026-12-09](../../docs/decisions/2026-12-09-go-embedded-console-bff.md).

## CONTROLHUB_METRICS_ENABLED & CONTROLHUB_METRICS_TOKEN

`CONTROLHUB_METRICS_ENABLED` accepts `on`, `off`, or empty (default `off`, fail-closed). When `on`, `GET /metrics` exposes Prometheus text 0.0.4 metrics (`internal/metrics`). `CONTROLHUB_METRICS_TOKEN` is rejected if metrics are disabled and enforces constant-time `Authorization: Bearer <token>` checks when set.

## CONTROLHUB_DEPLOYMENT_INVESTIGATION

Enabling `on` requires `CONTROLHUB_ENVIRONMENT=nonproduction`. Unset and `off` disable receipt intake and investigation. [Deployment investigation](../../docs/deployment-investigation.md)

## CONTROLHUB_PG_LOCK_EVIDENCE

Enabling `on` requires `CONTROLHUB_ENVIRONMENT=nonproduction` and `CONTROLHUB_PG_HTTP_ENTRIES=on`. Unset and `off` disable collection and review. [PostgreSQL lock waits](../../docs/pg-lock-evidence.md)

## CONTROLHUB_PG_HTTP_ENTRIES

Deployment-time release gate for PostgreSQL HTTP execution. Exact-match
semantics (no trimming, no case folding):

| Value | Result |
|-------|--------|
| unset, empty, `off` | `Config.PGHTTPEntries=false` — default-closed production graph |
| `on` | `Config.PGHTTPEntries=true` — Build opens both PG construction-time capabilities |
| anything else (`true`, `1`, `ON`, padded variants, typos) | `ErrInvalidPGHTTPEntries` — startup fails before any listener opens |

The flag is consumed once at assembly (`serverboot.Build`); it is never an
HTTP/runtime switch, and it grants no connection any privilege — `enabled`,
`environment_policy`, and DSN binding still govern every request.

## Dependencies
- Upstream: `github.com/joho/godotenv`, `os`
- Downstream: `cmd/server`

## Update Rule
If config variables change, update this file and .env.example.
