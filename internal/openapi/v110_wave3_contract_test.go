package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIContractV110Wave3AgentMCP(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi validation failed: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.9.0" {
		t.Fatalf("info.version = %v, want 1.9.0 until Wave 4", doc.Info)
	}

	// 1. New Wave 3 endpoints must exist with bearerAuth + machineCredential + 429 Retry-After + 502.
	for _, rt := range []struct {
		path, method, scope string
	}{
		{"/mcp/capabilities", "GET", "any_personal_scope"},
		{"/changes/sql-draft", "POST", "sql_change:draft"},
		{"/query/disclosure-explain", "GET", "governed-select|query_access:request"},
	} {
		op := operationAt(t, doc, rt.path, rt.method)
		if op == nil {
			t.Fatalf("missing %s %s", rt.method, rt.path)
		}
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must declare bearerAuth and machineCredential", rt.method, rt.path)
		}
		if op.Extensions["x-machine-scope"] != rt.scope {
			t.Fatalf("%s %s x-machine-scope = %v, want %q", rt.method, rt.path, op.Extensions["x-machine-scope"], rt.scope)
		}
		if resp429 := op.Responses.Value("429"); resp429 == nil || resp429.Value == nil || resp429.Value.Headers["Retry-After"] == nil {
			t.Fatalf("%s %s must document 429 with Retry-After", rt.method, rt.path)
		}
		if op.Responses.Value("502") == nil {
			t.Fatalf("%s %s must document 502", rt.method, rt.path)
		}
	}

	// 2. Scope maxItems bumped to 9 on MachineCredential and PersonalMachinePrincipalCreateRequest.
	for _, schemaName := range []string{"MachineCredential", "PersonalMachinePrincipalCreateRequest"} {
		prop := doc.Components.Schemas[schemaName].Value.Properties["scopes"].Value
		if prop.MaxItems == nil || *prop.MaxItems != 9 {
			t.Fatalf("%s.scopes.maxItems = %v, want 9", schemaName, prop.MaxItems)
		}
	}

	// 3. Optional nullable actorMachinePrincipalId on ChangeRequest, ChangeSQLPrecheck, QueryAccessRequest.
	for _, schemaName := range []string{"ChangeRequest", "ChangeSQLPrecheck", "QueryAccessRequest"} {
		s := doc.Components.Schemas[schemaName].Value
		prop := s.Properties["actorMachinePrincipalId"]
		if prop == nil || prop.Value == nil || len(prop.Value.OneOf) != 2 {
			t.Fatalf("%s.actorMachinePrincipalId must be a 2-branch nullable oneOf", schemaName)
		}
		if slices.Contains(s.Required, "actorMachinePrincipalId") {
			t.Fatalf("%s.actorMachinePrincipalId must remain optional", schemaName)
		}
	}

	// 4. SchemaDiffResponse exposes optional visibilityFiltered.
	diffResp := doc.Components.Schemas["SchemaDiffResponse"].Value
	if diffResp.Properties["visibilityFiltered"] == nil || slices.Contains(diffResp.Required, "visibilityFiltered") {
		t.Fatal("SchemaDiffResponse.visibilityFiltered must be present and optional")
	}

	// 5. All 7 new component schemas exist.
	for _, name := range []string{
		"MCPCapabilityItem",
		"MCPHardDeniedItem",
		"MCPCapabilitiesResponse",
		"ChangeSQLDraftCreateRequest",
		"ChangeSQLDraftCreateResponse",
		"DisclosureExplainColumn",
		"DisclosureExplainResponse",
	} {
		if doc.Components.Schemas[name] == nil || doc.Components.Schemas[name].Value == nil {
			t.Fatalf("missing component schema %s", name)
		}
	}

	// 6. ChangeSQLDraftCreateRequest maxLength aligns with Go model limits (240 / 8000 / 4000) & SchemaDiffRequest exposes tablePrefix.
	draftReq := doc.Components.Schemas["ChangeSQLDraftCreateRequest"].Value
	for field, wantMax := range map[string]uint64{"title": 240, "description": 8000, "rollbackPlan": 4000} {
		prop := draftReq.Properties[field].Value
		if prop == nil || prop.MaxLength == nil || *prop.MaxLength != wantMax {
			t.Fatalf("ChangeSQLDraftCreateRequest.%s.maxLength = %v, want %d", field, prop.MaxLength, wantMax)
		}
	}
	diffReq := doc.Components.Schemas["SchemaDiffRequest"].Value
	if tp := diffReq.Properties["tablePrefix"]; tp == nil || tp.Value == nil || tp.Value.MaxLength == nil || *tp.Value.MaxLength != 128 {
		t.Fatalf("SchemaDiffRequest.tablePrefix must be documented with maxLength=128")
	}
}
