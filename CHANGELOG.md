# Changelog

All notable changes to ControlHub Backend are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.0.0] - 2026-12-10

### Added
- **Zero-Lockout TOTP MFA Recovery Codes** (#330): Added `user_mfa_recovery_codes` (migration `00050`), HMAC-SHA256 hashed one-time recovery codes (8 generated on `/me/mfa/totp/verify` and rotated on `POST /me/mfa/totp/recovery-codes/regenerate` with `Cache-Control: no-store`), `recoveryCodesRemaining` reporting on `GET /me/mfa/totp`, mutually exclusive `totpCode` / `recoveryCode` login verification on `POST /auth/login` and the Console BFF, and admin `POST /admin/users/{id}/reset-mfa` (with `403 self_action_forbidden`).
- **Break-Glass MFA Rescue & Preflight Diagnostics CLIs** (#330):
  - `controlhub reset-mfa --email=<email>` (or `RESET_MFA_EMAIL`): single-transaction break-glass CLI clearing `user_mfa_totp` and `user_mfa_recovery_codes`, incrementing `authorization_version` to revoke sessions, and recording an attributed `user.mfa_reset` audit event with zero secret leakage.
  - `controlhub doctor [--json]`: strictly read-only 7-point preflight self-check (`jwt_secret`, `database`, `schema`, `credential_vault`, `console_bff`, `ha_readiness`, `workbook_engines`) with zero secret output.
- **Multi-Replica Shared Login Rate Limiter** (#330): Added `auth_login_rate_limits` (migration `00050`) and MySQL-backed `LoginRateLimitRepository` so failed login attempts and `429 login_rate_limited` (`Retry-After`) lockouts enforce consistently across horizontal ControlHub replicas while hashing account keys (never storing raw emails).
- **OCI Helm Chart Publishing & Provenance Attestation** (#331): Updated `.github/workflows/release.yml` with `azure/setup-helm@v5` (`v3.17.3`) to lint, package (`controlhub-<version>.tgz`), checksum (`SHA256SUMS.txt`), push to `oci://ghcr.io/fanduzi/charts/controlhub`, and emit SLSA Build Provenance attestations (`actions/attest@v4`) for both the `.tgz` release asset and the GHCR OCI chart digest.
- **Real-MySQL Cross-Version Upgrade & Rollback Gate** (#331): Added `TestCrossVersionUpgrade_V080_To_V090_To_V100_AndRollback` verifying zero-data-loss schema upgrades across `00048 -> 00049 -> 00050`, `controlhub doctor` `schema`/`ha_readiness` verification, clean `50 -> 49` rollback, and re-upgrade.
- **GA Compatibility & Operations Runbook** (#331): Added [docs/upgrading.md](docs/upgrading.md) covering `v1.x` SemVer/OpenAPI/migration compatibility guarantees, zero-downtime `v0.8.0 -> v0.9.0 -> v1.0.0` upgrades, and emergency recovery (`reset-mfa`, `vault rewrap`, `audit prune`); bumped OpenAPI, Helm chart, agent bridge, and webhook user-agent versions to `1.0.0`.

### Changed
- **Node 24-Native Zero-Warning GitHub Actions CI** (#331): Upgraded `.github/workflows/backend-ci.yml` and `.github/workflows/release.yml` to Node 24-native action majors (`actions/checkout@v7`, `actions/setup-go@v7`, `actions/setup-node@v7`, `actions/upload-artifact@v7`, `docker/setup-buildx-action@v4`, `docker/login-action@v4`, `docker/build-push-action@v7`, `azure/setup-helm@v5`).
- **Backend Service Hotspot Decomposition** (#331): Split `internal/service/clickhouse_preview.go` (into `clickhouse_preview.go` + `clickhouse_preview_loader.go`) and `internal/service/active_query_registry.go` (into `active_query_registry.go` + `active_query_leases.go`) under 800 lines per file with zero behavior change.

## [0.9.0] - 2026-12-10

### Added
- **Built-In Read-Only Health Collector CLI (`controlhub collect health`)**: Discovers active `database_instance` CIs via Machine Credential Bearer token read exclusively from an environment variable (`--token-env`, default `CONTROLHUB_COLLECTOR_TOKEN`), resolves `host`/`port` profiles, runs bounded concurrent read-only TCP dial probes (`--timeout`, `--concurrency`, `--environment`, `--dry-run`) without opening SQL sessions or touching database credentials, classifies reachability into canonical `healthy` / `warning` / `critical` statuses, and reports observations via `POST /resources/{id}/health-observations`.
- **Kubernetes Helm Health Collector CronJob**: Added `charts/controlhub/templates/collector-cronjob.yaml` and `healthCollector` values (default `enabled: false`, `schedule: "*/5 * * * *"`, `concurrencyPolicy: Forbid`) using the hardened non-root read-only scratch image with Secret-injected `CONTROLHUB_COLLECTOR_TOKEN`; bumped chart `version` and `appVersion` to `0.9.0`.
- **Verifiable Supply-Chain Releases (`.github/workflows/release.yml`)**:
  - Generates an SPDX JSON SBOM (`anchore/sbom-action@v0`, `controlhub_<tag>.spdx.json`) included in `SHA256SUMS.txt` and attached to GitHub Releases.
  - Emits GitHub Artifact Attestations (`actions/attest@v4`) for SLSA Build Provenance and SPDX SBOM on binary release tarballs and multi-arch GHCR container images.
  - Signs pushed multi-arch GHCR image digests with keyless Sigstore Cosign (`sigstore/cosign-installer@v4`).
  - Documented `gh attestation verify` and `cosign verify` commands in `docs/deployment-production.md` and `README.md`.
- **Documentation & Operations**: Added root `CHANGELOG.md` and the `#147` human-gated [PostgreSQL Production Rollout Runbook](docs/production-rollout-pg.md).

## [0.8.0] - 2026-12-10

### Added
- **Dynamic Managed Target Credential Vault** (#312, #317): AES-256-GCM encrypted target credential storage (`query_credential_secrets`, migration `00047`) with key-ID versioning (`CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID`, `CONTROLHUB_CREDENTIAL_ENCRYPTION_LEGACY_KEYS`), zero-restart rotation, immediate target connection pool eviction, and transparent fallback to `CONTROLHUB_QUERY_CREDENTIAL_<REF>` environment variables.
- **Enterprise RBAC, OIDC Sync, Webhook Delivery Log & Deployment Pack** (#313, #319):
  - Read-only `viewer` RBAC role (migration `00048`).
  - Opt-in OIDC IdP group-to-role sync (`CONTROLHUB_OIDC_GROUPS_CLAIM`, `CONTROLHUB_OIDC_ADMIN_GROUPS`, `CONTROLHUB_OIDC_EDITOR_GROUPS`, `CONTROLHUB_OIDC_VIEWER_GROUPS`) with last-active-admin protection.
  - Persistent outbound webhook delivery log with 1-click replay (`/admin/webhooks/{id}/deliveries/{deliveryId}/replay`) and Slack, Feishu, and DingTalk payload templates.
  - Production Kubernetes Helm chart (`charts/controlhub/`) and Prometheus alerting rules + Grafana dashboard (`deploy/observability/`).
- **Multi-Engine Query Workbench Depth** (#314, #318):
  - Redis typed reads (`LRANGE`, bounded `HSCAN`/`SSCAN`, `ZRANGE`) and redacted `SLOWLOG GET`.
  - Opt-in remote TLS ClickHouse support plus `IN`, `IS NULL`, and bounded aggregates (`sum`, `avg`, `min`, `max`, `uniqExact`).
  - Opt-in MongoDB bounded `aggregate` pipelines.

### Fixed
- Aligned Docker Compose healthcheck command path with the `FROM scratch` binary (`/controlhub`) (#311).
- Isolated Redis typed-read subtest from browser rate-limit throttle state (#320).

## [0.7.0] - 2026-12-10

### Added
- **Governed Outbound Webhooks** (#310): AES-256-GCM encrypted webhook signing secrets (migration `00046`), dial-time SSRF protection, HMAC-SHA256 request signing, and bounded async delivery dispatcher (`internal/webhook`).
- **Controlled Audit Log Export** (#309): Admin-only `GET /audit-events/export` supporting CSV and JSON with formula-injection neutralization and mandatory self-audit.
- **OIDC / SSO Login & Production Deployment Guide** (#308): Pure-Go OIDC Authorization Code + PKCE (`S256`) + JWKS (`RS256`/`ES256`) login in the Go Console BFF (`internal/oidc`), `controlhub healthcheck` CLI for `FROM scratch` containers, and `docs/deployment-production.md`.

## [0.6.0] - 2026-12-09

### Added
- **Team User Management & Self-Service Security** (#303): Admin endpoints (`/admin/users`, `/admin/users/{id}`, `/admin/users/{id}/revoke-sessions`) with last-active-admin and self-action safeguards, plus fresh-session self-service endpoints (`/me/password`, `/me/sessions/revoke-all`).
- **Readiness Probe & Prometheus Metrics** (#303): `GET /readyz` verifying live MySQL connectivity and applied `goose_db_version` against the embedded migration head, and opt-in authenticated `GET /metrics` (`CONTROLHUB_METRICS_ENABLED=on`, `CONTROLHUB_METRICS_TOKEN`, `internal/metrics`).

## [0.5.0] - 2026-12-09

### Added
- **Embedded Operations CLI** (#301): Explicit operator subcommands (`controlhub migrate up|status|down-one`, `controlhub bootstrap-admin`, `controlhub version`) using embedded `migrations.FS` (`internal/opscli`) with zero auto-migration on server startup.
- **Self-Hosted Quickstart & Multi-Tool Release Pipeline** (#301, #302): `docker-compose.yml` + `.env.compose.example` quickstart and automated GitHub Releases / multi-arch GHCR builds bundling `controlhub`, `controlhub-mcp`, and `controlhub-agent-bridge`.

## [0.4.0] - 2026-12-09

### Added
- **Single-Binary Embedded Console BFF** (#297, #298): Go-native Console BFF (`internal/consolebff`) and `go:embed` static SPA asset hosting (`internal/consoleassets` via `-tags console_embed`), removing Node.js from production deployments.
- **Single-Binary `FROM scratch` Packaging** (#299, #300): Hardened non-root `FROM scratch` Dockerfile (`65532:65532`) and GitHub Actions release workflow.

### Changed
- **97% Idle RSS Reduction** (#299): Switched PostgreSQL parser WASM compilation to shared-memory `wazero` with lazy prewarm (prewarmed only when `CONTROLHUB_PG_HTTP_ENTRIES=on`).

## [0.3.0] - 2026-12-09

### Changed
- **Control-Plane Performance** (#283, #287): Added `/overview/summary`, batch credential status endpoint, concurrent schema catalog search, and HTTP gzip compression.
- **Data-Plane Performance** (#288): Added DDL-safe PostgreSQL plan cache, disclosure schema cache, PostgreSQL query pipelining, and Redis/MongoDB connection pool reuse.
- **Lock-Free RCU Read Model & Audit Group Commit** (#289, #290, #291): Added `control_plane_epoch` (migration `00045`), lock-free RCU control-plane read model with live durable user/credential verification, synchronous audit group committer, and bounded Argon2id verification concurrency semaphore.

## [0.2.0] - 2026-12-08

### Added
- **Service Investigations & Team Evidence Handoffs** (#240–#248): Pinned deployment receipt intake (`deployments:write`), bounded Prometheus latency and error-rate rollups, team-shared investigation runs, and governed query execution citations (migrations `00038`–`00042`).
- **Full-Stack MCP Server (`controlhub-mcp`)** (#255): Extracted hardened shared `internal/mcpserver` core, added full-stack 14-tool `controlhub-mcp` stdio server, expanded personal machine token scopes, and tightened Explain provenance verification.
- **Local BYOA Agent Bridge (`controlhub-agent-bridge`)** (#256, #257, #260, #261): Zero-trust loopback-only daemon connecting the Console to local Codex app-server and ACP v1 stdio agent runtimes without hosting LLMs on `cmd/server`.
- **Active Query Monitoring, Kill Query & Temporary Access Approvals** (#265, #266): `/query-executions/active`, `/query-executions/active/{activeId}/kill`, and `/query-access-requests` approval workflow (migration `00043`).

### Changed
- **Hardening & Pool Reuse** (#274, #275, #279, #280): Added bounded shared `TargetPoolCache`, schema singleflight, transactional governance audits, and backend package decomposition.

## [0.1.0] - 2026-12-03

### Added
- **Governed CMDB & Topology**: Typed CI inventory (8 resource types), directed relations (7 relation types) and bounded topology graphs, typed profile projections, operational health observations with manual overrides, named personal/shared inventory views, atomic CSV/JSON ingestion preview/confirm, and opaque `chmp_` Machine Credentials.
- **Read-Only Query Workbench**: Governed read-only SQL execution, Explain, schema inspection, column-level disclosure policies, saved statement templates, execution history/audit, and personal MCP (`controlhub-query-mcp`) across MySQL, TiDB, PostgreSQL (behind `CONTROLHUB_PG_HTTP_ENTRIES`), ClickHouse preview, Redis worksheet, and MongoDB worksheet.
- **Non-Production Operational Evidence**: Staging Git service catalog collector (`controlhub-catalog-sync`), non-production PostgreSQL lock-wait evidence sampling (migration `00037`), and deployment investigation (migrations `0001`–`00037`).

[1.0.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.9.0...v1.0.0
[0.9.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/Fanduzi/ControlHub-Backend/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/Fanduzi/ControlHub-Backend/releases/tag/v0.1.0
