package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqllint"
)

type fakeSQLAuditRuleRepo struct {
	envs            map[uint64]string
	rows            map[uint64]map[string]model.SQLAuditRulePolicyRecord
	now             time.Time
	updatedAuditCnt int
	resetAuditCnt   int
	lastResetPreset string
}

func newFakeSQLAuditRuleRepo() *fakeSQLAuditRuleRepo {
	return &fakeSQLAuditRuleRepo{
		envs: map[uint64]string{
			1: "Production",
			2: "Staging",
			3: "Development",
		},
		rows: map[uint64]map[string]model.SQLAuditRulePolicyRecord{},
		now:  time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC),
	}
}

func (r *fakeSQLAuditRuleRepo) GetEnvironmentName(_ context.Context, environmentID uint64) (string, error) {
	name, ok := r.envs[environmentID]
	if !ok {
		return "", ErrEnvironmentNotFound
	}
	return name, nil
}

func (r *fakeSQLAuditRuleRepo) ListSQLAuditRulePolicies(_ context.Context, environmentIDs []uint64) ([]model.SQLAuditRulePolicyRecord, error) {
	var out []model.SQLAuditRulePolicyRecord
	for _, envID := range environmentIDs {
		for _, rec := range r.rows[envID] {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (r *fakeSQLAuditRuleRepo) UpsertSQLAuditRulePoliciesWithAudit(
	_ context.Context,
	actorUserID uint64,
	environmentID uint64,
	_ string,
	overrides []sqllint.RuleOverride,
) error {
	if environmentID > 0 {
		if _, ok := r.envs[environmentID]; !ok {
			return ErrEnvironmentNotFound
		}
	}
	if r.rows[environmentID] == nil {
		r.rows[environmentID] = map[string]model.SQLAuditRulePolicyRecord{}
	}
	for _, ov := range overrides {
		uid := actorUserID
		r.rows[environmentID][ov.RuleCode] = model.SQLAuditRulePolicyRecord{
			EnvironmentID:   environmentID,
			RuleCode:        ov.RuleCode,
			Enabled:         ov.Enabled,
			Severity:        ov.Severity,
			ThresholdInt:    copyOptionalInt(ov.ThresholdInt),
			UpdatedByUserID: &uid,
			UpdatedAt:       r.now,
		}
	}
	r.updatedAuditCnt++
	return nil
}

func (r *fakeSQLAuditRuleRepo) ReplaceSQLAuditRulePoliciesWithAudit(
	_ context.Context,
	actorUserID uint64,
	environmentID uint64,
	_ string,
	preset string,
	overrides []sqllint.RuleOverride,
) error {
	if environmentID > 0 {
		if _, ok := r.envs[environmentID]; !ok {
			return ErrEnvironmentNotFound
		}
	}
	delete(r.rows, environmentID)
	if len(overrides) > 0 {
		r.rows[environmentID] = map[string]model.SQLAuditRulePolicyRecord{}
		for _, ov := range overrides {
			uid := actorUserID
			r.rows[environmentID][ov.RuleCode] = model.SQLAuditRulePolicyRecord{
				EnvironmentID:   environmentID,
				RuleCode:        ov.RuleCode,
				Enabled:         ov.Enabled,
				Severity:        ov.Severity,
				ThresholdInt:    copyOptionalInt(ov.ThresholdInt),
				UpdatedByUserID: &uid,
				UpdatedAt:       r.now,
			}
		}
	}
	r.resetAuditCnt++
	r.lastResetPreset = preset
	return nil
}

func findRuleItem(t *testing.T, resp model.SQLAuditRulePolicyResponse, code string) model.SQLAuditRulePolicyItem {
	t.Helper()
	for _, item := range resp.Rules {
		if item.RuleCode == code {
			return item
		}
	}
	t.Fatalf("rule %s not found in response", code)
	return model.SQLAuditRulePolicyItem{}
}

func TestSQLAuditRuleService_InheritanceUpdateAndPresets(t *testing.T) {
	ctx := context.Background()
	repo := newFakeSQLAuditRuleRepo()
	svc := NewSQLAuditRuleService(repo)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}

	// 1. Default global policy returns all 23 rules from builtin source.
	globalResp, err := svc.GetPolicy(ctx, 0)
	if err != nil {
		t.Fatalf("GetPolicy(0): %v", err)
	}
	if globalResp.EnvironmentID != 0 || globalResp.EnvironmentName != "Global Default" || !globalResp.IsGlobalDefault {
		t.Fatalf("unexpected global header: %+v", globalResp)
	}
	if len(globalResp.Rules) != 23 {
		t.Fatalf("rules len = %d, want 23", len(globalResp.Rules))
	}
	pkItem := findRuleItem(t, globalResp, sqllint.RuleDDLRequirePrimaryKey)
	if pkItem.Enabled || pkItem.DefaultEnabled || pkItem.Source != model.SQLAuditRuleSourceBuiltin || pkItem.UpdatedAt != nil {
		t.Fatalf("unexpected builtin DDL_REQUIRE_PRIMARY_KEY: %+v", pkItem)
	}

	// 2. Nonexistent environment returns ErrEnvironmentNotFound.
	if _, err := svc.GetPolicy(ctx, 999); !errors.Is(err, ErrEnvironmentNotFound) {
		t.Fatalf("GetPolicy(999) err = %v, want ErrEnvironmentNotFound", err)
	}

	// 3. Global override propagates to environments as source=global_override.
	_, err = svc.Update(ctx, admin, model.SQLAuditRulePolicyUpdateRequest{
		EnvironmentID: 0,
		Rules: []model.SQLAuditRuleOverrideInput{
			{RuleCode: sqllint.RuleDDLRequirePrimaryKey, Enabled: boolPtr(true), Severity: sqllint.SeverityHigh},
			{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: boolPtr(true), Severity: sqllint.SeverityMedium, ThresholdInt: intPtrVal(8)},
		},
	})
	if err != nil {
		t.Fatalf("Update global: %v", err)
	}
	if repo.updatedAuditCnt != 1 {
		t.Fatalf("updatedAuditCnt = %d, want 1", repo.updatedAuditCnt)
	}
	prodResp, err := svc.GetPolicy(ctx, 1)
	if err != nil {
		t.Fatalf("GetPolicy(1): %v", err)
	}
	if prodResp.EnvironmentName != "Production" || prodResp.IsGlobalDefault {
		t.Fatalf("unexpected prod header: %+v", prodResp)
	}
	prodPK := findRuleItem(t, prodResp, sqllint.RuleDDLRequirePrimaryKey)
	if !prodPK.Enabled || prodPK.Severity != sqllint.SeverityHigh || prodPK.Source != model.SQLAuditRuleSourceGlobalOverride || prodPK.UpdatedAt == nil {
		t.Fatalf("prod should inherit global override: %+v", prodPK)
	}

	// 4. Environment override takes precedence and inherits global threshold when thresholdInt is omitted.
	_, err = svc.Update(ctx, admin, model.SQLAuditRulePolicyUpdateRequest{
		EnvironmentID: 1,
		Rules: []model.SQLAuditRuleOverrideInput{
			{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: boolPtr(true), Severity: sqllint.SeverityCritical},
		},
	})
	if err != nil {
		t.Fatalf("Update prod: %v", err)
	}
	prodResp, _ = svc.GetPolicy(ctx, 1)
	prodIdx := findRuleItem(t, prodResp, sqllint.RuleDDLMaxIndexesPerTable)
	if prodIdx.Source != model.SQLAuditRuleSourceEnvironmentOverride || prodIdx.Severity != sqllint.SeverityCritical || prodIdx.ThresholdInt == nil || *prodIdx.ThresholdInt != 8 {
		t.Fatalf("expected env override severity=critical with inherited threshold=8, got %+v", prodIdx)
	}

	// 5. Named presets: prod_strict, staging_standard, dev_relaxed, default.
	strictResp, err := svc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 1, Preset: model.SQLAuditRulePresetProdStrict})
	if err != nil {
		t.Fatalf("Reset prod_strict: %v", err)
	}
	if it := findRuleItem(t, strictResp, sqllint.RuleDDLRequirePrimaryKey); !it.Enabled || it.Severity != sqllint.SeverityCritical {
		t.Fatalf("prod_strict DDL_REQUIRE_PRIMARY_KEY = %+v", it)
	}
	if it := findRuleItem(t, strictResp, sqllint.RuleLiveImpactHighRows); !it.Enabled || it.Severity != sqllint.SeverityCritical || it.ThresholdInt == nil || *it.ThresholdInt != 50000 {
		t.Fatalf("prod_strict LIVE_IMPACT_HIGH_ROWS = %+v", it)
	}
	if it := findRuleItem(t, strictResp, sqllint.RuleDDLMaxIndexesPerTable); !it.Enabled || it.Severity != sqllint.SeverityHigh || it.ThresholdInt == nil || *it.ThresholdInt != 5 {
		t.Fatalf("prod_strict DDL_MAX_INDEXES_PER_TABLE = %+v", it)
	}
	if it := findRuleItem(t, strictResp, sqllint.RuleDDLRequireTableComment); !it.Enabled || it.Severity != sqllint.SeverityMedium {
		t.Fatalf("prod_strict DDL_REQUIRE_TABLE_COMMENT = %+v", it)
	}
	if it := findRuleItem(t, strictResp, sqllint.RuleDDLRequireColumnComment); !it.Enabled || it.Severity != sqllint.SeverityLow {
		t.Fatalf("prod_strict DDL_REQUIRE_COLUMN_COMMENT = %+v", it)
	}

	stgResp, err := svc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 2, Preset: model.SQLAuditRulePresetStagingStandard})
	if err != nil {
		t.Fatalf("Reset staging_standard: %v", err)
	}
	if it := findRuleItem(t, stgResp, sqllint.RuleDDLMaxIndexesPerTable); !it.Enabled || it.Severity != sqllint.SeverityMedium || it.ThresholdInt == nil || *it.ThresholdInt != 8 {
		t.Fatalf("staging_standard DDL_MAX_INDEXES_PER_TABLE = %+v", it)
	}
	if it := findRuleItem(t, stgResp, sqllint.RuleDDLDisallowForeignKey); it.Enabled {
		t.Fatalf("staging_standard DDL_DISALLOW_FOREIGN_KEY should be disabled: %+v", it)
	}

	devResp, err := svc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 3, Preset: model.SQLAuditRulePresetDevRelaxed})
	if err != nil {
		t.Fatalf("Reset dev_relaxed: %v", err)
	}
	if it := findRuleItem(t, devResp, sqllint.RuleDDLLockRisk); !it.Enabled || it.Severity != sqllint.SeverityLow {
		t.Fatalf("dev_relaxed DDL_LOCK_RISK = %+v", it)
	}
	if it := findRuleItem(t, devResp, sqllint.RuleDDLRequirePrimaryKey); it.Enabled {
		t.Fatalf("dev_relaxed must disable DDL_REQUIRE_PRIMARY_KEY even when global enables it: %+v", it)
	}

	// Resetting env 1 to "default" clears env overrides so it falls back to global overrides.
	defResp, err := svc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 1, Preset: model.SQLAuditRulePresetDefault})
	if err != nil {
		t.Fatalf("Reset default: %v", err)
	}
	if it := findRuleItem(t, defResp, sqllint.RuleDDLRequirePrimaryKey); it.Source != model.SQLAuditRuleSourceGlobalOverride {
		t.Fatalf("after default reset on env 1, expected global_override inheritance, got %+v", it)
	}
}

