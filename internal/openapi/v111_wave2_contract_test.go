package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIContractV111Wave2SlowQueries(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi validation failed: %v", err)
	}

	requiredOps := []struct {
		method, path string
	}{
		{"GET", "/databases/{id}/slow-queries/top"},
		{"GET", "/databases/{id}/slow-queries/trends"},
		{"POST", "/databases/{id}/slow-queries/draft-index-change"},
	}
	for _, op := range requiredOps {
		item := doc.Paths.Value(op.path)
		if item == nil || item.GetOperation(op.method) == nil {
			t.Fatalf("OpenAPI missing %s %s", op.method, op.path)
		}
	}

	requiredSchemas := []string{
		"DBSlowQueryTopItem",
		"DBSlowQueryTopResponse",
		"DBSlowQueryTrendPoint",
		"DBSlowQueryTrendsResponse",
		"DBSlowQueryDraftIndexRequest",
		"DBSlowQueryDraftIndexResponse",
	}
	for _, name := range requiredSchemas {
		if _, ok := doc.Components.Schemas[name]; !ok {
			t.Fatalf("OpenAPI missing schema %s", name)
		}
	}

	// Verify GET /databases/{id}/slow-queries/top sortBy closed enum.
	topOp := doc.Paths.Value("/databases/{id}/slow-queries/top").Get
	var sortEnum []any
	for _, p := range topOp.Parameters {
		if p.Value != nil && p.Value.Name == "sortBy" && p.Value.Schema != nil && p.Value.Schema.Value != nil {
			sortEnum = p.Value.Schema.Value.Enum
		}
	}
	for _, want := range []any{"total_latency", "avg_latency", "count", "rows_examined", "full_scan"} {
		if !slices.Contains(sortEnum, want) {
			t.Fatalf("sortBy enum %v missing %v", sortEnum, want)
		}
	}

	// Verify closed riskTags enum on DBSlowQueryTopItem.
	itemSchema := doc.Components.Schemas["DBSlowQueryTopItem"].Value
	riskProp := itemSchema.Properties["riskTags"]
	if riskProp == nil || riskProp.Value == nil || riskProp.Value.Items == nil || riskProp.Value.Items.Value == nil {
		t.Fatal("DBSlowQueryTopItem.riskTags array schema missing")
	}
	riskEnum := riskProp.Value.Items.Value.Enum
	for _, tag := range []any{
		"full_table_scan",
		"temp_disk_table",
		"high_rows_examined",
		"high_avg_latency",
		"high_call_volume",
		"low_cache_hit_ratio",
		"high_cop_tasks",
	} {
		if !slices.Contains(riskEnum, tag) {
			t.Fatalf("DBSlowQueryTopItem.riskTags enum %v missing %v", riskEnum, tag)
		}
	}
}
