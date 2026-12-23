package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/internal/sqllint"
)

type sqlExecTableInspectorFunc func(
	ctx context.Context,
	engine, rawDSN, databaseName, schemaName, tableName string,
	policy sqlexec.DSNPolicy,
	pin sqlexec.TargetPin,
) (sqlexec.TableSafetyMetadata, error)

// SQLExecDeltaScopeAuditor is the optional HTTP audit adapter calling
// DeltaScope Server POST /v1/audit.
type SQLExecDeltaScopeAuditor interface {
	Audit(ctx context.Context, sqlText, dialect, schemaName, engineVersion string) *model.SQLExecExternalAudit
}

// SQLExecPlanService compiles immutable SQL execution plans from draft change
// requests, verifies live read-only table safety metadata via the bound
// execution credential, optionally runs DeltaScope Server HTTP audit, and
// atomically attaches the compiled plan to the change request.
type SQLExecPlanService struct {
	planRepo   SQLExecPlanRepository
	credRepo   DBExecCredentialRepository
	keyring    *credvault.Keyring
	cfg        config.SQLExecConfig
	deltaScope SQLExecDeltaScopeAuditor
	auditRules SQLAuditRulePolicyResolver
	clock      Clock
	inspectFn  sqlExecTableInspectorFunc
}

// NewSQLExecPlanService constructs a SQLExecPlanService.
func NewSQLExecPlanService(
	planRepo SQLExecPlanRepository,
	credRepo DBExecCredentialRepository,
	keyring *credvault.Keyring,
	cfg config.SQLExecConfig,
	deltaScope SQLExecDeltaScopeAuditor,
	clock Clock,
) *SQLExecPlanService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SQLExecPlanService{
		planRepo:   planRepo,
		credRepo:   credRepo,
		keyring:    keyring,
		cfg:        cfg,
		deltaScope: deltaScope,
		clock:      clock,
		inspectFn:  sqlexec.InspectTableSafety,
	}
}

// WithTableInspector overrides live read-only table metadata probing for tests.
func (s *SQLExecPlanService) WithTableInspector(fn sqlExecTableInspectorFunc) *SQLExecPlanService {
	if s != nil && fn != nil {
		s.inspectFn = fn
	}
	return s
}

