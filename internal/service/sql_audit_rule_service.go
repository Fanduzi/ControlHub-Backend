package service

import (
	"context"
	"fmt"
	"math"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

const globalSQLAuditEnvName = "Global Default"

// SQLAuditRuleRepository persists per-environment SQL audit rule overrides
// directly on live MySQL (zero staleness across replicas) and records atomic
// sql_audit_rules.updated / sql_audit_rules.reset audit events.
type SQLAuditRuleRepository interface {
	GetEnvironmentName(ctx context.Context, environmentID uint64) (string, error)
	ListSQLAuditRulePolicies(ctx context.Context, environmentIDs []uint64) ([]model.SQLAuditRulePolicyRecord, error)
	UpsertSQLAuditRulePoliciesWithAudit(ctx context.Context, actorUserID uint64, environmentID uint64, envName string, overrides []sqllint.RuleOverride) error
	ReplaceSQLAuditRulePoliciesWithAudit(ctx context.Context, actorUserID uint64, environmentID uint64, envName string, preset string, overrides []sqllint.RuleOverride) error
}

// SQLAuditRulePolicyResolver is the minimal read-only interface consumed by
// SQLPrecheckService to resolve live effective policies for lint/prechecks.
type SQLAuditRulePolicyResolver interface {
	ResolveEffectivePolicy(ctx context.Context, environmentID uint64) (sqllint.EffectivePolicy, error)
}

// SQLAuditRuleService manages per-environment SQL audit rule overrides,
// built-in inheritance (builtin -> global -> environment), locked-rule
// protection, and named presets.
type SQLAuditRuleService struct {
	repo SQLAuditRuleRepository
}

// NewSQLAuditRuleService constructs a SQLAuditRuleService.
func NewSQLAuditRuleService(repo SQLAuditRuleRepository) *SQLAuditRuleService {
	return &SQLAuditRuleService{repo: repo}
}

// GetPolicy returns the full 23-rule resolved policy view for environmentID
// (0 = Global Default; > 0 validates environment existence or returns ErrEnvironmentNotFound).
func (s *SQLAuditRuleService) GetPolicy(ctx context.Context, environmentID uint64) (model.SQLAuditRulePolicyResponse, error) {
	if environmentID > math.MaxInt64 {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: environmentId out of range", ErrValidationFailed)
	}
	envName, isGlobal, err := s.resolveEnvironmentLabel(ctx, environmentID)
	if err != nil {
		return model.SQLAuditRulePolicyResponse{}, err
	}

	envIDs := []uint64{0}
	if !isGlobal {
		envIDs = append(envIDs, environmentID)
	}
	var records []model.SQLAuditRulePolicyRecord
	if s.repo != nil {
		records, err = s.repo.ListSQLAuditRulePolicies(ctx, envIDs)
		if err != nil {
			return model.SQLAuditRulePolicyResponse{}, err
		}
	}

	globalByCode := make(map[string]model.SQLAuditRulePolicyRecord)
	envByCode := make(map[string]model.SQLAuditRulePolicyRecord)
	for _, rec := range records {
		if rec.EnvironmentID == 0 {
			globalByCode[rec.RuleCode] = rec
		} else if rec.EnvironmentID == environmentID {
			envByCode[rec.RuleCode] = rec
		}
	}

	catalog := sqllint.BuiltinRuleCatalog()
	items := make([]model.SQLAuditRulePolicyItem, 0, len(catalog))
	for _, entry := range catalog {
		item := model.SQLAuditRulePolicyItem{
			RuleCode:            entry.RuleCode,
			Category:            entry.Category,
			Locked:              entry.Locked,
			DefaultEnabled:      entry.DefaultEnabled,
			DefaultSeverity:     entry.DefaultSeverity,
			DefaultThresholdInt: copyOptionalInt(entry.DefaultThresholdInt),
			MinThresholdInt:     copyOptionalInt(entry.MinThresholdInt),
			MaxThresholdInt:     copyOptionalInt(entry.MaxThresholdInt),
			Enabled:             entry.DefaultEnabled,
			Severity:            entry.DefaultSeverity,
			ThresholdInt:        copyOptionalInt(entry.DefaultThresholdInt),
			Source:              model.SQLAuditRuleSourceBuiltin,
			UpdatedAt:           nil,
		}
		if gRec, ok := globalByCode[entry.RuleCode]; ok {
			applyPolicyRecordToItem(&item, entry, gRec, model.SQLAuditRuleSourceGlobalOverride)
		}
		if !isGlobal {
			if eRec, ok := envByCode[entry.RuleCode]; ok {
				applyPolicyRecordToItem(&item, entry, eRec, model.SQLAuditRuleSourceEnvironmentOverride)
			}
		}
		items = append(items, item)
	}

	return model.SQLAuditRulePolicyResponse{
		EnvironmentID:   environmentID,
		EnvironmentName: envName,
		IsGlobalDefault: isGlobal,
		Rules:           items,
	}, nil
}

// ResolveEffectivePolicy builds a sqllint.EffectivePolicy for environmentID
// (0 = Global Default; > 0 validates environment existence).
func (s *SQLAuditRuleService) ResolveEffectivePolicy(ctx context.Context, environmentID uint64) (sqllint.EffectivePolicy, error) {
	if environmentID > math.MaxInt64 {
		return sqllint.EffectivePolicy{}, fmt.Errorf("%w: environmentId out of range", ErrValidationFailed)
	}
	_, isGlobal, err := s.resolveEnvironmentLabel(ctx, environmentID)
	if err != nil {
		return sqllint.EffectivePolicy{}, err
	}
	if s.repo == nil {
		return sqllint.DefaultEffectivePolicy(), nil
	}
	envIDs := []uint64{0}
	if !isGlobal {
		envIDs = append(envIDs, environmentID)
	}
	records, err := s.repo.ListSQLAuditRulePolicies(ctx, envIDs)
	if err != nil {
		return sqllint.EffectivePolicy{}, err
	}
	var globalOverrides, envOverrides []sqllint.RuleOverride
	for _, rec := range records {
		ov := sqllint.RuleOverride{
			RuleCode:     rec.RuleCode,
			Enabled:      rec.Enabled,
			Severity:     rec.Severity,
			ThresholdInt: copyOptionalInt(rec.ThresholdInt),
		}
		if rec.EnvironmentID == 0 {
			globalOverrides = append(globalOverrides, ov)
		} else if rec.EnvironmentID == environmentID {
			envOverrides = append(envOverrides, ov)
		}
	}
	return sqllint.BuildEffectivePolicy(globalOverrides, envOverrides), nil
}

// Update validates and atomically persists rule overrides for req.EnvironmentID
// with a sql_audit_rules.updated audit event.
func (s *SQLAuditRuleService) Update(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.SQLAuditRulePolicyUpdateRequest,
) (model.SQLAuditRulePolicyResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.SQLAuditRulePolicyResponse{}, ErrQueryCredentialForbidden
	}
	if req.EnvironmentID == nil {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: environmentId is required", ErrValidationFailed)
	}
	envID := *req.EnvironmentID
	if envID > math.MaxInt64 {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: environmentId out of range", ErrValidationFailed)
	}
	if len(req.Rules) == 0 {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: rules must contain at least one override", ErrValidationFailed)
	}

	seen := make(map[string]struct{}, len(req.Rules))
	overrides := make([]sqllint.RuleOverride, 0, len(req.Rules))
	for _, item := range req.Rules {
		code := strings.TrimSpace(item.RuleCode)
		entry, ok := sqllint.LookupRuleCatalog(code)
		if !ok {
			return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: unknown ruleCode %q", ErrValidationFailed, item.RuleCode)
		}
		if _, dup := seen[code]; dup {
			return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: duplicate ruleCode %q", ErrValidationFailed, code)
		}
		seen[code] = struct{}{}

		if item.Enabled == nil {
			return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: enabled is required for rule %s", ErrValidationFailed, code)
		}
		sev := strings.TrimSpace(item.Severity)
		if !sqllint.IsValidSeverity(sev) {
			return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: invalid severity %q for rule %s", ErrValidationFailed, item.Severity, code)
		}
		if entry.Locked {
			if !*item.Enabled {
				return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: locked rule %s cannot be disabled", ErrValidationFailed, code)
			}
			if sqllint.SeverityRank(sev) < sqllint.SeverityRank(entry.DefaultSeverity) {
				return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: locked rule %s cannot be downgraded below %s", ErrValidationFailed, code, entry.DefaultSeverity)
			}
		}

		if entry.DefaultThresholdInt == nil {
			if item.ThresholdInt != nil {
				return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: rule %s does not accept thresholdInt", ErrValidationFailed, code)
			}
		} else if item.ThresholdInt != nil {
			v := *item.ThresholdInt
			if (entry.MinThresholdInt != nil && v < *entry.MinThresholdInt) ||
				(entry.MaxThresholdInt != nil && v > *entry.MaxThresholdInt) {
				return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: thresholdInt %d for rule %s must be between %d and %d",
					ErrValidationFailed, v, code, *entry.MinThresholdInt, *entry.MaxThresholdInt)
			}
		}

		overrides = append(overrides, sqllint.RuleOverride{
			RuleCode:     code,
			Enabled:      *item.Enabled,
			Severity:     sev,
			ThresholdInt: copyOptionalInt(item.ThresholdInt),
		})
	}

	envName, _, err := s.resolveEnvironmentLabel(ctx, envID)
	if err != nil {
		return model.SQLAuditRulePolicyResponse{}, err
	}
	if err := s.repo.UpsertSQLAuditRulePoliciesWithAudit(ctx, actor.ID, envID, envName, overrides); err != nil {
		return model.SQLAuditRulePolicyResponse{}, err
	}
	return s.GetPolicy(ctx, envID)
}

