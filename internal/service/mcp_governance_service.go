package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

const disclosureExplainHiddenNotice = "Only columns explicitly approved as raw_copy_allowed are listed. All other columns are masked or blocked by ControlHub fail-closed disclosure policy."

// MCPGovernanceService implements Wave 3 BYOA governed SQL draft creation
// (POST /changes/sql-draft) and non-leaking column masking explanation
// (GET /query/disclosure-explain).
type MCPGovernanceService struct {
	access        *TargetAccessResolver
	draftStore    ManagedSQLDraftStore
	policies      schemaDiffDisclosureReader
	auditRules    SQLAuditRulePolicyResolver
	poolCache     *TargetPoolCache
	pgHTTPEntries bool
	clock         Clock

	mysqlDBOpener func(dsn string) (*sql.DB, func(), error)
	tableColsFn   func(ctx context.Context, bound BoundTargetAccess, database, schema, table string) ([]string, error)
}

// NewMCPGovernanceService constructs an MCPGovernanceService.
func NewMCPGovernanceService(
	access *TargetAccessResolver,
	draftStore ManagedSQLDraftStore,
	policies schemaDiffDisclosureReader,
	clock Clock,
) *MCPGovernanceService {
	if clock == nil {
		clock = realSystemClock{}
	}
	svc := &MCPGovernanceService{
		access:     access,
		draftStore: draftStore,
		policies:   policies,
		clock:      clock,
	}
	svc.tableColsFn = svc.readLiveTableColumns
	return svc
}

// WithTargetPoolCache attaches the shared bounded read-only pool cache.
func (s *MCPGovernanceService) WithTargetPoolCache(cache *TargetPoolCache) *MCPGovernanceService {
	if s != nil {
		s.poolCache = cache
	}
	return s
}

// WithPGHTTPEntries configures whether PostgreSQL targets are eligible for personal machine calls.
func (s *MCPGovernanceService) WithPGHTTPEntries(enabled bool) *MCPGovernanceService {
	if s != nil {
		s.pgHTTPEntries = enabled
	}
	return s
}

