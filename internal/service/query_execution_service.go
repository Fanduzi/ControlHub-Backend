// Package service provides business logic for the Phase 37/38S read-only query sandbox.
package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// Sentinel errors mapped by the handler to controlled HTTP responses. No guard,
// policy, credential, or target-database validation issue should map to 500.
var (
	ErrQueryValidationFailed  = errors.New("query validation failed")
	ErrQueryNotAllowed        = errors.New("query not allowed")
	ErrQueryTargetNotFound    = errors.New("query target not found")
	ErrQueryExecutionNotFound = errors.New("query execution not found")
	ErrQueryTimeout           = errors.New("query timed out")
	ErrQueryBackendFailure    = errors.New("query backend error")
)

// ErrQueryResultTooLarge is returned by the executor when a result set exceeds
// the configured column/cell/payload caps. The service maps it to a controlled
// 400 (validation_failed), never a 500.
var ErrQueryResultTooLarge = errors.New("query result exceeds configured limits")

// ErrQueryRateLimited is returned when an engine's Run load protection refuses
// an attempt before contacting the backend. The service maps it to a controlled
// 429 (query_rate_limited) with Retry-After, and records a rejected attempt.
var ErrQueryRateLimited = errors.New("query rate limited")

// ErrQueryIndexRequired is returned by governed engines whose admission rule
// requires an index-backed plan; it maps to HTTP 400 (query_index_required)
// and records a rejected attempt.
var ErrQueryIndexRequired = errors.New("query requires an index-backed plan")

// Navigation-specific sentinel errors. They reuse the handler error mapping
// (ErrQueryValidationFailed → 400, ErrQueryTargetNotFound → 404, etc.) but
// carry distinct messages for navigation failures.
var (
	ErrNavigationSourceNotFound = errors.New("navigation source object or foreign key not found")
	ErrNavigationValueMismatch  = errors.New("localValues count does not match foreign key column count")
)

// errPersistAttempt is returned when an attempt cannot be recorded to history or
// audit. Phase 37 guarantees every attempt is recorded, so a recording failure
// is surfaced as a controlled backend failure (502) rather than a silent
// success. The error carries no database internals.
var errPersistAttempt = fmt.Errorf("%w: could not record query attempt", ErrQueryBackendFailure)

// Execution limits. Default is 5s/500 rows; production is tighter at 3s/100 rows.
const (
	defaultQueryTimeout    = 5 * time.Second
	productionQueryTimeout = 3 * time.Second
	productionHardMaxRows  = 100
)

// evidencePersistenceWindow is the fixed two-second Evidence Persistence
// Window (Issue #35): the maximum time an Evidence-Bearing Query Attempt's
// Execution Evidence Pair write may take. The write runs in its own bounded
// context detached from request cancellation and deadline — a client disconnect
// can never drop terminal evidence — and is a single synchronous attempt with
// no retry, queue, worker, or disk buffer.
const evidencePersistenceWindow = 2 * time.Second

type executionEvidenceKind string

const (
	executionEvidenceQuery      executionEvidenceKind = "query"
	executionEvidenceNavigation executionEvidenceKind = "navigation"
)

// QueryExecutionRepository persists query execution history and audit events and
// reads credential metadata. The concrete MySQL implementation lives in
// internal/repository/mysql/query_execution_repository.go.
//
// InsertExecutionWithAudit is the repository-owned atomic Execution Evidence
// Pair (Issue #34): one transaction commits the history row and its fixed
// audit event together — query.executed for core execution (ordinary, paged,
// template) and related_record_navigation for related-record navigation
// (Issue #36). Every Evidence-Bearing Query Attempt must route through it; the
// standalone InsertExecution single-write seam is removed (Issue #36).
// InsertAuditEvent below is the audit-ONLY write for operations that
// intentionally create no execution-history row (explain, schema reads);
// governed execution and navigation never call it.
type QueryExecutionRepository interface {
	// GetCredential reads one connection's credential row by composite key
	// (resourceID, databaseName); '' addresses the legacy MySQL/TiDB row.
	GetCredential(ctx context.Context, resourceID uint64, databaseName string) (model.QueryCredentialMetadata, error)
	ListExecutions(ctx context.Context, q model.QueryExecutionListQuery) ([]model.QueryExecutionListItem, int, error)
	// InsertAuditEvent is the audit-ONLY write for operations that intentionally
	// create no execution-history row (explain, schema reads). Governed query
	// execution and related-record navigation never call it — every
	// Evidence-Bearing Query Attempt routes through InsertExecutionWithAudit
	// (Issue #36).
	InsertAuditEvent(ctx context.Context, actorUserID uint64, targetResourceID uint64, eventType string, result string) error
	InsertExecutionWithAudit(ctx context.Context, rec model.QueryExecutionRecord, eventType, result string) (uint64, error)
	QueryEvidencePersistenceFailures() int64
}

