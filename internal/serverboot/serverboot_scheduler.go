package serverboot

import (
	"context"
	"database/sql"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

type schedulerSubsystems struct {
	scheduledJobSvc      *service.ScheduledJobService
	expiryRadarSvc       *service.ExpiryRadarService
	dbHealthDigestSvc    *service.DBHealthDigestService
	statusPageSvc        *service.StatusPageService
	builtinScheduler     *service.BuiltinScheduler
	scheduledRunPruner   func(ctx context.Context, cutoff time.Time) error
	expiryDispatchPruner func(ctx context.Context, cutoff time.Time) error
}

// buildSchedulerSubsystems assembles the Phase 2 built-in HA scheduler, pure-Go
// netprobe/TLS executors, and unified Expiry Radar services (ADR-3 / W1-P0-6).
func buildSchedulerSubsystems(
	db *sql.DB,
	cfg config.Config,
	replicaID string,
	resourceRepo *mysql.ResourceRepository,
	runbookSvc *service.RunbookService,
	dbDiagnosticsSvc *service.DBDiagnosticsService,
	metricsRegistry *metrics.Registry,
) schedulerSubsystems {
	schedRepo := mysql.NewScheduledJobRepository(db)
	probeRepo := mysql.NewSchedulerProbeRepository(db, resourceRepo)
	expiryRepo := mysql.NewExpiryRadarRepository(db)

	scheduledJobSvc := service.NewScheduledJobService(schedRepo, RealClock{})
	expiryRadarSvc := service.NewExpiryRadarService(expiryRepo, RealClock{})
	dbHealthDigestSvc := service.NewDBHealthDigestService(mysql.NewDBHealthDigestRepository(db), RealClock{})
	statusPageSvc := service.NewStatusPageService(mysql.NewStatusPageRepository(db))

	var (
		onRunOutcome  func(jobKind, result string, duration time.Duration)
		onProbeResult func(protocol, result string)
		onTLSScan     func(result string)
	)
	if metricsRegistry != nil {
		onRunOutcome = metricsRegistry.RecordSchedulerRun
		onProbeResult = metricsRegistry.RecordActiveProbe
		onTLSScan = metricsRegistry.RecordTLSScan
		// Register expiry alert observer BEFORE starting builtinScheduler so
		// the background goroutine has a race-free happens-before view on the
		// very first sweep tick (P2-6).
		expiryRadarSvc.WithMetricsObserver(metricsRegistry.RecordExpiryAlert)
		schedRepo.WithLeaseExpiredObserver(func(jobKind string) {
			metricsRegistry.RecordSchedulerRun(jobKind, model.ScheduledJobRunStatusLeaseExpired, 0)
		})
	}

	var builtinScheduler *service.BuiltinScheduler
	if db != nil && cfg.Scheduler.Enabled {
		var dbSweeper service.SchedulerDBDiagnosticsSweeper
		if dbDiagnosticsSvc != nil {
			dbSweeper = dbDiagnosticsSvc
		}
		executors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
			ProbeStore:        probeRepo,
			ScopeResolver:     schedRepo,
			ExpiryService:     expiryRadarSvc,
			RunbookSvc:        runbookSvc,
			DBDiagnosticsSvc:  dbSweeper,
			DBHealthDigestSvc: dbHealthDigestSvc,
			SSRFPolicy:        cfg.Scheduler.ProbeSSRFPolicy(),
			Concurrency:       cfg.Scheduler.Concurrency,
			Clock:             RealClock{},
			OnProbeResult:     onProbeResult,
			OnTLSScan:         onTLSScan,
		})
		builtinScheduler = service.NewBuiltinScheduler(schedRepo, executors, service.BuiltinSchedulerOptions{
			ReplicaID:     replicaID,
			PollInterval:  cfg.Scheduler.PollInterval,
			LeaseDuration: cfg.Scheduler.LeaseDuration,
			Clock:         RealClock{},
			OnRunOutcome:  onRunOutcome,
		})
		builtinScheduler.Start()
	}

	return schedulerSubsystems{
		scheduledJobSvc:      scheduledJobSvc,
		expiryRadarSvc:       expiryRadarSvc,
		dbHealthDigestSvc:    dbHealthDigestSvc,
		statusPageSvc:        statusPageSvc,
		builtinScheduler:     builtinScheduler,
		scheduledRunPruner:   schedRepo.PruneScheduledJobRuns,
		expiryDispatchPruner: expiryRepo.PruneExpiryAlertDispatches,
	}
}
