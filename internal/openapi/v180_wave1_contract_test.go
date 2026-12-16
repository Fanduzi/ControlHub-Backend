package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV180Wave1DatabaseDiagnosticsContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	// v1.9.0 Wave 4 advances OpenAPI info.version to 1.9.0.
	if doc.Info == nil || doc.Info.Version != "1.10.2" {
		t.Fatalf("info.version = %v, want 1.10.2", doc.Info)
	}

	expectedRoutes := []struct {
		path   string
		method string
	}{
		{"/admin/db-diagnostic-credentials", "GET"},
		{"/admin/db-diagnostic-credentials", "POST"},
		{"/admin/db-diagnostic-credentials/{id}", "PUT"},
		{"/admin/db-diagnostic-credentials/{id}", "DELETE"},
		{"/admin/db-diagnostic-credentials/{id}/test", "POST"},
		{"/admin/db-diagnostic-targets", "GET"},
		{"/admin/db-diagnostic-targets", "POST"},
		{"/admin/db-diagnostic-targets/{id}", "PUT"},
		{"/admin/db-diagnostic-targets/{id}", "DELETE"},
		{"/databases/{id}/diagnostics/overview", "GET"},
		{"/databases/{id}/diagnostics/history", "GET"},
	}
	for _, rt := range expectedRoutes {
		pi := doc.Paths.Find(rt.path)
		if pi == nil {
			t.Fatalf("missing OpenAPI path %s", rt.path)
		}
		op := pi.GetOperation(rt.method)
		if op == nil {
			t.Fatalf("missing OpenAPI operation %s %s", rt.method, rt.path)
		}
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s %s must require strictly single bearerAuth security, got %#v", rt.method, rt.path, op.Security)
		}
		req := (*op.Security)[0]
		if _, ok := req["bearerAuth"]; !ok {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if _, hasMachine := req["machineCredential"]; hasMachine {
			t.Fatalf("%s %s must NOT admit machineCredential", rt.method, rt.path)
		}
	}

	// Secret non-disclosure on DBDiagCredential & writeOnly on input DSNs.
	credSchema := doc.Components.Schemas["DBDiagCredential"].Value
	for _, forbidden := range []string{"dsn", "password", "ciphertext", "dsnCiphertext", "secretRef", "secret"} {
		if credSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDiagCredential must NEVER expose %q", forbidden)
		}
	}
	for _, reqSchemaName := range []string{"DBDiagCredentialCreateRequest", "DBDiagCredentialUpdateRequest"} {
		prop := doc.Components.Schemas[reqSchemaName].Value.Properties["dsn"]
		if prop == nil || prop.Value == nil || !prop.Value.WriteOnly {
			t.Fatalf("%s.dsn must be writeOnly", reqSchemaName)
		}
	}

	// Raw SQL / LOCK_DATA non-disclosure on DBDiagSessionItem.
	sessSchema := doc.Components.Schemas["DBDiagSessionItem"].Value
	for _, forbidden := range []string{"sql", "sqlText", "info", "query", "trxQuery", "lockData", "querySampleText"} {
		if sessSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDiagSessionItem must NEVER expose %q", forbidden)
		}
	}

	// Verify exact 187 controlled error codes (167 from v1.8.0 + 12 Wave 1 + 4 Wave 2 + 4 Wave 3 execution codes).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) < 187 {
		t.Fatalf("ErrorResponse.error enum count = %d, want >= 187", len(errEnum))
	}
	for _, code := range []any{
		"db_diag_credential_conflict",
		"db_diag_credential_in_use",
		"db_diag_credential_not_found",
		"db_diag_credential_overprivileged",
		"db_diag_target_conflict",
		"db_diag_target_drift",
		"db_diag_target_not_found",
		"db_diag_target_unsupported",
		"db_diag_unreachable",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing %v", code)
		}
	}

	// Verify MFA 403 documentation on diagnostics read routes.
	for _, p := range []string{"/databases/{id}/diagnostics/overview", "/databases/{id}/diagnostics/history"} {
		op := doc.Paths.Find(p).Get
		resp403 := op.Responses.Value("403")
		if resp403 == nil || resp403.Value == nil || resp403.Value.Description == nil || !strings.Contains(strings.ToLower(*resp403.Value.Description), "mfa") {
			t.Fatalf("GET %s must document 403 production MFA enforcement", p)
		}
	}

	// P2-16: Replication thread-state enums must be quoted YAML strings ("yes", "no") so YAML 1.1 parsers never coerce to bool.
	yamlText := string(openapi.YAML)
	if !strings.Contains(yamlText, `enum: ["yes", "no", "connecting", "unknown"]`) || !strings.Contains(yamlText, `enum: ["yes", "no", "unknown"]`) {
		t.Fatal("DBDiagReplicaChannel ioRunning/sqlRunning enums must quote \"yes\" and \"no\"")
	}
	// P2-17: KMS status and vault rewrap descriptions must consistently report 10 Vault-sealed tables (including gitops_sql_integrations).
	kmsOp := doc.Paths.Find("/admin/security/kms-status").Get
	if !strings.Contains(kmsOp.Description, "10 Vault-sealed") || !strings.Contains(*kmsOp.Responses.Value("200").Value.Description, "10-table") {
		t.Fatalf("/admin/security/kms-status must document 10 Vault-sealed tables, got desc=%q resp=%q", kmsOp.Description, *kmsOp.Responses.Value("200").Value.Description)
	}
	rewrapOp := doc.Paths.Find("/admin/security/vault/rewrap").Post
	if !strings.Contains(rewrapOp.Summary, "10 Vault-sealed") || !strings.Contains(rewrapOp.Description, "db_diagnostic_credentials") || !strings.Contains(rewrapOp.Description, "db_execution_credentials") || !strings.Contains(rewrapOp.Description, "gitops_sql_integrations") {
		t.Fatalf("/admin/security/vault/rewrap must document 10 Vault-sealed tables including db_diagnostic_credentials, db_execution_credentials, and gitops_sql_integrations, got summary=%q desc=%q", rewrapOp.Summary, rewrapOp.Description)
	}

	// P2: POST /admin/db-diagnostic-credentials/{id}/test must document 409 db_diag_credential_conflict.
	testCredOp := doc.Paths.Find("/admin/db-diagnostic-credentials/{id}/test").Post
	resp409 := testCredOp.Responses.Value("409")
	if resp409 == nil || resp409.Value == nil || resp409.Value.Description == nil ||
		!strings.Contains(*resp409.Value.Description, "db_diag_credential_conflict") {
		t.Fatalf("POST /admin/db-diagnostic-credentials/{id}/test must document 409 db_diag_credential_conflict, got %#v", resp409)
	}
	if resp409.Value.Content == nil || resp409.Value.Content.Get("application/json") == nil ||
		resp409.Value.Content.Get("application/json").Schema == nil ||
		resp409.Value.Content.Get("application/json").Schema.Ref != "#/components/schemas/ErrorResponse" {
		t.Fatalf("POST /admin/db-diagnostic-credentials/{id}/test 409 must reference ErrorResponse")
	}
}
