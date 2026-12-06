// Package openapi_test verifies the embedded OpenAPI contract.
package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIActiveQueryContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}

	// Both active query routes must be operator-session-only (never machineCredential).
	for _, route := range []struct {
		path, method string
		statuses     []string
	}{
		{"/query-executions/active", "GET", []string{"200", "401", "403"}},
		{"/query-executions/active/{activeId}/kill", "POST", []string{"200", "400", "401", "403", "404"}},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", route.method, route.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must stay operator-session-only (must not document machineCredential)", route.method, route.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
		for _, status := range route.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing documented response %s", route.method, route.path, status)
			}
		}
	}

	killOp := operationAt(t, doc, "/query-executions/active/{activeId}/kill", "POST")
	if killOp.RequestBody == nil || killOp.RequestBody.Value == nil || killOp.RequestBody.Value.Required {
		t.Fatal("POST /query-executions/active/{activeId}/kill requestBody must be optional")
	}
	if got := killOp.RequestBody.Value.Content.Get("application/json").Schema.Ref; got != "#/components/schemas/KillActiveQueryRequest" {
		t.Fatalf("kill requestBody ref = %q, want KillActiveQueryRequest", got)
	}
	activeIDParam := findOperationParamSchema(t, doc, "/query-executions/active/{activeId}/kill", "post", "activeId")
	if activeIDParam.Pattern != `^aq_[0-9a-f]{32}$` {
		t.Fatalf("activeId pattern = %q, want ^aq_[0-9a-f]{32}$", activeIDParam.Pattern)
	}

	itemSchema := doc.Components.Schemas["ActiveQueryItem"].Value
	if itemSchema == nil {
		t.Fatal("ActiveQueryItem schema missing")
	}
	for _, required := range []string{
		"activeId", "targetResourceId", "targetDisplayName", "engine", "database", "schema",
		"actorType", "actorUserId", "actorEmail", "actorMachinePrincipalId",
		"actorMachinePrincipalName", "ownerUserId", "startedAt", "elapsedMs",
		"cancelRequested", "canKill",
	} {
		if itemSchema.Properties[required] == nil || !slices.Contains(itemSchema.Required, required) {
			t.Fatalf("ActiveQueryItem.%s must be present and required", required)
		}
	}
	for _, forbidden := range []string{"sql", "statement", "query", "statementPreview", "fullStatement", "rawSql"} {
		for prop := range itemSchema.Properties {
			if strings.EqualFold(prop, forbidden) {
				t.Fatalf("ActiveQueryItem must never expose raw SQL field %q", prop)
			}
		}
	}
	if !slices.Equal(itemSchema.Properties["actorType"].Value.Enum, []any{"operator", "machine"}) {
		t.Fatalf("ActiveQueryItem.actorType enum = %v", itemSchema.Properties["actorType"].Value.Enum)
	}

	killReq := doc.Components.Schemas["KillActiveQueryRequest"].Value
	if killReq == nil || killReq.Properties["reason"] == nil || killReq.Properties["reason"].Value.MaxLength == nil || *killReq.Properties["reason"].Value.MaxLength != 200 {
		t.Fatal("KillActiveQueryRequest.reason must document maxLength 200")
	}
	killResp := doc.Components.Schemas["KillActiveQueryResponse"].Value
	if killResp == nil {
		t.Fatal("KillActiveQueryResponse schema missing")
	}
	for _, required := range []string{"activeId", "status", "killedByUserId", "killedAt"} {
		if killResp.Properties[required] == nil || !slices.Contains(killResp.Required, required) {
			t.Fatalf("KillActiveQueryResponse.%s must be present and required", required)
		}
	}
	if !slices.Equal(killResp.Properties["status"].Value.Enum, []any{"cancel_requested"}) {
		t.Fatalf("KillActiveQueryResponse.status enum = %v", killResp.Properties["status"].Value.Enum)
	}
}
