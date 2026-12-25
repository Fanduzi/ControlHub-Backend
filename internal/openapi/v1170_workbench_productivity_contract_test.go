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
	if doc.Info == nil || doc.Info.Version != "1.23.0" {
		t.Fatalf("info.version = %v, want 1.23.0", doc.Info)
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
	if createBody == nil || len(createBody.OneOf) != 2 {
		t.Fatalf("CreateQueryAccessRequestBody must define 2 kind-specific oneOf branches, got %#v", createBody)
	}
	legacyCreate := doc.Components.Schemas["CreateLegacyQueryAccessRequestBody"].Value
	if legacyCreate == nil {
		t.Fatal("CreateLegacyQueryAccessRequestBody schema missing")
	}
	if !slices.Equal(legacyCreate.Properties["kind"].Value.Enum, []any{"target_access", "export_exception"}) {
		t.Fatalf("CreateLegacyQueryAccessRequestBody.kind enum = %#v", legacyCreate.Properties["kind"].Value.Enum)
	}
	if !slices.Equal(legacyCreate.Properties["requestedDurationMinutes"].Value.Enum, []any{float64(60), float64(240), float64(1440)}) {
		t.Fatalf("CreateLegacyQueryAccessRequestBody.requestedDurationMinutes enum = %#v", legacyCreate.Properties["requestedDurationMinutes"].Value.Enum)
	}
	revealCreate := doc.Components.Schemas["CreateDisclosureRevealQueryAccessRequestBody"].Value
	if revealCreate == nil {
		t.Fatal("CreateDisclosureRevealQueryAccessRequestBody schema missing")
	}
	if !slices.Equal(revealCreate.Properties["kind"].Value.Enum, []any{"disclosure_reveal"}) {
		t.Fatalf("CreateDisclosureRevealQueryAccessRequestBody.kind enum = %#v", revealCreate.Properties["kind"].Value.Enum)
	}
	if !slices.Equal(revealCreate.Properties["requestedDurationMinutes"].Value.Enum, []any{float64(15), float64(30), float64(60), float64(240)}) {
		t.Fatalf("CreateDisclosureRevealQueryAccessRequestBody.requestedDurationMinutes enum = %#v", revealCreate.Properties["requestedDurationMinutes"].Value.Enum)
	}
	for _, field := range []string{"databaseName", "objectName", "columnName"} {
		prop := revealCreate.Properties[field]
		if prop == nil || prop.Value == nil || !slices.Contains(revealCreate.Required, field) || prop.Value.MinLength < 1 {
			t.Fatalf("CreateDisclosureRevealQueryAccessRequestBody.%s must be required and non-empty", field)
		}
	}
	if revealCreate.Properties["schemaName"] == nil || slices.Contains(revealCreate.Required, "schemaName") {
		t.Fatal("CreateDisclosureRevealQueryAccessRequestBody.schemaName must be present and optional")
	}

	// Validate representative valid and invalid payloads against CreateQueryAccessRequestBody.
	for _, tc := range []struct {
		name    string
		payload map[string]any
		wantOK  bool
	}{
		{
			name: "valid target_access omitting databaseName",
			payload: map[string]any{
				"kind": "target_access", "targetResourceId": float64(23),
				"reason": "triage", "requestedDurationMinutes": float64(60),
			},
			wantOK: true,
		},
		{
			name: "valid export_exception with databaseName and 1440m",
			payload: map[string]any{
				"kind": "export_exception", "targetResourceId": float64(23),
				"databaseName": "orders", "reason": "audit", "requestedDurationMinutes": float64(1440),
			},
			wantOK: true,
		},
		{
			name: "valid disclosure_reveal MySQL without schemaName",
			payload: map[string]any{
				"kind": "disclosure_reveal", "targetResourceId": float64(23),
				"databaseName": "orders", "objectName": "customers", "columnName": "email",
				"reason": "verify bounce", "requestedDurationMinutes": float64(15),
			},
			wantOK: true,
		},
		{
			name: "valid disclosure_reveal PG with schemaName",
			payload: map[string]any{
				"kind": "disclosure_reveal", "targetResourceId": float64(24),
				"databaseName": "billing", "schemaName": "finance", "objectName": "invoices", "columnName": "iban",
				"reason": "settlement check", "requestedDurationMinutes": float64(240),
			},
			wantOK: true,
		},
		{
			name: "invalid disclosure_reveal missing columnName",
			payload: map[string]any{
				"kind": "disclosure_reveal", "targetResourceId": float64(23),
				"databaseName": "orders", "objectName": "customers",
				"reason": "missing col", "requestedDurationMinutes": float64(15),
			},
			wantOK: false,
		},
		{
			name: "invalid disclosure_reveal empty databaseName",
			payload: map[string]any{
				"kind": "disclosure_reveal", "targetResourceId": float64(23),
				"databaseName": "", "objectName": "customers", "columnName": "email",
				"reason": "empty db", "requestedDurationMinutes": float64(15),
			},
			wantOK: false,
		},
		{
			name: "invalid disclosure_reveal 1440m duration",
			payload: map[string]any{
				"kind": "disclosure_reveal", "targetResourceId": float64(23),
				"databaseName": "orders", "objectName": "customers", "columnName": "email",
				"reason": "too long", "requestedDurationMinutes": float64(1440),
			},
			wantOK: false,
		},
		{
			name: "invalid export_exception 15m duration",
			payload: map[string]any{
				"kind": "export_exception", "targetResourceId": float64(23),
				"reason": "too short", "requestedDurationMinutes": float64(15),
			},
			wantOK: false,
		},
		{
			name: "invalid target_access with column scope",
			payload: map[string]any{
				"kind": "target_access", "targetResourceId": float64(23),
				"databaseName": "orders", "objectName": "customers", "columnName": "email",
				"reason": "wrong scope", "requestedDurationMinutes": float64(60),
			},
			wantOK: false,
		},
	} {
		err := createBody.VisitJSON(tc.payload)
		if tc.wantOK && err != nil {
			t.Fatalf("%s: VisitJSON unexpected error: %v", tc.name, err)
		}
		if !tc.wantOK && err == nil {
			t.Fatalf("%s: VisitJSON accepted invalid payload: %#v", tc.name, tc.payload)
		}
	}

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

	// Expiry Radar queryGrant.grantKind must include disclosure_reveal.
	expiryGrant := doc.Components.Schemas["ExpiryRadarQueryGrantMetadata"].Value
	if expiryGrant == nil || expiryGrant.Properties["grantKind"] == nil {
		t.Fatal("ExpiryRadarQueryGrantMetadata.grantKind schema missing")
	}
	if got := expiryGrant.Properties["grantKind"].Value.Enum; !slices.Equal(got, []any{"target_access", "export_exception", "disclosure_reveal"}) {
		t.Fatalf("ExpiryRadarQueryGrantMetadata.grantKind enum = %#v, want [target_access export_exception disclosure_reveal]", got)
	}

	// 2. Verify additive optional provenance and active reveal grant fields on QueryResultColumn.
	colSchema := doc.Components.Schemas["QueryResultColumn"].Value
	if colSchema == nil {
		t.Fatal("QueryResultColumn schema missing")
	}
	for _, field := range []string{"sourceDatabase", "sourceSchema", "sourceTable", "sourceColumn", "revealGrantId", "revealGrantExpiresAt"} {
		if colSchema.Properties[field] == nil {
			t.Fatalf("QueryResultColumn missing optional additive field %s", field)
		}
		if slices.Contains(colSchema.Required, field) {
			t.Fatalf("QueryResultColumn.%s must remain optional", field)
		}
	}

	// 3. Verify zero new controlled error codes (215 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}
}
