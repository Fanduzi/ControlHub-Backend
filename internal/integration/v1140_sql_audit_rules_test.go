//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/sqllint"
	"github.com/fan/controlhub/migrations"
)

func TestV1140SQLAuditRulePoliciesMySQL(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1140_sql_audit_rules")
	_ = insertAuthzTestUser(t, db, "v1140-admin@example.com", "admin")
	_ = insertAuthzTestUser(t, db, "v1140-editor@example.com", "editor")
	_ = insertAuthzTestUser(t, db, "v1140-viewer@example.com", "viewer")

	// 1. Verify migration 00068 populated rollback guard (guard_v114_down) and clean rollback/re-up.
	t.Run("migration 00068 down guard and clean rollback", func(t *testing.T) {
		guardDBName := uniqueImportDBName("v1140_guard")
		createDatabase(t, db, guardDBName)
		t.Cleanup(func() { dropDatabase(t, db, guardDBName) })

		guardDB := openNamedTestDB(t, guardDBName)
		goose.SetBaseFS(migrations.FS)
		defer goose.SetBaseFS(nil)
		if err := goose.SetDialect("mysql"); err != nil {
			t.Fatalf("goose.SetDialect: %v", err)
		}
		if err := goose.UpTo(guardDB, ".", 68); err != nil {
			t.Fatalf("goose.UpTo(68): %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 68)
		guardAdminID := insertAuthzTestUser(t, guardDB, "v1140-guard-admin@example.com", "admin")

		if _, err := guardDB.Exec(`
			INSERT INTO sql_audit_rule_policies (environment_id, rule_code, enabled, severity, threshold_int, updated_by_user_id)
			VALUES (0, 'DDL_REQUIRE_PRIMARY_KEY', 1, 'critical', NULL, ?)
		`, guardAdminID); err != nil {
			t.Fatalf("seed sql_audit_rule_policies: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 67); err == nil || !strings.Contains(err.Error(), "sql_audit_rule_policies") {
			t.Fatalf("expected guard_v114_down to block downgrade when populated, got: %v", err)
		}
		if _, err := guardDB.Exec(`DELETE FROM sql_audit_rule_policies`); err != nil {
			t.Fatalf("clear sql_audit_rule_policies: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 67); err != nil {
			t.Fatalf("clean goose.DownTo(67): %v", err)
		}
		if tableExists(t, guardDB, "sql_audit_rule_policies") {
			t.Fatal("sql_audit_rule_policies should be dropped after DownTo(67)")
		}
		if err := goose.UpTo(guardDB, ".", 68); err != nil {
			t.Fatalf("goose.UpTo(68): %v", err)
		}
		if !tableExists(t, guardDB, "sql_audit_rule_policies") {
			t.Fatal("sql_audit_rule_policies should exist after UpTo(68)")
		}
		if !indexExists(t, guardDB, "sql_audit_rule_policies", "idx_sql_audit_rule_policies_updated") {
			t.Fatal("expected idx_sql_audit_rule_policies_updated index after UpTo(68)")
		}
	})

	// 2. Assemble full production dependency graph via serverboot.Build.
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: "v1140-sql-audit-rules-test-secret-0123456789abcdef",
	})
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	adminTok := mustLogin(t, router, "v1140-admin@example.com", "secret123")
	editorTok := mustLogin(t, router, "v1140-editor@example.com", "secret123")
	viewerTok := mustLogin(t, router, "v1140-viewer@example.com", "secret123")

	doJSON := func(method, path, tok string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			var err error
			body, err = json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Lookup real seeded Production and Development environment IDs.
	var prodEnvID, devEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup production env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		t.Fatalf("lookup development env: %v", err)
	}

	// 3. Viewer can read GET /sql-audit-rules; unknown env returns 404 not_found; editor cannot mutate.
	rec := doJSON(http.MethodGet, "/sql-audit-rules?environmentId=0", viewerTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewer GET /sql-audit-rules = %d %s", rec.Code, rec.Body.String())
	}
	var initialResp model.SQLAuditRulePolicyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &initialResp); err != nil {
		t.Fatalf("decode initial response: %v", err)
	}
	if len(initialResp.Rules) != 23 || !initialResp.IsGlobalDefault || initialResp.EnvironmentName != "Global Default" {
		t.Fatalf("unexpected initial policy: %+v", initialResp)
	}

	if rec := doJSON(http.MethodGet, "/sql-audit-rules?environmentId=999999", viewerTok, nil); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"error":"not_found"`) {
		t.Fatalf("GET nonexistent env = %d %s, want 404 not_found", rec.Code, rec.Body.String())
	}

	if rec := doJSON(http.MethodPut, "/admin/sql-audit-rules", editorTok, map[string]any{
		"environmentId": 0,
		"rules":         []map[string]any{{"ruleCode": "DDL_REQUIRE_PRIMARY_KEY", "enabled": true, "severity": "high"}},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("editor PUT /admin/sql-audit-rules = %d, want 403", rec.Code)
	}

	// 4. Locked rule refusal (cannot disable or downgrade) and explicit non-null environmentId enforcement.
	if rec := doJSON(http.MethodPut, "/admin/sql-audit-rules", adminTok, map[string]any{
		"environmentId": 0,
		"rules":         []map[string]any{{"ruleCode": "RCE_FILE_EXFIL", "enabled": false, "severity": "critical"}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("disable locked rule = %d %s, want 400", rec.Code, rec.Body.String())
	}
	if rec := doJSON(http.MethodPut, "/admin/sql-audit-rules", adminTok, map[string]any{
		"environmentId": 0,
		"rules":         []map[string]any{{"ruleCode": "SQL_PARSE_ERROR", "enabled": true, "severity": "medium"}},
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("downgrade locked rule = %d %s, want 400", rec.Code, rec.Body.String())
	}
	for _, badScope := range []struct {
		name    string
		method  string
		path    string
		payload map[string]any
	}{
		{"PUT omitted environmentId", http.MethodPut, "/admin/sql-audit-rules", map[string]any{
			"rules": []map[string]any{{"ruleCode": "DDL_REQUIRE_PRIMARY_KEY", "enabled": true, "severity": "critical"}},
		}},
		{"PUT null environmentId", http.MethodPut, "/admin/sql-audit-rules", map[string]any{
			"environmentId": nil,
			"rules":         []map[string]any{{"ruleCode": "DDL_REQUIRE_PRIMARY_KEY", "enabled": true, "severity": "critical"}},
		}},
		{"POST reset omitted environmentId", http.MethodPost, "/admin/sql-audit-rules/reset", map[string]any{
			"preset": "prod_strict",
		}},
		{"POST reset null environmentId", http.MethodPost, "/admin/sql-audit-rules/reset", map[string]any{
			"environmentId": nil,
			"preset":        "prod_strict",
		}},
	} {
		rec := doJSON(badScope.method, badScope.path, adminTok, badScope.payload)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("%s = %d %s, want 400 validation_failed", badScope.name, rec.Code, rec.Body.String())
		}
	}
	var preWritePolicyRows, preWriteAuditRows int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sql_audit_rule_policies`).Scan(&preWritePolicyRows); err != nil {
		t.Fatalf("count sql_audit_rule_policies: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type IN ('sql_audit_rules.updated', 'sql_audit_rules.reset')`).Scan(&preWriteAuditRows); err != nil {
		t.Fatalf("count sql_audit_rules audit_events: %v", err)
	}
	if preWritePolicyRows != 0 || preWriteAuditRows != 0 {
		t.Fatalf("rejected writes must not touch DB or audit, got policyRows=%d auditRows=%d", preWritePolicyRows, preWriteAuditRows)
	}

	// 5. Global override -> inherited by Production -> overridden by Production env override -> audited!
	rec = doJSON(http.MethodPut, "/admin/sql-audit-rules", adminTok, map[string]any{
		"environmentId": 0,
		"rules": []map[string]any{
			{"ruleCode": "DDL_REQUIRE_PRIMARY_KEY", "enabled": true, "severity": "medium"},
			{"ruleCode": "DDL_MAX_INDEXES_PER_TABLE", "enabled": true, "severity": "medium", "thresholdInt": 6},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin global PUT = %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(http.MethodGet, fmt.Sprintf("/sql-audit-rules?environmentId=%d", prodEnvID), editorTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET prod policy = %d %s", rec.Code, rec.Body.String())
	}
	var prodInherited model.SQLAuditRulePolicyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &prodInherited); err != nil {
		t.Fatalf("decode prodInherited: %v", err)
	}
	foundGlobalInherit := false
	for _, r := range prodInherited.Rules {
		if r.RuleCode == sqllint.RuleDDLRequirePrimaryKey {
			foundGlobalInherit = r.Enabled && r.Severity == sqllint.SeverityMedium && r.Source == model.SQLAuditRuleSourceGlobalOverride
		}
	}
	if !foundGlobalInherit {
		t.Fatalf("expected prod to inherit global DDL_REQUIRE_PRIMARY_KEY override, got %+v", prodInherited.Rules)
	}

	// Apply prod_strict preset to Production and dev_relaxed preset to Development.
	if rec := doJSON(http.MethodPost, "/admin/sql-audit-rules/reset", adminTok, map[string]any{
		"environmentId": prodEnvID,
		"preset":        "prod_strict",
	}); rec.Code != http.StatusOK {
		t.Fatalf("reset prod_strict = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(http.MethodPost, "/admin/sql-audit-rules/reset", adminTok, map[string]any{
		"environmentId": devEnvID,
		"preset":        "dev_relaxed",
	}); rec.Code != http.StatusOK {
		t.Fatalf("reset dev_relaxed = %d %s", rec.Code, rec.Body.String())
	}

	// Verify both audit event types persisted in audit_events.
	var updatedAuditCount, resetAuditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'sql_audit_rules.updated'`).Scan(&updatedAuditCount); err != nil {
		t.Fatalf("query updated audit count: %v", err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'sql_audit_rules.reset'`).Scan(&resetAuditCount); err != nil {
		t.Fatalf("query reset audit count: %v", err)
	}
	if updatedAuditCount < 1 || resetAuditCount < 2 {
		t.Fatalf("expected audit events updated>=1 reset>=2, got updated=%d reset=%d", updatedAuditCount, resetAuditCount)
	}

	// 6. Stateless POST /changes/sql-lint respects environmentId live policy.
	testDDL := `CREATE TABLE widgets_v114 (user_id BIGINT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=latin1`

	prodLintRec := doJSON(http.MethodPost, "/changes/sql-lint", editorTok, map[string]any{
		"engine":        "mysql",
		"sql":           testDDL,
		"environmentId": prodEnvID,
	})
	if prodLintRec.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint prod = %d %s", prodLintRec.Code, prodLintRec.Body.String())
	}
	var prodLint model.SQLLintResponse
	if err := json.Unmarshal(prodLintRec.Body.Bytes(), &prodLint); err != nil {
		t.Fatalf("decode prodLint: %v", err)
	}
	if !prodLint.HasCriticalFindings || prodLint.RiskLevel != sqllint.SeverityCritical {
		t.Fatalf("prod lint expected critical findings, got risk=%s critical=%v findings=%+v", prodLint.RiskLevel, prodLint.HasCriticalFindings, prodLint.Findings)
	}

	devLintRec := doJSON(http.MethodPost, "/changes/sql-lint", editorTok, map[string]any{
		"engine":        "mysql",
		"sql":           testDDL,
		"environmentId": devEnvID,
	})
	if devLintRec.Code != http.StatusOK {
		t.Fatalf("POST /changes/sql-lint dev = %d %s", devLintRec.Code, devLintRec.Body.String())
	}
	var devLint model.SQLLintResponse
	if err := json.Unmarshal(devLintRec.Body.Bytes(), &devLint); err != nil {
		t.Fatalf("decode devLint: %v", err)
	}
	if len(devLint.Findings) != 0 || devLint.HasCriticalFindings {
		t.Fatalf("dev lint expected 0 findings under dev_relaxed, got %+v", devLint.Findings)
	}

	// 7. Real POST /changes/{id}/sql-prechecks automatically enforces the change's ScopeEnvironmentID policy!
	createChange := func(title string, envID uint64) uint64 {
		rec := doJSON(http.MethodPost, "/changes", editorTok, map[string]any{
			"title":              title,
			"description":        "v1.14.0 custom env policy test",
			"changeType":         "database_ddl",
			"riskLevel":          "medium",
			"scopeEnvironmentId": envID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("POST /changes (%s) = %d %s", title, rec.Code, rec.Body.String())
		}
		var cr model.ChangeRequest
		if err := json.Unmarshal(rec.Body.Bytes(), &cr); err != nil {
			t.Fatalf("decode change request: %v", err)
		}
		return cr.ID
	}

	prodChangeID := createChange("Prod Schema Change", prodEnvID)
	devChangeID := createChange("Dev Schema Change", devEnvID)

	prodPreRec := doJSON(http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", prodChangeID), editorTok, map[string]any{
		"engine": "mysql",
		"sql":    testDDL,
	})
	if prodPreRec.Code != http.StatusCreated {
		t.Fatalf("POST /changes/%d/sql-prechecks = %d %s", prodChangeID, prodPreRec.Code, prodPreRec.Body.String())
	}
	var prodPre model.ChangeSQLPrecheck
	if err := json.Unmarshal(prodPreRec.Body.Bytes(), &prodPre); err != nil {
		t.Fatalf("decode prodPre: %v", err)
	}
	if !prodPre.HasCriticalFindings || prodPre.RiskLevel != sqllint.SeverityCritical {
		t.Fatalf("prod change precheck expected critical under prod_strict, got risk=%s crit=%v findings=%+v", prodPre.RiskLevel, prodPre.HasCriticalFindings, prodPre.Findings)
	}
	var hasPKRule, hasUTF8Rule bool
	for _, f := range prodPre.Findings {
		if f.RuleCode == sqllint.RuleDDLRequirePrimaryKey && f.Severity == sqllint.SeverityCritical {
			hasPKRule = true
		}
		if f.RuleCode == sqllint.RuleDDLRequireUTF8MB4 && f.Severity == sqllint.SeverityHigh {
			hasUTF8Rule = true
		}
	}
	if !hasPKRule || !hasUTF8Rule {
		t.Fatalf("prod change precheck missing expected custom-policy findings: %+v", prodPre.Findings)
	}

	devPreRec := doJSON(http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", devChangeID), editorTok, map[string]any{
		"engine": "mysql",
		"sql":    testDDL,
	})
	if devPreRec.Code != http.StatusCreated {
		t.Fatalf("POST /changes/%d/sql-prechecks = %d %s", devChangeID, devPreRec.Code, devPreRec.Body.String())
	}
	var devPre model.ChangeSQLPrecheck
	if err := json.Unmarshal(devPreRec.Body.Bytes(), &devPre); err != nil {
		t.Fatalf("decode devPre: %v", err)
	}
	if len(devPre.Findings) != 0 || devPre.HasCriticalFindings {
		t.Fatalf("dev change precheck expected 0 findings under dev_relaxed, got %+v", devPre.Findings)
	}
}
