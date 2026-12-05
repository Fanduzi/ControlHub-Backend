// Package service provides the governed Explain service for Phase 38N.
package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
)

// Explain timeouts mirror the execute path's bounded policy. Production gets
// a tighter cap. Explain is cheaper than execute (no row scan), but the
// deadline still protects against a hung target database.
const (
	defaultExplainTimeout    = 10 * time.Second
	productionExplainTimeout = 5 * time.Second
)

// QueryExplainAuditRecorder is the narrow audit boundary for Explain. The
// single method accepts the typed ExplainAuditOutcome enum — there is no raw
// string overload, so arbitrary callers cannot inject free-form text at the
// audit boundary (Oracle P2.6).
type QueryExplainAuditRecorder interface {
	RecordExplainAttempt(ctx context.Context, actorUserID, targetResourceID uint64, outcome model.ExplainAuditOutcome) error
}

// PersonalMetadataAuditRecorder writes machine-attributed metadata audit rows
// (actor_user_id = NULL, actor_machine_principal_id = machineID).
type PersonalMetadataAuditRecorder interface {
	InsertPersonalMetadataAudit(ctx context.Context, machineID, targetID uint64, event, result string) error
}

// QueryExplainService orchestrates governed Explain: it resolves target
// access through the same path as execution, checks engine capability,
// guards the statement through the narrow SELECT-only entry, calls the typed
// Explain executor with a sealed ExplainStatement, normalizes the raw plan
// into the v1 bounded model, and records a fixed audit event. It never
// executes the bare SELECT and never creates a query_executions row.
type QueryExplainService struct {
	guard      *QueryGuard
	access     *TargetAccessResolver
	executor   QueryExplainExecutor
	normalizer *ExplainNormalizer
	clock      Clock
	audit      QueryExplainAuditRecorder

	// pgRunner/pgNormalizer are the construction-time PostgreSQL capability.
	// Nil means the default-closed production shape: postgresql targets
	// answer query_explain_not_supported. They are set only by
	// WithPGExplain, which serverboot calls under the same
	// CONTROLHUB_PG_HTTP_ENTRIES release gate as execution.
	clickHouse     *CHPreview
	pgRunner       PGExplainExecutor
	pgNormalizer   *PGExplainNormalizer
	personalBudget PersonalQueryBudget
	personalAudit  PersonalMetadataAuditRecorder
}

// NewQueryExplainService wires the service. guard is the same concrete
// *QueryGuard used by QueryExecutionService (shared parser + AST walker).
// access is the shared TargetAccessResolver. audit may be nil to disable
// audit recording (tests use this); production wires a real recorder.
func NewQueryExplainService(
	guard *QueryGuard,
	access *TargetAccessResolver,
	executor QueryExplainExecutor,
	normalizer *ExplainNormalizer,
	clock Clock,
	audit QueryExplainAuditRecorder,
) *QueryExplainService {
	return &QueryExplainService{
		guard:      guard,
		access:     access,
		executor:   executor,
		normalizer: normalizer,
		clock:      clock,
		audit:      audit,
	}
}

// WithCHExplain installs the same non-production controller gate used by worksheet Run.
func (s *QueryExplainService) WithCHExplain(preview *CHPreview) *QueryExplainService {
	s.clickHouse = preview
	return s
}

// WithPGExplain installs the construction-time PostgreSQL Explain
// capability: postgresql targets dispatch through the PG-native guard,
// connection identity, and plan normalizer. It is a release gate only —
// connection enabled state, environment policy, credential binding, the
// read-only guard, and the bounded plan contract all still apply, and it
// never widens user privileges. Production assembly enables it under the
// same CONTROLHUB_PG_HTTP_ENTRIES flag as execution; with the flag off a
// postgresql target answers query_explain_not_supported.
func (s *QueryExplainService) WithPGExplain(runner PGExplainExecutor, normalizer *PGExplainNormalizer) *QueryExplainService {
	s.pgRunner = runner
	s.pgNormalizer = normalizer
	return s
}

// WithPersonalExplain wires the per-owner personal query budget and
// machine-attributed metadata audit sink required for personal-token Explain.
// Without both wired, ExplainPersonal fails closed with ErrQueryBackendFailure.
func (s *QueryExplainService) WithPersonalExplain(budget PersonalQueryBudget, audit PersonalMetadataAuditRecorder) *QueryExplainService {
	s.personalBudget = budget
	s.personalAudit = audit
	return s
}