type queryExecutionStatementReader interface {
	GetSuccessfulExecutionStatement(ctx context.Context, executionID, targetResourceID, actorUserID uint64) (model.QueryExecutionStatementResponse, error)
}

// QueryCredentialResolver resolves a validated credential_ref to a DSN. It must
// validate the ref first and fail closed (no env lookup) on an invalid ref. The
// resolved DSN must never appear in an error, log, or response.
type QueryCredentialResolver interface {
	Resolve(ctx context.Context, credentialRef string) (string, error)
}

// QueryDatabaseExecutor runs a guarded SELECT against a target database under
// the provided context and returns the bounded result. It enforces column,
// cell, and payload caps and returns ErrQueryResultTooLarge when they are hit.
type QueryDatabaseExecutor interface {
	Query(ctx context.Context, dsn string, guarded GuardedQuery) (QueryDatabaseResult, error)
	// QueryTemplate executes only a compiler-produced guarded template statement.
	// It is not a generic parameterized-query API.
	QueryTemplate(ctx context.Context, dsn string, statement GuardedTemplateStatement) (QueryDatabaseResult, error)
	// QueryRelatedRecords runs a parameterized SELECT built exclusively for
	// related-record navigation. The SQL string is constructed by the service
	// from trusted identifiers only; values are bound via database/sql
	// placeholders (?). This method is not a generic parameterized-query API and
	// cannot be used for normal execution.
	QueryRelatedRecords(ctx context.Context, dsn string, input RelatedRecordsQueryInput) (QueryDatabaseResult, error)
}

// RelatedRecordsQueryInput is the narrow, navigation-only executor input. It
// carries only service-generated SQL and bound local values; it never carries
// referenced identifiers from the request, DSN, credentials, or raw SQL from the
// browser.
type RelatedRecordsQueryInput struct {
	Statement string
	Values    []any
	Limit     int
}

// QueryDatabaseResult is the bounded result set returned by the executor.
type QueryDatabaseResult struct {
	Columns   []model.QueryResultColumn
	Rows      [][]any
	RowCount  int
	Truncated bool
	// CellTruncated is the executor-produced per-cell truncation matrix
	// aligned with Rows (T8 contract seam). Nil means the producer emitted no
	// per-cell information — distinct from a delivered all-false matrix.
	CellTruncated [][]bool
}

// Clock abstracts time so execution durations and timestamps are deterministic
// in tests.
type Clock interface {
	Now() time.Time
}

// QueryDisclosurePlanner resolves and applies result-disclosure policies for a
// single query execution. The concrete *QueryDisclosureService satisfies this
// interface; tests substitute a lightweight fake.
type QueryDisclosurePlanner interface {
	Preflight(ctx context.Context, dsn string, targetResourceID uint64, guarded GuardedQuery) (DisclosurePlan, error)
	PreflightRelatedRecords(ctx context.Context, dsn string, targetResourceID uint64, referencedDatabase string, referencedTable string) (DisclosurePlan, error)
	Apply(plan DisclosurePlan, columns []model.QueryResultColumn, rows [][]any) ([]model.QueryResultColumn, [][]any, error)
}

// QueryExecutionService orchestrates guarded read-only SELECT execution: it
// gates on target/policy/credential, guards the statement, resolves the
// credential, executes under a bounded timeout, and records history + audit for
// every attempt. The DSN/password never leaves the resolve→execute path.
type QueryExecutionService struct {
	personalBudget PersonalQueryBudget
	targets        QueryTargetRepository
	executions     QueryExecutionRepository
	credentials    QueryCredentialResolver
	executor       QueryDatabaseExecutor
	guard          *QueryGuard
	clock          Clock
	access         *TargetAccessResolver
	inspector      QuerySchemaInspector
	disclosure     QueryDisclosurePlanner
	// statements and compiler are wired via WithTemplateExecution for the
	// saved-statement (template) execution route; nil until then.
	statements QuerySavedStatementReader
	compiler   *TemplateStatementCompiler
	// pgPolicies is the five-part disclosure reader for the keyed PG entry;
	// wired via WithPGClaimOrchestration, nil until then.
	pgPolicies     QueryDisclosureReader
	personalSchema PersonalSchemaRepository
	// pgOutcomeFn runs one governed PG disclosure outcome for the keyed
	// entry — production ExecutePGGovernedDisclosedOutcome by default. Tests
	// inject inconsistent (result, evidence, error) triples to prove the
	// pre-finalize consistency gate fails closed.
	pgOutcomeFn func(context.Context, PGDisclosureInput) (*PGDisclosedResult, *PGAttemptEvidence, error)
	// pgNavPrepare is the navigation entry's fixed metadata preparation —
	// the production constructor installs preparePGNavigation, which runs
	// the one bounded READ ONLY FK-mapping probe before claim.
	pgNavPrepare pgNavPrepareFunc
	// pgHTTPEntries is the construction-time capability that lets the three
	// HTTP-facing methods dispatch postgresql-engine targets into the keyed
	// PG orchestration entries. False is the default-off release gate: every
	// non-enabled instance keeps the legacy fail-closed behavior — the
	// engine gate denies the attempt and the connection-scope request
	// fields stay rejected. It is set only by WithPGHTTPEntries and can
	// never be opened by request fields, roles, or target labels.
	pgHTTPEntries  bool
	webhooks       GovernanceWebhookEmitter
	pgLockEvidence bool
	clickHouse     *CHPreview
	redisWorksheet *RedisWorksheet
	mongoWorksheet *MongoWorksheet
	activeQueries  *ActiveQueryRegistry
	poolCache      *TargetPoolCache
}