// WithSQLAuditRuleService attaches the live per-environment SQL audit rule
// resolver so inline SQL auto-prechecks enforce the change's environment policy
// (falling back to sqllint.Lint when nil).
func (s *SQLExecPlanService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *SQLExecPlanService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

func (s *SQLExecPlanService) dsnPolicy() sqlexec.DSNPolicy {
	return sqlexec.DSNPolicy{
		IsProduction:    s.cfg.IsProduction,
		SSRF:            s.cfg.SSRFPolicy(),
		AllowUnixSocket: s.cfg.AllowUnixSocket,
		ConnectTimeout:  5 * time.Second,
	}
}

// List returns paginated immutable execution plans for changeID newest-first.
func (s *SQLExecPlanService) List(
	ctx context.Context,
	changeID uint64,
	page, pageSize int,
) (model.ChangeSQLExecutionPlanListResponse, error) {
	if changeID == 0 {
		return model.ChangeSQLExecutionPlanListResponse{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if pageSize > model.MaxSQLExecPlanListPageSize {
		pageSize = model.MaxSQLExecPlanListPageSize
	}
	page, pageSize = model.NormalizePagination(page, pageSize)

	items, total, parentTier, err := s.planRepo.ListExecutionPlans(ctx, changeID, page, pageSize)
	if err != nil {
		return model.ChangeSQLExecutionPlanListResponse{}, err
	}
	if err := RequireMFAForProductionTier(ctx, parentTier); err != nil {
		return model.ChangeSQLExecutionPlanListResponse{}, err
	}
	for _, item := range items {
		tier := item.TargetEnvironmentTier
		if err := RequireMFAForProductionTier(ctx, &tier); err != nil {
			return model.ChangeSQLExecutionPlanListResponse{}, err
		}
	}
	if items == nil {
		items = []model.ChangeSQLExecutionPlan{}
	}
	return model.ChangeSQLExecutionPlanListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// CompileAndAttach compiles one deterministic immutable execution plan from a
// draft change request's SQL (either explicit precheckId, latest precheck, or
// inline SQL auto-linted into a new change_sql_prechecks row), verifies live
// table safety and optional DeltaScope Server audit, and marks the change as
// execution_kind='managed_sql'.
func (s *SQLExecPlanService) CompileAndAttach(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLExecutionPlanCreateRequest,
) (model.ChangeSQLExecutionPlan, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLExecutionPlan{}, ErrQueryCredentialForbidden
	}
	if s.keyring == nil {
		return model.ChangeSQLExecutionPlan{}, errors.New("credential vault keyring is not configured")
	}
	if changeID == 0 {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if req.ExecCredentialID == 0 {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: execCredentialId must be positive", ErrValidationFailed)
	}
	if req.PrecheckID != nil && *req.PrecheckID == 0 {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: precheckId must be positive", ErrValidationFailed)
	}
	if req.PrecheckID != nil && strings.TrimSpace(req.SQL) != "" {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: specify either precheckId or sql, not both", ErrValidationFailed)
	}

	dbName, err := model.ValidatePlainTextInput("databaseName", req.DatabaseName, 1, model.MaxSQLExecDatabaseNameLen, false)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}
	var schemaName string
	if strings.TrimSpace(req.SchemaName) != "" {
		schemaName, err = model.ValidatePlainTextInput("schemaName", req.SchemaName, 1, model.MaxSQLExecDatabaseNameLen, false)
		if err != nil {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
	}

	mode := strings.ToLower(strings.TrimSpace(req.ExecutionMode))
	if mode == "" {
		mode = model.SQLExecModeDMLSingleTX
	}
	if !model.IsValidSQLExecMode(mode) {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: unsupported executionMode %q", ErrValidationFailed, req.ExecutionMode)
	}

	parent, err := s.planRepo.GetPlanCompileParent(ctx, changeID, req.PrecheckID)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if parent.ChangeStatus != model.ChangeStatusDraft {
		return model.ChangeSQLExecutionPlan{}, ErrChangeInvalidTransition
	}
	if parent.ChangeType != model.ChangeTypeDatabaseDML && parent.ChangeType != model.ChangeTypeDatabaseDDL {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: execution plans require changeType database_dml or database_ddl", ErrValidationFailed)
	}
	if err := RequireMFAForProductionTier(ctx, parent.EnvironmentTier); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}

	cred, err := s.credRepo.GetCredentialByID(ctx, req.ExecCredentialID)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if !cred.Enabled {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: execution credential is disabled", ErrSQLExecPlanRejected)
	}

	matchedDB, ok := findAllowedDatabase(cred.AllowedDatabases, dbName)
	if !ok {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: database %q is not in execution credential allowlist", ErrSQLExecPlanRejected, dbName)
	}
	dbName = matchedDB

	if !model.ModeCompatibleWithEngine(cred.Engine, mode) {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: execution mode %q is incompatible with engine %q", ErrSQLExecPlanRejected, mode, cred.Engine)
	}
	if !containsFold(cred.AllowedModes, mode) {
		return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: mode %q is not permitted by execution credential", ErrSQLExecPlanRejected, mode)
	}

	live, err := s.credRepo.GetLiveResourceInfo(ctx, cred.ResourceID)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if live == nil || live.Archived || live.ResourceType != "database_instance" ||
		!strings.EqualFold(strings.TrimSpace(live.ProfileHost), strings.TrimSpace(cred.BoundHost)) ||
		live.ProfilePort != cred.BoundPort {
		return model.ChangeSQLExecutionPlan{}, ErrSQLExecPlanMismatch
	}
	targetTier := strings.TrimSpace(live.EnvironmentTier)
	if targetTier == "" {
		targetTier = model.EnvironmentTierProduction
	}
	if err := RequireMFAForProductionTier(ctx, &targetTier); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}
	if err := s.planRepo.ValidatePlanTargetBinding(ctx, parent, cred.ResourceID); err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}

	if cred.Engine == model.DBExecEnginePostgreSQL && schemaName == "" {
		schemaName = "public"
	} else if cred.Engine != model.DBExecEnginePostgreSQL {
		schemaName = ""
	}

	// Resolve bounded execution caps strictly within credential ceiling.
	isProd := isProductionOrUnknownTier(parent.EnvironmentTier, targetTier)
	bounds, err := resolveSQLExecPlanBounds(cred, mode, req, isProd)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, err
	}

	// Resolve source SQL + precheck provenance.
	var (
		sqlText        string
		originalSQLSHA string
		precheckID     uint64
		autoPrecheck   *AttachSQLPrecheckInput
		targetTable    string
	)
	lintDialect := sqlLintDialectForExecEngine(cred.Engine)
	if mode == model.SQLExecModePGRepack {
		var explicitTarget string
		if req.PGRepackOptions != nil {
			explicitTarget = strings.TrimSpace(req.PGRepackOptions.TargetTable)
		}
		if req.PrecheckID != nil || (strings.TrimSpace(req.SQL) == "" && explicitTarget == "" && parent.Precheck != nil) {
			if parent.Precheck == nil {
				return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: precheckId not found on change request", ErrValidationFailed)
			}
			if parent.Precheck.ChangeSpecSHA256 != parent.ChangeSpecSHA256 {
				return model.ChangeSQLExecutionPlan{}, ErrChangeSpecChanged
			}
			if !sqlPrecheckEngineMatchesExecEngine(parent.Precheck.Engine, cred.Engine) {
				return model.ChangeSQLExecutionPlan{}, ErrSQLExecPlanMismatch
			}
			if parent.Precheck.TargetResourceID != nil && *parent.Precheck.TargetResourceID != cred.ResourceID {
				return model.ChangeSQLExecutionPlan{}, ErrSQLExecPlanMismatch
			}
			parsed, dirOpts, pErr := sqlexec.ParsePGRepackInput(dbName, schemaName, parent.Precheck.SQLText, explicitTarget)
			if pErr != nil {
				return model.ChangeSQLExecutionPlan{}, mapSQLExecCompileError(pErr)
			}
			if mErr := mergePGRepackDirectiveBounds(bounds.PGRepackOptions, req.PGRepackOptions, dirOpts); mErr != nil {
				return model.ChangeSQLExecutionPlan{}, mErr
			}
			schemaName = parsed.SchemaName
			targetTable = parsed.TableName
			sqlText = parent.Precheck.SQLText
			originalSQLSHA = parent.Precheck.SQLSHA256
			precheckID = parent.Precheck.ID
		} else {
			parsed, dirOpts, pErr := sqlexec.ParsePGRepackInput(dbName, schemaName, req.SQL, explicitTarget)
			if pErr != nil {
				return model.ChangeSQLExecutionPlan{}, mapSQLExecCompileError(pErr)
			}
			if mErr := mergePGRepackDirectiveBounds(bounds.PGRepackOptions, req.PGRepackOptions, dirOpts); mErr != nil {
				return model.ChangeSQLExecutionPlan{}, mErr
			}
			schemaName = parsed.SchemaName
			targetTable = parsed.TableName

			effectiveSQL := strings.TrimSpace(req.SQL)
			if effectiveSQL == "" {
				if bounds.PGRepackOptions != nil && bounds.PGRepackOptions.OnlyIndexes {
					effectiveSQL = fmt.Sprintf("REINDEX TABLE CONCURRENTLY %s;", parsed.ObjectName)
				} else {
					effectiveSQL = fmt.Sprintf("VACUUM (ANALYZE) %s;", parsed.ObjectName)
				}
			}
			resID := cred.ResourceID
			tierCopy := targetTier
			if sqlexec.IsPGRepackDirectiveText(effectiveSQL) {
				sum := sha256.Sum256([]byte(effectiveSQL))
				shaHex := hex.EncodeToString(sum[:])
				autoPrecheck = &AttachSQLPrecheckInput{
					Engine:                lintDialect,
					TargetResourceID:      &resID,
					TargetEnvironmentTier: &tierCopy,
					DatabaseName:          dbName,
					SchemaName:            schemaName,
					SQLText:               effectiveSQL,
					SQLSHA256:             shaHex,
					StatementCount:        1,
					RiskLevel:             sqllint.SeverityLow,
					HasCriticalFindings:   false,
					FindingsTruncated:     false,
					FindingsJSON:          []byte("[]"),
					LiveCheckStatus:       model.LiveCheckStatusNotRequested,
				}
				sqlText = effectiveSQL
				originalSQLSHA = shaHex
			} else {
				var (
					lintRes sqllint.Result
					lErr    error
				)
				if s.auditRules != nil {
					envID := uint64(0)
					if parent.ScopeEnvironmentID != nil {
						envID = *parent.ScopeEnvironmentID
					}
					policy, pErr := s.auditRules.ResolveEffectivePolicy(ctx, envID)
					if pErr != nil {
						return model.ChangeSQLExecutionPlan{}, pErr
					}
					lintRes, lErr = sqllint.LintWithPolicy(lintDialect, effectiveSQL, policy)
				} else {
					lintRes, lErr = sqllint.Lint(lintDialect, effectiveSQL)
				}
				if lErr != nil {
					if errors.Is(lErr, sqllint.ErrInvalidInput) {
						return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: %v", ErrValidationFailed, lErr)
					}
					return model.ChangeSQLExecutionPlan{}, lErr
				}
				findingsBytes, mErr := json.Marshal(toModelFindings(lintRes.Findings))
				if mErr != nil {
					return model.ChangeSQLExecutionPlan{}, fmt.Errorf("marshal auto precheck findings: %w", mErr)
				}
				autoPrecheck = &AttachSQLPrecheckInput{
					Engine:                lintRes.Engine,
					TargetResourceID:      &resID,
					TargetEnvironmentTier: &tierCopy,
					DatabaseName:          dbName,
					SchemaName:            schemaName,
					SQLText:               effectiveSQL,
					SQLSHA256:             lintRes.SQLSHA256,
					StatementCount:        lintRes.StatementCount,
					RiskLevel:             lintRes.RiskLevel,
					HasCriticalFindings:   lintRes.HasCriticalFindings,
					FindingsTruncated:     lintRes.FindingsTruncated,
					FindingsJSON:          findingsBytes,
					LiveCheckStatus:       model.LiveCheckStatusNotRequested,
				}
				sqlText = effectiveSQL
				originalSQLSHA = lintRes.SQLSHA256
			}
		}
	} else {
		if strings.TrimSpace(req.SQL) != "" {
			var (
				lintRes sqllint.Result
				lErr    error
			)
			if s.auditRules != nil {
				envID := uint64(0)
				if parent.ScopeEnvironmentID != nil {
					envID = *parent.ScopeEnvironmentID
				}
				policy, pErr := s.auditRules.ResolveEffectivePolicy(ctx, envID)
				if pErr != nil {
					return model.ChangeSQLExecutionPlan{}, pErr
				}
				lintRes, lErr = sqllint.LintWithPolicy(lintDialect, req.SQL, policy)
			} else {
				lintRes, lErr = sqllint.Lint(lintDialect, req.SQL)
			}
			if lErr != nil {
				if errors.Is(lErr, sqllint.ErrInvalidInput) {
					return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: %v", ErrValidationFailed, lErr)
				}
				return model.ChangeSQLExecutionPlan{}, lErr
			}
			findingsBytes, mErr := json.Marshal(toModelFindings(lintRes.Findings))
			if mErr != nil {
				return model.ChangeSQLExecutionPlan{}, fmt.Errorf("marshal auto precheck findings: %w", mErr)
			}
			resID := cred.ResourceID
			tierCopy := targetTier
			autoPrecheck = &AttachSQLPrecheckInput{
				Engine:                lintRes.Engine,
				TargetResourceID:      &resID,
				TargetEnvironmentTier: &tierCopy,
				DatabaseName:          dbName,
				SchemaName:            schemaName,
				SQLText:               req.SQL,
				SQLSHA256:             lintRes.SQLSHA256,
				StatementCount:        lintRes.StatementCount,
				RiskLevel:             lintRes.RiskLevel,
				HasCriticalFindings:   lintRes.HasCriticalFindings,
				FindingsTruncated:     lintRes.FindingsTruncated,
				FindingsJSON:          findingsBytes,
				LiveCheckStatus:       model.LiveCheckStatusNotRequested,
			}
			sqlText = req.SQL
			originalSQLSHA = lintRes.SQLSHA256
		} else {
			if parent.Precheck == nil {
				return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: sql or an attached precheckId is required", ErrValidationFailed)
			}
			if parent.Precheck.ChangeSpecSHA256 != parent.ChangeSpecSHA256 {
				return model.ChangeSQLExecutionPlan{}, ErrChangeSpecChanged
			}
			if !sqlPrecheckEngineMatchesExecEngine(parent.Precheck.Engine, cred.Engine) {
				return model.ChangeSQLExecutionPlan{}, ErrSQLExecPlanMismatch
			}
			if parent.Precheck.TargetResourceID != nil && *parent.Precheck.TargetResourceID != cred.ResourceID {
				return model.ChangeSQLExecutionPlan{}, ErrSQLExecPlanMismatch
			}
			sqlText = parent.Precheck.SQLText
			originalSQLSHA = parent.Precheck.SQLSHA256
			precheckID = parent.Precheck.ID
		}

		// Closed-grammar AST parsing BEFORE touching the target database.
		if model.IsSQLExecDMLMode(mode) {
			parsed, pErr := sqlexec.ParseDMLTarget(cred.Engine, dbName, schemaName, sqlText)
			if pErr != nil {
				return model.ChangeSQLExecutionPlan{}, mapSQLExecCompileError(pErr)
			}
			targetTable = parsed.TableName
			if cred.Engine == model.DBExecEnginePostgreSQL && parsed.SchemaName != "" {
				schemaName = parsed.SchemaName
				if autoPrecheck != nil {
					autoPrecheck.SchemaName = schemaName
				}
			}
		} else {
			parsed, pErr := sqlexec.ParseDDLTarget(cred.Engine, mode, dbName, schemaName, sqlText)
			if pErr != nil {
				return model.ChangeSQLExecutionPlan{}, mapSQLExecCompileError(pErr)
			}
			targetTable = parsed.TableName
			if cred.Engine == model.DBExecEnginePostgreSQL && parsed.SchemaName != "" {
				schemaName = parsed.SchemaName
				if autoPrecheck != nil {
					autoPrecheck.SchemaName = schemaName
				}
			}
		}
	}

	// Live read-only table safety inspection strictly outside control-plane TX.
	rawDSN, err := s.keyring.DecryptContext(ctx, DBExecCredentialAAD(cred.SecretRef), cred.DSNCiphertext)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, errors.New("failed to decrypt execution credential")
	}
	pin := sqlexec.TargetPin{Host: cred.BoundHost, Port: cred.BoundPort}
	meta, err := s.inspectFn(ctx, cred.Engine, rawDSN, dbName, schemaName, targetTable, s.dsnPolicy(), pin)
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, mapSQLExecInspectError(err)
	}

	steps, err := sqlexec.CompilePlan(mode, sqlexec.CompileInput{
		Engine:       cred.Engine,
		DatabaseName: dbName,
		SchemaName:   schemaName,
		SQL:          sqlText,
		Bounds:       bounds,
		TableMeta:    meta,
		IsProduction: isProd,
	})
	if err != nil {
		return model.ChangeSQLExecutionPlan{}, mapSQLExecCompileError(err)
	}

	// Optional DeltaScope Server HTTP audit on the compiled rendered statement(s)
	// (skipped for physical pg_repack runner commands which are not schema SQL).
	var extAudit *model.SQLExecExternalAudit
	if s.deltaScope != nil && len(steps) > 0 && mode != model.SQLExecModePGRepack {
		auditSQLParts := make([]string, len(steps))
		for i, st := range steps {
			auditSQLParts[i] = st.RenderedSQL
		}
		extAudit = s.deltaScope.Audit(ctx, strings.Join(auditSQLParts, ";\n"), cred.Engine, schemaName, meta.EngineVersion)
		if extAudit != nil && extAudit.Verdict == "reject" {
			return model.ChangeSQLExecutionPlan{}, fmt.Errorf("%w: rejected by DeltaScope audit policy (%d blocker(s))", ErrSQLExecPlanRejected, auditBlockerCount(extAudit))
		}
	}

	return s.planRepo.SaveExecutionPlanWithAudit(ctx, actor, changeID, SQLExecPlanSaveInput{
		ExpectedChangeSpecSHA256:    parent.ChangeSpecSHA256,
		PrecheckID:                  precheckID,
		AutoPrecheck:                autoPrecheck,
		OriginalSQLSHA256:           originalSQLSHA,
		PhysicalEngine:              cred.Engine,
		ServerFlavor:                meta.ServerFlavor,
		EngineVersion:               meta.EngineVersion,
		TargetResourceID:            cred.ResourceID,
		TargetEnvironmentTier:       targetTier,
		DatabaseName:                dbName,
		SchemaName:                  schemaName,
		ExecCredentialID:            cred.ID,
		ExecCredentialPolicyVersion: cred.PolicyVersion,
		ExecutionMode:               mode,
		RenderedSteps:               steps,
		Bounds:                      bounds,
		ExternalAudit:               extAudit,
		Now:                         s.clock.Now().UTC().Truncate(time.Microsecond),
	})
}

