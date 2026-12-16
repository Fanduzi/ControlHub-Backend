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
	if doc.Info == nil || doc.Info.Version != "1.11.0" {
		t.Fatalf("info.version = %v, want 1.11.0", doc.Info)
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
		sec := item.GetOperation(op.method).Security
		if sec == nil || len(*sec) != 1 {
			t.Fatalf("%s %s must require operator bearerAuth only", op.method, op.path)
		}
		if _, ok := (*sec)[0]["bearerAuth"]; !ok {
			t.Fatalf("%s %s security = %+v, want bearerAuth", op.method, op.path, *sec)
		}
	}

	draftOp := doc.Paths.Value("/databases/{id}/slow-queries/draft-index-change").Post
	for _, code := range []string{"201", "400", "401", "403", "404", "413"} {
		if draftOp.Responses.Value(code) == nil {
			t.Fatalf("POST /databases/{id}/slow-queries/draft-index-change missing response %s", code)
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

	// Verify GET /databases/{id}/slow-queries/top sortBy exact closed enum.
	topOp := doc.Paths.Value("/databases/{id}/slow-queries/top").Get
	var sortEnum []any
	for _, p := range topOp.Parameters {
		if p.Value != nil && p.Value.Name == "sortBy" && p.Value.Schema != nil && p.Value.Schema.Value != nil {
			sortEnum = p.Value.Schema.Value.Enum
		}
	}
	wantSorts := []any{"total_latency", "avg_latency", "count", "rows_examined", "full_scan"}
	if len(sortEnum) != len(wantSorts) {
		t.Fatalf("sortBy enum count = %d, want %d (%v)", len(sortEnum), len(wantSorts), sortEnum)
	}
	for _, want := range wantSorts {
		if !slices.Contains(sortEnum, want) {
			t.Fatalf("sortBy enum %v missing %v", sortEnum, want)
		}
	}

	// Verify exact closed riskTags enum on DBSlowQueryTopItem.
	itemSchema := doc.Components.Schemas["DBSlowQueryTopItem"].Value
	riskProp := itemSchema.Properties["riskTags"]
	if riskProp == nil || riskProp.Value == nil || riskProp.Value.Items == nil || riskProp.Value.Items.Value == nil {
		t.Fatal("DBSlowQueryTopItem.riskTags array schema missing")
	}
	riskEnum := riskProp.Value.Items.Value.Enum
	wantTags := []any{
		"full_table_scan",
		"temp_disk_table",
		"high_rows_examined",
		"high_avg_latency",
		"high_call_volume",
		"low_cache_hit_ratio",
		"high_cop_tasks",
	}
	if len(riskEnum) != len(wantTags) {
		t.Fatalf("riskTags enum count = %d, want %d (%v)", len(riskEnum), len(wantTags), riskEnum)
	}
	for _, tag := range wantTags {
		if !slices.Contains(riskEnum, tag) {
			t.Fatalf("DBSlowQueryTopItem.riskTags enum %v missing %v", riskEnum, tag)
		}
	}
}
