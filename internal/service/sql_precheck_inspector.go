package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
	"github.com/fan/controlhub/internal/sqllint"
)

const (
	precheckProdTimeout    = 5 * time.Second
	precheckNonProdTimeout = 10 * time.Second
	precheckMaxPerActor    = 2
	precheckMaxGlobal      = 16
	precheckHighRowsThresh = 100000
	precheckMedRowsThresh  = 10000
)

// Controlled Wave 1 Phase 3 service sentinels.
var (
	ErrSQLPrecheckNotFound          = errors.New("sql precheck not found")
	ErrSQLPrecheckTargetUnsupported = errors.New("sql precheck target engine is unsupported")
	ErrChangeSQLCriticalAckRequired = errors.New("explicit admin acknowledgement of critical SQL findings is required")
	ErrChangeSQLPrecheckRequired    = errors.New("a SQL precheck must be attached before submitting a database DDL or DML change request")
	ErrTeamSnippetNotFound          = errors.New("team sql snippet not found")
	ErrTeamSnippetConflict          = errors.New("team sql snippet conflict")
)

// SQLPrecheckInspectionInput carries pre-validated static lint output and target selection.
type SQLPrecheckInspectionInput struct {
	Actor             AuthenticatedUser
	LintResult        sqllint.Result
	TargetResourceID  uint64
	Database          string
	Schema            string
	HighRowsThreshold int64 // optional; <= 0 defaults to precheckHighRowsThresh (100000)
	HighRowsEnabled   *bool // optional; nil defaults to true (enabled)
}

func (in SQLPrecheckInspectionInput) highRowsEnabled() bool {
	if in.HighRowsEnabled == nil {
		return true
	}
	return *in.HighRowsEnabled
}

// SQLPrecheckInspectionOutcome is the sanitized live impact result plus derived live findings.
type SQLPrecheckInspectionOutcome struct {
	LiveCheckStatus       string
	TargetEnvironmentTier string
	DatabaseName          string
	SchemaName            string
	Impact                *model.SQLPrecheckImpact
	LiveFindings          []sqllint.Finding
}

// SQLPrecheckInspector runs strictly read-only, zero-write Tier A (catalog metadata)
// and Tier B (synthesized SELECT EXPLAIN) live target inspections (ADR-2 / W1-P0-3).
// It NEVER transmits raw user DDL/DML or EXPLAIN ANALYZE and NEVER calls tx.Exec
// with user SQL.
type SQLPrecheckInspector struct {
	guard           *QueryGuard
	access          *TargetAccessResolver
	mysqlExplain    QueryExplainExecutor
	mysqlNormalizer *ExplainNormalizer
	pgRunner        PGExplainExecutor
	pgNormalizer    *PGExplainNormalizer
	poolCache       *TargetPoolCache
	activeQueries   *ActiveQueryRegistry
	pgHTTPEntries   bool
	clock           Clock

	// Optional test hooks for sqlmock / hermetic pool verification.
	mysqlDBOpener func(dsn string) (*sql.DB, func(), error)
	pgPoolOpener  func(ctx context.Context, cfg *pgx.ConnConfig) (*pgxpool.Pool, error)

	mu            sync.Mutex
	actorInFlight map[uint64]int
	totalInFlight int
}

// NewSQLPrecheckInspector wires the read-only two-tier live impact inspector.
func NewSQLPrecheckInspector(
	guard *QueryGuard,
	access *TargetAccessResolver,
	mysqlExplain QueryExplainExecutor,
	mysqlNormalizer *ExplainNormalizer,
	clock Clock,
) *SQLPrecheckInspector {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SQLPrecheckInspector{
		guard:           guard,
		access:          access,
		mysqlExplain:    mysqlExplain,
		mysqlNormalizer: mysqlNormalizer,
		clock:           clock,
		actorInFlight:   make(map[uint64]int),
	}
}

// WithTargetPoolCache attaches the shared bounded read-only target connection pool cache.
func (s *SQLPrecheckInspector) WithTargetPoolCache(cache *TargetPoolCache) *SQLPrecheckInspector {
	if s != nil {
		s.poolCache = cache
	}
	return s
}

