package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV190Wave2BatchedDMLAndNativeDDLContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.8.0" {
		t.Fatalf("info.version = %v, want 1.8.0 (preserved until Wave 4)", doc.Info)
	}

	routes := []struct {
		path   string
		method string
	}{
		{"/changes/{id}/execution/control", "POST"},
		{"/changes/{id}/execution/rollback", "POST"},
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

	// Rollback totpCode must be writeOnly.
	rbReq := doc.Components.Schemas["ChangeSQLExecutionRollbackRequest"].Value
	if prop := rbReq.Properties["totpCode"]; prop == nil || prop.Value == nil || !prop.Value.WriteOnly {
		t.Fatal("ChangeSQLExecutionRollbackRequest.totpCode must be writeOnly")
	}

	// Control action enum must be closed to pause, resume, cancel, throttle_update.
	ctrlReq := doc.Components.Schemas["ChangeSQLExecutionControlRequest"].Value
	wantActions := []any{"pause", "resume", "cancel", "throttle_update"}
	if !slices.Equal(ctrlReq.Properties["action"].Value.Enum, wantActions) {
		t.Fatalf("control action enum = %v, want %v", ctrlReq.Properties["action"].Value.Enum, wantActions)
	}

	// Rollback telemetry response must document exact CAS drift-safe counters.
	rbTel := doc.Components.Schemas["SQLExecRollbackTelemetry"].Value
	for _, field := range []string{"restoredRows", "skippedDriftedRows", "failedRows", "rollbackTable", "rolledBackAtUtc"} {
		if rbTel.Properties[field] == nil || !slices.Contains(rbTel.Required, field) {
			t.Fatalf("SQLExecRollbackTelemetry.%s must be required", field)
		}
	}

	// Reconcile finalOutcome enum must accept succeeded, failed, rolled_back.
	recReq := doc.Components.Schemas["ChangeSQLExecutionReconcileRequest"].Value
	wantReconcile := []any{"succeeded", "failed", "rolled_back"}
	if !slices.Equal(recReq.Properties["finalOutcome"].Value.Enum, wantReconcile) {
		t.Fatalf("reconcile finalOutcome enum = %v, want %v", recReq.Properties["finalOutcome"].Value.Enum, wantReconcile)
	}

	// ThrottleState must NEVER expose raw business PK cursor fields.
	tsSchema := doc.Components.Schemas["SQLExecThrottleState"].Value
	for _, forbidden := range []string{"lastCursorPk", "hasCursor", "cursor", "pk"} {
		if tsSchema.Properties[forbidden] != nil {
			t.Fatalf("SQLExecThrottleState must NEVER expose %q", forbidden)
		}
	}
	for _, requiredField := range []string{"batchNo", "rowsProcessed", "batchSize", "sleepMs", "maxLagMs", "throttled"} {
		if tsSchema.Properties[requiredField] == nil || !slices.Contains(tsSchema.Required, requiredField) {
			t.Fatalf("SQLExecThrottleState.%s must be required", requiredField)
		}
	}

	// Verify exact 187 controlled error codes including all Wave 2 & Wave 3 codes.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 187 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 187", len(errEnum))
	}
	for _, code := range []any{
		"sql_exec_commit_ambiguous",
		"sql_exec_ddl_algorithm_unsupported",
		"sql_exec_lag_timeout",
		"sql_exec_rollback_unavailable",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing Wave 2 code %v", code)
		}
	}

	// Verify Wave 2 recovery coords never store row data fields.
	rc := doc.Components.Schemas["SQLExecRecoveryCoords"].Value
	for _, forbidden := range []string{"beforeRow", "afterRow", "rows", "rowData", "dsn", "password"} {
		if rc.Properties[forbidden] != nil {
			t.Fatalf("SQLExecRecoveryCoords must NEVER expose %q", forbidden)
		}
	}
	for _, requiredField := range []string{"preSchemaDdl", "preMysqlGtidExecuted", "gtidScope", "gtidTruncated", "tidbStartTso", "coordinatesIncomplete", "pgRollbackTable"} {
		if rc.Properties[requiredField] == nil {
			t.Fatalf("SQLExecRecoveryCoords missing Wave 2 field %q", requiredField)
		}
	}
}
