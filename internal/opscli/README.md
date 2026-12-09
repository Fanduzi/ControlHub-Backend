# Ops CLI Module

Explicit, operator-invoked database maintenance commands shared by `controlhub` (`cmd/server`) and `cmd/bootstrap-admin`.

## Files
| File | Responsibility |
|------|---------------|
| migrate.go | Strict `MigrateAction` parser (`up`, `status`, `down-one`), password-safe MySQL DSN normalization (`parseTime=true`), and non-global `goose.NewProvider` execution against embedded `migrations.FS` |
| bootstrap_admin.go | Operator-supplied `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` validation, Argon2id upsert with `authorization_version` rotation, and password-safe reporting |
| opscli_test.go | Unit tests for strict subcommand parsing, password-safe DSN and credential errors, report redaction, and sqlmock migration/bootstrap seams |

## Invariants
- Migrations are **never** invoked automatically on server startup; `RunMigrate` runs only when an operator explicitly executes `controlhub migrate <up|status|down-one>`.
- `RunBootstrapAdmin` never invents default credentials and never echoes passwords, hashes, or raw DSNs in errors or reports.

## Dependencies
- Upstream: `database/sql`, `github.com/go-sql-driver/mysql`, `github.com/pressly/goose/v3`, `internal/service`
- Downstream: `cmd/server`, `cmd/bootstrap-admin`

## Update Rule
If supported `controlhub` operational subcommands or credential/migration invariants change, update this file and `cmd/server/README.md`.
