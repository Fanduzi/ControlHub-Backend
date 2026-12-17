package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV160Wave2StatusPageAndReleaseContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.13.1" {
		t.Fatalf("info.version = %v, want 1.13.1", doc.Info)
	}

	// All 8 Wave 2 routes must exist and require strictly bearerAuth (operator session only).
	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/status/overview", "GET"},
		{"/incidents/{id}/status-updates", "GET"},
		{"/incidents/{id}/status-updates", "POST"},
		{"/incidents/{id}/status-updates/{updateId}", "PATCH"},
		{"/admin/status-page/components", "GET"},
		{"/admin/status-page/components", "POST"},
		{"/admin/status-page/components/{id}", "PATCH"},
		{"/admin/status-page/components/{id}", "DELETE"},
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

	// Verify strict redaction on GET /status/overview response schemas:
	// ZERO internal resourceId, resourceName, host, ip, repositoryUrl, raw title/summary,
	// postmortem, alerts, author email/IDs, or maintenance window reason!
	assertSchemaForbids := func(schemaName string, forbidden []string) {
		t.Helper()
		ref := doc.Components.Schemas[schemaName]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing schema %s", schemaName)
		}
		for _, prop := range forbidden {
			if _, exists := ref.Value.Properties[prop]; exists {
				t.Fatalf("schema %s must NEVER expose redacted field %q", schemaName, prop)
			}
		}
	}

	assertSchemaForbids("StatusOverviewComponent", []string{"resourceId", "resourceName", "host", "ip", "fqdn", "repositoryUrl", "ownerId", "environmentId"})
	assertSchemaForbids("StatusOverviewIncident", []string{"title", "summary", "postmortemSummary", "postmortemRootCause", "postmortemActionItems", "alerts", "timeline", "authorEmail", "authorUserId", "assigneeUserId"})
	assertSchemaForbids("StatusOverviewIncidentUpdate", []string{"authorEmail", "authorUserId", "authorDisplayName", "updatedByUserId"})
	assertSchemaForbids("StatusOverviewMaintenanceWindow", []string{"reason", "resourceId", "teamId", "scopeEnvironmentId", "scopeOwnerId", "createdByUserId"})
	assertSchemaForbids("IncidentStatusUpdate", []string{"authorEmail", "email"})

	// Verify OpenAPI 3.1 nullable oneOf branches for nullable fields.
	for _, tc := range []struct {
		schema string
		prop   string
	}{
		{"StatusOverviewSLOSummary", "actualPercent"},
		{"StatusOverviewComponent", "slo30d"},
		{"StatusPageComponent", "updatedByUserId"},
		{"IncidentStatusUpdate", "authorDisplayName"},
		{"IncidentStatusUpdate", "updatedByUserId"},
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

	// Verify all 6 v1.6.0 controlled error codes exist in ErrorResponse.error enum.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	for _, code := range []any{
		"scheduled_job_already_running",
		"scheduled_job_conflict",
		"scheduled_job_not_found",
		"status_component_conflict",
		"status_component_not_found",
		"status_update_not_found",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing %v", code)
		}
	}
}
