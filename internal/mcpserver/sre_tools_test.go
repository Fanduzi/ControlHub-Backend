package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

func TestSREToolsEndToEndAndLeastPrivilegeCeiling(t *testing.T) {
	const token = "chmp_sre_tools_test_token"
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"bad token"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/incidents":
			_ = json.NewEncoder(w).Encode(model.IncidentListResponse{
				Items:    []model.Incident{{ID: 11, IncidentKey: "INC-000011", Title: "High error rate", Severity: "p1", Status: "triggered", Source: "alert"}},
				PageInfo: model.NewPageInfo(1, 20, 1),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/incidents/11":
			_ = json.NewEncoder(w).Encode(model.IncidentDetail{
				Incident:           model.Incident{ID: 11, IncidentKey: "INC-000011", Title: "High error rate", Severity: "p1", Status: "triggered", Source: "alert"},
				Alerts:             []model.IncidentAlert{},
				Timeline:           []model.IncidentTimelineEvent{},
				DeploymentReceipts: []model.DeploymentReceipt{},
				LinkedResources:    []model.IncidentInvestigationSummary{},
				Links:              []model.IncidentLink{},
				SuggestedRunbooks:  []model.SuggestedRunbookSummary{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/incidents/11/forensics":
			_ = json.NewEncoder(w).Encode(model.IncidentForensicsResponse{
				IncidentID: 11,
				History:    []model.IncidentForensicsHistoryItem{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/databases/42/workload":
			if r.URL.Query().Get("refresh") != "" {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"validation_failed","message":"mcp must not request live refresh"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(model.DBWorkloadAttributionResponse{
				ResourceID: 42, ResourceName: "Shop Demo MySQL", Engine: "mysql", TargetGeneration: 1,
				Window: "1h", From: now.Add(-time.Hour), To: now, Op: "write", Metric: "rows_affected",
				CapabilityStatus: model.DBWorkloadCapAvailable,
				Series:           []model.DBWorkloadTableSeries{}, ReplicationLagSeries: []model.DBWorkloadReplicationLagPoint{},
				TimelineMarkers: []model.DBWorkloadTimelineMarker{}, Tables: []model.DBWorkloadTableSummary{}, ReplicationLagCulprits: []model.DBWorkloadLagCulprit{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/resources/42/blast-radius":
			_ = json.NewEncoder(w).Encode(model.BlastRadiusResponse{
				RootResourceID:   42,
				Depth:            3,
				ImpactedServices: []model.BlastRadiusImpactedService{},
				ImpactedTeams:    []model.BlastRadiusImpactedTeam{},
				Nodes:            []model.BlastRadiusNode{},
				Edges:            []model.BlastRadiusEdge{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/databases/42/health-profile":
			score := 76
			resp := model.DBHealthProfileResponse{
				ResourceID: 42, ResourceName: "Shop Demo MySQL", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
				CapturedAt: &now, CapabilityStatus: model.DBHealthCapAvailable, OverallScore: &score, Grade: model.DBHealthGradeC,
				PolicyScopeKey: model.DBHealthPolicyScopeDefault, PolicyVersion: 1,
			}
			model.NormalizeDBHealthProfileResponse(&resp)
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodGet && r.URL.Path == "/databases/42/tables/lifecycle":
			tbl := r.URL.Query().Get("table")
			if tbl == "" {
				tbl = "orders"
			}
			resp := model.DBTableLifecycleResponse{
				ResourceID: 42, ResourceName: "Shop Demo MySQL", Engine: model.DBDiagEngineMySQL, TargetGeneration: 1,
				DatabaseName: "shop_demo", TableName: tbl, Days: 14, CapabilityStatus: model.DBHealthCapAvailable,
			}
			model.NormalizeDBTableLifecycleResponse(&resp)
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodGet && r.URL.Path == "/databases/42/maintenance-lock":
			_ = json.NewEncoder(w).Encode(model.DBClusterMaintenanceLockResponse{
				ResourceID:        42,
				ClusterLockKey:    "cluster:10",
				ClusterKeySource:  model.ClusterKeySourceDatabaseCluster,
				MemberResourceIDs: []uint64{42, 43},
				Locked:            false,
			})
		case r.Method == http.MethodGet && r.URL.Path == "/changes":
			_ = json.NewEncoder(w).Encode(model.ChangeRequestListResponse{
				Items:    []model.ChangeRequest{{ID: 21, ChangeKey: "CHG-000021", Title: "Deploy payments", Status: "approved"}},
				PageInfo: model.NewPageInfo(1, 20, 1),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/changes/21":
			_ = json.NewEncoder(w).Encode(model.ChangeRequest{ID: 21, ChangeKey: "CHG-000021", Title: "Deploy payments", Status: "approved"})
		case r.Method == http.MethodGet && r.URL.Path == "/governance-windows":
			_ = json.NewEncoder(w).Encode(model.GovernanceWindowListResponse{Items: []model.GovernanceWindow{{ID: 31, WindowKind: "change_freeze", Name: "Holiday Freeze"}}})
		case r.Method == http.MethodGet && r.URL.Path == "/changes/21/preflight":
			_ = json.NewEncoder(w).Encode(model.ChangePreflightResult{
				ChangeRequestID: 21,
				ChangeKey:       "CHG-000021",
				Verdict:         model.PreflightStatusGreen,
				DurationMs:      42,
				EvaluatedAt:     now,
				Checks:          []model.ChangePreflightCheckItem{{CheckKey: model.PreflightCheckSQLStaticAudit, Status: model.PreflightStatusGreen, Severity: model.PreflightSeverityInfo, DetailCode: "clean"}},
				AffectedOwners:  []model.ChangePreflightAffectedOwner{},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/runbooks":
			_ = json.NewEncoder(w).Encode(model.RunbookListResponse{
				Items:    []model.Runbook{{ID: 41, Slug: "restart-orders", Name: "Restart Orders"}},
				PageInfo: model.NewPageInfo(1, 20, 1),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/runbooks/41":
			_ = json.NewEncoder(w).Encode(model.RunbookDetail{Runbook: model.Runbook{ID: 41, Slug: "restart-orders", Name: "Restart Orders"}, Versions: []model.RunbookVersion{}})
		case r.Method == http.MethodPost && r.URL.Path == "/runbooks/41/dry-run":
			_ = json.NewEncoder(w).Encode(model.RunbookDryRunResponse{
				RunbookID:             41,
				RunbookSlug:           "restart-orders",
				RunbookVersion:        1,
				ActionKind:            model.RunbookActionSOPOnly,
				ActiveBlockingFreezes: []model.GovernanceWindowSummary{},
				ActionPreview:         map[string]any{"actionKind": model.RunbookActionSOPOnly},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/ops/metrics/sre":
			_ = json.NewEncoder(w).Encode(model.SREMetricsResponse{Window: "30d", From: now.Add(-30 * 24 * time.Hour), To: now})
		case r.Method == http.MethodGet && r.URL.Path == "/ops/slos":
			_ = json.NewEncoder(w).Encode(model.ServiceSLOListResponse{
				Items:    []model.ServiceSLOWithEvaluation{{ServiceSLO: model.ServiceSLO{ID: 51, ResourceID: 42, Name: "API Avail", SLIKind: model.SLIKindProbeAvailability, TargetValue: 99.9, WindowDays: 30}}},
				PageInfo: model.NewPageInfo(1, 20, 1),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/ops/discovery-runs":
			_ = json.NewEncoder(w).Encode(model.DiscoveryRunListResponse{
				Items:    []model.DiscoveryRun{{ID: 61, Source: "k8s", Status: "completed"}},
				PageInfo: model.NewPageInfo(1, 20, 1),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/incidents/11/postmortem-draft":
			_ = json.NewEncoder(w).Encode(model.PostmortemDraft{
				ID: 71, IncidentID: 11, OwnerUserID: 7, Summary: "Initial RCA", Status: model.PostmortemDraftStatusDraft, CreatedAt: now, UpdatedAt: now,
			})
		case r.Method == http.MethodPut && r.URL.Path == "/incidents/11/postmortem-draft":
			_ = json.NewEncoder(w).Encode(model.PostmortemDraft{
				ID: 71, IncidentID: 11, OwnerUserID: 7, Summary: "Updated RCA", RootCause: "Pool exhaustion", ActionItems: "Tune pool", Status: model.PostmortemDraftStatusDraft, CreatedAt: now, UpdatedAt: now,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not_found","message":"unexpected path"}`))
		}
	}))
	t.Cleanup(srv.Close)

	up, err := NewUpstream(srv.URL, token, true)
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	cases := []struct {
		name    string
		args    map[string]any
		wantSub string
	}{
		{"list_incidents", map[string]any{"status": "triggered", "severity": "p1"}, `"INC-000011"`},
		{"get_incident", map[string]any{"incidentId": 11}, `"/incidents/11"`},
		{"get_incident_forensics", map[string]any{"incidentId": 11, "snapshotId": 101}, `"incidentId":11`},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "window": "1h", "op": "write", "metric": "rows_affected", "limit": 10}, `"/databases/42/diagnostics?tab=workload"`},
		{"get_db_health_profile", map[string]any{"resourceId": 42}, `"/databases/42/diagnostics?tab=health"`},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "database": "shop_demo", "table": "orders", "days": 14, "eventType": "schema_change"}, `panel=lifecycle`},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": strings.Repeat("表", 43)}, strings.Repeat("表", 43)},
		{"get_db_maintenance_status", map[string]any{"resourceId": 42}, `"/databases/42/diagnostics?tab=maintenance"`},
		{"get_blast_radius", map[string]any{"resourceId": 42, "depth": 3}, `"rootResourceId":42`},
		{"list_changes", map[string]any{"status": "approved"}, `"CHG-000021"`},
		{"get_change", map[string]any{"changeId": 21}, `"/changes/21"`},
		{"run_change_preflight", map[string]any{"changeId": 21}, `"verdict":"green"`},
		{"list_governance_windows", map[string]any{"activeOnly": true}, `"Holiday Freeze"`},
		{"list_runbooks", map[string]any{"status": "published"}, `"restart-orders"`},
		{"get_runbook", map[string]any{"runbookId": 41}, `"/runbooks/41"`},
		{"dry_run_runbook", map[string]any{"runbookId": 41}, `"runbookSlug":"restart-orders"`},
		{"get_sre_metrics", map[string]any{"window": "30d"}, `"window":"30d"`},
		{"list_service_slos", map[string]any{"sliKind": "probe_availability"}, `"API Avail"`},
		{"list_discovery_runs", map[string]any{"source": "k8s"}, `"source":"k8s"`},
		{"get_postmortem_draft", map[string]any{"incidentId": 11}, `"Initial RCA"`},
		{"save_postmortem_draft", map[string]any{"incidentId": 11, "summary": "Updated RCA", "rootCause": "Pool exhaustion", "actionItems": "Tune pool"}, `"Updated RCA"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			txt, isErr := callToolText(t, cs, tc.name, tc.args)
			if isErr {
				t.Fatalf("%s returned error: %s", tc.name, txt)
			}
			if !strings.Contains(txt, tc.wantSub) {
				t.Fatalf("%s output = %s, want substring %q", tc.name, txt, tc.wantSub)
			}
		})
	}

	// Verify ZERO mutating, approval, execute, promote, or prod-SQL tools exist in knownFullTools.
	for _, forbidden := range []string{
		"acknowledge_incident", "resolve_incident", "promote_postmortem_draft",
		"approve_change", "execute_runbook", "approve_runbook_execution",
		"create_service_slo", "delete_service_slo", "controlhub_api",
	} {
		if _, ok := knownFullTools[forbidden]; ok {
			t.Fatalf("forbidden mutating/raw tool %q must NEVER be registered", forbidden)
		}
		if _, err := ParseAllowedToolsEnv(forbidden); err == nil {
			t.Fatalf("ParseAllowedToolsEnv(%q) must fail closed", forbidden)
		}
	}
}

func TestSRETools_ForensicsAndWorkloadStrictValidationZeroHTTPRequests(t *testing.T) {
	const token = "chmp_sre_strict_validation_token"
	var httpCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	up, err := NewUpstream(srv.URL, token, true)
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	cs := connectInMemory(t, NewFullServer(up))

	// Verify published JSON input schemas carry exact minimum, maximum, and enum bounds.
	listed, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	schemas := make(map[string]map[string]any, len(listed.Tools))
	for _, tool := range listed.Tools {
		raw, _ := json.Marshal(tool.InputSchema)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		schemas[tool.Name] = m
	}
	forensicsProps := schemas["get_incident_forensics"]["properties"].(map[string]any)
	if forensicsProps["snapshotId"].(map[string]any)["minimum"] != float64(1) {
		t.Fatalf("get_incident_forensics.snapshotId must publish minimum=1, got %+v", forensicsProps["snapshotId"])
	}
	wlProps := schemas["get_db_workload_attribution"]["properties"].(map[string]any)
	if wlProps["limit"].(map[string]any)["minimum"] != float64(1) || wlProps["limit"].(map[string]any)["maximum"] != float64(50) {
		t.Fatalf("get_db_workload_attribution.limit must publish 1..50 bounds, got %+v", wlProps["limit"])
	}
	for _, field := range []string{"window", "op", "metric"} {
		if _, ok := wlProps[field].(map[string]any)["enum"]; !ok {
			t.Fatalf("get_db_workload_attribution.%s must publish closed enum, got %+v", field, wlProps[field])
		}
	}

	// Verify rejected explicit zero, out-of-range, and invalid enum args fail BEFORE any HTTP call.
	rejected := []struct {
		tool string
		args map[string]any
	}{
		{"get_incident_forensics", map[string]any{"incidentId": 0}},
		{"get_incident_forensics", map[string]any{"incidentId": 11, "snapshotId": 0}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 0}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "limit": 0}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "limit": 51}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "limit": -5}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "window": "custom"}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "window": ""}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "op": "truncate"}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "metric": "cpu"}},
		{"get_db_workload_attribution", map[string]any{"resourceId": 42, "table": ""}},
		{"get_db_health_profile", map[string]any{"resourceId": 0}},
		{"get_db_health_profile", map[string]any{"resourceId": nil}},
		{"get_db_maintenance_status", map[string]any{"resourceId": 0}},
		{"get_db_maintenance_status", map[string]any{"resourceId": nil}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 0, "table": "orders"}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": nil, "table": "orders"}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": ""}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": nil}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": strings.Repeat("表", 129)}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "database": ""}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "database": nil}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "days": 0}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "days": 91}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "days": nil}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "eventType": ""}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "eventType": nil}},
		{"get_table_lifecycle_timeline", map[string]any{"resourceId": 42, "table": "orders", "eventType": "invalid_kind"}},
	}
	for _, tc := range rejected {
		txt, isErr := callToolText(t, cs, tc.tool, tc.args)
		if !isErr {
			t.Fatalf("%s(%+v) unexpectedly succeeded: %s", tc.tool, tc.args, txt)
		}
	}
	if httpCalls.Load() != 0 {
		t.Fatalf("rejected MCP calls sent %d HTTP requests, want 0", httpCalls.Load())
	}
}
