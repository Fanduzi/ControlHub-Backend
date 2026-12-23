package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/schemadiff"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/internal/sqllint"
)

// Controlled service sentinels for Wave 1 Schema Diff.
var (
	ErrSchemaDiffTargetNotFound       = errors.New("schema diff source or target resource not found")
	ErrSchemaDiffEngineMismatch       = errors.New("schema diff endpoints must belong to the same engine family")
	ErrSchemaDiffStale                = errors.New("schema diff snapshot changed; refresh comparison before creating a change")
	ErrSchemaDiffStatementNotEligible = errors.New("selected schema diff statement is preview-only and not eligible for managed execution")
	ErrSchemaDiffTruncated            = errors.New("schema diff snapshot truncated; cannot safely synthesize managed DDL")
)

// ManagedSQLDraftCreateInput carries all validated parameters needed by the
// shared control-plane transaction that creates a managed_sql draft change
// alongside its initial immutable lint-only precheck row.
type ManagedSQLDraftCreateInput struct {
	Requester         AuthenticatedUser
	TargetResourceID  uint64
	OwningTeamID      *uint64
	Title             string
	Description       string
	ChangeType        string
	RiskLevel         string
	RollbackPlan      *string
	Precheck          AttachSQLPrecheckInput
	EnforceMFA        bool
	AuditMachineID    *uint64
	AuditEventType    string
	ExtraAuditChanges []model.AuditChange
	Now               time.Time
}

// ManagedSQLDraftStore persists a draft managed_sql ChangeRequest + pinned
// immutable lint-only ChangeSQLPrecheck atomically.
type ManagedSQLDraftStore interface {
	CreateManagedSQLDraftWithPrecheck(ctx context.Context, in ManagedSQLDraftCreateInput) (model.ChangeRequest, model.ChangeSQLPrecheck, error)
}

// SchemaDiffAuditWriter persists counts-only operational audits for diff reads.
type SchemaDiffAuditWriter interface {
	InsertAuditEventWithChanges(ctx context.Context, actorUserID uint64, targetResourceID uint64, eventType string, result string, changes []model.AuditChange) error
}

type schemaDiffMachineAuditWriter interface {
	InsertMachineAuditEventWithChanges(ctx context.Context, machinePrincipalID uint64, targetResourceID uint64, eventType string, result string, changes []model.AuditChange) error
}

type schemaDiffDisclosureReader interface {
	ListPoliciesByScope(ctx context.Context, targetResourceID uint64, database, schema string) ([]model.ResultDisclosurePolicy, error)
}

// SchemaDiffService compares two same-family database schemas under strict
// two-sided authorization and synthesizes governed DDL changes without reading
// live business rows.
type SchemaDiffService struct {
	access        *TargetAccessResolver
	poolCache     *TargetPoolCache
	activeQueries *ActiveQueryRegistry
	draftStore    ManagedSQLDraftStore
	auditWriter   SchemaDiffAuditWriter
	policies      schemaDiffDisclosureReader
	auditRules    SQLAuditRulePolicyResolver
	pgHTTPEntries bool
	clock         Clock
	onDiff        func(engineFamily, outcome string)

	mysqlDBOpener func(dsn string) (*sql.DB, func(), error)
	snapshotFn    func(ctx context.Context, bound BoundTargetAccess, databaseName, schemaName string) (schemadiff.Snapshot, error)

	mu            sync.Mutex
	actorInFlight map[uint64]int
	totalInFlight int
}

// NewSchemaDiffService constructs a SchemaDiffService.
func NewSchemaDiffService(
	access *TargetAccessResolver,
	draftStore ManagedSQLDraftStore,
	auditWriter SchemaDiffAuditWriter,
	clock Clock,
) *SchemaDiffService {
	if clock == nil {
		clock = realSystemClock{}
	}
	svc := &SchemaDiffService{
		access:        access,
		draftStore:    draftStore,
		auditWriter:   auditWriter,
		clock:         clock,
		actorInFlight: make(map[uint64]int),
	}
	return svc
}

// WithTargetPoolCache attaches the shared bounded read-only pool cache.
func (s *SchemaDiffService) WithTargetPoolCache(cache *TargetPoolCache) *SchemaDiffService {
	if s != nil {
		s.poolCache = cache
	}
	return s
}

// WithActiveQueryRegistry registers live diff catalog queries for admin visibility.
func (s *SchemaDiffService) WithActiveQueryRegistry(reg *ActiveQueryRegistry) *SchemaDiffService {
	if s != nil {
		s.activeQueries = reg
	}
	return s
}

// WithDisclosurePolicyReader enables personal-token shareable-column filtering on Schema Diff.
func (s *SchemaDiffService) WithDisclosurePolicyReader(reader schemaDiffDisclosureReader) *SchemaDiffService {
	if s != nil {
		s.policies = reader
	}
	return s
}

