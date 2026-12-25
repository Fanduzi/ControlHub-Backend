package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV140Wave1SREMCPAndServiceSLOContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.24.0" {
		t.Fatalf("info.version = %q, want 1.24.0", doc.Info.Version)
	}

	// Verify strictly human-only operations never declare machineCredential or x-machine-scope.
	for _, route := range []struct {
		method, path string
		statuses     []string
	}{
		{"POST", "/incidents/{id}/postmortem-draft/promote", []string{"200", "400", "401", "403", "404", "409"}},
		{"POST", "/ops/slos", []string{"201", "400", "401", "403", "404", "409"}},
		{"PATCH", "/ops/slos/{id}", []string{"200", "400", "401", "403", "404"}},
		{"DELETE", "/ops/slos/{id}", []string{"204", "400", "401", "403", "404"}},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must remain strictly operator-session-only", route.method, route.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented status %s", route.method, route.path, status)
			}
		}
	}

	// Verify closed enums on ServiceSLOCreateRequest.
	createSLO := doc.Components.Schemas["ServiceSLOCreateRequest"].Value
	if got := createSLO.Properties["sliKind"].Value.Enum; !slices.Equal(got, []any{"probe_availability", "incident_availability", "incident_mttr", "change_failure_rate"}) {
		t.Fatalf("ServiceSLOCreateRequest.sliKind enum = %v", got)
	}
	if got := createSLO.Properties["windowDays"].Value.Enum; !slices.Equal(got, []any{float64(7), float64(30), float64(90)}) && !slices.Equal(got, []any{7, 30, 90}) {
		t.Fatalf("ServiceSLOCreateRequest.windowDays enum = %v", got)
	}

	// Verify OpenAPI 3.1 2-branch oneOf nullability on zero-denominator ServiceSLOEvaluation fields.
	evalSchema := doc.Components.Schemas["ServiceSLOEvaluation"].Value
	for _, field := range []string{
		"targetMet", "actualPercent", "actualSeconds", "p95Seconds",
		"attainmentPercent", "budgetRemainingPercent", "burnRate1h",
		"burnRate6h", "burnRateOverall", "downtimeSeconds", "observedWindowSeconds",
	} {
		prop := evalSchema.Properties[field]
		if prop == nil || prop.Value == nil || len(prop.Value.OneOf) != 2 {
			t.Fatalf("ServiceSLOEvaluation.%s must use 2-branch oneOf for OpenAPI 3.1 nullability", field)
		}
	}
	// budgetRemainingPercent may be negative on overspend; must not constrain minimum >= 0.
	for _, branch := range evalSchema.Properties["budgetRemainingPercent"].Value.OneOf {
		if branch.Value != nil && branch.Value.Min != nil {
			t.Fatalf("ServiceSLOEvaluation.budgetRemainingPercent must allow negative overspend, got min=%v", *branch.Value.Min)
		}
	}
}
