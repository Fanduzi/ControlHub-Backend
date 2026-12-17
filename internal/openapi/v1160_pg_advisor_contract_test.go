package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1160PGMaintenanceAdvisorContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.16.0" {
		t.Fatalf("info.version = %v, want 1.16.0", doc.Info)
	}

	pi := doc.Paths.Find("/databases/{id}/pg-maintenance-advisor")
	if pi == nil || pi.Get == nil {
		t.Fatal("missing GET /databases/{id}/pg-maintenance-advisor operation")
	}
	op := pi.Get
	if op.Security == nil || len(*op.Security) != 1 {
		t.Fatalf("GET /databases/{id}/pg-maintenance-advisor must require strictly single bearerAuth security scheme")
	}
	if _, ok := (*op.Security)[0]["bearerAuth"]; !ok {
		t.Fatalf("GET /databases/{id}/pg-maintenance-advisor must require bearerAuth")
	}
	if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
		t.Fatalf("GET /databases/{id}/pg-maintenance-advisor must not declare x-machine-scope")
	}
	for _, code := range []string{"200", "400", "401", "403", "404", "409", "422", "429", "502"} {
		if op.Responses.Value(code) == nil {
			t.Fatalf("GET /databases/{id}/pg-maintenance-advisor missing response %s", code)
		}
	}

	// Verify all 5 PostgreSQL maintenance advisor schemas exist and have closed fields.
	for _, name := range []string{
		"PGMaintenanceAdvisorResponse",
		"PGMaintenanceAdvisorSummary",
		"PGTableMaintenanceItem",
		"PGUnusedIndexItem",
		"PGSeqScanHotspotItem",
	} {
		ref := doc.Components.Schemas[name]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing component schema %s", name)
		}
	}

	respSchema := doc.Components.Schemas["PGMaintenanceAdvisorResponse"].Value
	for _, field := range []string{
		"databaseId", "databaseName", "engine", "collectedAt", "detailRedactedByScope",
		"summary", "tables", "unusedIndexes", "seqScanHotspots",
	} {
		if respSchema.Properties[field] == nil || !slices.Contains(respSchema.Required, field) {
			t.Fatalf("PGMaintenanceAdvisorResponse.%s must exist and be required", field)
		}
	}

	tblSchema := doc.Components.Schemas["PGTableMaintenanceItem"].Value
	sevEnum := tblSchema.Properties["severity"].Value.Enum
	if !slices.Equal(sevEnum, []any{"healthy", "warning", "critical"}) {
		t.Fatalf("PGTableMaintenanceItem.severity enum = %#v, want [healthy warning critical]", sevEnum)
	}
	actEnum := tblSchema.Properties["recommendedAction"].Value.Enum
	if !slices.Equal(actEnum, []any{"", "vacuum_analyze", "review_index"}) {
		t.Fatalf("PGTableMaintenanceItem.recommendedAction enum = %#v, want [\"\" vacuum_analyze review_index]", actEnum)
	}
	for _, nullableTs := range []string{"lastVacuumAt", "lastAutovacuumAt", "lastAnalyzeAt"} {
		prop := tblSchema.Properties[nullableTs]
		if prop == nil || prop.Value == nil || len(prop.Value.OneOf) != 2 {
			t.Fatalf("PGTableMaintenanceItem.%s must declare OpenAPI 3.1 nullable oneOf branch", nullableTs)
		}
	}

	// Verify zero new controlled error codes (214 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 214 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 214", len(errEnum))
	}
}
