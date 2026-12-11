# Server Bootstrap Module

The single dependency-injection seam that builds the production
`api.Dependencies` graph from repositories and services.

## Files

| File | Responsibility |
|------|---------------|
| serverboot.go | `Build(db, cfg)` — the exact production wiring (moved out of `cmd/server`), including one shared bounded `TargetPoolCache` wired across MySQL/TiDB, PostgreSQL, ClickHouse, Redis, and MongoDB query/explain/schema services, one shared lock-free RCU `readmodel.Store` with write-through epoch sync, one synchronous `AuditGroupCommitter`, a shared 1024-entry `QuerySchemaCache`, PG-gated `pgsql.Prewarm(4)` warm-up (only when `cfg.PGHTTPEntries` is enabled), plus `Parts` (exposing `Close()` for graceful shutdown and test-only assembly gates) and `RealClock` |
| serverboot_kms.go | Constructs the unified `*credvault.Keyring` from local env keys and optional external Envelope KMS configuration (`vault_transit`, `aws_kms`, `http_kms`) |
| serverboot_metrics.go | Builds the zero-DB-scrape Prometheus `*metrics.Registry` and wires all `v1.2–v1.5` operational service, KMS keyring, discovery, escalation, and outbox telemetry observers |
| serverboot_ops.go | Assembles SRE operations, alerting, incidents, escalations, governance windows, changes, runbooks, IM callbacks, CI webhooks, and durable outbox worker subsystems |

## Contract

`Build` wires the Redis worksheet (single-file or multi-target directory, up to 32 targets) and its admin credential setup when `RedisWorksheetPath` is configured. Redis uses the ordinary Run and target discovery routes. [Configuration](../../docs/redis-worksheet.md#enable-a-target)

`Build` wires the MongoDB worksheet (single-file or multi-target directory, up to 32 targets) and its admin credential setup when `MongoWorksheetPath` is configured. MongoDB uses the ordinary Run and target discovery routes. [Configuration](../../docs/mongo-worksheet.md#enable-a-target)

`Build` gives personal discovery the same approved Redis, MongoDB and ClickHouse projections the user surfaces use, so a token sees only its owner's approved names.

`Build` connects the personal table metadata reader and personal Explain (`QueryExplainService.WithPersonalExplain`) to the shared disclosure repository (`ApprovedPersonalObjects` + `InsertPersonalMetadataAudit`) and per-owner query budget. Personal-token authentication and the PostgreSQL connection gate govern their use.

`Build` wires the staging Git service catalog route when `CatalogCollectorID` is configured. The non-production configuration and the dedicated machine credential govern admission. [Setup](../../docs/git-service-catalog.md)

`Build` wires deployment intake and investigation when `DeploymentInvestigation` (`CONTROLHUB_DEPLOYMENT_INVESTIGATION`) is enabled by the non-production configuration, attaching the shared per-owner query budget via `DeploymentService.WithPersonalQueryBudget` for personal-token investigation routes. [Setup](../../docs/deployment-investigation.md)

`Build` enables PostgreSQL lock-wait sampling and owner-scoped review when `PGLockEvidence` and `PGHTTPEntries` are set by the non-production configuration. [Setup](../../docs/pg-lock-evidence.md)

The ClickHouse gate also wires personal saved-query validation to the same controller used by Run.

`Build` wires Native ClickHouse worksheet Explain alongside the preview and its credential provisioning only when the explicit non-production configuration is present. [Controller and binding contract](../../docs/clickhouse-preview.md)

`Build` wires `QueryAccessRequestService` backed by `QueryAccessRequestRepository` for both `cmd/server` and `cmd/e2e-pg-server`, mounting the six `/query-access-requests` routes and active-grant projection on `GET /query-targets`.

`Build` wires `AlertIntegrationService` (backed by `credKeyring` for HMAC secret encryption), `AlertIntakeService` (with shared MySQL rate-limit buckets), `IncidentService` (with topology and cross-tier deployment receipt correlation), `OncallService`, `EscalationPolicyService`, `BlastRadiusService`, `ProbeConfigService`, `EscalationTicker` (started when `db != nil`), and `outbox.Worker` (started only when both `db` and `WebhookDispatcher` are non-nil). `Parts.Close()` shuts down `EscalationTicker` strictly BEFORE `OutboxWorker`, `WebhookDispatcher`, and DB.

- `Build` returns the production graph **default-closed**: the PostgreSQL
  HTTP entries (`WithPGHTTPEntries`), PostgreSQL Explain (`WithPGExplain`), and
  the connections[] read model (`WithConnectionLister`) are construction-time
  capabilities left off.
- `CONTROLHUB_PG_HTTP_ENTRIES=on` (parsed into `Config.PGHTTPEntries` by
  `internal/config`, exact-match, fail-closed) opens **all three** capabilities
  in a single `Build` branch — one flag flips them atomically, so no
  deployment can reach a half-enabled state. The flag never widens
  per-connection authorization (`enabled`/`environment_policy`/DSN binding
  still govern every request) and cannot be changed at runtime or by HTTP.
- `cmd/server` calls `Build` and discards `Parts` — the production binary
  can open the PG HTTP routes only through that deployment flag.
- `cmd/e2e-pg-server` (test-only) calls the same `Build`, then flips the two
  construction-time gates on the returned concrete services. Any behavior
  change to the governed surface belongs in `Build` exactly once so the
  fixture can never silently diverge from production.
- When `Config.PGHTTPEntries` is enabled, `Build` performs `pgsql.Prewarm(4)`
  warm-up (shared-memory wazero WASM compile + worker pool priming +
  `debug.FreeOSMemory()`) so no governed PG attempt loses its frozen statement
  budget to cold compilation; default-closed builds leave PG WASM compilation
  lazy so startup stays fast and idle RSS minimal.

## Feature Rollback

Function rollback for PostgreSQL HTTP execution is a deployment change, not a
database change: set `CONTROLHUB_PG_HTTP_ENTRIES` back to `off` (or unset)
and restart the service under the normal deployment procedure — the gate is a
construction-time assembly decision, so it only re-closes when the process is
rebuilt and restarted. Rollback MUST NOT be performed via Goose Down: the
00029–00032 migrations and their Down guards stay applied, and no schema,
claim, execution, or audit rows are deleted by closing the gate. Requests in
flight during rollback are not guaranteed to have completed; they converge
under the existing contracts — attempt deadline, `statement_timeout`,
server-initiated cancel, and claim-derived `running`/`unknown` reads. A
structural schema downgrade is a separate high-risk change requiring its own
assessment and authorization.

Dependency flow: `serverboot` → `api`, `service`, `outbox`, `webhook`, `repository/mysql`,
`readmodel`, `config`, `pgsql`. Nothing imports `serverboot` except `cmd/*` entry points.
