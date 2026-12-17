package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqllint"
)

type apiFakeSQLAuditRuleRepo struct {
	envs        map[uint64]string
	rows        map[uint64]map[string]model.SQLAuditRulePolicyRecord
	upsertCalls int
	resetCalls  int
}

func newAPIFakeSQLAuditRuleRepo() *apiFakeSQLAuditRuleRepo {
	return &apiFakeSQLAuditRuleRepo{
		envs: map[uint64]string{1: "Production", 2: "Development"},
		rows: map[uint64]map[string]model.SQLAuditRulePolicyRecord{},
	}
}

func (r *apiFakeSQLAuditRuleRepo) GetEnvironmentName(_ context.Context, environmentID uint64) (string, error) {
	name, ok := r.envs[environmentID]
	if !ok {
		return "", service.ErrEnvironmentNotFound
	}
	return name, nil
}

func (r *apiFakeSQLAuditRuleRepo) ListSQLAuditRulePolicies(_ context.Context, environmentIDs []uint64) ([]model.SQLAuditRulePolicyRecord, error) {
	var out []model.SQLAuditRulePolicyRecord
	for _, envID := range environmentIDs {
		for _, rec := range r.rows[envID] {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (r *apiFakeSQLAuditRuleRepo) UpsertSQLAuditRulePoliciesWithAudit(
	_ context.Context,
	actorUserID uint64,
	environmentID uint64,
	_ string,
	overrides []sqllint.RuleOverride,
) error {
	if environmentID > 0 {
		if _, ok := r.envs[environmentID]; !ok {
			return service.ErrEnvironmentNotFound
		}
	}
	if r.rows[environmentID] == nil {
		r.rows[environmentID] = map[string]model.SQLAuditRulePolicyRecord{}
	}
	for _, ov := range overrides {
		uid := actorUserID
		var thresh *int
		if ov.ThresholdInt != nil {
			v := *ov.ThresholdInt
			thresh = &v
		}
		r.rows[environmentID][ov.RuleCode] = model.SQLAuditRulePolicyRecord{
			EnvironmentID:   environmentID,
			RuleCode:        ov.RuleCode,
			Enabled:         ov.Enabled,
			Severity:        ov.Severity,
			ThresholdInt:    thresh,
			UpdatedByUserID: &uid,
			UpdatedAt:       time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC),
		}
	}
	r.upsertCalls++
	return nil
}

func (r *apiFakeSQLAuditRuleRepo) ReplaceSQLAuditRulePoliciesWithAudit(
	_ context.Context,
	actorUserID uint64,
	environmentID uint64,
	_ string,
	_ string,
	overrides []sqllint.RuleOverride,
) error {
	if environmentID > 0 {
		if _, ok := r.envs[environmentID]; !ok {
			return service.ErrEnvironmentNotFound
		}
	}
	delete(r.rows, environmentID)
	if len(overrides) > 0 {
		r.rows[environmentID] = map[string]model.SQLAuditRulePolicyRecord{}
		for _, ov := range overrides {
			uid := actorUserID
			var thresh *int
			if ov.ThresholdInt != nil {
				v := *ov.ThresholdInt
				thresh = &v
			}
			r.rows[environmentID][ov.RuleCode] = model.SQLAuditRulePolicyRecord{
				EnvironmentID:   environmentID,
				RuleCode:        ov.RuleCode,
				Enabled:         ov.Enabled,
				Severity:        ov.Severity,
				ThresholdInt:    thresh,
				UpdatedByUserID: &uid,
				UpdatedAt:       time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC),
			}
		}
	}
	r.resetCalls++
	return nil
}

func TestSQLAuditRuleHandlers_EndToEnd(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("rule-secret")
	ruleRepo := newAPIFakeSQLAuditRuleRepo()
	ruleSvc := service.NewSQLAuditRuleService(ruleRepo)
	deps.SQLAuditRuleService = ruleSvc
	deps.SQLPrecheckService = service.NewSQLPrecheckService(nil, nil, nil).WithSQLAuditRuleService(ruleSvc)
	now := time.Now().UTC()
	deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	router := NewRouter(deps)

	adminTok := mintToken(t, "rule-secret", 1, "admin", now)
	editorTok := mintToken(t, "rule-secret", 7, "editor", now)
	viewerTok := mintToken(t, "rule-secret", 43, "viewer", now)

	doReq := func(method, path, body, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Viewer, editor, admin can GET /sql-audit-rules?environmentId=0 (Cache-Control: no-store).
	for _, tok := range []string{viewerTok, editorTok, adminTok} {
		rec := doReq(http.MethodGet, "/sql-audit-rules?environmentId=0", "", tok)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /sql-audit-rules = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
		}
		var resp model.SQLAuditRulePolicyResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Rules) != 23 || !resp.IsGlobalDefault || resp.EnvironmentName != "Global Default" {
			t.Fatalf("unexpected response: env=%d name=%q global=%v rules=%d", resp.EnvironmentID, resp.EnvironmentName, resp.IsGlobalDefault, len(resp.Rules))
		}
	}

	// 2. Nonexistent environmentId returns 404 not_found; bad query returns 400 validation_failed.
	if rec := doReq(http.MethodGet, "/sql-audit-rules?environmentId=999", "", viewerTok); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error":"not_found"`) {
		t.Fatalf("GET nonexistent env = %d %s, want 404 not_found", rec.Code, rec.Body.String())
	}
	for _, badPath := range []string{
		"/sql-audit-rules?environmentId=-1",
		"/sql-audit-rules?environmentId=abc",
		"/sql-audit-rules?environmentId=",
		"/sql-audit-rules?environmentId=0&environmentId=1",
		"/sql-audit-rules?foo=bar",
	} {
		if rec := doReq(http.MethodGet, badPath, "", viewerTok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("GET %s = %d %s, want 400 validation_failed", badPath, rec.Code, rec.Body.String())
		}
	}

	// 3. Non-admin cannot PUT /admin/sql-audit-rules or POST /admin/sql-audit-rules/reset.
	validUpdate := `{"environmentId":1,"rules":[{"ruleCode":"DDL_REQUIRE_PRIMARY_KEY","enabled":true,"severity":"critical"}]}`
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", validUpdate, editorTok); rec.Code != http.StatusForbidden {
		t.Fatalf("editor PUT = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/admin/sql-audit-rules/reset", `{"environmentId":1,"preset":"prod_strict"}`, viewerTok); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST reset = %d, want 403", rec.Code)
	}

	// 4. Strict JSON DisallowUnknownFields, size caps, and locked rule validation.
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", `{"environmentId":0,"extra":true,"rules":[{"ruleCode":"DDL_LOCK_RISK","enabled":true,"severity":"low"}]}`, adminTok); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field PUT = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", `{"environmentId":0,"rules":[{"ruleCode":"RCE_FILE_EXFIL","enabled":false,"severity":"critical"}]}`, adminTok); rec.Code != http.StatusBadRequest {
		t.Fatalf("disable locked rule PUT = %d, want 400", rec.Code)
	}
	oversizedUpdate := `{"environmentId":0,"rules":[{"ruleCode":"` + strings.Repeat("A", 65*1024) + `","enabled":true,"severity":"low"}]}`
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", oversizedUpdate, adminTok); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized PUT = %d, want 413", rec.Code)
	}
	oversizedReset := `{"environmentId":0,"preset":"` + strings.Repeat("a", 5*1024) + `"}`
	if rec := doReq(http.MethodPost, "/admin/sql-audit-rules/reset", oversizedReset, adminTok); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized reset = %d, want 413", rec.Code)
	}

	// 5. Admin PUT /admin/sql-audit-rules updates env 1 and live POST /changes/sql-lint enforces it immediately.
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", validUpdate, adminTok); rec.Code != http.StatusOK {
		t.Fatalf("admin PUT = %d %s, want 200", rec.Code, rec.Body.String())
	}
	lintRec := doReq(http.MethodPost, "/changes/sql-lint", `{"engine":"mysql","sql":"CREATE TABLE t (a INT)","environmentId":1}`, editorTok)
	if lintRec.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint env=1 = %d %s, want 200", lintRec.Code, lintRec.Body.String())
	}
	var lintResp model.SQLLintResponse
	if err := json.Unmarshal(lintRec.Body.Bytes(), &lintResp); err != nil {
		t.Fatalf("decode lint response: %v", err)
	}
	if !lintResp.HasCriticalFindings || lintResp.RiskLevel != sqllint.SeverityCritical || len(lintResp.Findings) != 1 || lintResp.Findings[0].RuleCode != sqllint.RuleDDLRequirePrimaryKey {
		t.Fatalf("expected live critical DDL_REQUIRE_PRIMARY_KEY on env 1, got %+v", lintResp)
	}

	// 6. Admin POST /admin/sql-audit-rules/reset restores default; live lint now returns 0 findings for env 1.
	if rec := doReq(http.MethodPost, "/admin/sql-audit-rules/reset", `{"environmentId":1,"preset":"default"}`, adminTok); rec.Code != http.StatusOK {
		t.Fatalf("admin POST reset default = %d %s, want 200", rec.Code, rec.Body.String())
	}
	lintRecAfter := doReq(http.MethodPost, "/changes/sql-lint", `{"engine":"mysql","sql":"CREATE TABLE t (a INT)","environmentId":1}`, editorTok)
	if lintRecAfter.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint after reset = %d %s", lintRecAfter.Code, lintRecAfter.Body.String())
	}
	var lintRespAfter model.SQLLintResponse
	_ = json.Unmarshal(lintRecAfter.Body.Bytes(), &lintRespAfter)
	if len(lintRespAfter.Findings) != 0 || lintRespAfter.HasCriticalFindings {
		t.Fatalf("expected 0 findings after reset default, got %+v", lintRespAfter)
	}

	// 7. P1 #1 regression: omitted or null environmentId MUST return 400 validation_failed
	// without mutating Global Default (environmentId=0) or recording any audit write;
	// explicit environmentId=0 remains valid on both write routes.
	if rec := doReq(http.MethodPut, "/admin/sql-audit-rules", `{"environmentId":0,"rules":[{"ruleCode":"DDL_REQUIRE_PRIMARY_KEY","enabled":true,"severity":"high"}]}`, adminTok); rec.Code != http.StatusOK {
		t.Fatalf("explicit global PUT (environmentId=0) = %d %s, want 200", rec.Code, rec.Body.String())
	}
	beforeUpserts := ruleRepo.upsertCalls
	beforeResets := ruleRepo.resetCalls

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "PUT omitted environmentId",
			method: http.MethodPut,
			path:   "/admin/sql-audit-rules",
			body:   `{"rules":[{"ruleCode":"DDL_REQUIRE_PRIMARY_KEY","enabled":false,"severity":"low"}]}`,
		},
		{
			name:   "PUT null environmentId",
			method: http.MethodPut,
			path:   "/admin/sql-audit-rules",
			body:   `{"environmentId":null,"rules":[{"ruleCode":"DDL_REQUIRE_PRIMARY_KEY","enabled":false,"severity":"low"}]}`,
		},
		{
			name:   "POST reset omitted environmentId",
			method: http.MethodPost,
			path:   "/admin/sql-audit-rules/reset",
			body:   `{"preset":"default"}`,
		},
		{
			name:   "POST reset null environmentId",
			method: http.MethodPost,
			path:   "/admin/sql-audit-rules/reset",
			body:   `{"environmentId":null,"preset":"default"}`,
		},
	} {
		rec := doReq(tc.method, tc.path, tc.body, adminTok)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("%s = %d %s, want 400 validation_failed", tc.name, rec.Code, rec.Body.String())
		}
	}
	if ruleRepo.upsertCalls != beforeUpserts || ruleRepo.resetCalls != beforeResets {
		t.Fatalf("rejected omitted/null environmentId mutated repo/audit: upsertCalls %d->%d, resetCalls %d->%d",
			beforeUpserts, ruleRepo.upsertCalls, beforeResets, ruleRepo.resetCalls)
	}
	globalRec, exists := ruleRepo.rows[0][sqllint.RuleDDLRequirePrimaryKey]
	if !exists || !globalRec.Enabled || globalRec.Severity != sqllint.SeverityHigh {
		t.Fatalf("Global Default row must remain untouched after rejected writes, got exists=%v rec=%+v", exists, globalRec)
	}

	// Explicit environmentId=0 reset still succeeds and clears Global Default.
	if rec := doReq(http.MethodPost, "/admin/sql-audit-rules/reset", `{"environmentId":0,"preset":"default"}`, adminTok); rec.Code != http.StatusOK {
		t.Fatalf("explicit global POST reset (environmentId=0) = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if len(ruleRepo.rows[0]) != 0 || ruleRepo.resetCalls != beforeResets+1 {
		t.Fatalf("explicit global reset should clear env 0 rows and record audit, rows=%+v resets=%d", ruleRepo.rows[0], ruleRepo.resetCalls)
	}

	// Optional default on GET /sql-audit-rules and POST /changes/sql-lint stays preserved.
	if rec := doReq(http.MethodGet, "/sql-audit-rules", "", viewerTok); rec.Code != http.StatusOK {
		t.Fatalf("GET /sql-audit-rules without query = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodPost, "/changes/sql-lint", `{"engine":"mysql","sql":"SELECT 1 LIMIT 1"}`, editorTok); rec.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint without environmentId = %d %s, want 200", rec.Code, rec.Body.String())
	}
}
