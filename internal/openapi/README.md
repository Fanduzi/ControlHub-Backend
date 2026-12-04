# OpenAPI Module

Embeds and validates the OpenAPI contract served by the API documentation route.

## Files
| File | Responsibility |
|------|---------------|
| openapi.yaml | Source OpenAPI contract for user and opaque machine security, query workspace GET/PUT, server-computed history restore eligibility, owner-only successful execution statements, scoped machine reads/reserved collector empty-preview/terminal-confirm and health routes/ordinary governed execution, truthful evidence and audit actor projections, bounded read-only per-principal collector presence, admin lifecycle, resource-list search filters, named inventory views, bulk mutation and strict ingestion preview/confirmation, governed typed-profile identity, health observations, topology workspace reads, relationship-rule discovery, audit pagination/search/environment filtering and field diffs, metrics, the wired MySQL/TiDB keyed clientExecutionId claim contract on all three governed result routes, PostgreSQL composite connection identity / claim / cancellation contract fields (migration 00029; fail-closed until wired), and controlled errors, POST /auth/login's `login_rate_limited` 429 + `Retry-After`, and the `hash_join`/`merge_join` Explain node operations |
| audit_environment_contract_test.go | Audit environment-filter parameter contract regression test |
| embed.go | Embeds the YAML for serving and tests |
| openapi_test.go | Validates schema, nullable audit actor projections, bounded key/key:value resource label filters, bounded read-only collector presence, reachable empty collector preview and conditional terminal-confirm multipart metadata, bulk mutation, topology, pagination, executions, and the closed controlled-error enum |
| machine_principal_contract_test.go | Validates machine security, closed read/query/collector scopes, truthful execution/audit actors, sibling-route mapping, admin routes, codes, and response-only one-time-secret schemas |
| operator_access_boundary_test.go | Proves every protected operation documents the status codes its operatoraccess class requires |
| openapi_schema_helpers_test.go | Shared schema/parameter shape assertion helpers |
| query_workspace_statement_contract_test.go | Workspace/statement routes and schemas, controlled codes, execution-list non-disclosure, and required boolean restore eligibility contract |

## Exports
- `YAML` - embedded OpenAPI specification bytes

## Contracts

- ClickHouse personal saved-query writes and executions require `clickHouseGeneration`. Personal statements accept string and integer declarations for authorized `WHERE` values. Every Run and page binds submitted values and checks current policy. Shared scope is refused.

- ClickHouse Explain accepts the current worksheet generation and returns normalized v1 plan nodes. `primaryKeyGranules` is optional and scoped to a MergeTree primary-key index stage.

