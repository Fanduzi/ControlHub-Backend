// Package service provides the governed Explain service for Phase 38N.
package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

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

// PersonalExplainDisclosureRepository combines machine-attributed metadata
// auditing with canonical raw_copy_allowed object approval lookups so personal
// SQL Explain never reveals unapproved tables or indexes.
type PersonalExplainDisclosureRepository interface {
	PersonalMetadataAuditRecorder
	ApprovedPersonalObjects(ctx context.Context, targetID uint64, database, schema string, objects []string) (map[string]bool, error)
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
	personalAudit  PersonalExplainDisclosureRepository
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

// WithPersonalExplain wires the per-owner personal query budget, object-level
// personal disclosure repository, and machine-attributed metadata audit sink
// required for personal-token Explain. Without both wired, ExplainPersonal
// fails closed with ErrQueryBackendFailure.
func (s *QueryExplainService) WithPersonalExplain(budget PersonalQueryBudget, audit PersonalExplainDisclosureRepository) *QueryExplainService {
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
	resp, outcome, runErr := s.explainTarget(ctx, actorUserID, target, req, false)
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
// credential. It enforces non-production target eligibility on both the
// dispatch read and the bound target snapshot (preventing staging->prod
// TOCTOU), personal raw_copy_allowed disclosure approval on every AST and
// plan relation, per-owner call budgeting (1 call reserved, 0 rows settled),
// and machine-attributed metadata audit persistence before returning the
// normalized plan.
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
	resp, outcome, runErr := s.explainTarget(ctx, identity.PersonalOwnerID, target, req, true)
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

func (s *QueryExplainService) explainTarget(ctx context.Context, actorUserID uint64, target model.QueryTarget, req model.ExplainRequest, personal bool) (model.ExplainResponse, model.ExplainAuditOutcome, error) {
	if target.ConnectionContext.Engine == "clickhouse" && s.clickHouse != nil {
		return s.explainClickHouseTarget(ctx, actorUserID, target, req)
	}
	if req.ClickHouseGeneration != "" || req.MaxRows != 0 || req.Pagination != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryValidationFailed
	}
	if isPGEngine(target.ConnectionContext.Engine) {
		return s.explainPGTarget(ctx, target, req, personal)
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
	boundTarget := access.Target
	if personal {
		// Re-check personal eligibility on the exact bound snapshot returned by
		// access.Resolve so a staging->production promotion or engine swap
		// between ResolveTarget and Resolve can never slip through.
		if !eligiblePersonalTarget(boundTarget, s.pgRunner != nil && s.pgNormalizer != nil) ||
			boundTarget.ConnectionContext.Engine != target.ConnectionContext.Engine {
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryNotAllowed
		}
	}

	if !isExplainEngine(boundTarget.ConnectionContext.Engine) {
		return model.ExplainResponse{}, model.ExplainAuditUnsupported, ErrQueryExplainNotSupported
	}

	guarded, rels, err := s.guard.GuardExplainSelectWithRelations(req.Statement)
	if err != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, fmt.Errorf("%w: %v", ErrQueryValidationFailed, err)
	}

	var mysqlPersonalDB string
	var mysqlApproval mysqlExplainApproval
	if personal {
		cfg, parseErr := mysqldriver.ParseDSN(access.dsn)
		if parseErr != nil || cfg.DBName == "" || slices.Contains(systemDatabases, strings.ToLower(cfg.DBName)) {
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryNotAllowed
		}
		mysqlPersonalDB = cfg.DBName
		var outcome model.ExplainAuditOutcome
		mysqlApproval, outcome, err = s.verifyMySQLPersonalExplainAST(ctx, boundTarget.ResourceID, mysqlPersonalDB, rels)
		if err != nil {
			return model.ExplainResponse{}, outcome, err
		}
	}

	timeout := defaultExplainTimeout
	if isProductionEnvironment(boundTarget.ConnectionContext.Environment) {
		timeout = productionExplainTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var raw ExplainRawPlan
	if personal {
		personalExec, ok := s.executor.(MySQLPersonalExplainExecutor)
		if !ok {
			return model.ExplainResponse{}, model.ExplainAuditError, ErrQueryBackendFailure
		}
		raw, err = personalExec.ExplainPersonalBaseTables(execCtx, access.dsn, mysqlPersonalDB, mysqlApproval.baseTables, NewExplainStatement(guarded.ExecutableSQL))
	} else {
		raw, err = s.executor.Explain(execCtx, access.dsn, NewExplainStatement(guarded.ExecutableSQL))
	}
	if err != nil {
		if errors.Is(err, ErrQueryDisclosureBlocked) {
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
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

	if personal {
		if outcome, verifyErr := s.verifyMySQLPersonalExplainPlan(raw, result.Nodes, rels, mysqlApproval); verifyErr != nil {
			return model.ExplainResponse{}, outcome, verifyErr
		}
	}

	return model.ExplainResponse{
		TargetResourceID: boundTarget.ResourceID,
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
func (s *QueryExplainService) explainPGTarget(ctx context.Context, target model.QueryTarget, req model.ExplainRequest, personal bool) (model.ExplainResponse, model.ExplainAuditOutcome, error) {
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
	boundTarget := access.Target
	if personal {
		// Re-check personal eligibility on the exact bound snapshot returned by
		// ResolvePGExecution to prevent staging->production TOCTOU.
		if !eligiblePersonalTarget(boundTarget, true) || !isPGEngine(boundTarget.ConnectionContext.Engine) {
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryNotAllowed
		}
	}

	// The pg_query guard proves a single read-only SelectStmt — the PG
	// counterpart of GuardExplainSelect. A user-typed EXPLAIN or any
	// non-SELECT is rejected here, before any wire traffic.
	guardRes, err := pgsql.GuardPG(req.Statement)
	if err != nil {
		return model.ExplainResponse{}, model.ExplainAuditRejected, fmt.Errorf("%w: statement is not a permitted read-only SELECT", ErrQueryValidationFailed)
	}

	// An empty schema resolves to the connection's configured default, the
	// same rule the keyed execute entries apply.
	pinnedSchema := req.Schema
	if pinnedSchema == "" {
		pinnedSchema = access.Credential.DefaultSchema
	}

	var pgApprovedBySchema map[string]map[string]bool
	var pgCTENames map[string]bool
	if personal {
		if access.Credential.DatabaseName == "" || pinnedSchema == "" ||
			slices.Contains(pgExcludedSchemas(), pinnedSchema) || strings.HasPrefix(pinnedSchema, "pg_") {
			return model.ExplainResponse{}, model.ExplainAuditRejected, ErrQueryNotAllowed
		}
		var outcome model.ExplainAuditOutcome
		pgApprovedBySchema, pgCTENames, outcome, err = s.verifyPGPersonalExplainAST(ctx, boundTarget.ResourceID, access.Credential.DatabaseName, pinnedSchema, guardRes.Refs)
		if err != nil {
			return model.ExplainResponse{}, outcome, err
		}
	}

	timeout := defaultExplainTimeout
	if isProductionEnvironment(boundTarget.ConnectionContext.Environment) {
		timeout = productionExplainTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var raw ExplainRawPlan
	if personal {
		raw, err = s.pgRunner.ExplainVerbose(execCtx, access.pgConfig, pinnedSchema, req.Statement)
	} else {
		raw, err = s.pgRunner.Explain(execCtx, access.pgConfig, pinnedSchema, req.Statement)
	}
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

	if personal {
		if outcome, verifyErr := s.verifyPGPersonalExplainPlan(ctx, boundTarget.ResourceID, access.Credential.DatabaseName, raw, result.Nodes, pgApprovedBySchema, pgCTENames); verifyErr != nil {
			return model.ExplainResponse{}, outcome, verifyErr
		}
	}

	return model.ExplainResponse{
		TargetResourceID: boundTarget.ResourceID,
		Engine:           model.ExplainEnginePostgreSQL,
		FormatVersion:    model.ExplainFormatVersion,
		Nodes:            result.Nodes,
		Risks:            result.Risks,
		Truncated:        result.Truncated,
	}, model.ExplainAuditSuccess, nil
}

type mysqlExplainApproval struct {
	baseTables     []string
	unaliased      map[string]bool
	aliasToBase    map[string]string
	approved       map[string]bool
	expectedCounts map[string]int
}

func (s *QueryExplainService) verifyMySQLPersonalExplainAST(ctx context.Context, targetID uint64, defaultDB string, rels ExplainMySQLRelations) (mysqlExplainApproval, model.ExplainAuditOutcome, error) {
	if rels.Unverified {
		return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
	}
	for name := range rels.CTENames {
		if isMySQLSyntheticDerivedName(name) {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
	}
	for name := range rels.DerivedAliases {
		if isMySQLSyntheticDerivedName(name) {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
	}
	if len(rels.Tables) == 0 {
		return mysqlExplainApproval{
			unaliased:      map[string]bool{},
			aliasToBase:    map[string]string{},
			approved:       map[string]bool{},
			expectedCounts: map[string]int{},
		}, "", nil
	}
	// Compute exact per-CTE expansion count in reverse declaration order
	// (acyclic DAG because nested/recursive WITH fails closed above), rejecting
	// exponential expansion graphs cleanly without int overflow.
	const maxPersonalCTEExpansion = 10000
	cteExpansions := make(map[string]int, len(rels.CTEOrder))
	for i := len(rels.CTEOrder) - 1; i >= 0; i-- {
		name := rels.CTEOrder[i]
		total := rels.OuterCTERefs[name]
		if total > maxPersonalCTEExpansion {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		for parent, refCount := range rels.CTEDeps[name] {
			parentExp := cteExpansions[parent]
			if refCount > 0 && parentExp > (maxPersonalCTEExpansion-total)/refCount {
				return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			total += refCount * parentExp
		}
		cteExpansions[name] = total
	}
	objects := make([]string, 0, len(rels.Tables))
	seen := make(map[string]bool, len(rels.Tables))
	unaliased := make(map[string]bool, len(rels.Tables))
	aliasToBase := make(map[string]string, len(rels.Tables))
	expectedCounts := make(map[string]int, len(rels.Tables))
	for _, ref := range rels.Tables {
		if ref.Name == "" || isMySQLSyntheticDerivedName(ref.Name) || (ref.Alias != "" && isMySQLSyntheticDerivedName(ref.Alias)) {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		// Require exact database-qualifier match against the bound DSN database.
		if ref.Qualifier != "" && ref.Qualifier != defaultDB {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if !seen[ref.Name] {
			seen[ref.Name] = true
			objects = append(objects, ref.Name)
		}
		label := ref.Name
		if ref.Alias != "" {
			aliasToBase[ref.Alias] = ref.Name
			label = ref.Alias
		} else {
			unaliased[ref.Name] = true
		}
		if ref.CTEName != "" {
			add := cteExpansions[ref.CTEName]
			if add > maxPersonalCTEExpansion-expectedCounts[label] {
				return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			expectedCounts[label] += add
		} else {
			if expectedCounts[label] >= maxPersonalCTEExpansion {
				return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			expectedCounts[label]++
		}
	}
	approved, err := s.personalAudit.ApprovedPersonalObjects(ctx, targetID, defaultDB, "", objects)
	if err != nil {
		return mysqlExplainApproval{}, model.ExplainAuditError, ErrQueryBackendFailure
	}
	for _, obj := range objects {
		if !approved[obj] {
			return mysqlExplainApproval{}, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
	}
	return mysqlExplainApproval{
		baseTables:     objects,
		unaliased:      unaliased,
		aliasToBase:    aliasToBase,
		approved:       approved,
		expectedCounts: expectedCounts,
	}, "", nil
}

type rawMySQLPlanTable struct {
	name                    string
	key                     string
	hasMaterializedSubquery bool
}

func collectRawMySQLPlanTables(tree interface{}, out *[]rawMySQLPlanTable) {
	switch v := tree.(type) {
	case []interface{}:
		for _, item := range v {
			collectRawMySQLPlanTables(item, out)
		}
	case map[string]interface{}:
		if tbl, ok := v["table"].(map[string]interface{}); ok {
			name, _ := tbl["table_name"].(string)
			key, _ := tbl["key"].(string)
			_, hasMat := tbl["materialized_from_subquery"]
			*out = append(*out, rawMySQLPlanTable{
				name:                    name,
				key:                     key,
				hasMaterializedSubquery: hasMat,
			})
			for k, child := range tbl {
				if k == "table_name" || k == "key" {
					continue
				}
				collectRawMySQLPlanTables(child, out)
			}
		}
		for k, child := range v {
			if k == "table" {
				continue
			}
			collectRawMySQLPlanTables(child, out)
		}
	}
}

func (s *QueryExplainService) verifyMySQLPersonalExplainPlan(
	raw ExplainRawPlan,
	nodes []model.ExplainNode,
	rels ExplainMySQLRelations,
	approval mysqlExplainApproval,
) (model.ExplainAuditOutcome, error) {
	var rawTables []rawMySQLPlanTable
	collectRawMySQLPlanTables(raw.Tree(), &rawTables)
	verifiedMaterialized := make(map[string]bool)
	seenNonMat := make(map[string]int)
	for _, tbl := range rawTables {
		if tbl.name == "" {
			if tbl.key != "" {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			continue
		}
		if tbl.hasMaterializedSubquery {
			if (rels.CTENames[strings.ToLower(tbl.name)] || rels.DerivedAliases[tbl.name] || isMySQLSyntheticDerivedName(tbl.name)) &&
				(tbl.key == "" || isMySQLSyntheticAutoKey(tbl.key)) {
				verifiedMaterialized[tbl.name] = true
				continue
			}
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if isMySQLSyntheticDerivedName(tbl.name) {
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		// Non-materialized plan tables must map strictly to an approved AST base
		// table or its explicit AST alias (never bare synthetic-looking names
		// like `<derived1>` without materialized_from_subquery).
		admitted := approval.unaliased[tbl.name]
		if !admitted {
			if base, ok := approval.aliasToBase[tbl.name]; ok && approval.approved[base] {
				admitted = true
			}
		}
		if !admitted {
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		seenNonMat[tbl.name]++
		if seenNonMat[tbl.name] > approval.expectedCounts[tbl.name] {
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
	}
	for _, node := range nodes {
		if node.Index != "" && node.Relation == "" {
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		rel := node.Relation
		if rel == "" {
			continue
		}
		if approval.unaliased[rel] {
			continue
		}
		if base, ok := approval.aliasToBase[rel]; ok && approval.approved[base] {
			continue
		}
		if verifiedMaterialized[rel] && (node.Index == "" || isMySQLSyntheticAutoKey(node.Index)) {
			continue
		}
		return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
	}
	return "", nil
}

func isMySQLSyntheticDerivedName(name string) bool {
	if !strings.HasPrefix(name, "<") || !strings.HasSuffix(name, ">") {
		return false
	}
	return strings.HasPrefix(name, "<derived") ||
		strings.HasPrefix(name, "<union") ||
		strings.HasPrefix(name, "<subquery")
}

func isMySQLSyntheticAutoKey(name string) bool {
	return strings.HasPrefix(name, "<auto_key") && strings.HasSuffix(name, ">")
}

func (s *QueryExplainService) verifyPGPersonalExplainAST(
	ctx context.Context,
	targetID uint64,
	database string,
	pinnedSchema string,
	refs []pgsql.RangeVarRef,
) (map[string]map[string]bool, map[string]bool, model.ExplainAuditOutcome, error) {
	cteNames := make(map[string]bool)
	bySchema := make(map[string][]string)
	seenBySchema := make(map[string]map[string]bool)
	for _, ref := range refs {
		if ref.Kind == pgsql.RefCTE {
			cteNames[ref.Name] = true
			continue
		}
		if ref.Name == "" {
			return nil, nil, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if ref.Catalog != "" && ref.Catalog != database {
			return nil, nil, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		schema := pinnedSchema
		if ref.Schema != "" {
			schema = ref.Schema
		}
		if slices.Contains(pgExcludedSchemas(), schema) || strings.HasPrefix(schema, "pg_") {
			return nil, nil, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if seenBySchema[schema] == nil {
			seenBySchema[schema] = make(map[string]bool)
		}
		if !seenBySchema[schema][ref.Name] {
			seenBySchema[schema][ref.Name] = true
			bySchema[schema] = append(bySchema[schema], ref.Name)
		}
	}
	approvedBySchema := make(map[string]map[string]bool, len(bySchema))
	for schema, objects := range bySchema {
		approved, err := s.personalAudit.ApprovedPersonalObjects(ctx, targetID, database, schema, objects)
		if err != nil {
			return nil, nil, model.ExplainAuditError, ErrQueryBackendFailure
		}
		approvedBySchema[schema] = approved
		for _, obj := range objects {
			if !approved[obj] {
				return nil, nil, model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
		}
	}
	return approvedBySchema, cteNames, "", nil
}

type rawPGPlanNode struct {
	nodeType        string
	schema          string
	relation        string
	indexName       string
	underBitmapHeap bool
}

func collectRawPGPlanNodes(tree interface{}, underBitmapHeap bool, out *[]rawPGPlanNode) {
	switch v := tree.(type) {
	case []interface{}:
		for _, item := range v {
			collectRawPGPlanNodes(item, underBitmapHeap, out)
		}
	case map[string]interface{}:
		if plan, ok := v["Plan"]; ok {
			collectRawPGPlanNodes(plan, underBitmapHeap, out)
		}
		nodeType, _ := v["Node Type"].(string)
		rel, _ := v["Relation Name"].(string)
		schema, _ := v["Schema"].(string)
		idx, _ := v["Index Name"].(string)
		if nodeType != "" || rel != "" || idx != "" {
			*out = append(*out, rawPGPlanNode{
				nodeType:        nodeType,
				schema:          schema,
				relation:        rel,
				indexName:       idx,
				underBitmapHeap: underBitmapHeap,
			})
		}
		childUnderBitmap := underBitmapHeap && (nodeType == "BitmapAnd" || nodeType == "BitmapOr")
		if nodeType == "Bitmap Heap Scan" && rel != "" && schema != "" {
			childUnderBitmap = true
		}
		if plans, ok := v["Plans"]; ok {
			collectRawPGPlanNodes(plans, childUnderBitmap, out)
		}
	}
}

func (s *QueryExplainService) verifyPGPersonalExplainPlan(
	ctx context.Context,
	targetID uint64,
	database string,
	raw ExplainRawPlan,
	nodes []model.ExplainNode,
	approvedBySchema map[string]map[string]bool,
	cteNames map[string]bool,
) (model.ExplainAuditOutcome, error) {
	var rawNodes []rawPGPlanNode
	collectRawPGPlanNodes(raw.Tree(), false, &rawNodes)
	extraBySchema := make(map[string][]string)
	extraSeen := make(map[string]map[string]bool)
	verifiedRelations := make(map[string]bool)
	for _, rn := range rawNodes {
		if rn.relation == "" && pgNodeRequiresVerifiedRelation(rn.nodeType) {
			// Pushed-down Foreign Scans, Custom/Function/Table Function Scans,
			// and relation scans that omit Relation Name cannot prove schema/
			// relation provenance and must fail closed.
			return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
		}
		if rn.relation != "" {
			// Personal PG Explain runs EXPLAIN (FORMAT JSON, VERBOSE), so every
			// scan node with a Relation Name must carry an explicit Schema.
			if rn.schema == "" {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			if slices.Contains(pgExcludedSchemas(), rn.schema) || strings.HasPrefix(rn.schema, "pg_") {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			if approvedBySchema[rn.schema][rn.relation] {
				verifiedRelations[rn.relation] = true
				continue
			}
			if extraSeen[rn.schema] == nil {
				extraSeen[rn.schema] = make(map[string]bool)
			}
			if !extraSeen[rn.schema][rn.relation] {
				extraSeen[rn.schema][rn.relation] = true
				extraBySchema[rn.schema] = append(extraBySchema[rn.schema], rn.relation)
			}
			continue
		}
		if rn.indexName != "" {
			// Bitmap Index Scan carries Index Name without Relation Name/Schema;
			// admit it only beneath a verified Bitmap Heap Scan.
			if !(rn.nodeType == "Bitmap Index Scan" && rn.underBitmapHeap) {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
		}
	}
	for schema, objects := range extraBySchema {
		approved, err := s.personalAudit.ApprovedPersonalObjects(ctx, targetID, database, schema, objects)
		if err != nil {
			return model.ExplainAuditError, ErrQueryBackendFailure
		}
		for _, obj := range objects {
			if !approved[obj] {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			verifiedRelations[obj] = true
		}
	}
	nodesByID := make(map[string]model.ExplainNode, len(nodes))
	for _, node := range nodes {
		nodesByID[node.ID] = node
	}
	for _, node := range nodes {
		if node.Index != "" && node.Relation == "" {
			if !isUnderVerifiedBitmapHeap(node, nodesByID, verifiedRelations) {
				return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
			}
			continue
		}
		if node.Relation == "" {
			continue
		}
		if verifiedRelations[node.Relation] {
			continue
		}
		if cteNames[node.Relation] && node.Index == "" {
			continue
		}
		return model.ExplainAuditRejected, ErrQueryDisclosureBlocked
	}
	return "", nil
}

func pgNodeRequiresVerifiedRelation(nodeType string) bool {
	switch nodeType {
	case "Seq Scan",
		"Index Scan",
		"Index Only Scan",
		"Bitmap Heap Scan",
		"Tid Scan",
		"Tid Range Scan",
		"Sample Scan",
		"Foreign Scan",
		"Custom Scan",
		"Function Scan",
		"Table Function Scan",
		"Table Func Scan",
		"Named Tuplestore Scan":
		return true
	default:
		return false
	}
}

func isUnderVerifiedBitmapHeap(node model.ExplainNode, byID map[string]model.ExplainNode, verifiedRelations map[string]bool) bool {
	if node.Label != "Bitmap Index Scan" || node.ParentID == nil {
		return false
	}
	curID := *node.ParentID
	for depth := 0; depth < MaxExplainPlanDepth; depth++ {
		parent, ok := byID[curID]
		if !ok {
			return false
		}
		if parent.Label == "Bitmap Heap Scan" {
			return parent.Relation != "" && verifiedRelations[parent.Relation]
		}
		if (parent.Label == "BitmapAnd" || parent.Label == "BitmapOr") && parent.ParentID != nil {
			curID = *parent.ParentID
			continue
		}
		return false
	}
	return false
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
