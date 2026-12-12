# Ops CLI Module

Explicit, operator-invoked database maintenance commands shared by `controlhub` (`cmd/server`) and `cmd/bootstrap-admin`.

## Files
| File | Responsibility |
|------|---------------|
| init_config.go | Pure-Go deployment initializer (`controlhub init`) generating CSPRNG `0600` `.env`/`controlhub.env`, `prometheus-metrics.token`, and `controlhub.service` (`--mode compose\|systemd\|env`) with strict origin validation, refuse-overwrite unless `--force`, and zero secret stdout/stderr printing |
| init_config_test.go | Unit tests verifying `controlhub init` passes `config.Load()` and `consolebff.LoadConfig()` in production mode, enforces `0600` file perms, refuses overwrite without `--force`, leaks zero secrets, and rejects invalid `--console-origin` values |
| compose_systemd_artifacts_test.go | Static validation of `deploy/compose/` (Compose hardening, zero hardcoded secrets, `v1.5.1` tags, Prometheus/Alertmanager/Grafana provisioning, `prometheus-rules.yml` parity with `prometheus-alerts.yaml`) and `deploy/systemd/controlhub.service` parity with `RenderSystemdUnit()` |
| migrate.go | Strict `MigrateAction` parser (`up`, `status`, `down-one`), password-safe MySQL DSN normalization (`parseTime=true`), and non-global `goose.NewProvider` execution against embedded `migrations.FS` |
| bootstrap_admin.go | Operator-supplied `BOOTSTRAP_ADMIN_EMAIL` / `BOOTSTRAP_ADMIN_PASSWORD` validation, Argon2id upsert with `authorization_version` rotation, and password-safe reporting |
| reset_mfa.go | Rescue CLI (`controlhub reset-mfa`) that deletes `user_mfa_totp` and `user_mfa_recovery_codes`, bumps `users.authorization_version`, and emits a secret-free `user.mfa_reset` audit event inside one transaction |
| security_policy.go | Break-glass CLI (`controlhub security-policy reset`) that atomically resets all three `security_policies` MFA enforcement flags to `0` and writes a CLI-attributed `security_policy.updated` audit event |
| doctor.go | Strictly read-only 9-point preflight self-check CLI (`controlhub doctor [--json]`) verifying `JWT_SECRET`, database connectivity, embedded migration head, credential vault legacy seal state, Console BFF config, HA readiness, workbook engines (file + DB-managed counts), graduated runtime capabilities, and `security_policy` anti-lockout status without leaking secrets |
| doctor_test.go | Unit tests for `checkDoctorWorkbookEngines` and `checkDoctorRuntimeCapabilities` proving production-graduated flags, collector principal checks, private-webhook fail-closed guard, and zero secret/path leakage |
| collect_health.go | Multi-protocol read-only health collector CLI (`controlhub collect health`) discovering `database_instance`, `database_proxy`, `domain_name`, and `resource_probe_configs`-enabled CIs via env-var Machine Credential auth and reporting canonical `healthy`/`warning`/`critical` observations (`--allow-cidrs`, `--dry-run`, `--environment`) |
| collect_health_probe.go | Separate hardened probe HTTP client (no bearer token, `Proxy: nil`, no redirects, 4 KiB discarded body), per-host concurrency guard, CMDB-profile-only target host resolution (never `service.repositoryUrl`), and TCP/HTTP/HTTPS/DNS/TLS (14d/3d cert expiry) probers |
| collect_health_ssrf.go | Dial-time `net.Dialer.Control` SSRF policy allowing RFC1918 while unconditionally denying loopback, link-local (`169.254.0.0/16`, `fe80::/10`), AWS IPv6 IMDS (`fd00:ec2::254`), Alibaba Cloud metadata (`100.100.100.200`), unspecified/multicast IPs, and cloud metadata hostnames |
| vault_rewrap.go | Vault master-key keyring resolution (`CONTROLHUB_CREDENTIAL_ENCRYPTION_*` / `JWT_SECRET`), atomic `query_credential_secrets` re-encryption with counts-only audit, and zero-secret reporting |
| audit_prune.go | Bounded chunked `audit_events` retention pruning (`--before-days` hard floor 7, `--batch-size` 1..10000, `--dry-run`) |
| outbox_prune.go | Bounded chunked pruning of aged terminal `ops_event_outbox` rows (`delivered`, `superseded`, `dead_letter`) and their child `ops_event_deliveries` rows while preserving `RESTRICT` FKs (`controlhub outbox prune`) |
| opscli_test.go | Unit tests for strict subcommand parsing, password-safe DSN and credential errors, report redaction, vault rewrap, audit prune, and sqlmock seams |
| collect_health_test.go | Unit tests covering `controlhub collect health` flag validation, env-only bearer auth, pagination, loopback TCP probing, `--dry-run`, `--environment`, and failure paths |
| collect_health_probe_test.go | Unit tests proving dial-time SSRF blocking (including `100.100.100.200` and `fd00:ec2::254`), zero bearer-token leakage, redirect refusal, `service.repositoryUrl` non-probing, DNS NXDOMAIN handling, and TLS 14d/3d cert expiry thresholds |
| deploy_artifacts_test.go | Static verification of Helm chart metadata/templates, Prometheus alerting rules, Grafana dashboard metrics, and release workflow YAML |

## Invariants
- Migrations are **never** invoked automatically on server startup; `RunMigrate` runs only when an operator explicitly executes `controlhub migrate <up|status|down-one>`.
- `RunBootstrapAdmin` never invents default credentials and never echoes passwords, hashes, or raw DSNs in errors or reports.
- `RunCollectHealth` reads bearer tokens strictly from the environment variable named by `--token-env` (never a CLI flag), never opens SQL sessions or accesses DB credentials, and never echoes tokens in output or errors.
- `RunDoctor` is strictly read-only (never mutates the database or runs migrations) and never echoes raw DSNs, passwords, JWT secrets, vault keys, BFF keys, or CA PEMs.
- `RunInit` writes generated secret files atomically with `0600` permissions, refuses to overwrite existing files unless `--force` is passed explicitly, and never echoes generated secret values to stdout, stderr, or errors.
- `RunResetMFA` executes atomically in a single transaction, increments `authorization_version` to revoke all active sessions immediately, and never echoes secrets or recovery codes.

## Dependencies
- Upstream: `database/sql`, `github.com/go-sql-driver/mysql`, `github.com/pressly/goose/v3`, `internal/model`, `internal/service`
- Downstream: `cmd/server`, `cmd/bootstrap-admin`

## Update Rule
If supported `controlhub` operational subcommands or credential/migration invariants change, update this file and `cmd/server/README.md`.