// WithPGHTTPEntries configures whether PostgreSQL targets are eligible for personal machine calls.
func (s *SchemaDiffService) WithPGHTTPEntries(enabled bool) *SchemaDiffService {
	if s != nil {
		s.pgHTTPEntries = enabled
	}
	return s
}

// WithMetricsObserver attaches a zero-DB-scrape low-cardinality telemetry callback.
func (s *SchemaDiffService) WithMetricsObserver(fn func(engineFamily, outcome string)) *SchemaDiffService {
	if s != nil {
		s.onDiff = fn
	}
	return s
}

// WithSQLAuditRuleService attaches the live per-environment SQL audit rule resolver.
func (s *SchemaDiffService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *SchemaDiffService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

func (s *SchemaDiffService) observeDiff(engineFamily, outcome string) {
	if s != nil && s.onDiff != nil {
		s.onDiff(engineFamily, outcome)
	}
}

type authorizedDiffEndpoint struct {
	bound    BoundTargetAccess
	engine   string
	tier     string
	database string
	schema   string
}

// Compare runs two-sided AccessScope/MFA authorization, binds both endpoints,
// executes read-only catalog reads, computes canonical Schema Diff, and records
// a counts-only audit event.
func (s *SchemaDiffService) Compare(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.SchemaDiffRequest,
) (model.SchemaDiffResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		s.observeDiff("unknown", "denied")
		return model.SchemaDiffResponse{}, ErrQueryCredentialForbidden
	}
	out, dstEP, err := s.runAuthorizedCompare(ctx, actor, req, true)
	fam := out.EngineFamily
	if fam == "" {
		fam = dstEP.engine
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrQueryCredentialForbidden), errors.Is(err, ErrMFAEnrollmentRequired), errors.Is(err, ErrQueryNotAllowed), errors.Is(err, ErrSchemaNotAllowed):
			s.observeDiff(fam, "denied")
		default:
			s.observeDiff(fam, "error")
		}
		return out, err
	}
	if out.Truncated {
		s.observeDiff(fam, "truncated")
	} else {
		s.observeDiff(fam, "succeeded")
	}
	return out, nil
}

