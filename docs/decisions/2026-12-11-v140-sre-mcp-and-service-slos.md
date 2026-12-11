# ADR: ControlHub v1.4.0 Wave 1 — Full-Stack SRE `controlhub-mcp` & BYOA Personal Postmortem Drafts + Service SLOs & Error Budget

- **Status:** Accepted
- **Date:** 2026-12-11
- **Issues:** `Fanduzi/ControlHub-Backend#364` (parent roadmap `#360`, v1.4.0 Wave 1)
- **Migration:** `migrations/00057_sre_mcp_drafts_and_service_slos.sql`
- **Related:** `docs/decisions/2026-12-11-v130-discovery-and-sre-dashboard.md`, `docs/decisions/2026-12-01-personal-tokens-act-for-their-owner.md`

## Context

ControlHub v1.3.x delivered governed incident management, blast radius analysis, change governance, maintenance/freeze windows, approval-pinned runbooks, auto-discovery audit projections, and the Company SRE Operations Dashboard. To let engineers bring their own local AI coding/SRE agents (`controlhub-mcp` and `agentbridge`) into incident triage while preserving zero-trust human-in-the-loop governance and adding honest, zero-fake Service SLOs & Error Budgets, Wave 1 locks five architectural decisions (`ADR-1`..`ADR-5`).

## Decisions

### ADR-1: Personal-Only SRE Scopes & Credential Scope Cap

- Add two strictly personal-only machine scopes in `internal/model/machine_principal.go`:
  - `ops:read` — read-only SRE operational views plus strictly side-effect-free `POST /runbooks/{id}/dry-run`.
  - `postmortem:draft` — private per-owner CRUD on `/incidents/{id}/postmortem-draft`.
- Both scopes return `IsPersonalOnlyMachineScope(scope) == true`: administrator service principals (`PersonalOwnerID == 0`) can never obtain or exercise either scope (`403 machine_scope_denied`).
- Defense-in-depth inside `MachinePrincipalService.Authenticate`: explicitly reject any personal token whose live owner role is `viewer` (`403 machine_scope_denied`), matching `CreateOwn` even if role rows were altered outside the normal flow.
- `migrations/00057` widens `machine_principal_credentials.chk_machine_principal_credentials_scopes` from `BETWEEN 1 AND 8` to `BETWEEN 1 AND 16` with a guarded `-- +goose Down` refusing rollback when any credential has `> 8` scopes.

### ADR-2: Fail-Closed Production MFA Enforcement & Budget Accounting for Personal SRE Reads

- Refactor `handleGetIncident` and `IncidentService.GetDetail(ctx, viewerUserID, id)` to resolve the acting human owner cleanly from either JWT (`actor.ID`) or personal machine token (`machine.PersonalOwnerID`) with zero HTTP 500s.
- Charge the owner's `PersonalQueryBudget` (1 call reserved, 0 rows settled; fail-closed `429 query_rate_limited` + `Retry-After: 1`, `502 query_backend_error` if unwired) on every personal-token SRE read, blast-radius analysis, and postmortem draft call.
- When a request authenticates via a personal machine token and `PolicyRequireMFAProdAccess && !OwnerMFAEnrolled`:
  - Single-entity SRE reads (`GET /incidents/{id}`, `GET /resources/{id}/blast-radius`, `GET /changes/{id}`, `GET /governance-windows/{id}`, `GET /runbooks/{id}`, `POST /runbooks/{id}/dry-run`, `GET /ops/slos/{id}`, `GET/PUT/DELETE /incidents/{id}/postmortem-draft`) enforce `service.RequireMFAForProductionTier` (treating `nil`/empty/global scope and any production-touching blast radius as production -> `403 mfa_enrollment_required`).
  - Multi-entity and aggregate SRE reads (`GET /incidents`, `GET /changes`, `GET /governance-windows`, `GET /runbooks`, `GET /ops/metrics/sre`, `GET /ops/metrics/sre/trends`, `GET /ops/discovery-runs`, `GET /ops/slos`) fail closed with `403 mfa_enrollment_required` unless explicitly scoped to a single verified non-production `environmentId` (zero leakage of production rows in list responses).
- Non-production SQL query execution boundaries (`personal_query_budget.go`) and `DeploymentRepository.IsDeploymentEnvironment` remain 100% untouched.

### ADR-3: Personal Postmortem Draft Air-Gap & Human-Only Promotion