// WithActiveQueryRegistry makes live precheck probes visible and killable via /query-executions/active.
func (s *SQLPrecheckInspector) WithActiveQueryRegistry(reg *ActiveQueryRegistry) *SQLPrecheckInspector {
	if s != nil {
		s.activeQueries = reg
	}
	return s
}

// WithPGExplain enables live PostgreSQL impact inspection strictly when CONTROLHUB_PG_HTTP_ENTRIES is on.
func (s *SQLPrecheckInspector) WithPGExplain(runner PGExplainExecutor, normalizer *PGExplainNormalizer) *SQLPrecheckInspector {
	if s != nil {
		s.pgRunner = runner
		s.pgNormalizer = normalizer
	}
	return s
}

// WithPGHTTPEntries configures whether PostgreSQL targets are eligible for personal machine calls.
func (s *SQLPrecheckInspector) WithPGHTTPEntries(enabled bool) *SQLPrecheckInspector {
	if s != nil {
		s.pgHTTPEntries = enabled
	}
	return s
}

func (s *SQLPrecheckInspector) acquireSlot(actorID uint64) (func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.totalInFlight >= precheckMaxGlobal || s.actorInFlight[actorID] >= precheckMaxPerActor {
		return nil, ErrQueryRateLimited
	}
	s.totalInFlight++
	s.actorInFlight[actorID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.totalInFlight--
			if s.actorInFlight[actorID] <= 1 {
				delete(s.actorInFlight, actorID)
			} else {
				s.actorInFlight[actorID]--
			}
			s.mu.Unlock()
		})
	}, nil
}

// Inspect executes ADR-2 governance checks, Tier A catalog cardinality lookups,
// and Tier B double-guarded synthesized SELECT EXPLAIN against targetResourceId.
func (s *SQLPrecheckInspector) Inspect(ctx context.Context, in SQLPrecheckInspectionInput) (SQLPrecheckInspectionOutcome, error) {
	if s == nil || s.access == nil || s.guard == nil {
		return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
	}
	target, err := s.access.ResolveTarget(ctx, in.TargetResourceID)
	if err != nil {
		return SQLPrecheckInspectionOutcome{}, ErrResourceNotFound
	}

	targetEngine := normalizeEngineName(target.ConnectionContext.Engine)
	switch in.LintResult.Engine {
	case sqllint.EngineMySQL:
		if targetEngine != "mysql" && targetEngine != "mariadb" && targetEngine != "percona" && targetEngine != "tidb" {
			return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
		}
	case sqllint.EngineTiDB:
		if targetEngine != "tidb" {
			return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
		}
	case sqllint.EnginePostgreSQL:
		if !isPGEngine(targetEngine) || s.pgRunner == nil || s.pgNormalizer == nil {
			return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
		}
	default:
		return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
	}

	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return SQLPrecheckInspectionOutcome{}, err
	}
	if IsPersonalMachineContext(ctx) {
		if !isNonProductionSQLTarget(target) || !eligiblePersonalTarget(target, s.pgHTTPEntries) {
			return SQLPrecheckInspectionOutcome{}, ErrQueryNotAllowed
		}
	}

	if in.LintResult.Engine == sqllint.EnginePostgreSQL {
		return s.inspectPG(ctx, in, target)
	}
	return s.inspectMySQL(ctx, in, target, targetEngine)
}

