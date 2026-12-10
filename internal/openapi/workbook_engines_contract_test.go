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
	if doc.Info == nil || doc.Info.Version != "0.9.0" {
		t.Fatalf("info.version = %q, want 0.9.0", doc.Info.Version)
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
}
