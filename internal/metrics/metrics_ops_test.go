package metrics

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestOpsMetrics_PreSeeded_ClosedEnum_And_KMSHistogram(t *testing.T) {
	reg := NewRegistry("1.8.0")

	// Before any event fires, all v1.2–v1.6 metric families must already be
	// deterministically emitted with zero values (zero cold-start blind spots).
	var preBuf bytes.Buffer
	reg.WritePrometheus(&preBuf)
	pre := preBuf.String()
	for _, family := range []string{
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
		"controlhub_kms_operation_duration_seconds_sum",
		"controlhub_kms_operation_duration_seconds_count",
		"controlhub_compliance_exports_total",
		"controlhub_scheduler_runs_total",
		"controlhub_scheduler_run_duration_seconds_bucket",
		"controlhub_scheduler_run_duration_seconds_sum",
		"controlhub_scheduler_run_duration_seconds_count",
		"controlhub_active_probes_total",
		"controlhub_tls_scans_total",
		"controlhub_expiry_alerts_total",
		"controlhub_sql_prechecks_total",
		"controlhub_sql_precheck_duration_seconds_bucket",
		"controlhub_sql_precheck_duration_seconds_sum",
		"controlhub_sql_precheck_duration_seconds_count",
		"controlhub_team_snippets_total",
		"controlhub_db_diagnostics_polls_total",
		"controlhub_db_diagnostics_poll_duration_seconds_bucket",
		"controlhub_db_diagnostics_poll_duration_seconds_sum",
		"controlhub_db_diagnostics_poll_duration_seconds_count",
		"controlhub_db_remediations_total",
		"controlhub_db_remediation_finalization_failures_total",
	} {
		if !strings.Contains(pre, family) {
			t.Fatalf("pre-seeded WritePrometheus output missing %q", family)
		}
	}

	// Record valid closed-enum events plus adversarial high-cardinality values.
	reg.RecordAlertIntake("alertmanager", "accepted")
	reg.RecordAlertIntake("evil_user_resource_123", "bogus_status")
	reg.RecordIncident("p1", "created")
	reg.RecordIncident("p99_invalid", "created")
	reg.RecordEscalation("dispatched")
	reg.RecordEscalation("exhausted")
	reg.RecordEscalation("error")
	reg.RecordOutboxEvent("", "delivered") // empty normalizes to incident
	reg.RecordOutboxEvent("change_request", "dead_letter")
	reg.RecordChange("freeze_blocked")
	reg.RecordChange("freeze_overridden")
	reg.RecordRunbookExecution("unknown")
	reg.RecordRunbookExecution("freeze_blocked")
	reg.RecordIMCallback("slack", "production_forbidden")
	reg.RecordIMCallback("spoofed_tenant_99", "unauthorized")
	reg.RecordCIWebhook("github_actions", "correlation_failed")
	reg.RecordDiscoveryRun("cloud", "partial")
	reg.RecordKMSOperation("vault_transit", "wrap", "ok", 42*time.Millisecond)
	reg.RecordKMSOperation("vault_transit", "unwrap", "cache_hit", 1*time.Millisecond)
	reg.RecordKMSOperation("aws_kms", "health", "error", 600*time.Millisecond)
	reg.RecordComplianceExport("succeeded")
	reg.RecordComplianceExport("truncated")
	reg.RecordComplianceExport("failed")
	reg.RecordSchedulerRun("active_health_probe", "succeeded", 200*time.Millisecond)
	reg.RecordSchedulerRun("tls_cert_scan", "lease_expired", 0)
	reg.RecordSchedulerRun("evil_job_id_42", "succeeded", time.Second)
	reg.RecordActiveProbe("https", "healthy")
	reg.RecordActiveProbe("tcp", "warning")  // normalizes to degraded
	reg.RecordActiveProbe("tls", "critical") // normalizes to unhealthy
	reg.RecordActiveProbe("dns", "skipped")
	reg.RecordActiveProbe("ftp_evil", "healthy")
	reg.RecordTLSScan("verified")
	reg.RecordTLSScan("ok") // normalizes to verified
	reg.RecordTLSScan("expired")
	reg.RecordTLSScan("bogus_cert_host")
	reg.RecordExpiryAlert("tls_cert", "7d")
	reg.RecordExpiryAlert("query_access_grant", "expiring_1h")
	reg.RecordExpiryAlert("machine_credential", "evil_bucket")
	reg.RecordSQLPrecheck("mysql", "critical", "live_succeeded", "live_impact", 180*time.Millisecond)
	reg.RecordSQLPrecheck("postgresql", "low", "lint_only", "lint_only", 15*time.Millisecond)
	reg.RecordSQLPrecheck("oracle_evil", "critical", "lint_only", "lint_only", time.Millisecond)
	reg.RecordTeamSnippet("created", "mysql")
	reg.RecordTeamSnippet("updated", "clickhouse")
	reg.RecordTeamSnippet("deleted", "postgresql")
	reg.RecordTeamSnippet("evil_action", "tidb")
	reg.RecordSchedulerRun("db_diagnostics_sweep", "succeeded", 400*time.Millisecond)
	reg.RecordSchedulerRun("db_health_digest", "succeeded", 320*time.Millisecond)
	reg.RecordSchedulerRun("db_health_digest", "failed", 80*time.Millisecond)
	reg.RecordOutboxEvent("db_remediation", "delivered")
	reg.RecordOutboxEvent("db_health_digest", "delivered")
	reg.RecordOutboxEvent("data_export_ticket", "dead_letter")
	reg.RecordDBDiagPoll("postgresql", "healthy", 120*time.Millisecond)
	reg.RecordDBDiagPoll("mysql", "critical", 850*time.Millisecond)
	reg.RecordDBDiagPoll("oracle_evil", "evil_outcome", time.Millisecond)
	reg.RecordDBRemediation("postgresql", "pg_cancel_backend", "observed_ended")
	reg.RecordDBRemediation("mysql", "mysql_kill_query", "unknown")
	reg.RecordDBRemediation("evil_db", "evil_kill", "evil_status")
	reg.RecordDBRemediationFinalizationFailure("postgresql", "post_dispatch")
	reg.RecordDBRemediationFinalizationFailure("mysql", "pre_dispatch")
	reg.RecordDBRemediationFinalizationFailure("evil_db", "evil_phase")

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	body := buf.String()

	for _, want := range []string{
		`controlhub_alert_intake_total{provider="alertmanager",result="accepted"} 1`,
		`controlhub_alert_intake_total{provider="generic",result="rejected"} 1`,
		`controlhub_incidents_total{severity="p1",action="created"} 1`,
		`controlhub_escalations_total{result="dispatched"} 1`,
		`controlhub_escalations_total{result="exhausted"} 1`,
		`controlhub_escalations_total{result="error"} 1`,
		`controlhub_outbox_events_total{aggregate_type="incident",result="delivered"} 1`,
		`controlhub_outbox_events_total{aggregate_type="change_request",result="dead_letter"} 1`,
		`controlhub_changes_total{action="freeze_blocked"} 1`,
		`controlhub_changes_total{action="freeze_overridden"} 1`,
		`controlhub_runbook_executions_total{status="unknown"} 1`,
		`controlhub_runbook_executions_total{status="freeze_blocked"} 1`,
		`controlhub_im_callbacks_total{provider="slack",result="production_forbidden"} 1`,
		`controlhub_im_callbacks_total{provider="unknown",result="unauthorized"} 1`,
		`controlhub_ci_webhooks_total{provider="github_actions",result="correlation_failed"} 1`,
		`controlhub_discovery_runs_total{source="cloud",status="partial"} 1`,
		`controlhub_kms_operations_total{provider="vault_transit",operation="wrap",result="ok"} 1`,
		`controlhub_kms_operations_total{provider="vault_transit",operation="unwrap",result="cache_hit"} 1`,
		`controlhub_kms_operations_total{provider="aws_kms",operation="health",result="error"} 1`,
		`controlhub_kms_operation_duration_seconds_count{provider="vault_transit",operation="wrap"} 1`,
		`controlhub_kms_operation_duration_seconds_bucket{provider="vault_transit",operation="wrap",le="0.05"} 1`,
		`controlhub_kms_operation_duration_seconds_bucket{provider="vault_transit",operation="wrap",le="0.025"} 0`,
		// Cache hits must NOT increment the backend duration histogram.
		`controlhub_kms_operation_duration_seconds_count{provider="vault_transit",operation="unwrap"} 0`,
		`controlhub_kms_operation_duration_seconds_count{provider="aws_kms",operation="health"} 1`,
		`controlhub_compliance_exports_total{result="succeeded"} 1`,
		`controlhub_compliance_exports_total{result="truncated"} 1`,
		`controlhub_compliance_exports_total{result="failed"} 1`,
		`controlhub_scheduler_runs_total{job_kind="active_health_probe",result="succeeded"} 1`,
		`controlhub_scheduler_runs_total{job_kind="tls_cert_scan",result="lease_expired"} 1`,
		`controlhub_scheduler_run_duration_seconds_count{job_kind="active_health_probe"} 1`,
		`controlhub_scheduler_run_duration_seconds_bucket{job_kind="active_health_probe",le="0.25"} 1`,
		`controlhub_scheduler_run_duration_seconds_bucket{job_kind="active_health_probe",le="0.1"} 0`,
		// Lease expirations must NOT skew scheduler duration histograms.
		`controlhub_scheduler_run_duration_seconds_count{job_kind="tls_cert_scan"} 0`,
		`controlhub_active_probes_total{protocol="https",result="healthy"} 1`,
		`controlhub_active_probes_total{protocol="tcp",result="degraded"} 1`,
		`controlhub_active_probes_total{protocol="tls",result="unhealthy"} 1`,
		`controlhub_active_probes_total{protocol="dns",result="skipped"} 1`,
		`controlhub_tls_scans_total{result="verified"} 2`,
		`controlhub_tls_scans_total{result="expired"} 1`,
		`controlhub_expiry_alerts_total{item_kind="tls_cert",bucket="7d"} 1`,
		`controlhub_expiry_alerts_total{item_kind="query_access_grant",bucket="expiring_1h"} 1`,
		`controlhub_sql_prechecks_total{engine="mysql",risk_level="critical",result="live_succeeded"} 1`,
		`controlhub_sql_prechecks_total{engine="postgresql",risk_level="low",result="lint_only"} 1`,
		`controlhub_sql_precheck_duration_seconds_count{engine="mysql",mode="live_impact"} 1`,
		`controlhub_sql_precheck_duration_seconds_bucket{engine="mysql",mode="live_impact",le="0.25"} 1`,
		`controlhub_sql_precheck_duration_seconds_bucket{engine="mysql",mode="live_impact",le="0.1"} 0`,
		`controlhub_sql_precheck_duration_seconds_count{engine="postgresql",mode="lint_only"} 1`,
		`controlhub_team_snippets_total{action="created",engine="mysql"} 1`,
		`controlhub_team_snippets_total{action="updated",engine="clickhouse"} 1`,
		`controlhub_team_snippets_total{action="deleted",engine="postgresql"} 1`,
		`controlhub_scheduler_runs_total{job_kind="db_diagnostics_sweep",result="succeeded"} 1`,
		`controlhub_scheduler_runs_total{job_kind="db_health_digest",result="succeeded"} 1`,
		`controlhub_scheduler_runs_total{job_kind="db_health_digest",result="failed"} 1`,
		`controlhub_scheduler_run_duration_seconds_count{job_kind="db_health_digest"} 2`,
		`controlhub_scheduler_run_duration_seconds_bucket{job_kind="db_health_digest",le="0.5"} 2`,
		`controlhub_scheduler_run_duration_seconds_bucket{job_kind="db_health_digest",le="0.1"} 1`,
		`controlhub_outbox_events_total{aggregate_type="db_remediation",result="delivered"} 1`,
		`controlhub_outbox_events_total{aggregate_type="db_health_digest",result="delivered"} 1`,
		`controlhub_outbox_events_total{aggregate_type="data_export_ticket",result="dead_letter"} 1`,
		`controlhub_db_diagnostics_polls_total{engine="postgresql",outcome="healthy"} 1`,
		`controlhub_db_diagnostics_polls_total{engine="mysql",outcome="critical"} 1`,
		`controlhub_db_diagnostics_poll_duration_seconds_count{engine="postgresql"} 1`,
		`controlhub_db_diagnostics_poll_duration_seconds_bucket{engine="postgresql",le="0.25"} 1`,
		`controlhub_db_diagnostics_poll_duration_seconds_bucket{engine="postgresql",le="0.1"} 0`,
		`controlhub_db_remediations_total{engine="postgresql",action_kind="pg_cancel_backend",outcome="observed_ended"} 1`,
		`controlhub_db_remediations_total{engine="mysql",action_kind="mysql_kill_query",outcome="unknown"} 1`,
		`controlhub_db_remediation_finalization_failures_total{engine="postgresql",phase="post_dispatch"} 1`,
		`controlhub_db_remediation_finalization_failures_total{engine="mysql",phase="pre_dispatch"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("WritePrometheus missing %q", want)
		}
	}

	for _, forbidden := range []string{"evil_user_resource_123", "bogus_status", "p99_invalid", "spoofed_tenant_99", "evil_job_id_42", "ftp_evil", "bogus_cert_host", "evil_bucket", "oracle_evil", "evil_action", "evil_outcome", "evil_db", "evil_kill", "evil_status"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("WritePrometheus leaked unbounded label %q", forbidden)
		}
	}
}

func TestOpsMetrics_ConcurrentRecordAndWritePrometheus(t *testing.T) {
	reg := NewRegistry("1.8.0")

	const (
		writers    = 8
		iterations = 200
		readers    = 4
	)

	var done atomic.Bool
	var readerWG sync.WaitGroup
	for r := 0; r < readers; r++ {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			var buf bytes.Buffer
			for !done.Load() {
				buf.Reset()
				reg.WritePrometheus(&buf)
				if buf.Len() == 0 {
					t.Errorf("WritePrometheus produced empty snapshot")
					return
				}
			}
		}()
	}

	var writerWG sync.WaitGroup
	for w := 0; w < writers; w++ {
		writerWG.Add(1)
		go func(id int) {
			defer writerWG.Done()
			for i := 0; i < iterations; i++ {
				reg.ObserveHTTP("GET", "/resources", 200, time.Millisecond)
				reg.RecordAlertIntake("alertmanager", "accepted")
				reg.RecordIncident("p1", "resolved")
				reg.RecordEscalation("dispatched")
				reg.RecordOutboxEvent("incident", "delivered")
				reg.RecordChange("approved")
				reg.RecordRunbookExecution("succeeded")
				reg.RecordIMCallback("slack", "succeeded")
				reg.RecordCIWebhook("github_actions", "succeeded")
				reg.RecordDiscoveryRun("k8s", "completed")
				reg.RecordKMSOperation("vault_transit", "wrap", "ok", time.Duration(1+id)*time.Millisecond)
				reg.RecordKMSOperation("vault_transit", "unwrap", "cache_hit", time.Microsecond)
				reg.RecordComplianceExport("succeeded")
				reg.RecordSchedulerRun("active_health_probe", "succeeded", time.Duration(10+id)*time.Millisecond)
				reg.RecordSchedulerRun("tls_cert_scan", "lease_expired", 0)
				reg.RecordActiveProbe("https", "healthy")
				reg.RecordTLSScan("verified")
				reg.RecordExpiryAlert("tls_cert", "7d")
				reg.RecordSQLPrecheck("mysql", "high", "live_succeeded", "live_impact", time.Duration(5+id)*time.Millisecond)
				reg.RecordTeamSnippet("created", "mysql")
				reg.RecordDBDiagPoll("postgresql", "healthy", time.Duration(5+id)*time.Millisecond)
				reg.RecordDBRemediation("postgresql", "pg_cancel_backend", "delivered")
			}
		}(w)
	}

	writerWG.Wait()
	done.Store(true)
	readerWG.Wait()

	var finalBuf bytes.Buffer
	reg.WritePrometheus(&finalBuf)
	body := finalBuf.String()
	total := writers * iterations
	for _, want := range []string{
		fmt.Sprintf(`controlhub_alert_intake_total{provider="alertmanager",result="accepted"} %d`, total),
		fmt.Sprintf(`controlhub_incidents_total{severity="p1",action="resolved"} %d`, total),
		fmt.Sprintf(`controlhub_escalations_total{result="dispatched"} %d`, total),
		fmt.Sprintf(`controlhub_outbox_events_total{aggregate_type="incident",result="delivered"} %d`, total),
		fmt.Sprintf(`controlhub_changes_total{action="approved"} %d`, total),
		fmt.Sprintf(`controlhub_runbook_executions_total{status="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_im_callbacks_total{provider="slack",result="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_ci_webhooks_total{provider="github_actions",result="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_discovery_runs_total{source="k8s",status="completed"} %d`, total),
		fmt.Sprintf(`controlhub_kms_operations_total{provider="vault_transit",operation="wrap",result="ok"} %d`, total),
		fmt.Sprintf(`controlhub_kms_operations_total{provider="vault_transit",operation="unwrap",result="cache_hit"} %d`, total),
		fmt.Sprintf(`controlhub_kms_operation_duration_seconds_count{provider="vault_transit",operation="wrap"} %d`, total),
		`controlhub_kms_operation_duration_seconds_count{provider="vault_transit",operation="unwrap"} 0`,
		fmt.Sprintf(`controlhub_compliance_exports_total{result="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_scheduler_runs_total{job_kind="active_health_probe",result="succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_scheduler_runs_total{job_kind="tls_cert_scan",result="lease_expired"} %d`, total),
		fmt.Sprintf(`controlhub_scheduler_run_duration_seconds_count{job_kind="active_health_probe"} %d`, total),
		`controlhub_scheduler_run_duration_seconds_count{job_kind="tls_cert_scan"} 0`,
		fmt.Sprintf(`controlhub_active_probes_total{protocol="https",result="healthy"} %d`, total),
		fmt.Sprintf(`controlhub_tls_scans_total{result="verified"} %d`, total),
		fmt.Sprintf(`controlhub_expiry_alerts_total{item_kind="tls_cert",bucket="7d"} %d`, total),
		fmt.Sprintf(`controlhub_sql_prechecks_total{engine="mysql",risk_level="high",result="live_succeeded"} %d`, total),
		fmt.Sprintf(`controlhub_sql_precheck_duration_seconds_count{engine="mysql",mode="live_impact"} %d`, total),
		fmt.Sprintf(`controlhub_team_snippets_total{action="created",engine="mysql"} %d`, total),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("final WritePrometheus missing %q", want)
		}
	}
}