// CreateManagedChange re-authorizes both endpoints, re-reads fresh live
// metadata without caching, verifies expectedDiffSha256 + single compileEligible
// statement selection, and creates a draft managed_sql ChangeRequest + pinned
// immutable lint-only precheck in one control-plane transaction.
func (s *SchemaDiffService) CreateManagedChange(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.SchemaDiffCreateChangeRequest,
) (model.SchemaDiffCreateChangeResponse, error) {
	var empty model.SchemaDiffCreateChangeResponse
	if actor.ID == 0 || actor.Role == "viewer" {
		return empty, ErrQueryCredentialForbidden
	}
	if s == nil || s.draftStore == nil {
		return empty, ErrSchemaBackendError
	}
	if err := req.Validate(); err != nil {
		return empty, fmt.Errorf("%w: %v", ErrValidationFailed, err)
	}

	diffReq := model.SchemaDiffRequest{
		SourceTargetID:     req.SourceTargetID,
		SourceDatabase:     req.SourceDatabase,
		SourceSchema:       req.SourceSchema,
		TargetTargetID:     req.TargetTargetID,
		TargetDatabase:     req.TargetDatabase,
		TargetSchema:       req.TargetSchema,
		IncludeDestructive: req.IncludeDestructive,
		TablePrefix:        req.TablePrefix,
		TableNames:         req.TableNames,
	}
	actual, dstEP, err := s.runAuthorizedCompare(ctx, actor, diffReq, false)
	if err != nil {
		fam := actual.EngineFamily
		if fam == "" {
			fam = dstEP.engine
		}
		switch {
		case errors.Is(err, ErrQueryCredentialForbidden), errors.Is(err, ErrMFAEnrollmentRequired), errors.Is(err, ErrQueryNotAllowed), errors.Is(err, ErrSchemaNotAllowed):
			s.observeDiff(fam, "denied")
		default:
			s.observeDiff(fam, "error")
		}
		return empty, err
	}
	if actual.Truncated {
		return empty, ErrSchemaDiffTruncated
	}
	if actual.DiffSHA256 != strings.TrimSpace(req.ExpectedDiffSHA256) {
		return empty, ErrSchemaDiffStale
	}

	var (
		selectedSQL          string
		selectedTable        string
		selectedOpKind       string
		selectedMode         string
		selectedDestructive  bool
		selectedRisky        bool
		selectedAuditField   string
		selectedAuditValue   any
		selectedDescFragment string
	)
	if combTbl := req.SelectedCombinedTable; combTbl != "" {
		var matched *schemadiff.TableDiff
		for i := range actual.TableDiffs {
			if actual.TableDiffs[i].TableName == combTbl {
				matched = &actual.TableDiffs[i]
				break
			}
		}
		if matched == nil || matched.CombinedAlter == nil {
			return empty, fmt.Errorf("%w: selectedCombinedTable %q has no combined ALTER statement in diff output", ErrValidationFailed, combTbl)
		}
		if !matched.CombinedAlter.CompileEligible {
			return empty, fmt.Errorf("%w: %s", ErrSchemaDiffStatementNotEligible, matched.CombinedAlter.PreviewOnlyReason)
		}
		selectedSQL = matched.CombinedAlter.SQL
		selectedTable = matched.TableName
		selectedOpKind = "alter_table_combined"
		selectedMode = matched.CombinedAlter.SuggestedExecutionMode
		selectedDestructive = matched.CombinedAlter.Destructive
		selectedRisky = matched.CombinedAlter.Risky
		selectedAuditField = "schemaDiff.combinedTable"
		selectedAuditValue = matched.TableName
		selectedDescFragment = fmt.Sprintf("combined ALTER on %s (%d clauses)", matched.TableName, matched.CombinedAlter.ClauseCount)
	} else {
		var selected *schemadiff.SynthesizedStatement
		for i := range actual.Statements {
			if actual.Statements[i].Ordinal == req.SelectedStatementOrdinal {
				selected = &actual.Statements[i]
				break
			}
		}
		if selected == nil {
			return empty, fmt.Errorf("%w: selectedStatementOrdinal %d not found in diff output", ErrValidationFailed, req.SelectedStatementOrdinal)
		}
		if !selected.CompileEligible {
			return empty, fmt.Errorf("%w: %s", ErrSchemaDiffStatementNotEligible, selected.PreviewOnlyReason)
		}
		selectedSQL = selected.SQL
		selectedTable = selected.TableName
		selectedOpKind = selected.OperationKind
		selectedMode = selected.SuggestedExecutionMode
		selectedDestructive = selected.Destructive
		selectedRisky = selected.Risky
		selectedAuditField = "schemaDiff.statementOrdinal"
		selectedAuditValue = selected.Ordinal
		selectedDescFragment = fmt.Sprintf("statement #%d: %s", selected.Ordinal, selected.OperationKind)
	}

	// Lint selected statement using mapped dialect and live per-environment SQL audit rules.
	policy := sqllint.DefaultEffectivePolicy()
	if s.auditRules != nil {
		var pErr error
		policy, pErr = s.auditRules.ResolveEffectivePolicy(ctx, dstEP.bound.Target.EnvironmentID)
		if pErr != nil {
			return empty, pErr
		}
	}
	lintRes, lErr := sqllint.LintWithPolicy(sqlLintDialectForExecEngine(dstEP.engine), selectedSQL, policy)
	if lErr != nil {
		return empty, fmt.Errorf("%w: %v", ErrSchemaDiffStatementNotEligible, lErr)
	}
	findingsBytes, mErr := json.Marshal(toModelFindings(lintRes.Findings))
	if mErr != nil {
		return empty, fmt.Errorf("marshal lint findings: %w", mErr)
	}

	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("Schema sync %s on %s.%s", selectedTable, dstEP.database, selectedOpKind)
		if len([]rune(title)) > model.MaxChangeTitleRunes {
			title = string([]rune(title)[:model.MaxChangeTitleRunes])
		}
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		// Never store raw SQL or target metadata secrets in governance description.
		desc = fmt.Sprintf("Generated from governed schema diff %s (source target %d -> target %d, %s).",
			actual.DiffSHA256[:12], actual.Source.TargetResourceID, actual.Target.TargetResourceID, selectedDescFragment)
	}
	risk := strings.TrimSpace(req.RiskLevel)
	if risk == "" {
		switch {
		case selectedDestructive || lintRes.HasCriticalFindings || lintRes.RiskLevel == sqllint.SeverityHigh:
			risk = model.ChangeRiskHigh
		case selectedRisky || lintRes.RiskLevel == sqllint.SeverityMedium || dstEP.tier == model.EnvironmentTierProduction:
			risk = model.ChangeRiskMedium
		default:
			risk = model.ChangeRiskLow
		}
	}

	resID := dstEP.bound.Target.ResourceID
	tierCopy := dstEP.tier
	chg, precheck, err := s.draftStore.CreateManagedSQLDraftWithPrecheck(ctx, ManagedSQLDraftCreateInput{
		Requester:        actor,
		TargetResourceID: resID,
		OwningTeamID:     req.OwningTeamID,
		Title:            title,
		Description:      desc,
		ChangeType:       model.ChangeTypeDatabaseDDL,
		RiskLevel:        risk,
		RollbackPlan:     req.RollbackPlan,
		Precheck: AttachSQLPrecheckInput{
			Engine:                lintRes.Engine,
			TargetResourceID:      &resID,
			TargetEnvironmentTier: &tierCopy,
			DatabaseName:          dstEP.database,
			SchemaName:            dstEP.schema,
			SQLText:               selectedSQL,
			SQLSHA256:             lintRes.SQLSHA256,
			StatementCount:        lintRes.StatementCount,
			RiskLevel:             lintRes.RiskLevel,
			HasCriticalFindings:   lintRes.HasCriticalFindings,
			FindingsTruncated:     lintRes.FindingsTruncated,
			FindingsJSON:          findingsBytes,
			LiveCheckStatus:       model.LiveCheckStatusNotRequested,
		},
		EnforceMFA:     true,
		AuditEventType: "change.sql_draft.created",
		ExtraAuditChanges: []model.AuditChange{
			{Field: "schemaDiff.sha256", Operation: model.AuditChangeAdd, After: actual.DiffSHA256},
			{Field: selectedAuditField, Operation: model.AuditChangeAdd, After: selectedAuditValue},
			{Field: "schemaDiff.suggestedExecutionMode", Operation: model.AuditChangeAdd, After: selectedMode},
		},
		Now: s.clock.Now().UTC(),
	})
	if err != nil {
		s.observeDiff(actual.EngineFamily, "error")
		return empty, err
	}
	s.observeDiff(actual.EngineFamily, "created_change")
	return model.SchemaDiffCreateChangeResponse{
		Change:                 chg,
		Precheck:               precheck,
		SuggestedExecutionMode: selectedMode,
		DiffSHA256:             actual.DiffSHA256,
	}, nil
}

