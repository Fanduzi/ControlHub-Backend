package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV170Wave1SQLPrecheckAndTeamSnippetsContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.7.0" {
		t.Fatalf("info.version = %v, want 1.7.0", doc.Info)
	}

	// All 9 Phase 3 routes must exist and require strictly bearerAuth (operator session only).
	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/changes/sql-lint", "POST"},
		{"/changes/{id}/sql-prechecks", "GET"},
		{"/changes/{id}/sql-prechecks", "POST"},
		{"/changes/{id}/sql-prechecks/{precheckId}", "GET"},
		{"/query/team-snippets", "GET"},
		{"/query/team-snippets", "POST"},
		{"/query/team-snippets/{id}", "GET"},
		{"/query/team-snippets/{id}", "PATCH"},
		{"/query/team-snippets/{id}", "DELETE"},
	}
	for _, rt := range expectedRoutes {
		pi := doc.Paths.Find(rt.path)
		if pi == nil {
			t.Fatalf("missing OpenAPI path %s", rt.path)
		}
		op := pi.GetOperation(rt.method)
		if op == nil {
			t.Fatalf("missing OpenAPI operation %s %s", rt.method, rt.path)
		}
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s %s must declare strictly single bearerAuth security requirement, got %#v", rt.method, rt.path, op.Security)
		}
		req := (*op.Security)[0]
		if _, ok := req["bearerAuth"]; !ok {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if _, hasMachine := req["machineCredential"]; hasMachine {
			t.Fatalf("%s %s must NOT admit machineCredential", rt.method, rt.path)
		}
	}

	// Verify ChangeRequest & ChangeRequestApproveRequest additive extensions.
	crSchema := doc.Components.Schemas["ChangeRequest"].Value
	for _, prop := range []string{"approvedSqlPrecheckId", "latestSqlPrecheck"} {
		propRef, ok := crSchema.Properties[prop]
		if !ok || propRef == nil || propRef.Value == nil {
			t.Fatalf("ChangeRequest missing optional property %q", prop)
		}
		if len(propRef.Value.OneOf) < 2 {
			t.Fatalf("ChangeRequest.%s must declare OpenAPI 3.1 nullable oneOf branch", prop)
		}
		if slices.Contains(crSchema.Required, prop) {
			t.Fatalf("ChangeRequest.%s must remain optional for backward compatibility", prop)
		}
	}

	approveSchema := doc.Components.Schemas["ChangeRequestApproveRequest"].Value
	for _, prop := range []string{"acknowledgeCriticalSql", "criticalPrecheckId"} {
		if _, ok := approveSchema.Properties[prop]; !ok {
			t.Fatalf("ChangeRequestApproveRequest missing optional property %q", prop)
		}
		if slices.Contains(approveSchema.Required, prop) {
			t.Fatalf("ChangeRequestApproveRequest.%s must remain optional for v1.3.0 compatibility", prop)
		}
	}

	// Verify OpenAPI 3.1 nullable oneOf branches on Phase 3 schemas.
	for _, tc := range []struct {
		schema string
		prop   string
	}{
		{"ChangeSQLPrecheck", "targetResourceId"},
		{"ChangeSQLPrecheck", "targetEnvironmentTier"},
		{"ChangeSQLPrecheck", "impact"},
		{"ChangeSQLPrecheckSummary", "targetResourceId"},
		{"StatementExplainImpact", "estimatedRows"},
		{"TeamSQLSnippet", "owningTeamId"},
		{"TeamSQLSnippet", "scopeEnvironmentId"},
		{"TeamSQLSnippet", "scopeOwnerId"},
		{"TeamSQLSnippet", "teamName"},
		{"TeamSQLSnippet", "environmentName"},
		{"TeamSQLSnippet", "updatedByUserId"},
	} {
		ref := doc.Components.Schemas[tc.schema]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing schema %s", tc.schema)
		}
		propRef, ok := ref.Value.Properties[tc.prop]
		if !ok || propRef == nil || propRef.Value == nil {
			t.Fatalf("schema %s missing property %s", tc.schema, tc.prop)
		}
		if len(propRef.Value.OneOf) < 2 {
			t.Fatalf("schema %s.%s must declare OpenAPI 3.1 nullable oneOf branch, got %#v", tc.schema, tc.prop, propRef.Value)
		}
	}

	// Verify exact 153 controlled error codes including all 5 new v1.7.0 codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 153 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 153", len(errEnum))
	}
	for _, code := range []any{
		"change_sql_critical_ack_required",
		"sql_precheck_not_found",
		"sql_precheck_target_unsupported",
		"team_snippet_conflict",
		"team_snippet_not_found",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing %v", code)
		}
	}
}