// Reset atomically replaces stored overrides for req.EnvironmentID with a named
// preset ("default" | "dev_relaxed" | "staging_standard" | "prod_strict") and
// writes a sql_audit_rules.reset audit event.
func (s *SQLAuditRuleService) Reset(
	ctx context.Context,
	actor AuthenticatedUser,
	req model.SQLAuditRulePolicyResetRequest,
) (model.SQLAuditRulePolicyResponse, error) {
	if actor.ID == 0 || !isAdmin(actor) {
		return model.SQLAuditRulePolicyResponse{}, ErrQueryCredentialForbidden
	}
	if req.EnvironmentID == nil {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: environmentId is required", ErrValidationFailed)
	}
	envID := *req.EnvironmentID
	if envID > math.MaxInt64 {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: environmentId out of range", ErrValidationFailed)
	}
	preset := strings.TrimSpace(req.Preset)
	overrides, ok := sqlAuditRulePresetOverrides(preset)
	if !ok {
		return model.SQLAuditRulePolicyResponse{}, fmt.Errorf("%w: preset must be one of default, dev_relaxed, staging_standard, prod_strict", ErrValidationFailed)
	}

	envName, _, err := s.resolveEnvironmentLabel(ctx, envID)
	if err != nil {
		return model.SQLAuditRulePolicyResponse{}, err
	}
	if err := s.repo.ReplaceSQLAuditRulePoliciesWithAudit(ctx, actor.ID, envID, envName, preset, overrides); err != nil {
		return model.SQLAuditRulePolicyResponse{}, err
	}
	return s.GetPolicy(ctx, envID)
}

