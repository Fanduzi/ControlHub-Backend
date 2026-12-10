# Ops CLI Module

Explicit, operator-invoked database maintenance commands shared by `controlhub` (`cmd/server`) and `cmd/bootstrap-admin`.

## Files
| File | Responsibility |
|------|---------------|
| migrate.go | Strict `MigrateAction` parser (`up`, `status`, `down-one`), password-safe MySQL DSN normalization (`parseTime=true`), and non-global `goose.NewProvider` execution against embedded `migrations.FS` |
| bootstrap_admin.go | Operator-supplied `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` validation, Argon2id upsert with `authorization_version` rotation, and password-safe reporting |
| collect_health.go | Read-only TCP health collector (`controlhub collect health`) that discovers active `database_instance` CIs via env-var Machine Credential auth, dials host:port without SQL sessions/credentials, and reports canonical `healthy`/`warning`/`critical` observations |
| vault_rewrap.go | Vault master-key keyring resolution (`CONTROLHUB_CREDENTIAL_ENCRYPTION_*` / `JWT_SECRET`), atomic `query_credential_secrets` re-encryption with counts-only audit, and zero-secret reporting |
| audit_prune.go | Bounded chunked `audit_events` retention pruning (`--before-days` hard floor 7, `--batch-size` 1..10000, `--dry-run`) |
| opscli_test.go | Unit tests for strict subcommand parsing, password-safe DSN and credential errors, report redaction, vault rewrap, audit prune, and sqlmock seams |
| collect_health_test.go | Unit tests covering `controlhub collect health` flag validation, env-only bearer auth, pagination, loopback TCP probing, `--dry-run`, `--environment`, and failure paths |
| deploy_artifacts_test.go | Static verification of Helm chart metadata/templates, Prometheus alerting rules, Grafana dashboard metrics, and release workflow YAML |

## Invariants
- Migrations are **never** invoked automatically on server startup; `RunMigrate` runs only when an operator explicitly executes `controlhub migrate <up|status|down-one>`.
- `RunBootstrapAdmin` never invents default credentials and never echoes passwords, hashes, or raw DSNs in errors or reports.
- `RunCollectHealth` reads bearer tokens strictly from the environment variable named by `--token-env` (never a CLI flag), never opens SQL sessions or accesses DB credentials, and never echoes tokens in output or errors.

## Dependencies
- Upstream: `database/sql`, `github.com/go-sql-driver/mysql`, `github.com/pressly/goose/v3`, `internal/model`, `internal/service`
- Downstream: `cmd/server`, `cmd/bootstrap-admin`

## Update Rule
If supported `controlhub` operational subcommands or credential/migration invariants change, update this file and `cmd/server/README.md`.
