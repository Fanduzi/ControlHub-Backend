# Model Module

Domain structs, taxonomy constants, validation methods, and dictionary definitions. No external dependencies — pure Go types.

## Files
| File | Responsibility |
|------|---------------|
| collector_scan.go | Completed-scan ledger values, exact retry matching, pure capped per-CI omission/Missing transitions, and per-principal operator presence projections |
| collector_scan_test.go | COMPLETE-only omission, idempotency, rediscovery, and conflicting-retry regression tests |
| resource.go | Resource governed identity, immutable origin, OriginFromSource legacy aliases, aliases, external identifiers, effective health evidence, list/detail-only read-only Completeness and collector presence, profile response, and ResourceType |
| overview.go | OverviewMetrics, OverviewSummary, actionable attention predicate (`IsActionableOverviewResource`, `IsDatabaseClusterActionable`), and missing health observation helper (`IsMissingCollectorHealthObservation`) |
| resource_write.go | Resource create/update inputs, including ApplyLegacyCreateFields, managed identity collections, and nullable manual health override |
| health_observation.go | HealthObservation value and exact fresh/stale/never boundary calculation |
| resource_effective_value.go | Effective CI value and observed/manual provenance response contracts |
| relation.go | ResourceRelation struct, RelationType type |
| audit.go | AuditEvent with at-most-one user/machine identity, privacy-safe actor projection, and server-owned AuditChange field-diff contract |
| auth.go | UserCredential (incl. IsActive + AuthorizationVersion), LoginRequest, LoginResponse structs |
| user_admin.go | ManagedUser, ManagedUserListFilter/Response, CreateUserRequest, UpdateUserRequest, ChangeOwnPasswordRequest, RevokeOwnSessionsRequest, SessionMutationResponse, and ReadinessResponse structs |
| settings.go | Environment, Owner, Role structs |
| pagination.go | PageInfo, ResourceListQuery with exact multi-`id` batch filter (max 200), search, owner, and key-presence/exact-value label filters; ResourceLabelFilter; AuditListQuery including actor/resource search; pagination helpers/constants |
| named_inventory_view.go | Minimal validated named-view contract containing inventory filters, sort, and columns without result/page snapshots |
| named_inventory_view_test.go | Positive-ID and reusable-state validation regression tests |
| machine_principal.go | Independent machine-principal metadata, read-only credential-lifecycle records (including granted `scopes`, never secrets/hashes/lookupIds), the eleven closed `MachineScope` values (adding personal-only `investigations:read` and `investigations:draft`), the five-scope personal allowlist (`NormalizePersonalMachineScopes`), `IsPersonalOnlyMachineScope`, reserved collector/release scopes `inventory:ingest`, `health:write`, `deployments:write`, and exclusive `inventory:catalog-sync`, plus 30/90-day expiry rules |
| git_service_catalog.go | Validated scan input and the last applied declaration, current scan result and presence in the service detail projection |
| machine_principal_test.go | Closed read/query/collector-scope and bounded-expiry pure domain regression tests |
| dictionary.go | DictionaryItem struct (shared by all dictionaries) |
| taxonomy.go | All enum constants (8 resource types, 7 relation types, 5 lifecycle statuses, 4 health statuses), dictionary slices including service worker subtype, Validate() methods; Domain Name `dns` and Virtual IP `floating` subtypes |
| taxonomy.go | All enum constants (8 resource types, 7 relation types, 5 lifecycle statuses, 4 health statuses), dictionary slices, Validate() methods. Database Proxy technology subtypes and Control Plane ha_monitor; ambiguous ha is rejected. |
| query_target.go | QueryTarget read-model types incl. per-connection (resourceId, database) QueryTargetConnection entries with per-connection `runtime` status, optional `activeAccessGrant`/`activeExportGrant` summaries on QueryTargetGovernance, query capability/readiness/safety enums, QueryTargetSafetyStateDictionary + Validate |
| query_access_request.go | Controlled query access and export exception request enums (`target_access`/`export_exception`, stored and derived effective statuses), fixed durations (60/240/1440m), `QueryAccessRequest`, `QueryAccessGrantSummary`, and request input/filter structs |
| query_execution.go | Personal workbook requests reuse the governed execute shape (`mongoSnapshot`, `clickHouseGeneration`, pagination); the Mongo snapshot binding includes the actor kind and authenticated credential ID. |
| service_deployment.go | Commit-linked deployment receipts and bounded dependency investigation results |
| pg_lock_evidence.go | Typed persisted observation time, blocker count and owner-visible lock evidence response |
| personal_execution_history.go | Owner-scoped terminal execution summaries with exact decimal execution IDs |
| personal_query_target.go | Personal discovery projection, including the approved non-SQL capability snapshot |
| personal_table_schema.go | Personal MCP directory, column metadata, selector limits and exact table/column identities for policy checks |
| schema_catalog_search.go | Cross-target schema search hits, skips and coverage bounds |
| query_schema.go | Query schema response types, including SchemaListResponse and TableDefinitionResponse |
| query_execution.go | Query execution request/response/history types, internal full-statement availability, public restore eligibility and dedicated statement response, validated user-or-machine QueryExecutionIdentity, truthful actor projection, execution status enum (incl. cancelled), remote-state enum + client-execution-id bound, composite connection-scope request/context fields, credential policy/ref validation, governed result paging, and QueryExecuteRequest.Validate/ValidateShape — the pre-lookup shape gates split at the engine boundary: ValidateShape is engine-agnostic (bounded UTF-8/NUL-free statement, non-negative maxRows, pagination shape, optional verbatim 64-char UTF-8/NUL-free clientExecutionId key with no normalization or UUID requirement) while Validate adds the legacy fail-closed database/schema rule kept for non-PG dispatch; the response carries the optional `context` echo (resolved database+schema, PG only). T10-C: QueryExecutionListItem mixed-history row (kind discriminant, null-ID claim entries, internal claim bookkeeping), QueryExecutionViewStatus derived running/unknown display states (never persistable), typed-actor/database/clientExecutionId list filters, and cursor v2 ({v,t,k,r,q} with execution/claim kind + stable ref + filter hash — v1 payloads decode-reject) |
| query_connection_test_result.go | Fixed result status for credential connection probes |
| query_credential.go | Phase 38A query credential metadata request/response/runtime-status types (`QueryCredentialBatchStatusResponse`, `MaxQueryCredentialBatchTargets = 100`) + Validate (metadata only; never DSN/password); status/resolved records carry the (resourceId, database) connection identity and pinned defaultSchema; ValidateConnectionIdentity enforces the engine-keyed identity shape (PG requires database+schema) |
| query_disclosure.go | Phase 38Q governed result-disclosure policy: ResultDisclosureMode enum + Validate, ResultDisclosurePolicy (five-part canonical key incl. schemaName), ResultDisclosurePolicyUpsertRequest + Validate (engine-agnostic shape), ValidateIdentifierShape (shared required/length/NUL rule for upsert and scope-only paths such as delete), ValidateLegacyScopeIdentifier (the ASCII rule the service applies to non-schema engines), ResultDisclosurePolicyListQuery |
| query_saved_statement.go | Phase 38W governed saved statements: immutable scopes, typed parameter definitions, connection-scope (database/schema) request + persistence fields with optional connection-name width validation, template-execution request/limits incl. validateExecutionRequestKey-governed optional verbatim clientExecutionId claim key (non-empty occupies a (target,key) claim; empty stays keyless), the JSON-invisible `ScopeDatabase` carrying the handler-parsed `?database=` selector the service arbitrates per engine (T12), and list response types |
| related_record_navigation.go | Phase 38J governed FK related-record navigation contract: source identity bounds (required database/object/foreignKey, kind must be "table", source.schema is the pinned-schema segment — required for PostgreSQL under its wired capability and service fail-closed for engines without schema namespaces), ordered localValues shape (non-empty, bounded count/length — empty strings stay valid as byte-equality locators), non-negative maxRows + server ClampMaxRows, validateExecutionRequestKey-governed optional verbatim clientExecutionId claim key, and the response carrying bounded result data plus safe relation metadata — T12 adds `sourceSchema`/`referencedSchema` (PG relation identities reported separately from the fixed connection database) and the optional `context` execution-scope echo — never SQL, bound values, DSN, or raw driver errors |
| query_explain.go | Governed Explain v1 request/response contract (ExplainFormatVersion, ExplainEngine mysql/postgresql, ExplainRequest statement+database+schema): ExplainNode carries finite operation/access enums — including the distinct `hash_join`/`merge_join` operations — plus an optional bounded `label` (engine planner vocabulary only, ≤64 bytes), numeric `startupCost`/`totalCost` estimates, `estimatedRows`, and `usesIndex`; ExplainRisk finite codes; fixed audit outcomes — bounded `relation`/`index` identifiers (≤128 bytes, no control chars) are part of the contract; predicates and literals are never part of the contract |
| query_workspace.go | Bounded one-row-per-owner worksheet aggregate with optimistic version requests, control-free metadata, and opaque statement preservation |
| query_workspace_test.go | Workspace bounds/opaque-SQL tests and full-statement history JSON omission coverage |
| resource_test.go | Validation and dictionary completeness tests |
| health_observation_test.go | Freshness time-boundary contract tests |
| query_execution_claim.go | G9 execution-claim protocol types (T10-A + T10-C): QueryExecutionClaimInput admission record (target/key/typed identity/database/schema/64-char ASCII-hex digest/claimed_at plus the resolved attempt_timeout_ms budget recorded at admission — positive on every new claim, NULL on pre-T10-C rows which derive unknown as an evidence gap, never an invented expiry), persisted QueryExecutionClaim occupancy row, and QueryExecutionClaimView single-snapshot claim+terminal-execution read model — internal only, no client JSON contract; the public claim sentinels live here so service never imports the mysql package |
| query_execution_test.go | User/machine execution-identity, environment-policy, credential_ref, stored-status (cancelled admitted, derived running/unknown rejected), remote-state, client-execution-id bound, and governed-result-paging validation tests |
| query_credential_test.go | Runtime-status and upsert-request validation tests (fail-closed enum, all-environments confirmation) |
| query_disclosure_test.go | Disclosure-mode and upsert-request validation tests (fail-closed mode, engine-agnostic identifier shape incl. NUL rejection and wide PostgreSQL names, legacy ASCII scope rule) |
| query_saved_statement_test.go | Saved-statement scope, create, and update request validation tests (fail-closed scope, name bounds/control chars, statement size) |
| alert_integration.go | Inbound alert integration (`CHAR(43)` base64url key, `chai_` secret prefix, provider allowlist, priority ceiling clamping, safe `https?://` URL validation, bounded 64-label sanitization), bounded 7-day alert silences, and ingest result types |
| incident.go | Operational incident lifecycle states/severities, denormalized immutable scope columns, server-fingerprinted alert views, timeline events, generic `incident_links`, and live read-time `{id, restricted: true}` redaction stubs for correlated CIs and shared investigations |
| oncall.go | Civil-time on-call schedule, versioned rotation member, half-open UTC override, timeline/current evaluation, and multi-tier escalation policy/step/state domain types and validators |
| blast_radius.go | Per-relation topology blast-radius impact kinds (`root`/`hard`/`failover`/`degraded`/`risk`), edge provenance (`manual`/`git_catalog_sync`), visible-only summaries, and `{id, resourceType, restricted: true}` boundary stub contract |
| probe_config.go | Admin-governed typed read-only probe config (`tcp`/`http`/`https`/`dns`/`tls`) types and strict path/port/status/SNI validators |