func (s *SchemaDiffService) runAuthorizedCompare(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.SchemaDiffRequest,
	writeAudit bool,
) (model.SchemaDiffResponse, authorizedDiffEndpoint, error) {
	var (
		empty    model.SchemaDiffResponse
		emptyDst authorizedDiffEndpoint
	)
	if s == nil || s.access == nil {
		return empty, emptyDst, ErrSchemaBackendError
	}
	if err := req.Validate(); err != nil {
		return empty, emptyDst, fmt.Errorf("%w: %v", ErrSchemaValidationFailed, err)
	}

	// P0-1 step 1: resolve BOTH targets under caller AccessScope before leaking
	// any engine, tier, connection, or schema detail.
	srcTarget, srcErr := s.access.ResolveTarget(ctx, req.SourceTargetID)
	if srcErr != nil {
		return empty, emptyDst, ErrSchemaDiffTargetNotFound
	}
	dstTarget, dstErr := s.access.ResolveTarget(ctx, req.TargetTargetID)
	if dstErr != nil {
		return empty, emptyDst, ErrSchemaDiffTargetNotFound
	}

	// P0-1 step 2: enforce workspace production MFA policy across BOTH effective tiers.
	if err := requireMFAForProductionTarget(ctx, srcTarget); err != nil {
		return empty, emptyDst, err
	}
	if err := requireMFAForProductionTarget(ctx, dstTarget); err != nil {
		return empty, emptyDst, err
	}
	// Wave 3 personal-token non-production hard boundary on BOTH sides.
	pc, isPersonal := PersonalMachineCallerFromContext(ctx)
	if isPersonal {
		if !isNonProductionSQLTarget(srcTarget) || !isNonProductionSQLTarget(dstTarget) ||
			!eligiblePersonalTarget(srcTarget, s.pgHTTPEntries) || !eligiblePersonalTarget(dstTarget, s.pgHTTPEntries) {
			return empty, emptyDst, ErrQueryNotAllowed
		}
		if s.policies == nil {
			return empty, emptyDst, ErrSchemaBackendError
		}
	}

	srcEngine := normalizeEngineName(srcTarget.ConnectionContext.Engine)
	dstEngine := normalizeEngineName(dstTarget.ConnectionContext.Engine)
	srcFam, fErr := schemadiff.NormalizeEngineFamily(srcEngine)
	if fErr != nil {
		return empty, emptyDst, ErrSchemaDiffEngineMismatch
	}
	dstFam, fErr2 := schemadiff.NormalizeEngineFamily(dstEngine)
	if fErr2 != nil {
		return empty, emptyDst, ErrSchemaDiffEngineMismatch
	}
	if srcFam != dstFam {
		return empty, emptyDst, fmt.Errorf("%w: %s vs %s", ErrSchemaDiffEngineMismatch, srcEngine, dstEngine)
	}
	empty.EngineFamily = string(dstFam)
	emptyDst.engine = dstEngine

	srcDB := strings.TrimSpace(req.SourceDatabase)
	dstDB := strings.TrimSpace(req.TargetDatabase)
	srcSchema := strings.TrimSpace(req.SourceSchema)
	dstSchema := strings.TrimSpace(req.TargetSchema)

	if srcFam == schemadiff.FamilyPostgreSQL {
		if srcSchema == "" || dstSchema == "" {
			return empty, emptyDst, fmt.Errorf("%w: sourceSchema and targetSchema are required for PostgreSQL schema diff", ErrSchemaValidationFailed)
		}
		if isPGSystemSchema(srcSchema) || isPGSystemSchema(dstSchema) {
			return empty, emptyDst, fmt.Errorf("%w: system schemas cannot be used for PostgreSQL schema diff", ErrSchemaValidationFailed)
		}
	} else {
		if srcSchema != "" || dstSchema != "" {
			return empty, emptyDst, fmt.Errorf("%w: schema must be empty for %s schema diff", ErrSchemaValidationFailed, srcEngine)
		}
		if isMySQLSystemSchema(srcDB) || isMySQLSystemSchema(dstDB) {
			return empty, emptyDst, fmt.Errorf("%w: system databases cannot be used for schema diff", ErrSchemaValidationFailed)
		}
	}

	srcBound, err := s.bindEndpoint(ctx, actor.ID, srcTarget, srcDB, srcSchema)
	if err != nil {
		return empty, emptyDst, err
	}
	dstBound, err := s.bindEndpoint(ctx, actor.ID, dstTarget, dstDB, dstSchema)
	if err != nil {
		return empty, emptyDst, err
	}

	releaseSlot, err := s.acquireSlot(actor.ID)
	if err != nil {
		return empty, emptyDst, err
	}
	defer releaseSlot()

	timeout := precheckNonProdTimeout
	if srcTarget.IsProductionEnvironment() || dstTarget.IsProductionEnvironment() {
		timeout = precheckProdTimeout
	}
	execCtx, execCancel := context.WithTimeout(ctx, timeout)
	defer execCancel()

	unregSrc := s.registerActive(ctx, srcBound.bound.Target, actor, srcBound.database, srcBound.schema, execCancel)
	defer unregSrc()
	unregDst := s.registerActive(ctx, dstBound.bound.Target, actor, dstBound.database, dstBound.schema, execCancel)
	defer unregDst()

	normTableNames, err := model.NormalizeSchemaDiffTableNames(req.TableNames)
	if err != nil {
		return empty, emptyDst, fmt.Errorf("%w: %v", ErrSchemaValidationFailed, err)
	}

	readSnap := func(bound BoundTargetAccess, dbName, scName string) (schemadiff.Snapshot, error) {
		if s.snapshotFn != nil {
			snap, sErr := s.snapshotFn(execCtx, bound, dbName, scName)
			if sErr != nil {
				return snap, sErr
			}
			return filterSnapshotByTableNames(snap, normTableNames), nil
		}
		return s.readEndpointSnapshotWithTables(execCtx, bound, dbName, scName, normTableNames)
	}

	srcSnap, err := readSnap(srcBound.bound, srcBound.database, srcBound.schema)
	if err != nil {
		return empty, emptyDst, err
	}
	dstSnap, err := readSnap(dstBound.bound, dstBound.database, dstBound.schema)
	if err != nil {
		return empty, emptyDst, err
	}
	if isPersonal {
		srcSnap, err = filterSnapshotToShareableColumns(ctx, s.policies, srcBound.bound.Target.ResourceID, srcBound.database, srcBound.schema, srcSnap)
		if err != nil {
			return empty, emptyDst, ErrSchemaBackendError
		}
		dstSnap, err = filterSnapshotToShareableColumns(ctx, s.policies, dstBound.bound.Target.ResourceID, dstBound.database, dstBound.schema, dstSnap)
		if err != nil {
			return empty, emptyDst, ErrSchemaBackendError
		}
	}
	if prefix := strings.TrimSpace(req.TablePrefix); prefix != "" {
		srcSnap = filterSnapshotByTablePrefix(srcSnap, prefix)
		dstSnap = filterSnapshotByTablePrefix(dstSnap, prefix)
	}

	diffRes, err := schemadiff.ComputeWithOptions(srcSnap, dstSnap, schemadiff.ComputeOptions{
		IncludeDestructive: req.IncludeDestructive,
		TablePrefix:        strings.TrimSpace(req.TablePrefix),
		TableNames:         normTableNames,
		Validator: func(ep schemadiff.Endpoint, mode, sqlText string) error {
			_, pErr := sqlexec.ParseDDLTarget(ep.Engine, mode, ep.Database, ep.Schema, sqlText)
			return pErr
		},
	})
	if err != nil {
		return empty, emptyDst, fmt.Errorf("%w: %v", ErrSchemaBackendError, err)
	}

	srcTierPtr := srcBound.tier
	dstTierPtr := dstBound.tier
	resp := model.SchemaDiffResponse{
		ContractVersion:    diffRes.ContractVersion,
		EngineFamily:       diffRes.EngineFamily,
		IncludeDestructive: diffRes.IncludeDestructive,
		VisibilityFiltered: isPersonal,
		Source: model.SchemaDiffEndpointSummary{
			TargetResourceID: srcBound.bound.Target.ResourceID,
			DisplayName:      srcBound.bound.Target.DisplayName,
			Engine:           srcBound.engine,
			EnvironmentTier:  &srcTierPtr,
			Database:         srcBound.database,
			Schema:           srcBound.schema,
			TableCount:       len(srcSnap.Tables),
		},
		Target: model.SchemaDiffEndpointSummary{
			TargetResourceID: dstBound.bound.Target.ResourceID,
			DisplayName:      dstBound.bound.Target.DisplayName,
			Engine:           dstBound.engine,
			EnvironmentTier:  &dstTierPtr,
			Database:         dstBound.database,
			Schema:           dstBound.schema,
			TableCount:       len(dstSnap.Tables),
		},
		SourceTruncated:     diffRes.SourceTruncated,
		TargetTruncated:     diffRes.TargetTruncated,
		Truncated:           diffRes.Truncated,
		TruncationReason:    diffRes.TruncationReason,
		TablesMissingTarget: diffRes.TablesMissingTarget,
		TablesModified:      diffRes.TablesModified,
		TablesExtraTarget:   diffRes.TablesExtraTarget,
		DiffSHA256:          diffRes.DiffSHA256,
		TableDiffs:          diffRes.TableDiffs,
		Statements:          diffRes.Statements,
	}
	if isPersonal {
		boundPersonalSchemaDiffResponse(&resp)
	}

	if writeAudit && s.auditWriter != nil {
		evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
		defer finish()
		changes := []model.AuditChange{
			{Field: "sourceTargetId", Operation: model.AuditChangeAdd, After: resp.Source.TargetResourceID},
			{Field: "targetTargetId", Operation: model.AuditChangeAdd, After: resp.Target.TargetResourceID},
			{Field: "engineFamily", Operation: model.AuditChangeAdd, After: resp.EngineFamily},
			{Field: "tablesMissingTarget", Operation: model.AuditChangeAdd, After: resp.TablesMissingTarget},
			{Field: "tablesModified", Operation: model.AuditChangeAdd, After: resp.TablesModified},
			{Field: "tablesExtraTarget", Operation: model.AuditChangeAdd, After: resp.TablesExtraTarget},
			{Field: "statementCount", Operation: model.AuditChangeAdd, After: len(resp.Statements)},
			{Field: "truncated", Operation: model.AuditChangeAdd, After: resp.Truncated},
		}
		if isPersonal {
			changes = append(changes, model.AuditChange{Field: "requesterUserId", Operation: model.AuditChangeAdd, After: pc.OwnerUserID})
			if mw, ok := s.auditWriter.(schemaDiffMachineAuditWriter); ok {
				if aErr := mw.InsertMachineAuditEventWithChanges(evidenceCtx, pc.MachinePrincipalID, resp.Target.TargetResourceID, "query.schema.diff.computed", "success", changes); aErr != nil {
					return empty, emptyDst, ErrSchemaBackendError
				}
			} else if aErr := s.auditWriter.InsertAuditEventWithChanges(evidenceCtx, actor.ID, resp.Target.TargetResourceID, "query.schema.diff.computed", "success", changes); aErr != nil {
				return empty, emptyDst, ErrSchemaBackendError
			}
		} else if aErr := s.auditWriter.InsertAuditEventWithChanges(evidenceCtx, actor.ID, resp.Target.TargetResourceID, "query.schema.diff.computed", "success", changes); aErr != nil {
			return empty, emptyDst, ErrSchemaBackendError
		}
	}

	return resp, dstBound, nil
}

