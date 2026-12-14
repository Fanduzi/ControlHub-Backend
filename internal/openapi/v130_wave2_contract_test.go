package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV130Wave2DiscoveryAndSREContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.10.0" {
		t.Fatalf("info.version = %q, want 1.10.0", doc.Info.Version)
	}

	// Admin vault rewrap endpoints must remain strictly operator-session-only (never machineCredential).
	for _, route := range []struct {
		method, path string
		statuses     []string
	}{
		{"POST", "/admin/runbook-targets/rewrap", []string{"200", "400", "401", "403"}},
		{"POST", "/admin/webhooks/rewrap", []string{"200", "400", "401", "403"}},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must stay operator-session-only", route.method, route.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}
	// Read-only SRE operational views admit operator sessions or personal ops:read credentials (v1.4.0).
	for _, route := range []struct {
		method, path string
		statuses     []string
	}{
		{"GET", "/ops/discovery-runs", []string{"200", "400", "401", "404"}},
		{"GET", "/ops/metrics/sre", []string{"200", "400", "401", "404"}},
		{"GET", "/ops/metrics/sre/trends", []string{"200", "400", "401", "404"}},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must require bearerAuth or personal machineCredential", route.method, route.path)
		}
		if op.Extensions["x-machine-scope"] != "ops:read" {
			t.Fatalf("%s %s x-machine-scope = %v, want ops:read", route.method, route.path, op.Extensions["x-machine-scope"])
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}

	// Verify closed window allowlist on /ops/metrics/sre and /ops/metrics/sre/trends.
	for _, path := range []string{"/ops/metrics/sre", "/ops/metrics/sre/trends"} {
		op := operationAt(t, doc, path, "GET")
		var foundWindow bool
		for _, p := range op.Parameters {
			if p.Value != nil && p.Value.Name == "window" {
				foundWindow = true
				if !slices.Equal(p.Value.Schema.Value.Enum, []any{"7d", "30d", "90d"}) {
					t.Fatalf("%s window enum = %v, want [7d 30d 90d]", path, p.Value.Schema.Value.Enum)
				}
			}
		}
		if !foundWindow {
			t.Fatalf("%s missing window query parameter", path)
		}
	}

	// Verify OpenAPI 3.1 2-branch oneOf nullability on zero-denominator KPI fields.
	for _, check := range []struct {
		schema string
		fields []string
	}{
		{"SREIncidentMetrics", []string{"mttaMedianSeconds", "mttaP95Seconds", "mttrMedianSeconds", "mttrP95Seconds", "p1p2PostmortemCompletionRate"}},
		{"SREChangeMetrics", []string{"changeFailureRate"}},
		{"SRERunbookMetrics", []string{"successRate"}},
		{"SREFleetMetrics", []string{"ciCompletenessRate"}},
		{"SRETrendPoint", []string{"mttrMedianSeconds"}},
		{"DiscoveryRun", []string{"machinePrincipalId", "environmentId", "environmentName", "collectorScanResult"}},
	} {
		s := doc.Components.Schemas[check.schema]
		if s == nil || s.Value == nil {
			t.Fatalf("missing component schema %s", check.schema)
		}
		for _, field := range check.fields {
			prop := s.Value.Properties[field]
			if prop == nil || prop.Value == nil || len(prop.Value.OneOf) != 2 {
				t.Fatalf("%s.%s must use 2-branch oneOf for OpenAPI 3.1 nullability", check.schema, field)
			}
		}
	}

	// Verify SREFleetMetrics.ciCompletenessRate documents its operational completeness formula.
	fleetSchema := doc.Components.Schemas["SREFleetMetrics"]
	ciRateProp := fleetSchema.Value.Properties["ciCompletenessRate"]
	if ciRateProp == nil || ciRateProp.Value == nil || ciRateProp.Value.Description == "" {
		t.Fatal("SREFleetMetrics.ciCompletenessRate must document its completeness formula")
	}
}