func TestSQLAuditRuleService_ValidationAndLockedRefusals(t *testing.T) {
	ctx := context.Background()
	repo := newFakeSQLAuditRuleRepo()
	svc := NewSQLAuditRuleService(repo)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Non-admin refused.
	if _, err := svc.Update(ctx, editor, model.SQLAuditRulePolicyUpdateRequest{
		EnvironmentID: 0,
		Rules:         []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: sqllint.SeverityLow}},
	}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor update err = %v, want ErrQueryCredentialForbidden", err)
	}
	if _, err := svc.Reset(ctx, editor, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 0, Preset: model.SQLAuditRulePresetDefault}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("editor reset err = %v, want ErrQueryCredentialForbidden", err)
	}

	badUpdateCases := []struct {
		name string
		req  model.SQLAuditRulePolicyUpdateRequest
		want error
	}{
		{
			name: "empty rules",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: nil},
			want: ErrValidationFailed,
		},
		{
			name: "unknown ruleCode",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: "NO_SUCH_RULE", Enabled: boolPtr(true), Severity: sqllint.SeverityLow}}},
			want: ErrValidationFailed,
		},
		{
			name: "duplicate ruleCode",
			req: model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{
				{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: sqllint.SeverityLow},
				{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: sqllint.SeverityHigh},
			}},
			want: ErrValidationFailed,
		},
		{
			name: "missing enabled",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLLockRisk, Severity: sqllint.SeverityLow}}},
			want: ErrValidationFailed,
		},
		{
			name: "invalid severity",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: "extreme"}}},
			want: ErrValidationFailed,
		},
		{
			name: "disable locked RCE_FILE_EXFIL",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleRCEFileExfil, Enabled: boolPtr(false), Severity: sqllint.SeverityCritical}}},
			want: ErrValidationFailed,
		},
		{
			name: "downgrade locked PRIVILEGE_ESCALATION",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RulePrivilegeEscalation, Enabled: boolPtr(true), Severity: sqllint.SeverityHigh}}},
			want: ErrValidationFailed,
		},
		{
			name: "downgrade locked SQL_PARSE_ERROR",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleSQLParseError, Enabled: boolPtr(true), Severity: sqllint.SeverityMedium}}},
			want: ErrValidationFailed,
		},
		{
			name: "thresholdInt on non-threshold rule",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: sqllint.SeverityHigh, ThresholdInt: intPtrVal(5)}}},
			want: ErrValidationFailed,
		},
		{
			name: "thresholdInt below min on LIVE_IMPACT_HIGH_ROWS",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleLiveImpactHighRows, Enabled: boolPtr(true), Severity: sqllint.SeverityHigh, ThresholdInt: intPtrVal(500)}}},
			want: ErrValidationFailed,
		},
		{
			name: "thresholdInt above max on DDL_MAX_INDEXES_PER_TABLE",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 0, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLMaxIndexesPerTable, Enabled: boolPtr(true), Severity: sqllint.SeverityMedium, ThresholdInt: intPtrVal(65)}}},
			want: ErrValidationFailed,
		},
		{
			name: "nonexistent environmentId",
			req:  model.SQLAuditRulePolicyUpdateRequest{EnvironmentID: 404, Rules: []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleDDLLockRisk, Enabled: boolPtr(true), Severity: sqllint.SeverityLow}}},
			want: ErrEnvironmentNotFound,
		},
	}

	for _, tc := range badUpdateCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.Update(ctx, admin, tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("Update(%s) err = %v, want %v", tc.name, err, tc.want)
			}
		})
	}

	// Upgrading locked SQL_PARSE_ERROR from high to critical is allowed.
	if _, err := svc.Update(ctx, admin, model.SQLAuditRulePolicyUpdateRequest{
		EnvironmentID: 0,
		Rules:         []model.SQLAuditRuleOverrideInput{{RuleCode: sqllint.RuleSQLParseError, Enabled: boolPtr(true), Severity: sqllint.SeverityCritical}},
	}); err != nil {
		t.Fatalf("upgrading locked SQL_PARSE_ERROR to critical should succeed, got %v", err)
	}

	// Invalid preset rejected.
	if _, err := svc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 0, Preset: "yolo"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("invalid preset err = %v, want ErrValidationFailed", err)
	}
}