// filterSnapshotToShareableColumns restricts a live schema snapshot strictly to
// columns explicitly approved as raw_copy_allowed for personal MCP callers,
// stripping all unapproved/masked/blocked columns, empty tables, expression
// indexes, partial index predicates, and any index referencing a non-visible column.
func filterSnapshotToShareableColumns(
	ctx context.Context,
	reader schemaDiffDisclosureReader,
	targetResourceID uint64,
	database, schema string,
	snap schemadiff.Snapshot,
) (schemadiff.Snapshot, error) {
	policies, err := reader.ListPoliciesByScope(ctx, targetResourceID, database, schema)
	if err != nil {
		return schemadiff.Snapshot{}, err
	}
	allowed := make(map[string]map[string]struct{})
	for _, p := range policies {
		if p.Mode != model.ResultDisclosureRawCopyAllowed {
			continue
		}
		if allowed[p.ObjectName] == nil {
			allowed[p.ObjectName] = make(map[string]struct{})
		}
		allowed[p.ObjectName][p.ColumnName] = struct{}{}
	}
	out := snap
	filteredTables := make([]schemadiff.TableMeta, 0, len(snap.Tables))
	for _, tbl := range snap.Tables {
		colsAllowed := allowed[tbl.Name]
		if len(colsAllowed) == 0 {
			continue
		}
		keptCols := make([]schemadiff.ColumnMeta, 0, len(tbl.Columns))
		for _, c := range tbl.Columns {
			if _, ok := colsAllowed[c.Name]; ok {
				keptCols = append(keptCols, c)
			}
		}
		if len(keptCols) == 0 {
			continue
		}
		keptIdxs := make([]schemadiff.IndexMeta, 0, len(tbl.Indexes))
		for _, idx := range tbl.Indexes {
			if strings.TrimSpace(idx.Predicate) != "" || len(idx.Columns) == 0 {
				continue
			}
			visible := true
			for _, ic := range idx.Columns {
				if ic.ColumnName == "" || strings.TrimSpace(ic.Expression) != "" {
					visible = false
					break
				}
				if _, ok := colsAllowed[ic.ColumnName]; !ok {
					visible = false
					break
				}
			}
			if visible {
				for _, inc := range idx.IncludedColumns {
					if _, ok := colsAllowed[inc]; !ok {
						visible = false
						break
					}
				}
			}
			if visible {
				keptIdxs = append(keptIdxs, idx)
			}
		}
		tblCopy := tbl
		tblCopy.Columns = keptCols
		tblCopy.Indexes = keptIdxs
		filteredTables = append(filteredTables, tblCopy)
	}
	out.Tables = filteredTables
	return out, nil
}

