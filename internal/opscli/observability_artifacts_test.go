package opscli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/oasdiff/yaml"

	"github.com/fan/controlhub/internal/metrics"
)

var forbiddenHighCardinalityLabels = []string{
	"resource_id",
	"database_name",
	"execution_key",
	"runner_key",
	"user_id",
	"team_id",
	"environment_id",
	"key_id",
	"incident_key",
	"change_key",
	"integration_key",
	"callback_key",
	"error_message",
}

// exportedControlHubMetricSchemas captures every controlhub_* metric name and
// its exact emitted label keys directly from live metrics.Registry.WritePrometheus().
func exportedControlHubMetricSchemas(t *testing.T) (string, map[string]map[string]struct{}) {
	t.Helper()
	zero := func() int64 { return 0 }
	reg := metrics.NewRegistry("1.10.0").
		WithDBStats(stubDeployDBStats{}).
		WithAuditCounters(zero, zero, zero).
		WithWebhookCounters(zero, zero, zero)
	reg.ObserveHTTP("GET", "/resources", 200, 15*time.Millisecond)

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	text := buf.String()

	lineRe := regexp.MustCompile(`^(controlhub_[a-zA-Z0-9_]+)(?:\{([^}]*)\})?\s+`)
	labelKeyRe := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)="`)
	schemas := make(map[string]map[string]struct{})

	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := lineRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		metricName := m[1]
		if _, ok := schemas[metricName]; !ok {
			schemas[metricName] = make(map[string]struct{})
		}
		if m[2] != "" {
			for _, lm := range labelKeyRe.FindAllStringSubmatch(m[2], -1) {
				schemas[metricName][lm[1]] = struct{}{}
			}
		}
	}
	return text, schemas
}