// QueryEvidencePersistenceFailures exposes the dimensionless persistence-
// failure counter through the service layer (Issue #34), keeping the api
// layer free of repository imports.
func (s *QueryExecutionService) QueryEvidencePersistenceFailures() int64 {
	return s.executions.QueryEvidencePersistenceFailures()
}

// NewQueryExecutionService wires the service. targets is reused from the query
// target read model to look up the target under execution. inspector is used
// for FK metadata resolution in related-record navigation.
func NewQueryExecutionService(
	targets QueryTargetRepository,
	executions QueryExecutionRepository,
	credentials QueryCredentialResolver,
	executor QueryDatabaseExecutor,
	guard *QueryGuard,
	clock Clock,
	inspector QuerySchemaInspector,
	disclosure QueryDisclosurePlanner,
) *QueryExecutionService {
	return &QueryExecutionService{
		targets:       targets,
		executions:    executions,
		credentials:   credentials,
		executor:      executor,
		guard:         guard,
		clock:         clock,
		access:        NewTargetAccessResolver(targets, executions, credentials),
		inspector:     inspector,
		disclosure:    disclosure,
		pgOutcomeFn:   ExecutePGGovernedDisclosedOutcome,
		pgNavPrepare:  preparePGNavigation,
		activeQueries: NewActiveQueryRegistry(),
	}
}

// WithPGHTTPEntries installs the construction-time PostgreSQL HTTP
// capability: the three HTTP-facing methods dispatch postgresql-engine
// targets into the keyed PG orchestration entries (ExecutePGClaimed,
// ExecutePGSavedStatementClaimed, NavigatePGRelatedRecordsClaimed). It is a
// release gate only — connection enabled state, environment policy,
// credential binding, guards, disclosure, and evidence gates all still
// apply, and it never widens user/machine privileges. Production assembly
// does not call it; the integration fixture enables it explicitly so real
// HTTP traffic can exercise the governed chain. The receiver is mutated;
// one service instance is exactly one capability verdict.
func (s *QueryExecutionService) WithPGHTTPEntries() *QueryExecutionService {
	s.pgHTTPEntries = true
	return s
}

// WithWebhookEmitter attaches a non-blocking governance webhook dispatcher for
// administrative query kill notifications.
func (s *QueryExecutionService) WithWebhookEmitter(emitter GovernanceWebhookEmitter) *QueryExecutionService {
	s.webhooks = emitter
	return s
}

// WithPGLockEvidence enables bounded observations and review in the non-production assembly.
func (s *QueryExecutionService) WithPGLockEvidence() *QueryExecutionService {
	s.pgLockEvidence = true
	return s
}

// WithTargetPoolCache enables bounded target connection pool reuse for
// PostgreSQL executions, navigation probes, and disclosure/personal schema reads.
func (s *QueryExecutionService) WithTargetPoolCache(cache *TargetPoolCache) *QueryExecutionService {
	s.poolCache = cache
	if cache != nil {
		s.pgNavPrepare = func(ctx context.Context, cfg *pgx.ConnConfig, database string, source model.RelatedRecordNavigationSource, timeout time.Duration) (*pgNavigationBinding, error) {
			return preparePGNavigationPooled(ctx, cache, cfg, database, source, timeout)
		}
	}
	return s
}

// pgDispatchTarget reads the minimal target metadata the engine dispatch
// needs — identity only, never a DSN, credential, claim, or connection. The
// read is separate from governed access resolution: it cannot open a
// database connection or occupy a key. An unreadable target fails the
// request before any engine decision.
func (s *QueryExecutionService) pgDispatchTarget(ctx context.Context, targetID uint64) (model.QueryTarget, error) {
	target, err := s.access.findTarget(ctx, targetID)
	if err != nil {
		return model.QueryTarget{}, ErrQueryTargetNotFound
	}
	return target, nil
}