## Exports

`QuerySavedStatementCreateRequest`, `QuerySavedStatementUpdateRequest` and `QuerySavedStatementExecuteRequest` carry the current ClickHouse generation for personal saved queries. `PersonalOnly` scopes repository listing to the owner.

`ExplainRequest.ClickHouseGeneration` pins ClickHouse Explain to its approval. A MergeTree read may report a safe-integer `primaryKeyGranules` selected/initial pair.

`QueryTarget.ClickHouseGeneration` binds a fresh user's worksheet Run to its advertised generation via `QueryExecuteRequest.ClickHouseGeneration`.

`QueryTargetAvailableActions.ClickHousePreview` advertises the actor-specific preview catalog independently of SQL Run; omitted when unavailable.
- All domain structs (Resource, ResourceRelation, Completeness, AuditEvent, etc.)
- `HealthObservation`, `HealthFreshness`, and `HealthObservation.FreshnessAt()`
- `AuditChange`, `AuditChangeOperation`, and add/update/remove constants for extensible inventory evidence; `AuditEvent.Actor` is the privacy-safe user/machine label and `AuditListQuery` carries optional target-resource environment filtering
- `EffectiveValue` and `ValueProvenance` for effective CI projections
- Type constants and validation methods, including `ResourceOrigin`
- `ResourceTypeDictionary()`, `RelationTypeDictionary()`, `LifecycleStatusDictionary()`, `HealthStatusDictionary()`
- `QueryEnvironmentPolicy.Validate()`, `ValidateCredentialRef()` (query sandbox credential policy)
- `QueryCredentialRuntimeStatus.Validate()` / `.IsResolved()`, `QueryCredentialUpsertRequest.Validate()` (Phase 38A credential metadata contract)
- `ResultDisclosureMode.Validate()`, `ResultDisclosurePolicyUpsertRequest.Validate()`, `ValidateLegacyScopeIdentifier()` (Phase 38Q governed result-disclosure policy)
- `QuerySavedStatementScope.Validate()`, typed parameter definitions, `QuerySavedStatementCreateRequest.Validate()`, `QuerySavedStatementUpdateRequest.Validate()`, `QuerySavedStatementExecuteRequest.Validate()` + `MaxQuerySavedStatementExecuteValuesSize` (Phase 38W governed saved statements)
- `QueryWorkspaceWorksheet`, `QueryWorkspace`, and `QueryWorkspacePutRequest.Validate()` for bounded opaque worksheet persistence without query guarding or target lookup
- `QueryExecutionRecord.FullStatement` / `HasFullStatement` as internal-only persistence data, server-computed public `CanRestore`, and `QueryExecutionStatementResponse` as the dedicated owner-reuse shape
- `NamedInventoryView`, personal/shared scopes, state/request types, and validation for reusable inventory presentation state
- `MachinePrincipal`, `MachineCredential`, safe `MachinePrincipalListItem`/`MachineCredentialLifecycle` (with optional read-only `Scopes`) projections, the eleven closed `MachineScope` values (including `deployments:write`, `investigations:read`, `investigations:draft`), `NormalizePersonalMachineScopes`, `IsPersonalOnlyMachineScope`, and bounded expiry normalization
- `CollectorScan`, `CollectorScanLedgerEntry`, `CollectorCIState`, `CollectorPresence`, `Resource.CollectorPresenceTruncated`, and `ApplyCollectorScan()` for capped complete-scan Missing transitions, truthful bounded per-principal reads, and retry matching
- `ValidatePagination()`, `QueryExecutePaginationRequest`, `QueryExecutePaginationResponse`, `AllowedPageSizes` (Phase 38S governed query-result paging)
- `SchemaDiffRequest`, `NormalizeSchemaDiffTableNames()`, `SchemaDiffResponse`, `SchemaDiffCreateChangeRequest` (v1.10.0 / v1.10.1): preserves exact identifier bytes (including leading/trailing whitespace in quoted PostgreSQL identifiers) while rejecting empty, control, invisible-format, or oversized names; enforces bounded `<= 200` `tableNames[]` and strict mutual exclusion between `selectedStatementOrdinal` and `selectedCombinedTable`.

## Phase 38S governed query-result paging

`QueryExecuteRequest.Pagination` is optional. When present, the request carries a
1-based `page` and a `pageSize` from `AllowedPageSizes`, which is currently
`[5, 10, 25, 50, 100]`. When pagination is omitted, execute keeps its existing
single-response behavior.

`ValidatePagination` checks the page number, supported page size, and checked
page-window arithmetic. The service-layer guard additionally rejects a page
whose offset begins at or beyond the effective server-owned row cap. The server
owns the page window and cap, so callers do not supply rewritten SQL or a
client-controlled window boundary.

`QueryExecutePaginationResponse` reports only the requested page, page size, and
whether adjacent pages exist. It does not report totals or snapshot identifiers.
Each result page is a fresh governed execution with target access, credential,
statement guard, disclosure policy, timeout, row cap, history, and audit checks.
Result rows are not persisted, and paging does not create a result snapshot.

Metadata statements such as `SHOW`, `DESCRIBE`, and typed `EXPLAIN` remain a
single response even if a pagination block is supplied. Pagination applies to
bare `SELECT` statements only.

## Dependencies
- Upstream: none (this is the base layer)
- Downstream: consumed by service, repository, and api layers

## Update Rule
If types, constants, or validation logic change, update this file.
