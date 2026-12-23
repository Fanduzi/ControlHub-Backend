package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

// ChangePrecheckParent carries scoped parent metadata required before running
// out-of-transaction live target inspection.
type ChangePrecheckParent struct {
	ID                      uint64
	Status                  string
	ExecutionKind           string
	SpecSHA256              string
	RequesterUserID         uint64
	ActorMachinePrincipalID *uint64
	ResourceID              *uint64
	ScopeEnvironmentID      *uint64
	ScopeOwnerID            *uint64
	EnvironmentTier         *string
	LatestSQLSHA256         *string
}

// AttachSQLPrecheckInput holds the immutable fields persisted by
// SQLPrecheckRepository.AttachChangeSQLPrecheckWithAudit.
type AttachSQLPrecheckInput struct {
	Engine                  string
	TargetResourceID        *uint64
	TargetEnvironmentTier   *string
	DatabaseName            string
	SchemaName              string
	SQLText                 string
	SQLSHA256               string
	StatementCount          int
	RiskLevel               string
	HasCriticalFindings     bool
	FindingsTruncated       bool
	FindingsJSON            json.RawMessage
	LiveCheckStatus         string
	ImpactJSON              json.RawMessage
	ActorMachinePrincipalID *uint64
}

// SQLPrecheckRepository persists append-only change_sql_prechecks evidence
// under live AccessScope and atomic change.sql_precheck.attached auditing.
type SQLPrecheckRepository interface {
	GetChangeRequestPrecheckParent(ctx context.Context, changeID uint64) (ChangePrecheckParent, error)
	ValidatePrecheckTargetBinding(ctx context.Context, parent ChangePrecheckParent, targetResourceID uint64) error
	ListChangeSQLPrechecks(ctx context.Context, changeID uint64, page, pageSize int) ([]model.ChangeSQLPrecheck, int, error)
	GetChangeSQLPrecheckByID(ctx context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, *string, error)
	AttachChangeSQLPrecheckWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, in AttachSQLPrecheckInput) (model.ChangeSQLPrecheck, error)
}

// SQLPrecheckMetricsObserver records low-cardinality SQL precheck counters and latencies.
type SQLPrecheckMetricsObserver func(engine, riskLevel, result, mode string, duration time.Duration)

// SQLPrecheckService orchestrates stateless SQL lint previews, immutable change
// precheck attachment, and out-of-transaction read-only live target inspection.
type SQLPrecheckService struct {
	repo       SQLPrecheckRepository
	inspector  *SQLPrecheckInspector
	auditRules SQLAuditRulePolicyResolver
	clock      Clock
	onPrecheck SQLPrecheckMetricsObserver
}

// NewSQLPrecheckService constructs a SQLPrecheckService.
func NewSQLPrecheckService(repo SQLPrecheckRepository, inspector *SQLPrecheckInspector, clock Clock) *SQLPrecheckService {
	if clock == nil {
		clock = realSystemClock{}
	}
	return &SQLPrecheckService{
		repo:      repo,
		inspector: inspector,
		clock:     clock,
	}
}

// WithMetricsObserver attaches a bounded-cardinality metrics hook (ADR-6).
func (s *SQLPrecheckService) WithMetricsObserver(fn SQLPrecheckMetricsObserver) *SQLPrecheckService {
	if s != nil {
		s.onPrecheck = fn
	}
	return s
}

// WithSQLAuditRuleService attaches the live per-environment SQL audit rule resolver (v1.14.0).
func (s *SQLPrecheckService) WithSQLAuditRuleService(resolver SQLAuditRulePolicyResolver) *SQLPrecheckService {
	if s != nil {
		s.auditRules = resolver
	}
	return s
}

func (s *SQLPrecheckService) resolveAuditPolicy(ctx context.Context, environmentID uint64) (sqllint.EffectivePolicy, error) {
	if environmentID > math.MaxInt64 {
		return sqllint.EffectivePolicy{}, fmt.Errorf("%w: environmentId out of range", ErrValidationFailed)
	}
	if s == nil || s.auditRules == nil {
		return sqllint.DefaultEffectivePolicy(), nil
	}
	return s.auditRules.ResolveEffectivePolicy(ctx, environmentID)
}

