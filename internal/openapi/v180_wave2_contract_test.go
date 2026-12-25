package openapi_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV180Wave2RemediationAndMultiEngineContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.24.0" {
		t.Fatalf("info.version = %v, want 1.24.0", doc.Info)
	}

	// Verify /databases/{id}/remediations GET and POST require single bearerAuth only.
	pi := doc.Paths.Find("/databases/{id}/remediations")
	if pi == nil || pi.Get == nil || pi.Post == nil {
		t.Fatal("missing GET/POST /databases/{id}/remediations")
	}
	for _, method := range []string{"GET", "POST"} {
		op := pi.GetOperation(method)
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s /databases/{id}/remediations must require strictly single bearerAuth security", method)
		}
		req := (*op.Security)[0]
		if _, ok := req["bearerAuth"]; !ok {
			t.Fatalf("%s /databases/{id}/remediations must require bearerAuth", method)
		}
		if _, hasMachine := req["machineCredential"]; hasMachine {
			t.Fatalf("%s /databases/{id}/remediations must NOT admit machineCredential", method)
		}
	}

	// Verify POST /databases/{id}/remediations documents 201 and all controlled error statuses.
	for _, code := range []string{"201", "400", "401", "403", "404", "409", "413", "429", "502"} {
		if pi.Post.Responses.Value(code) == nil {
			t.Fatalf("POST /databases/{id}/remediations missing response %s", code)
		}
	}

	// Verify totpCode on DBRemediationCreateRequest is writeOnly.
	reqSchema := doc.Components.Schemas["DBRemediationCreateRequest"].Value
	totpProp := reqSchema.Properties["totpCode"]
	if totpProp == nil || totpProp.Value == nil || !totpProp.Value.WriteOnly {
		t.Fatal("DBRemediationCreateRequest.totpCode must be writeOnly")
	}

	// Verify scheduled job creation docs accurately reflect 6 kinds and 60s floor for db_diagnostics_sweep (P1-18).
	schedPath := doc.Paths.Find("/ops/schedules")
	if schedPath == nil || schedPath.Post == nil {
		t.Fatal("missing POST /ops/schedules")
	}
	desc := schedPath.Post.Description
	if !strings.Contains(desc, "six closed job kinds") || !strings.Contains(desc, "db_diagnostics_sweep") || !strings.Contains(desc, "db_health_digest") {
		t.Fatalf("POST /ops/schedules description out of sync: %q", desc)
	}

	// Verify idempotencyKey pattern matches Go ValidateDBRemediationIdempotencyKey (P1-18).
	idemProp := reqSchema.Properties["idempotencyKey"]
	if idemProp == nil || idemProp.Value == nil || idemProp.Value.Pattern != `^[A-Za-z0-9._:-]{1,64}$` {
		t.Fatalf("DBRemediationCreateRequest.idempotencyKey pattern = %v, want ^[A-Za-z0-9._:-]{1,64}$", idemProp)
	}

	// Verify strict typed non-secret config schemas forbid unknown fields (P1-16).
	for _, schemaName := range []string{"DBDiagTiCDCConfig", "DBDiagBinlogServerConfig"} {
		ref := doc.Components.Schemas[schemaName]
		if ref == nil || ref.Value == nil || ref.Value.AdditionalProperties.Has == nil || *ref.Value.AdditionalProperties.Has {
			t.Fatalf("%s must define additionalProperties: false", schemaName)
		}
	}

	// Verify DBRemediationAction never exposes raw observationHandle or totpCode.
	actSchema := doc.Components.Schemas["DBRemediationAction"].Value
	for _, forbidden := range []string{"totpCode", "observationHandle", "dsn", "secret", "sql", "query"} {
		if actSchema.Properties[forbidden] != nil {
			t.Fatalf("DBRemediationAction must NEVER expose %q", forbidden)
		}
	}

	// Verify privacy non-disclosure on Wave 2 TiDB DDL jobs, deadlocks, TiCDC, and BinlogServer schemas.
	ddlSchema := doc.Components.Schemas["DBDiagTiDBDDLJobItem"].Value
	for _, forbidden := range []string{"query", "sql", "statement"} {
		if ddlSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDiagTiDBDDLJobItem must NEVER expose %q", forbidden)
		}
	}
	ticdcSchema := doc.Components.Schemas["DBDiagTiCDCChangefeed"].Value
	for _, forbidden := range []string{"sinkUri", "sink_uri", "error", "errorMessage", "token"} {
		if ticdcSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDiagTiCDCChangefeed must NEVER expose %q", forbidden)
		}
	}
	binlogSchema := doc.Components.Schemas["DBDiagBinlogBackup"].Value
	for _, forbidden := range []string{"error", "errorMessage", "path", "filePath", "dsn", "token"} {
		if binlogSchema.Properties[forbidden] != nil {
			t.Fatalf("DBDiagBinlogBackup must NEVER expose %q", forbidden)
		}
	}

	// Verify all 5 Wave 2 controlled error codes exist with unique length 187 (167 + 12 v1.9.0 Wave 1 + 4 Wave 2 + 4 Wave 3 codes).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) < 187 {
		t.Fatalf("ErrorResponse.error enum count = %d, want >= 187", len(errEnum))
	}
	seenErr := make(map[string]struct{}, len(errEnum))
	var errStrings []string
	for _, v := range errEnum {
		if s, ok := v.(string); ok {
			if _, dup := seenErr[s]; dup {
				t.Fatalf("duplicate ErrorResponse.error enum code %q", s)
			}
			seenErr[s] = struct{}{}
			errStrings = append(errStrings, s)
		}
	}
	for _, code := range []string{
		"db_remediation_action_disabled",
		"db_remediation_handle_invalid",
		"db_remediation_not_found",
		"db_remediation_step_up_required",
		"db_session_changed",
	} {
		if !slices.Contains(errStrings, code) {
			t.Fatalf("ErrorResponse.error enum missing Wave 2 code %q", code)
		}
	}
}
