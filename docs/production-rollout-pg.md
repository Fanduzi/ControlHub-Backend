# PostgreSQL Production Rollout Runbook (#147)

This operator runbook governs human-gated enablement of the PostgreSQL read-only Query Workbench (`CONTROLHUB_PG_HTTP_ENTRIES=on`) in production.

## 1. Scope & Safety Contract

- `CONTROLHUB_PG_HTTP_ENTRIES` is a **construction-time deployment gate** evaluated once in `internal/serverboot.Build`. It cannot be toggled via HTTP or at runtime.
- Accepted values are **exact-match only** (no trimming, no case folding):
  - unset, empty, or `off`: default-closed; PostgreSQL execution, Explain, and `connections[]` remain disabled.
  - `on`: atomically enables all three PostgreSQL surfaces (`WithPGHTTPEntries`, `WithPGExplain`, `WithConnectionLister`) and runs one-time startup WASM warm-up (`pgsql.Prewarm(4)`) so governed statements never spend their execution budget on cold compilation.
  - any other value (`true`, `1`, `ON`, whitespace): startup fails closed with `ErrInvalidPGHTTPEntries` before binding any listener.
- Opening the gate **grants no target access by itself**. Every PostgreSQL connection still requires explicit metadata (`enabled: true`, `environmentPolicy`, `defaultSchema`), a bound DSN whose host/port matches the CI profile, read-only AST guarding, and column disclosure policy enforcement.
- `CONTROLHUB_PG_LOCK_EVIDENCE=on` is permitted in production mode when `CONTROLHUB_PG_HTTP_ENTRIES=on` ([ADR 2026-12-10](decisions/2026-12-10-company-ops-platform-architecture.md)), while runtime guards restrict lock-wait sampling exclusively to eligible non-production (`dev`/`staging`) targets; operators running strictly production-only fleets may keep it unset/`off`.

## 2. Pre-Flight Prerequisites

Complete every prerequisite before enabling `CONTROLHUB_PG_HTTP_ENTRIES=on`:

1. **Back up the ControlHub metadata MySQL database** (consistent snapshot or logical dump).
2. **Verify explicit schema migrations** (ControlHub never auto-migrates on boot):
   ```bash
   controlhub migrate status
   controlhub migrate up
   ```
   Confirm migrations `00029`–`00032` (PostgreSQL composite connection metadata, claim collation, and timeout columns) and `00047` (`query_credential_secrets` Managed Vault) are applied, and `GET /readyz` returns `200 ready` with matching `schemaVersion` and `expectedSchemaVersion`.
3. **Provision a dedicated least-privilege PostgreSQL read-only role** on each target database:
   - Grant only `CONNECT` on the approved database, `USAGE` on approved schemas, and `SELECT` on approved tables/views (no `SUPERUSER`, `CREATEDB`, `CREATEROLE`, or write privileges).
   - Enforce read-only session defaults and TLS on the role/DSN:
     ```sql
     ALTER ROLE controlhub_ro SET default_transaction_read_only = on;
     ALTER ROLE controlhub_ro SET statement_timeout = '5000ms';
     ```
   - Use TLS (`sslmode=verify-full` or `sslmode=require`) in the target DSN.
4. **Configure Managed Credential Vault** (recommended over static env vars):
   - Set `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY` (32-byte base64 AES-256-GCM key via `openssl rand -base64 32`) and optional `CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID` in your runtime Secret.
   - Store the target PostgreSQL DSN in the encrypted vault (plaintext DSN is never returned or audited):
     ```bash
     curl -sS -X PUT "https://controlhub.example.com/admin/query-credential-secrets/PG_PROD_ORDERS_RO" \
       -H "Authorization: Bearer ${ADMIN_TOKEN}" \
       -H "Content-Type: application/json" \
       -d '{"dsn":"postgres://controlhub_ro:<password>@pg-orders.internal:5432/orders?sslmode=verify-full"}'
     ```
   - Alternatively, supply `CONTROLHUB_QUERY_CREDENTIAL_PG_PROD_ORDERS_RO` in the deployment Secret.
5. **Bind target metadata in disabled state first (`enabled: false`)**:
   ```bash
   curl -sS -X PUT "https://controlhub.example.com/query-targets/${TARGET_ID}/credential?database=orders" \
     -H "Authorization: Bearer ${ADMIN_TOKEN}" \
     -H "Content-Type: application/json" \
     -d '{
       "credentialRef": "PG_PROD_ORDERS_RO",
       "enabled": false,
       "environmentPolicy": "all_environments",
       "confirmAllEnvironments": true,
       "defaultSchema": "public"
     }'
   ```
6. **Review column disclosure policies** (`GET /query-disclosure-policies`) and register masking/denial rules for any sensitive tables or columns on the target PostgreSQL database before enabling execution.

## 3. Canary Enablement (`CONTROLHUB_PG_HTTP_ENTRIES=on`)

Roll out to a canary replica or single-node staging/production slice before full fleet rollout. Note that `pgsql.Prewarm(4)` compiles the shared-memory WASM parser once at boot (allow a few extra seconds on startup and verify container memory headroom against your pod limits).

### Docker Compose

Add `CONTROLHUB_PG_HTTP_ENTRIES: "on"` to the `controlhub` service environment in `docker-compose.yml` (or export via `.env.compose` and pass through) and recreate the container:

```bash
docker compose --env-file .env.compose up -d controlhub
docker compose --env-file .env.compose exec controlhub /controlhub healthcheck
```

### Kubernetes (Helm)

Enable via Helm values on the canary release first, then roll out the primary release once live checks pass:

```bash
helm upgrade --install controlhub ./charts/controlhub \
  --namespace controlhub \
  --reuse-values \
  --set env.CONTROLHUB_PG_HTTP_ENTRIES=on
kubectl -n controlhub rollout status deployment/controlhub
```

## 4. Live Verification Checklist

Run each verification step in order before announcing production availability:

- [ ] **Readiness**: `GET /readyz` returns `200` with `status: "ready"` and zero startup errors in pod logs.
- [ ] **Connectivity & host/port binding test** (while connection is still `enabled: false`):
  ```bash
  curl -sS -X POST "https://controlhub.example.com/query-targets/${TARGET_ID}/credential/test?database=orders" \
    -H "Authorization: Bearer ${ADMIN_TOKEN}"
  ```
  Confirm the response reports a successful read-only probe and matching CI host/port binding.
- [ ] **Enable one low-risk canary connection**: update the binding above with `"enabled": true`.
- [ ] **Target discovery**: `GET /query-targets` lists the PostgreSQL target with `connections[]` containing the `orders` entry at `runtimeStatus: "secret_resolved"`.
- [ ] **Governed read-only SELECT**: run `SELECT 1 AS ok` against `(targetId, database=orders)` in the Query Workbench and confirm a `200` result.
- [ ] **Governed EXPLAIN**: run Explain on a simple `SELECT` against an approved table and confirm a normalized plan is returned without executing writes.
- [ ] **Write/DDL fail-closed guard**: submit a mutating statement (e.g., `CREATE TEMP TABLE t(x int)` or `DELETE FROM ...`) and verify ControlHub rejects it before sending SQL to PostgreSQL.
- [ ] **Disclosure masking & audit evidence**: query a policy-protected column and confirm masking/denial applies; verify the execution appears in `GET /query-targets/${TARGET_ID}/executions` and `GET /audit-events`.

## 5. Metrics & Alert Watchpoints

Monitor `/metrics` and the alerts in `deploy/observability/prometheus-alerts.yaml` for at least 30 minutes after canary enablement:

| Watchpoint | Metric / Alert | Action Threshold |
| --- | --- | --- |
| HTTP 5xx ratio | `controlhub_http_requests_total{status_class="5xx"}` (`ControlHubHigh5xxErrorRate`) | Any sustained > 1% spike on `/query-targets/*` |
| HTTP P95 latency | `controlhub_http_request_duration_seconds_bucket` (`ControlHubHighP95Latency`) | P95 > 1.5s for 5m |
| Control-plane DB pool | `controlhub_db_open_connections`, `controlhub_db_wait_count_total` (`ControlHubDBPoolSaturation`) | Open connections >= 22 with wait counts increasing |
| Evidence persistence | `controlhub_query_evidence_persistence_failures_total` (`ControlHubQueryEvidencePersistenceFailures`) | Any non-zero increment (> 0) — **immediate rollback** |
| Auth audit persistence | `controlhub_auth_audit_persistence_failures_total` (`ControlHubAuthAuditPersistenceFailures`) | Any non-zero increment (> 0) — **immediate rollback** |
| Container RSS / OOMKills | Kubernetes pod memory usage vs `resources.limits.memory` | RSS > 80% of limit after `pgsql.Prewarm(4)` |

## 6. Instant Fail-Closed Rollback Procedure

Feature rollback is a **configuration/application change, never a database downgrade**:

### Option A: Isolate a Single PostgreSQL Connection (No Restart)

Immediately disable one target database while keeping other targets untouched:

```bash
curl -sS -X PUT "https://controlhub.example.com/query-targets/${TARGET_ID}/credential?database=orders" \
  -H "Authorization: Bearer ${ADMIN_TOKEN}" \
  -H "Content-Type: application/json" \
  -d '{
    "credentialRef": "PG_PROD_ORDERS_RO",
    "enabled": false,
    "environmentPolicy": "all_environments",
    "confirmAllEnvironments": true,
    "defaultSchema": "public"
  }'
```

### Option B: Close the Global PostgreSQL Release Gate

Set `CONTROLHUB_PG_HTTP_ENTRIES=off` (or remove it) and restart/roll out ControlHub:

- **Docker Compose**: set `CONTROLHUB_PG_HTTP_ENTRIES=off` and run `docker compose --env-file .env.compose up -d controlhub`.
- **Kubernetes (Helm)**:
  ```bash
  helm upgrade --install controlhub ./charts/controlhub \
    --namespace controlhub \
    --reuse-values \
    --set env.CONTROLHUB_PG_HTTP_ENTRIES=off
  kubectl -n controlhub rollout status deployment/controlhub
  ```

### Rollback Invariants & Verification

- **DO NOT run `controlhub migrate down-one` or Goose Down.** Migrations `00029`–`00032` stay applied; closing `CONTROLHUB_PG_HTTP_ENTRIES` deletes zero schema, claim, execution history, or audit rows.
- Verify post-rollback state:
  1. `GET /readyz` returns `200 ready`.
  2. `GET /query-targets` omits `connections[]` for PostgreSQL targets.
  3. Any `POST /query-targets/{id}/execute` or `/explain` against a PostgreSQL target fails closed.