// WithSQLAuditRuleService attaches the live per-environment SQL audit rule resolver.
func (s *MCPGovernanceService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *MCPGovernanceService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

// CreateSQLDraft validates SQL + target binding and atomically persists a draft
// managed_sql ChangeRequest alongside its pinned immutable lint-only precheck.
// Personal machine tokens are strictly restricted to non-production targets and
// record truthful actor_machine_principal_id attribution on rows and audits.
func (s *MCPGovernanceService) CreateSQLDraft(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.ChangeSQLDraftCreateRequest,
) (model.ChangeSQLDraftCreateResponse, error) {
	var empty model.ChangeSQLDraftCreateResponse
	if s == nil || s.access == nil || s.draftStore == nil {
		return empty, ErrSchemaBackendError
	}
	pc, isPersonal := PersonalMachineCallerFromContext(ctx)
	var auditMachineID *uint64
	if isPersonal {
		mid := pc.MachinePrincipalID
		auditMachineID = &mid
		actor = AuthenticatedUser{ID: pc.OwnerUserID, Role: "editor"}
	} else if actor.ID == 0 || actor.Role == "viewer" {
		return empty, ErrQueryCredentialForbidden
	}

	if err := req.Validate(); err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	target, err := s.access.ResolveTarget(ctx, req.TargetResourceID)
	if err != nil {
		return empty, ErrResourceNotFound
	}
	if isPersonal {
		if !isNonProductionSQLTarget(target) || !eligiblePersonalTarget(target, s.pgHTTPEntries) {
			return empty, ErrQueryNotAllowed
		}
	}
	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return empty, err
	}

	reqEngine := strings.ToLower(strings.TrimSpace(req.Engine))
	targetEngine := normalizeEngineName(target.ConnectionContext.Engine)
	if targetEngine != "" && !sameSQLDraftEngineFamily(reqEngine, targetEngine) {
		return empty, fmt.Errorf("%w: engine %q does not match target engine %q", ErrValidationFailed, reqEngine, targetEngine)
	}

	dbName := strings.TrimSpace(req.DatabaseName)
	schemaName := strings.TrimSpace(req.SchemaName)
	if reqEngine == model.DBExecEnginePostgreSQL {
		if schemaName == "" {
			return empty, fmt.Errorf("%w: schemaName is required for postgresql SQL drafts", ErrValidationFailed)
		}
		if isPGSystemSchema(schemaName) {
			return empty, fmt.Errorf("%w: system schemas cannot be targeted by SQL drafts", ErrValidationFailed)
		}
	} else {
		if schemaName != "" {
			return empty, fmt.Errorf("%w: schemaName must be empty for %s SQL drafts", ErrValidationFailed, reqEngine)
		}
		if isMySQLSystemSchema(dbName) {
			return empty, fmt.Errorf("%w: system databases cannot be targeted by SQL drafts", ErrValidationFailed)
		}
	}

	policy := sqllint.DefaultEffectivePolicy()
	if s.auditRules != nil {
		var pErr error
		policy, pErr = s.auditRules.ResolveEffectivePolicy(ctx, target.EnvironmentID)
		if pErr != nil {
			return empty, pErr
		}
	}
	lintRes, lErr := sqllint.LintWithPolicy(sqlLintDialectForExecEngine(reqEngine), req.SQL, policy)
	if lErr != nil {
		if errors.Is(lErr, sqllint.ErrInvalidInput) {
			return empty, fmt.Errorf("%w: %v", ErrValidationFailed, lErr)
		}
		return empty, lErr
	}
	if lintRes.StatementCount != 1 {
		return empty, fmt.Errorf("%w: managed SQL draft must contain exactly 1 statement, got %d", ErrValidationFailed, lintRes.StatementCount)
	}
	findingsBytes, mErr := json.Marshal(toModelFindings(lintRes.Findings))
	if mErr != nil {
		return empty, fmt.Errorf("marshal lint findings: %w", mErr)
	}

	risk := strings.ToLower(strings.TrimSpace(req.RiskLevel))
	if risk == "" {
		switch {
		case lintRes.HasCriticalFindings:
			risk = model.ChangeRiskHigh
		case lintRes.RiskLevel == sqllint.SeverityHigh || lintRes.RiskLevel == sqllint.SeverityMedium:
			risk = model.ChangeRiskMedium
		default:
			risk = model.ChangeRiskLow
		}
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		desc = fmt.Sprintf("Governed SQL change draft targeting %s (%s).", dbName, reqEngine)
	}

	tierCopy := targetEnvTierString(target)
	resID := target.ResourceID
	var extraChanges []model.AuditChange
	if isPersonal {
		extraChanges = append(extraChanges, model.AuditChange{
			Field:     "change.requesterUserId",
			Operation: model.AuditChangeAdd,
			After:     actor.ID,
		})
	}
	chg, precheck, err := s.draftStore.CreateManagedSQLDraftWithPrecheck(ctx, ManagedSQLDraftCreateInput{
		Requester:        actor,
		TargetResourceID: resID,
		OwningTeamID:     req.OwningTeamID,
		Title:            strings.TrimSpace(req.Title),
		Description:      desc,
		ChangeType:       strings.ToLower(strings.TrimSpace(req.ChangeType)),
		RiskLevel:        risk,
		RollbackPlan:     req.RollbackPlan,
		Precheck: AttachSQLPrecheckInput{
			Engine:                  lintRes.Engine,
			TargetResourceID:        &resID,
			TargetEnvironmentTier:   &tierCopy,
			DatabaseName:            dbName,
			SchemaName:              schemaName,
			SQLText:                 req.SQL,
			SQLSHA256:               lintRes.SQLSHA256,
			StatementCount:          lintRes.StatementCount,
			RiskLevel:               lintRes.RiskLevel,
			HasCriticalFindings:     lintRes.HasCriticalFindings,
			FindingsTruncated:       lintRes.FindingsTruncated,
			FindingsJSON:            findingsBytes,
			LiveCheckStatus:         model.LiveCheckStatusNotRequested,
			ActorMachinePrincipalID: auditMachineID,
		},
		EnforceMFA:        true,
		AuditMachineID:    auditMachineID,
		AuditEventType:    "change.sql_draft.created",
		ExtraAuditChanges: extraChanges,
		Now:               s.clock.Now().UTC(),
	})
	if err != nil {
		return empty, err
	}
	return model.ChangeSQLDraftCreateResponse{
		Change:     chg,
		Precheck:   precheck,
		ReviewPath: fmt.Sprintf("/changes/%d", chg.ID),
	}, nil
}

