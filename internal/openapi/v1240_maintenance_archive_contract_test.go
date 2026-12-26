package openapi_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1240ClusterLockArchiveAndGhostCleanupContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.25.0" {
		t.Fatalf("info.version = %v, want 1.25.0", doc.Info)
	}

	// 1. Controlled error code count remains closed at exactly 215 (0 new error codes).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// 2. GET /databases/{id}/maintenance-lock admits bearerAuth + personal ops:read machineCredential.
	lockOp := operationAt(t, doc, "/databases/{id}/maintenance-lock", "GET")
	if lockOp.Security == nil || !hasSecurity(*lockOp.Security, "bearerAuth") || !hasSecurity(*lockOp.Security, "machineCredential") {
		t.Fatal("GET /databases/{id}/maintenance-lock must document bearerAuth and machineCredential")
	}
	if got := fmt.Sprint(lockOp.Extensions["x-machine-scope"]); got != "ops:read" {
		t.Fatalf("GET /databases/{id}/maintenance-lock x-machine-scope = %q, want ops:read", got)
	}
	for _, status := range []string{"200", "400", "401", "403", "404", "429", "502"} {
		if lockOp.Responses.Value(status) == nil {
			t.Fatalf("GET /databases/{id}/maintenance-lock missing response %s", status)
		}
	}

	// 3. Operator-session-only maintenance endpoints.
	for _, rt := range []struct {
		method   string
		path     string
		statuses []string
	}{
		{"POST", "/databases/{id}/maintenance/archive-estimate", []string{"200", "400", "401", "403", "404", "409", "422", "502"}},
		{"GET", "/databases/{id}/maintenance/ghost-orphans", []string{"200", "400", "401", "403", "404", "409", "502"}},
	} {
		op := operationAt(t, doc, rt.path, rt.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must remain operator-session-only", rt.method, rt.path)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing response %s", rt.method, rt.path, status)
			}
		}
	}

	// 4. Verify SQLExecMode widened to 10 values & all v1.24.0 closed enums match the shared contract byte-for-byte.
	wantEnums := map[string][]any{
		"SQLExecMode": {
			"dml_single_tx",
			"dml_batched",
			"mysql_instant",
			"mysql_inplace",
			"mysql_ghost",
			"tidb_native_ddl",
			"pg_safe_ddl",
			"pg_repack",
			"throttled_archive",
			"ghost_orphan_cleanup",
		},
		"ClusterLockState": {"active", "unknown_held"},
		"ClusterKeySource": {"database_cluster", "replication_topology", "standalone_instance"},
		"ArchiveAction":    {"purge", "copy_then_delete"},
		"ArchiveRejectionReason": {
			"empty_where",
			"tautology_where",
			"unsafe_sql_syntax",
			"full_table_scan",
			"table_not_found",
			"missing_single_pk",
			"archive_target_required",
			"archive_target_same_as_source",
			"archive_target_missing",
			"archive_target_schema_mismatch",
			"foreign_key_children_present",
			"triggers_present",
			"credential_mode_not_allowed",
			"database_not_allowed",
		},
		"ArchiveWarningCode": {
			"large_estimated_volume",
			"estimated_rows_exceeds_single_run_cap",
			"replica_lag_not_configured",
			"purge_irreversible",
		},
		"GhostOrphanSuffix": {"gho", "ghc", "del"},
		"GhostOrphanReasonCode": {
			"active_controlhub_execution",
			"active_db_session_or_mdl",
			"recent_ghc_heartbeat",
			"cooldown_not_elapsed",
			"unknown_update_time",
			"paired_table_active",
			"activity_probe_failed",
		},
		"SQLExecThrottleReason": {
			"replica_lag",
			"threads_running",
			"batch_latency",
			"lag_hold",
			"manual_override",
			"healthy_recovery",
			"change_freeze_active",
			"control_plane_poll_failed",
			"paused_by_operator",
			"cancelled_by_operator",
			"replica_lag_unavailable",
			"replica_lag_unmeasured",
			"replica_lag_exceeded",
		},
	}
	for name, want := range wantEnums {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if len(s.Value.Enum) != len(want) {
			t.Fatalf("%s enum = %v (len %d), want %v (len %d)", name, s.Value.Enum, len(s.Value.Enum), want, len(want))
		}
		for _, w := range want {
			if !slices.Contains(s.Value.Enum, w) {
				t.Fatalf("%s enum = %v missing %v", name, s.Value.Enum, w)
			}
		}
	}

	// 5. Verify strict additionalProperties: false on all v1.24.0 object schemas.
	for _, name := range []string{
		"DBClusterMaintenanceLockView",
		"DBClusterMaintenanceLockResponse",
		"DBArchiveEstimateRequest",
		"DBArchiveEstimateResponse",
		"SQLExecArchiveOptions",
		"SQLExecArchiveBounds",
		"DBGhostOrphanItem",
		"DBGhostOrphanScanResponse",
		"SQLExecGhostOrphanTableRef",
		"SQLExecGhostOrphanCleanupOptions",
		"SQLExecGhostOrphanBoundTable",
		"SQLExecGhostOrphanCleanupBounds",
	} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if s.Value.AdditionalProperties.Has == nil || *s.Value.AdditionalProperties.Has {
			t.Fatalf("%s must enforce additionalProperties: false", name)
		}
	}

	// 6. Verify additive fields on ChangeSQLExecutionPlanCreateRequest, SQLExecPlanBounds, and SQLExecThrottleState.
	planCreate := doc.Components.Schemas["ChangeSQLExecutionPlanCreateRequest"].Value
	for _, prop := range []string{"archiveOptions", "ghostOrphanCleanupOptions"} {
		if planCreate.Properties[prop] == nil {
			t.Fatalf("ChangeSQLExecutionPlanCreateRequest missing additive property %s", prop)
		}
	}
	planBounds := doc.Components.Schemas["SQLExecPlanBounds"].Value
	for _, prop := range []string{"archiveOptions", "ghostOrphanCleanupOptions"} {
		if planBounds.Properties[prop] == nil {
			t.Fatalf("SQLExecPlanBounds missing additive property %s", prop)
		}
	}
	throttle := doc.Components.Schemas["SQLExecThrottleState"].Value
	for _, prop := range []string{
		"batchDurationMs", "threadsRunning", "maxThreadsRunning", "aimdAction",
		"rowsArchived", "rowsDeleted", "estimatedTotalRows", "etaSeconds",
	} {
		if throttle.Properties[prop] == nil {
			t.Fatalf("SQLExecThrottleState missing additive property %s", prop)
		}
	}
	aimdEnum := throttle.Properties["aimdAction"].Value.Enum
	wantAIMD := []any{"increase", "decrease", "hold"}
	if !slices.Equal(aimdEnum, wantAIMD) {
		t.Fatalf("SQLExecThrottleState.aimdAction enum = %v, want %v", aimdEnum, wantAIMD)
	}
	reasonProp := throttle.Properties["throttleReason"]
	if reasonProp == nil || reasonProp.Ref != "#/components/schemas/SQLExecThrottleReason" || reasonProp.Value == nil {
		t.Fatalf("SQLExecThrottleState.throttleReason must reference #/components/schemas/SQLExecThrottleReason, got %+v", reasonProp)
	}
	wantReasons := model.ValidSQLExecThrottleReasons()
	if len(reasonProp.Value.Enum) != len(wantReasons) {
		t.Fatalf("SQLExecThrottleState.throttleReason enum len = %d, want %d", len(reasonProp.Value.Enum), len(wantReasons))
	}
	for _, r := range wantReasons {
		if !slices.Contains(reasonProp.Value.Enum, any(r)) {
			t.Fatalf("SQLExecThrottleState.throttleReason enum %v missing %q", reasonProp.Value.Enum, r)
		}
	}

	// 7. Verify explicit JSON null serialization on nullable Go model fields matching OpenAPI required arrays.
	unlockedRaw, err := json.Marshal(model.DBClusterMaintenanceLockResponse{
		ResourceID:        22,
		ClusterLockKey:    "instance:22",
		ClusterKeySource:  model.ClusterKeySourceStandaloneInstance,
		MemberResourceIDs: []uint64{22},
		Locked:            false,
	})
	if err != nil || !strings.Contains(string(unlockedRaw), `"lock":null`) {
		t.Fatalf("unlocked DBClusterMaintenanceLockResponse must serialize lock:null; raw=%s err=%v", string(unlockedRaw), err)
	}

	now := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	restrictedRaw, err := json.Marshal(model.DBClusterMaintenanceLockView{
		ID:               1,
		ClusterLockKey:   "cluster:10",
		LockState:        model.ClusterLockStateUnknownHeld,
		ExecutionMode:    model.SQLExecModeThrottledArchive,
		AcquiredAt:       now,
		UpdatedAt:        now,
		HolderRestricted: true,
	})
	if err != nil {
		t.Fatalf("marshal restricted DBClusterMaintenanceLockView: %v", err)
	}
	for _, wantNull := range []string{
		`"holderExecutionId":null`,
		`"holderExecutionKey":null`,
		`"holderChangeRequestId":null`,
		`"holderChangeKey":null`,
		`"holderTargetResourceId":null`,
		`"holderTargetDisplayName":null`,
		`"holderRestricted":true`,
	} {
		if !strings.Contains(string(restrictedRaw), wantNull) {
			t.Fatalf("restricted DBClusterMaintenanceLockView missing %s; raw=%s", wantNull, string(restrictedRaw))
		}
	}

	orphanRaw, err := json.Marshal(model.DBGhostOrphanItem{
		DatabaseName:       "shop_demo",
		TableName:          "_orders_gho",
		BaseTableName:      "orders",
		Suffix:             model.GhostOrphanSuffixGHO,
		EstimatedRows:      100,
		SizeBytes:          16384,
		IdleHours:          36.5,
		CooldownSatisfied:  true,
		EligibleForCleanup: true,
	})
	if err != nil {
		t.Fatalf("marshal DBGhostOrphanItem: %v", err)
	}
	for _, wantNull := range []string{
		`"createdAt":null`,
		`"updatedAt":null`,
		`"activeMigrationReason":null`,
		`"ineligibleReason":null`,
	} {
		if !strings.Contains(string(orphanRaw), wantNull) {
			t.Fatalf("DBGhostOrphanItem missing %s; raw=%s", wantNull, string(orphanRaw))
		}
	}
}
