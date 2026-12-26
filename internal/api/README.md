# API Module

HTTP handlers, chi routing, the login rate limiter, and fake-repo test infrastructure.

## Files
| File | Responsibility |
|------|---------------|
| router.go | Route registration, including user-or-machine scoped inventory/dictionary/named-view/topology reads, reserved collector-scoped ingestion/health routes with an admin User alternative, user-only ordinary mutations, Operator Access Boundary middleware, Dependencies, and bounded auth-audit wiring; `chmp_` credentials never fall back to User auth. Same-origin BFF needs no CORS middleware |
| service_deployment_handler.go | Bounded receipt input for fresh administrators or `deployments:write` service machine principals, deployment/service investigation reads and personal/shared investigation runs (`/investigations*`, `/me/investigations*`, `/resources/{id}/investigations`) supporting fresh operators and personally owned `investigations:read`/`investigations:draft` tokens (with personal-only visibility and per-owner budget enforcement), and operator-session-only `/rerun` routes |
| pg_lock_evidence_handler.go | Owner-scoped read of one terminal PostgreSQL lock sample through a fresh User or personal Machine Credential |
| git_service_catalog_handler.go | Bounded Git scan JSON, explicit omission validation, and controlled terminal receipts for the configured machine collector |
| ingestion_handler.go | Bounded strict multipart CSV/JSON ingestion: non-empty admin User preview, verified collector preview including canonical empty fingerprints, and terminal confirmation with required scan metadata and controlled retry/state-capacity conflict mapping |
| health_handler.go | GET /health liveness endpoint |
| readiness_handler.go | GET /readyz unauthenticated readiness probe checking live MySQL connectivity and schema version (200/503, zero DSN leakage) |
| user_admin_handler.go | Fresh operator-session-only handlers for `/admin/users`, `/admin/users/{id}`, `/admin/users/{id}/revoke-sessions`, `/me/password`, and `/me/sessions/revoke-all` with strict bounded JSON decoding and closed controlled error codes (`user_email_conflict`, `self_action_forbidden`, `last_admin_protected`) |
| user_admin_handler_test.go | Real-router handler tests for all 6 user/security routes, strict JSON/error mapping, `/readyz` 200/503, and `/metrics` fail-closed/Bearer-protected exposition |
| resource_handler.go | Resource list/detail identity, multi-`id` batch lookup, server-aggregated `GET /overview/summary`, bounded key/key:value label filtering, health, and server-derived completeness fields; explicit identity conflicts, machine observations attributed to the verified stable principal name, non-audited observation ingestion, and PATCH changes through atomic inventory audit |
| gzip_middleware.go | Streaming `gzip.BestSpeed` middleware with `sync.Pool`, 1 KiB threshold, `Accept-Encoding` q-value negotiation, compressible media-type guard, and `Vary: Accept-Encoding` |
| gzip_middleware_test.go | Unit and `-race` concurrency tests for streaming gzip compression, thresholds, `q=0` opt-out, 204/binary pass-through, and pool safety |
| phase1a_batch_overview_test.go | Real-router tests for `GET /overview/summary`, `GET /resources?id=...` limits, and `GET /query-targets/credentials` batch validation/machine rejection |
| profile_handler.go | PUT/PATCH/DELETE /resources/{id}/profile handlers with strict decoding and token-derived atomic inventory audit |
| relation_handler.go | Resource relation reads, source-specific rule discovery, and token-derived atomic audited create/delete handlers |
| topology_handler.go | Resource-rooted and environment-scoped topology workspace read handlers |
| audit_handler.go | Audit event list handlers (global and per-resource), including privacy-safe actor labels, pagination, target-resource/environment filters, search, and inventory field changes |
| auth_handler.go | POST /auth/login handler: 16 KiB body cap, per-process fixed-window limiter (120/IP + 30/account per 60 s, RemoteAddr only — forwarding headers never trusted), and Argon2id concurrency-semaphore backpressure (`ErrLoginConcurrencyLimited`); refusals answer `login_rate_limited` + `Retry-After: 60` |
| login_rate_limiter.go | Mutex-guarded fixed-window login limiter with injected clock; one namespaced map checks both quotas and the 10 000-key bound before any counter or key is written, so only admitted credential-verification attempts consume quota |
| auth_middleware.go | User Bearer, role, Authorization Version, and query-freshness middleware; machine-prefixed credentials are rejected without User/session fallback |
| machine_credential_middleware.go | Independent opaque machine authentication, shared user-or-machine scope guard, and personal-only `requireUserOrPersonalCredential` scope guard |
| machine_principal_handler.go | Administrator machine-principal lifecycle and owner-only `/me` list, issue and revoke handlers. Issue responses carry `Cache-Control: no-store`. |
| dictionary_handler.go | Dictionary list handlers (environments, owners, roles, resource-types, relation-types, lifecycle-statuses, health-statuses) |
| redis_key_search_handler.go | Fresh-User and personal `governed-select` Redis key discovery (`mode=flat` legacy pattern search and `mode=tree` delimiter-grouped prefix browser with pipelined `TYPE`/`TTL`) |
| mongo_collections_handler.go | Fresh-User and personal `governed-select` MongoDB governed collection, redacted index, and optional `collStats` browser (`GET /query-targets/{id}/mongo/collections`) |
| clickhouse_explorer_handler.go | Fresh-User and personal `governed-select` ClickHouse deep MergeTree schema (`GET /query-targets/{id}/clickhouse/schema`) and active partition explorer (`GET /query-targets/{id}/clickhouse/partitions`) |
| personal_execution_history_handler.go | Fresh-user review of terminal executions made by personally owned query principals |
| active_query_handler.go | Fresh operator-session-only `GET /query-executions/active` and `POST /query-executions/active/{activeId}/kill` handlers with bounded strict optional JSON decoding (`reason` ≤ 200 runes) and closed controlled error codes |
| active_query_handler_test.go | Real-router handler tests for active query list and kill (admin vs editor visibility, personal MCP ownership, machine-bearer 403, unauthenticated 401, invalid body/ID 400, unknown/foreign 404, and end-to-end live blocked query kill) |
| query_access_request_handler.go | Fresh operator-session-only handlers for `/query-access-requests` (`POST`/`GET`, `/cancel`, and admin-gated `/approve`, `/reject`, `/revoke`) with strict bounded JSON decoding (≤8 KiB) and closed controlled error mapping including `403 self_approval_forbidden` |
| query_access_request_handler_test.go | Real-router handler tests for all 6 query access request routes, machine-bearer 403, non-admin 403, `self_approval_forbidden`, strict JSON/ID/query validation, and active grant attachment on `GET /query-targets` |
| personal_table_schema_handler.go (disclosure catalog) | Fresh-admin setup browse, independent of the personal principal route |
| personal_table_schema_handler.go | Machine-authenticated, personal-token-only table directory and detail |
| query_schema_handler.go | Schema metadata handlers, including bounded cross-target catalog search, PostgreSQL schema list and the unsupported table-definition response |
| query_execution_handler.go | User-or-machine POST ordinary execute with a verified credential identity for personal continuations plus fresh-User saved-statement execution, related-record navigation, execution history, and exact owner-only successful statement detail handlers; all three execution routes decode strictly through route-local decoders (bounded body sized to the worst legal JSON encoding — 12 bytes per statement rune so \_uXXXX surrogate-pair escapes stay legal — UTF-8 precheck, unpaired UTF-16 surrogate escapes rejected before encoding/json can lossily map them to U+FFFD, no duplicate fields, exact case-sensitive top-level and nested field allowlists, explicit null on every typed scalar/member — including nested source members — rejected) and accept an optional verbatim clientExecutionId for the MySQL/TiDB keyed claim protocol (non-empty occupies one (target,key) slot; same-digest replay is `execution_already_exists`, different digest is `client_execution_id_conflict`, empty stays keyless) while engine-bound fields — ordinary database/schema, navigation source.schema, and the saved `?database=` scope (parsed as a required-single-value query parameter, repeated values rejected at decode) — pass verbatim to the service, where the trusted target engine arbitrates: PostgreSQL consumes them under the construction-time `WithPGHTTPEntries` capability (T12, never wired in cmd/server) and MySQL/TiDB keep their fail-closed rejections; claim occupancy maps to safe 409 `execution_already_exists`/`client_execution_id_conflict` with no row or occupant detail; the post-finalize result-contract refusal maps to a controlled 409 `result_contract_upgrade_required` on all three result routes (T8-B), and wrapped `pgsql.RejectError` codes keep their own identity — `validation_failed`/`page_out_of_range`/`unsupported_limit_offset_form` 400, `query_object_not_found`/`schema_not_found` 404, `query_not_allowed`/`query_schema_not_usable`/`query_reference_not_witnessable`/`query_dependency_not_approved`/`query_binding_mismatch` 403, any unlisted code internal_error 500 — plus the schema-surface sentinels (`query_connection_not_found` 404, `query_connection_disabled`/`dsn_binding_mismatch`/`query_schema_not_usable` 403, `schema_not_found` 404, `pg_version_unsupported` 400, pool connect/version-read failures 502 query_backend_error) ahead of the internal-error default, with `query_result_disclosure_blocked` matched before `query_not_allowed` and persistence failure outranking every delivery refusal (T12). T10-C: GET executions accepts single-valued `database` (≤128 chars) and `clientExecutionId` (≤64-char contract) filters — repeated or empty values fail closed — and returns the mixed execution/claim list under the v2 cursor contract |
| query_workspace_handler.go | User-only singular query workspace GET/strict bounded PUT with controlled OCC conflict mapping |
| query_credential_handler.go | Saved credential metadata (single-target and batched `GET /query-targets/credentials`) and administrator-only non-production connection probes |
| query_credential_secret_handler.go | Fresh-admin operator-session-only handlers for `GET /admin/query-credential-secrets` and `PUT`/`DELETE /admin/query-credential-secrets/{credentialRef}` with strict JSON decoding, `Cache-Control: no-store`, and `query_credential_secret_not_found` mapping |
| workbook_engine_config_handler.go | Fresh-admin operator-session-only handlers for `GET /admin/workbook-engines` and `GET`/`PUT`/`DELETE /admin/workbook-engines/{resourceId}` with strict 72 KiB JSON decoding, embedded-secret rejection, `Cache-Control: no-store`, and `not_found`/`resource_not_found`/`resource_archived` error mapping |
| workbook_engine_config_handler_test.go | Real-router handler tests covering strict JSON decoding, secret-key rejection, authz (401/403), `Cache-Control: no-store`, and controlled 400/404/409 responses for `/admin/workbook-engines*` |
| query_disclosure_handler.go | Phase 38Q disclosure policy CRUD/list handlers (handler-admin) |
| query_saved_statement_handler.go | Phase 38W saved statement CRUD handlers with strict typed parameter declaration decoding, (database, schema) context fields, and the composite `?database=` list scope; `query_connection_not_found` maps an unknown composite connection, and a wrapped PG guard/pagination `RejectError` surfaces its own controlled code (e.g. `unsupported_limit_offset_form`) instead of `validation_failed` |
| named_inventory_view_handler.go | User personal/shared named-view CRUD plus machine-only `ListShared` reads |
| legacy_hash_handler.go | Admin-only GET /admin/legacy-hash-count — non-identity-bearing legacy password hash count |
| json_body.go | Shared strict JSON body decoding with unknown-field and multiple-value rejection |
| test_server.go | Fake repositories, including audit actor projections, bounded deterministic topology relation/candidate reads, injectable collector-ingestion results and propagation capture, and NewTestServer() with a default admin actor for handler tests |
| health_handler_test.go | Health endpoint tests |
| resource_handler_test.go | Resource and profile endpoint tests, including list/detail completeness and bounded per-principal collector-presence projection, strict rejection of client completeness, governed identity, explicit conflicts, immutable origin, create-with-profile atomicity, minimum manual identity, and all typed-profile identities at the HTTP seam |
| profile_handler_test.go | PUT full-replacement and PATCH partial-merge tests: strict JSON decoding, field validation, no-op empty PATCH, Domain Name normalization, and Database Proxy role contract |
| relation_handler_test.go | Relation endpoint tests |
| topology_handler_test.go | Topology endpoint tests, including default depth, deeper traversals, and environment workspace starts |
| audit_handler_test.go | Audit list contract tests, including privacy-safe actor labels and field-level before/after changes |
| auth_handler_test.go | Auth endpoint tests |
| login_rate_limiter_test.go | Limiter boundary/expiry/normalization/saturation proofs, 429+`Retry-After` refusal before auth work, X-Forwarded-For distrust, and the no-global-CORS/OPTIONS regression |
| dictionary_handler_test.go | Dictionary endpoint tests |
| query_credential_handler_test.go | Credential metadata handler tests |
| query_disclosure_handler_test.go | Disclosure policy handler tests, including list `query_result_disclosure_blocked` and schemaName propagation through create/delete |
| query_execution_handler_test.go | Query execution handler tests, including authenticated execution identity, per-row restore eligibility, owner-only fresh statement detail, fail-closed unwired composite-identity fields, strict execute-body decoding (duplicates/unknown/multiple values/null and typed scalars, Unicode-escape-equivalent body bound, unpaired surrogate rejection with legal-pair/literal controls), verbatim clientExecutionId pass-through, controlled error mapping, and the database/clientExecutionId list-filter pass-through plus single-valued fail-closed rejections |
| query_workspace_handler_test.go | Authenticated owner GET/PUT, strict JSON/size, validation, and OCC mapping tests |
| navigate_related_records_handler_test.go | Related-record navigation handler tests, including Preflight and Apply-path disclosure vs not-allowed Controlled Error Codes and fail-closed unwired contract fields |
| query_saved_statement_handler_test.go | Saved statement handler tests |
| query_saved_statement_execution_handler_test.go | Template-execution handler tests (strict request decoding, controlled field errors, `query_result_disclosure_blocked`, explicit-null typed scalars, verbatim clientExecutionId acceptance) |
| named_inventory_view_handler_test.go | Named inventory view router tests, including authentication for every CRUD route, shared-management metadata, strict JSON, and controlled errors |
| ingestion_handler_test.go | Admin multipart ingestion preview/User-confirm compatibility plus collector empty CSV/JSON preview-to-confirm reachability, terminal scan metadata, propagation, and scan/state-capacity 409 conflict tests |
| machine_route_scope_test.go | Closed table-driven machine read/collector route-scope matrix, verified machine health observer attribution, collector denial of ordinary patch/archive, truthful machine execute identity, user-only sibling query routes, and secret-safe controlled error tests |
| personal_investigation_handler_test.go | Personal-token admission, service-principal rejection, scope isolation, owner-only redaction, visibility=shared hard refusal, budget accounting/429 mapping, and operator-only /rerun tests for investigation endpoints |
| operator_access_boundary_test.go | Anonymous, editor, and admin router authorization matrix driven by the shared operatoraccess policy, including 38R conditional saved statements (personal by owner — editor or admin — and shared templates admin-only) |
| ops_handler.go | Admin-only operational metrics & diagnostics handlers: `handleAuthAuditMetrics` (auth audit persistence failures + untrusted-Bearer suppression), `handleQueryEvidenceMetrics` (Issue #34 — exactly `queryEvidencePersistenceFailures`, read through the service layer), and `handleWorkbookEngines` (fresh-admin operator-session-only metadata diagnostics for Redis, MongoDB, and ClickHouse workbook engines with `Cache-Control: no-store`) |
| workbook_engines_handler_test.go | Access control (401/403/machine denial), `Cache-Control: no-store`, deterministic multi/single/disabled shapes, and zero path/PEM/secret leakage tests for `GET /ops/workbook-engines` |
| query_evidence_metrics_test.go | Query-evidence metrics endpoint tests: anonymous/editor/admin 401/403/200 matrix, exactly-one-field response, published counter |

## Routes

- The existing saved-statement routes support personal ClickHouse SQL. Create and update validate declarations and SQL without executing it. `/saved-statements/{statementId}/execute` accepts typed values and the current generation for each Run and page.

- `POST /query-targets/{id}/explain` supports approved ClickHouse worksheets. A protected predicate returns `403 query_result_disclosure_blocked` with fixed error text.

- Ordinary Run accepts one governed Redis `GET` on an approved non-production target. The target list projects only the caller's approved `redis_key` nodes. Redis uses the shared result and controlled error envelopes. [Configuration](../../docs/redis-worksheet.md)
- Ordinary Run accepts one governed MongoDB `find` on an approved non-production target after the explain index gate; a non-index plan returns `400 query_index_required` and a refused Run returns `429 query_rate_limited`. The target list projects only the caller's approved `mongo_collection`/`mongo_field` nodes. [Configuration](../../docs/mongo-worksheet.md)
- `/query-targets/{id}/execute` also accepts a user-authored ClickHouse worksheet query with an advertised `clickHouseGeneration`. The server authenticates the user and checks table-level worksheet approval independently of preview access.
- ClickHouse worksheet page bounds stay within the approved SQL result window and 20-row cap. Out-of-range pages return `400 page_out_of_range`; all page reads go through the same authorization and evidence chain.
- `GET/POST /query-targets/{id}/clickhouse-preview` — fresh-user catalog and mutually exclusive table projection or UTC daily count requests in `clickhouse_preview.go`. See the [non-production preview contract](../../docs/clickhouse-preview.md).
| Method | Path | Description |
|--------|------|-------------|
| GET | /resources and inventory dictionaries | `inventory:read` machine scope or authenticated user |
| GET | /resources/{id}/relations, relation-rules, members, topology | `relations:read` machine scope or authenticated user |
| GET | /query-targets | `governed-select` machine scope or authenticated user |
| GET | /query-targets/{id}/redis/keys, /query-targets/{id}/mongo/collections, /query-targets/{id}/clickhouse-preview, /query-targets/{id}/clickhouse/schema, /query-targets/{id}/clickhouse/partitions | `governed-select` machine scope acts for its owner's approval and writes machine-attributed metadata evidence; the ClickHouse preview POST stays user-only |
| GET | /query-targets/{id}/personal-table-schema | Personally owned `governed-select` token, exact column privileges and disclosure policy |
| POST | /query-targets/{id}/execute | `governed-select` machine scope or fresh authenticated user; records principal identity, never credential identity/material |
| GET | /audit-events and /resources/{id}/audit-events | `audit:read` machine scope or admin user |
| GET | /audit-events/export | Fresh admin operator session only (rejects machine credentials with 403 `machine_scope_denied`); bounded CSV (formula-neutralized) or JSON export up to 5000 rows with fail-closed `audit.exported` self-audit |
| GET/POST/PATCH/DELETE | /admin/webhooks, /admin/webhooks/{id}, /admin/webhooks/{id}/test | Fresh admin operator session only (rejects machine credentials with 403 `machine_scope_denied`); manages SSRF-protected outbound governance webhooks with encrypted signing secrets and synchronous `webhook.test` pings |
| GET/PUT/DELETE | /admin/query-credential-secrets, /admin/query-credential-secrets/{credentialRef} | Fresh admin operator session only (rejects machine credentials with 403 `machine_scope_denied`); manages AES-256-GCM encrypted query target credential secrets with immediate pool invalidation and sanitized `credential.rotated` webhook events |
| GET/PUT/DELETE | /admin/workbook-engines, /admin/workbook-engines/{resourceId} | Fresh admin operator session only (rejects machine credentials with 403 `machine_scope_denied`); manages DB-backed ClickHouse, Redis, and MongoDB workbook configurations enriched with Managed Vault `secretSource`, atomic audit, and immediate target pool invalidation |
| GET | /inventory/views | `named-views:read` returns shared views only for machines; users retain personal/shared behavior |
| GET/POST | /admin/machine-principals | Admin machine-principal administration; GET includes credential IDs, read-only `scopes`, and lifecycle timestamps for reload-safe rotate/revoke |
| POST | /admin/machine-credentials/{credentialId}/rotate or /revoke | Admin credential lifecycle administration: `rotate` is restricted to service principals (403 on personal tokens); `revoke` works as emergency kill-switch for both service and personal tokens |
| GET/POST | /me/machine-principals | Owner-controlled personal token issuance (empty `scopes` defaults to `["governed-select"]`; explicit allowlist `governed-select`, `inventory:read`, `relations:read`, `investigations:read`, `investigations:draft`) and listing with read-only `scopes` |
| POST | /me/machine-credentials/{credentialId}/revoke | Owner-controlled self-revocation for the caller's own personal machine credentials |
| POST | /resources/{id}/health-observations | `health:write` machine scope or admin User; machine observations replace the request observer with `machine:<verified principal name>`, while User observations retain their submitted observer |
| POST | /admin/service-catalog/git-scans | Configured `inventory:catalog-sync` principal only. Records a staging Git scan and applies a complete declaration atomically. |
| POST | /admin/ingestions/preview | `inventory:ingest` machine scope or admin User; bounded CSV/JSON upload preview with no writes and exact-match fingerprint; only a verified machine may preview an empty JSON array or header-only CSV for terminal scan confirmation |
| POST | /admin/ingestions/confirm | `inventory:ingest` machine scope or admin User; User keeps `format`, non-empty `file`, and `fingerprint`, while verified collectors additionally require bounded `collectorScanId` and terminal `collectorScanResult` (`complete`, `incomplete`, or `failed`) and may confirm an empty discovered-CI set; changed reuse returns 409 `collector_scan_conflict`, and a 501st retained state returns 409 `collector_state_limit` |

`GET /resources` supports inventory `q` search, exact `ownerId`, and repeatable bounded `label=key` presence or `label=key:value` exact filters; repeated labels combine with AND.
| GET | /resources/{id}/relation-rules | Discover server-owned outgoing relation and target constraints |
| GET | /resources | List resources with stable pagination and existing filters plus free-text `q`, exact `ownerId`, and repeatable AND-combined `label=key` presence or `label=key:value` exact filters |
| GET | /inventory/views | List the actor's personal views and all shared views |
| POST | /inventory/views | Create a personal view, or an admin-only shared view |
| PUT | /inventory/views/{viewId} | Rename/replace an owned personal view or admin-managed shared view |
| DELETE | /inventory/views/{viewId} | Delete an owned personal view or admin-managed shared view |
| POST | /resources/bulk-mutations/preview | Admin-only side-effect-free bulk mutation preview with ordered per-CI diffs/errors and a review fingerprint |
| POST | /resources/bulk-mutations/confirm | Admin-only reviewed bulk mutation confirmation; current-state or fingerprint conflicts return 409 |
| GET | /resources/{id}/topology | Get a rooted topology graph; depth defaults to 2, hop count is capped at 32, and output is bounded by node/edge caps |
| GET | /environments/{id}/topology | Get an environment-scoped topology workspace; `rootResourceId` is optional |
| GET | /query-targets/{id}/schema/schemas | List schemas for one PostgreSQL connection (`database` selects the connection) |
| GET | /query-targets/{id}/schema/table-definition | Get MySQL table definition (base tables only). PostgreSQL returns query_object_definition_unsupported |
| POST | /query-targets/{id}/execute | Execute a governed read-only statement as a fresh user or `governed-select` machine principal, with optional page-number result paging for SELECT |
| POST | /query-targets/{id}/related-records | Governed FK related-record navigation (Issue #36: records through the same atomic Execution Evidence Pair as execution) |
| GET | /query-disclosure-policies | List disclosure policies (handler-admin) |
| POST | /query-disclosure-policies | Create a disclosure policy (handler-admin) |
| PUT | /query-disclosure-policies | Update a disclosure policy (handler-admin) |
| DELETE | /query-disclosure-policies | Delete a disclosure policy (handler-admin) |
| GET | /ops/query-evidence-metrics | Admin-only query-evidence persistence-failure counter (Issue #34) |

Disclosure policy error mapping: a duplicate-scope POST answers `409` with the
`disclosure_policy_conflict` code, and updating a scope with no existing policy
answers `404` with `disclosure_policy_not_found`. Execute and related-record
disclosure blocks — including Apply after a successful executor run — publish
`403` with `query_result_disclosure_blocked`; target-not-enabled refusals
remain `query_not_allowed`.
| GET | /query-targets/{id}/saved-statements | List saved statements for a query target (`database` selects the composite connection scope; absent reads the legacy empty scope) |
| POST | /query-targets/{id}/saved-statements | Create a saved statement |
| PUT | /query-targets/{id}/saved-statements/{statementId} | Update a saved statement |
| DELETE | /query-targets/{id}/saved-statements/{statementId} | Delete a saved statement |
| POST | /query-targets/{id}/saved-statements/{statementId}/execute | Execute a saved statement (governed template execution) |
| GET, PUT | /query-workspace | Read or OCC-replace the authenticated User's singular worksheet aggregate |
| GET | /query-targets/{id}/executions/{executionId}/statement | Read one fresh User's exact owned successful statement |
| GET | /query-executions/active | List live in-flight governed queries visible to the fresh operator session (admin sees all; non-admin sees own and own personal MCP runs; never raw SQL) |
| POST | /query-executions/active/{activeId}/kill | Request cancellation of an accessible in-flight query with optional bounded `reason`, audited as `query_execution.killed` |
| GET/POST/PUT/DELETE/POST | /admin/db-diagnostic-credentials, /{id}, /{id}/test | Fresh global-admin operator-session-only Vault-sealed diagnostic credential lifecycle and least-privilege capability probe (`Cache-Control: no-store`, zero `dsn`/`secretRef` exposure) |
| GET/POST/PUT/DELETE | /admin/db-diagnostic-targets, /{id} | Fresh global-admin operator-session-only CMDB host/port-pinned diagnostic target bindings with monotonic `targetGeneration` |
| GET | /databases/{id}/diagnostics/overview, /history | Fresh operator-session-only live MySQL/Percona/MariaDB diagnostics overview and generation-isolated snapshot history (live `AccessScope`, production MFA, endpoint drift refusal, whole-instance detail redaction for scoped roles) |

## Exports
- `Dependencies` struct — all service dependencies
- `NewRouter(deps Dependencies) *chi.Mux` — wired router

## Execute result paging

`POST /query-targets/{id}/execute` accepts the existing statement request with an
optional `pagination` object containing a 1-based `page` and a `pageSize` of
10, 25, 50, or 100. The response includes `pagination` only for paged bare
`SELECT` statements. It reports the page, page size, and adjacent-page flags,
not totals or snapshot identifiers.

The server owns the page window and effective row cap. It validates the page,
applies the window through the SQL AST, and never relies on browser SQL
rewriting. Each page is a fresh governed request with target access, credential,
statement guard, disclosure policy, timeout, cap, history, and audit checks.
Result rows are not persisted and no snapshot is retained between pages.

`SHOW`, `DESCRIBE`, and typed `EXPLAIN` remain single-response metadata
statements. A supplied pagination object does not split or navigate their
responses.

## Dependencies
- Upstream: `internal/service` (all services), `github.com/go-chi/chi/v5`
- Downstream: none (HTTP layer is the top)

## Credential Freshness

All protected routes and governed-query routes reject a bearer credential at
an age of eight hours or greater. The bound is fixed and cannot be extended by
deployment configuration.

## Update Rule
If routes, handlers, or Dependencies struct change, update this file and root README.md.

## v1.10.0 Wave 3 Governed MCP Surfaces
- `mcp_governance_handler.go` serves `GET /mcp/capabilities`, `POST /changes/sql-draft`, and `GET /query/disclosure-explain`, mounted alongside personal-token scope sets (`requireUserOrPersonalScopeSets`) on `POST /changes/sql-lint`, `POST /changes/{id}/sql-prechecks`, `POST /query/schema-diff`, and `GET`/`POST /query-access-requests` via `Dependencies.MCPGovernanceService`.
- `personal_sre_access.go` provides `runPersonalSRECallSplit` so personal budget errors (`Retry-After: 1`) remain cleanly isolated from service concurrency limits (`Retry-After: 5`).

## v1.11.0 Wave 2 Top SQL Slow Query Loop
- `db_slow_queries_handlers.go` serves fresh operator-session-only `GET /databases/{id}/slow-queries/top`, `GET /databases/{id}/slow-queries/trends`, and `POST /databases/{id}/slow-queries/draft-index-change` (registered in `router_db_diagnostics.go`), enforcing strict JSON decoding, `Cache-Control: no-store`, bounded `limit`/`hours`, closed `sortBy` validation, and zero raw SQL literal exposure.

## v1.12.0 Governed Asynchronous Data Export Tickets
- `data_export_handlers.go` serves fresh human operator-session-only `GET/POST /data-exports`, `GET /data-exports/{id}`, `POST /data-exports/{id}/{approve,reject,cancel,revoke}`, and requester-only binary ZIP `GET /data-exports/{id}/download`, enforcing strict JSON decoding, `Cache-Control: no-store`, admin-only approval/rejection, non-viewer write guards, and `application/zip` + `X-ControlHub-Export-SHA256` download headers.

## v1.20.0 Admin Onboarding Summary
- `onboarding_summary_handler.go` serves fresh administrator operator-session-only `GET /admin/onboarding/summary` (`Cache-Control: no-store`; machine credentials rejected with `403 machine_scope_denied`), returning strictly non-secret server version, environment mode, boolean runtime capability flags, and integer asset/integration aggregate counts via `Dependencies.OnboardingSummaryService`.
