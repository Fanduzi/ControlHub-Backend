package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIContractV110Wave1SchemaDiffAndDiscovery(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi validation failed: %v", err)
	}

	requiredRoutes := []string{
		"/query/schema-diff",
		"/query/schema-diff/create-change",
		"/admin/query-disclosure-policies/discover",
		"/admin/query-disclosure-policies/apply-suggestions",
	}
	for _, path := range requiredRoutes {
		item := doc.Paths.Value(path)
		if item == nil || item.Post == nil {
			t.Fatalf("OpenAPI missing POST %s", path)
		}
	}

	requiredSchemas := []string{
		"SchemaDiffRequest",
		"SchemaDiffResponse",
		"SchemaDiffCreateChangeRequest",
		"SchemaDiffCreateChangeResponse",
		"DisclosureDiscoveryRequest",
		"DisclosureDiscoveryResponse",
		"DisclosureDiscoveryApplyRequest",
		"DisclosureDiscoveryApplyResponse",
	}
	for _, s := range requiredSchemas {
		if doc.Components.Schemas[s] == nil || doc.Components.Schemas[s].Value == nil {
			t.Fatalf("OpenAPI missing component schema %s", s)
		}
	}

	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) < 192 {
		t.Fatalf("ErrorResponse.error enum count = %d, want >= 192", len(errEnum))
	}
	for _, code := range []any{
		"disclosure_discovery_stale",
		"schema_diff_engine_mismatch",
		"schema_diff_stale",
		"schema_diff_statement_not_eligible",
		"schema_diff_truncated",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing v1.10.0 Wave 1 code %v", code)
		}
	}
}