// ExplainDisclosure returns effective per-column masking policies for one table.
// Personal tokens and non-admin operators strictly receive shareable_only
// (raw_copy_allowed) columns with a generic fail-closed notice — never leaking
// hidden column names or table existence. Authorized human admins receive the
// complete 3-mode inventory (raw_copy_allowed / masked_no_copy / blocked).
func (s *MCPGovernanceService) ExplainDisclosure(
	ctx context.Context,
	actor AuthenticatedUser,
	targetResourceID uint64,
	databaseName, schemaName, tableName string,
) (model.DisclosureExplainResponse, error) {
	var empty model.DisclosureExplainResponse
	if s == nil || s.access == nil || s.policies == nil {
		return empty, ErrSchemaBackendError
	}
	if targetResourceID == 0 {
		return empty, fmt.Errorf("%w: targetResourceId must be positive", ErrValidationFailed)
	}
	dbName, err := model.ValidatePlainTextInput("databaseName", databaseName, 1, model.MaxSQLExecDatabaseNameLen, false)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	tblName, err := model.ValidatePlainTextInput("tableName", tableName, 1, model.MaxSQLExecDatabaseNameLen, false)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var schName string
	if strings.TrimSpace(schemaName) != "" {
		schName, err = model.ValidatePlainTextInput("schemaName", schemaName, 1, model.MaxSQLExecDatabaseNameLen, false)
		if err != nil {
			return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}

	target, err := s.access.ResolveTarget(ctx, targetResourceID)
	if err != nil {
		return empty, ErrQueryTargetNotFound
	}
	if err := requireMFAForProductionTarget(ctx, target); err != nil {
		return empty, err
	}

	isPersonal := IsPersonalMachineContext(ctx)
	if isPersonal {
		if !isNonProductionSQLTarget(target) || !eligiblePersonalTarget(target, s.pgHTTPEntries) {
			return empty, ErrQueryNotAllowed
		}
	}

	engine := normalizeEngineName(target.ConnectionContext.Engine)
	if engine != "mysql" && engine != "percona" && engine != "mariadb" && engine != "tidb" && !isPGEngine(engine) {
		return empty, fmt.Errorf("%w: disclosure explain supports mysql, percona, mariadb, tidb, and postgresql targets", ErrValidationFailed)
	}
	if isPGEngine(engine) {
		if schName == "" {
			return empty, fmt.Errorf("%w: schemaName is required for postgresql targets", ErrValidationFailed)
		}
		if isPGSystemSchema(schName) {
			return empty, fmt.Errorf("%w: system schemas cannot be explained", ErrValidationFailed)
		}
	} else {
		if schName != "" {
			return empty, fmt.Errorf("%w: schemaName must be empty for %s targets", ErrValidationFailed, engine)
		}
		if isMySQLSystemSchema(dbName) {
			return empty, fmt.Errorf("%w: system databases cannot be explained", ErrValidationFailed)
		}
	}

	policies, err := s.policies.ListPoliciesByScope(ctx, target.ResourceID, dbName, schName)
	if err != nil {
		return empty, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}

	// Non-admin humans and ALL personal machine tokens strictly see shareable_only
	// (raw_copy_allowed) columns without touching target catalogs — zero hidden
	// column or object existence leakage (P0-1).
	if isPersonal || actor.Role != "admin" {
		cols := make([]model.DisclosureExplainColumn, 0)
		for _, p := range policies {
			if p.ObjectName == tblName && p.Mode == model.ResultDisclosureRawCopyAllowed {
				cols = append(cols, model.DisclosureExplainColumn{
					ColumnName:  p.ColumnName,
					Mode:        string(model.ResultDisclosureRawCopyAllowed),
					CopyAllowed: true,
					Reason:      model.DisclosureExplainReasonExplicitPolicy,
				})
			}
		}
		slices.SortFunc(cols, func(a, b model.DisclosureExplainColumn) int {
			return strings.Compare(a.ColumnName, b.ColumnName)
		})
		return model.DisclosureExplainResponse{
			TargetResourceID:    target.ResourceID,
			Engine:              engine,
			DatabaseName:        dbName,
			SchemaName:          schName,
			TableName:           tblName,
			VisibilityScope:     model.DisclosureExplainVisibilityShareableOnly,
			DefaultPolicy:       model.DisclosureExplainDefaultPolicyBlocked,
			HiddenColumnsNotice: disclosureExplainHiddenNotice,
			Columns:             cols,
		}, nil
	}

	// Authorized human admin: resolve read-only live metadata to explain all 3 states.
	bound, err := s.access.ResolveMetadata(ctx, actor.ID, target.ResourceID, dbName)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return empty, ErrQueryTargetNotFound
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			return empty, fmt.Errorf("%w: %s", ErrSchemaNotAllowed, accessErr.Error())
		}
		return empty, err
	}
	if err := requireMFAForProductionTarget(ctx, bound.Target); err != nil {
		return empty, err
	}
	if !isPGEngine(engine) {
		dsnCfg, parseErr := mysqldriver.ParseDSN(bound.dsn)
		if parseErr != nil || dsnCfg.MultiStatements {
			return empty, fmt.Errorf("%w: target DSN fails multi-statement safety check", ErrSchemaNotAllowed)
		}
		if dsnCfg.DBName != "" && dsnCfg.DBName != dbName {
			return empty, fmt.Errorf("%w: databaseName must match bound MySQL connection database %q", ErrValidationFailed, dsnCfg.DBName)
		}
	}

	readCtx, cancel := context.WithTimeout(ctx, precheckProdTimeout)
	defer cancel()
	liveCols, err := s.tableColsFn(readCtx, bound, dbName, schName, tblName)
	if err != nil {
		return empty, err
	}
	if len(liveCols) == 0 {
		return empty, ErrSchemaNotFound
	}

	polByCol := make(map[string]model.ResultDisclosureMode, len(policies))
	for _, p := range policies {
		if p.ObjectName == tblName {
			polByCol[p.ColumnName] = p.Mode
		}
	}
	outCols := make([]model.DisclosureExplainColumn, 0, len(liveCols))
	for _, colName := range liveCols {
		if mode, ok := polByCol[colName]; ok {
			outCols = append(outCols, model.DisclosureExplainColumn{
				ColumnName:  colName,
				Mode:        string(mode),
				CopyAllowed: mode == model.ResultDisclosureRawCopyAllowed,
				Reason:      model.DisclosureExplainReasonExplicitPolicy,
			})
		} else {
			outCols = append(outCols, model.DisclosureExplainColumn{
				ColumnName:  colName,
				Mode:        "blocked",
				CopyAllowed: false,
				Reason:      model.DisclosureExplainReasonFailClosedDefault,
			})
		}
	}
	return model.DisclosureExplainResponse{
		TargetResourceID: target.ResourceID,
		Engine:           engine,
		DatabaseName:     dbName,
		SchemaName:       schName,
		TableName:        tblName,
		VisibilityScope:  model.DisclosureExplainVisibilityFullAdmin,
		DefaultPolicy:    model.DisclosureExplainDefaultPolicyBlocked,
		Columns:          outCols,
	}, nil
}

