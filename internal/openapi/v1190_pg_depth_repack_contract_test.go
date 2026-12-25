package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1190PGDepthAndRepackContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.24.0" {
		t.Fatalf("info.version = %v, want 1.24.0", doc.Info)
	}

	// Verify zero new controlled error codes (215 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// 1. PostgreSQL MultiXact, per-table freeze age, and idle-in-tx diagnostics schemas.
	for _, name := range []string{
		"DBDiagPGDatabaseXIDItem",
		"DBDiagPGFreezeAgeTableItem",
		"DBDiagPGBloatXIDSummary",
		"DBDiagLockSummary",
		"PGTableMaintenanceItem",
		"PGXIDHealthSummary",
		"PGIdleInTxSessionItem",
		"PGIdleInTxSummary",
		"PGMaintenanceAdvisorResponse",
	} {
		ref := doc.Components.Schemas[name]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing component schema %s", name)
		}
	}

	dbXID := doc.Components.Schemas["DBDiagPGDatabaseXIDItem"].Value
	for _, field := range []string{"mxidAge", "mxidFreezeMaxAge", "mxidFreezeRatioPct", "mxidWraparoundPct"} {
		if dbXID.Properties[field] == nil {
			t.Fatalf("DBDiagPGDatabaseXIDItem.%s missing", field)
		}
	}

	freezeTbl := doc.Components.Schemas["DBDiagPGFreezeAgeTableItem"].Value
	for _, field := range []string{"schemaName", "tableName", "xidAge", "mxidAge", "tableSizeBytes", "suggestedSql"} {
		if freezeTbl.Properties[field] == nil || !slices.Contains(freezeTbl.Required, field) {
			t.Fatalf("DBDiagPGFreezeAgeTableItem.%s must exist and be required", field)
		}
	}

	bloatXID := doc.Components.Schemas["DBDiagPGBloatXIDSummary"].Value
	for _, field := range []string{"mxidAge", "mxidWraparoundPct", "mxidFreezeMaxAge", "mxidStatus", "topFreezeAgeTables"} {
		if bloatXID.Properties[field] == nil {
			t.Fatalf("DBDiagPGBloatXIDSummary.%s missing", field)
		}
	}

	lockSummary := doc.Components.Schemas["DBDiagLockSummary"].Value
	if lockSummary.Properties["pgIdleInTx"] == nil {
		t.Fatal("DBDiagLockSummary.pgIdleInTx missing")
	}

	tblItem := doc.Components.Schemas["PGTableMaintenanceItem"].Value
	for _, field := range []string{"hasPrimaryOrUniqueKey", "repackEligible", "repackTarget"} {
		if tblItem.Properties[field] == nil {
			t.Fatalf("PGTableMaintenanceItem.%s missing", field)
		}
	}

	xidHealth := doc.Components.Schemas["PGXIDHealthSummary"].Value
	for _, field := range []string{
		"xidAge", "xidWraparoundPct", "xidFreezeMaxAge",
		"mxidAge", "mxidWraparoundPct", "mxidFreezeMaxAge",
		"status", "topFreezeAgeTables",
	} {
		if xidHealth.Properties[field] == nil || !slices.Contains(xidHealth.Required, field) {
			t.Fatalf("PGXIDHealthSummary.%s must exist and be required", field)
		}
	}

	idleSess := doc.Components.Schemas["PGIdleInTxSessionItem"].Value
	for _, field := range []string{
		"pid", "backendStart", "usename", "applicationName",
		"state", "xactDurationSec", "idleDurationSec", "holdingBackendXmin", "queryPreview",
	} {
		if idleSess.Properties[field] == nil || !slices.Contains(idleSess.Required, field) {
			t.Fatalf("PGIdleInTxSessionItem.%s must exist and be required", field)
		}
	}
	if idleSess.Properties["observationHandle"] == nil {
		t.Fatal("PGIdleInTxSessionItem.observationHandle optional property missing")
	}
	if idleSess.Properties["dbName"] == nil {
		t.Fatal("PGIdleInTxSessionItem.dbName optional property missing")
	}

	idleSummary := doc.Components.Schemas["PGIdleInTxSummary"].Value
	for _, field := range []string{"idleInTxCount", "maxIdleInTxSec", "oldestXminAgeSec", "status", "sessions"} {
		if idleSummary.Properties[field] == nil || !slices.Contains(idleSummary.Required, field) {
			t.Fatalf("PGIdleInTxSummary.%s must exist and be required", field)
		}
	}

	advisorResp := doc.Components.Schemas["PGMaintenanceAdvisorResponse"].Value
	if advisorResp.Properties["xidHealth"] == nil || advisorResp.Properties["idleInTxSummary"] == nil {
		t.Fatal("PGMaintenanceAdvisorResponse must declare additive xidHealth and idleInTxSummary properties")
	}
	if advisorResp.Properties["catalogDatabase"] == nil {
		t.Fatal("PGMaintenanceAdvisorResponse.catalogDatabase optional property missing")
	}

	execSchema := doc.Components.Schemas["ChangeSQLExecution"].Value
	if execSchema.Properties["runnerToolVersion"] == nil {
		t.Fatal("ChangeSQLExecution.runnerToolVersion optional property missing")
	}

	// 2. Controlled pg_repack plan, bounds, runner capabilities, and enums.
	if !slices.Contains(doc.Components.Schemas["SQLExecMode"].Value.Enum, any("pg_repack")) {
		t.Fatalf("SQLExecMode enum missing pg_repack: %#v", doc.Components.Schemas["SQLExecMode"].Value.Enum)
	}
	if !slices.Contains(doc.Components.Schemas["DDLRunnerMode"].Value.Enum, any("pg_repack")) {
		t.Fatalf("DDLRunnerMode enum missing pg_repack: %#v", doc.Components.Schemas["DDLRunnerMode"].Value.Enum)
	}

	claimedJob := doc.Components.Schemas["DDLRunnerClaimedJob"].Value
	if !slices.Contains(claimedJob.Properties["jobKind"].Value.Enum, any("pg_repack")) {
		t.Fatalf("DDLRunnerClaimedJob.jobKind missing pg_repack: %#v", claimedJob.Properties["jobKind"].Value.Enum)
	}
	if claimedJob.Properties["schemaName"] == nil {
		t.Fatal("DDLRunnerClaimedJob.schemaName missing")
	}

	completeReq := doc.Components.Schemas["DDLRunnerCompleteRequest"].Value
	if !slices.Contains(completeReq.Properties["jobKind"].Value.Enum, any("pg_repack")) {
		t.Fatalf("DDLRunnerCompleteRequest.jobKind missing pg_repack: %#v", completeReq.Properties["jobKind"].Value.Enum)
	}

	stageTarget := doc.Components.Schemas["SQLRolloutPipelineStageTarget"].Value
	if !slices.Contains(stageTarget.Properties["executionMode"].Value.Enum, any("pg_repack")) {
		t.Fatalf("SQLRolloutPipelineStageTarget.executionMode missing pg_repack")
	}

	repackOptsRef := doc.Components.Schemas["SQLExecPGRepackOptions"]
	if repackOptsRef == nil || repackOptsRef.Value == nil {
		t.Fatal("missing SQLExecPGRepackOptions schema")
	}
	for _, field := range []string{"targetTable", "onlyIndexes", "waitTimeoutSec", "jobs", "noKillBackend"} {
		if repackOptsRef.Value.Properties[field] == nil {
			t.Fatalf("SQLExecPGRepackOptions.%s missing", field)
		}
	}

	repackBoundsRef := doc.Components.Schemas["SQLExecPGRepackBounds"]
	if repackBoundsRef == nil || repackBoundsRef.Value == nil {
		t.Fatal("missing SQLExecPGRepackBounds schema")
	}
	for _, field := range []string{"onlyIndexes", "waitTimeoutSec", "jobs", "noKillBackend"} {
		if repackBoundsRef.Value.Properties[field] == nil || !slices.Contains(repackBoundsRef.Value.Required, field) {
			t.Fatalf("SQLExecPGRepackBounds.%s must exist and be required", field)
		}
	}
	nkbEnum := repackBoundsRef.Value.Properties["noKillBackend"].Value.Enum
	if !slices.Equal(nkbEnum, []any{true}) {
		t.Fatalf("SQLExecPGRepackBounds.noKillBackend enum = %#v, want [true]", nkbEnum)
	}

	planCreateReq := doc.Components.Schemas["ChangeSQLExecutionPlanCreateRequest"].Value
	if planCreateReq.Properties["pgRepackOptions"] == nil {
		t.Fatal("ChangeSQLExecutionPlanCreateRequest.pgRepackOptions missing")
	}
	planBounds := doc.Components.Schemas["SQLExecPlanBounds"].Value
	if planBounds.Properties["pgRepackOptions"] == nil {
		t.Fatal("SQLExecPlanBounds.pgRepackOptions missing")
	}

	toolVersions := doc.Components.Schemas["DBDDLRunnerToolVersions"].Value
	if toolVersions.Properties["pgRepackVersion"] == nil {
		t.Fatal("DBDDLRunnerToolVersions.pgRepackVersion missing")
	}
	heartbeatReq := doc.Components.Schemas["DDLRunnerHeartbeatRequest"].Value
	if heartbeatReq.Properties["pgRepackVersion"] == nil {
		t.Fatal("DDLRunnerHeartbeatRequest.pgRepackVersion missing")
	}
}