type fakePrecheckRepoWithEnv struct {
	parent      ChangePrecheckParent
	lastAttach  AttachSQLPrecheckInput
	attachCalls int
}

func (f *fakePrecheckRepoWithEnv) GetChangeRequestPrecheckParent(context.Context, uint64) (ChangePrecheckParent, error) {
	return f.parent, nil
}
func (f *fakePrecheckRepoWithEnv) ValidatePrecheckTargetBinding(context.Context, ChangePrecheckParent, uint64) error {
	return nil
}
func (f *fakePrecheckRepoWithEnv) ListChangeSQLPrechecks(context.Context, uint64, int, int) ([]model.ChangeSQLPrecheck, int, error) {
	return nil, 0, nil
}
func (f *fakePrecheckRepoWithEnv) GetChangeSQLPrecheckByID(context.Context, uint64, uint64) (model.ChangeSQLPrecheck, *string, error) {
	return model.ChangeSQLPrecheck{}, nil, ErrSQLPrecheckNotFound
}
func (f *fakePrecheckRepoWithEnv) AttachChangeSQLPrecheckWithAudit(_ context.Context, _ AuthenticatedUser, changeID uint64, in AttachSQLPrecheckInput) (model.ChangeSQLPrecheck, error) {
	f.attachCalls++
	f.lastAttach = in
	var findings []model.SQLPrecheckFinding
	_ = json.Unmarshal(in.FindingsJSON, &findings)
	return model.ChangeSQLPrecheck{
		ID:                  1,
		ChangeRequestID:     changeID,
		Engine:              in.Engine,
		SQLSHA256:           in.SQLSHA256,
		StatementCount:      in.StatementCount,
		RiskLevel:           in.RiskLevel,
		HasCriticalFindings: in.HasCriticalFindings,
		Findings:            findings,
		LiveCheckStatus:     in.LiveCheckStatus,
	}, nil
}