// Execute runs one guarded SELECT for a target and records the attempt. It
// returns a response on success or a sentinel error otherwise. Every reachable
// outcome (rejected, failed, timeout, success) is persisted to history + audit;
// if a recording write fails the request is surfaced as a controlled
// ErrQueryBackendFailure rather than a silent success — Phase 37 never reports
// an unaudited attempt as complete. The actor is taken from the verified token
// by the caller, never from the request body.
func (s *QueryExecutionService) Execute(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	// Shape and typed-identity validation run before any lookup: a malformed
	// request consumes no claim key, reads no credentials, and writes no
	// evidence pair.
	if err := identity.Validate(); err != nil {
		return model.QueryExecuteResponse{}, fmt.Errorf("%w: invalid execution identity", ErrQueryValidationFailed)
	}
	if targetID == 0 {
		return model.QueryExecuteResponse{}, fmt.Errorf("%w: target id is required", ErrQueryValidationFailed)
	}
	if err := req.ValidateShape(); err != nil {
		return model.QueryExecuteResponse{}, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	if identity.PersonalOwnerID != 0 {
		return s.executePersonal(ctx, identity, targetID, req)
	}
	return s.executeGoverned(ctx, identity, targetID, req)
}

func (s *QueryExecutionService) executeGoverned(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, req model.QueryExecuteRequest) (model.QueryExecuteResponse, error) {
	// Dispatch only after resolving the trusted target engine.
	if s.pgHTTPEntries || s.clickHouse != nil || s.redisWorksheet != nil || s.mongoWorksheet != nil {
		target, terr := s.pgDispatchTarget(ctx, targetID)
		if terr != nil {
			return model.QueryExecuteResponse{}, terr
		}
		if identity.PersonalOwnerID != 0 && !eligiblePersonalTarget(target, s.pgHTTPEntries) {
			return s.reject(ctx, target, identity, nil, "query_not_allowed", "personal query target unavailable", ErrQueryNotAllowed, s.clock.Now())
		}
		if req.MongoSnapshot != "" && target.ConnectionContext.Engine != "mongodb" {
			return model.QueryExecuteResponse{}, ErrQueryValidationFailed
		}
		if target.ConnectionContext.Engine == "clickhouse" && s.clickHouse != nil {
			return s.clickHouse.executeWorksheet(ctx, identity, target, req)
		}
		if target.ConnectionContext.Engine == "redis" && s.redisWorksheet != nil {
			return s.redisWorksheet.execute(ctx, identity, target, req)
		}
		if target.ConnectionContext.Engine == "mongodb" && s.mongoWorksheet != nil {
			return s.mongoWorksheet.execute(ctx, identity, target, req)
		}
		if req.ClickHouseGeneration != "" || req.MongoSnapshot != "" {
			return model.QueryExecuteResponse{}, ErrQueryValidationFailed
		}
		if s.pgHTTPEntries && isPGEngine(target.ConnectionContext.Engine) {
			return s.executePGHTTP(ctx, identity, target, req)
		}
	} else if req.ClickHouseGeneration != "" || req.MongoSnapshot != "" {
		return model.QueryExecuteResponse{}, ErrQueryValidationFailed
	}
	if err := req.Validate(); err != nil {
		return model.QueryExecuteResponse{}, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}
	// The request belongs to this attempt: take value snapshots of the
	// caller-owned mutable fields before any external call so nothing the
	// caller does to its slice or pagination struct can reach the claim
	// digest, the guard, or the post-finalize delivery gate.
	req.Capabilities = append([]string(nil), req.Capabilities...)
	if req.Pagination != nil {
		pagination := *req.Pagination
		req.Pagination = &pagination
	}
	start := s.clock.Now()

	// Resolve governed target access. The resolver performs: target lookup,
	// engine check, credential validation, policy enforcement, secret
	// resolution, and DSN binding validation — the same checks that
	// InspectCredentialRuntime performs so the two paths never drift.
	access, err := s.access.Resolve(ctx, identity.ID, targetID)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			// Unknown target: no history row (no valid target to attribute it to).
			return model.QueryExecuteResponse{}, err
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			// access.Target is populated even on denial so we can record the
			// rejected attempt. The message is a fixed, leak-free string.
			return s.reject(ctx, access.Target, identity, nil, "query_not_allowed", accessErr.Error(),
				fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErr.Error()), start)
		}
		return model.QueryExecuteResponse{}, err
	}

	target := access.Target
	if identity.PersonalOwnerID != 0 && !eligiblePersonalTarget(target, false) {
		return s.reject(ctx, target, identity, nil, "query_not_allowed", "personal query target unavailable", ErrQueryNotAllowed, start)
	}

	// maxRows is always the overall release cap; the guard owns the 0-default
	// and hard-cap clamping for both paged and non-paged execution. Resolve it
	// fully here so the claim digest and the guard agree on one number.
	maxRows := s.guard.effectiveMaxRows(clampProductionMaxRows(target.ConnectionContext.Environment, req.MaxRows))

	var page, pageSize int
	if req.Pagination != nil {
		page, pageSize = req.Pagination.Page, req.Pagination.PageSize
	}

	// Claim admission runs BEFORE the full guard: a non-empty client key
	// occupies the (target, key) slot once, with empty MySQL/TiDB connection
	// scope and the resolved attempt budget. Keyless requests admit without
	// touching the claim store; every post-claim outcome — rejection,
	// failure, timeout, success — is the sole claimant's keyed finalize.
	attempt := newMySQLExecutionAttempt(s, target, identity, mysqlEntryOrdinary, start)
	timeout := defaultQueryTimeout
	if isProductionEnvironment(target.ConnectionContext.Environment) {
		timeout = productionQueryTimeout
	}
	if err := attempt.admit(ctx, req.ClientExecutionID, s.mysqlOrdinaryDigest(req, maxRows), timeout); err != nil {
		return model.QueryExecuteResponse{}, err
	}

	var guarded GuardedQuery
	if req.Pagination != nil {
		guarded, err = s.guard.GuardPaginatedSelect(req.Statement, page, pageSize, maxRows)
		if errors.Is(err, ErrQueryPaginationNotApplicable) {
			guarded, err = s.guard.Guard(req.Statement, maxRows)
		}
	} else {
		guarded, err = s.guard.Guard(req.Statement, maxRows)
	}
	if err != nil {
		// The guard error is structural (SQL shape) and carries no DSN, so it is
		// safe to surface as the validation message.
		return attempt.reject(ctx, &guarded, "validation_failed", err.Error(),
			fmt.Errorf("%w: %v", ErrQueryValidationFailed, err))
	}

	// The remaining governed chain — disclosure preflight, timed execution,
	// disclosure apply, history/audit persist, post-finalize delivery gate,
	// and response build — is shared with template execution so the two
	// paths cannot drift.
	return s.executeGuardedChain(ctx, attempt, access.dsn, &guarded,
		func(execCtx context.Context, dsn string) (QueryDatabaseResult, error) {
			return s.executor.Query(execCtx, dsn, guarded)
		}, req.Capabilities, page, pageSize)
}