func (s *SQLAuditRuleService) resolveEnvironmentLabel(ctx context.Context, environmentID uint64) (string, bool, error) {
	if environmentID == 0 {
		return globalSQLAuditEnvName, true, nil
	}
	if s.repo == nil {
		return "", false, ErrEnvironmentNotFound
	}
	name, err := s.repo.GetEnvironmentName(ctx, environmentID)
	if err != nil {
		return "", false, err
	}
	return name, false, nil
}

func applyPolicyRecordToItem(
	item *model.SQLAuditRulePolicyItem,
	entry sqllint.RuleCatalogEntry,
	rec model.SQLAuditRulePolicyRecord,
	source string,
) {
	if entry.Locked {
		item.Enabled = true
		if sqllint.IsValidSeverity(rec.Severity) && sqllint.SeverityRank(rec.Severity) >= sqllint.SeverityRank(entry.DefaultSeverity) {
			item.Severity = rec.Severity
		} else {
			item.Severity = entry.DefaultSeverity
		}
	} else {
		item.Enabled = rec.Enabled
		if sqllint.IsValidSeverity(rec.Severity) {
			item.Severity = rec.Severity
		}
	}
	if entry.DefaultThresholdInt != nil && rec.ThresholdInt != nil {
		item.ThresholdInt = copyOptionalInt(rec.ThresholdInt)
	}
	item.Source = source
	if !rec.UpdatedAt.IsZero() {
		ts := rec.UpdatedAt.UTC()
		item.UpdatedAt = &ts
	}
}

