package openapi

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestV1121UXPolishOpenAPIContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.13.1" {
		t.Fatalf("info.version = %v, want 1.13.1", doc.Info)
	}

	// 1. Scoped non-secret GET /db-execution-credentials.
	scopedPath := doc.Paths.Find("/db-execution-credentials")
	if scopedPath == nil || scopedPath.Get == nil {
		t.Fatal("missing GET /db-execution-credentials")
	}
	if scopedPath.Get.Security == nil || len(*scopedPath.Get.Security) != 1 {
		t.Fatal("GET /db-execution-credentials must require bearerAuth only")
	}
	summarySchema := doc.Components.Schemas["DBExecCredentialSummary"]
	if summarySchema == nil || summarySchema.Value == nil {
		t.Fatal("missing DBExecCredentialSummary schema")
	}
	for _, forbidden := range []string{"boundHost", "boundPort", "dsn", "secretRef", "keyId"} {
		if _, exists := summarySchema.Value.Properties[forbidden]; exists {
			t.Fatalf("DBExecCredentialSummary must not expose %q", forbidden)
		}
	}
	for _, required := range []string{"id", "name", "resourceId", "resourceName", "engine", "allowedDatabases", "allowedModes", "maxDmlRowsPerChange", "enabled"} {
		if _, exists := summarySchema.Value.Properties[required]; !exists {
			t.Fatalf("DBExecCredentialSummary missing property %q", required)
		}
	}

	// 2. Bulk disclosure policy PUT /query-disclosure-policies/bulk.
	bulkPath := doc.Paths.Find("/query-disclosure-policies/bulk")
	if bulkPath == nil || bulkPath.Put == nil {
		t.Fatal("missing PUT /query-disclosure-policies/bulk")
	}
	if bulkPath.Put.Security == nil || len(*bulkPath.Put.Security) != 1 {
		t.Fatal("PUT /query-disclosure-policies/bulk must require bearerAuth only")
	}
	for _, schemaName := range []string{"DisclosurePolicyBulkItem", "DisclosurePolicyBulkRequest", "DisclosurePolicyBulkResponse"} {
		if doc.Components.Schemas[schemaName] == nil {
			t.Fatalf("missing schema %s", schemaName)
		}
	}

	// 3. ChangeRequest enrichment + ChangeRequestCreateRequest.executionKind.
	crSchema := doc.Components.Schemas["ChangeRequest"].Value
	for _, field := range []string{"requesterEmail", "requesterDisplayName", "approverEmail", "approverDisplayName", "resourceName", "resourceDisplayName"} {
		if _, ok := crSchema.Properties[field]; !ok {
			t.Fatalf("ChangeRequest missing enrichment field %q", field)
		}
	}
	crCreate := doc.Components.Schemas["ChangeRequestCreateRequest"].Value
	if _, ok := crCreate.Properties["executionKind"]; !ok {
		t.Fatal("ChangeRequestCreateRequest missing executionKind")
	}

	// 4. Slow queries top includeSystem query parameter.
	topOp := doc.Paths.Find("/databases/{id}/slow-queries/top").Get
	foundIncludeSystem := false
	for _, p := range topOp.Parameters {
		if p != nil && p.Value != nil && p.Value.Name == "includeSystem" && p.Value.In == "query" {
			foundIncludeSystem = true
		}
	}
	if !foundIncludeSystem {
		t.Fatal("GET /databases/{id}/slow-queries/top missing includeSystem query parameter")
	}

	// 5. AuditEvent.actorEmail.
	auditSchema := doc.Components.Schemas["AuditEvent"].Value
	if _, ok := auditSchema.Properties["actorEmail"]; !ok {
		t.Fatal("AuditEvent missing actorEmail property")
	}
}
