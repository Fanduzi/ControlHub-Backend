package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIWorkbookEnginesContractAndVersion(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.10.1" {
		t.Fatalf("info.version = %q, want 1.10.1", doc.Info.Version)
	}

	op := operationAt(t, doc, "/ops/workbook-engines", "GET")
	if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
		t.Fatal("GET /ops/workbook-engines must require bearerAuth")
	}
	if hasSecurity(*op.Security, "machineCredential") {
		t.Fatal("GET /ops/workbook-engines must remain operator-session-only (no machineCredential)")
	}
	if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
		t.Fatal("GET /ops/workbook-engines must not declare x-machine-scope")
	}
	for _, status := range []string{"200", "401", "403"} {
		if op.Responses.Value(status) == nil {
			t.Fatalf("GET /ops/workbook-engines missing documented response %s", status)
		}
	}

	respSchema := doc.Components.Schemas["WorkbookEnginesResponse"]
	if respSchema == nil || respSchema.Value == nil || !slices.Contains(respSchema.Value.Required, "engines") {
		t.Fatal("WorkbookEnginesResponse schema missing required engines field")
	}
	diagSchema := doc.Components.Schemas["WorkbookEngineDiagnostic"]
	if diagSchema == nil || diagSchema.Value == nil {
		t.Fatal("WorkbookEngineDiagnostic schema missing")
	}
	for _, reqField := range []string{"engine", "mode", "invalidFileCount", "configuredTargets"} {
		if !slices.Contains(diagSchema.Value.Required, reqField) {
			t.Fatalf("WorkbookEngineDiagnostic missing required field %s", reqField)
		}
	}
	if got := diagSchema.Value.Properties["engine"].Value.Enum; !slices.Equal(got, []any{"redis", "mongodb", "clickhouse"}) {
		t.Fatalf("engine enum = %v, want [redis mongodb clickhouse]", got)
	}
	if got := diagSchema.Value.Properties["mode"].Value.Enum; !slices.Equal(got, []any{"disabled", "single", "multi"}) {
		t.Fatalf("mode enum = %v, want [disabled single multi]", got)
	}

	targetSchema := doc.Components.Schemas["WorkbookEngineTargetSummary"]
	if targetSchema == nil || targetSchema.Value == nil {
		t.Fatal("WorkbookEngineTargetSummary schema missing")
	}
	for _, reqField := range []string{"targetId", "environment", "credentialRef", "capabilities"} {
		if !slices.Contains(targetSchema.Value.Required, reqField) {
			t.Fatalf("WorkbookEngineTargetSummary missing required field %s", reqField)
		}
	}
	for _, forbidden := range []string{"path", "file", "filename", "caPem", "password", "dsn", "secret", "address"} {
		if _, leaked := targetSchema.Value.Properties[forbidden]; leaked {
			t.Fatalf("WorkbookEngineTargetSummary must never declare sensitive property %q", forbidden)
		}
	}

	// Admin DB-managed workbook engine config routes must remain operator-session-only.
	for _, route := range []struct {
		path     string
		method   string
		statuses []string
	}{
		{"/admin/workbook-engines", "GET", []string{"200", "401", "403"}},
		{"/admin/workbook-engines/{resourceId}", "GET", []string{"200", "400", "401", "403", "404"}},
		{"/admin/workbook-engines/{resourceId}", "PUT", []string{"200", "400", "401", "403", "404", "409"}},
		{"/admin/workbook-engines/{resourceId}", "DELETE", []string{"204", "400", "401", "403", "404"}},
	} {
		pathItem := doc.Paths.Value(route.path)
		if pathItem == nil {
			t.Fatalf("path %s missing", route.path)
		}
		var adminOp *openapi3.Operation
		switch route.method {
		case "GET":
			adminOp = pathItem.Get
		case "PUT":
			adminOp = pathItem.Put
		case "DELETE":
			adminOp = pathItem.Delete
		}
		if adminOp == nil {
			t.Fatalf("operation %s %s missing", route.method, route.path)
		}
		if adminOp.Security == nil || !hasSecurity(*adminOp.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if hasSecurity(*adminOp.Security, "machineCredential") {
			t.Fatalf("%s %s must remain operator-session-only (no machineCredential)", route.method, route.path)
		}
		if _, hasScope := adminOp.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
		for _, status := range route.statuses {
			if adminOp.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}

	cfgSummary := doc.Components.Schemas["WorkbookEngineConfigSummary"]
	if cfgSummary == nil || cfgSummary.Value == nil {
		t.Fatal("WorkbookEngineConfigSummary schema missing")
	}
	for _, reqField := range []string{"resourceId", "resourceName", "environmentSlug", "engine", "credentialRef", "environmentPolicy", "enabled", "version", "secretSource", "config", "updatedByUserId", "createdAt", "updatedAt"} {
		if cfgSummary.Value.Properties[reqField] == nil || !slices.Contains(cfgSummary.Value.Required, reqField) {
			t.Fatalf("WorkbookEngineConfigSummary.%s must be required", reqField)
		}
	}
	for _, forbidden := range []string{"dsn", "password", "ciphertext", "secret"} {
		if cfgSummary.Value.Properties[forbidden] != nil {
			t.Fatalf("WorkbookEngineConfigSummary must never declare secret property %q", forbidden)
		}
	}
	if got := cfgSummary.Value.Properties["secretSource"].Value.Enum; !slices.Equal(got, []any{"managed", "env", "unconfigured"}) {
		t.Fatalf("WorkbookEngineConfigSummary.secretSource enum = %v", got)
	}
}
