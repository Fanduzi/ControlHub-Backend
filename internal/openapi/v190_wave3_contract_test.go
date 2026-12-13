package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV190Wave3DDLRunnerAndFlashbackContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.8.0" {
		t.Fatalf("info.version = %v, want 1.8.0 (preserved until Wave 4)", doc.Info)
	}

	// Dedicated ddlRunnerAuth security scheme must be defined.
	runnerScheme := doc.Components.SecuritySchemes["ddlRunnerAuth"]
	if runnerScheme == nil || runnerScheme.Value == nil || runnerScheme.Value.Scheme != "bearer" {
		t.Fatalf("missing or invalid ddlRunnerAuth security scheme: %#v", runnerScheme)
	}

	// Operator-session-only Wave 3 routes must strictly require bearerAuth and NEVER admit machineCredential or ddlRunnerAuth.
	operatorRoutes := []struct {
		path   string
		method string
	}{
		{"/admin/db-ddl-runners", "GET"},
		{"/admin/db-ddl-runners", "POST"},
		{"/admin/db-ddl-runners/{id}", "PUT"},
		{"/admin/db-ddl-runners/{id}", "DELETE"},
		{"/admin/db-ddl-runners/{id}/rotate-token", "POST"},
		{"/changes/{id}/execution/cut-over", "POST"},
		{"/changes/{id}/execution/flashback-plan", "POST"},
	}
	for _, rt := range operatorRoutes {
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
		if _, hasRunner := req["ddlRunnerAuth"]; hasRunner {
			t.Fatalf("%s %s must NOT admit ddlRunnerAuth", rt.method, rt.path)
		}
	}

	// Pull-mode /ddl-runner/... routes must strictly require ddlRunnerAuth and NEVER admit bearerAuth or machineCredential.
	runnerRoutes := []string{
		"/ddl-runner/heartbeat",
		"/ddl-runner/claim",
		"/ddl-runner/executions/{id}/lease",
		"/ddl-runner/executions/{id}/complete",
	}
	for _, path := range runnerRoutes {
		pi := doc.Paths.Find(path)
		if pi == nil || pi.Post == nil {
			t.Fatalf("missing POST %s", path)
		}
		if pi.Post.Security == nil || len(*pi.Post.Security) != 1 {
			t.Fatalf("POST %s must require strictly single ddlRunnerAuth security", path)
		}
		req := (*pi.Post.Security)[0]
		if _, ok := req["ddlRunnerAuth"]; !ok {
			t.Fatalf("POST %s must require ddlRunnerAuth", path)
		}
		if _, hasBearer := req["bearerAuth"]; hasBearer {
			t.Fatalf("POST %s must NOT admit bearerAuth", path)
		}
		if _, hasMachine := req["machineCredential"]; hasMachine {
			t.Fatalf("POST %s must NOT admit machineCredential", path)
		}
		if pi.Post.Responses.Value("401") == nil || pi.Post.Responses.Value("403") == nil {
			t.Fatalf("POST %s must document 401 and 403 ErrorResponse", path)
		}
		foundDigestHdr := false
		for _, p := range pi.Post.Parameters {
			if p != nil && p.Value != nil && p.Value.In == "header" && p.Value.Name == "X-ControlHub-Runner-Image-Digest" && !p.Value.Required {
				foundDigestHdr = true
			}
		}
		if !foundDigestHdr {
			t.Fatalf("POST %s must document optional X-ControlHub-Runner-Image-Digest header parameter", path)
		}
	}

	// DBDDLRunner metadata schema must NEVER expose tokenHash, previousTokenHash, or plaintext token.
	runnerSchema := doc.Components.Schemas["DBDDLRunner"].Value
	for _, forbidden := range []string{"token", "tokenHash", "token_hash", "previousTokenHash", "previous_token_hash"} {
		if runnerSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDDLRunner must NEVER expose secret field %q", forbidden)
		}
	}

	// Cut-over totpCode must be writeOnly.
	cutoverReq := doc.Components.Schemas["ChangeSQLExecutionCutoverRequest"].Value
	if prop := cutoverReq.Properties["totpCode"]; prop == nil || prop.Value == nil || !prop.Value.WriteOnly {
		t.Fatal("ChangeSQLExecutionCutoverRequest.totpCode must be writeOnly")
	}

	// FlashbackPlanSummary must NEVER expose raw row values, PK conflict keys, or SQL statements.
	fbPlan := doc.Components.Schemas["SQLExecFlashbackPlanSummary"].Value
	for _, forbidden := range []string{"listed", "conflictsListed", "keys", "rows", "rowData", "sql", "statements"} {
		if fbPlan.Properties[forbidden] != nil {
			t.Fatalf("SQLExecFlashbackPlanSummary must NEVER expose PII field %q", forbidden)
		}
	}

	// Rollback must document 202 for async MySQL flashback rollback and accept expectedFlashbackPlanSha256.
	rbOp := doc.Paths.Find("/changes/{id}/execution/rollback").Post
	if rbOp.Responses.Value("202") == nil {
		t.Fatal("POST /changes/{id}/execution/rollback must document 202 for async MySQL flashback rollback")
	}
	rbReq := doc.Components.Schemas["ChangeSQLExecutionRollbackRequest"].Value
	if rbReq.Properties["expectedFlashbackPlanSha256"] == nil {
		t.Fatal("ChangeSQLExecutionRollbackRequest must document expectedFlashbackPlanSha256")
	}

	// Verify exact 187 controlled error codes including all 4 Wave 3 codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 187 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 187", len(errEnum))
	}
	for _, code := range []any{
		"db_ddl_runner_conflict",
		"db_ddl_runner_in_use",
		"db_ddl_runner_not_found",
		"ddl_runner_digest_mismatch",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing Wave 3 code %v", code)
		}
	}
}
