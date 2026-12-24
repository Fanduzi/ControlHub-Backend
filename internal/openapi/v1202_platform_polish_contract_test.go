package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1202PlatformReviewPolishContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.21.0" {
		t.Fatalf("info.version = %v, want 1.21.0", doc.Info)
	}

	// 1. Controlled error codes = 215 including change_sql_precheck_required.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}
	if !slices.Contains(errEnum, any("change_sql_precheck_required")) {
		t.Fatal("ErrorResponse.error enum missing change_sql_precheck_required")
	}

	// 2. SQLPrecheckEngine includes tidb.
	engEnum := doc.Components.Schemas["SQLPrecheckEngine"].Value.Enum
	if !slices.Equal(engEnum, []any{"mysql", "tidb", "postgresql"}) {
		t.Fatalf("SQLPrecheckEngine enum = %v, want [mysql tidb postgresql]", engEnum)
	}

	// 3. New operator-session-only endpoints: POST /changes/{id}/withdraw & GET /query-access-requests/{id}.
	for _, rt := range []struct {
		method, path string
		statuses     []string
	}{
		{"POST", "/changes/{id}/withdraw", []string{"200", "400", "401", "403", "404", "409"}},
		{"GET", "/query-access-requests/{id}", []string{"200", "400", "401", "403", "404"}},
	} {
		op := operationAt(t, doc, rt.path, rt.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must stay operator-session-only", rt.method, rt.path)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing response %s", rt.method, rt.path, status)
			}
		}
	}

	// 4. Atomic sqlPrecheck on ChangeRequestCreateRequest & draft executionKind/resourceId on ChangeRequestPatchRequest.
	createProps := doc.Components.Schemas["ChangeRequestCreateRequest"].Value.Properties
	if sp := createProps["sqlPrecheck"]; sp == nil || sp.Value == nil {
		t.Fatal("ChangeRequestCreateRequest missing optional sqlPrecheck")
	} else {
		if sp.Value.AdditionalProperties.Has == nil || *sp.Value.AdditionalProperties.Has {
			t.Fatal("ChangeRequestCreateRequest.sqlPrecheck must enforce additionalProperties: false")
		}
		for _, reqField := range []string{"engine", "sql"} {
			if !slices.Contains(sp.Value.Required, reqField) {
				t.Fatalf("ChangeRequestCreateRequest.sqlPrecheck missing required %q", reqField)
			}
		}
	}
	patchProps := doc.Components.Schemas["ChangeRequestPatchRequest"].Value.Properties
	for _, field := range []string{"executionKind", "resourceId", "clearResourceId"} {
		if patchProps[field] == nil {
			t.Fatalf("ChangeRequestPatchRequest missing optional %q", field)
		}
	}

	// 5. Enriched ChangeSQLPrecheckSummary, ChangeSQLExecutionPlanSummary, and ChangeRequest fields.
	preSummary := doc.Components.Schemas["ChangeSQLPrecheckSummary"].Value
	for _, field := range []string{"databaseName", "schemaName", "sqlPreview", "sqlText", "changeSpecSha256", "createdByDisplayName"} {
		if preSummary.Properties[field] == nil {
			t.Fatalf("ChangeSQLPrecheckSummary missing optional %q", field)
		}
	}
	planSummary := doc.Components.Schemas["ChangeSQLExecutionPlanSummary"].Value
	if planSummary == nil {
		t.Fatal("missing ChangeSQLExecutionPlanSummary schema")
	}
	for _, field := range []string{"id", "planSha256", "executionMode", "databaseName", "createdAt"} {
		if planSummary.Properties[field] == nil || !slices.Contains(planSummary.Required, field) {
			t.Fatalf("ChangeSQLExecutionPlanSummary.%s must be present and required", field)
		}
	}
	chgProps := doc.Components.Schemas["ChangeRequest"].Value.Properties
	for _, field := range []string{"latestSqlExecutionPlan", "rejectedByEmail", "rejectedByDisplayName"} {
		if chgProps[field] == nil {
			t.Fatalf("ChangeRequest missing optional %q", field)
		}
	}

	// 6. Approver & human-readable display enrichments across Ops/Governance schemas.
	for schemaName, fields := range map[string][]string{
		"QueryAccessRequest":            {"targetEnvironment", "targetTier", "requesterDisplayName", "reviewerDisplayName"},
		"RunbookExecution":              {"requestedByDisplayName", "requestedByEmail", "approvedByDisplayName", "rejectedByDisplayName", "executedByDisplayName", "targetName", "targetType", "resourceName", "resourceDisplayName", "environmentName", "environmentTier", "owningTeamName"},
		"Incident":                      {"resourceName", "resourceDisplayName", "assigneeDisplayName", "assigneeEmail"},
		"EscalationStep":                {"targetDisplayName"},
		"EscalationPolicy":              {"fallbackWebhookName"},
		"SQLRolloutPipelineStageTarget": {"targetDisplayName"},
		"SQLRolloutRun":                 {"pipelineName", "owningTeamName", "rollbackPlan", "createdByDisplayName"},
		"GitOpsSQLLintSummary":          {"findings"},
	} {
		s := doc.Components.Schemas[schemaName]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", schemaName)
		}
		for _, field := range fields {
			if s.Value.Properties[field] == nil {
				t.Fatalf("%s missing optional property %q", schemaName, field)
			}
		}
	}
}