func (s *SQLPrecheckInspector) inspectMySQL(
	ctx context.Context,
	in SQLPrecheckInspectionInput,
	target model.QueryTarget,
	targetEngine string,
) (SQLPrecheckInspectionOutcome, error) {
	access, err := s.access.Resolve(ctx, in.Actor.ID, target.ResourceID)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return SQLPrecheckInspectionOutcome{}, ErrResourceNotFound
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: %s", ErrQueryNotAllowed, accessErr.Error())
		}
		return SQLPrecheckInspectionOutcome{}, ErrQueryNotAllowed
	}
	boundTarget := access.Target
	boundEngine := normalizeEngineName(boundTarget.ConnectionContext.Engine)
	if boundEngine != "mysql" && boundEngine != "tidb" {
		return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
	}
	if err := requireMFAForProductionTarget(ctx, boundTarget); err != nil {
		return SQLPrecheckInspectionOutcome{}, err
	}
	if IsPersonalMachineContext(ctx) && (!isNonProductionSQLTarget(boundTarget) || !eligiblePersonalTarget(boundTarget, s.pgHTTPEntries)) {
		return SQLPrecheckInspectionOutcome{}, ErrQueryNotAllowed
	}
	targetEngine = boundEngine

	// ADR-2 Fail-Closed Multi-Statement DSN Guard: never open a connection with MultiStatements=true.
	dsnCfg, parseErr := mysqldriver.ParseDSN(access.dsn)
	if parseErr != nil || dsnCfg.MultiStatements {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: target DSN fails multi-statement safety check", ErrQueryNotAllowed)
	}

	requestedDB := strings.TrimSpace(in.Database)
	boundDB := dsnCfg.DBName
	if requestedDB != "" && isMySQLSystemSchema(requestedDB) {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: database cannot target a MySQL system schema", ErrValidationFailed)
	}
	if requestedDB != "" && boundDB == "" {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: database selector cannot be set when the bound MySQL connection has no default database", ErrValidationFailed)
	}
	if boundDB != "" && requestedDB != "" && requestedDB != boundDB {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: database must match the bound MySQL connection database exactly", ErrValidationFailed)
	}
	dbName := boundDB
	if dbName != "" && isMySQLSystemSchema(strings.TrimSpace(dbName)) {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: target database cannot be a MySQL system schema", ErrValidationFailed)
	}
	envTier := targetEnvTierString(boundTarget)

	releaseSlot, err := s.acquireSlot(in.Actor.ID)
	if err != nil {
		return SQLPrecheckInspectionOutcome{}, err
	}
	defer releaseSlot()

	timeout := precheckNonProdTimeout
	if boundTarget.IsProductionEnvironment() {
		timeout = precheckProdTimeout
	}
	execCtx, execCancel := context.WithTimeout(ctx, timeout)
	defer execCancel()

	unregister := s.registerActivePrecheck(ctx, boundTarget, in.Actor, dbName, "", execCancel)
	defer unregister()

	impact := &model.SQLPrecheckImpact{
		TargetResourceID:      boundTarget.ResourceID,
		TargetEngine:          targetEngine,
		TargetEnvironmentTier: envTier,
		DatabaseName:          dbName,
		Tables:                []model.TableImpactSummary{},
		Explains:              []model.StatementExplainImpact{},
	}

	var liveFindings []sqllint.Finding
	observedTables := 0
	// Tier A: Parameterized read-only catalog metadata inspection (up to 5 tables).
	refs := limitTableRefs(in.LintResult.ReferencedTables, model.MaxLiveImpactTables)
	if len(refs) > 0 {
		tables, queriedRefs, metaErr := s.fetchMySQLTableMetadata(execCtx, access.dsn, dbName, refs)
		if metaErr != nil {
			code, summary := classifyLivePrecheckFailure(execCtx, metaErr)
			impact.FailureCode = code
			impact.FailureSummary = summary
			return SQLPrecheckInspectionOutcome{
				LiveCheckStatus:       model.LiveCheckStatusFailedTarget,
				TargetEnvironmentTier: envTier,
				DatabaseName:          dbName,
				Impact:                impact,
			}, nil
		}
		impact.Tables = tables
		observedTables = len(tables)
		liveFindings = append(liveFindings, evaluateTierAFindings(queriedRefs, tables, in.HighRowsThreshold)...)
	}

	// Tier B: Double-guarded synthesized SELECT EXPLAIN (capped at 5 statements).
	explained := 0
	succeededExplains := 0
	for _, st := range in.LintResult.Statements {
		cand := st.Candidate
		item := model.StatementExplainImpact{
			StatementIndex: cand.StatementIndex,
			Kind:           cand.Kind,
		}
		if cand.SkipReason != "" {
			item.Status = cand.SkipReason
			impact.Explains = append(impact.Explains, item)
			continue
		}
		if targetEngine == "tidb" || s.mysqlExplain == nil || s.mysqlNormalizer == nil {
			item.Status = sqllint.ExplainSkipUnsupported
			impact.Explains = append(impact.Explains, item)
			continue
		}
		if explained >= model.MaxLiveExplainStatements {
			item.Status = sqllint.ExplainSkipCap
			impact.Explains = append(impact.Explains, item)
			continue
		}

		// Mandatory double-guard seam: synthesized SELECT must pass QueryGuard.GuardExplainSelect.
		guarded, gErr := s.guard.GuardExplainSelect(cand.SynthesizedSelectSQL)
		if gErr != nil {
			item.Status = sqllint.ExplainSkipForbiddenExpr
			impact.Explains = append(impact.Explains, item)
			continue
		}
		explained++
		raw, exErr := s.mysqlExplain.Explain(execCtx, access.dsn, NewExplainStatement(guarded.ExecutableSQL))
		if exErr != nil {
			item.Status = model.ExplainImpactStatusFailedTarget
			impact.Explains = append(impact.Explains, item)
			if impact.FailureCode == "" {
				impact.FailureCode, impact.FailureSummary = classifyLivePrecheckFailure(execCtx, exErr)
			}
			continue
		}
		norm, nErr := s.mysqlNormalizer.Normalize(raw)
		if nErr != nil {
			item.Status = sqllint.ExplainSkipUnsupported
			impact.Explains = append(impact.Explains, item)
			continue
		}
		succeededExplains++
		item, extra := summarizeNormalizedExplain(cand, norm.Nodes, norm.Risks, norm.Truncated, in.HighRowsThreshold, in.highRowsEnabled())
		impact.Explains = append(impact.Explains, item)
		liveFindings = append(liveFindings, extra...)
	}

	status := model.LiveCheckStatusSucceeded
	if observedTables == 0 && succeededExplains == 0 {
		if impact.FailureCode != "" {
			status = model.LiveCheckStatusFailedTarget
		} else {
			status = model.LiveCheckStatusSkippedUnsupported
		}
	}
	return SQLPrecheckInspectionOutcome{
		LiveCheckStatus:       status,
		TargetEnvironmentTier: envTier,
		DatabaseName:          dbName,
		Impact:                impact,
		LiveFindings:          liveFindings,
	}, nil
}

