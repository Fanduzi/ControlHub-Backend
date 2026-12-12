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
	reg := NewRegistry("1.5.1")

	// Before any event fires, all 12 v1.2–v1.5 metric families must already be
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
	} {
		if !strings.Contains(body, want) {
			t.Errorf("WritePrometheus missing %q", want)
		}
	}

	for _, forbidden := range []string{"evil_user_resource_123", "bogus_status", "p99_invalid", "spoofed_tenant_99"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("WritePrometheus leaked unbounded label %q", forbidden)
		}
	}
}

func TestOpsMetrics_ConcurrentRecordAndWritePrometheus(t *testing.T) {
	reg := NewRegistry("1.5.1")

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
	} {
		if !strings.Contains(body, want) {
			t.Errorf("final WritePrometheus missing %q", want)
		}
	}
}