// Explain runs one governed EXPLAIN for a target and returns the normalized
// v1 response. The order (design line 35-46):
//
//  1. Resolve governed target access (same path as execute).
//  2. Verify the target engine supports the v1 normalizer (MySQL only).
//  3. Guard the statement through the narrow SELECT-only entry.
//  4. Call the typed Explain executor with a sealed ExplainStatement.
//  5. Normalize the raw plan into the bounded v1 model.
//  6. Record a fixed audit event (best-effort).
//
// The service holds no reference to QueryExecutionRepository and never calls
// InsertExecution — this is a structural guarantee that Explain cannot create
// a query_executions row.
func (s *QueryExplainService) Explain(ctx context.Context, actorUserID uint64, targetID uint64, req model.ExplainRequest) (model.ExplainResponse, error) {
	// Engine dispatch needs the target before the engine-specific
	// credential path is chosen: postgresql credentials are keyed by
	// (target, database), not the empty-database MySQL convention.
	target, err := s.access.ResolveTarget(ctx, targetID)
	if err != nil {
		return model.ExplainResponse{}, err
	}
	resp, outcome, runErr := s.explainTarget(ctx, actorUserID, target, req)
	if outcome != "" {
		if target.ConnectionContext.Engine == "clickhouse" && s.clickHouse != nil {
			auditCtx, cancelAudit := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
			defer cancelAudit()
			s.recordAudit(auditCtx, actorUserID, target.ResourceID, outcome)
		} else {
			s.recordAudit(ctx, actorUserID, target.ResourceID, outcome)
		}
	}
	if runErr != nil {
		return model.ExplainResponse{}, runErr
	}
	return resp, nil
}

// ExplainPersonal runs governed EXPLAIN for a personally owned machine
// credential. It enforces non-production target eligibility, per-owner call
// budgeting (1 call reserved, 0 rows settled), and machine-attributed metadata
// audit persistence before returning the normalized plan.
func (s *QueryExplainService) ExplainPersonal(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, req model.ExplainRequest) (model.ExplainResponse, error) {
	var empty model.ExplainResponse
	if identity.Kind != model.QueryExecutionActorMachine || identity.PersonalOwnerID == 0 || identity.Validate() != nil {
		return empty, ErrMachineScopeDenied
	}
	target, err := s.access.ResolveTarget(ctx, targetID)
	if err != nil {
		return empty, err
	}
	if !eligiblePersonalTarget(target, s.pgRunner != nil && s.pgNormalizer != nil) {
		return empty, ErrQueryNotAllowed
	}
	if s.personalBudget == nil || s.personalAudit == nil {
		return empty, ErrQueryBackendFailure
	}
	reservation, err := s.personalBudget.Reserve(ctx, identity.PersonalOwnerID, 1)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return empty, err
		}
		return empty, ErrQueryBackendFailure
	}
	resp, outcome, runErr := s.explainTarget(ctx, identity.PersonalOwnerID, target, req)
	if ctx.Err() != nil && runErr == nil {
		runErr = ErrQueryTimeout
		outcome = model.ExplainAuditError
	}
	evidence, cancel := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer cancel()
	settleErr := s.personalBudget.Settle(evidence, identity.PersonalOwnerID, reservation, 0, 0)
	auditOutcome := outcome
	if auditOutcome == "" || settleErr != nil {
		if runErr != nil || settleErr != nil {
			auditOutcome = model.ExplainAuditError
		} else {
			auditOutcome = model.ExplainAuditSuccess
		}
	}
	if err := s.personalAudit.InsertPersonalMetadataAudit(evidence, identity.ID, target.ResourceID, "query.explain", string(auditOutcome)); err != nil || settleErr != nil {
		return empty, ErrQueryBackendFailure
	}
	if runErr != nil {
		return empty, runErr
	}
	return resp, nil
}

func (s *QueryExplainService) explainTarget(ctx context.Context, actorUserID uint64, target model.QueryTarget, req model.ExplainRequest) (model.ExplainResponse, model.ExplainAuditOutcome, error) {
	if target.ConnectionContext.Engine == "clickhouse" && s.clickHouse != nil {
		return s.explainClickHouseTarget(ctx, actorUserID, target, req)
	}
	if req.ClickHouseGeneration != "" || req.MaxRows != 0 || req.Pagination != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryValidationFailed
	}
	if isPGEngine(target.ConnectionContext.Engine) {
		return s.explainPGTarget(ctx, target, req)
	}

	access, err := s.access.Resolve(ctx, actorUserID, target.ResourceID)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return model.ExplainResponse{}, "", err
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			return model.ExplainResponse{}, model.ExplainAuditRejected, fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErr.Error())
		}
		return model.ExplainResponse{}, "", err
	}

	if !isExplainEngine(target.ConnectionContext.Engine) {
		return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
	}

	guarded, err := s.guard.GuardExplainSelect(req.Statement)
	if err != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}

	timeout := defaultExplainTimeout
	if isProductionEnvironment(target.ConnectionContext.Environment) {
		timeout = productionExplainTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw, err := s.executor.Explain(execCtx, access.dsn, NewExplainStatement(guarded.ExecutableSQL))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return model.ExplainResponse{}, model.ExplainAuditError, ErrQueryTimeout
		}
		if errors.Is(err, ErrQueryExplainNotSupported) {
			return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
		}
		return model.ExplainResponse{}, model.ExplainAuditError, ErrQueryBackendFailure
	}

	result, err := s.normalizer.Normalize(raw)
	if err != nil {
		return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
	}

	return model.ExplainResponse{
		TargetResourceID: target.ResourceID,
		Engine:           model.ExplainEngineMySQL,
		FormatVersion:    model.ExplainFormatVersion,
		Nodes:            result.Nodes,
		Risks:            result.Risks,
		Truncated:        result.Truncated,
	}, model.ExplainAuditSuccess, nil
}