func findAllowedDatabase(allowlist []string, target string) (string, bool) {
	for _, entry := range allowlist {
		if strings.EqualFold(strings.TrimSpace(entry), strings.TrimSpace(target)) {
			return entry, true
		}
	}
	return "", false
}

func containsFold(items []string, target string) bool {
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item), strings.TrimSpace(target)) {
			return true
		}
	}
	return false
}

func sqlLintDialectForExecEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case model.DBExecEngineMySQL:
		return sqllint.EngineMySQL
	case model.DBExecEngineTiDB:
		return sqllint.EngineTiDB
	case model.DBExecEnginePostgreSQL:
		return sqllint.EnginePostgreSQL
	default:
		return strings.ToLower(strings.TrimSpace(engine))
	}
}

func sqlPrecheckEngineMatchesExecEngine(precheckEngine, execEngine string) bool {
	pe := strings.ToLower(strings.TrimSpace(precheckEngine))
	ee := strings.ToLower(strings.TrimSpace(execEngine))
	switch ee {
	case model.DBExecEnginePostgreSQL:
		return pe == sqllint.EnginePostgreSQL
	case model.DBExecEngineTiDB:
		return pe == sqllint.EngineTiDB || pe == sqllint.EngineMySQL
	case model.DBExecEngineMySQL:
		return pe == sqllint.EngineMySQL
	default:
		return pe == ee
	}
}

