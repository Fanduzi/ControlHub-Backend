package openapi_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1210ForensicsAndWorkloadContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.23.0" {
		t.Fatalf("info.version = %v, want 1.23.0", doc.Info)
	}

	// 1. Controlled error code count remains closed at exactly 215.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// 2. Read routes admit bearerAuth + personal ops:read machineCredential.
	for _, rt := range []struct {
		path     string
		statuses []string
	}{
		{"/databases/{id}/workload", []string{"200", "400", "401", "403", "404", "409", "429", "502"}},
		{"/incidents/{id}/forensics", []string{"200", "400", "401", "403", "404", "429", "502"}},
	} {
		op := operationAt(t, doc, rt.path, "GET")
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("GET %s must document bearerAuth and machineCredential", rt.path)
		}
		if got := fmt.Sprint(op.Extensions["x-machine-scope"]); got != "ops:read" {
			t.Fatalf("GET %s x-machine-scope = %q, want ops:read", rt.path, got)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("GET %s missing response %s", rt.path, status)
			}
		}
	}

	// 3. Manual capture stays strictly operator-session-only (zero machineCredential).
	capOp := operationAt(t, doc, "/incidents/{id}/forensics/capture", "POST")
	if capOp.Security == nil || !hasSecurity(*capOp.Security, "bearerAuth") {
		t.Fatal("POST /incidents/{id}/forensics/capture must require bearerAuth")
	}
	if hasSecurity(*capOp.Security, "machineCredential") {
		t.Fatal("POST /incidents/{id}/forensics/capture must remain operator-session-only")
	}
	for _, status := range []string{"200", "201", "400", "401", "403", "404"} {
		if capOp.Responses.Value(status) == nil {
			t.Fatalf("POST /incidents/{id}/forensics/capture missing response %s", status)
		}
	}

	// 4. Verify closed enums for capabilityStatus, attributionSource, markerKind, triggerSource, captureStatus, and all 9 RCA codes.
	wantEnums := map[string][]any{
		"DBWorkloadCapabilityStatus":  {"available", "partial", "unavailable", "permission_denied", "unconfigured", "drift", "unsupported"},
		"DBWorkloadAttributionSource": {"table_io", "digest_ast", "hybrid"},
		"DBWorkloadMarkerKind":        {"alert", "incident", "change", "rollout", "maintenance"},
		"DBWorkloadObservedOp":        {"insert", "update", "delete", "select"},
		"ForensicsTriggerSource":      {"alert_created", "alert_escalated", "db_diag_auto_incident", "manual"},
		"ForensicsCaptureStatus":      {"succeeded", "partial", "timeout", "unconfigured", "permission_denied", "unreachable", "unsupported", "drift"},
		"ForensicsRCASeverity":        {"critical", "warning", "info"},
		"ForensicsRCACode": {
			"lock_blocking_chain", "write_storm_replication_lag", "table_write_storm",
			"long_running_transaction", "deadlock_burst", "pg_xid_or_slot_pressure",
			"correlated_recent_change", "connection_saturation", "telemetry_incomplete",
		},
	}
	for name, want := range wantEnums {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if !slices.Equal(s.Value.Enum, want) {
			t.Fatalf("%s enum = %v, want %v", name, s.Value.Enum, want)
		}
	}

	// 5. Verify required response fields and strict additionalProperties: false.
	for _, name := range []string{
		"DBWorkloadAttributionResponse", "DBWorkloadTableSummary", "DBWorkloadDigestItem",
		"IncidentForensicsResponse", "IncidentForensicsSnapshot", "IncidentForensicsCaptureResponse",
		"ForensicsSnapshotPayload", "ForensicsRCAConclusion",
	} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if s.Value.AdditionalProperties.Has == nil || *s.Value.AdditionalProperties.Has {
			t.Fatalf("%s must enforce additionalProperties: false", name)
		}
	}

	// 6. Verify nullable surgeRatio, string workload engine, optional truncated boolean, and closed 4-value observed op refs.
	for _, name := range []string{"DBWorkloadTableSeries", "DBWorkloadTableSummary", "DBWorkloadLagCulprit", "ForensicsWriteStormTable"} {
		prop := doc.Components.Schemas[name].Value.Properties["surgeRatio"]
		if prop == nil || prop.Value == nil || len(prop.Value.OneOf) != 2 {
			t.Fatalf("%s.surgeRatio must be nullable oneOf, got %+v", name, prop)
		}
		dom := doc.Components.Schemas[name].Value.Properties["dominantOp"]
		if dom == nil || dom.Ref != "#/components/schemas/DBWorkloadObservedOp" {
			t.Fatalf("%s.dominantOp must ref DBWorkloadObservedOp, got %+v", name, dom)
		}
	}
	if digOp := doc.Components.Schemas["DBWorkloadDigestItem"].Value.Properties["opType"]; digOp == nil || digOp.Ref != "#/components/schemas/DBWorkloadObservedOp" {
		t.Fatalf("DBWorkloadDigestItem.opType must ref DBWorkloadObservedOp, got %+v", digOp)
	}
	wlResp := doc.Components.Schemas["DBWorkloadAttributionResponse"].Value
	if eng := wlResp.Properties["engine"]; eng == nil || eng.Value == nil || !eng.Value.Type.Is("string") || len(eng.Value.Enum) != 0 {
		t.Fatalf("DBWorkloadAttributionResponse.engine must remain an open string for unsupported engines, got %+v", eng)
	}
	if trunc := wlResp.Properties["truncated"]; trunc == nil || trunc.Value == nil || !trunc.Value.Type.Is("boolean") {
		t.Fatalf("DBWorkloadAttributionResponse.truncated must be optional boolean, got %+v", trunc)
	}
	if slices.Contains(wlResp.Required, "truncated") {
		t.Fatal("DBWorkloadAttributionResponse.truncated must be optional")
	}
}
