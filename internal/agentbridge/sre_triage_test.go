package agentbridge

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestIncidentTriageActionAndContextValidation(t *testing.T) {
	if err := ValidateAction(ActionIncidentTriage); err != nil {
		t.Fatalf("ValidateAction(incident_triage) = %v", err)
	}
	if err := ValidateContextKind(ContextKindIncident); err != nil {
		t.Fatalf("ValidateContextKind(incident) = %v", err)
	}

	// Valid incident context envelope.
	validEnv := json.RawMessage(`{"schema":"controlhub.agent-context/v1","kind":"incident","incidentId":42,"subject":{"incidentId":42,"severity":"p1"}}`)
	if err := ValidateContextEnvelope(ActionIncidentTriage, validEnv); err != nil {
		t.Fatalf("valid incident context rejected: %v", err)
	}

	// Invalid incident contexts fail closed.
	invalidEnvs := []struct {
		name   string
		action Action
		raw    string
	}{
		{"wrong action for incident kind", ActionQueryAssist, `{"schema":"controlhub.agent-context/v1","kind":"incident","incidentId":42}`},
		{"wrong kind for incident_triage", ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"topology","rootResourceId":1}`},
		{"zero incidentId", ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"incident","incidentId":0}`},
		{"string incidentId", ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"incident","incidentId":"42"}`},
		{"displayName leak in subject", ActionIncidentTriage, `{"schema":"controlhub.agent-context/v1","kind":"incident","subject":{"incidentId":42,"displayName":"prod-db"}}`},
	}
	for _, tc := range invalidEnvs {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateContextEnvelope(tc.action, json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Least-privilege MCP tool allowlist for incident_triage.
	tools := MCPToolsForAction(ActionIncidentTriage)
	for _, required := range []string{
		"list_incidents", "get_incident", "get_incident_forensics", "get_db_workload_attribution",
		"get_db_health_profile", "get_db_maintenance_status", "get_table_lifecycle_timeline", "get_blast_radius",
		"list_changes", "get_change", "run_change_preflight", "list_governance_windows",
		"list_runbooks", "get_runbook", "dry_run_runbook",
		"get_sre_metrics", "list_service_slos", "list_discovery_runs",
		"get_postmortem_draft", "save_postmortem_draft",
	} {
		if !slices.Contains(tools, required) {
			t.Fatalf("MCPToolsForAction(incident_triage) missing %q: %v", required, tools)
		}
	}
	for _, forbidden := range []string{
		"run_readonly_query", "search_redis_keys", "describe_table",
		"promote_postmortem_draft", "execute_runbook", "approve_change",
	} {
		if slices.Contains(tools, forbidden) {
			t.Fatalf("MCPToolsForAction(incident_triage) must NOT include %q", forbidden)
		}
	}

	instr := BuildActionDeveloperInstructions(ActionIncidentTriage, "controlhub")
	if !strings.Contains(instr, "incident_triage") || !strings.Contains(instr, "save_postmortem_draft") {
		t.Fatalf("unexpected incident_triage developer instructions: %q", instr)
	}
}