func auditBlockerCount(a *model.SQLExecExternalAudit) int {
	if a == nil || a.Summary == nil {
		return 0
	}
	return a.Summary.Blockers
}

func mapSQLExecCompileError(err error) error {
	if errors.Is(err, sqlexec.ErrDDLAlgoUnsupported) {
		return fmt.Errorf("%w: %v", ErrSQLExecDDLAlgorithmUnsupported, err)
	}
	if errors.Is(err, sqlexec.ErrPlanRejected) {
		return fmt.Errorf("%w: %v", ErrSQLExecPlanRejected, err)
	}
	return err
}

func resolveSQLExecPlanBounds(
	cred *model.DBExecCredentialRecord,
	mode string,
	req model.ChangeSQLExecutionPlanCreateRequest,
	isProd bool,
) (model.SQLExecPlanBounds, error) {
	stmtTimeout := uint32(model.DefaultSQLExecStmtTimeoutSec)
	if req.StatementTimeoutSec != nil {
		if *req.StatementTimeoutSec < 1 || *req.StatementTimeoutSec > model.MaxSQLExecStmtTimeoutSec {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: statementTimeoutSec must be between 1 and %d", ErrValidationFailed, model.MaxSQLExecStmtTimeoutSec)
		}
		stmtTimeout = *req.StatementTimeoutSec
	}

	bounds := model.SQLExecPlanBounds{
		StatementTimeoutSec: stmtTimeout,
	}

	switch mode {
	case model.SQLExecModeDMLSingleTX:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		maxRows := uint32(1000)
		if cred.MaxDMLRowsPerChange < maxRows {
			maxRows = cred.MaxDMLRowsPerChange
		}
		if req.MaxAffectedRows != nil {
			if *req.MaxAffectedRows == 0 {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxAffectedRows must be positive", ErrValidationFailed)
			}
			if *req.MaxAffectedRows > cred.MaxDMLRowsPerChange {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxAffectedRows (%d) exceeds execution credential limit (%d)", ErrSQLExecPlanRejected, *req.MaxAffectedRows, cred.MaxDMLRowsPerChange)
			}
			maxRows = *req.MaxAffectedRows
		}
		bounds.MaxAffectedRows = maxRows
		return bounds, nil

	case model.SQLExecModeDMLBatched:
		maxRows := uint32(model.DefaultSQLExecBatchedMaxRows)
		if cred.MaxDMLRowsPerChange < maxRows {
			maxRows = cred.MaxDMLRowsPerChange
		}
		if req.MaxAffectedRows != nil {
			if *req.MaxAffectedRows == 0 {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxAffectedRows must be positive", ErrValidationFailed)
			}
			if *req.MaxAffectedRows > cred.MaxDMLRowsPerChange {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxAffectedRows (%d) exceeds execution credential limit (%d)", ErrSQLExecPlanRejected, *req.MaxAffectedRows, cred.MaxDMLRowsPerChange)
			}
			maxRows = *req.MaxAffectedRows
		}
		batchSize := uint32(model.DefaultSQLExecBatchSize)
		if req.BatchSize != nil {
			if *req.BatchSize < model.MinSQLExecBatchSize || *req.BatchSize > model.MaxSQLExecBatchSize {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: batchSize must be between %d and %d", ErrValidationFailed, model.MinSQLExecBatchSize, model.MaxSQLExecBatchSize)
			}
			batchSize = *req.BatchSize
		}
		sleepMs := uint32(model.DefaultSQLExecSleepMs)
		if req.SleepMs != nil {
			if *req.SleepMs > model.MaxSQLExecSleepMs {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: sleepMs must be between 0 and %d", ErrValidationFailed, model.MaxSQLExecSleepMs)
			}
			sleepMs = *req.SleepMs
		}
		maxLagMs := uint32(model.DefaultSQLExecMaxLagMs)
		if req.MaxLagMs != nil {
			if *req.MaxLagMs > model.MaxSQLExecMaxLagMs {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxLagMs must be between 0 and %d", ErrValidationFailed, model.MaxSQLExecMaxLagMs)
			}
			maxLagMs = *req.MaxLagMs
		}
		lagMode, err := model.ValidateSQLExecLagCheckMode(req.LagCheckMode)
		if err != nil {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		if lagMode == model.SQLExecLagCheckRequired && maxLagMs == 0 {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: lagCheckMode=required requires maxLagMs > 0", ErrValidationFailed)
		}
		lagHoldSec := uint32(model.DefaultSQLExecLagHoldTimeoutSec)
		if req.LagHoldTimeoutSec != nil {
			if *req.LagHoldTimeoutSec < 1 || *req.LagHoldTimeoutSec > model.MaxSQLExecLagHoldTimeoutSec {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: lagHoldTimeoutSec must be between 1 and %d", ErrValidationFailed, model.MaxSQLExecLagHoldTimeoutSec)
			}
			lagHoldSec = *req.LagHoldTimeoutSec
		}
		enableRB := req.EnableLocalRollback != nil && *req.EnableLocalRollback
		var rbTTL uint32
		if enableRB {
			if cred.Engine != model.DBExecEnginePostgreSQL {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported on PostgreSQL", ErrSQLExecPlanRejected)
			}
			rbTTL = model.DefaultSQLExecRollbackTTLHours
			if req.RollbackTTLHours != nil {
				if *req.RollbackTTLHours < 1 || *req.RollbackTTLHours > model.MaxSQLExecRollbackTTLHours {
					return model.SQLExecPlanBounds{}, fmt.Errorf("%w: rollbackTtlHours must be between 1 and %d", ErrValidationFailed, model.MaxSQLExecRollbackTTLHours)
				}
				rbTTL = *req.RollbackTTLHours
			}
		} else if req.RollbackTTLHours != nil {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: rollbackTtlHours requires enableLocalRollback=true", ErrValidationFailed)
		}

		bounds.MaxAffectedRows = maxRows
		bounds.BatchSize = batchSize
		bounds.SleepMs = sleepMs
		bounds.MaxLagMs = maxLagMs
		bounds.LagCheckMode = lagMode
		bounds.LagHoldTimeoutSec = lagHoldSec
		bounds.EnableLocalRollback = enableRB
		bounds.RollbackTTLHours = rbTTL
		return bounds, nil

	case model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		lockSec := uint32(model.DefaultMySQLDDLLockTimeoutSec)
		if req.LockTimeoutSec != nil {
			if *req.LockTimeoutSec < 1 || *req.LockTimeoutSec > model.MaxMySQLDDLLockTimeoutSec {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: lockTimeoutSec must be between 1 and %d for MySQL DDL", ErrValidationFailed, model.MaxMySQLDDLLockTimeoutSec)
			}
			lockSec = *req.LockTimeoutSec
		}
		bounds.LockTimeoutSec = lockSec
		return bounds, nil

	case model.SQLExecModePGSafeDDL:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		lockSec := uint32(model.DefaultPGDDLLockTimeoutSec)
		if req.LockTimeoutSec != nil {
			if *req.LockTimeoutSec < 1 || *req.LockTimeoutSec > model.MaxPGDDLLockTimeoutSec {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: lockTimeoutSec must be between 1 and %d for PostgreSQL safe DDL", ErrValidationFailed, model.MaxPGDDLLockTimeoutSec)
			}
			lockSec = *req.LockTimeoutSec
		}
		retries := uint32(model.DefaultPGDDLMaxLockRetries)
		if req.MaxLockRetries != nil {
			if *req.MaxLockRetries > model.MaxPGDDLMaxLockRetries {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxLockRetries must be between 0 and %d", ErrValidationFailed, model.MaxPGDDLMaxLockRetries)
			}
			retries = *req.MaxLockRetries
		}
		bounds.LockTimeoutSec = lockSec
		bounds.MaxLockRetries = retries
		return bounds, nil

	case model.SQLExecModeMySQLGhost:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		chunkSize := uint32(model.DefaultSQLExecBatchSize)
		if req.BatchSize != nil {
			if *req.BatchSize < model.MinSQLExecBatchSize || *req.BatchSize > model.MaxSQLExecBatchSize {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: batchSize must be between %d and %d", ErrValidationFailed, model.MinSQLExecBatchSize, model.MaxSQLExecBatchSize)
			}
			chunkSize = *req.BatchSize
		}
		maxLagMs := uint32(model.DefaultSQLExecMaxLagMs)
		if req.MaxLagMs != nil {
			if *req.MaxLagMs > model.MaxSQLExecMaxLagMs {
				return model.SQLExecPlanBounds{}, fmt.Errorf("%w: maxLagMs must be between 0 and %d", ErrValidationFailed, model.MaxSQLExecMaxLagMs)
			}
			maxLagMs = *req.MaxLagMs
		}
		critLoad, cErr := model.ValidateGhostCriticalLoad(req.CriticalLoad)
		if cErr != nil {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: %v", ErrValidationFailed, cErr)
		}
		cutoverRequired := true
		if req.CutoverRequired != nil {
			cutoverRequired = *req.CutoverRequired
		}
		if isProd && !cutoverRequired {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: cutoverRequired must be true for mysql_ghost on production targets", ErrSQLExecPlanRejected)
		}
		bounds.BatchSize = chunkSize
		bounds.MaxLagMs = maxLagMs
		bounds.CutoverRequired = cutoverRequired
		bounds.AllowOnMaster = req.AllowOnMaster != nil && *req.AllowOnMaster
		bounds.CriticalLoad = critLoad
		return bounds, nil

	case model.SQLExecModePGRepack:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		waitTimeout := uint32(model.DefaultPGRepackWaitTimeoutSec)
		jobs := uint32(model.DefaultPGRepackJobs)
		onlyIndexes := false
		if req.PGRepackOptions != nil {
			onlyIndexes = req.PGRepackOptions.OnlyIndexes
			if req.PGRepackOptions.WaitTimeoutSec != nil {
				if *req.PGRepackOptions.WaitTimeoutSec < model.MinPGRepackWaitTimeoutSec || *req.PGRepackOptions.WaitTimeoutSec > model.MaxPGRepackWaitTimeoutSec {
					return model.SQLExecPlanBounds{}, fmt.Errorf("%w: pgRepackOptions.waitTimeoutSec must be between %d and %d", ErrValidationFailed, model.MinPGRepackWaitTimeoutSec, model.MaxPGRepackWaitTimeoutSec)
				}
				waitTimeout = *req.PGRepackOptions.WaitTimeoutSec
			}
			if req.PGRepackOptions.Jobs != nil {
				if *req.PGRepackOptions.Jobs < model.MinPGRepackJobs || *req.PGRepackOptions.Jobs > model.MaxPGRepackJobs {
					return model.SQLExecPlanBounds{}, fmt.Errorf("%w: pgRepackOptions.jobs must be between %d and %d", ErrValidationFailed, model.MinPGRepackJobs, model.MaxPGRepackJobs)
				}
				jobs = *req.PGRepackOptions.Jobs
			}
		}
		// ALWAYS server-forced true so pg_repack never terminates live application backends!
		bounds.PGRepackOptions = &model.SQLExecPGRepackBounds{
			OnlyIndexes:    onlyIndexes,
			WaitTimeoutSec: waitTimeout,
			Jobs:           jobs,
			NoKillBackend:  true,
		}
		return bounds, nil

	case model.SQLExecModeTiDBNative:
		if req.EnableLocalRollback != nil && *req.EnableLocalRollback {
			return model.SQLExecPlanBounds{}, fmt.Errorf("%w: enableLocalRollback is only supported for PostgreSQL dml_batched", ErrSQLExecPlanRejected)
		}
		return bounds, nil

	default:
		return model.SQLExecPlanBounds{}, fmt.Errorf("%w: unsupported execution mode %q", ErrSQLExecPlanRejected, mode)
	}
}

func mergePGRepackDirectiveBounds(
	bounds *model.SQLExecPGRepackBounds,
	reqOpts *model.SQLExecPGRepackOptions,
	dirOpts *sqlexec.PGRepackDirectiveOptions,
) error {
	if bounds == nil || dirOpts == nil {
		return nil
	}
	if dirOpts.OnlyIndexes != nil && *dirOpts.OnlyIndexes {
		if reqOpts != nil && !reqOpts.OnlyIndexes {
			return fmt.Errorf("%w: pg_repack directive --only-indexes conflicts with pgRepackOptions.onlyIndexes=false", ErrSQLExecPlanRejected)
		}
		bounds.OnlyIndexes = true
	} else if dirOpts.IsCLIDirective && reqOpts != nil && reqOpts.OnlyIndexes {
		return fmt.Errorf("%w: pg_repack directive omits --only-indexes, conflicting with pgRepackOptions.onlyIndexes=true", ErrSQLExecPlanRejected)
	}
	if dirOpts.WaitTimeoutSec != nil {
		if reqOpts != nil && reqOpts.WaitTimeoutSec != nil && *reqOpts.WaitTimeoutSec != *dirOpts.WaitTimeoutSec {
			return fmt.Errorf("%w: pg_repack directive --wait-timeout (%d) conflicts with pgRepackOptions.waitTimeoutSec (%d)", ErrSQLExecPlanRejected, *dirOpts.WaitTimeoutSec, *reqOpts.WaitTimeoutSec)
		}
		bounds.WaitTimeoutSec = *dirOpts.WaitTimeoutSec
	}
	if dirOpts.Jobs != nil {
		if reqOpts != nil && reqOpts.Jobs != nil && *reqOpts.Jobs != *dirOpts.Jobs {
			return fmt.Errorf("%w: pg_repack directive --jobs (%d) conflicts with pgRepackOptions.jobs (%d)", ErrSQLExecPlanRejected, *dirOpts.Jobs, *reqOpts.Jobs)
		}
		bounds.Jobs = *dirOpts.Jobs
	}
	bounds.NoKillBackend = true
	return nil
}

func mapSQLExecInspectError(err error) error {
	switch {
	case errors.Is(err, sqlexec.ErrTargetUnreachable):
		return fmt.Errorf("%w: %v", ErrDBExecCredentialUnreachable, err)
	case errors.Is(err, sqlexec.ErrDSNHostPortMismatch):
		return ErrSQLExecPlanMismatch
	case errors.Is(err, sqlexec.ErrDSNInvalid),
		errors.Is(err, sqlexec.ErrDSNTLSRequired),
		errors.Is(err, sqlexec.ErrDSNTargetBlocked),
		errors.Is(err, sqlexec.ErrUnsupportedEngine):
		return mapSQLExecDSNError(err)
	default:
		return err
	}
}