func (s *SchemaDiffService) bindEndpoint(
	ctx context.Context,
	actorID uint64,
	target model.QueryTarget,
	dbName, schemaName string,
) (authorizedDiffEndpoint, error) {
	bound, err := s.access.ResolveMetadata(ctx, actorID, target.ResourceID, dbName)
	if err != nil {
		if errors.Is(err, ErrQueryTargetNotFound) {
			return authorizedDiffEndpoint{}, ErrSchemaDiffTargetNotFound
		}
		var accessErr *TargetAccessError
		if errors.As(err, &accessErr) {
			return authorizedDiffEndpoint{}, fmt.Errorf("%w: %s", ErrSchemaNotAllowed, accessErr.Error())
		}
		return authorizedDiffEndpoint{}, err
	}
	if err := requireMFAForProductionTarget(ctx, bound.Target); err != nil {
		return authorizedDiffEndpoint{}, err
	}
	eng := normalizeEngineName(bound.Target.ConnectionContext.Engine)
	if eng != "postgresql" {
		dsnCfg, parseErr := mysqldriver.ParseDSN(bound.dsn)
		if parseErr != nil || dsnCfg.MultiStatements {
			return authorizedDiffEndpoint{}, fmt.Errorf("%w: target DSN fails multi-statement safety check", ErrSchemaNotAllowed)
		}
		if dsnCfg.DBName != "" && dsnCfg.DBName != dbName {
			return authorizedDiffEndpoint{}, fmt.Errorf("%w: database must match bound MySQL connection database %q", ErrSchemaValidationFailed, dsnCfg.DBName)
		}
	}
	return authorizedDiffEndpoint{
		bound:    bound,
		engine:   eng,
		tier:     targetEnvTierString(bound.Target),
		database: dbName,
		schema:   schemaName,
	}, nil
}