// clampProductionMaxRows applies the tighter production release cap before the
// guard applies its own default/hard-cap clamping. It is shared by Execute and
// ExecuteSavedStatement so the cap policy cannot drift.
func clampProductionMaxRows(environment string, requested int) int {
	if isProductionEnvironment(environment) && (requested == 0 || requested > productionHardMaxRows) {
		return productionHardMaxRows
	}
	return requested
}

// executeGuardedChain runs the post-guard governed chain: disclosure preflight,
// a timed executor run, disclosure apply, the history/audit persist, and the
// shared post-finalize result-delivery gate, then builds the response. It is
// shared by Execute and ExecuteSavedStatement so template execution reuses the
// exact ordinary execution chain per page. capabilities is the client's
// declared result-contract capability set, checked only after the success
// evidence pair is durably written.
func (s *QueryExecutionService) executeGuardedChain(
	ctx context.Context,
	attempt *mysqlExecutionAttempt,
	dsn string,
	guarded *GuardedQuery,
	run func(execCtx context.Context, dsn string) (QueryDatabaseResult, error),
	capabilities []string,
	page, pageSize int,
) (model.QueryExecuteResponse, error) {
	target := attempt.target
	// Disclosure preflight: resolve column provenance and check policies.
	// Blocks if any projected column lacks an exact disclosure policy.
	plan, err := s.disclosure.Preflight(ctx, dsn, target.ResourceID, *guarded)
	if err != nil {
		// A genuine public disclosure-policy rejection stays rejected. A
		// canceled or deadline-expired disclosure read (blended into the same
		// blocked wrap by the disclosure service) is NOT a policy rejection —
		// it is a terminal failed/timeout client-cancellation or deadline
		// outcome and must reach the shared atomic evidence path (Issue #35).
		if errors.Is(err, ErrQueryDisclosureBlocked) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return attempt.reject(ctx, guarded, "query_result_disclosure_blocked", "query blocked by result disclosure policy",
				fmt.Errorf("%w: %w", ErrQueryNotAllowed, ErrQueryDisclosureBlocked))
		}
		// All other post-target disclosure terminal failures record fixed safe
		// failed or timeout evidence and surface the existing controlled error.
		return attempt.recordTerminalOutcome(ctx, guarded, err)
	}

	timeout := defaultQueryTimeout
	if isProductionEnvironment(target.ConnectionContext.Environment) {
		timeout = productionQueryTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	unregister := s.registerActiveQuery(ctx, target, attempt.identity, mysqlDatabaseName(dsn), "", cancel)
	defer unregister()

	result, err := run(execCtx, dsn)
	unregister()
	if err != nil {
		return attempt.recordTerminalOutcome(ctx, guarded, err)
	}

	// Producer evidence check before disclosure: the executor's own
	// columns/rows/matrix must be internally consistent before Apply runs —
	// the real Apply classifies row-width corruption as a policy refusal, so
	// letting it see malformed producer evidence would record rejected instead
	// of the failed internal fault this is (T8-B-R1).
	if err := validateCellTruncatedMatrix(len(result.Columns), result.Rows, result.CellTruncated); err != nil {
		return attempt.recordTerminalOutcome(ctx, guarded, err)
	}

	columns, rows, applyErr := s.disclosure.Apply(plan, result.Columns, result.Rows)
	if applyErr != nil {
		if inv, ok := s.disclosure.(interface{ InvalidateTargetSchemaCache(uint64) }); ok {
			inv.InvalidateTargetSchemaCache(target.ResourceID)
		}
		return attempt.recordTerminalOutcome(ctx, guarded, applyErr)
	}
	result.Columns = columns
	result.Rows = rows

	// Success: the shared finalize validates the post-Apply producer matrix,
	// takes the coordinator-owned delivery snapshot, writes the success
	// record exactly once, and runs the post-finalize capability gate against
	// the owned copy. Persistence failure wins over capability refusal and
	// never yields a success response, so execID is non-zero from here on.
	rec := attempt.buildAttemptRecord(guarded, model.QueryExecutionSuccess, 0, "", "")
	owned, execID, ferr := attempt.finalizeSuccess(ctx, rec, result, capabilities)
	if ferr != nil {
		return model.QueryExecuteResponse{}, ferr
	}

	var pagination *model.QueryExecutePaginationResponse
	if guarded.Paginated {
		offset := (page - 1) * pageSize
		// ResultLimit is the guard-owned effective window; when the release cap
		// truncates the requested pageSize, report the real window instead of
		// overstating what was released.
		pagination = &model.QueryExecutePaginationResponse{
			Page:            page,
			PageSize:        guarded.ResultLimit,
			HasPreviousPage: page > 1,
			HasNextPage:     owned.Truncated && offset+guarded.ResultLimit < guarded.LimitApplied,
		}
	}

	return model.QueryExecuteResponse{
		ExecutionID:      execID,
		Status:           model.QueryExecutionSuccess,
		TargetResourceID: target.ResourceID,
		Engine:           target.ConnectionContext.Engine,
		Columns:          owned.Columns,
		Rows:             owned.Rows,
		RowCount:         owned.RowCount,
		CellTruncated:    owned.CellTruncated,
		Truncated:        owned.Truncated,
		DurationMs:       s.clock.Now().Sub(attempt.start).Milliseconds(),
		LimitApplied:     guarded.LimitApplied,
		ExecutedAt:       s.clock.Now(),
		Pagination:       pagination,
	}, nil
}

