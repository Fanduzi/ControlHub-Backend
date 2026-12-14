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

	// P2 #10: SchemaDiffCreateChangeRequest oneOf enforces mutual exclusion between
	// selectedStatementOrdinal and selectedCombinedTable across all four shapes.
	createSchema := doc.Components.Schemas["SchemaDiffCreateChangeRequest"].Value
	basePayload := func() map[string]any {
		return map[string]any{
			"sourceTargetId":     float64(1),
			"sourceDatabase":     "src_db",
			"targetTargetId":     float64(2),
			"targetDatabase":     "dst_db",
			"expectedDiffSha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		}
	}
	// Neither selector -> reject
	if err := createSchema.VisitJSON(basePayload()); err == nil {
		t.Fatal("SchemaDiffCreateChangeRequest must reject payload with neither selector")
	}
	// Ordinal only -> accept
	ordOnly := basePayload()
	ordOnly["selectedStatementOrdinal"] = float64(1)
	if err := createSchema.VisitJSON(ordOnly); err != nil {
		t.Fatalf("SchemaDiffCreateChangeRequest must accept selectedStatementOrdinal only: %v", err)
	}
	// Combined table only -> accept
	combOnly := basePayload()
	combOnly["selectedCombinedTable"] = "orders"
	if err := createSchema.VisitJSON(combOnly); err != nil {
		t.Fatalf("SchemaDiffCreateChangeRequest must accept selectedCombinedTable only: %v", err)
	}
	// Both selectors -> reject
	both := basePayload()
	both["selectedStatementOrdinal"] = float64(1)
	both["selectedCombinedTable"] = "orders"
	if err := createSchema.VisitJSON(both); err == nil {
		t.Fatal("SchemaDiffCreateChangeRequest must reject payload with both selectors")
	}
}
