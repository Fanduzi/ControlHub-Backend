package serverboot

import (
	"database/sql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqlexec"
)

type sqlExecSubsystems struct {
	credSvc   *service.DBExecCredentialService
	runnerSvc *service.DBDDLRunnerService
	planSvc   *service.SQLExecPlanService
	execSvc   *service.SQLExecService
	worker    *service.SQLExecWorker
}

func buildSQLExecSubsystems(
	db *sql.DB,
	cfg config.Config,
	keyring *credvault.Keyring,
	stepUp service.SQLExecStepUpVerifier,
	replicaID string,
) sqlExecSubsystems {
	if db == nil || keyring == nil {
		return sqlExecSubsystems{}
	}
	credRepo := mysql.NewDBExecCredentialRepository(db)
	runnerRepo := mysql.NewDBDDLRunnerRepository(db)
	planRepo := mysql.NewSQLExecPlanRepository(db)
	execRepo := mysql.NewSQLExecRepository(db)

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
	planSvc := service.NewSQLExecPlanService(planRepo, credRepo, keyring, cfg.SQLExec, dsClient, RealClock{})
	execSvc := service.NewSQLExecService(execRepo, stepUp, RealClock{}).WithRollbackSupport(keyring, cfg.SQLExec)

	var worker *service.SQLExecWorker
	if cfg.SQLExec.WorkerEnabled {
		worker = service.NewSQLExecWorker(execRepo, keyring, cfg.SQLExec, RealClock{}, service.SQLExecWorkerOptions{
			WorkerID: "sqlexec-" + replicaID,
		})
		worker.Start()
	}

	return sqlExecSubsystems{
		credSvc:   credSvc,
		runnerSvc: runnerSvc,
		planSvc:   planSvc,
		execSvc:   execSvc,
		worker:    worker,
	}
}