func TestSQLPrecheckService_AppliesLivePerEnvironmentAuditPolicy(t *testing.T) {
	ctx := context.Background()
	ruleRepo := newFakeSQLAuditRuleRepo()
	ruleSvc := NewSQLAuditRuleService(ruleRepo)
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Configure Production (env 1) with prod_strict; leave Development (env 3) as dev_relaxed.
	if _, err := ruleSvc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 1, Preset: model.SQLAuditRulePresetProdStrict}); err != nil {
		t.Fatalf("reset prod_strict: %v", err)
	}
	if _, err := ruleSvc.Reset(ctx, admin, model.SQLAuditRulePolicyResetRequest{EnvironmentID: 3, Preset: model.SQLAuditRulePresetDevRelaxed}); err != nil {
		t.Fatalf("reset dev_relaxed: %v", err)
	}

	envProd := uint64(1)
	envDev := uint64(3)
	envMissing := uint64(999)
	precheckRepo := &fakePrecheckRepoWithEnv{
		parent: ChangePrecheckParent{
			ID:                 42,
			Status:             model.ChangeStatusDraft,
			ScopeEnvironmentID: &envProd,
		},
	}
	precheckSvc := NewSQLPrecheckService(precheckRepo, nil, nil).WithSQLAuditRuleService(ruleSvc)

	ddlNoPK := `CREATE TABLE widgets (name VARCHAR(64)) ENGINE=InnoDB DEFAULT CHARSET=latin1`

	// 1. LintPreview on prod (env 1) flags critical DDL_REQUIRE_PRIMARY_KEY + high DDL_REQUIRE_UTF8MB4 + comments.
	prodLint, err := precheckSvc.LintPreview(ctx, editor, model.SQLLintRequest{
		Engine:        sqllint.EngineMySQL,
		SQL:           ddlNoPK,
		EnvironmentID: &envProd,
	})
	if err != nil {
		t.Fatalf("LintPreview(prod): %v", err)
	}
	if !prodLint.HasCriticalFindings || prodLint.RiskLevel != sqllint.SeverityCritical {
		t.Fatalf("prod LintPreview expected critical, got risk=%s critical=%v findings=%+v", prodLint.RiskLevel, prodLint.HasCriticalFindings, prodLint.Findings)
	}
	var prodCodes []string
	for _, f := range prodLint.Findings {
		prodCodes = append(prodCodes, f.RuleCode)
	}
	for _, want := range []string{sqllint.RuleDDLRequirePrimaryKey, sqllint.RuleDDLRequireUTF8MB4, sqllint.RuleDDLRequireTableComment, sqllint.RuleDDLRequireColumnComment} {
		if !slices.Contains(prodCodes, want) {
			t.Fatalf("prod LintPreview missing %s, got %v", want, prodCodes)
		}
	}

	// 2. Same SQL on dev (env 3) has 0 schema governance findings!
	devLint, err := precheckSvc.LintPreview(ctx, editor, model.SQLLintRequest{
		Engine:        sqllint.EngineMySQL,
		SQL:           ddlNoPK,
		EnvironmentID: &envDev,
	})
	if err != nil {
		t.Fatalf("LintPreview(dev): %v", err)
	}
	if len(devLint.Findings) != 0 || devLint.HasCriticalFindings {
		t.Fatalf("dev LintPreview expected 0 findings, got %+v", devLint.Findings)
	}

	// 3. LintPreview with nonexistent environmentId returns ErrEnvironmentNotFound.
	if _, err := precheckSvc.LintPreview(ctx, editor, model.SQLLintRequest{
		Engine:        sqllint.EngineMySQL,
		SQL:           ddlNoPK,
		EnvironmentID: &envMissing,
	}); !errors.Is(err, ErrEnvironmentNotFound) {
		t.Fatalf("LintPreview(999) err = %v, want ErrEnvironmentNotFound", err)
	}

	// 4. Attach resolves parent.ScopeEnvironmentID (env 1 = prod_strict) automatically.
	attached, err := precheckSvc.Attach(ctx, editor, 42, model.ChangeSQLPrecheckCreateRequest{
		Engine: sqllint.EngineMySQL,
		SQL:    ddlNoPK,
	})
	if err != nil {
		t.Fatalf("Attach(prod change): %v", err)
	}
	if !attached.HasCriticalFindings || attached.RiskLevel != sqllint.SeverityCritical {
		t.Fatalf("Attach on prod change expected critical, got risk=%s critical=%v findings=%+v", attached.RiskLevel, attached.HasCriticalFindings, attached.Findings)
	}

	// 5. Tier A live impact threshold respects policy.Threshold(LIVE_IMPACT_HIGH_ROWS) = 50000 in prod_strict.
	refs := []sqllint.TableRef{{Table: "orders", StmtIndex: 1, Mutating: true, ExpectsExisting: true}}
	tables := []model.TableImpactSummary{{TableName: "orders", Exists: true, EstimatedRows: 60000}}
	// Default threshold (100000) does NOT flag 60000 rows:
	if got := evaluateTierAFindings(refs, tables, 0); len(got) != 0 {
		t.Fatalf("default threshold 100000 should not flag 60000 rows, got %+v", got)
	}
	// prod_strict threshold (50000) DOES flag 60000 rows and ApplyFindings remaps severity to critical:
	prodPolicy, err := ruleSvc.ResolveEffectivePolicy(ctx, 1)
	if err != nil {
		t.Fatalf("ResolveEffectivePolicy(1): %v", err)
	}
	rawTierA := evaluateTierAFindings(refs, tables, int64(prodPolicy.Threshold(sqllint.RuleLiveImpactHighRows)))
	finalTierA, tierRisk, tierCrit, _ := prodPolicy.ApplyFindings(rawTierA)
	if !tierCrit || tierRisk != sqllint.SeverityCritical || len(finalTierA) != 1 || finalTierA[0].RuleCode != sqllint.RuleLiveImpactHighRows || finalTierA[0].Severity != sqllint.SeverityCritical {
		t.Fatalf("prod_strict Tier A expected critical LIVE_IMPACT_HIGH_ROWS at 60000 rows, got risk=%s crit=%v findings=%+v", tierRisk, tierCrit, finalTierA)
	}
}
