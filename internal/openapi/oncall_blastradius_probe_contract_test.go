package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIWave2OncallBlastRadiusAndProbeConfigContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}

	// 1. On-call, escalation policy, and probe-config mutation routes MUST remain
	// operator-session-only (never accepting machineCredential).
	operatorOnly := []struct{ method, path string }{
		{"GET", "/oncall/schedules"},
		{"POST", "/oncall/schedules"},
		{"GET", "/oncall/schedules/{id}"},
		{"PATCH", "/oncall/schedules/{id}"},
		{"DELETE", "/oncall/schedules/{id}"},
		{"GET", "/oncall/schedules/{id}/current"},
		{"GET", "/oncall/schedules/{id}/timeline"},
		{"POST", "/oncall/schedules/{id}/overrides"},
		{"DELETE", "/oncall/schedules/{id}/overrides/{overrideId}"},
		{"GET", "/escalation-policies"},
		{"POST", "/escalation-policies"},
		{"GET", "/escalation-policies/{id}"},
		{"PATCH", "/escalation-policies/{id}"},
		{"DELETE", "/escalation-policies/{id}"},
		{"PUT", "/resources/{id}/probe-config"},
		{"DELETE", "/resources/{id}/probe-config"},
	}
	for _, r := range operatorOnly {
		op := operationAt(t, doc, r.path, r.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", r.method, r.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must not accept machineCredential", r.method, r.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", r.method, r.path)
		}
	}

	// 2. Blast-radius response contract: scope redaction & provenance fields.
	br := doc.Components.Schemas["BlastRadiusResponse"].Value
	for _, field := range []string{
		"rootResourceId", "depth", "highestTier", "impactedServices",
		"impactedTeams", "restrictedImpactedCount", "scopeTruncated",
		"truncated", "nodes", "edges",
	} {
		if br.Properties[field] == nil || !slices.Contains(br.Required, field) {
			t.Fatalf("BlastRadiusResponse.%s must be documented and required", field)
		}
	}
	brNode := doc.Components.Schemas["BlastRadiusNode"].Value
	if brNode.Properties["restricted"] == nil {
		t.Fatal("BlastRadiusNode must document restricted stub flag")
	}
	brEdge := doc.Components.Schemas["BlastRadiusEdge"].Value
	for _, field := range []string{"impactKind", "provenance", "recordedAt", "dependencyAgeSeconds"} {
		if brEdge.Properties[field] == nil || !slices.Contains(brEdge.Required, field) {
			t.Fatalf("BlastRadiusEdge.%s must be documented and required", field)
		}
	}

	// 3. ProbeConfig schemas must never accept arbitrary URL/host/header fields ([W2-P0-8]).
	upsert := doc.Components.Schemas["ResourceProbeConfigUpsertRequest"].Value
	for _, forbidden := range []string{"url", "host", "headers", "token", "auth", "repositoryUrl"} {
		if upsert.Properties[forbidden] != nil {
			t.Fatalf("ResourceProbeConfigUpsertRequest must never declare %q", forbidden)
		}
	}
	protoEnum := doc.Components.Schemas["ProbeProtocol"].Value.Enum
	if !slices.Equal(protoEnum, []any{"tcp", "http", "https", "dns", "tls"}) {
		t.Fatalf("ProbeProtocol enum = %v, want [tcp http https dns tls]", protoEnum)
	}
}
