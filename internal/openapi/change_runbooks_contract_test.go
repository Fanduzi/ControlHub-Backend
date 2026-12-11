package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV130ChangeGovernanceAndRunbooksContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}

	// Wave 1 preserves info.version at 1.2.0 until Wave 2 bumps the platform version to 1.3.0.
	if doc.Info == nil || doc.Info.Version != "1.2.0" {
		t.Fatalf("info.version = %q, want 1.2.0", doc.Info.Version)
	}

	requiredOps := []struct {
		method string
		path   string
	}{
		{"GET", "/governance-windows"},
		{"POST", "/governance-windows"},
		{"GET", "/governance-windows/{id}"},
		{"POST", "/governance-windows/{id}/cancel"},
		{"GET", "/changes"},
		{"POST", "/changes"},
		{"GET", "/changes/{id}"},
		{"PATCH", "/changes/{id}"},
		{"POST", "/changes/{id}/submit"},
		{"POST", "/changes/{id}/approve"},
		{"POST", "/changes/{id}/reject"},
		{"POST", "/changes/{id}/start"},
		{"POST", "/changes/{id}/complete"},
		{"POST", "/changes/{id}/cancel"},
		{"GET", "/admin/runbook-targets"},
		{"POST", "/admin/runbook-targets"},
		{"GET", "/admin/runbook-targets/{id}"},
		{"PATCH", "/admin/runbook-targets/{id}"},
		{"DELETE", "/admin/runbook-targets/{id}"},
		{"GET", "/runbooks"},
		{"POST", "/runbooks"},
		{"GET", "/runbooks/{id}"},
		{"POST", "/runbooks/{id}/versions"},
		{"POST", "/runbooks/{id}/publish"},
		{"POST", "/runbooks/{id}/archive"},
		{"POST", "/runbooks/{id}/dry-run"},
		{"POST", "/runbooks/{id}/executions"},
		{"GET", "/runbook-executions"},
		{"GET", "/runbook-executions/{id}"},
		{"POST", "/runbook-executions/{id}/approve"},
		{"POST", "/runbook-executions/{id}/reject"},
		{"POST", "/runbook-executions/{id}/execute"},
		{"POST", "/runbook-executions/{id}/cancel"},
	}
	for _, op := range requiredOps {
		item := doc.Paths.Value(op.path)
		if item == nil {
			t.Fatalf("openapi.yaml missing path %s", op.path)
		}
		if item.GetOperation(op.method) == nil {
			t.Fatalf("openapi.yaml missing operation %s %s", op.method, op.path)
		}
	}

	// RunbookTarget response schema MUST NEVER expose secrets and MUST enforce strict zero raw SSH.
	targetRef := doc.Components.Schemas["RunbookTarget"]
	if targetRef == nil || targetRef.Value == nil {
		t.Fatal("RunbookTarget schema missing")
	}
	for _, forbidden := range []string{"authSecret", "secretRef", "secretCiphertext", "secretKeyId"} {
		if _, exists := targetRef.Value.Properties[forbidden]; exists {
			t.Fatalf("RunbookTarget response schema must never expose %q", forbidden)
		}
	}
	ttProp := targetRef.Value.Properties["targetType"]
	if ttProp == nil || ttProp.Value == nil {
		t.Fatal("RunbookTarget.targetType missing")
	}
	gotTypes := make([]string, 0, len(ttProp.Value.Enum))
	for _, v := range ttProp.Value.Enum {
		s, _ := v.(string)
		if strings.Contains(strings.ToLower(s), "ssh") || strings.Contains(strings.ToLower(s), "shell") {
			t.Fatalf("RunbookTarget.targetType must never permit raw SSH/shell, got %q", s)
		}
		gotTypes = append(gotTypes, s)
	}
	slices.Sort(gotTypes)
	wantTypes := []string{"ci_pipeline", "k8s_api", "webhook"}
	if !slices.Equal(gotTypes, wantTypes) {
		t.Fatalf("RunbookTarget.targetType enum = %v, want %v", gotTypes, wantTypes)
	}

	// IncidentDetail must expose scoped suggestedRunbooks.
	incDetail := doc.Components.Schemas["IncidentDetail"]
	if incDetail == nil || incDetail.Value == nil {
		t.Fatal("IncidentDetail schema missing")
	}
	if _, ok := incDetail.Value.Properties["suggestedRunbooks"]; !ok {
		t.Fatal("IncidentDetail schema missing suggestedRunbooks property")
	}
}
