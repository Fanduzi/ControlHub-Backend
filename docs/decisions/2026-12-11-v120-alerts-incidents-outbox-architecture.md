# ADR: ControlHub v1.2.0 Alerts, CMDB-Correlated Incidents & Durable Outbox Architecture

- **Date:** 2026-12-11
- **Status:** Accepted
- **Scope:** Wave 1 (`Fanduzi/ControlHub-Backend#345`), forward-compatible with Wave 2 (`#346`) and v1.3.0

## Context

ControlHub v1.2.0 Phase 2 introduces unified inbound alert intake (`alertmanager`, `grafana`, `cloudmonitor`, `generic`), deterministic CMDB correlation, scoped incident command & silences, and a multi-replica durable event outbox (`ops_event_outbox`). A pre-flight architecture and security review against `v1.1.0` (`678291e6`) identified three design boundaries requiring explicit product decisions plus 24 Wave 1 P0 invariants and v1.3.0 schema lock-ins.

## Locked Decisions

### ADR-1: Production Deployment Receipts (`service_deployments`)

- **Decision:** Unlock `POST /admin/service-deployments` and `DeploymentRepository` reads across **all** canonical `environments.tier` values (`production`, `staging`, `development`, `test`), while keeping `service_investigation_runs` non-production-only (`00039`).
- **Rationale:** Correlating recent 24-hour deployments against an active incident is most valuable on production P1/P2 outages. Previously `nonProductionDeploymentEnvironment` rejected production receipts, leaving production incidents with empty deployment evidence.
- **Guardrails:** Recording receipts continues to require a fresh administrator session or a service Machine Credential with `deployments:write` (personal tokens remain rejected with `403 machine_scope_denied`), validates that the target CI is a non-archived `service` matching the stated `environmentId`, and writes an atomic `service.deployment.completed` audit event.

### ADR-2: Denormalized Scope Columns & Uncorrelated-Incident Visibility

- **Decision:** Denormalize immutable `scope_environment_id` and `scope_owner_id` onto both `incidents` and `alerts` at creation (copied from the correlated resource, or else from the integration's `default_environment_id` and `default_team_id -> teams.owner_id`). Repository SQL filters `incidents`, `alerts`, and `alert_silences` using `AccessScope.ResourceSQLPredicate` on `(scope_environment_id, scope_owner_id)` **OR** active non-archived membership in `owning_team_id` / `team_id`.
- **Rationale:** Relying on live joins to `resources` would retroactively change incident visibility if a CI moves owners/environments, and omitting `owning_team_id` would hide uncorrelated team incidents from the team on call. Conversely, falling back to global visibility for uncorrelated rows would leak across scoped teams.
- **Guardrails:**
  - Uncorrelated rows with `scope_environment_id IS NULL`, `scope_owner_id IS NULL`, and `owning_team_id IS NULL` are strictly hidden from scoped users (fail-closed; visible only to `admin` and `global` operators).
  - Out-of-scope IDs on `GET /incidents/{id}`, transitions, notes, postmortem, investigation linking, and silence expiration always return `404` (never `403`).
  - Ingest runs without an operator `AccessScope`; therefore ingest persists **only IDs** (never pre-rendered JSON snapshots of CI names, owners, topology, or deployments). `GET /incidents/{id}` re-evaluates the viewer's live `AccessScope` for the correlated CI, 1-hop topology, 24-hour deployment receipts, and linked `shared` investigations, returning `{id, restricted: true}` stubs for out-of-scope references.

### ADR-3: Team-Scoped Governance Webhook Routing

- **Decision:** Add nullable `team_id BIGINT UNSIGNED NULL` (`FK teams(id) ON DELETE RESTRICT`) to `governance_webhooks` and expose optional `teamId` on `/admin/webhooks` CRUD and OpenAPI.
- **Rationale:** Adding `incident.*` to the closed webhook allowlist without team scoping would broadcast every team's incidents (including restricted environments) into every subscribed Slack/Feishu/DingTalk/WeCom channel.
- **Guardrails:**
  - `team_id IS NULL` denotes an admin-explicit global webhook.
  - `team_id IS NOT NULL` restricts delivery strictly to events associated with that `team_id`.
  - For `incident.*` outbox events with a non-null `team_id`, delivery routes strictly to active subscribed webhooks with `webhook.team_id = event.team_id OR webhook.team_id IS NULL`. Uncorrelated events (`event.team_id IS NULL`) route exclusively to global (`webhook.team_id IS NULL`) webhooks.

## Key Security, Concurrency & Forward-Compatibility Invariants

1. **Inbound Intake Auth (`POST /api/v1/alert-webhooks/{integrationKey}`):** Mounted outside operator JWT `verifyBearer`. Keys are server-generated 256-bit `CHAR(43) ascii_bin`; secrets are 256-bit `chai_`-prefixed random values stored as `BINARY(32)` SHA-256 (plus AAD-bound AES-256-GCM ciphertext when HMAC is enabled). Missing/disabled/wrong-secret/invalid-HMAC requests all return uniform `401 unauthorized` after constant-time comparison against a dummy 32-byte digest. Failed-auth (`ip+key`) and authenticated (`integration_id`) traffic are throttled via shared MySQL `alert_ingest_rate_limits`.
2. **Anti-Spoofing & DoS Bounding:** Requests reject `Content-Encoding: gzip` (`415`), bound body to `256 KiB` (`413`), cap batches at `100` alerts (`413`), cap labels (`64`), validate `generatorURL`/`runbook_url` to `https?://` only, constrain CI correlation to the integration's `allowed_environment_id`/`allowed_owner_id`, ignore developer-controlled `team` labels in favor of `resources.owner_id -> teams.owner_id` / `default_team_id`, cap priority by `max_priority`, batch CMDB lookups per request, enforce partial-unique generated columns (`active_key`, `open_group_key`) under `READ COMMITTED`, and cap new incidents at `20/min` per integration (routing overflow to a storm incident).
3. **Durable HA Outbox:** Uses a single indexed `claimable_at DATETIME(6)` column with `FOR UPDATE SKIP LOCKED`, increments `attempts` at claim time, enforces random fencing `lease_token` on completion using DB `NOW(6)`, tracks per-target state in `ops_event_deliveries(outbox_id, webhook_id)` with deterministic `X-ControlHub-Delivery-Id = hex(sha256(event_uuid || webhook_id))`, marks stale events `superseded` on send-time incident re-check, treats WeCom `45009`/`wecom_rate_limited` as retryable, serializes strictly allowlisted incident summaries, and stops before `WebhookDispatcher` on shutdown.
4. **v1.3.0 Lock-Ins in Migration `00053`:** `suppression_kind` + `suppressed_by_id` + single `PagingGate.Decide` seam (`alert_silences.kind` ready for `change_freeze` / `maintenance_window` with `approved_by_user_id`), `rule_key VARBINARY(64)` on `alerts` and `incidents`, and generic `incident_links(incident_id, link_type, target_id, target_version)` (`investigation` now; `runbook`/`change`/`deployment` in v1.3.0). Guarded `Down` refuses rollback while incident or alert evidence rows exist.