func (s *MCPGovernanceService) readLiveTableColumns(
	ctx context.Context,
	bound BoundTargetAccess,
	database, schema, table string,
) ([]string, error) {
	if bound.pgConfig != nil {
		var cols []string
		err := withPGSchemaPooled(ctx, s.poolCache, bound.pgConfig, database, func(txCtx context.Context, tx pgx.Tx) error {
			rows, qErr := tx.Query(txCtx, `
				SELECT a.attname::text
				FROM pg_catalog.pg_attribute a
				JOIN pg_catalog.pg_class c ON c.oid = a.attrelid
				JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = $1
				  AND c.relname = $2
				  AND c.relkind IN ('r', 'p', 'v', 'm')
				  AND a.attnum > 0
				  AND NOT a.attisdropped
				ORDER BY a.attnum ASC
				LIMIT 256
			`, schema, table)
			if qErr != nil {
				return mapDiffTargetError(txCtx, qErr)
			}
			defer rows.Close()
			for rows.Next() {
				var name string
				if sErr := rows.Scan(&name); sErr != nil {
					return mapDiffTargetError(txCtx, sErr)
				}
				cols = append(cols, name)
			}
			if rErr := rows.Err(); rErr != nil {
				return mapDiffTargetError(txCtx, rErr)
			}
			return nil
		})
		if err != nil {
			return nil, mapDiffTargetError(ctx, err)
		}
		return cols, nil
	}

	var (
		db      *sql.DB
		release func()
		err     error
	)
	if s.mysqlDBOpener != nil {
		db, release, err = s.mysqlDBOpener(bound.dsn)
	} else if s.poolCache != nil {
		db, release, err = s.poolCache.AcquireMySQL(bound.dsn)
	} else {
		db, err = sql.Open("mysql", bound.dsn)
		if err == nil {
			release = func() { _ = db.Close() }
		}
	}
	if err != nil {
		return nil, mapDiffTargetError(ctx, err)
	}
	defer release()

	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return nil, mapDiffTargetError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		SELECT COLUMN_NAME
		FROM information_schema.COLUMNS
		WHERE BINARY TABLE_SCHEMA = BINARY ?
		  AND BINARY TABLE_NAME = BINARY ?
		ORDER BY ORDINAL_POSITION ASC
		LIMIT 256
	`, database, table)
	if err != nil {
		return nil, mapDiffTargetError(ctx, err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, mapDiffTargetError(ctx, err)
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		return nil, mapDiffTargetError(ctx, err)
	}
	return cols, nil
}

func sameSQLDraftEngineFamily(reqEngine, targetEngine string) bool {
	if isPGEngine(reqEngine) && isPGEngine(targetEngine) {
		return true
	}
	isMySQLFamily := func(e string) bool {
		return e == "mysql" || e == "percona" || e == "tidb" || e == "mariadb"
	}
	return isMySQLFamily(reqEngine) && isMySQLFamily(targetEngine)
}