func (s *SQLPrecheckService) recordPrecheck(engine, riskLevel, result, mode string, started time.Time) {
	if s != nil && s.onPrecheck != nil {
		s.onPrecheck(engine, riskLevel, result, mode, s.clock.Now().Sub(started))
	}
}

// LintPreview runs pure-Go static SQL lint without touching any target database,
// applying live per-environment SQL audit rule policies when configured.
func (s *SQLPrecheckService) LintPreview(ctx context.Context, actor AuthenticatedUser, req model.SQLLintRequest) (model.SQLLintResponse, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.SQLLintResponse{}, ErrQueryCredentialForbidden
	}
	started := s.clock.Now()
	envID := uint64(0)
	if req.EnvironmentID != nil {
		envID = *req.EnvironmentID
	}
	policy, err := s.resolveAuditPolicy(ctx, envID)
	if err != nil {
		return model.SQLLintResponse{}, err
	}
	res, err := sqllint.LintWithPolicy(req.Engine, req.SQL, policy)
	if err != nil {
		if normEng, nErr := sqllint.NormalizeEngine(req.Engine); nErr == nil {
			s.recordPrecheck(normEng, sqllint.SeverityLow, "rejected", "lint_only", started)
		}
		if errors.Is(err, sqllint.ErrInvalidInput) {
			return model.SQLLintResponse{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.SQLLintResponse{}, err
	}
	s.recordPrecheck(res.Engine, res.RiskLevel, "lint_only", "lint_only", started)
	return model.SQLLintResponse{
		Engine:              res.Engine,
		SQLSHA256:           res.SQLSHA256,
		StatementCount:      res.StatementCount,
		RiskLevel:           res.RiskLevel,
		HasCriticalFindings: res.HasCriticalFindings,
		FindingsTruncated:   res.FindingsTruncated,
		Findings:            toModelFindings(res.Findings),
	}, nil
}

// List returns paginated immutable SQL prechecks for changeID newest-first.
func (s *SQLPrecheckService) List(ctx context.Context, changeID uint64, page, pageSize int) (model.ChangeSQLPrecheckListResponse, error) {
	if changeID == 0 {
		return model.ChangeSQLPrecheckListResponse{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if pageSize > model.MaxSQLPrecheckListPageSize {
		pageSize = model.MaxSQLPrecheckListPageSize
	}
	page, pageSize = model.NormalizePagination(page, pageSize)

	parent, err := s.repo.GetChangeRequestPrecheckParent(ctx, changeID)
	if err != nil {
		return model.ChangeSQLPrecheckListResponse{}, err
	}
	if err := RequireMFAForProductionTier(ctx, parent.EnvironmentTier); err != nil {
		return model.ChangeSQLPrecheckListResponse{}, err
	}

	items, total, err := s.repo.ListChangeSQLPrechecks(ctx, changeID, page, pageSize)
	if err != nil {
		return model.ChangeSQLPrecheckListResponse{}, err
	}
	for _, item := range items {
		if item.TargetResourceID != nil || item.TargetEnvironmentTier != nil {
			if err := RequireMFAForProductionTier(ctx, item.TargetEnvironmentTier); err != nil {
				return model.ChangeSQLPrecheckListResponse{}, err
			}
		}
	}
	if items == nil {
		items = []model.ChangeSQLPrecheck{}
	}
	return model.ChangeSQLPrecheckListResponse{
		Items:    items,
		PageInfo: model.NewPageInfo(page, pageSize, total),
	}, nil
}

// Get retrieves one immutable SQL precheck by (changeID, precheckID).
func (s *SQLPrecheckService) Get(ctx context.Context, changeID, precheckID uint64) (model.ChangeSQLPrecheck, error) {
	if changeID == 0 || precheckID == 0 {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("%w: change id and precheck id must be positive", ErrValidationFailed)
	}
	item, envTier, err := s.repo.GetChangeSQLPrecheckByID(ctx, changeID, precheckID)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if err := RequireMFAForProductionTier(ctx, envTier); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if item.TargetResourceID != nil || item.TargetEnvironmentTier != nil {
		if err := RequireMFAForProductionTier(ctx, item.TargetEnvironmentTier); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
	}
	return item, nil
}

// Attach runs static lint, executes optional read-only live target impact
// inspection strictly outside the control-plane DB transaction, then persists
// one append-only change_sql_prechecks row and atomic audit event.
func (s *SQLPrecheckService) Attach(
	ctx context.Context,
	actor AuthenticatedUser,
	changeID uint64,
	req model.ChangeSQLPrecheckCreateRequest,
) (model.ChangeSQLPrecheck, error) {
	if actor.ID == 0 || actor.Role == "viewer" {
		return model.ChangeSQLPrecheck{}, ErrQueryCredentialForbidden
	}
	if changeID == 0 {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("%w: change id must be positive", ErrValidationFailed)
	}
	if err := validateOptionalPositiveID("targetResourceId", req.TargetResourceID); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}

	var dbName, schemaName string
	if req.Database != nil {
		v, err := model.ValidatePlainTextInput("database", *req.Database, 0, model.MaxSQLPrecheckIdentifier, false)
		if err != nil {
			return model.ChangeSQLPrecheck{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		dbName = v
	}
	if req.Schema != nil {
		v, err := model.ValidatePlainTextInput("schema", *req.Schema, 0, model.MaxSQLPrecheckIdentifier, false)
		if err != nil {
			return model.ChangeSQLPrecheck{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		schemaName = v
	}

	started := s.clock.Now()
	mode := "lint_only"
	if req.TargetResourceID != nil {
		mode = "live_impact"
	}

	// Pre-flight check on parent change BEFORE spending target DB round-trips.
	parent, err := s.repo.GetChangeRequestPrecheckParent(ctx, changeID)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if parent.Status != model.ChangeStatusDraft && parent.Status != model.ChangeStatusPendingApproval {
		return model.ChangeSQLPrecheck{}, ErrChangeInvalidTransition
	}
	if parent.ExecutionKind == model.ChangeExecutionKindManagedSQL && parent.Status != model.ChangeStatusDraft {
		return model.ChangeSQLPrecheck{}, ErrChangeInvalidTransition
	}
	var actorMachineID *uint64
	if pc, isPersonal := PersonalMachineCallerFromContext(ctx); isPersonal {
		// Wave 3 hard boundary: personal tokens may ONLY attach prechecks to their
		// own agent-origin draft changes on verified non-production targets.
		if parent.Status != model.ChangeStatusDraft {
			return model.ChangeSQLPrecheck{}, ErrChangeInvalidTransition
		}
		if parent.RequesterUserID != pc.OwnerUserID || parent.ActorMachinePrincipalID == nil {
			return model.ChangeSQLPrecheck{}, ErrChangeRequestNotFound
		}
		if !model.IsNonProductionEnvironmentTier(parent.EnvironmentTier) {
			return model.ChangeSQLPrecheck{}, ErrQueryNotAllowed
		}
		mid := pc.MachinePrincipalID
		actorMachineID = &mid
		actor = AuthenticatedUser{ID: pc.OwnerUserID, Role: "editor"}
	}
	if err := RequireMFAForProductionTier(ctx, parent.EnvironmentTier); err != nil {
		return model.ChangeSQLPrecheck{}, err
	}
	if req.TargetResourceID != nil {
		if err := s.repo.ValidatePrecheckTargetBinding(ctx, parent, *req.TargetResourceID); err != nil {
			return model.ChangeSQLPrecheck{}, err
		}
	}

	envID := uint64(0)
	if parent.ScopeEnvironmentID != nil {
		envID = *parent.ScopeEnvironmentID
	}
	policy, err := s.resolveAuditPolicy(ctx, envID)
	if err != nil {
		return model.ChangeSQLPrecheck{}, err
	}

	lintRes, err := sqllint.LintWithPolicy(req.Engine, req.SQL, policy)
	if err != nil {
		if normEng, nErr := sqllint.NormalizeEngine(req.Engine); nErr == nil {
			s.recordPrecheck(normEng, sqllint.SeverityLow, "rejected", mode, started)
		}
		if errors.Is(err, sqllint.ErrInvalidInput) {
			return model.ChangeSQLPrecheck{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return model.ChangeSQLPrecheck{}, err
	}
	if parent.Status == model.ChangeStatusPendingApproval && (parent.LatestSQLSHA256 == nil || *parent.LatestSQLSHA256 != lintRes.SQLSHA256) {
		s.recordPrecheck(lintRes.Engine, lintRes.RiskLevel, "rejected", mode, started)
		return model.ChangeSQLPrecheck{}, ErrChangeInvalidTransition
	}

	liveStatus := model.LiveCheckStatusNotRequested
	var (
		targetTierPtr *string
		impactPtr     *model.SQLPrecheckImpact
		allFindings   = append([]sqllint.Finding(nil), lintRes.Findings...)
	)

	if req.TargetResourceID != nil {
		if s.inspector == nil {
			s.recordPrecheck(lintRes.Engine, lintRes.RiskLevel, "rejected", mode, started)
			return model.ChangeSQLPrecheck{}, ErrSQLPrecheckTargetUnsupported
		}
		highRowsEnabled := policy.IsEnabled(sqllint.RuleLiveImpactHighRows)
		outcome, inspErr := s.inspector.Inspect(ctx, SQLPrecheckInspectionInput{
			Actor:             actor,
			LintResult:        lintRes,
			TargetResourceID:  *req.TargetResourceID,
			Database:          dbName,
			Schema:            schemaName,
			HighRowsThreshold: int64(policy.Threshold(sqllint.RuleLiveImpactHighRows)),
			HighRowsEnabled:   &highRowsEnabled,
		})
		if inspErr != nil {
			s.recordPrecheck(lintRes.Engine, lintRes.RiskLevel, "rejected", mode, started)
			return model.ChangeSQLPrecheck{}, inspErr
		}
		liveStatus = outcome.LiveCheckStatus
		if outcome.TargetEnvironmentTier != "" {
			tier := outcome.TargetEnvironmentTier
			targetTierPtr = &tier
		}
		dbName = outcome.DatabaseName
		schemaName = outcome.SchemaName
		impactPtr = outcome.Impact
		if len(outcome.LiveFindings) > 0 {
			allFindings = append(allFindings, outcome.LiveFindings...)
		}
	}

	finalFindings, riskLevel, hasCritical, truncated := policy.ApplyFindings(allFindings)
	if lintRes.HasCriticalFindings {
		hasCritical = true
		riskLevel = sqllint.SeverityCritical
	}
	if lintRes.FindingsTruncated {
		truncated = true
	}

	modelFindings := toModelFindings(finalFindings)
	findingsBytes, err := json.Marshal(modelFindings)
	if err != nil {
		return model.ChangeSQLPrecheck{}, fmt.Errorf("marshal sql precheck findings: %w", err)
	}
	var impactBytes json.RawMessage
	if impactPtr != nil {
		b, mErr := json.Marshal(impactPtr)
		if mErr != nil {
			return model.ChangeSQLPrecheck{}, fmt.Errorf("marshal sql precheck impact: %w", mErr)
		}
		impactBytes = b
	}

	saved, err := s.repo.AttachChangeSQLPrecheckWithAudit(ctx, actor, changeID, AttachSQLPrecheckInput{
		Engine:                  lintRes.Engine,
		TargetResourceID:        req.TargetResourceID,
		TargetEnvironmentTier:   targetTierPtr,
		DatabaseName:            dbName,
		SchemaName:              schemaName,
		SQLText:                 req.SQL,
		SQLSHA256:               lintRes.SQLSHA256,
		StatementCount:          lintRes.StatementCount,
		RiskLevel:               riskLevel,
		HasCriticalFindings:     hasCritical,
		FindingsTruncated:       truncated,
		FindingsJSON:            findingsBytes,
		LiveCheckStatus:         liveStatus,
		ImpactJSON:              impactBytes,
		ActorMachinePrincipalID: actorMachineID,
	})
	if err != nil {
		s.recordPrecheck(lintRes.Engine, riskLevel, "rejected", mode, started)
		return model.ChangeSQLPrecheck{}, err
	}

	resultMetric := "lint_only"
	if req.TargetResourceID != nil {
		switch liveStatus {
		case model.LiveCheckStatusSucceeded:
			resultMetric = "live_succeeded"
		case model.LiveCheckStatusFailedTarget:
			resultMetric = "live_failed"
		default:
			// skipped_unsupported stays out of both live_succeeded and failure counters.
			resultMetric = "lint_only"
		}
	}
	s.recordPrecheck(lintRes.Engine, riskLevel, resultMetric, mode, started)
	return saved, nil
}

// PrepareInitialPrecheck runs static SQL lint (via live per-environment
// SQLAuditRulePolicyResolver) and optional strictly read-only live target
// inspection OUTSIDE any control-plane DB transaction, producing an
// AttachSQLPrecheckInput that CreateChangeRequestWithPrecheckAndAudit persists
// atomically with the new draft change request.
func (s *SQLPrecheckService) PrepareInitialPrecheck(
	ctx context.Context,
	actor AuthenticatedUser,
	scopeEnvID, scopeOwnerID, parentResourceID *uint64,
	req model.ChangeSQLPrecheckCreateRequest,
	explicitTarget bool,
) (AttachSQLPrecheckInput, error) {
	if err := validateOptionalPositiveID("targetResourceId", req.TargetResourceID); err != nil {
		return AttachSQLPrecheckInput{}, err
	}
	var dbName, schemaName string
	if req.Database != nil {
		v, err := model.ValidatePlainTextInput("database", *req.Database, 0, model.MaxSQLPrecheckIdentifier, false)
		if err != nil {
			return AttachSQLPrecheckInput{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		dbName = v
	}
	if req.Schema != nil {
		v, err := model.ValidatePlainTextInput("schema", *req.Schema, 0, model.MaxSQLPrecheckIdentifier, false)
		if err != nil {
			return AttachSQLPrecheckInput{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		schemaName = v
	}

	envID := uint64(0)
	if scopeEnvID != nil {
		envID = *scopeEnvID
	}
	if envID == 0 && req.TargetResourceID != nil && s.inspector != nil && s.inspector.access != nil {
		if target, err := s.inspector.access.ResolveTarget(ctx, *req.TargetResourceID); err == nil && target.EnvironmentID > 0 {
			envID = target.EnvironmentID
		}
	}
	if req.TargetResourceID != nil && s.repo != nil {
		dummyParent := ChangePrecheckParent{
			ResourceID:         parentResourceID,
			ScopeEnvironmentID: scopeEnvID,
			ScopeOwnerID:       scopeOwnerID,
		}
		if err := s.repo.ValidatePrecheckTargetBinding(ctx, dummyParent, *req.TargetResourceID); err != nil {
			return AttachSQLPrecheckInput{}, err
		}
	}

	policy, err := s.resolveAuditPolicy(ctx, envID)
	if err != nil {
		return AttachSQLPrecheckInput{}, err
	}

	lintRes, err := sqllint.LintWithPolicy(req.Engine, req.SQL, policy)
	if err != nil {
		if errors.Is(err, sqllint.ErrInvalidInput) {
			return AttachSQLPrecheckInput{}, fmt.Errorf("%w: %v", ErrValidationFailed, err)
		}
		return AttachSQLPrecheckInput{}, err
	}

	liveStatus := model.LiveCheckStatusNotRequested
	var (
		targetTierPtr *string
		impactPtr     *model.SQLPrecheckImpact
		allFindings   = append([]sqllint.Finding(nil), lintRes.Findings...)
	)

	if req.TargetResourceID != nil {
		if s.inspector == nil {
			if explicitTarget {
				return AttachSQLPrecheckInput{}, ErrSQLPrecheckTargetUnsupported
			}
		} else if !(lintRes.Engine == sqllint.EnginePostgreSQL && !explicitTarget && dbName == "") {
			highRowsEnabled := policy.IsEnabled(sqllint.RuleLiveImpactHighRows)
			outcome, inspErr := s.inspector.Inspect(ctx, SQLPrecheckInspectionInput{
				Actor:             actor,
				LintResult:        lintRes,
				TargetResourceID:  *req.TargetResourceID,
				Database:          dbName,
				Schema:            schemaName,
				HighRowsThreshold: int64(policy.Threshold(sqllint.RuleLiveImpactHighRows)),
				HighRowsEnabled:   &highRowsEnabled,
			})
			if inspErr != nil {
				// Always fail closed on explicit target requests, MFA policy, or rate limits.
				if explicitTarget || errors.Is(inspErr, ErrMFAEnrollmentRequired) || errors.Is(inspErr, ErrQueryRateLimited) {
					return AttachSQLPrecheckInput{}, inspErr
				}
				// Inherited resourceId without a configured/eligible read-only query target
				// falls back cleanly to static lint-only precheck while retaining targetResourceId.
			} else {
				liveStatus = outcome.LiveCheckStatus
				if outcome.TargetEnvironmentTier != "" {
					tier := outcome.TargetEnvironmentTier
					targetTierPtr = &tier
				}
				dbName = outcome.DatabaseName
				schemaName = outcome.SchemaName
				impactPtr = outcome.Impact
				if len(outcome.LiveFindings) > 0 {
					allFindings = append(allFindings, outcome.LiveFindings...)
				}
			}
		}
	}

	finalFindings, riskLevel, hasCritical, truncated := policy.ApplyFindings(allFindings)
	if lintRes.HasCriticalFindings {
		hasCritical = true
		riskLevel = sqllint.SeverityCritical
	}
	if lintRes.FindingsTruncated {
		truncated = true
	}

	modelFindings := toModelFindings(finalFindings)
	findingsBytes, err := json.Marshal(modelFindings)
	if err != nil {
		return AttachSQLPrecheckInput{}, fmt.Errorf("marshal sql precheck findings: %w", err)
	}
	var impactBytes json.RawMessage
	if impactPtr != nil {
		b, mErr := json.Marshal(impactPtr)
		if mErr != nil {
			return AttachSQLPrecheckInput{}, fmt.Errorf("marshal sql precheck impact: %w", mErr)
		}
		impactBytes = b
	}

	return AttachSQLPrecheckInput{
		Engine:                lintRes.Engine,
		TargetResourceID:      req.TargetResourceID,
		TargetEnvironmentTier: targetTierPtr,
		DatabaseName:          dbName,
		SchemaName:            schemaName,
		SQLText:               req.SQL,
		SQLSHA256:             lintRes.SQLSHA256,
		StatementCount:        lintRes.StatementCount,
		RiskLevel:             riskLevel,
		HasCriticalFindings:   hasCritical,
		FindingsTruncated:     truncated,
		FindingsJSON:          findingsBytes,
		LiveCheckStatus:       liveStatus,
		ImpactJSON:            impactBytes,
	}, nil
}

func toModelFindings(in []sqllint.Finding) []model.SQLPrecheckFinding {
	out := make([]model.SQLPrecheckFinding, len(in))
	for i, f := range in {
		out[i] = model.SQLPrecheckFinding{
			RuleCode:       f.RuleCode,
			Severity:       f.Severity,
			Category:       f.Category,
			StatementIndex: f.StatementIndex,
			Message:        f.Message,
			Suggestion:     f.Suggestion,
		}
	}
	return out
}
