package openapi_test

import (
	"slices"
	"strings"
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
	if doc.Info == nil || doc.Info.Version != "1.10.1" {
		t.Fatalf("info.version = %v, want 1.10.1", doc.Info)
	}

	// v1.10.0 Wave 3: POST /changes/sql-lint and POST /changes/{id}/sql-prechecks admit bearerAuth
	// and personal machineCredential (sql_change:draft); GET prechecks & team snippets stay strictly human-only.
	expectedRoutes := []struct {
		path         string
		method       string
		machineScope string
	}{
		{"/changes/sql-lint", "POST", "sql_change:draft"},
		{"/changes/{id}/sql-prechecks", "GET", ""},
		{"/changes/{id}/sql-prechecks", "POST", "sql_change:draft"},
		{"/changes/{id}/sql-prechecks/{precheckId}", "GET", ""},
		{"/query/team-snippets", "GET", ""},
		{"/query/team-snippets", "POST", ""},
		{"/query/team-snippets/{id}", "GET", ""},
		{"/query/team-snippets/{id}", "PATCH", ""},
		{"/query/team-snippets/{id}", "DELETE", ""},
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
		if rt.machineScope != "" {
			if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
				t.Fatalf("%s %s must declare bearerAuth and machineCredential, got %#v", rt.method, rt.path, op.Security)
			}
			if op.Extensions["x-machine-scope"] != rt.machineScope {
				t.Fatalf("%s %s x-machine-scope = %v, want %q", rt.method, rt.path, op.Extensions["x-machine-scope"], rt.machineScope)
			}
		} else {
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

	// Verify controlled error codes include all 5 v1.7.0 codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) < 153 {
		t.Fatalf("ErrorResponse.error enum count = %d, want >= 153", len(errEnum))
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

	// Verify MFA 403 documentation on GET /changes/{id}/sql-prechecks* and PG connection sentinels on POST.
	for _, p := range []string{"/changes/{id}/sql-prechecks", "/changes/{id}/sql-prechecks/{precheckId}"} {
		op := doc.Paths.Find(p).Get
		resp403 := op.Responses.Value("403")
		if resp403 == nil || resp403.Value == nil || resp403.Value.Description == nil {
			t.Fatalf("GET %s must document 403 ErrorResponse for production MFA enforcement", p)
		}
		if !strings.Contains(strings.ToLower(*resp403.Value.Description), "mfa") {
			t.Fatalf("GET %s 403 description must document MFA requirement, got %q", p, *resp403.Value.Description)
		}
	}
	postPrecheck := doc.Paths.Find("/changes/{id}/sql-prechecks").Post
	post403Desc := *postPrecheck.Responses.Value("403").Value.Description
	for _, sentinel := range []string{"query_connection_disabled", "dsn_binding_mismatch"} {
		if !strings.Contains(post403Desc, sentinel) {
			t.Fatalf("POST /changes/{id}/sql-prechecks 403 description must mention %s, got %q", sentinel, post403Desc)
		}
	}
	post404Desc := *postPrecheck.Responses.Value("404").Value.Description
	if !strings.Contains(post404Desc, "query_connection_not_found") {
		t.Fatalf("POST /changes/{id}/sql-prechecks 404 description must mention query_connection_not_found, got %q", post404Desc)
	}

	// Verify UTF-8 byte ceiling documentation on all 4 SQL fields.
	for _, tc := range []struct {
		schema string
		prop   string
		want   string
	}{
		{"SQLLintRequest", "sql", "65536 UTF-8 bytes"},
		{"ChangeSQLPrecheckCreateRequest", "sql", "65536 UTF-8 bytes"},
		{"TeamSQLSnippetCreateRequest", "statement", "16384 UTF-8 bytes"},
		{"TeamSQLSnippetPatchRequest", "statement", "16384 UTF-8 bytes"},
	} {
		desc := doc.Components.Schemas[tc.schema].Value.Properties[tc.prop].Value.Description
		if !strings.Contains(desc, tc.want) {
			t.Fatalf("%s.%s description %q must document %q", tc.schema, tc.prop, desc, tc.want)
		}
	}
}