- `availableActions.export` also applies to approved ClickHouse worksheets; its whole-page CSV rules use the public columns, rows and aligned `cellTruncated` evidence.
- A ClickHouse target may advertise `clickHousePaging`. Worksheet Run then accepts the shared page request, returns the requested page size and navigation flags, and enforces the overall 20-row bound.
- Approved non-production Redis targets advertise Run and configured `redis_key` object names to the approved user. `/execute` supports a single bounded `GET` or `HGET` on approved keys and hash fields, and `TYPE`/`TTL` on separately approved `metadataKeys` (canonical decimal TTL text: nonnegative seconds, `-1` no expiry, `-2` missing). It delivers the shared result only after evidence commit. [Redis worksheet](../../docs/redis-worksheet.md)
- `GET /query-targets/{id}/redis/keys` searches key names inside a separately approved non-production prefix. This fresh-User read uses the worksheet's Redis timeout and limiter, reports truncated coverage and writes a schema audit.
- `POST /query-targets/{id}/credential/test`: a fresh administrator runs an explicit probe of one saved MySQL or PostgreSQL connection in development or staging. The body is empty, with one PostgreSQL database selector when applicable. A fixed status reports the outcome and is audited. The probe does not execute worksheet SQL or change target readiness.
- Approved non-production MongoDB targets advertise Run and configured `mongo_collection`/`mongo_field` object names to the approved user. `/execute` supports one index-gated `db.<collection>.find(...)` with separately approved scalar leaf projections and optional snapshot pagination. A non-index plan is `400 query_index_required` and a refused Run is `429 query_rate_limited`. [MongoDB worksheet](../../docs/mongo-worksheet.md)
- The ordinary execute request supports a user-only ClickHouse worksheet grammar bound to the target's `clickHouseGeneration`; accepted AST shapes (including grouped date-range predicates) and limits are in the [worksheet guide](../../docs/clickhouse-preview.md#developer-authored-sql-in-the-worksheet).
- `POST /query-targets/{id}/clickhouse-preview` accepts either a bounded projection or a `dailyCountColumn`. A count request uses a reauthorized date column and returns seven UTC days with exact decimal-string counts.
- The ClickHouse preview catalog returns an opaque generation and approved columns. Preview requires that generation and a bounded projection and releases a masked matrix after evidence commit. [Configuration](../../docs/clickhouse-preview.md)
- `GET /query-schema-search`: fresh User catalog search over eligible non-production MySQL, TiDB and HTTP-enabled PostgreSQL. Returns table/column identifiers, explicit skips and an incomplete-coverage indicator. Limits are 20 targets, 24 connections and 100 matches per request. It preserves the current environment filter, rechecks the schema credential before using a cache entry, and audits each checked target without the search term or returned names.
- `GET /resources`: free-text `q` across CI identity fields (excluding owner and labels), exact `ownerId`, and repeatable bounded `label=key` presence or `label=key:value` exact filters combined with AND.
- `/inventory/views`: authenticated personal/shared named inventory view CRUD; shared mutations are admin-only and personal mutations are owner-only.
- `/resources/bulk-mutations/preview` and `/resources/bulk-mutations/confirm`: admin-only reviewed bulk mutation contract with per-CI diffs/errors and fingerprint conflict protection.
- `machineCredential`: independent opaque Bearer scheme; the closed route matrix grants inventory, relation/topology, query-target discovery, audit, shared-only Named View reads, reserved `inventory:ingest`/`health:write`/`deployments:write` collector/release routes, and ordinary governed execution. Personally owned `governed-select` credentials can also use the table metadata route below.
- `GET /query-targets/{id}/redis/keys` and `GET /query-targets/{id}/clickhouse-preview` accept a personally owned `governed-select` token. Metadata reads use the owner's budget, report exhaustion as 429, and record the machine actor. Redis, MongoDB and ClickHouse Runs apply the same ownership and accounting rules.
- `PersonalTargetPage.items[]` may name the approved Redis keys, MongoDB collections/fields, ClickHouse generation, and Mongo paging of the token owner. Names are flattened with `parent` and never include unapproved identifiers.
- `GET /query-targets/{id}/disclosure-catalog` is an administrator-only preview of the saved non-production MySQL database or PostgreSQL default schema before policies exist. Reads are bounded and audited.
- `GET /query-targets/{id}/personal-table-schema`: only personally owned governed-select credentials. Returns default-scope, raw-copy-approved table/column metadata and bounded comments. The approved directory is paged, and each admitted read has an owner budget charge and standalone machine audit.
- A personal SQL query can return `429 query_rate_limited` at admission or at delivery after a window change. A delivery refusal retains successful execution history and audit, settles zero delivered rows, and returns no row data.
- Query history honors `X-ControlHub-Execution-Id-Format: lossless` by returning a decimal string when a terminal execution ID exceeds JavaScript's exact integer range. Legacy readers retain numeric IDs and claim entries retain null IDs.
- `POST /admin/service-deployments` records one completed deployment for an eligible service CI in a stated non-production environment under a fresh administrator session or a service `deployments:write` Machine Credential (personal credentials are rejected). A matching event replay returns the same receipt.
- `GET /resources/{id}/service-investigation` includes optional `errorRate` alongside `latency` when `CONTROLHUB_INVESTIGATION_PROMETHEUS_ERROR_METRIC` is configured; `GET /investigations`, `GET /investigations/{runId}`, and `POST /investigations/{runId}/rerun` support personal and team-shared investigation runs with owner-only redaction of private execution IDs and lock evidence, while `/me/investigations*` stays strictly owner-only.
- `GET /resources/{id}/deployment-investigation` returns current same-environment dependent services and bounded deployment receipts up to the supplied symptom time. [Deployment investigation](../../docs/deployment-investigation.md)
- `GET /me/query-executions/{executionId}/lock-evidence` reads one owned PostgreSQL execution's optional captured Lock wait. A fresh human session or an active personally owned governed-select credential uses the same result. Foreign execution IDs resolve to the same 404 as unavailable evidence. [PostgreSQL lock waits](../../docs/pg-lock-evidence.md)
- `GET /me/ai-query-executions` lists up to 20 owner-scoped terminal records. `executionId` selects one exact ID and `beforeId` continues a page. Both use decimal strings.
- `/me/machine-principals` lists `ownerInvalidated` for personal principals whose captured authorization no longer matches their owner. Explicit credential revocation timestamps remain separate.
- `/me/machine-principals` is the personal self-service surface: the caller owns the principal, only `governed-select` is grantable, and revocation is limited to the caller's own credentials (foreign ids resolve to 404). Administrator service principals stay on `/admin/machine-principals` with a null `ownerUserId`.
- Machine credentials returned by issuance and listing always include `lastUsedAt` and `revokedAt` as a date-time or JSON `null`. Issuance also includes `rotatedFromCredentialId` as an integer or JSON `null`. The explicit null branch is shared by both response schemas.
- Machine credential plaintext appears only in `MachineCredentialIssue` create/rotate responses; admin list lifecycle metadata includes only credential ID and created/expires/revoked/last-used timestamps, never lookup IDs or other auth material.
- Query execution history and audit schemas expose the machine principal identity independently from user identity; they never expose the authenticating credential ID or secret.
- Saved-statement create/update request schemas carry optional `database`/`schema` connection-context fields (required for PostgreSQL targets, absent for legacy MySQL/TiDB statements); the persisted statement body stays original user SQL and never stores compiled or value-bound text.
- `GET /query-targets/{id}/saved-statements` accepts optional `?database=` composite connection scope (G1): supplied selects only that (target, database) connection's statements, absent resolves to the legacy empty identity; disabled connections stay listable — no runtime eligibility check on reads.
- `GET /query-targets/{id}/executions` (T10-C) returns a mixed `items` list: `kind` discriminates `execution` (real terminal row, real id) from `claim` (unlinked occupancy entry — `id` is null, `clientExecutionId`/`claimedAt` identify it, `status` is the view-only `running`/`unknown` derivation, never a stored status). `remoteState` is terminal evidence only. Filters `database` and `clientExecutionId` are single-valued — repeated or empty values are 400. Cursors are v2 (`{v:2,t,k,r,q}`) keyed by kind+stable ref and bound to a query-context hash covering target, filters, page size, and typed actor scope; v1 cursors are rejected.
- `POST /query-targets/{id}/execute`, `/query-targets/{id}/saved-statements/{statementId}/execute`, and `/query-targets/{id}/related-records` accept an optional verbatim `clientExecutionId` (MySQL/TiDB keyed claim, T10): a non-empty key occupies one `(target,key)` slot — an identical-request replay is `409 execution_already_exists`, a same-key different request is `409 client_execution_id_conflict`, and a same-key capability-only change is still the identical replay because capabilities and the key are never digest inputs (a re-execution needs a new key); absent or empty stays the legacy keyless attempt with no claim occupancy.
- `GET/PUT /query-workspace` is the User-only singular aggregate contract; history `canRestore` is server-computed for the authenticated User's own successful row with available private SQL; `GET /query-targets/{id}/executions/{executionId}/statement` remains fresh-User owner-only and never widens execution-list or audit schemas.
- `GET /ops/auth-audit-metrics` response schema: fixed admin-only shape with exactly `authAuditPersistenceFailures` and `authAuditSuppressedRejections` counters; carries no identity, request, or credential material
- `GET /ops/query-evidence-metrics` response schema (Issue #34): fixed admin-only shape with exactly `queryEvidencePersistenceFailures`; carries no identity, target, statement, value, credential, DSN, request, or raw error material
- `POST /admin/service-catalog/git-scans` records one bounded staging catalog attempt for the configured `inventory:catalog-sync` principal. Exact retries replay the terminal status. `GET /resources/{id}` includes the last applied declaration and the latest attempt as `gitServiceCatalog` on the linked service.
- `POST /admin/ingestions/preview` and `/confirm` use strict multipart `format` (`csv` or `json`) plus one bounded `file`; a verified `inventory:ingest` machine may preview an empty JSON array or header-only CSV for its canonical fingerprint, then confirm it with required `collectorScanId` and terminal `collectorScanResult`; admin User previews remain non-empty and collector metadata is forbidden on User confirmation.
- `ErrorResponse.error`: closed Controlled Error Code enum (Issue #53). Adding a code is a contract change. The published set is backend `writeJSONError` literals plus Console BFF snake_case codes.
- `AuditEvent.actor`: required nullable privacy-safe user/machine label; unauthenticated events use null and raw numeric IDs remain compatibility evidence, not labels. `AuditEvent.changes` remains optional server-owned add/update/remove field evidence with before/after values.
- `POST /resources/{id}/health-observations` returns `400 validation_failed` if `observedAt` falls outside the inclusive `DATETIME(6)` storage range after UTC conversion.
- `Resource` exposes at most 500 sorted per-principal `collectorPresence` entries with present/Missing status, collector source, principal ID/name, stable nullable `missingSince`, and required `collectorPresenceTruncated`; effective status, freshness, observed time, observer, and nullable manual override remain server-owned.
- `GET /resources/{id}/relation-rules`: source-specific relation types, target resource types, and same-environment constraints consumed by the console; writes revalidate the same server matrix.
- `GET /resources/{id}/topology` and `GET /environments/{id}/topology`: authenticated topology reads with default depth 2, hop-count safety cap 32, optional environment-scoped root selection, output caps, and required `truncated`.
- `GET /audit-events?q=...&environmentId=...`: optional search and positive target-resource environment filtering, combined with the existing filters; targetless events do not match an environment.
- `GET /resources?q=...&ownerId=...&label=key`: inventory identifier search, exact owner filtering, and repeatable key-presence or exact-value labels combined with AND.

## Dependencies
- Upstream: `github.com/getkin/kin-openapi` for validation tests
- Downstream: `internal/api` serves the embedded contract

## Update Rule
If API route security or the OpenAPI contract changes, update this file in the same change.

The OpenAPI authorization assertions consume the test-only
`internal/testsupport/operatoraccess` policy. It distinguishes authenticated
reads and fresh-any-role query surfaces from router-admin, handler-admin, and
conditional 38R saved-statement operations.
