package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/metrics"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

type metricsSQLExecRepo struct {
	stubSQLExecRepo
	admitEngine   string
	admitMode     string
	controlStatus string
	controlEngine string
	controlMode   string
}

func (r *metricsSQLExecRepo) AdmitExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionAdmitRequest, proof string) (model.ChangeSQLExecution, error) {
	item, err := r.stubSQLExecRepo.AdmitExecutionWithAudit(ctx, actor, changeID, req, proof)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	item.Engine = r.admitEngine
	item.ExecutionMode = r.admitMode
	return item, nil
}

func (r *metricsSQLExecRepo) ControlExecutionWithAudit(ctx context.Context, actor AuthenticatedUser, changeID uint64, req model.ChangeSQLExecutionControlRequest) (model.ChangeSQLExecution, error) {
	item, err := r.stubSQLExecRepo.ControlExecutionWithAudit(ctx, actor, changeID, req)
	if err != nil {
		return model.ChangeSQLExecution{}, err
	}
	if r.controlStatus != "" {
		item.Status = r.controlStatus
	}
	item.Engine = r.controlEngine
	item.ExecutionMode = r.controlMode
	return item, nil
}

type metricsDDLRunnerRepo struct {
	heartbeatErr error
	claimRow     *DDLRunnerClaimedRow
	claimErr     error
	completeResp model.DDLRunnerCompleteResponse
	completeErr  error
}

func (r *metricsDDLRunnerRepo) ListRunners(context.Context) ([]model.DBDDLRunner, error) {
	return nil, nil
}
func (r *metricsDDLRunnerRepo) GetRunnerByID(context.Context, uint64) (*model.DBDDLRunnerRecord, error) {
	return nil, ErrDBDDLRunnerNotFound
}
func (r *metricsDDLRunnerRepo) VerifyRunnerScopeAndResources(context.Context, *uint64, []uint64) error {
	return nil
}
func (r *metricsDDLRunnerRepo) CreateRunnerWithAudit(context.Context, uint64, model.DBDDLRunnerRecord, time.Time) (model.DBDDLRunner, error) {
	return model.DBDDLRunner{}, nil
}
func (r *metricsDDLRunnerRepo) UpdateRunnerWithAudit(context.Context, uint64, uint64, DBDDLRunnerUpdateInput) (model.DBDDLRunner, error) {
	return model.DBDDLRunner{}, nil
}
func (r *metricsDDLRunnerRepo) RotateRunnerTokenWithAudit(context.Context, uint64, uint64, string, int, time.Time) (model.DBDDLRunner, *time.Time, error) {
	return model.DBDDLRunner{}, nil, nil
}
func (r *metricsDDLRunnerRepo) DeleteRunnerWithAudit(context.Context, uint64, uint64) error {
	return nil
}
func (r *metricsDDLRunnerRepo) AuthenticateRunnerTokenHash(context.Context, string) (*model.DBDDLRunnerRecord, error) {
	return nil, ErrDDLRunnerUnauthorized
}
func (r *metricsDDLRunnerRepo) RecordRunnerHeartbeat(_ context.Context, runnerID uint64, _ json.RawMessage) (model.DDLRunnerHeartbeatResponse, error) {
	if r.heartbeatErr != nil {
		return model.DDLRunnerHeartbeatResponse{}, r.heartbeatErr
	}
	return model.DDLRunnerHeartbeatResponse{RunnerID: runnerID, Status: model.DDLRunnerStatusActive, LastHeartbeatAt: time.Now().UTC()}, nil
}
func (r *metricsDDLRunnerRepo) ClaimNextRunnerJob(context.Context, model.DBDDLRunner, time.Duration) (*DDLRunnerClaimedRow, error) {
	if r.claimErr != nil {
		return nil, r.claimErr
	}
	return r.claimRow, nil
}
func (r *metricsDDLRunnerRepo) RenewRunnerLeaseAndPoll(context.Context, uint64, uint64, model.DDLRunnerLeaseRequest, time.Duration) (model.DDLRunnerLeaseResponse, error) {
	return model.DDLRunnerLeaseResponse{Renewed: true}, nil
}
func (r *metricsDDLRunnerRepo) CompleteRunnerJobWithAudit(context.Context, uint64, uint64, model.DDLRunnerCompleteRequest) (model.DDLRunnerCompleteResponse, error) {
	if r.completeErr != nil {
		return model.DDLRunnerCompleteResponse{}, r.completeErr
	}
	return r.completeResp, nil
}

