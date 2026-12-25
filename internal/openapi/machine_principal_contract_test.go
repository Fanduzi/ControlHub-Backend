// Package openapi_test verifies the embedded OpenAPI contract.
package openapi_test

import (
	"fmt"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIMachineCredentialContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}

	scheme := doc.Components.SecuritySchemes["machineCredential"]
	if scheme == nil || scheme.Value == nil || scheme.Value.Type != "http" || scheme.Value.Scheme != "bearer" {
		t.Fatalf("machineCredential scheme = %#v, want HTTP bearer", scheme)
	}

	routes := []struct {
		path, method, scope string
	}{
		{"/overview/summary", "GET", "inventory:read"},
		{"/resources", "GET", "inventory:read"},
		{"/resources/{id}", "GET", "inventory:read"},
		{"/resources/{id}/profile", "GET", "inventory:read"},
		{"/resources/{id}/effective-values", "GET", "inventory:read"},
		{"/environments", "GET", "inventory:read"},
		{"/owners", "GET", "inventory:read"},
		{"/roles", "GET", "inventory:read"},
		{"/resource-types", "GET", "inventory:read"},
		{"/relation-types", "GET", "inventory:read"},
		{"/lifecycle-statuses", "GET", "inventory:read"},
		{"/health-statuses", "GET", "inventory:read"},
		{"/resource-subtypes", "GET", "inventory:read"},
		{"/resource-probe-configs", "GET", "inventory:read"},
		{"/resources/{id}/probe-config", "GET", "inventory:read"},
		{"/resources/{id}/relations", "GET", "relations:read"},
		{"/resources/{id}/relation-rules", "GET", "relations:read"},
		{"/resources/{id}/members", "GET", "relations:read"},
		{"/resources/{id}/topology", "GET", "relations:read"},
		{"/resources/{id}/blast-radius", "GET", "relations:read"},
		{"/environments/{id}/topology", "GET", "relations:read"},
		{"/query-targets", "GET", "governed-select"},
		{"/query-targets/{id}/personal-table-schema", "GET", "governed-select"},
		{"/me/query-executions/{executionId}/lock-evidence", "GET", "governed-select"},
		{"/query-targets/{id}/redis/keys", "GET", "governed-select"},
		{"/query-targets/{id}/clickhouse-preview", "GET", "governed-select"},
		{"/query-targets/{id}/execute", "POST", "governed-select"},
		{"/query-targets/{id}/explain", "POST", "governed-select"},
		{"/resources/{id}/deployment-investigation", "GET", "investigations:read"},
		{"/resources/{id}/service-investigation", "GET", "investigations:read"},
		{"/resources/{id}/investigations", "POST", "investigations:draft"},
		{"/me/investigations", "GET", "investigations:read"},
		{"/me/investigations/{runId}", "GET", "investigations:read"},
		{"/investigations", "GET", "investigations:read"},
		{"/investigations/{runId}", "GET", "investigations:read"},
		{"/incidents", "GET", "ops:read"},
		{"/incidents/{id}", "GET", "ops:read"},
		{"/incidents/{id}/forensics", "GET", "ops:read"},
		{"/databases/{id}/workload", "GET", "ops:read"},
		{"/databases/health-summary", "GET", "ops:read"},
		{"/databases/{id}/health-profile", "GET", "ops:read"},
		{"/databases/{id}/tables/lifecycle", "GET", "ops:read"},
		{"/incidents/{id}/postmortem-draft", "GET", "postmortem:draft"},
		{"/incidents/{id}/postmortem-draft", "PUT", "postmortem:draft"},
		{"/incidents/{id}/postmortem-draft", "DELETE", "postmortem:draft"},
		{"/changes", "GET", "ops:read"},
		{"/changes/{id}", "GET", "ops:read"},
		{"/changes/{id}/preflight", "GET", "ops:read"},
		{"/changes/{id}/preflight/history", "GET", "ops:read"},
		{"/governance-windows", "GET", "ops:read"},
		{"/governance-windows/{id}", "GET", "ops:read"},
		{"/runbooks", "GET", "ops:read"},
		{"/runbooks/{id}", "GET", "ops:read"},
		{"/runbooks/{id}/dry-run", "POST", "ops:read"},
		{"/ops/discovery-runs", "GET", "ops:read"},
		{"/ops/metrics/sre", "GET", "ops:read"},
		{"/ops/metrics/sre/trends", "GET", "ops:read"},
		{"/ops/slos", "GET", "ops:read"},
		{"/ops/slos/{id}", "GET", "ops:read"},
		{"/audit-events", "GET", "audit:read"},
		{"/resources/{id}/audit-events", "GET", "audit:read"},
		{"/inventory/views", "GET", "named-views:read"},
		{"/admin/ingestions/preview", "POST", "inventory:ingest"},
		{"/admin/ingestions/confirm", "POST", "inventory:ingest"},
		{"/admin/service-catalog/git-scans", "POST", "inventory:catalog-sync"},
		{"/admin/service-deployments", "POST", "deployments:write"},
		{"/resources/{id}/health-observations", "POST", "health:write"},
		{"/mcp/capabilities", "GET", "any_personal_scope"},
		{"/changes/sql-lint", "POST", "sql_change:draft"},
		{"/changes/sql-draft", "POST", "sql_change:draft"},
		{"/changes/{id}/sql-prechecks", "POST", "sql_change:draft"},
		{"/query/schema-diff", "POST", "sql_change:draft|(governed-select+ops:read)"},
		{"/query/disclosure-explain", "GET", "governed-select|query_access:request"},
		{"/query-access-requests", "GET", "query_access:request"},
		{"/query-access-requests", "POST", "query_access:request"},
	}
	for _, route := range routes {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security == nil || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s does not document machineCredential", route.method, route.path)
		}
		if got := fmt.Sprint(op.Extensions["x-machine-scope"]); got != route.scope {
			t.Fatalf("%s %s x-machine-scope = %q, want %q", route.method, route.path, got, route.scope)
		}
	}

	for _, route := range []struct{ path, method string }{
		{"/me/investigations/{runId}/rerun", "POST"},
		{"/investigations/{runId}/rerun", "POST"},
		{"/incidents/{id}/postmortem-draft/promote", "POST"},
		{"/incidents/{id}/forensics/capture", "POST"},
		{"/admin/db-health-scoring-policies", "GET"},
		{"/admin/db-health-scoring-policies/{scopeKey}", "PUT"},
		{"/admin/db-health-scoring-policies/{scopeKey}", "DELETE"},
		{"/incidents/{id}/postmortem", "PUT"},
		{"/ops/slos", "POST"},
		{"/ops/slos/{id}", "PATCH"},
		{"/ops/slos/{id}", "DELETE"},
		{"/query/schema-diff/create-change", "POST"},
		{"/query-access-requests/{id}/approve", "POST"},
		{"/query-access-requests/{id}/reject", "POST"},
		{"/query-access-requests/{id}/revoke", "POST"},
		{"/query-access-requests/{id}/cancel", "POST"},
		{"/changes/{id}/execution", "POST"},
		{"/changes/{id}/execution/schedule", "POST"},
		{"/changes/{id}/execution/schedule/cancel", "POST"},
		{"/changes/{id}/preflight", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/preflight", "GET"},
		{"/admin/approval-workflows", "GET"},
		{"/admin/approval-workflows", "POST"},
		{"/admin/approval-workflows/{id}", "PUT"},
		{"/admin/approval-workflows/{id}", "DELETE"},
		{"/changes/{id}/execution/rollback", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/approve", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/execute", "POST"},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Security != nil && hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must remain operator session only (must not document machineCredential)", route.method, route.path)
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not document x-machine-scope", route.method, route.path)
		}
	}

	scopeEnum := doc.Components.Schemas["MachineScope"].Value.Enum
	for _, want := range []string{"investigations:read", "investigations:draft", "ops:read", "postmortem:draft", "sql_change:draft", "query_access:request"} {
		if !containsEnum(scopeEnum, want) {
			t.Fatalf("MachineScope enum missing %q", want)
		}
	}

	// ServiceMachineScope must exclude personal-only scopes and drive admin create/rotate.
	serviceScopeEnum := doc.Components.Schemas["ServiceMachineScope"].Value.Enum
	for _, forbidden := range []string{"investigations:read", "investigations:draft", "ops:read", "postmortem:draft", "sql_change:draft", "query_access:request"} {
		if containsEnum(serviceScopeEnum, forbidden) {
			t.Fatalf("ServiceMachineScope must exclude personal-only scope %q", forbidden)
		}
	}
	for _, schemaName := range []string{"MachinePrincipalCreateRequest", "MachineCredentialRotateRequest"} {
		itemsRef := doc.Components.Schemas[schemaName].Value.Properties["scopes"].Value.Items.Ref
		if itemsRef != "#/components/schemas/ServiceMachineScope" {
			t.Fatalf("%s.scopes.items ref = %q, want #/components/schemas/ServiceMachineScope", schemaName, itemsRef)
		}
	}

	personalScopes := doc.Components.Schemas["PersonalMachinePrincipalCreateRequest"].Value.Properties["scopes"].Value
	if personalScopes == nil || personalScopes.Items == nil || personalScopes.Items.Value == nil {
		t.Fatal("PersonalMachinePrincipalCreateRequest.scopes schema missing")
	}
	if personalScopes.MinItems != 0 {
		t.Fatalf("PersonalMachinePrincipalCreateRequest.scopes.minItems = %d, want 0 (empty defaults to governed-select)", personalScopes.MinItems)
	}
	if personalScopes.Items.Ref != "#/components/schemas/PersonalMachineScope" {
		t.Fatalf("PersonalMachinePrincipalCreateRequest.scopes.items ref = %q, want #/components/schemas/PersonalMachineScope", personalScopes.Items.Ref)
	}
	for _, want := range []string{"governed-select", "inventory:read", "relations:read", "investigations:read", "investigations:draft", "ops:read", "postmortem:draft", "sql_change:draft", "query_access:request"} {
		if !containsEnum(personalScopes.Items.Value.Enum, want) {
			t.Fatalf("PersonalMachineScope enum missing %q", want)
		}
	}
	for _, forbidden := range []string{"audit:read", "named-views:read", "inventory:ingest", "health:write", "inventory:catalog-sync", "deployments:write"} {
		if containsEnum(personalScopes.Items.Value.Enum, forbidden) {
			t.Fatalf("PersonalMachineScope must not allow %q", forbidden)
		}
	}

	// Personal-admitted Explain and Investigation routes must document 429 (with Retry-After) and 502.
	for _, route := range []struct{ path, method string }{
		{"/query-targets/{id}/explain", "POST"},
		{"/resources/{id}/deployment-investigation", "GET"},
		{"/resources/{id}/service-investigation", "GET"},
		{"/resources/{id}/investigations", "POST"},
		{"/me/investigations", "GET"},
		{"/me/investigations/{runId}", "GET"},
		{"/investigations", "GET"},
		{"/investigations/{runId}", "GET"},
		{"/mcp/capabilities", "GET"},
		{"/changes/sql-lint", "POST"},
		{"/changes/sql-draft", "POST"},
		{"/changes/{id}/sql-prechecks", "POST"},
		{"/query/schema-diff", "POST"},
		{"/query/disclosure-explain", "GET"},
		{"/query-access-requests", "GET"},
		{"/query-access-requests", "POST"},
		{"/changes/{id}/preflight", "GET"},
		{"/changes/{id}/preflight/history", "GET"},
	} {
		op := operationAt(t, doc, route.path, route.method)
		resp429 := op.Responses.Value("429")
		if resp429 == nil || resp429.Value == nil || resp429.Value.Headers["Retry-After"] == nil {
			t.Fatalf("%s %s must document 429 with Retry-After header", route.method, route.path)
		}
		if op.Responses.Value("502") == nil {
			t.Fatalf("%s %s must document 502 for fail-closed personal budget/audit failures", route.method, route.path)
		}
	}

	for _, route := range []struct{ path, method string }{
		{"/me/investigations/{runId}/rerun", "POST"},
		{"/investigations/{runId}/rerun", "POST"},
		{"/incidents/{id}/postmortem-draft/promote", "POST"},
		{"/incidents/{id}/forensics/capture", "POST"},
		{"/admin/db-health-scoring-policies", "GET"},
		{"/admin/db-health-scoring-policies/{scopeKey}", "PUT"},
		{"/admin/db-health-scoring-policies/{scopeKey}", "DELETE"},
		{"/incidents/{id}/postmortem", "PUT"},
		{"/ops/slos", "POST"},
		{"/ops/slos/{id}", "PATCH"},
		{"/ops/slos/{id}", "DELETE"},
		{"/query/schema-diff/create-change", "POST"},
		{"/query-access-requests/{id}/approve", "POST"},
		{"/query-access-requests/{id}/reject", "POST"},
		{"/query-access-requests/{id}/revoke", "POST"},
		{"/query-access-requests/{id}/cancel", "POST"},
		{"/changes/{id}/execution", "POST"},
		{"/changes/{id}/execution/schedule", "POST"},
		{"/changes/{id}/execution/schedule/cancel", "POST"},
		{"/changes/{id}/preflight", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/preflight", "GET"},
		{"/admin/approval-workflows", "GET"},
		{"/admin/approval-workflows", "POST"},
		{"/admin/approval-workflows/{id}", "PUT"},
		{"/admin/approval-workflows/{id}", "DELETE"},
		{"/changes/{id}/execution/rollback", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/approve", "POST"},
		{"/sql-rollouts/{id}/stages/{stageOrdinal}/execute", "POST"},
	} {
		op := operationAt(t, doc, route.path, route.method)
		if op.Responses.Value("403") == nil {
			t.Fatalf("%s %s must document 403 for rejected machine/personal credentials", route.method, route.path)
		}
	}

	for _, route := range []struct{ path, method string }{
		{"/admin/machine-principals", "GET"},
		{"/admin/machine-principals", "POST"},
		{"/admin/machine-credentials/{credentialId}/rotate", "POST"},
		{"/admin/machine-credentials/{credentialId}/revoke", "POST"},
	} {
		operationAt(t, doc, route.path, route.method)
	}

	errorCodes := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	for _, want := range []string{"machine_credential_invalid", "machine_credential_expired", "machine_credential_revoked", "machine_scope_denied"} {
		if !containsEnum(errorCodes, want) {
			t.Fatalf("ErrorResponse.error enum missing %q", want)
		}
	}

	for _, schemaName := range []string{"MachinePrincipal", "MachineCredential"} {
		schema := doc.Components.Schemas[schemaName]
		if schema == nil || schema.Value == nil {
			t.Fatalf("schema %s missing", schemaName)
		}
		if schema.Value.Properties["secret"] != nil {
			t.Fatalf("schema %s must not expose secret", schemaName)
		}
	}
	issue := doc.Components.Schemas["MachineCredentialIssue"]
	if issue == nil || issue.Value == nil || issue.Value.Properties["secret"] == nil {
		t.Fatal("MachineCredentialIssue must document the one-time secret")
	}
	if secret := issue.Value.Properties["secret"].Value; secret == nil || !secret.ReadOnly || secret.WriteOnly {
		t.Fatal("MachineCredentialIssue.secret must be response-only")
	}

	audit := doc.Components.Schemas["AuditEvent"].Value
	if audit == nil || audit.Properties["actorMachinePrincipalId"] == nil {
		t.Fatal("AuditEvent must project actorMachinePrincipalId")
	}
	actor := doc.Components.Schemas["QueryExecutionActor"].Value
	if actor == nil || actor.Properties["kind"] == nil || !containsEnum(actor.Properties["kind"].Value.Enum, "machine") {
		t.Fatal("QueryExecutionActor.kind must distinguish user and machine evidence")
	}
}

func TestOpenAPIMachinePrincipalListLifecycleContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load OpenAPI: %v", err)
	}
	list := doc.Components.Schemas["MachinePrincipalListItem"]
	if list == nil || list.Value == nil || list.Value.Properties["credentials"] == nil {
		t.Fatal("MachinePrincipalListItem must document credential lifecycle metadata")
	}
	credential := doc.Components.Schemas["MachineCredentialLifecycle"]
	if credential == nil || credential.Value == nil {
		t.Fatal("MachineCredentialLifecycle schema missing")
	}
	for _, required := range []string{"id", "createdAt", "expiresAt", "lastUsedAt", "revokedAt"} {
		if credential.Value.Properties[required] == nil || !containsString(credential.Value.Required, required) {
			t.Fatalf("MachineCredentialLifecycle.%s must be required", required)
		}
	}
	if scopesProp := credential.Value.Properties["scopes"]; scopesProp == nil || scopesProp.Value == nil || !scopesProp.Value.ReadOnly {
		t.Fatal("MachineCredentialLifecycle.scopes must be documented as read-only")
	}
	for _, forbidden := range []string{"secret", "secretHash", "lookupId", "machinePrincipalId", "rotatedFromCredentialId"} {
		if credential.Value.Properties[forbidden] != nil {
			t.Fatalf("MachineCredentialLifecycle must not expose %s", forbidden)
		}
	}
	for _, forbidden := range []string{"secret", "secretHash", "lookupId"} {
		if doc.Components.Schemas["MachineCredential"].Value.Properties[forbidden] != nil {
			t.Fatalf("MachineCredential must not expose %s", forbidden)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func operationAt(t *testing.T, doc *openapi3.T, path, method string) *openapi3.Operation {
	t.Helper()
	item := doc.Paths.Value(path)
	if item == nil {
		t.Fatalf("path %s missing", path)
	}
	switch method {
	case "GET":
		return item.Get
	case "POST":
		return item.Post
	case "PATCH":
		return item.Patch
	case "PUT":
		return item.Put
	case "DELETE":
		return item.Delete
	default:
		t.Fatalf("unsupported method %s", method)
		return nil
	}
}

func hasSecurity(requirements openapi3.SecurityRequirements, name string) bool {
	for _, requirement := range requirements {
		if _, ok := requirement[name]; ok {
			return true
		}
	}
	return false
}

func containsEnum(values []any, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
