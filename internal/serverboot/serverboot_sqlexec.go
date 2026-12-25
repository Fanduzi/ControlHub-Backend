package serverboot

import (
	"database/sql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqlexec"
)

type sqlExecSubsystems struct {
	credSvc         *service.DBExecCredentialService
	runnerSvc       *service.DBDDLRunnerService
	planSvc         *service.SQLExecPlanService
	execSvc         *service.SQLExecService
	maintSvc        *service.DBMaintenanceService
	gitopsSvc       *service.GitOpsSQLService
	rolloutSvc      *service.SQLRolloutService
	worker          *service.SQLExecWorker
	scheduledWorker *service.ScheduledChangeExecWorker
}

func buildSQLExecSubsystems(
	db *sql.DB,
	cfg config.Config,
	keyring *credvault.Keyring,
	stepUp service.SQLExecStepUpVerifier,
	auditRules service.SQLAuditRulePolicyResolver,
	diagRepo service.DBMaintenanceDiagTargetReader,
	replicaID string,
	metricsRegistry *metrics.Registry,
) sqlExecSubsystems {
	if db == nil || keyring == nil {
		return sqlExecSubsystems{}
	}
	credRepo := mysql.NewDBExecCredentialRepository(db)
	runnerRepo := mysql.NewDBDDLRunnerRepository(db)
	planRepo := mysql.NewSQLExecPlanRepository(db)
	execRepo := mysql.NewSQLExecRepository(db)
	if metricsRegistry != nil {
		runnerRepo.WithRolloutOutcomeObserver(metricsRegistry.RecordRolloutRun)
		execRepo.WithSweptUnknownObserver(func(engine, executionMode string, isRollback bool) {
			if isRollback {
				metricsRegistry.RecordSQLExecRollback(engine, model.SQLExecStatusUnknown)
				return
			}
			metricsRegistry.RecordSQLExecCompleted(engine, executionMode, model.SQLExecStatusUnknown, -1)
		}).WithRolloutOutcomeObserver(metricsRegistry.RecordRolloutRun)
	}

	dsClient := sqlexec.NewDeltaScopeClient(sqlexec.DeltaScopeClientConfig{
		BaseURL:      cfg.SQLExec.DeltaScopeBaseURL,
		Preset:       cfg.SQLExec.DeltaScopePreset,
		Timeout:      cfg.SQLExec.DeltaScopeTimeout,
		APIToken:     cfg.SQLExec.DeltaScopeAPIToken,
		IsProduction: cfg.SQLExec.IsProduction,
		SSRF:         cfg.SQLExec.SSRFPolicy(),
	})

	credSvc := service.NewDBExecCredentialService(credRepo, keyring, cfg.SQLExec, RealClock{})
	runnerSvc := service.NewDBDDLRunnerService(runnerRepo, keyring, RealClock{}).
		WithBinlogServerAuth(cfg.DBDiagnostics.BinlogServerAuthToken, cfg.DBDiagnostics.BinlogServerAuthHeader)
	maintRepo := mysql.NewDBMaintenanceRepository(db)
	maintSvc := service.NewDBMaintenanceService(maintRepo, credRepo, diagRepo, keyring, cfg.SQLExec, cfg.DBDiagnostics, RealClock{})
	planSvc := service.NewSQLExecPlanService(planRepo, credRepo, keyring, cfg.SQLExec, dsClient, RealClock{}).
		WithSQLAuditRuleService(auditRules).
		WithMaintenanceRepo(maintRepo)
	execSvc := service.NewSQLExecService(execRepo, stepUp, RealClock{}).WithRollbackSupport(keyring, cfg.SQLExec)
	gitopsRepo := mysql.NewGitOpsSQLRepository(db)
	alertRateLimitRepo := mysql.NewAlertIngestRateLimitRepository(db)
	gitopsSvc := service.NewGitOpsSQLService(gitopsRepo, alertRateLimitRepo, keyring, dsClient, RealClock{}).
		WithSQLAuditRuleService(auditRules).
		WithSSRFPolicy(cfg.SQLExec.SSRFPolicy(), false)
	if cfg.ConsoleOrigin != "" {
		gitopsSvc.WithConsoleBaseURL(cfg.ConsoleOrigin)
	}
	rolloutRepo := mysql.NewSQLRolloutRepository(db, 0)
	rolloutSvc := service.NewSQLRolloutService(rolloutRepo, planSvc, execSvc, RealClock{})
	if metricsRegistry != nil {
		runnerSvc.WithMetricsObserver(metricsRegistry)
		execSvc.WithMetricsObserver(metricsRegistry)
		gitopsSvc.WithMetricsObserver(metricsRegistry.RecordGitOpsWebhook)
		gitopsSvc.WithRolloutMetricsObserver(metricsRegistry.RecordRolloutRun)
		rolloutSvc.WithMetricsObserver(metricsRegistry.RecordRolloutRun)
	}

	scheduledWorker := service.NewScheduledChangeExecWorker(execRepo, RealClock{}, service.ScheduledChangeExecWorkerOptions{})
	if metricsRegistry != nil {
		scheduledWorker.WithMetricsObserver(metricsRegistry)
	}
	var worker *service.SQLExecWorker
	if cfg.SQLExec.WorkerEnabled {
		worker = service.NewSQLExecWorker(execRepo, keyring, cfg.SQLExec, RealClock{}, service.SQLExecWorkerOptions{
			WorkerID: "sqlexec-" + replicaID,
		})
		if metricsRegistry != nil {
			worker.WithMetricsObserver(metricsRegistry)
		}
		worker.Start()
		scheduledWorker.Start()
	}

	return sqlExecSubsystems{
		credSvc:         credSvc,
		runnerSvc:       runnerSvc,
		planSvc:         planSvc,
		execSvc:         execSvc,
		maintSvc:        maintSvc,
		gitopsSvc:       gitopsSvc,
		rolloutSvc:      rolloutSvc,
		worker:          worker,
		scheduledWorker: scheduledWorker,
	}
}