// reject records a rejected attempt and returns the provided error. If the
// attempt cannot be recorded, it returns a controlled errPersistAttempt instead
// — Phase 37 never silently drops an unaudited rejection. The persisted
// execution id rides along with the error so a caller that charged the attempt
// can reconcile that charge against the rejection it paid for.
func (s *QueryExecutionService) reject(ctx context.Context, target model.QueryTarget, identity model.QueryExecutionIdentity, guarded *GuardedQuery, code, msg string, retErr error, start time.Time) (model.QueryExecuteResponse, error) {
	id, perr := s.persistAttempt(ctx, target, identity, guarded, model.QueryExecutionRejected, 0, code, msg, start)
	if perr != nil {
		return model.QueryExecuteResponse{}, errPersistAttempt
	}
	return model.QueryExecuteResponse{ExecutionID: id}, retErr
}

func (s *QueryExecutionService) findTarget(ctx context.Context, targetID uint64) (model.QueryTarget, error) {
	targets, _, err := s.targets.ListQueryTargets(ctx, model.QueryTargetListQuery{TargetID: targetID})
	if err != nil {
		return model.QueryTarget{}, ErrQueryTargetNotFound
	}
	for _, t := range targets {
		if t.ResourceID == targetID {
			return t, nil
		}
	}
	return model.QueryTarget{}, ErrQueryTargetNotFound
}