- Persist private drafts in `incident_postmortem_drafts` with `UNIQUE KEY uk_postmortem_draft_incident_owner (incident_id, owner_user_id)`, bounding storage to one upserted draft per `(incident, operator)`.
- `GET/PUT/DELETE /incidents/{id}/postmortem-draft` strictly isolate access to `owner_user_id = callerUserID` after verifying live incident `AccessScope` (`404` on out-of-scope incidents) and personal prod-MFA. Writes performed with personal tokens record `actor_machine_principal_id` on both the draft row and atomic `audit_events` (`actor_user_id = NULL`, satisfying `chk_audit_events_at_most_one_actor`).
- `POST /incidents/{id}/postmortem-draft/promote` is mounted exclusively behind `requireUser` + `requireNonViewerActor` (never `requireUserOrPersonalCredential`). Inside a single `READ COMMITTED` transaction, it locks the in-scope incident and the human owner's unpromoted draft, enforces `RequireMFAForProductionTier`, copies fields into `incidents.postmortem_*`, marks the draft `promoted`, appends a timeline entry, and writes a strictly human-attributed audit event.
- `internal/mcpserver` exposes 14 read-only SRE and personal postmortem draft tools (28 total tools) and `internal/agentbridge` adds `ActionIncidentTriage` (`"incident_triage"`) and `ContextKindIncident` (`"incident"`) with a least-privilege allowlist containing zero approval, execution, incident-mutation, postmortem-promotion, or SQL execution tools.

### ADR-4: Replay-Safe Hourly Probe Rollup (`resource_health_probe_buckets`)

- Because `resource_health_observations` stores only the latest state per `(resource_id, observer)`, `migrations/00057` adds `resource_health_probe_buckets` (`PRIMARY KEY (resource_id, bucket_start)` UTC hour floor, `KEY idx_probe_buckets_start (bucket_start)`).
- Inside `ResourceRepository.UpsertHealthObservation`, a short `READ COMMITTED` transaction locks `(resource_id, observer)` (`FOR UPDATE`, handling concurrent first-insert races via `INSERT IGNORE` + re-lock) and increments the hourly bucket strictly when the observation is strictly newer (`incoming.ObservedAt > prev.ObservedAt` or first observation) and within `[now - 90d, now + 5m]`. Duplicate retries and out-of-order replays never inflate probe counts.
- `unknown` observations are tracked in `unknown_count` and excluded from the `good + bad` availability denominator so unprobed gaps never fabricate uptime or downtime.
- Bounded retention pruning (`DELETE ... LIMIT 5000` older than 120 days) runs in the outbox maintenance pruner (`internal/outbox/pruner.go`).

### ADR-5: Exact `service_slos` Bounds & Honest Zero-Fake Math

- `service_slos` binds strictly to non-archived `resource_type = 'service'` CIs under `AccessScope.ResourceSQLPredicate("r")` with closed `sli_kind` (`probe_availability`, `incident_availability`, `incident_mttr`, `change_failure_rate`), closed `window_days` (`7, 30, 90`), closed `severity_filter` (`p1_only`, `p1_p2`, `all`), `UNIQUE (resource_id, sli_kind, window_days)`, and exact `DECIMAL(10,4)` bounds preventing divide-by-zero (`0 < target_value < 100` for ratio SLIs; `0 < target_value <= 604800` for `incident_mttr`).
- All four SLI evaluators serialize `null` (with `dataStatus: "insufficient_data"`) whenever denominators are zero (or effective observation window `< 1h` for `incident_availability`), never fabricating `100%` or `0%`:
  - `probe_availability`: computes window attainment, remaining error budget (allowing negative overspend), and `1h`/`6h` burn rates.
  - `incident_availability`: clamps and merges overlapping incident intervals before summing downtime so concurrent incidents never exceed 100% downtime.
  - `incident_mttr`: computes exact median (P50), P95, and within-target attainment percentage, leaving burn rates `null`.
  - `change_failure_rate`: reuses the exact deduplicated `DISTINCT change_requests.id` failure query (`status IN ('failed','rolled_back')`, `linked_incident_id IS NOT NULL`, or `incident_links(link_type='change')`).
- `POST/PATCH/DELETE /ops/slos*` are strictly human non-viewer operations enforcing `AccessScope`, active `service` target validation, `RequireMFAForProductionTier` on production services, and atomic `slo.created`/`slo.updated`/`slo.deleted` audit records.

## Consequences

- BYOA agents connected through `controlhub-mcp` and `agentbridge` can triage production incidents, inspect blast radius, run safe runbook dry-runs, inspect Service SLO burn rates, and draft private postmortems without gaining any unilateral write, approval, execution, or production SQL capability.
- Guarded rollback in `migrations/00057` prevents accidental loss of multi-scope credentials, postmortem drafts, SLO definitions, or probe history while remaining cleanly reversible when empty.