func TestSQLExecAndDDLRunnerServices_MetricsWiring(t *testing.T) {
	reg := metrics.NewRegistry("1.9.0")
	kr := newTestExecKeyring(t)
	pgCT, _, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD("pg-ref-1"), "postgres://u:p@10.0.0.10:5432/appdb?sslmode=disable")
	if err != nil {
		t.Fatalf("encrypt pg dsn: %v", err)
	}
	mysqlCT, _, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD("mysql-ref-1"), "u:p@tcp(10.0.0.11:3306)/appdb")
	if err != nil {
		t.Fatalf("encrypt mysql dsn: %v", err)
	}

	planID := uint64(10)
	planSHA := strings.Repeat("a", 64)
	stagingTier := model.EnvironmentTierStaging
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.AccessScope{Unrestricted: true}}
	stepUp := &stubStepUpVerifier{proof: "totp:1:42"}

	repo := &metricsSQLExecRepo{
		admitEngine: model.DBExecEngineMySQL,
		admitMode:   model.SQLExecModeDMLSingleTX,
		stubSQLExecRepo: stubSQLExecRepo{
			preflight: SQLExecAdmitPreflight{
				ChangeID:              1,
				ChangeStatus:          model.ChangeStatusApproved,
				ExecutionKind:         model.ChangeExecutionKindManagedSQL,
				ParentEnvironmentTier: &stagingTier,
				TargetEnvironmentTier: model.EnvironmentTierStaging,
				ApprovedPlanID:        &planID,
				ApprovedPlanSHA256:    planSHA,
			},
		},
	}

	svc := NewSQLExecService(repo, stepUp, nil).
		WithRollbackSupport(kr, config.SQLExecConfig{AllowPrivate: true}).
		WithMetricsObserver(reg)

	// 1. AdmitExecution increments admitted_total.
	if _, err := svc.AdmitExecution(context.Background(), admin, 1, model.ChangeSQLExecutionAdmitRequest{
		ExpectedPlanSHA256: planSHA,
	}); err != nil {
		t.Fatalf("AdmitExecution: %v", err)
	}

	// 2. SQLExecWorker.RunOnce increments completed_total + duration_seconds (pre-dispatch drift -> failed).
	repo.claimed = &SQLExecClaimedRun{
		ExecutionID:                 50,
		ExecutionKey:                "EX-000050",
		ChangeRequestID:             1,
		PlanID:                      10,
		TargetResourceID:            10,
		ExecCredentialID:            1,
		ExecCredentialPolicyVersion: 1,
		Engine:                      model.DBExecEngineMySQL,
		ExecutionMode:               model.SQLExecModeDMLSingleTX,
		LeaseToken:                  "lease-1",
		AttemptEpoch:                1,
	}
	repo.dispatchCtx = &SQLExecDispatchContext{
		Change:          model.ChangeRequest{ID: 1, Status: model.ChangeStatusApproved}, // drifted -> failed pre-dispatch
		ChangeSpecValid: false,
	}
	worker := NewSQLExecWorker(repo, kr, config.SQLExecConfig{AllowPrivate: true}, nil, SQLExecWorkerOptions{WorkerID: "w-metrics"}).
		WithMetricsObserver(reg)
	if claimed, err := worker.RunOnce(context.Background()); err != nil || !claimed {
		t.Fatalf("worker.RunOnce claimed=%v err=%v", claimed, err)
	}

	// 3. ApproveCutover increments cutover_total (rejected then approved).
	repo.rollbackCtx = &SQLExecRollbackContext{
		Change: model.ChangeRequest{ID: 1, Status: model.ChangeStatusExecuting},
		Execution: model.ChangeSQLExecution{
			ID: 50, ExecutionKey: "EX-000050", Engine: model.DBExecEngineMySQL,
			ExecutionMode: model.SQLExecModeMySQLGhost, Status: model.SQLExecStatusRunning, // not awaiting_cutover -> rejected
			ExecCredentialPolicyVersion: 1,
		},
		Plan: model.ChangeSQLExecutionPlan{
			ID: 10, TargetResourceID: 10, TargetEnvironmentTier: model.EnvironmentTierStaging,
			DatabaseName: "appdb", ExecutionMode: model.SQLExecModeMySQLGhost,
		},
		Credential: model.DBExecCredentialRecord{
			DBExecCredential: model.DBExecCredential{
				ID: 1, ResourceID: 10, Engine: model.DBExecEngineMySQL,
				BoundHost: "10.0.0.11", BoundPort: 3306, AllowedDatabases: []string{"appdb"},
				AllowedModes: []string{model.SQLExecModeMySQLGhost}, Enabled: true, PolicyVersion: 1,
			},
			SecretRef: "mysql-ref-1", DSNCiphertext: mysqlCT,
		},
		LiveResource:          DBExecLiveResourceInfo{ResourceID: 10, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.11", ProfilePort: 3306},
		ParentEnvironmentTier: &stagingTier,
		TargetEnvironmentTier: model.EnvironmentTierStaging,
	}
	if _, err := svc.ApproveCutover(context.Background(), admin, 1, model.ChangeSQLExecutionCutoverRequest{}); err == nil {
		t.Fatal("expected cutover rejection when status=running")
	}
	repo.rollbackCtx.Execution.Status = model.SQLExecStatusAwaitingCutover
	if _, err := svc.ApproveCutover(context.Background(), admin, 1, model.ChangeSQLExecutionCutoverRequest{}); err != nil {
		t.Fatalf("ApproveCutover approved: %v", err)
	}

	// 4. RollbackExecution (PG succeeded + unknown + rejected).
	repo.rollbackCtx = &SQLExecRollbackContext{
		Change: model.ChangeRequest{ID: 2, Status: model.ChangeStatusCompleted},
		Execution: model.ChangeSQLExecution{
			ID: 51, ExecutionKey: "EX-000051", Engine: model.DBExecEnginePostgreSQL,
			ExecutionMode: model.SQLExecModeDMLBatched, Status: model.SQLExecStatusSucceeded,
			ExecCredentialPolicyVersion: 1,
			RecoveryCoords: &model.SQLExecRecoveryCoords{
				Engine:           model.DBExecEnginePostgreSQL,
				PGRollbackSchema: model.PGRollbackSchemaName,
				PGRollbackTable:  "rb_ex_000051",
			},
		},
		Plan: model.ChangeSQLExecutionPlan{
			ID: 11, TargetResourceID: 11, TargetEnvironmentTier: model.EnvironmentTierStaging,
			DatabaseName: "appdb", ExecutionMode: model.SQLExecModeDMLBatched,
			RenderedSteps: []model.SQLExecPlanStep{{Ordinal: 1, Kind: "dml_batched", DatabaseName: "appdb", TableName: "orders"}},
		},
		Credential: model.DBExecCredentialRecord{
			DBExecCredential: model.DBExecCredential{
				ID: 2, ResourceID: 11, Engine: model.DBExecEnginePostgreSQL,
				BoundHost: "10.0.0.10", BoundPort: 5432, AllowedDatabases: []string{"appdb"},
				AllowedModes: []string{model.SQLExecModeDMLBatched}, Enabled: true, PolicyVersion: 1,
			},
			SecretRef: "pg-ref-1", DSNCiphertext: pgCT,
		},
		LiveResource:          DBExecLiveResourceInfo{ResourceID: 11, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.10", ProfilePort: 5432},
		ParentEnvironmentTier: &stagingTier,
		TargetEnvironmentTier: model.EnvironmentTierStaging,
	}
	svc.WithPGRollbackExecutor(func(context.Context, string, sqlexec.DSNPolicy, sqlexec.TargetPin, model.SQLExecPlanStep, model.SQLExecRecoveryCoords, model.SQLExecPlanBounds) sqlexec.PGRollbackResult {
		return sqlexec.PGRollbackResult{Outcome: sqlexec.ExecOutcomeSucceeded, Telemetry: model.SQLExecRollbackTelemetry{RestoredRows: 3}}
	})
	if _, err := svc.RollbackExecution(context.Background(), admin, 2, model.ChangeSQLExecutionRollbackRequest{
		Reason: "Rollback after staging verification",
	}); err != nil {
		t.Fatalf("PG rollback succeeded: %v", err)
	}
	svc.WithPGRollbackExecutor(func(context.Context, string, sqlexec.DSNPolicy, sqlexec.TargetPin, model.SQLExecPlanStep, model.SQLExecRecoveryCoords, model.SQLExecPlanBounds) sqlexec.PGRollbackResult {
		return sqlexec.PGRollbackResult{Outcome: sqlexec.ExecOutcomeUnknown, ErrorCode: model.SQLExecErrCommitAmbiguous, ErrorSummary: "EOF during commit"}
	})
	if _, err := svc.RollbackExecution(context.Background(), admin, 2, model.ChangeSQLExecutionRollbackRequest{
		Reason: "Rollback hitting ambiguous commit",
	}); !errors.Is(err, ErrSQLExecCommitAmbiguous) {
		t.Fatalf("expected ErrSQLExecCommitAmbiguous, got %v", err)
	}
	repo.rollbackCtx.Execution.Status = model.SQLExecStatusQueued // invalid state -> rejected
	if _, err := svc.RollbackExecution(context.Background(), admin, 2, model.ChangeSQLExecutionRollbackRequest{
		Reason: "Rollback rejected because status queued",
	}); !errors.Is(err, ErrSQLExecInvalidState) {
		t.Fatalf("expected ErrSQLExecInvalidState, got %v", err)
	}

	// 5. ControlExecution immediate cancel of queued/paused execution records cancelled once (skipping duration histogram),
	// whereas signaling a running execution does NOT double-count before worker finalization.
	repo.controlEngine = model.DBExecEngineMySQL
	repo.controlMode = model.SQLExecModeDMLBatched
	repo.controlStatus = model.SQLExecStatusRunning
	if _, err := svc.ControlExecution(context.Background(), admin, 1, model.ChangeSQLExecutionControlRequest{
		Action: model.SQLExecSignalCancel,
	}); err != nil {
		t.Fatalf("ControlExecution signal cancel running: %v", err)
	}
	repo.controlStatus = model.SQLExecStatusCancelled
	if _, err := svc.ControlExecution(context.Background(), admin, 1, model.ChangeSQLExecutionControlRequest{
		Action: model.SQLExecSignalCancel,
	}); err != nil {
		t.Fatalf("ControlExecution immediate cancel queued: %v", err)
	}

	// 6. ReconcileExecution increments reconcile_total.
	repo.preflight.ExecutionStatus = model.SQLExecStatusUnknown
	if _, err := svc.ReconcileExecution(context.Background(), admin, 1, model.ChangeSQLExecutionReconcileRequest{
		FinalOutcome: model.SQLExecStatusSucceeded,
		Note:         "Verified target rows match intended state",
	}); err != nil {
		t.Fatalf("ReconcileExecution: %v", err)
	}

	// 7. DBDDLRunnerService heartbeats (ok, error on DB outage, rejected on auth), claims, and completions.
	runnerRepo := &metricsDDLRunnerRepo{}
	runnerSvc := NewDBDDLRunnerService(runnerRepo, kr, nil).WithMetricsObserver(reg)
	runner := model.DBDDLRunner{ID: 7, Status: model.DDLRunnerStatusActive}

	if _, err := runnerSvc.RecordHeartbeat(context.Background(), runner, model.DDLRunnerHeartbeatRequest{RunnerVersion: "v1.9.0"}); err != nil {
		t.Fatalf("RecordHeartbeat ok: %v", err)
	}
	runnerRepo.heartbeatErr = errors.New("db unavailable")
	if _, err := runnerSvc.RecordHeartbeat(context.Background(), runner, model.DDLRunnerHeartbeatRequest{}); err == nil {
		t.Fatal("expected heartbeat error")
	}
	runnerRepo.heartbeatErr = ErrDDLRunnerUnauthorized
	if _, err := runnerSvc.RecordHeartbeat(context.Background(), runner, model.DDLRunnerHeartbeatRequest{}); err == nil {
		t.Fatal("expected heartbeat unauthorized")
	}
	runnerRepo.heartbeatErr = nil

	// Empty claim, rejected claim, and claimed mysql_ghost.
	if _, err := runnerSvc.ClaimJob(context.Background(), runner); err != nil {
		t.Fatalf("ClaimJob empty: %v", err)
	}
	runnerRepo.claimErr = errors.New("claim failed")
	if _, err := runnerSvc.ClaimJob(context.Background(), runner); err == nil {
		t.Fatal("expected claim error")
	}
	runnerRepo.claimErr = nil
	runnerRepo.claimRow = &DDLRunnerClaimedRow{
		JobKind:                 model.DDLRunnerJobKindMySQLGhost,
		ExecutionID:             60,
		LeaseExpiresAt:          time.Now().UTC().Add(time.Minute),
		CredentialSecretRef:     "mysql-ref-1",
		CredentialDSNCiphertext: mysqlCT,
	}
	if _, err := runnerSvc.ClaimJob(context.Background(), runner); err != nil {
		t.Fatalf("ClaimJob claimed: %v", err)
	}

	// CompleteJob: mysql_ghost succeeded + cancelled with unknown duration (-1), flashback_plan (ignored), flashback_apply rolled_back & unknown.
	runnerRepo.completeResp = model.DDLRunnerCompleteResponse{
		ExecutionID: 60, Status: model.SQLExecStatusSucceeded,
		JobKind: model.DDLRunnerJobKindMySQLGhost, Engine: model.DBExecEngineMySQL,
		ExecutionMode: model.SQLExecModeMySQLGhost, Duration: 8 * time.Second,
	}
	if _, err := runnerSvc.CompleteJob(context.Background(), runner, 60, model.DDLRunnerCompleteRequest{
		LeaseToken: "lt", AttemptEpoch: 1, Outcome: model.SQLExecStatusSucceeded,
	}); err != nil {
		t.Fatalf("CompleteJob ghost: %v", err)
	}
	runnerRepo.completeResp = model.DDLRunnerCompleteResponse{
		ExecutionID: 64, Status: model.SQLExecStatusCancelled,
		JobKind: model.DDLRunnerJobKindMySQLGhost, Engine: model.DBExecEngineMySQL,
		ExecutionMode: model.SQLExecModeMySQLGhost, Duration: -1,
	}
	if _, err := runnerSvc.CompleteJob(context.Background(), runner, 64, model.DDLRunnerCompleteRequest{
		LeaseToken: "lt", AttemptEpoch: 1, Outcome: model.SQLExecStatusCancelled,
	}); err != nil {
		t.Fatalf("CompleteJob ghost cancelled unknown dur: %v", err)
	}
	runnerRepo.completeResp = model.DDLRunnerCompleteResponse{
		ExecutionID: 61, Status: model.SQLExecStatusSucceeded,
		JobKind: model.DDLRunnerJobKindFlashbackPlan, Engine: model.DBExecEngineMySQL,
		ExecutionMode: model.SQLExecModeDMLBatched, Duration: time.Second,
	}
	if _, err := runnerSvc.CompleteJob(context.Background(), runner, 61, model.DDLRunnerCompleteRequest{
		LeaseToken: "lt", AttemptEpoch: 1, Outcome: model.SQLExecStatusSucceeded,
	}); err != nil {
		t.Fatalf("CompleteJob flashback_plan: %v", err)
	}
	runnerRepo.completeResp = model.DDLRunnerCompleteResponse{
		ExecutionID: 62, Status: model.SQLExecStatusRolledBack,
		JobKind: model.DDLRunnerJobKindFlashbackApply, Engine: model.DBExecEngineMySQL,
		ExecutionMode: model.SQLExecModeDMLBatched, Duration: 3 * time.Second,
	}
	if _, err := runnerSvc.CompleteJob(context.Background(), runner, 62, model.DDLRunnerCompleteRequest{
		LeaseToken: "lt", AttemptEpoch: 1, Outcome: model.SQLExecStatusRolledBack,
	}); err != nil {
		t.Fatalf("CompleteJob flashback_apply rolled_back: %v", err)
	}
	runnerRepo.completeResp = model.DDLRunnerCompleteResponse{
		ExecutionID: 63, Status: model.SQLExecStatusUnknown,
		JobKind: model.DDLRunnerJobKindFlashbackApply, Engine: model.DBExecEngineMySQL,
		ExecutionMode: model.SQLExecModeDMLBatched, Duration: 4 * time.Second,
	}
	if _, err := runnerSvc.CompleteJob(context.Background(), runner, 63, model.DDLRunnerCompleteRequest{
		LeaseToken: "lt", AttemptEpoch: 1, Outcome: model.SQLExecStatusUnknown,
	}); err != nil {
		t.Fatalf("CompleteJob flashback_apply unknown: %v", err)
	}

	var buf bytes.Buffer
	reg.WritePrometheus(&buf)
	body := buf.String()

	for _, want := range []string{
		`controlhub_sql_exec_admitted_total{engine="mysql",execution_mode="dml_single_tx",environment_tier="staging"} 1`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_single_tx",outcome="failed"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="dml_single_tx",outcome="failed"} 1`,
		// Immediate cancel of queued/paused execution increments completed_total{outcome="cancelled"} once without skewing duration histogram.
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_batched",outcome="cancelled"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="dml_batched",outcome="cancelled"} 0`,
		`controlhub_sql_exec_cutover_total{outcome="approved"} 1`,
		`controlhub_sql_exec_cutover_total{outcome="rejected"} 1`,
		// Rollbacks record strictly in controlhub_sql_exec_rollback_total (ZERO double-counting in completed_total!).
		`controlhub_sql_exec_rollback_total{engine="postgresql",outcome="succeeded"} 1`,
		`controlhub_sql_exec_rollback_total{engine="postgresql",outcome="unknown"} 1`,
		`controlhub_sql_exec_rollback_total{engine="postgresql",outcome="rejected"} 1`,
		`controlhub_sql_exec_completed_total{engine="postgresql",execution_mode="dml_batched",outcome="rolled_back"} 0`,
		`controlhub_sql_exec_completed_total{engine="postgresql",execution_mode="dml_batched",outcome="unknown"} 0`,
		`controlhub_sql_exec_reconcile_total{final_outcome="succeeded"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="ok"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="error"} 1`,
		`controlhub_ddl_runner_heartbeats_total{outcome="rejected"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="none",outcome="empty"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="none",outcome="rejected"} 1`,
		`controlhub_ddl_runner_claims_total{job_kind="mysql_ghost",outcome="claimed"} 1`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="mysql_ghost",outcome="succeeded"} 1`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="mysql_ghost",outcome="cancelled"} 1`,
		`controlhub_sql_exec_duration_seconds_count{engine="mysql",execution_mode="mysql_ghost",outcome="cancelled"} 0`,
		// flashback_plan and flashback_apply must NOT increment mysql dml_batched completed_total!
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_batched",outcome="succeeded"} 0`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_batched",outcome="rolled_back"} 0`,
		`controlhub_sql_exec_completed_total{engine="mysql",execution_mode="dml_batched",outcome="unknown"} 0`,
		`controlhub_sql_exec_rollback_total{engine="mysql",outcome="succeeded"} 1`,
		`controlhub_sql_exec_rollback_total{engine="mysql",outcome="unknown"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Prometheus output missing expected line %q", want)
		}
	}
}