// classifyExecutorError maps an executor error to a history status, a sentinel
// for the handler, an audit/error code, and a client-safe message. A timeout is
// 408; an oversized result is 400 (validation); a disclosure policy block is
// 403 with HTTP sentinel ErrQueryDisclosureBlocked (Issue #48); a client
// cancellation is recorded failed/query_canceled with a fixed safe message
// (Issue #35); anything else from the target database is 502. The returned
// message is fixed and never echoes the raw executor error, which may contain
// DSN fragments from the driver.
func classifyExecutorError(err error) (model.QueryExecutionStatus, error, string, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return model.QueryExecutionTimeout, ErrQueryTimeout, "query_timeout", "query exceeded the time limit"
	case errors.Is(err, context.Canceled):
		// Client cancellation during query or disclosure work is a terminal
		// attempt outcome, recorded as failed/query_canceled with a fixed safe
		// message — the raw driver error is never persisted or returned.
		return model.QueryExecutionFailed, ErrQueryBackendFailure, "query_canceled", "query canceled"
	case errors.Is(err, ErrQueryDisclosureBackendFailure):
		// Disclosure machinery failure (inspector/read/parse infrastructure),
		// not a policy refusal: a terminal failed attempt with fixed safe
		// evidence (Issue #35 AC 4).
		return model.QueryExecutionFailed, ErrQueryBackendFailure, "query_disclosure_backend_error", "query disclosure governance failed"
	case errors.Is(err, ErrQueryResultTooLarge):
		return model.QueryExecutionRejected, ErrQueryValidationFailed, "validation_failed", "result set exceeds configured limits"
	case errors.Is(err, ErrQueryDisclosureBlocked):
		return model.QueryExecutionRejected, ErrQueryDisclosureBlocked, "query_result_disclosure_blocked", "query blocked by result disclosure policy"
	case errors.Is(err, ErrQueryRateLimited):
		// Run load protection refused before the backend was contacted: a
		// rejected attempt with the fixed rate-limit code, no remote contact.
		return model.QueryExecutionRejected, ErrQueryRateLimited, "query_rate_limited", "too many runs; try again later"
	case errors.Is(err, ErrQueryIndexRequired):
		// The engine's plan gate refused a non-index-backed statement: a
		// rejected attempt with the fixed index-required code.
		return model.QueryExecutionRejected, ErrQueryIndexRequired, "query_index_required", "query requires an index-backed plan"
	default:
		return model.QueryExecutionFailed, ErrQueryBackendFailure, "query_backend_error", "target database query failed"
	}
}

// buildRecord assembles a history record. It never includes the DSN or full
// result rows — only the digest, short preview, and outcome metadata.
func (s *QueryExecutionService) buildRecord(target model.QueryTarget, identity model.QueryExecutionIdentity, guarded *GuardedQuery, status model.QueryExecutionStatus, rowCount int, code, msg string, start time.Time) model.QueryExecutionRecord {
	rec := model.QueryExecutionRecord{
		ReservationID:    identity.ReservationID,
		TargetResourceID: target.ResourceID,
		Actor:            model.QueryExecutionActor{Kind: identity.Kind},
		Engine:           target.ConnectionContext.Engine,
		Status:           status,
		RowCount:         rowCount,
		DurationMs:       s.clock.Now().Sub(start).Milliseconds(),
		ErrorCode:        truncateString(code, 64),
		ErrorMessage:     truncateString(msg, 512),
		CreatedAt:        s.clock.Now(),
	}
	if identity.Kind == model.QueryExecutionActorUser {
		rec.ActorUserID = identity.ID
	} else {
		rec.ActorMachinePrincipalID = identity.ID
	}
	if guarded != nil {
		rec.StatementDigest = guarded.StatementDigest
		rec.StatementPreview = guarded.StatementPreview
		if identity.Kind == model.QueryExecutionActorUser && status == model.QueryExecutionSuccess {
			rec.FullStatement = guarded.OriginalStatement
		}
	}
	return rec
}

// recordTerminalOutcome classifies one post-target terminal failure (executor,
// disclosure preflight, or disclosure apply) and records its fixed-safe
// evidence through the shared atomic path, returning the controlled response
// error. The raw error — which may echo DSN fragments from the driver — is
// classified to a fixed status/code/message and never returned or persisted;
// every Evidence-Bearing Query Attempt's terminal outcome reaches the shared
// atomic evidence path (Issue #35).
func (s *QueryExecutionService) recordTerminalOutcome(ctx context.Context, target model.QueryTarget, identity model.QueryExecutionIdentity, guarded *GuardedQuery, err error, start time.Time) (model.QueryExecuteResponse, error) {
	status, sentinel, code, safeMsg := classifyExecutorError(err)
	id, perr := s.persistAttempt(ctx, target, identity, guarded, status, 0, code, safeMsg, start)
	if perr != nil {
		return model.QueryExecuteResponse{}, errPersistAttempt
	}
	return model.QueryExecuteResponse{ExecutionID: id}, fmt.Errorf("%w: %s", sentinel, safeMsg)
}

