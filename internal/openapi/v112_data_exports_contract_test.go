package openapi

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestV112DataExportsOpenAPIContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.20.1" {
		t.Fatalf("info.version = %v, want 1.20.1", doc.Info)
	}

	requiredPaths := map[string][]string{
		"/data-exports":               {"GET", "POST"},
		"/data-exports/{id}":          {"GET"},
		"/data-exports/{id}/approve":  {"POST"},
		"/data-exports/{id}/reject":   {"POST"},
		"/data-exports/{id}/cancel":   {"POST"},
		"/data-exports/{id}/revoke":   {"POST"},
		"/data-exports/{id}/download": {"GET"},
	}
	for path, methods := range requiredPaths {
		item := doc.Paths.Find(path)
		if item == nil {
			t.Fatalf("missing path %s", path)
		}
		for _, m := range methods {
			op := item.GetOperation(m)
			if op == nil {
				t.Fatalf("missing %s %s", m, path)
			}
			if op.Security == nil || len(*op.Security) != 1 {
				t.Fatalf("%s %s must require bearerAuth only", m, path)
			}
			if _, ok := (*op.Security)[0]["bearerAuth"]; !ok {
				t.Fatalf("%s %s must require bearerAuth", m, path)
			}
		}
	}

	// Verify download declares application/zip binary payload.
	dl := doc.Paths.Find("/data-exports/{id}/download").Get
	resp200 := dl.Responses.Status(200)
	if resp200 == nil || resp200.Value == nil || resp200.Value.Content.Get("application/zip") == nil {
		t.Fatalf("GET /data-exports/{id}/download must declare application/zip 200 response")
	}

	// Verify all 5 new v1.12.1 controlled error codes exist and total count is 211.
	errSchema := doc.Components.Schemas["ErrorResponse"]
	if errSchema == nil || errSchema.Value == nil {
		t.Fatalf("missing ErrorResponse schema")
	}
	codeProp := errSchema.Value.Properties["error"].Value
	codes := make([]string, 0, len(codeProp.Enum))
	for _, v := range codeProp.Enum {
		if s, ok := v.(string); ok {
			codes = append(codes, s)
		}
	}
	if len(codes) != 214 {
		t.Fatalf("ErrorResponse.error.code enum count = %d, want 214", len(codes))
	}
	for _, want := range []string{
		"data_export_not_found",
		"data_export_conflict",
		"data_export_self_approval_forbidden",
		"data_export_step_up_required",
		"data_export_too_large",
	} {
		if !slices.Contains(codes, want) {
			t.Fatalf("ErrorResponse.error.code missing %q", want)
		}
	}
}
