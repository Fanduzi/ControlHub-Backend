// Package openapi_test verifies the embedded OpenAPI contract.
package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIQueryAccessRequestContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}

	// v1.10.0 Wave 3: POST/GET /query-access-requests admit bearerAuth and personal machineCredential (query_access:request);
	// cancel/approve/reject/revoke remain strictly operator-session-only (never machineCredential).
	for _, route := range []struct {
		path, method string
		statuses     []string
		machineScope string
	}{
		{"/query-access-requests", "POST", []string{"201", "400", "401", "403", "404", "409", "429", "502"}, "query_access:request"},
		{"/query-access-requests", "GET", []string{"200", "400", "401", "403", "429", "502"}, "query_access:request"},
		{"/query-access-requests/{id}", "GET", []string{"200", "400", "401", "403", "404"}, ""},
		{"/query-access-requests/{id}/cancel", "POST", []string{"200", "400", "401", "403", "404", "409"}, ""},
		{"/query-access-requests/{id}/approve", "POST", []string{"200", "400", "401", "403", "404", "409"}, ""},
		{"/query-access-requests/{id}/reject", "POST", []string{"200", "400", "401", "403", "404", "409"}, ""},
		{"/query-access-requests/{id}/revoke", "POST", []string{"200", "400", "401", "403", "404", "409"}, ""},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if route.machineScope != "" {
			if !hasSecurity(*op.Security, "machineCredential") {
				t.Fatalf("%s %s must document personal machineCredential", route.method, route.path)
			}
			if op.Extensions["x-machine-scope"] != route.machineScope {
				t.Fatalf("%s %s x-machine-scope = %v, want %q", route.method, route.path, op.Extensions["x-machine-scope"], route.machineScope)
			}
		} else {
			if hasSecurity(*op.Security, "machineCredential") {
				t.Fatalf("%s %s must stay operator-session-only (must not document machineCredential)", route.method, route.path)
			}
			if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
				t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
			}
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}

	// Controlled error enum must publish self_approval_forbidden.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if !slices.Contains(errEnum, any("self_approval_forbidden")) {
		t.Fatal("ErrorResponse.error enum missing self_approval_forbidden")
	}

	// Verify request/response enums and schemas.
	if got := doc.Components.Schemas["QueryAccessRequestKind"].Value.Enum; !slices.Equal(got, []any{"target_access", "export_exception", "disclosure_reveal"}) {
		t.Fatalf("QueryAccessRequestKind enum = %v", got)
	}
	if got := doc.Components.Schemas["QueryAccessRequestStatus"].Value.Enum; !slices.Equal(got, []any{"pending", "approved", "rejected", "revoked", "canceled"}) {
		t.Fatalf("QueryAccessRequestStatus enum = %v", got)
	}
	if got := doc.Components.Schemas["QueryAccessRequestEffectiveStatus"].Value.Enum; !slices.Equal(got, []any{"pending", "active", "expired", "rejected", "revoked", "canceled"}) {
		t.Fatalf("QueryAccessRequestEffectiveStatus enum = %v", got)
	}

	reqSchema := doc.Components.Schemas["QueryAccessRequest"].Value
	if reqSchema == nil {
		t.Fatal("QueryAccessRequest schema missing")
	}
	for _, field := range []string{
		"id", "kind", "targetResourceId", "targetDisplayName", "targetEngine",
		"databaseName", "schemaName", "objectName", "columnName",
		"requesterUserId", "requesterEmail", "reason",
		"requestedDurationMinutes", "status", "effectiveStatus",
		"reviewerUserId", "reviewerEmail", "decisionNote",
		"approvedDurationMinutes", "approvedAt", "expiresAt", "revokedAt",
		"createdAt", "updatedAt",
	} {
		if reqSchema.Properties[field] == nil || !slices.Contains(reqSchema.Required, field) {
			t.Fatalf("QueryAccessRequest.%s must be present and required", field)
		}
	}

	// Nullable fields on QueryAccessRequest must include an explicit null oneOf branch
	// so OpenAPI 3.1 / Schemathesis 4.15.2 accepts JSON null responses cleanly.
	for _, nullableField := range []string{"reviewerUserId", "reviewerEmail", "approvedDurationMinutes", "approvedAt", "expiresAt", "revokedAt"} {
		prop := reqSchema.Properties[nullableField].Value
		if prop == nil || len(prop.OneOf) != 2 {
			t.Fatalf("QueryAccessRequest.%s must use 2-branch oneOf for OpenAPI 3.1 nullability", nullableField)
		}
	}

	// QueryTargetGovernance must expose optional activeAccessGrant & activeExportGrant.
	gov := doc.Components.Schemas["QueryTargetGovernance"].Value
	for _, grantField := range []string{"activeAccessGrant", "activeExportGrant"} {
		prop := gov.Properties[grantField]
		if prop == nil || prop.Ref != "#/components/schemas/QueryAccessGrantSummary" {
			t.Fatalf("QueryTargetGovernance.%s = %#v, want ref QueryAccessGrantSummary", grantField, prop)
		}
		if slices.Contains(gov.Required, grantField) {
			t.Fatalf("QueryTargetGovernance.%s must remain optional", grantField)
		}
	}

	grantSummary := doc.Components.Schemas["QueryAccessGrantSummary"].Value
	for _, field := range []string{"requestId", "kind", "databaseName", "approvedAt", "expiresAt"} {
		if grantSummary.Properties[field] == nil || !slices.Contains(grantSummary.Required, field) {
			t.Fatalf("QueryAccessGrantSummary.%s must be present and required", field)
		}
	}

	// Create and Reject request bodies are required; Approve, Cancel, Revoke are optional.
	if !operationAt(t, doc, "/query-access-requests", "POST").RequestBody.Value.Required {
		t.Fatal("POST /query-access-requests requestBody must be required")
	}
	if !operationAt(t, doc, "/query-access-requests/{id}/reject", "POST").RequestBody.Value.Required {
		t.Fatal("POST /query-access-requests/{id}/reject requestBody must be required")
	}
	for _, path := range []string{
		"/query-access-requests/{id}/cancel",
		"/query-access-requests/{id}/approve",
		"/query-access-requests/{id}/revoke",
	} {
		rb := operationAt(t, doc, path, "POST").RequestBody
		if rb == nil || rb.Value == nil || rb.Value.Required {
			t.Fatalf("POST %s requestBody must be optional", path)
		}
	}
}