// persistAttempt records one attempt's Execution Evidence Pair (history row +
// fixed query.executed audit event) through the repository-owned atomic
// primitive and returns the committed execution id, or an error if the pair
// write fails. Unlike best-effort logging, callers treat a non-nil error as a
// controlled backend failure so the "every attempt is recorded" guarantee
// holds. The recorded message never contains the DSN. The repository owns the
// transaction; the service never composes history and audit writes (Issue #34).
//
// Issue #35: the pair write runs in a context detached from request
// cancellation/deadline and bounded to the fixed two-second Evidence
// Persistence Window, so a client disconnect or deadline expiry can never drop
// the terminal evidence. context.WithoutCancel preserves the request's trace
// values while severing the Done channel; the write is one synchronous bounded
// attempt — no retry, queue, worker, or disk buffer. A window expiry or DB
// failure still surfaces the existing controlled backend failure.
func (s *QueryExecutionService) persistAttempt(ctx context.Context, target model.QueryTarget, identity model.QueryExecutionIdentity, guarded *GuardedQuery, status model.QueryExecutionStatus, rowCount int, code, msg string, start time.Time) (uint64, error) {
	rec := s.buildRecord(target, identity, guarded, status, rowCount, code, msg, start)
	return s.persistEvidencePair(ctx, rec, executionEvidenceQuery)
}

// persistEvidencePair is the single persistence implementation for every
// Evidence-Bearing Query Attempt. The private kind selects fixed server-owned
// audit metadata; callers cannot pass request-controlled event text.
func (s *QueryExecutionService) persistEvidencePair(ctx context.Context, rec model.QueryExecutionRecord, kind executionEvidenceKind) (uint64, error) {
	windowCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()

	id, err := s.executions.InsertExecutionWithAudit(windowCtx, rec, evidenceEventType(kind), auditResultFor(rec.Status))
	if err != nil {
		return 0, err
	}
	return id, nil
}

// validateDSNBinding verifies the resolved DSN points at the selected target's
// host/port. Phase 37 must never run a query against a database other than the
// one the user selected; a credential misconfigured to another host/port is a
// fail-closed condition. The returned error never includes the DSN value.
func validateDSNBinding(dsn string, target model.QueryTarget) error {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return errDSNUnparseable
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.Net), "tcp") {
		return errDSNNotTCP
	}
	// The go-sql-driver normalizes a portless tcp address to :3306 during
	// ParseDSN (ensureHavePort), which would silently bind a `tcp(host)` DSN to
	// host:3306. Phase 37 requires the credential to name an explicit port, so
	// inspect the raw address segment and fail closed when it omits one. The
	// credential DSNs are server-controlled env values, so locating the address
	// via the net prefix is safe here.
	rawAddr, ok := rawAddressFor(dsn, cfg.Net)
	if !ok {
		return errDSNAddressMalformed
	}
	if _, portStr, splitErr := net.SplitHostPort(rawAddr); splitErr != nil || portStr == "" {
		return errDSNPortMissing
	}
	host, portStr, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return errDSNAddressMalformed
	}
	if !engineHostMatches(host, target.ConnectionContext.Host) {
		return errDSNHostMismatch
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		return errDSNPortInvalid
	}
	if port != target.ConnectionContext.Port {
		return errDSNPortMismatch
	}
	return nil
}

// rawAddressFor extracts the address segment from a MySQL DSN's `net(addr)`
// authority. It returns ok=false when the DSN carries no explicit address.
func rawAddressFor(dsn, netName string) (string, bool) {
	prefix := netName + "("
	idx := strings.Index(dsn, prefix)
	if idx < 0 {
		return "", false
	}
	rest := dsn[idx+len(prefix):]
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

// DSN-binding errors are fixed strings; they never echo the parsed DSN, which
// contains the credential password.
var (
	errDSNUnparseable      = errors.New("credential dsn is not parseable")
	errDSNNotTCP           = errors.New("credential dsn is not a tcp connection")
	errDSNAddressMalformed = errors.New("credential dsn address is not host:port")
	errDSNHostMismatch     = errors.New("credential dsn host does not match the target")
	errDSNPortMissing      = errors.New("credential dsn port is missing")
	errDSNPortInvalid      = errors.New("credential dsn port is not numeric")
	errDSNPortMismatch     = errors.New("credential dsn port does not match the target")
)

// engineHostMatches compares two host names case-insensitively after trimming.
func engineHostMatches(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// auditResultFor maps a history status to the audit_events.result vocabulary.
func auditResultFor(status model.QueryExecutionStatus) string {
	switch status {
	case model.QueryExecutionSuccess:
		return "success"
	case model.QueryExecutionTimeout:
		return "timeout"
	case model.QueryExecutionFailed:
		return "failed"
	case model.QueryExecutionCancelled:
		return "cancelled"
	default:
		return "validation_failed"
	}
}

func truncateString(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
