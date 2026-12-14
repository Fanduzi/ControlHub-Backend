package metrics

import (
	"bytes"
	"strings"
	"testing"
)

func TestV110Metrics_BoundedCardinalityAndDeterministicExposition(t *testing.T) {
	reg := NewRegistry("1.10.0")
	reg.RecordSchemaDiff("mysql", "succeeded")
	reg.RecordSchemaDiff("postgres", "truncated")
	reg.RecordSchemaDiff("mariadb", "created_change")
	reg.RecordSchemaDiff("unknown-engine-drop-table", "unknown-outcome") // normalizes to unknown / error

	reg.RecordDisclosureDiscovery("tidb", "scanned")
	reg.RecordDisclosureDiscovery("postgresql", "applied")
	reg.RecordDisclosureDiscovery("percona", "error")

	reg.RecordGitOpsWebhook("github_actions", "ingested")
	reg.RecordGitOpsWebhook("gitlab_ci", "unauthorized")
	reg.RecordGitOpsWebhook("untrusted-provider", "duplicate") // normalizes to generic / duplicate

	reg.RecordRolloutRun("created")
	reg.RecordRolloutRun("stage_executed")
	reg.RecordRolloutRun("failed")
	reg.RecordRolloutRun("completed")
	reg.RecordRolloutRun("invalid_label") // ignored safely

	reg.RecordMCPGovernedAction("sql_draft", "succeeded")
	reg.RecordMCPGovernedAction("disclosure_explain", "denied")
	reg.RecordMCPGovernedAction("query_access_request", "rate_limited")
	reg.RecordMCPGovernedAction("invalid_action", "succeeded") // ignored safely

	var b1, b2 strings.Builder
	reg.v110.writePrometheus(&b1)
	reg.v110.writePrometheus(&b2)
	if b1.String() != b2.String() {
		t.Fatal("v110.writePrometheus output is not deterministic across consecutive scrapes")
	}

	var buf1 bytes.Buffer
	reg.WritePrometheus(&buf1)
	text := buf1.String()

	for _, want := range []string{
		`controlhub_schema_diff_total{engine_family="mysql",outcome="succeeded"} 1`,
		`controlhub_schema_diff_total{engine_family="mysql",outcome="created_change"} 1`,
		`controlhub_schema_diff_total{engine_family="unknown",outcome="error"} 1`,
		`controlhub_schema_diff_total{engine_family="postgresql",outcome="truncated"} 1`,
		`controlhub_disclosure_discovery_total{engine="tidb",action="scanned"} 1`,
		`controlhub_disclosure_discovery_total{engine="postgresql",action="applied"} 1`,
		`controlhub_disclosure_discovery_total{engine="mysql",action="error"} 1`,
		`controlhub_gitops_webhooks_total{provider="github_actions",outcome="ingested"} 1`,
		`controlhub_gitops_webhooks_total{provider="gitlab_ci",outcome="unauthorized"} 1`,
		`controlhub_gitops_webhooks_total{provider="generic",outcome="duplicate"} 1`,
		`controlhub_rollout_runs_total{outcome="created"} 1`,
		`controlhub_rollout_runs_total{outcome="stage_executed"} 1`,
		`controlhub_rollout_runs_total{outcome="failed"} 1`,
		`controlhub_rollout_runs_total{outcome="completed"} 1`,
		`controlhub_mcp_governed_actions_total{action="sql_draft",outcome="succeeded"} 1`,
		`controlhub_mcp_governed_actions_total{action="disclosure_explain",outcome="denied"} 1`,
		`controlhub_mcp_governed_actions_total{action="query_access_request",outcome="rate_limited"} 1`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing expected metric line %q in:\n%s", want, text)
		}
	}
	for _, forbidden := range []string{"unknown-engine-drop-table", "untrusted-provider", "invalid_label", "invalid_action"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("unbounded label %q leaked into Prometheus exposition", forbidden)
		}
	}

	// Nil registry safety.
	var nilReg *Registry
	nilReg.RecordSchemaDiff("mysql", "succeeded")
	nilReg.RecordDisclosureDiscovery("mysql", "scanned")
	nilReg.RecordGitOpsWebhook("generic", "ingested")
	nilReg.RecordRolloutRun("created")
	nilReg.RecordMCPGovernedAction("sql_draft", "succeeded")
}
