package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV190Wave1SQLExecutionFoundationContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	// info.version stays 1.8.0 during Wave 1-3 (advances to 1.9.0 in Wave 4).
	if doc.Info == nil || doc.Info.Version != "1.8.0" {
		t.Fatalf("info.version = %v, want 1.8.0", doc.Info)
	}

	routes := []struct {
		path   string
		method string
	}{
		{"/admin/db-execution-credentials", "GET"},
		{"/admin/db-execution-credentials", "POST"},
		{"/admin/db-execution-credentials/{id}", "PUT"},
		{"/admin/db-execution-credentials/{id}", "DELETE"},
		{"/admin/db-execution-credentials/{id}/test", "POST"},
		{"/changes/{id}/execution-plans", "GET"},
		{"/changes/{id}/execution-plans", "POST"},
		{"/changes/{id}/execution", "GET"},
		{"/changes/{id}/execution", "POST"},
		{"/changes/{id}/execution/reconcile", "POST"},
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
			t.Fatalf("%s %s must require strictly single bearerAuth security", rt.method, rt.path)
		}
		req := (*op.Security)[0]
		if _, ok := req["bearerAuth"]; !ok {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if _, hasMachine := req["machineCredential"]; hasMachine {
			t.Fatalf("%s %s must NOT admit machineCredential", rt.method, rt.path)
		}
	}

	// Secret non-disclosure on DBExecCredential and writeOnly on input DSNs & TOTP codes.
	credSchema := doc.Components.Schemas["DBExecCredential"].Value
	for _, forbidden := range []string{"dsn", "password", "ciphertext", "dsnCiphertext", "secretRef", "secret"} {
		if credSchema.Properties[forbidden] != nil {
			t.Fatalf("DBExecCredential must NEVER expose %q", forbidden)
		}
	}
	for _, reqName := range []string{"DBExecCredentialCreateRequest", "DBExecCredentialUpdateRequest"} {
		prop := doc.Components.Schemas[reqName].Value.Properties["dsn"]
		if prop == nil || prop.Value == nil || !prop.Value.WriteOnly {
			t.Fatalf("%s.dsn must be writeOnly", reqName)
		}
	}
	for _, reqName := range []string{"ChangeSQLExecutionAdmitRequest", "ChangeSQLExecutionReconcileRequest"} {
		prop := doc.Components.Schemas[reqName].Value.Properties["totpCode"]
		if prop == nil || prop.Value == nil || !prop.Value.WriteOnly {
			t.Fatalf("%s.totpCode must be writeOnly", reqName)
		}
	}

	// Non-disclosure on ChangeRequest: must not expose rendered SQL, steps, or credentials.
	crSchema := doc.Components.Schemas["ChangeRequest"].Value
	for _, forbidden := range []string{"renderedSteps", "dsn", "secretRef", "externalAudit", "executionCredential"} {
		if crSchema.Properties[forbidden] != nil {
			t.Fatalf("ChangeRequest must NOT expose %q on ops:read surfaces", forbidden)
		}
	}
	if !slices.Contains(crSchema.Properties["changeType"].Value.Enum, any("database_dml")) {
		t.Fatal("ChangeRequest.changeType enum must include database_dml")
	}
	if crSchema.Properties["executionKind"] == nil || crSchema.Properties["approvedSqlExecutionPlanId"] == nil {
		t.Fatal("ChangeRequest must document executionKind and approvedSqlExecutionPlanId")
	}

	approveSchema := doc.Components.Schemas["ChangeRequestApproveRequest"].Value
	if approveSchema.Properties["expectedPrecheckId"] == nil || approveSchema.Properties["expectedPlanSha256"] == nil {
		t.Fatal("ChangeRequestApproveRequest must document expectedPrecheckId and expectedPlanSha256")
	}

	// Verify exact 182 controlled error codes including all 12 Wave 1 + 3 Wave 2 codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 182 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 182", len(errEnum))
	}
	for _, code := range []any{
		"change_managed_sql_use_execution_api",
		"db_exec_credential_conflict",
		"db_exec_credential_in_use",
		"db_exec_credential_not_found",
		"db_exec_credential_unreachable",
		"sql_exec_invalid_state",
		"sql_exec_not_found",
		"sql_exec_plan_mismatch",
		"sql_exec_plan_not_found",
		"sql_exec_plan_rejected",
		"sql_exec_step_up_required",
		"sql_exec_target_busy",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing Wave 1 code %v", code)
		}
	}

	// Verify 403 MFA docs on AuthenticatedRead routes.
	for _, p := range []string{"/changes/{id}/execution-plans", "/changes/{id}/execution"} {
		resp403 := doc.Paths.Find(p).Get.Responses.Value("403")
		if resp403 == nil || resp403.Value == nil || resp403.Value.Description == nil ||
			!strings.Contains(strings.ToLower(*resp403.Value.Description), "mfa") {
			t.Fatalf("GET %s must document 403 production MFA enforcement", p)
		}
	}
}
