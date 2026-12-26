package openapi_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1230PreflightApprovalWorkflowsAndScheduledExecContract(t *testing.T) {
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

	// 2. Read-only Pre-Flight routes admit bearerAuth + personal ops:read machineCredential.
	for _, rt := range []struct {
		path     string
		statuses []string
	}{
		{"/changes/{id}/preflight", []string{"200", "400", "401", "403", "404", "429", "502"}},
		{"/changes/{id}/preflight/history", []string{"200", "400", "401", "403", "404", "429", "502"}},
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

	// 3. Operator-session-only mutations, stage rollup, admin approval workflows, and scheduled execution.
	for _, rt := range []struct {
		method   string
		path     string
		statuses []string
	}{
		{"POST", "/changes/{id}/preflight", []string{"201", "400", "401", "403", "404"}},
		{"GET", "/sql-rollouts/{id}/stages/{stageOrdinal}/preflight", []string{"200", "400", "401", "403", "404"}},
		{"GET", "/admin/approval-workflows", []string{"200", "400", "401", "403"}},
		{"POST", "/admin/approval-workflows", []string{"201", "400", "401", "403", "404", "409"}},
		{"PUT", "/admin/approval-workflows/{id}", []string{"200", "400", "401", "403", "404", "409"}},
		{"DELETE", "/admin/approval-workflows/{id}", []string{"204", "400", "401", "403", "404"}},
		{"POST", "/changes/{id}/execution/schedule", []string{"200", "400", "401", "403", "404", "409"}},
		{"POST", "/changes/{id}/execution/schedule/cancel", []string{"200", "400", "401", "403", "404", "409"}},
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

	// 4. Verify closed enums match the shared contract byte-for-byte.
	wantEnums := map[string][]any{
		"PreflightStatus": {"green", "yellow", "red", "gray"},
		"PreflightCheckKey": {
			"sql_static_audit",
			"readonly_impact",
			"governance_windows",
			"active_incidents",
			"runtime_health",
			"cluster_conflicts",
			"table_write_peak",
			"blast_radius",
		},
		"PreflightCheckSeverity":       {"hard_block", "warning", "info", "unknown"},
		"ApprovalWorkflowTicketKind":   {"change_request", "data_export", "query_access"},
		"ApprovalWorkflowApproverKind": {"team_lead", "team_member", "admin"},
		"ApprovalWorkflowStepStatus":   {"pending", "approved", "rejected", "skipped"},
		"ChangeScheduleStatus":         {"none", "armed", "held_freeze", "held_lag", "held_busy", "dispatched", "cancelled"},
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

	// 5. Verify strict additionalProperties: false on all v1.23.0 schemas.
	for _, name := range []string{
		"ChangePreflightCheckItem", "ChangePreflightAffectedOwner", "ChangePreflightResult", "ChangePreflightHistoryResponse",
		"SQLRolloutStagePreflightTargetItem", "SQLRolloutStagePreflightResponse",
		"ApprovalWorkflowStageConfig", "ApprovalWorkflowPolicy", "ApprovalWorkflowPolicyListResponse", "ApprovalWorkflowPolicyUpsertRequest",
		"ApprovalWorkflowStep", "ApprovalWorkflowProgress",
		"ChangeScheduledExecutionSummary", "ChangeSQLExecutionScheduleRequest", "ChangeSQLExecutionScheduleCancelRequest",
	} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if s.Value.AdditionalProperties.Has == nil || *s.Value.AdditionalProperties.Has {
			t.Fatalf("%s must enforce additionalProperties: false", name)
		}
	}

	// 6. Verify additive fields on existing ticket and approve/reject schemas.
	cr := doc.Components.Schemas["ChangeRequest"].Value
	for _, prop := range []string{"approvalWorkflow", "scheduledExecution", "rolloutRunId"} {
		if cr.Properties[prop] == nil {
			t.Fatalf("ChangeRequest missing additive property %s", prop)
		}
	}
	if doc.Components.Schemas["ChangeScheduledExecutionSummary"].Value.Properties["expectedPlanSha256"] == nil {
		t.Fatal("ChangeScheduledExecutionSummary missing additive property expectedPlanSha256")
	}
	for _, schemaName := range []string{"ApprovalWorkflowPolicy", "ApprovalWorkflowPolicyUpsertRequest"} {
		prio := doc.Components.Schemas[schemaName].Value.Properties["priority"].Value
		if prio.Max == nil || int(*prio.Max) != model.MaxApprovalWorkflowPriority || model.MaxApprovalWorkflowPriority != 10000 {
			t.Fatalf("%s priority max = %v, Go MaxApprovalWorkflowPriority = %d, want 10000", schemaName, prio.Max, model.MaxApprovalWorkflowPriority)
		}
	}
	// Verify ApprovalWorkflowStep always serializes required decisionNote even when empty.
	stepRaw, err := json.Marshal(model.ApprovalWorkflowStep{
		ID: 1, WorkflowRound: 1, StageOrder: 1, StageLabel: "Lead",
		ApproverKind: model.ApprovalApproverKindTeamLead, Status: model.ApprovalStepStatusPending,
	})
	if err != nil || !strings.Contains(string(stepRaw), `"decisionNote":""`) {
		t.Fatalf("ApprovalWorkflowStep must serialize decisionNote matching OAS required; raw=%s err=%v", string(stepRaw), err)
	}
	for _, schemaName := range []string{"DataExportTicket", "QueryAccessRequest"} {
		if doc.Components.Schemas[schemaName].Value.Properties["approvalWorkflow"] == nil {
			t.Fatalf("%s missing additive property approvalWorkflow", schemaName)
		}
	}
	for _, schemaName := range []string{
		"ChangeRequestApproveRequest", "ChangeRequestRejectRequest",
		"DataExportApproveRequest", "DataExportDecisionRequest",
		"ApproveQueryAccessRequestBody", "RejectQueryAccessRequestBody",
	} {
		if doc.Components.Schemas[schemaName].Value.Properties["expectedStageOrder"] == nil {
			t.Fatalf("%s missing additive property expectedStageOrder", schemaName)
		}
		if doc.Components.Schemas[schemaName].Value.Properties["expectedWorkflowRound"] == nil {
			t.Fatalf("%s missing additive property expectedWorkflowRound", schemaName)
		}
	}

	// 7. Verify GET /query-access-requests accepts scope=approvable.
	listQAR := operationAt(t, doc, "/query-access-requests", "GET")
	foundApprovable := false
	for _, p := range listQAR.Parameters {
		if p.Value != nil && p.Value.Name == "scope" && containsEnum(p.Value.Schema.Value.Enum, "approvable") {
			foundApprovable = true
		}
	}
	if !foundApprovable {
		t.Fatal("GET /query-access-requests scope query parameter missing enum value approvable")
	}
}
