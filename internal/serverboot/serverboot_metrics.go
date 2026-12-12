package serverboot

import (
	"database/sql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
)

// buildMetricsRegistry constructs the zero-DB-scrape Prometheus registry when
// CONTROLHUB_METRICS_ENABLED=on and wires core DB pool, audit, and webhook counters.
func buildMetricsRegistry(
	cfg config.Config,
	db *sql.DB,
	queryExecutionSvc *service.QueryExecutionService,
	webhookDispatcher *webhook.Dispatcher,
) *metrics.Registry {
	if !cfg.MetricsEnabled {
		return nil
	}
	reg := metrics.NewRegistry(cfg.BuildVersion).
		WithDBStats(db).
		WithAuditCounters(
			service.AuthAuditPersistenceFailures.Value,
			service.AuthAuditSuppressedRejections.Value,
			queryExecutionSvc.QueryEvidencePersistenceFailures,
		)
	if webhookDispatcher != nil {
		reg.WithWebhookCounters(
			webhookDispatcher.DroppedCount,
			webhookDispatcher.DeliveredCount,
			webhookDispatcher.FailedCount,
		)
	}
	return reg
}

// wireOpsMetrics connects all v1.2–v1.5 operational services, KMS keyring,
// discovery ingestion repository, and compliance export service to the
// low-cardinality in-process Prometheus registry (ADR-7 / C-W2-P0-1).
func wireOpsMetrics(
	reg *metrics.Registry,
	complianceSvc *service.ComplianceService,
	ops opsSubsystems,
) {
	if reg == nil {
		return
	}
	if complianceSvc != nil {
		complianceSvc.WithMetricsObserver(reg.RecordComplianceExport)
	}
	if ops.alertIntakeSvc != nil {
		ops.alertIntakeSvc.
			WithAlertIntakeObserver(reg.RecordAlertIntake).
			WithIncidentObserver(reg.RecordIncident)
	}
	if ops.incidentSvc != nil {
		ops.incidentSvc.WithMetricsObserver(reg.RecordIncident)
	}
	if ops.changeReqSvc != nil {
		ops.changeReqSvc.WithMetricsObserver(reg.RecordChange)
	}
	if ops.runbookExecSvc != nil {
		ops.runbookExecSvc.WithMetricsObserver(reg.RecordRunbookExecution)
	}
	if ops.imCallbackSvc != nil {
		ops.imCallbackSvc.WithMetricsObserver(reg.RecordIMCallback)
	}
	if ops.ciIntegrationSvc != nil {
		ops.ciIntegrationSvc.WithMetricsObserver(reg.RecordCIWebhook)
	}
	// Note: ops.expiryRadarSvc metrics observer is wired inside
	// buildSchedulerSubsystems before builtinScheduler.Start() (P2-6).
}

// wirePhase3Metrics connects v1.7.0 Phase 3 SQL precheck and team snippet
// services to the zero-DB-scrape Prometheus registry (ADR-6 / W1-P0-6).
func wirePhase3Metrics(
	reg *metrics.Registry,
	sqlPrecheckSvc *service.SQLPrecheckService,
	teamSnippetSvc *service.TeamSQLSnippetService,
) {
	if reg == nil {
		return
	}
	if sqlPrecheckSvc != nil {
		sqlPrecheckSvc.WithMetricsObserver(reg.RecordSQLPrecheck)
	}
	if teamSnippetSvc != nil {
		teamSnippetSvc.WithMetricsObserver(reg.RecordTeamSnippet)
	}
}
