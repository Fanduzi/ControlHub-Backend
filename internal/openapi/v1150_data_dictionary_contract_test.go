package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1150DataDictionaryContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.18.0" {
		t.Fatalf("info.version = %v, want 1.18.0", doc.Info)
	}

	// Verify all 8 Data Dictionary routes are strictly human-operator-session-only.
	routes := []struct {
		path   string
		method string
	}{
		{"/schema-catalog/search", "GET"},
		{"/schema-catalog/notes", "GET"},
		{"/schema-catalog/notes", "PUT"},
		{"/schema-catalog/notes/{id}", "DELETE"},
		{"/me/favorite-tables", "GET"},
		{"/me/favorite-tables", "PUT"},
		{"/me/favorite-tables", "DELETE"},
		{"/query-targets/{id}/er-graph", "GET"},
	}
	for _, rt := range routes {
		pi := doc.Paths.Find(rt.path)
		if pi == nil {
			t.Fatalf("missing OpenAPI path %s", rt.path)
		}
		op := pi.GetOperation(rt.method)
		if op == nil {
			t.Fatalf("missing OpenAPI operation %s %s", rt.method, rt.path)
		}
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s %s must require strictly single bearerAuth security scheme", rt.method, rt.path)
		}
		if _, ok := (*op.Security)[0]["bearerAuth"]; !ok {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", rt.method, rt.path)
		}
		if op.Responses.Value("401") == nil || op.Responses.Value("403") == nil {
			t.Fatalf("%s %s must document 401 and 403", rt.method, rt.path)
		}
	}

	// Verify SchemaCatalogMatch preserves legacy engine enum and additive optional fields.
	matchSchema := doc.Components.Schemas["SchemaCatalogMatch"].Value
	if matchSchema == nil {
		t.Fatal("missing SchemaCatalogMatch schema")
	}
	engineProp := matchSchema.Properties["engine"]
	if engineProp == nil || engineProp.Value == nil || !slices.Equal(engineProp.Value.Enum, []any{"mysql", "tidb", "postgresql"}) {
		t.Fatalf("SchemaCatalogMatch.engine enum = %#v, want [mysql tidb postgresql]", engineProp)
	}
	for _, field := range []string{"comment", "businessNote", "tags", "isFavorite"} {
		if matchSchema.Properties[field] == nil {
			t.Fatalf("SchemaCatalogMatch.%s missing", field)
		}
		if slices.Contains(matchSchema.Required, field) {
			t.Fatalf("SchemaCatalogMatch.%s must remain optional for backward compatibility", field)
		}
	}

	// Verify ERGraphEdge.relationType closed enum.
	edgeSchema := doc.Components.Schemas["ERGraphEdge"].Value
	if edgeSchema == nil {
		t.Fatal("missing ERGraphEdge schema")
	}
	relProp := edgeSchema.Properties["relationType"]
	if relProp == nil || relProp.Value == nil || !slices.Equal(relProp.Value.Enum, []any{"foreign_key", "inferred"}) {
		t.Fatalf("ERGraphEdge.relationType enum = %#v, want [foreign_key inferred]", relProp)
	}

	// Verify zero new controlled error codes (214 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 214 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 214", len(errEnum))
	}
}
