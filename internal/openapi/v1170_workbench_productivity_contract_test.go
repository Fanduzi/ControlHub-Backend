package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1170WorkbenchProductivityContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.17.0" {
		t.Fatalf("info.version = %v, want 1.17.0", doc.Info)
	}

	// 1. Verify QueryAccessRequestKind includes disclosure_reveal and duration enums include 15 and 30 minutes.
	kindEnum := doc.Components.Schemas["QueryAccessRequestKind"].Value.Enum
	if !slices.Equal(kindEnum, []any{"target_access", "export_exception", "disclosure_reveal"}) {
		t.Fatalf("QueryAccessRequestKind enum = %#v, want [target_access export_exception disclosure_reveal]", kindEnum)
	}

	wantDurations := []any{float64(15), float64(30), float64(60), float64(240), float64(1440)}
	checkDurationEnum := func(name string, got []any) {
		t.Helper()
		if !slices.Equal(got, wantDurations) {
			t.Fatalf("%s enum = %#v, want %#v", name, got, wantDurations)
		}
	}

	createBody := doc.Components.Schemas["CreateQueryAccessRequestBody"].Value
	for _, field := range []string{"schemaName", "objectName", "columnName"} {
		if createBody.Properties[field] == nil {
			t.Fatalf("CreateQueryAccessRequestBody missing optional %s property", field)
		}
		if slices.Contains(createBody.Required, field) {
			t.Fatalf("CreateQueryAccessRequestBody.%s must remain optional for backward compatibility", field)
		}
	}
	checkDurationEnum("CreateQueryAccessRequestBody.requestedDurationMinutes", createBody.Properties["requestedDurationMinutes"].Value.Enum)

	approveBody := doc.Components.Schemas["ApproveQueryAccessRequestBody"].Value
	checkDurationEnum("ApproveQueryAccessRequestBody.approvedDurationMinutes", approveBody.Properties["approvedDurationMinutes"].Value.Enum)

	qar := doc.Components.Schemas["QueryAccessRequest"].Value
	for _, field := range []string{"schemaName", "objectName", "columnName"} {
		if qar.Properties[field] == nil || !slices.Contains(qar.Required, field) {
			t.Fatalf("QueryAccessRequest.%s must exist and be required", field)
		}
	}
	checkDurationEnum("QueryAccessRequest.requestedDurationMinutes", qar.Properties["requestedDurationMinutes"].Value.Enum)
	checkDurationEnum("QueryAccessRequest.approvedDurationMinutes", qar.Properties["approvedDurationMinutes"].Value.OneOf[0].Value.Enum)

	// POST /query-access-requests must document 409 for duplicate active pending reveal requests.
	createOp := operationAt(t, doc, "/query-access-requests", "POST")
	if createOp.Responses.Value("409") == nil {
		t.Fatal("POST /query-access-requests must document 409 conflict response")
	}

	// 2. Verify additive optional provenance and active reveal grant fields on QueryResultColumn.
	colSchema := doc.Components.Schemas["QueryResultColumn"].Value
	if colSchema == nil {
		t.Fatal("QueryResultColumn schema missing")
	}
	for _, field := range []string{"sourceSchema", "sourceTable", "sourceColumn", "revealGrantId", "revealGrantExpiresAt"} {
		if colSchema.Properties[field] == nil {
			t.Fatalf("QueryResultColumn missing optional additive field %s", field)
		}
		if slices.Contains(colSchema.Required, field) {
			t.Fatalf("QueryResultColumn.%s must remain optional", field)
		}
	}

	// 3. Verify zero new controlled error codes (214 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 214 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 214", len(errEnum))
	}
}