func copyOptionalInt(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func intPtrVal(v int) *int {
	return &v
}

func sqlAuditRulePresetOverrides(preset string) ([]sqllint.RuleOverride, bool) {
	switch preset {
	case model.SQLAuditRulePresetDefault:
		return nil, true

	case model.SQLAuditRulePresetDevRelaxed:
		return []sqllint.RuleOverride{
			{RuleCode: sqllint.RuleDDLLockRisk, Enabled: true, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLDropColumnOrIndex, Enabled: true, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleSelectStarOrMissingLimit, Enabled: true, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLRequirePrimaryKey, Enabled: false, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLRequireTableComment, Enabled: false, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLRequireColumnComment, Enabled: false, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLRequireUTF8MB4, Enabled: false, Severity: sqllint.SeverityMedium},
			{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: false, Severity: sqllint.SeverityMedium, ThresholdInt: intPtrVal(5)},
			{RuleCode: sqllint.RuleDDLDisallowForeignKey, Enabled: false, Severity: sqllint.SeverityMedium},
		}, true

	case model.SQLAuditRulePresetStagingStandard:
		return []sqllint.RuleOverride{
			{RuleCode: sqllint.RuleDestructiveDropDatabase, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDestructiveDropOrTruncate, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDMLMissingWhere, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDMLTautologyWhere, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDDLLockRisk, Enabled: true, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLDropColumnOrIndex, Enabled: true, Severity: sqllint.SeverityMedium},
			{RuleCode: sqllint.RuleLiveImpactHighRows, Enabled: true, Severity: sqllint.SeverityHigh, ThresholdInt: intPtrVal(100000)},
			{RuleCode: sqllint.RuleDDLRequirePrimaryKey, Enabled: true, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLRequireUTF8MB4, Enabled: true, Severity: sqllint.SeverityMedium},
			{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: true, Severity: sqllint.SeverityMedium, ThresholdInt: intPtrVal(8)},
			{RuleCode: sqllint.RuleDDLRequireTableComment, Enabled: false, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLRequireColumnComment, Enabled: false, Severity: sqllint.SeverityLow},
			{RuleCode: sqllint.RuleDDLDisallowForeignKey, Enabled: false, Severity: sqllint.SeverityMedium},
		}, true

	case model.SQLAuditRulePresetProdStrict:
		return []sqllint.RuleOverride{
			{RuleCode: sqllint.RuleDestructiveDropDatabase, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDestructiveDropOrTruncate, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDMLMissingWhere, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDMLTautologyWhere, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDDLLockRisk, Enabled: true, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLDropColumnOrIndex, Enabled: true, Severity: sqllint.SeverityMedium},
			{RuleCode: sqllint.RuleLiveImpactHighRows, Enabled: true, Severity: sqllint.SeverityCritical, ThresholdInt: intPtrVal(50000)},
			{RuleCode: sqllint.RuleDDLRequirePrimaryKey, Enabled: true, Severity: sqllint.SeverityCritical},
			{RuleCode: sqllint.RuleDDLRequireUTF8MB4, Enabled: true, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLDisallowForeignKey, Enabled: true, Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: true, Severity: sqllint.SeverityHigh, ThresholdInt: intPtrVal(5)},
			{RuleCode: sqllint.RuleDDLRequireTableComment, Enabled: true, Severity: sqllint.SeverityMedium},
			{RuleCode: sqllint.RuleDDLRequireColumnComment, Enabled: true, Severity: sqllint.SeverityLow},
		}, true

	default:
		return nil, false
	}
}
