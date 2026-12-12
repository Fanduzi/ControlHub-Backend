package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV160Wave1SchedulerAndExpiryRadarContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.5.1" {
		t.Fatalf("info.version = %v, want 1.5.1 during Wave 1 (Wave 2 bumps atomically to 1.6.0)", doc.Info)
	}

	// Verify all 8 Wave 1 routes exist and stay strictly operator-session-only (bearerAuth only).
	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/ops/schedules", "GET"},
		{"/ops/schedules", "POST"},
		{"/ops/schedules/{id}", "GET"},
		{"/ops/schedules/{id}", "PATCH"},
		{"/ops/schedules/{id}", "DELETE"},
		{"/ops/schedules/{id}/runs", "GET"},
		{"/ops/schedules/{id}/trigger", "POST"},
		{"/ops/expiry-radar", "GET"},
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

	// Verify targetHost on ResourceProbeConfig and ResourceProbeConfigUpsertRequest.
	for _, schemaName := range []string{"ResourceProbeConfig", "ResourceProbeConfigUpsertRequest"} {
		ref := doc.Components.Schemas[schemaName]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing schema %s", schemaName)
		}
		if _, ok := ref.Value.Properties["targetHost"]; !ok {
			t.Fatalf("%s missing targetHost property", schemaName)
		}
	}

	// Verify closed job kinds on ScheduledJobKind.
	jobKindSchema := doc.Components.Schemas["ScheduledJobKind"]
	if jobKindSchema == nil || jobKindSchema.Value == nil {
		t.Fatal("missing ScheduledJobKind schema")
	}
	var gotKinds []string
	for _, v := range jobKindSchema.Value.Enum {
		if s, ok := v.(string); ok {
			gotKinds = append(gotKinds, s)
		}
	}
	wantKinds := []string{"active_health_probe", "tls_cert_scan", "expiry_radar_sweep", "runbook_dry_run"}
	if !slices.Equal(gotKinds, wantKinds) {
		t.Fatalf("ScheduledJobKind enum = %v, want %v", gotKinds, wantKinds)
	}

	// Verify non-secret ExpiryRadarCredentialMetadata never exposes lookupId, secretHash, or plaintext tokens.
	credMeta := doc.Components.Schemas["ExpiryRadarCredentialMetadata"]
	if credMeta == nil || credMeta.Value == nil {
		t.Fatal("missing ExpiryRadarCredentialMetadata schema")
	}
	for _, forbidden := range []string{"lookupId", "secretHash", "secret", "token", "ownerEmail", "email"} {
		if _, exists := credMeta.Value.Properties[forbidden]; exists {
			t.Fatalf("ExpiryRadarCredentialMetadata must NEVER expose %q", forbidden)
		}
	}

	// Verify non-secret ScheduledJob never exposes leaseToken or leaseOwner.
	jobSchema := doc.Components.Schemas["ScheduledJob"]
	if jobSchema == nil || jobSchema.Value == nil {
		t.Fatal("missing ScheduledJob schema")
	}
	for _, forbidden := range []string{"leaseToken", "leaseOwner", "leaseExpiresAt"} {
		if _, exists := jobSchema.Value.Properties[forbidden]; exists {
			t.Fatalf("ScheduledJob must NEVER expose internal fencing field %q", forbidden)
		}
	}

	// Verify all 3 Wave 1 controlled error codes exist in ErrorResponse.error enum.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	for _, code := range []any{"scheduled_job_already_running", "scheduled_job_conflict", "scheduled_job_not_found"} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing %v", code)
		}
	}
}