func assertBalancedPromQL(t *testing.T, contextLabel, expr string) {
	t.Helper()
	var stack []rune
	inQuote := false
	escaped := false
	for _, r := range expr {
		if inQuote {
			if escaped {
				escaped = false
				continue
			}
			if r == '\\' {
				escaped = true
				continue
			}
			if r == '"' {
				inQuote = false
			}
			continue
		}
		switch r {
		case '"':
			inQuote = true
		case '(', '[', '{':
			stack = append(stack, r)
		case ')', ']', '}':
			if len(stack) == 0 {
				t.Fatalf("%s: unbalanced closing %q in PromQL: %s", contextLabel, r, expr)
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if (r == ')' && top != '(') || (r == ']' && top != '[') || (r == '}' && top != '{') {
				t.Fatalf("%s: mismatched delimiter %q vs %q in PromQL: %s", contextLabel, top, r, expr)
			}
		}
	}
	if inQuote {
		t.Fatalf("%s: unterminated string literal in PromQL: %s", contextLabel, expr)
	}
	if len(stack) != 0 {
		t.Fatalf("%s: unclosed delimiters %q in PromQL: %s", contextLabel, string(stack), expr)
	}
}

func assertPromQLMatchesSchemas(t *testing.T, contextLabel, expr string, schemas map[string]map[string]struct{}) {
	t.Helper()
	assertBalancedPromQL(t, contextLabel, expr)

	// Guard against forbidden high-cardinality label selectors anywhere in PromQL.
	for _, bad := range forbiddenHighCardinalityLabels {
		badRe := regexp.MustCompile(`\b` + regexp.QuoteMeta(bad) + `\s*=~?`)
		if badRe.MatchString(expr) {
			t.Fatalf("%s: PromQL uses forbidden high-cardinality label %q: %s", contextLabel, bad, expr)
		}
	}

	// Verify every referenced controlhub_* metric exists and every selector key
	// inside controlhub_<name>{...} matches the real emitted label set.
	metricSelectorRe := regexp.MustCompile(`\b(controlhub_[a-zA-Z0-9_]+)(?:\s*\{([^}]*)\})?`)
	selectorKeyRe := regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?:=~|!~|=|!=)`)
	referencedUnionLabels := make(map[string]struct{})
	referencedAnyControlHub := false
	for _, m := range metricSelectorRe.FindAllStringSubmatch(expr, -1) {
		referencedAnyControlHub = true
		metricName := m[1]
		allowedLabels, ok := schemas[metricName]
		if !ok {
			t.Fatalf("%s: references unknown metric %q (not emitted by metrics.Registry)", contextLabel, metricName)
		}
		for lbl := range allowedLabels {
			referencedUnionLabels[lbl] = struct{}{}
		}
		if m[2] == "" {
			continue
		}
		for _, km := range selectorKeyRe.FindAllStringSubmatch(m[2], -1) {
			labelKey := km[1]
			if labelKey == "job" || labelKey == "instance" {
				continue
			}
			if _, valid := allowedLabels[labelKey]; !valid {
				t.Fatalf("%s: selector label %q on metric %q is not emitted by metrics.Registry (emitted: %v)", contextLabel, labelKey, metricName, allowedLabels)
			}
		}
	}

	// Verify grouping labels in by (...) / without (...) clauses against emitted labels.
	if referencedAnyControlHub {
		groupRe := regexp.MustCompile(`\b(?:by|without)\s*\(([^)]*)\)`)
		for _, gm := range groupRe.FindAllStringSubmatch(expr, -1) {
			for _, rawLbl := range strings.Split(gm[1], ",") {
				lbl := strings.TrimSpace(rawLbl)
				if lbl == "" || lbl == "job" || lbl == "instance" {
					continue
				}
				if _, valid := referencedUnionLabels[lbl]; !valid {
					t.Fatalf("%s: grouping label %q is not emitted by any referenced controlhub_* metric (emitted: %v)", contextLabel, lbl, referencedUnionLabels)
				}
			}
		}
	}
}

func TestObservabilityRegistry_V12ToV15FamiliesAndCardinalityGuard(t *testing.T) {
	_, schemas := exportedControlHubMetricSchemas(t)

	requiredFamilies := map[string][]string{
		"controlhub_alert_intake_total":                          {"provider", "result"},
		"controlhub_incidents_total":                             {"severity", "action"},
		"controlhub_escalations_total":                           {"result"},
		"controlhub_outbox_events_total":                         {"aggregate_type", "result"},
		"controlhub_changes_total":                               {"action"},
		"controlhub_runbook_executions_total":                    {"status"},
		"controlhub_im_callbacks_total":                          {"provider", "result"},
		"controlhub_ci_webhooks_total":                           {"provider", "result"},
		"controlhub_discovery_runs_total":                        {"source", "status"},
		"controlhub_kms_operations_total":                        {"provider", "operation", "result"},
		"controlhub_kms_operation_duration_seconds_bucket":       {"provider", "operation", "le"},
		"controlhub_kms_operation_duration_seconds_sum":          {"provider", "operation"},
		"controlhub_kms_operation_duration_seconds_count":        {"provider", "operation"},
		"controlhub_compliance_exports_total":                    {"result"},
		"controlhub_scheduler_runs_total":                        {"job_kind", "result"},
		"controlhub_scheduler_run_duration_seconds_bucket":       {"job_kind", "le"},
		"controlhub_scheduler_run_duration_seconds_sum":          {"job_kind"},
		"controlhub_scheduler_run_duration_seconds_count":        {"job_kind"},
		"controlhub_active_probes_total":                         {"protocol", "result"},
		"controlhub_tls_scans_total":                             {"result"},
		"controlhub_expiry_alerts_total":                         {"item_kind", "bucket"},
		"controlhub_sql_prechecks_total":                         {"engine", "risk_level", "result"},
		"controlhub_sql_precheck_duration_seconds_bucket":        {"engine", "mode", "le"},
		"controlhub_sql_precheck_duration_seconds_sum":           {"engine", "mode"},
		"controlhub_sql_precheck_duration_seconds_count":         {"engine", "mode"},
		"controlhub_team_snippets_total":                         {"action", "engine"},
		"controlhub_db_diagnostics_polls_total":                  {"engine", "outcome"},
		"controlhub_db_diagnostics_poll_duration_seconds_bucket": {"engine", "le"},
		"controlhub_db_diagnostics_poll_duration_seconds_sum":    {"engine"},
		"controlhub_db_diagnostics_poll_duration_seconds_count":  {"engine"},
		"controlhub_db_remediations_total":                       {"engine", "action_kind", "outcome"},
		"controlhub_db_remediation_finalization_failures_total":  {"engine", "phase"},
		"controlhub_sql_exec_admitted_total":                     {"engine", "execution_mode", "environment_tier"},
		"controlhub_sql_exec_completed_total":                    {"engine", "execution_mode", "outcome"},
		"controlhub_sql_exec_duration_seconds_bucket":            {"engine", "execution_mode", "outcome", "le"},
		"controlhub_sql_exec_duration_seconds_sum":               {"engine", "execution_mode", "outcome"},
		"controlhub_sql_exec_duration_seconds_count":             {"engine", "execution_mode", "outcome"},
		"controlhub_sql_exec_cutover_total":                      {"outcome"},
		"controlhub_sql_exec_rollback_total":                     {"engine", "outcome"},
		"controlhub_sql_exec_reconcile_total":                    {"final_outcome"},
		"controlhub_ddl_runner_heartbeats_total":                 {"outcome"},
		"controlhub_ddl_runner_claims_total":                     {"job_kind", "outcome"},
	}

	for metricName, wantLabels := range requiredFamilies {
		gotLabels, ok := schemas[metricName]
		if !ok {
			t.Fatalf("live WritePrometheus() missing required metric %q", metricName)
		}
		for _, want := range wantLabels {
			if _, has := gotLabels[want]; !has {
				t.Fatalf("metric %q missing expected label %q (got: %v)", metricName, want, gotLabels)
			}
		}
		if len(gotLabels) != len(wantLabels) {
			t.Fatalf("metric %q emitted unexpected label count: got %v, want %v", metricName, gotLabels, wantLabels)
		}
	}

	// Enforce zero high-cardinality labels across EVERY exported controlhub_* metric.
	for metricName, labels := range schemas {
		for _, bad := range forbiddenHighCardinalityLabels {
			if _, found := labels[bad]; found {
				t.Fatalf("metric %q emitted forbidden high-cardinality label %q", metricName, bad)
			}
		}
	}
}

func TestPrometheusAlerts_StrictSchemaPromQLAndLabelParity(t *testing.T) {
	root := repoRootDir(t)
	_, schemas := exportedControlHubMetricSchemas(t)

	raw, err := os.ReadFile(filepath.Join(root, "deploy", "observability", "prometheus-alerts.yaml"))
	if err != nil {
		t.Fatalf("read prometheus-alerts.yaml: %v", err)
	}
	var doc struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
		Spec       struct {
			Groups []struct {
				Name     string `yaml:"name"`
				Interval string `yaml:"interval"`
				Rules    []struct {
					Alert       string            `yaml:"alert"`
					Expr        string            `yaml:"expr"`
					For         string            `yaml:"for"`
					Labels      map[string]string `yaml:"labels"`
					Annotations map[string]string `yaml:"annotations"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse prometheus-alerts.yaml: %v", err)
	}
	if doc.APIVersion != "monitoring.coreos.com/v1" || doc.Kind != "PrometheusRule" {
		t.Fatalf("unexpected PrometheusRule header: apiVersion=%q kind=%q", doc.APIVersion, doc.Kind)
	}

	requiredGroups := map[string]bool{
		"controlhub.availability":   false,
		"controlhub.database":       false,
		"controlhub.governance":     false,
		"controlhub.sre_pipeline":   false,
		"controlhub.integrations":   false,
		"controlhub.kms":            false,
		"controlhub.scheduler":      false,
		"controlhub.sql_precheck":   false,
		"controlhub.db_diagnostics": false,
		"controlhub.sql_execution":  false,
	}
	durationRe := regexp.MustCompile(`^\d+[smhd]$`)
	validSeverity := map[string]bool{"critical": true, "warning": true, "info": true}

	seenAlerts := make(map[string]struct{})
	hasComplianceAlert := false
	totalRules := 0

	for _, g := range doc.Spec.Groups {
		if _, tracked := requiredGroups[g.Name]; tracked {
			requiredGroups[g.Name] = true
		}
		if g.Interval != "" && !durationRe.MatchString(g.Interval) {
			t.Fatalf("group %q has invalid interval %q", g.Name, g.Interval)
		}
		for _, r := range g.Rules {
			totalRules++
			if r.Alert == "" {
				t.Fatalf("group %q has rule with empty alert name", g.Name)
			}
			if _, dup := seenAlerts[r.Alert]; dup {
				t.Fatalf("duplicate alert name %q", r.Alert)
			}
			seenAlerts[r.Alert] = struct{}{}
			if g.Name == "controlhub.governance" && r.Alert == "ControlHubComplianceExportFailures" {
				hasComplianceAlert = true
			}
			if !validSeverity[r.Labels["severity"]] {
				t.Fatalf("alert %q has invalid severity %q (want critical|warning|info)", r.Alert, r.Labels["severity"])
			}
			if !durationRe.MatchString(r.For) {
				t.Fatalf("alert %q has invalid 'for' duration %q", r.Alert, r.For)
			}
			if strings.TrimSpace(r.Annotations["summary"]) == "" || strings.TrimSpace(r.Annotations["description"]) == "" {
				t.Fatalf("alert %q must have non-empty summary and description annotations", r.Alert)
			}
			assertPromQLMatchesSchemas(t, "alert "+r.Alert, r.Expr, schemas)
		}
	}

	for name, found := range requiredGroups {
		if !found {
			t.Fatalf("prometheus-alerts.yaml missing required rule group %q", name)
		}
	}
	if !hasComplianceAlert {
		t.Fatal("controlhub.governance group must include ControlHubComplianceExportFailures")
	}
	for _, wantAlert := range []string{
		"ControlHubSchedulerRunFailures",
		"ControlHubSchedulerLeaseExpirations",
		"ControlHubExpiryCriticalAlerts",
		"ControlHubSQLPrecheckLiveFailures",
		"ControlHubSQLPrecheckCriticalSpike",
		"ControlHubDBDiagnosticsPollFailures",
		"ControlHubDBDiagnosticsPollSlow",
		"ControlHubDBRemediationUnknownOutcome",
		"ControlHubSQLExecUnknownOutcome",
		"ControlHubSQLExecRollbackUnknown",
		"ControlHubSQLExecHighFailureRate",
		"ControlHubDDLRunnerHeartbeatAuthFailures",
	} {
		if _, ok := seenAlerts[wantAlert]; !ok {
			t.Fatalf("prometheus-alerts.yaml missing required alert %q", wantAlert)
		}
	}
	if totalRules < 32 {
		t.Fatalf("expected >= 32 alert rules across 10 groups, got %d", totalRules)
	}
}