// explainPGTarget runs governed EXPLAIN for a PostgreSQL target. The order mirrors
// the MySQL path with PG-native pieces: (target,database) connection access
// via ResolvePGExecution, the pg_query read-only SELECT guard, a read-only
// transaction with the pinned search_path and an armed statement_timeout,
// EXPLAIN (FORMAT JSON), then the PG normalizer. It never executes the bare
// SELECT (ANALYZE is never requested) and never creates a query_executions
// row.
func (s *QueryExplainService) explainPGTarget(ctx context.Context, target model.QueryTarget, req model.ExplainRequest) (model.ExplainResponse, model.ExplainAuditOutcome, error) {
	if s.pgRunner == nil || s.pgNormalizer == nil {
		// Release gate closed: PG Explain is not part of this build's HTTP
		// surface. Same verdict as an unsupported engine.
		return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
	}

	access, err := s.access.ResolvePGExecution(ctx, target.ResourceID, req.Database)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return model.ExplainResponse{}, "", err
		}
		if errors.Is(err, ErrSchemaValidationFailed) {
			// An empty database names no connection identity — the same
			// request-shape sentinel the schema entries return; the handler
			// maps it to schema_validation_failed like those routes do.
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrSchemaValidationFailed
		}
		return model.ExplainResponse{}, model.ExplainAuditRejected, pgAccessRefusalError(err)
	}

	// The pg_query guard proves a single read-only SelectStmt — the PG
	// counterpart of GuardExplainSelect. A user-typed EXPLAIN or any
	// non-SELECT is rejected here, before any wire traffic.
	if _, err := pgsql.GuardPG(req.Statement); err != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, fmt.Errorf("%w: statement is not a permitted read-only SELECT", ErrQueryValidationFailed)
	}

	// An empty schema resolves to the connection's configured default, the
	// same rule the keyed execute entries apply.
	pinnedSchema := req.Schema
	if pinnedSchema == "" {
		pinnedSchema = access.Credential.DefaultSchema
	}

	timeout := defaultExplainTimeout
	if isProductionEnvironment(target.ConnectionContext.Environment) {
		timeout = productionExplainTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	raw, err := s.pgRunner.Explain(execCtx, access.pgConfig, pinnedSchema, req.Statement)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrQueryTimeout) {
			return model.ExplainResponse{}, model.ExplainAuditError, ErrQueryTimeout
		}
		if errors.Is(err, ErrQueryExplainNotSupported) {
			return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
		}
		return model.ExplainResponse{}, model.ExplainAuditError, ErrQueryBackendFailure
	}

	result, err := s.pgNormalizer.Normalize(raw)
	if err != nil {
		return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
	}

	return model.ExplainResponse{
		TargetResourceID: target.ResourceID,
		Engine:           model.ExplainEnginePostgreSQL,
		FormatVersion:    model.ExplainFormatVersion,
		Nodes:            result.Nodes,
		Risks:            result.Risks,
		Truncated:        result.Truncated,
	}, model.ExplainAuditSuccess, nil
}

// recordAudit is best-effort. Unlike execute's persist-or-fail policy, an
// unaudited Explain attempt does not create the silent-data-access risk that
// justifies execute's strictness — Explain returns no rows and only
// sanitized optimizer metadata. The deviation is documented in the spec.
func (s *QueryExplainService) recordAudit(ctx context.Context, actorUserID, targetResourceID uint64, outcome model.ExplainAuditOutcome) {
	if s.audit == nil {
		return
	}
	_ = s.audit.RecordExplainAttempt(ctx, actorUserID, targetResourceID, outcome)
}

// isExplainEngine reports whether an engine supports the v1 Explain
// normalizer. MySQL and PostgreSQL in v1 (compatibility spike: TiDB v8.5
// rejects EXPLAIN FORMAT=JSON). This is strictly narrower than
// isExecutableEngine, which includes TiDB.
func isExplainEngine(engine string) bool {
	switch normalizeEngineName(engine) {
	case "mysql", "postgresql":
		return true
	}
	return false
}

// normalizeEngineName lowercases and trims the engine string for comparison.
func normalizeEngineName(engine string) string {
	return strings.ToLower(strings.TrimSpace(engine))
}
