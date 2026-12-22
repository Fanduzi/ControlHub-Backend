# MySQL Repository Module

Data access layer implementing service-layer repository interfaces with raw SQL queries. No ORM.

## Files

`query_saved_statement_repository.go` supports owner-only listing for ClickHouse personal saves, along with the existing atomic write and audit paths.
| File | Responsibility |
|------|---------------|
| resource_repository.go | Core ResourceRepository struct, CRUD reads/writes (`ListResources` with multi-`id` filter, optional in-memory RCU `SearchResourceIDs` replacing 12-way `LIKE`, batched `attachClusterIDs`, and post-slice heavy attachments, `GetResource*`, `CreateResource*`, `UpdateResource*`, `UpsertHealthObservation`, `Archive*`/`Unarchive*`), synchronous write-through `readmodel.Store` invalidation, collector-presence and health-observation loaders, and resource audit helpers |
| resource_repository_overview.go | Server-aggregated overview posture summary (`GetOverviewSummary`) scanning lightweight columns, fetching full resource rows only for actionable attention IDs, and caching per `(readModel.Version, envID)` with bounded freshness TTL |
| resource_repository_overview_test.go | SQL-level coverage proving `GetOverviewSummary` loads full rows only for actionable attention resources |
| resource_repository_bulk.go | Observed/effective value overrides (`PutObservedValues`, `GetEffectiveValues`, manual overrides) and bulk resource mutation preview/confirm with reference validation |
| resource_repository_identity.go | Row locking (`getResourceForUpdate`, `lockResourceRows`) and governed resource identity/alias/external-identifier loaders and mutators |
| resource_repository_ingestion.go | User and collector ingestion preview/confirm, collector scan ledger mapping, ingestion snapshot loaders, and ingestion audit helpers |
| resource_repository_operational_summary.go | Fail-closed batched cluster member operational summaries (`attachDatabaseOperationalSummaries`, `fetchDatabaseOperationalSummaries`, `buildDatabaseOperationalSummary`) |
| resource_repository_profiles.go | Typed resource profile CRUD, audited profile mutations, and batched/single profile summary builders |
| resource_repository_list_batch_test.go | SQL-level coverage that ListResources and GetResourcesByIDs batch cluster IDs, aliases, external identifiers, and profile summaries and slice effective-health filters before heavy attachments |
| resource_repository_operational_summary_test.go | SQL-level fail-closed coverage for cluster member rollup query/scan errors so ListResources/GetResource cannot omit member counts as an empty success |
| bulk_resource_mutation_test.go | SQL-level bulk coverage for transaction commit/rollback, externalId persistence, locked archived-CI rejection, current resource/governed-identity lock queries, normal update validation parity, and audit-failure rollback |
| relation_repository.go | Relation queries plus atomic create/delete serialized by stable endpoint resource-row locks, effective-health relation/member projections, deterministically bounded topology relation/candidate reads, and one-row-per-candidate health selection |
| relation_repository_topology_test.go | SQL-level regression coverage for topology ordering, caller-owned relation/candidate row limits, and observation scans bounded to candidate count |
| audit_repository.go | Audit event queries (global and by resource), including nullable user/machine identity plus privacy-safe actor labels, target-resource environment filtering, principal-name search, pagination, and JSON field changes |
| user_repository.go | User credential lookup by email/id; Authorization Version mutators (role/active/password); UpgradePasswordHash for legacy-to-Argon2id migration; CountLegacyHashUsers for operator visibility |
| user_admin_repository.go | Transactional managed user CRUD (`ListManagedUsers`, `FindManagedUserByID`, `CreateManagedUserWithAudit`, `UpdateManagedUserWithAudit` with `FOR UPDATE` last-active-admin protection, `RevokeUserSessionsWithAudit`, `ChangeOwnPasswordWithAudit`) and `ReadinessChecker` (`/readyz` MySQL ping + `goose_db_version` check) |
| dictionary_repository.go | Dictionary queries — DB-backed (environments, owners, roles) and static (resource types, relation types, lifecycle/health statuses) |
| service_deployment.go | Immutable deployment receipt and audit transaction, bounded deployment windows, and source responsibility projection |
| service_investigation_runs.go | Immutable owner-scoped and team-shared investigation runs (`InsertInvestigationRun`, `InsertPersonalMachineInvestigationRun`, list/get); personal-token drafts retain `owner_user_id` while attributing `audit_events` to `actor_machine_principal_id` (`actor_user_id = NULL`, `Conclusion` excluded) and map machine audit persistence failures to `ErrQueryBackendFailure` |
| service_investigation_runs_test.go | sqlmock coverage verifying personal-token investigation audit failures roll back the transaction and return `ErrQueryBackendFailure` |
| pg_lock_evidence.go | Reads the persisted PostgreSQL wait sample and execution under a single human or personal-principal ownership predicate |
| query_execution_repository.go | Composite (resource,database) query credential metadata (legacy rows at database_name=''; PG rows at non-empty database_name with default_schema) — `ListCredentials` enumerates every row ordered by database_name with per-row fail-closed validation for the connections[] read model plus atomic identity-aware `InsertExecutionWithAudit` (keyless only — a non-empty ClientExecutionID is refused); the single `insertExecutionSQL` mapping persists database/schema/backend_pid/remote_state and a NULL client_execution_id for keyless rows; full statements persist only for successful user executions, lists project only their presence, and SQL is readable only for an exact owner/user/success match. T10-C: `ListExecutions` returns one consistent UNION snapshot — terminal execution rows plus unlinked/broken-link claim occupancy entries (correctly linked claims are excluded since their terminal row is already present), ordered activity-desc with executions before claims at equal timestamps; typed actor, database (byte-exact via explicit `utf8mb4_0900_bin` comparison on both arms — the executions column inherits the ai_ci default and would otherwise fold case/accents/padding the claim column never does), clientExecutionId, status (execution-arm only), and time-window filters apply inside the query; cursor mode never runs COUNT while offset mode keeps COUNT/OFFSET; v2 cursor predicates carry kind+ref so a mixed position never resumes on the wrong arm |
| query_credential_secret_repository.go | Raw `database/sql` persistence for `query_credential_secrets` (`GetSecretByRef`, metadata-only `ListSecretSummaries`, atomic `UpsertSecretWithAudit` emitting `query.credential.secret_created`/`query.credential.secret_rotated`, and atomic `DeleteSecretWithAudit` emitting `query.credential.secret_deleted`) with zero DSN/password audit leakage |
| workbook_engine_config_repository.go | Raw `database/sql` persistence for `workbook_engine_configs` (`ListWorkbookEngineConfigs`, `GetWorkbookEngineConfig`, `ListWorkbookEngineConfigsByEngine`, atomic `UpsertWorkbookEngineConfigWithAudit` with monotonic `version = version + 1`, and `DeleteWorkbookEngineConfigWithAudit`) with joined resource/environment/archive metadata and fail-closed audit rollback |
| query_execution_claim_repository.go | G9 execution-claim protocol: `TryClaimExecution` atomic occupancy INSERT with digest-classified Exists/Conflict sentinels and fixed safe store errors (cancel/deadline stay classifiable); the admission row also persists the resolved `attempt_timeout_ms` budget the running/unknown read thresholds against; `FinalizeClaimWithAudit` commits history+audit+claim link in one transaction under a `SELECT ... FOR UPDATE` admission gate (non-occupant/already-linked → `ErrQueryExecutionClaimNotLinked`, no pair staged); `GetClaimWithExecution` single-snapshot LEFT JOIN point read scoped by target/database/key/typed actor that verifies the linked row's real identity (unlinked → nil Execution, missing/mismatched/illegal-status link → `ErrQueryExecutionClaimBrokenLink`, unauthorized/missing → `sql.ErrNoRows`) |
| query_execution_claim_repository_test.go | sqlmock coverage of claim admission validation, digest classification on duplicate keys, per-stage finalize rollback (history/audit/link/commit), refusal-vs-persistence-failure counter separation, and fixed safe store-error texts |
| query_execution_repository_evidence_test.go | Atomic user/machine evidence, truthful actor and private-statement-availability projection, rollback, and fixed safe persistence-failure telemetry coverage |
| query_execution_statement_repository_test.go | Successful-user full-statement insert args, machine/non-success NULL binding, audit omission, owner-only retrieval predicates, and denial-as-no-row coverage |
| query_workspace_repository.go | One JSON aggregate row per owner with missing-as-version-zero reads and optimistic insert/update conflict handling using the service-parity sentinel |
| query_workspace_repository_test.go | Missing/owner-scoped reads, invalid/deleted target preservation, exact SQL args, controlled-error parity, duplicate conflict, and OCC race coverage |
| query_access_request_repository.go | MySQL persistence for controlled query access and export exception requests, atomic guarded state transitions, batched active-grant lookups per `(target_resource_id, kind)`, and structured audit event writes |
| query_access_request_repository_test.go | sqlmock coverage for atomic guarded transitions (`ErrQueryAccessRequestConflict` on 0 rows affected) and batched latest-per-kind active grant lookups |
| query_target_repository.go | Personal discovery admits SQL engines only with an enabled credential row, and the approved workbook engines (Redis, MongoDB, ClickHouse) without one because their approval file is the credential. |
| query_target_repository.go | Read-only query target read model — joins database_instance resources with profiles, environments, owners, and cluster membership |
| personal_execution_history.go | Lists terminal metadata by immutable machine-principal ownership, including revoked credentials |
| query_disclosure_repository.go | Machine-attributed metadata audits for personal discovery (`query.schema.personal.read`, `query.explain`, Redis key search, ClickHouse catalog). Personal metadata directory, exact raw-copy column/object policy intersections (`ApprovedPersonalSchemaFields`, `ApprovedPersonalObjects`) and machine-attributed metadata audits. Phase 38Q governed result-disclosure policy CRUD (insert/update/delete/list/get by scope); every lookup/write/delete binds the full canonical five-part key (target_resource_id, database_name, schema_name, object_name, column_name) — no schema fallback either direction; the name columns compare under NO PAD `utf8mb4_0900_bin` (migration 00030) so trailing-space canonical names are distinct identities under equality and the unique key; duplicate scope insert maps MySQL 1062 to `ErrQueryDisclosurePolicyConflict`, update/get of a missing scope returns `sql.ErrNoRows` (fail-closed), delete is idempotent, list orders by all four name segments |
| query_saved_statement_repository.go | Phase 38W governed saved statements CRUD with ordered parameter definitions and atomic audit (create/update/delete with audit, list with visibility, get by ID); writes persist and reads project the database_name/schema_name connection-scope columns, and the list/count WHERE binds the composite database scope (empty = legacy MySQL/TiDB identity). PG-MULTI-ENTRY stage 2: `GetByID` reads header + parameter declarations in ONE `LEFT JOIN` snapshot (ordered by ordinal, contiguous 0..n-1 enforced, partial NULL declaration rows and counts above `MaxSavedStatementParameters` rejected as malformed) so a concurrent `UpdateWithAudit` can never return a mixed statement/declaration version |
| named_inventory_view_repository.go | Personal/shared named inventory view CRUD, owner-visible listing, and an actor-free shared-only read seam for future machine principals |
| machine_principal_repository.go | Atomic credential lifecycle and audit, owner-filtered personal list/revoke, hash lookup with current owner eligibility, and bounded last-used updates. |
| machine_principal_repository_test.go | SQL lifecycle, hash-only arguments, safe audit payload, and rollback coverage with sqlmock |
| git_service_catalog.go | Commits source-owned Git declaration changes, dependency edges, audit, scan ledger and presence together, and projects the latest catalog evidence into resource detail |
| collector_scan_repository.go | Locked exact/conflicting retry lookup plus caller-transaction completed-scan ledger and deterministic state application capped at the 500-entry complete-scan contract |
| collector_scan_repository_test.go | SQL ledger, state ceiling, bounded presence, rediscovery, third-omission, non-complete no-op, deterministic-order, and caller-owned rollback coverage with sqlmock |
| auth_audit_emitter.go | MySQL-backed AuthAuditEmitter — fail-open INSERT for auth/authz audit events; AuthAuditPersistenceFailures fixed-category counter |
| login_rate_limit_repository.go | Multi-replica shared login rate-limit store (`AllowLoginAttempt`, `PruneExpiredLoginRateLimits`) backed by `auth_login_rate_limits` under READ COMMITTED transactions with deterministic PK lock order |
| user_mfa_repository.go | Encrypted RFC 6238 TOTP enrollments, monotonic replay-step tracking, atomic one-time HMAC-SHA256 recovery code replacement/consumption/counting, and audited MFA disable/admin-reset |
| audit_group_committer.go | Synchronous execution+audit batch committer (`AuditGroupCommitter`): coalesces concurrent keyless `InsertExecutionWithAudit` calls (200 µs window, max batch 32) into one MySQL transaction (`auto_increment_increment == 1` multi-row INSERT + single `COMMIT` fsync), isolates per-row failures via individual retry, preserves Issue #34 fail-closed counters, and drains cleanly on `Close()` |
| audit_group_committer_test.go | sqlmock `-race` unit tests for synchronous group commit coalescing, exact ID assignment, poisoned-row failure isolation, and fail-closed counter accounting |
| webhook_rewrap_repository.go | Transactional `FOR UPDATE` governance webhook vault rotation and legacy pre-`00052` plaintext URL backfill (`RewrapWebhooksWithAudit`), emitting counts-only `governance_webhook.vault_rewrapped` audit events without ever logging URLs or secrets |
| db_diagnostics_repository.go | Raw `database/sql` persistence for Vault-sealed `db_diagnostic_credentials` (secret table #8) and audit helper writes |
| db_diagnostics_targets_repository.go | Raw `database/sql` persistence for CMDB host/port-pinned `db_diagnostic_targets`, durable monotonic `db_diagnostic_target_generations`, live `database_instance` binding/tier lookups, and serialized generation-guarded `db_diagnostic_snapshots` |
| db_slow_queries_repository.go | Raw `database/sql` generation-isolated persistence for `db_slow_query_snapshots` (`RecordSlowQuerySnapshotBatch` with `FOR UPDATE` target generation verification and reset-safe non-negative deltas, read-only `GetLatestSlowQueryCounters`, bounded chronological `ListSlowQueryTrends`, and scope-reverified `PruneOldSlowQuerySnapshots`) |
| vault_inventory_repository.go | Server-side prefix inventory across all 8 Vault-sealed secret tables (with `ignoreMissingTables` for pre-`00062` `doctor` checks) |
| vault_security_repository.go | Unified 8-table lock-free CAS Vault rewrap and KMS self-test audit coordination |
| onboarding_summary_repository.go | Raw `database/sql` read-only aggregate counts of active CMDB resources (deterministically partitioned by origin), database target bindings, and enabled operational integrations for `GET /admin/onboarding/summary` |

## Exports
- `NewResourceRepository(db)`, `NewRelationRepository(db)`, `NewAuditRepository(db)`, `NewUserRepository(db)`, `NewDictionaryRepository(db)`, `NewAuthAuditEmitter(db)`, `NewLoginRateLimitRepository(db)`, `NewUserMFARepository(db)` — constructor functions
- `ResourceRepository.UpsertHealthObservation` and `SetManualHealthOverrideWithAudit` — non-audited operational evidence and audited nullable override persistence
- `NewQueryExecutionRepository(db)`, `NewQueryTargetRepository(db)`, `NewQueryDisclosureRepository(db)`, `NewQuerySavedStatementRepository(db)`, `NewQueryWorkspaceRepository(db)`, `NewQueryAccessRequestRepository(db)`, `NewQueryCredentialSecretRepository(db)`, `NewWorkbookEngineConfigRepository(db)` — constructor functions
- `NewNamedInventoryViewRepository(db)` — named inventory view persistence constructor
- `NewMachinePrincipalRepository(db)` — machine-principal lifecycle and credential-authentication persistence constructor
- `ClaimCollectorScan(ctx, tx, entry)` and `ApplyCollectorScanStates(ctx, tx, entry, seenResourceIDs)` — two-phase caller-owned primitive that serializes retry identity before ingestion, then applies at most 500 per-principal CI states after ingestion; `ApplyCollectorScan` composes both for callers without intervening writes
- `QueryDisclosureReader`, `QueryDisclosureWriter` — narrow service-owned interfaces for disclosure policy access
- `QuerySavedStatementReader`, `QuerySavedStatementWriter` — narrow service-owned interfaces for saved statement access, including atomic parameter-definition replacement
- `QueryEvidencePersistenceFailures` — dimensionless expvar counter for atomic Execution Evidence Pair persistence failures (Issue #34), readable through the repository's `QueryEvidencePersistenceFailures()` accessor for the service layer
- `QueryExecutionRepository.InsertExecutionWithAudit` — repository-owned atomic Execution Evidence Pair: one transaction commits the execution-history row and its fixed per-caller audit event (service passes `query.executed` for execution and `related_record_navigation` for navigation, Issue #36); on any failure both roll back, the counter increments once, and one fixed safe log line is emitted; records carrying a `ClientExecutionID` are refused here — the keyed path owns them
- `QueryExecutionRepository.TryClaimExecution` / `FinalizeClaimWithAudit` / `GetClaimWithExecution` — the G9 claim storage protocol (Issue #118, T10-A): single-INSERT occupancy admission under a byte-exact `(target_resource_id, client_execution_id)` primary key (same digest → `ErrQueryExecutionClaimExists`, different → `ErrQueryExecutionClaimConflict`); keyed finalize stages the same evidence pair plus the `execution_id` claim link in one transaction behind a `FOR UPDATE` occupancy check; the point read is one consistent claims↔executions JOIN under the typed-actor/database scope — claims never expire, unlinked means occupied-not-finalized, and no running/dead state is derived from `claimed_at`
- `QueryExecutionRepository.GetSuccessfulExecutionStatement` — exact execution/target/user lookup restricted to successful user-attributed rows with non-null full SQL; every mismatch is `sql.ErrNoRows`
- `QueryExecutionRepository.ListExecutions` — history metadata includes only internal full-statement availability, never the private SQL; the service combines it with the authenticated User identity before publishing restore eligibility
- `QueryWorkspaceRepository.Get` / `Put` and service-parity `ErrQueryWorkspaceConflict` — missing-as-version-zero aggregate reads plus single-statement optimistic concurrency writes
- `ResourceRepository.ConfirmBulkResourceMutation` — stable-order resource locking, normal update revalidation, in-transaction re-preview/fingerprint verification, typed field and explicit label mutation, and per-CI field audit in one commit
- Repository structs satisfy service-layer interfaces
- `ResourceRepository.PutObservedValues`, `GetEffectiveValues`, `SetManualOverrideWithAudit`, `ClearManualOverrideWithAudit`, `PreviewIngestion`, `ConfirmIngestion`, and `ConfirmCollectorIngestion`; resource list/detail reads project the first 500 sorted per-principal collector present/Missing states, stable `missingSince`, and explicit truncation
- `RelationRepository.ListTopologyRelationsByResourceIDs` applies topology direction/type predicates, deterministic relation/from/to/ID ordering, and the service's remaining-edge-plus-sentinel row limit before scanning
- `RelationRepository.ListTopologyCandidates` returns at most the caller's limit of unique environment-scoped Service, Database Cluster, Database Proxy, and effective warning/critical starts, ordered by candidate category then name/ID; for only those bounded candidates, SQL selects one observation per resource (fresh worst severity, then newest timestamp, then observer tie-break; otherwise newest stale) before the existing domain resolver applies manual-override precedence

Inventory audit writes are fail-closed. Resource identity, typed-profile, and
relationship mutations use the shared `AuditChange` representation; audit
insert or commit failure rolls the inventory mutation back. Relationship
mutations write separate target-specific evidence for both affected CIs.
Observed refreshes preserve sibling sources. Manual overrides use optimistic
versions and win only in the effective read projection; clearing one exposes
the latest observation immediately.

`ConfirmIngestion` receives already-parsed rows plus the reviewed preview
fingerprint and actor ID, locks matched and submitted relation-endpoint resource
rows in ID order, re-runs the service preview inside one transaction, rejects
conflicts or fingerprint drift, and commits resource, identity, typed-profile,
submitted observed-value, relation, and field-level audit writes together.
Ordinary relation create/delete uses the same stable endpoint locks, so relation
drift cannot interleave with the confirmation snapshot. Omitted observations
and sibling sources are preserved. No-op reconfirmation emits no audit row.

`ConfirmCollectorIngestion` reuses that confirmation transaction. New CIs use
`origin=discovered` with unknown owner `0`; audit rows set only
`actor_machine_principal_id`. The same transaction applies the collector scan
ledger/state after all ingestion and audit writes, so any failure rolls back
the entire confirmation. Exact receipt retries are read-only; changed payload,
fingerprint, or result reuse returns the controlled collector conflict.

Each collector principal may retain 500 CI state entries, matching the maximum
complete scan size. Existing entries continue to age or recover at the ceiling;
adding another returns controlled 409 `collector_state_limit` and rolls back the
whole confirmation. Operators must first export/reconcile and delete only an
intentionally retired attribution, or issue a new principal, then retry. Reads
never hide overflow: they return 500 stable principal IDs per resource and set
`collectorPresenceTruncated=true` when more exist.

`resource_health_observations` stores one current row per resource/observer.
Older evidence cannot replace a newer timestamp. Effective-health filters use
the same conservative Go calculation as list/detail reads; this path scans the
matched inventory set until scale justifies a dedicated indexed read model.

## Dependencies
- Upstream: `internal/model` (domain types), `internal/service` (repository contracts), `database/sql`
- Downstream: MySQL 8.0+ (schema defined in migrations/)

## Update Rule
If queries or table structures change, update this file and the corresponding migration.