type grafanaPanelSpec struct {
	ID      int    `json:"id"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	GridPos struct {
		X int `json:"x"`
		Y int `json:"y"`
		W int `json:"w"`
		H int `json:"h"`
	} `json:"gridPos"`
	Targets []struct {
		RefID string `json:"refId"`
		Expr  string `json:"expr"`
	} `json:"targets"`
	Panels []grafanaPanelSpec `json:"panels"`
}

func TestGrafanaDashboard_StrictVersionRowsPanelsAndPromQLParity(t *testing.T) {
	root := repoRootDir(t)
	_, schemas := exportedControlHubMetricSchemas(t)

	raw, err := os.ReadFile(filepath.Join(root, "deploy", "observability", "grafana-dashboard.json"))
	if err != nil {
		t.Fatalf("read grafana-dashboard.json: %v", err)
	}
	var dash struct {
		UID           string             `json:"uid"`
		Title         string             `json:"title"`
		Version       int                `json:"version"`
		SchemaVersion int                `json:"schemaVersion"`
		Panels        []grafanaPanelSpec `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dash); err != nil {
		t.Fatalf("parse grafana-dashboard.json: %v", err)
	}
	if dash.UID != "controlhub-ops" || dash.Version < 7 || dash.Title == "" {
		t.Fatalf("unexpected dashboard metadata: uid=%q version=%d title=%q", dash.UID, dash.Version, dash.Title)
	}

	seenIDs := make(map[int]string)
	rowCount := 0
	vizCount := 0
	referencedMetrics := make(map[string]struct{})
	metricRe := regexp.MustCompile(`\bcontrolhub_[a-zA-Z0-9_]+\b`)

	var inspect func(panels []grafanaPanelSpec)
	inspect = func(panels []grafanaPanelSpec) {
		for _, p := range panels {
			if p.ID <= 0 {
				t.Fatalf("panel %q has non-positive id %d", p.Title, p.ID)
			}
			if prev, dup := seenIDs[p.ID]; dup {
				t.Fatalf("duplicate Grafana panel id %d (%q and %q)", p.ID, prev, p.Title)
			}
			seenIDs[p.ID] = p.Title
			if strings.TrimSpace(p.Title) == "" {
				t.Fatalf("panel id %d has empty title", p.ID)
			}
			if p.GridPos.X < 0 || p.GridPos.Y < 0 || p.GridPos.W <= 0 || p.GridPos.H <= 0 || p.GridPos.X+p.GridPos.W > 24 {
				t.Fatalf("panel %q (id=%d) has invalid gridPos %+v", p.Title, p.ID, p.GridPos)
			}
			if p.Type == "row" {
				rowCount++
				inspect(p.Panels)
				continue
			}
			vizCount++
			if len(p.Targets) == 0 {
				t.Fatalf("visualization panel %q (id=%d) has zero targets", p.Title, p.ID)
			}
			for _, tgt := range p.Targets {
				if strings.TrimSpace(tgt.Expr) == "" {
					t.Fatalf("panel %q (id=%d) has empty PromQL expr", p.Title, p.ID)
				}
				assertPromQLMatchesSchemas(t, "panel "+p.Title, tgt.Expr, schemas)
				for _, m := range metricRe.FindAllString(tgt.Expr, -1) {
					referencedMetrics[m] = struct{}{}
				}
			}
		}
	}
	inspect(dash.Panels)

	if rowCount < 10 {
		t.Fatalf("expected >= 10 collapsible rows in grafana-dashboard.json, got %d", rowCount)
	}
	if vizCount < 39 {
		t.Fatalf("expected >= 39 visualization panels in grafana-dashboard.json, got %d", vizCount)
	}

	// Confirm every v1.2–v1.7 operational metric family is visualized on the dashboard.
	for _, mustVisualize := range []string{
		"controlhub_alert_intake_total",
		"controlhub_incidents_total",
		"controlhub_escalations_total",
		"controlhub_outbox_events_total",
		"controlhub_changes_total",
		"controlhub_runbook_executions_total",
		"controlhub_im_callbacks_total",
		"controlhub_ci_webhooks_total",
		"controlhub_discovery_runs_total",
		"controlhub_kms_operations_total",
		"controlhub_kms_operation_duration_seconds_bucket",
		"controlhub_compliance_exports_total",
		"controlhub_scheduler_runs_total",
		"controlhub_scheduler_run_duration_seconds_bucket",
		"controlhub_active_probes_total",
		"controlhub_tls_scans_total",
		"controlhub_expiry_alerts_total",
		"controlhub_sql_prechecks_total",
		"controlhub_sql_precheck_duration_seconds_bucket",
		"controlhub_team_snippets_total",
		"controlhub_db_diagnostics_polls_total",
		"controlhub_db_diagnostics_poll_duration_seconds_bucket",
		"controlhub_db_remediations_total",
		"controlhub_sql_exec_admitted_total",
		"controlhub_sql_exec_completed_total",
		"controlhub_sql_exec_duration_seconds_bucket",
		"controlhub_sql_exec_cutover_total",
		"controlhub_sql_exec_rollback_total",
		"controlhub_sql_exec_reconcile_total",
		"controlhub_ddl_runner_heartbeats_total",
		"controlhub_ddl_runner_claims_total",
		"controlhub_schema_diff_total",
		"controlhub_disclosure_discovery_total",
		"controlhub_gitops_webhooks_total",
		"controlhub_rollout_runs_total",
		"controlhub_mcp_governed_actions_total",
	} {
		if _, ok := referencedMetrics[mustVisualize]; !ok {
			t.Fatalf("grafana-dashboard.json must visualize metric %q", mustVisualize)
		}
	}
}
