package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV150Wave1KMSAndComplianceContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.12.0" {
		t.Fatalf("info.version = %v, want 1.12.0", doc.Info)
	}

	// 1. All 6 new fresh global admin routes must be documented with 401/403 and non-public security.
	routes := []struct {
		method, path string
		statuses     []string
	}{
		{"GET", "/admin/security/kms-status", []string{"200", "401", "403"}},
		{"POST", "/admin/security/kms-test", []string{"200", "400", "401", "403", "503"}},
		{"POST", "/admin/security/vault/rewrap", []string{"200", "400", "401", "403"}},
		{"GET", "/admin/compliance/posture", []string{"200", "400", "401", "403"}},
		{"GET", "/admin/compliance/evidence-packs", []string{"200", "400", "401", "403"}},
		{"POST", "/admin/compliance/evidence-packs", []string{"200", "400", "401", "403", "413"}},
	}
	for _, rt := range routes {
		pi := doc.Paths.Value(rt.path)
		if pi == nil {
			t.Fatalf("missing OpenAPI path %s", rt.path)
		}
		var op *openapi3.Operation
		if rt.method == "GET" {
			op = pi.Get
		} else {
			op = pi.Post
		}
		if op == nil {
			t.Fatalf("missing %s %s operation", rt.method, rt.path)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing status %s", rt.method, rt.path, status)
			}
		}
	}

	// 2. POST /admin/compliance/evidence-packs must return application/zip with SHA-256 integrity headers.
	exp200 := doc.Paths.Value("/admin/compliance/evidence-packs").Post.Responses.Value("200").Value
	if exp200.Content["application/zip"] == nil {
		t.Fatal("POST /admin/compliance/evidence-packs 200 must declare application/zip content")
	}
	for _, hdr := range []string{
		"X-ControlHub-Evidence-Export-Key",
		"X-ControlHub-Evidence-Archive-SHA256",
		"X-ControlHub-Evidence-Manifest-SHA256",
	} {
		if exp200.Headers[hdr] == nil {
			t.Fatalf("POST /admin/compliance/evidence-packs 200 missing header %s", hdr)
		}
	}

	// 3. KMSStatusResponse must NEVER expose secret fields or raw endpoint URLs.
	kmsStatus := doc.Components.Schemas["KMSStatusResponse"].Value
	for _, forbidden := range []string{"token", "vaultToken", "secretAccessKey", "accessKeyId", "endpoint", "vaultAddr", "rawKey"} {
		if kmsStatus.Properties[forbidden] != nil {
			t.Fatalf("KMSStatusResponse must not expose sensitive field %q", forbidden)
		}
	}

	// 4. CompliancePostureSummary must NOT fabricate score or percentage fields.
	summary := doc.Components.Schemas["CompliancePostureSummary"].Value
	for _, forbidden := range []string{"score", "percentage", "complianceRate", "grade"} {
		if summary.Properties[forbidden] != nil {
			t.Fatalf("CompliancePostureSummary must not expose fabricated score field %q", forbidden)
		}
	}

	// 5. ComplianceControlResult.status must include insufficient_data.
	ctrlStatus := doc.Components.Schemas["ComplianceControlResult"].Value.Properties["status"].Value.Enum
	for _, want := range []any{"pass", "warn", "fail", "insufficient_data"} {
		if !slices.Contains(ctrlStatus, want) {
			t.Fatalf("ComplianceControlResult.status enum = %v, missing %v", ctrlStatus, want)
		}
	}

	// 6. Controlled error enum must include compliance_export_too_large and kms_unavailable.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	for _, code := range []any{"compliance_export_too_large", "kms_unavailable"} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing %v", code)
		}
	}
}