func (s *SQLPrecheckInspector) inspectPG(
	ctx context.Context,
	in SQLPrecheckInspectionInput,
	target model.QueryTarget,
) (SQLPrecheckInspectionOutcome, error) {
	dbName := strings.TrimSpace(in.Database)
	if dbName == "" {
		return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: database is required for PostgreSQL live precheck", ErrValidationFailed)
	}
	access, err := s.access.ResolvePGExecution(ctx, target.ResourceID, dbName)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return SQLPrecheckInspectionOutcome{}, ErrResourceNotFound
		}
		if errors.Is(err, ErrSchemaValidationFailed) {
			return SQLPrecheckInspectionOutcome{}, fmt.Errorf("%w: database is required for PostgreSQL live precheck", ErrValidationFailed)
		}
		return SQLPrecheckInspectionOutcome{}, pgAccessRefusalError(err)
	}
	boundTarget := access.Target
	if !isPGEngine(normalizeEngineName(boundTarget.ConnectionContext.Engine)) {
		return SQLPrecheckInspectionOutcome{}, ErrSQLPrecheckTargetUnsupported
	}
	if err := requireMFAForProductionTarget(ctx, boundTarget); err != nil {
		return SQLPrecheckInspectionOutcome{}, err
	}
	if IsPersonalMachineContext(ctx) && (!isNonProductionSQLTarget(boundTarget) || !eligiblePersonalTarget(boundTarget, s.pgHTTPEntries)) {
		return SQLPrecheckInspectionOutcome{}, ErrQueryNotAllowed
	}
	pinnedSchema := strings.TrimSpace(in.Schema)
	if pinnedSchema == "" {
		pinnedSchema = strings.TrimSpace(access.Credential.DefaultSchema)
	}
	if pinnedSchema == "" {
		pinnedSchema = "public"
	}
	envTier := targetEnvTierString(boundTarget)

	releaseSlot, err := s.acquireSlot(in.Actor.ID)
	if err != nil {
		return SQLPrecheckInspectionOutcome{}, err
	}
	defer releaseSlot()

	timeout := precheckNonProdTimeout
	if boundTarget.IsProductionEnvironment() {
		timeout = precheckProdTimeout
	}
	execCtx, execCancel := context.WithTimeout(ctx, timeout)
	defer execCancel()

	unregister := s.registerActivePrecheck(ctx, boundTarget, in.Actor, dbName, pinnedSchema, execCancel)
	defer unregister()

	impact := &model.SQLPrecheckImpact{
		TargetResourceID:      boundTarget.ResourceID,
		TargetEngine:          sqllint.EnginePostgreSQL,
		TargetEnvironmentTier: envTier,
		DatabaseName:          dbName,
		SchemaName:            pinnedSchema,
		Tables:                []model.TableImpactSummary{},
		Explains:              []model.StatementExplainImpact{},
	}

	var liveFindings []sqllint.Finding
	observedTables := 0
	refs := limitTableRefs(in.LintResult.ReferencedTables, model.MaxLiveImpactTables)
	if len(refs) > 0 {
		tables, queriedRefs, metaErr := s.fetchPGTableMetadata(execCtx, access.pgConfig, pinnedSchema, refs)
		if metaErr != nil {
			code, summary := classifyLivePrecheckFailure(execCtx, metaErr)
			impact.FailureCode = code
			impact.FailureSummary = summary
			return SQLPrecheckInspectionOutcome{
				LiveCheckStatus:       model.LiveCheckStatusFailedTarget,
				TargetEnvironmentTier: envTier,
				DatabaseName:          dbName,
				SchemaName:            pinnedSchema,
				Impact:                impact,
			}, nil
		}
		impact.Tables = tables
		observedTables = len(tables)
		liveFindings = append(liveFindings, evaluateTierAFindings(queriedRefs, tables, in.HighRowsThreshold)...)
	}

	explained := 0
	succeededExplains := 0
	for _, st := range in.LintResult.Statements {
		cand := st.Candidate
		item := model.StatementExplainImpact{
			StatementIndex: cand.StatementIndex,
			Kind:           cand.Kind,
		}
		if cand.SkipReason != "" {
			item.Status = cand.SkipReason
			impact.Explains = append(impact.Explains, item)
			continue
		}
		if explained >= model.MaxLiveExplainStatements {
			item.Status = sqllint.ExplainSkipCap
			impact.Explains = append(impact.Explains, item)
			continue
		}
		if _, gErr := pgsql.GuardPG(cand.SynthesizedSelectSQL); gErr != nil {
			item.Status = sqllint.ExplainSkipForbiddenExpr
			impact.Explains = append(impact.Explains, item)
			continue
		}
		explained++
		raw, exErr := s.pgRunner.Explain(execCtx, access.pgConfig, pinnedSchema, cand.SynthesizedSelectSQL)
		if exErr != nil {
			item.Status = model.ExplainImpactStatusFailedTarget
			impact.Explains = append(impact.Explains, item)
			if impact.FailureCode == "" {
				impact.FailureCode, impact.FailureSummary = classifyLivePrecheckFailure(execCtx, exErr)
			}
			continue
		}
		norm, nErr := s.pgNormalizer.Normalize(raw)
		if nErr != nil {
			item.Status = sqllint.ExplainSkipUnsupported
			impact.Explains = append(impact.Explains, item)
			continue
		}
		succeededExplains++
		item, extra := summarizeNormalizedExplain(cand, norm.Nodes, norm.Risks, norm.Truncated, in.HighRowsThreshold, in.highRowsEnabled())
		impact.Explains = append(impact.Explains, item)
		liveFindings = append(liveFindings, extra...)
	}

	status := model.LiveCheckStatusSucceeded
	if observedTables == 0 && succeededExplains == 0 {
		if impact.FailureCode != "" {
			status = model.LiveCheckStatusFailedTarget
		} else {
			status = model.LiveCheckStatusSkippedUnsupported
		}
	}
	return SQLPrecheckInspectionOutcome{
		LiveCheckStatus:       status,
		TargetEnvironmentTier: envTier,
		DatabaseName:          dbName,
		SchemaName:            pinnedSchema,
		Impact:                impact,
		LiveFindings:          liveFindings,
	}, nil
}
