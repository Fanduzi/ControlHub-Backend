package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
	"github.com/fan/controlhub/internal/sqllint"
)

func TestOpenAPIV1140SQLAuditRuleEngineContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.20.1" {
		t.Fatalf("info.version = %v, want 1.20.1", doc.Info)
	}

	// Verify all 3 new routes are strictly human-operator-session-only (bearerAuth only, no machineCredential).
	for _, rt := range []struct {
		path   string
		method string
	}{
		{"/sql-audit-rules", "GET"},
		{"/admin/sql-audit-rules", "PUT"},
		{"/admin/sql-audit-rules/reset", "POST"},
	} {
		pi := doc.Paths.Find(rt.path)
		if pi == nil {
			t.Fatalf("missing OpenAPI path %s", rt.path)
		}
		op := pi.GetOperation(rt.method)
		if op == nil {
			t.Fatalf("missing OpenAPI operation %s %s", rt.method, rt.path)
		}
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s %s must require strictly single bearerAuth security scheme", rt.method, rt.path)
		}
		if _, ok := (*op.Security)[0]["bearerAuth"]; !ok {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", rt.method, rt.path)
		}
		if op.Responses.Value("403") == nil {
			t.Fatalf("%s %s must document 403", rt.method, rt.path)
		}
		if rt.path == "/sql-audit-rules" && rt.method == "GET" {
			resp403 := op.Responses.Value("403")
			if resp403.Value == nil || resp403.Value.Description == nil || !strings.Contains(*resp403.Value.Description, "machine_scope_denied") {
				t.Fatalf("GET /sql-audit-rules 403 description must document machine_scope_denied, got %#v", resp403)
			}
		}
		if op.Responses.Value("404") == nil {
			t.Fatalf("%s %s must document 404 for unknown environmentId", rt.method, rt.path)
		}
	}

	// SQLAuditRuleCode enum must match sqllint.BuiltinRuleCatalog() (all 23 closed rules).
	codeSchema := doc.Components.Schemas["SQLAuditRuleCode"]
	if codeSchema == nil || codeSchema.Value == nil {
		t.Fatal("missing SQLAuditRuleCode schema")
	}
	cat := sqllint.BuiltinRuleCatalog()
	wantCodes := make([]string, len(cat))
	for i, c := range cat {
		wantCodes[i] = c.RuleCode
	}
	gotCodes := make([]string, 0, len(codeSchema.Value.Enum))
	for _, raw := range codeSchema.Value.Enum {
		if s, ok := raw.(string); ok {
			gotCodes = append(gotCodes, s)
		}
	}
	if !slices.Equal(gotCodes, wantCodes) {
		t.Fatalf("SQLAuditRuleCode enum = %v, want %v", gotCodes, wantCodes)
	}

	// SQLPrecheckFinding.ruleCode must reference SQLAuditRuleCode (23 codes).
	findingRule := doc.Components.Schemas["SQLPrecheckFinding"].Value.Properties["ruleCode"]
	if findingRule == nil || findingRule.Value == nil || len(findingRule.Value.Enum) != 23 {
		t.Fatalf("SQLPrecheckFinding.ruleCode must expose all 23 rule codes, got %#v", findingRule)
	}

	// SQLLintRequest adds optional additive environmentId (must NOT be required).
	lintReq := doc.Components.Schemas["SQLLintRequest"].Value
	if envProp := lintReq.Properties["environmentId"]; envProp == nil || envProp.Value == nil || envProp.Value.Format != "int64" {
		t.Fatalf("SQLLintRequest.environmentId must be int64, got %#v", envProp)
	}
	if slices.Contains(lintReq.Required, "environmentId") {
		t.Fatal("SQLLintRequest.environmentId must remain optional for backward compatibility")
	}
	lintPost := doc.Paths.Find("/changes/sql-lint").Post
	if lintPost.Responses.Value("404") == nil {
		t.Fatal("POST /changes/sql-lint must document 404 when explicit environmentId does not exist")
	}
	lintDesc := strings.ToLower(lintPost.Description)
	if strings.Contains(lintDesc, "without touching any database") ||
		!strings.Contains(lintDesc, "metadata") ||
		!strings.Contains(lintDesc, "no target") ||
		!strings.Contains(lintDesc, "persists no precheck") {
		t.Fatalf("POST /changes/sql-lint description must accurately reflect metadata DB policy read and no target DB / no precheck persistence, got %q", lintPost.Description)
	}

	// Nullable OpenAPI 3.1 oneOf branches on SQLAuditRulePolicyItem.
	itemSchema := doc.Components.Schemas["SQLAuditRulePolicyItem"].Value
	for _, field := range []string{"defaultThresholdInt", "minThresholdInt", "maxThresholdInt", "thresholdInt", "updatedAt"} {
		prop := itemSchema.Properties[field]
		if prop == nil || prop.Value == nil || len(prop.Value.OneOf) < 2 {
			t.Fatalf("SQLAuditRulePolicyItem.%s must declare OpenAPI 3.1 nullable oneOf branch", field)
		}
		if !slices.Contains(itemSchema.Required, field) {
			t.Fatalf("SQLAuditRulePolicyItem.%s must be required (explicit null)", field)
		}
	}

	// Named preset enum check.
	presetSchema := doc.Components.Schemas["SQLAuditRulePreset"].Value
	if !slices.Equal(presetSchema.Enum, []any{"default", "dev_relaxed", "staging_standard", "prod_strict"}) {
		t.Fatalf("SQLAuditRulePreset enum = %v", presetSchema.Enum)
	}
}
