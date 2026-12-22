package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1180IMDigestAndPIIDiscoveryContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi validation failed: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.20.1" {
		t.Fatalf("info.version = %v, want 1.20.1", doc.Info)
	}

	// 1. GET /ops/db-health-digest/preview must exist and be strictly operator-session-only.
	previewOp := operationAt(t, doc, "/ops/db-health-digest/preview", "GET")
	if previewOp.Security == nil || len(*previewOp.Security) != 1 {
		t.Fatalf("GET /ops/db-health-digest/preview must declare single bearerAuth requirement, got %#v", previewOp.Security)
	}
	reqSec := (*previewOp.Security)[0]
	if _, ok := reqSec["bearerAuth"]; !ok {
		t.Fatal("GET /ops/db-health-digest/preview must require bearerAuth")
	}
	if _, hasMachine := reqSec["machineCredential"]; hasMachine {
		t.Fatal("GET /ops/db-health-digest/preview must NOT admit machineCredential")
	}
	for _, code := range []string{"200", "400", "401", "403"} {
		if previewOp.Responses.Value(code) == nil {
			t.Fatalf("GET /ops/db-health-digest/preview missing response %s", code)
		}
	}

	// 1b. POST /admin/webhooks/{id}/test exposes optional eventType preview body.
	testWebhookOp := operationAt(t, doc, "/admin/webhooks/{id}/test", "POST")
	if testWebhookOp.RequestBody == nil || testWebhookOp.RequestBody.Value == nil || testWebhookOp.RequestBody.Value.Required {
		t.Fatal("POST /admin/webhooks/{id}/test must document an optional requestBody")
	}
	testReqSchema := doc.Components.Schemas["GovernanceWebhookTestRequest"].Value
	if testReqSchema == nil || testReqSchema.Properties["eventType"] == nil {
		t.Fatal("missing GovernanceWebhookTestRequest.eventType schema")
	}
	wantTestEvents := []any{"webhook.test", "data_export.submitted", "db.health_digest"}
	if got := testReqSchema.Properties["eventType"].Value.Enum; !slices.Equal(got, wantTestEvents) {
		t.Fatalf("GovernanceWebhookTestRequest.eventType enum = %#v, want %#v", got, wantTestEvents)
	}

	// 2. ScheduledJobKind enum includes db_health_digest (6 closed kinds).
	jobKinds := doc.Components.Schemas["ScheduledJobKind"].Value.Enum
	wantKinds := []any{
		"active_health_probe",
		"tls_cert_scan",
		"expiry_radar_sweep",
		"runbook_dry_run",
		"db_diagnostics_sweep",
		"db_health_digest",
	}
	if !slices.Equal(jobKinds, wantKinds) {
		t.Fatalf("ScheduledJobKind enum = %#v, want %#v", jobKinds, wantKinds)
	}

	// 3. DBHealthDigestSummary schema contains all required top-level fields.
	digestSchema := doc.Components.Schemas["DBHealthDigestSummary"].Value
	if digestSchema == nil {
		t.Fatal("missing DBHealthDigestSummary schema")
	}
	for _, field := range []string{
		"generatedAt",
		"lookbackHours",
		"fleetHealth",
		"topDegradedTargets",
		"topSlowQueries",
		"pendingApprovals",
		"openIncidentsCount",
		"markdownPreview",
	} {
		if digestSchema.Properties[field] == nil || !slices.Contains(digestSchema.Required, field) {
			t.Fatalf("DBHealthDigestSummary.%s must exist and be required", field)
		}
	}

	// 4. DisclosureDiscoveryItem includes additive matchSource, businessNote, and tags.
	itemSchema := doc.Components.Schemas["DisclosureDiscoveryItem"].Value
	for _, field := range []string{"matchSource", "businessNote", "tags"} {
		if itemSchema.Properties[field] == nil {
			t.Fatalf("DisclosureDiscoveryItem missing optional field %s", field)
		}
		if slices.Contains(itemSchema.Required, field) {
			t.Fatalf("DisclosureDiscoveryItem.%s must remain optional", field)
		}
	}
	wantSources := []any{"column_name", "column_comment", "business_note", "tag"}
	if got := itemSchema.Properties["matchSource"].Value.Enum; !slices.Equal(got, wantSources) {
		t.Fatalf("DisclosureDiscoveryItem.matchSource enum = %#v, want %#v", got, wantSources)
	}

	// 5. DisclosureDiscoveryApplyItem allows optional policyId (for unconfigured_blocked masking)
	//    and supports [tighten_to_masked, mask, delete_policy].
	applyItem := doc.Components.Schemas["DisclosureDiscoveryApplyItem"].Value
	if slices.Contains(applyItem.Required, "policyId") {
		t.Fatal("DisclosureDiscoveryApplyItem.policyId must be optional to allow masking unconfigured_blocked columns")
	}
	wantActions := []any{"tighten_to_masked", "mask", "delete_policy"}
	if got := applyItem.Properties["action"].Value.Enum; !slices.Equal(got, wantActions) {
		t.Fatalf("DisclosureDiscoveryApplyItem.action enum = %#v, want %#v", got, wantActions)
	}

	// 6. DisclosureDiscoveryApplyResponse includes optional createdMaskedCount.
	applyResp := doc.Components.Schemas["DisclosureDiscoveryApplyResponse"].Value
	if applyResp.Properties["createdMaskedCount"] == nil {
		t.Fatal("DisclosureDiscoveryApplyResponse missing optional createdMaskedCount")
	}

	// 7. Zero new controlled error codes (214 total preserved).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 214 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 214", len(errEnum))
	}
}