func (s *SchemaDiffService) acquireSlot(actorID uint64) (func(), error) {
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

func (s *SchemaDiffService) registerActive(
	ctx context.Context,
	target model.QueryTarget,
	actor AuthenticatedUser,
	database, schema string,
	cancel context.CancelFunc,
) func() {
	if s.activeQueries == nil {
		return func() {}
	}
	identity := model.QueryExecutionIdentity{
		Kind: model.QueryExecutionActorUser,
		ID:   actor.ID,
	}
	meta := buildActiveQueryMeta(ctx, target, identity, database, schema, s.clock.Now().UTC())
	_, unregister := s.activeQueries.Register(meta, cancel)
	return unregister
}

func isPGSystemSchema(schema string) bool {
	lower := strings.ToLower(strings.TrimSpace(schema))
	return lower == "pg_catalog" || lower == "information_schema" || strings.HasPrefix(lower, "pg_toast") || strings.HasPrefix(lower, "pg_temp")
}

// maxPersonalSchemaDiffBytes caps personal-token (MCP) Schema Diff JSON payloads
// safely below mcpserver's 1 MiB transport cap while preserving usable bounded
// diffs and signaling truncation via truncated=true + truncationReason.
const maxPersonalSchemaDiffBytes = 768 * 1024

func filterSnapshotByTableNames(snap schemadiff.Snapshot, names []string) schemadiff.Snapshot {
	if len(names) == 0 {
		return snap
	}
	allowed := make(map[string]struct{}, len(names))
	for _, n := range names {
		allowed[n] = struct{}{}
	}
	out := snap
	filtered := make([]schemadiff.TableMeta, 0, len(names))
	for _, tbl := range snap.Tables {
		if _, ok := allowed[tbl.Name]; ok {
			filtered = append(filtered, tbl)
		}
	}
	out.Tables = filtered
	return out
}

func filterSnapshotByTablePrefix(snap schemadiff.Snapshot, prefix string) schemadiff.Snapshot {
	needle := strings.ToLower(strings.TrimSpace(prefix))
	if needle == "" {
		return snap
	}
	out := snap
	filtered := make([]schemadiff.TableMeta, 0, len(snap.Tables))
	for _, tbl := range snap.Tables {
		if strings.HasPrefix(strings.ToLower(tbl.Name), needle) {
			filtered = append(filtered, tbl)
		}
	}
	out.Tables = filtered
	return out
}

func boundPersonalSchemaDiffResponse(resp *model.SchemaDiffResponse) {
	if resp == nil {
		return
	}
	raw, err := json.Marshal(resp)
	if err != nil || len(raw) <= maxPersonalSchemaDiffBytes {
		return
	}

	origDigest := resp.DiffSHA256
	origDiffs := resp.TableDiffs
	origStmts := resp.Statements

	// Binary search the maximum prefix of tableDiffs (and their matching
	// statements) whose marshaled response fits within maxPersonalSchemaDiffBytes.
	// Because the returned response is truncated, clear CompileEligible and
	// SuggestedExecutionMode on retained combinedAlter and statements before measuring.
	buildForCount := func(n int) ([]schemadiff.TableDiff, []schemadiff.SynthesizedStatement) {
		keptDiffs := make([]schemadiff.TableDiff, n)
		copy(keptDiffs, origDiffs[:n])
		allowed := make(map[string]struct{}, n)
		for i := range keptDiffs {
			allowed[keptDiffs[i].TableName] = struct{}{}
			if keptDiffs[i].CombinedAlter != nil {
				caCopy := *keptDiffs[i].CombinedAlter
				caCopy.CompileEligible = false
				caCopy.SuggestedExecutionMode = ""
				if caCopy.PreviewOnlyReason == "" {
					caCopy.PreviewOnlyReason = schemadiff.PreviewSnapshotTruncated
				}
				keptDiffs[i].CombinedAlter = &caCopy
			}
		}
		keptStmts := make([]schemadiff.SynthesizedStatement, 0, len(origStmts))
		for _, st := range origStmts {
			if _, ok := allowed[st.TableName]; ok {
				st.CompileEligible = false
				st.SuggestedExecutionMode = ""
				if st.PreviewOnlyReason == "" {
					st.PreviewOnlyReason = schemadiff.PreviewSnapshotTruncated
				}
				keptStmts = append(keptStmts, st)
			}
		}
		return keptDiffs, keptStmts
	}

	resp.Truncated = true
	resp.TruncationReason = "response_size_limit_exceeded_use_table_prefix"

	lo, hi, best := 0, len(origDiffs), 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		resp.TableDiffs, resp.Statements = buildForCount(mid)
		if b, mErr := json.Marshal(resp); mErr == nil && len(b) <= maxPersonalSchemaDiffBytes {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	if best > 0 {
		resp.TableDiffs, resp.Statements = buildForCount(best)
	} else if len(origDiffs) > 0 {
		// Even a single table's full column/statement list exceeded the budget;
		// return a compact table-level summary without per-column/statement bloat.
		summary := make([]schemadiff.TableDiff, 0, len(origDiffs))
		for _, td := range origDiffs {
			summary = append(summary, schemadiff.TableDiff{
				TableName: td.TableName,
				Status:    td.Status,
			})
		}
		resp.TableDiffs = summary
		resp.Statements = []schemadiff.SynthesizedStatement{}
		for len(resp.TableDiffs) > 0 {
			if b, mErr := json.Marshal(resp); mErr == nil && len(b) <= maxPersonalSchemaDiffBytes {
				break
			}
			resp.TableDiffs = resp.TableDiffs[:len(resp.TableDiffs)/2]
		}
	} else {
		resp.TableDiffs = []schemadiff.TableDiff{}
		resp.Statements = []schemadiff.SynthesizedStatement{}
	}

	// Recompute deterministic digest over both the original scope-bound comparison
	// digest and the bounded response payload so two different scopes that trim to
	// the same retained prefix never collide.
	resp.DiffSHA256 = ""
	digestEnvelope := struct {
		OriginalDiffSHA256 string                    `json:"originalDiffSha256"`
		Response           *model.SchemaDiffResponse `json:"response"`
	}{
		OriginalDiffSHA256: origDigest,
		Response:           resp,
	}
	if canonical, mErr := json.Marshal(digestEnvelope); mErr == nil {
		sum := sha256.Sum256(canonical)
		resp.DiffSHA256 = hex.EncodeToString(sum[:])
	}
}
