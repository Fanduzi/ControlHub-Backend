package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
)

func TestSQLExecPlanService_Wave2ModesAndBounds(t *testing.T) {
	kr := newTestExecKeyring(t)
	ct, keyID, _ := kr.EncryptContext(context.Background(), DBExecCredentialAAD("0123456789abcdef0123456789abcdef"), "exec:pw@tcp(10.0.0.10:3306)/appdb")
	pgCT, _, _ := kr.EncryptContext(context.Background(), DBExecCredentialAAD("fedcba9876543210fedcba9876543210"), "postgres://exec:pw@10.0.0.11:5432/execpg?sslmode=disable")

	credRepo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			1: {
				DBExecCredential: model.DBExecCredential{
					ID: 1, Name: "mysql-rw", ResourceID: 10, Engine: model.DBExecEngineMySQL,
					BoundHost: "10.0.0.10", BoundPort: 3306, AllowedDatabases: []string{"appdb"},
					AllowedModes:        []string{model.SQLExecModeDMLBatched, model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace},
					MaxDMLRowsPerChange: 100000, KeyID: keyID, Enabled: true, PolicyVersion: 1,
				},
				SecretRef: "0123456789abcdef0123456789abcdef", DSNCiphertext: ct,
			},
			2: {
				DBExecCredential: model.DBExecCredential{
					ID: 2, Name: "pg-rw", ResourceID: 11, Engine: model.DBExecEnginePostgreSQL,
					BoundHost: "10.0.0.11", BoundPort: 5432, AllowedDatabases: []string{"execpg"},
					AllowedModes:        []string{model.SQLExecModeDMLBatched, model.SQLExecModePGSafeDDL},
					MaxDMLRowsPerChange: 100000, KeyID: keyID, Enabled: true, PolicyVersion: 1,
				},
				SecretRef: "fedcba9876543210fedcba9876543210", DSNCiphertext: pgCT,
			},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			10: {ResourceID: 10, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.10", ProfilePort: 3306},
			11: {ResourceID: 11, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.11", ProfilePort: 5432},
		},
	}
	stgTier := model.EnvironmentTierStaging
	planRepo := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID: 1, ChangeType: model.ChangeTypeDatabaseDML, ChangeStatus: model.ChangeStatusDraft,
			ChangeSpecSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			EnvironmentTier:  &stgTier,
		},
	}

	svc := NewSQLExecPlanService(planRepo, credRepo, kr, config.SQLExecConfig{AllowPrivate: true}, nil, nil).WithTableInspector(
		func(_ context.Context, engine, _, dbName, schemaName, tbl string, _ sqlexec.DSNPolicy, _ sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			se := "InnoDB"
			ver := "8.0.46"
			flavor := "mysql_80"
			var rv *int64
			if engine == model.DBExecEnginePostgreSQL {
				se = "permanent"
				ver = "16.4"
				flavor = "postgresql"
			} else {
				v := int64(0)
				rv = &v
			}
			return sqlexec.TableSafetyMetadata{
				Engine: engine, ServerFlavor: flavor, EngineVersion: ver,
				DatabaseName: dbName, SchemaName: schemaName, TableName: tbl,
				Exists: true, IsBaseTable: true, StorageEngine: se,
				PrimaryKeyColumns: []string{"id"}, PrimaryKeyDataType: "int64",
				InnoDBTotalRowVers: rv,
				Columns: map[string]sqlexec.ColumnMeta{
					"id":     {Name: "id", DataType: "bigint"},
					"status": {Name: "status", DataType: "varchar"},
				},
			}, nil
		},
	)

	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// 1. PG dml_batched with opt-in local rollback compiles cleanly.
	batchSize := uint32(500)
	enableRB := true
	ttl := uint32(48)
	plan, err := svc.CompileAndAttach(context.Background(), editor, 1, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:                 "UPDATE orders SET status = 'archived' WHERE status = 'pending'",
		ExecCredentialID:    2,
		DatabaseName:        "execpg",
		ExecutionMode:       model.SQLExecModeDMLBatched,
		BatchSize:           &batchSize,
		EnableLocalRollback: &enableRB,
		RollbackTTLHours:    &ttl,
	})
	if err != nil {
		t.Fatalf("compile PG dml_batched failed: %v", err)
	}
	if plan.ExecutionMode != model.SQLExecModeDMLBatched || !plan.Bounds.EnableLocalRollback || plan.Bounds.RollbackTTLHours != 48 {
		t.Fatalf("unexpected PG dml_batched plan bounds: %+v", plan.Bounds)
	}

	// 2. PG two-phase ADD CONSTRAINT compiles to 2 durable steps.
	pgDDLPlan, err := svc.CompileAndAttach(context.Background(), editor, 1, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "ALTER TABLE orders ADD CONSTRAINT chk_status_ok CHECK (status <> '')",
		ExecCredentialID: 2,
		DatabaseName:     "execpg",
		ExecutionMode:    model.SQLExecModePGSafeDDL,
	})
	if err != nil {
		t.Fatalf("compile PG two-phase DDL failed: %v", err)
	}
	if len(pgDDLPlan.RenderedSteps) != 2 {
		t.Fatalf("expected 2 rendered steps for two-phase constraint, got %d", len(pgDDLPlan.RenderedSteps))
	}

	// 3. mysql_ghost remains rejected in Wave 2.
	if _, err := svc.CompileAndAttach(context.Background(), editor, 1, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "ALTER TABLE orders ADD COLUMN x INT",
		ExecCredentialID: 1,
		DatabaseName:     "appdb",
		ExecutionMode:    model.SQLExecModeMySQLGhost,
	}); !errors.Is(err, ErrSQLExecPlanRejected) {
		t.Fatalf("expected ErrSQLExecPlanRejected for mysql_ghost in Wave 2, got %v", err)
	}
}

func TestSQLExecService_ControlAndRollbackGovernance(t *testing.T) {
	kr := newTestExecKeyring(t)
	pgCT, _, _ := kr.EncryptContext(context.Background(), DBExecCredentialAAD("fedcba9876543210fedcba9876543210"), "postgres://exec:pw@10.0.0.11:5432/execpg?sslmode=disable")

	prodTier := model.EnvironmentTierProduction
	stgTier := model.EnvironmentTierStaging

	repo := &stubSQLExecRepo{}
	stepUp := &stubStepUpVerifier{proof: "totp-proof-rb"}
	svc := NewSQLExecService(repo, stepUp, nil).WithRollbackSupport(kr, config.SQLExecConfig{AllowPrivate: true})

	// Viewer cannot control or rollback.
	viewer := AuthenticatedUser{ID: 9, Role: "viewer"}
	if _, err := svc.ControlExecution(context.Background(), viewer, 1, model.ChangeSQLExecutionControlRequest{Action: "pause"}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer control expected forbidden, got %v", err)
	}
	if _, err := svc.RollbackExecution(context.Background(), viewer, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "revert rows"}); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer rollback expected forbidden, got %v", err)
	}

	// Control validation: throttle_update requires at least one param, bounds enforced.
	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	if _, err := svc.ControlExecution(context.Background(), editor, 1, model.ChangeSQLExecutionControlRequest{Action: "throttle_update"}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("empty throttle_update expected ErrValidationFailed, got %v", err)
	}
	tooSmall := uint32(50)
	if _, err := svc.ControlExecution(context.Background(), editor, 1, model.ChangeSQLExecutionControlRequest{Action: "throttle_update", BatchSize: &tooSmall}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("batchSize=50 expected ErrValidationFailed, got %v", err)
	}
	validBatch := uint32(250)
	if _, err := svc.ControlExecution(context.Background(), editor, 1, model.ChangeSQLExecutionControlRequest{Action: "throttle_update", BatchSize: &validBatch}); err != nil {
		t.Fatalf("valid throttle_update failed: %v", err)
	}

	// Production rollback requires Step-Up TOTP!
	baseRB := func(tier *string) *SQLExecRollbackContext {
		return &SQLExecRollbackContext{
			Change: model.ChangeRequest{ID: 1},
			Execution: model.ChangeSQLExecution{
				ID: 10, ExecutionKey: "SQLEXEC-000010", ChangeRequestID: 1,
				Status: model.SQLExecStatusSucceeded, Engine: model.DBExecEnginePostgreSQL,
				ExecutionMode: model.SQLExecModeDMLBatched,
				RecoveryCoords: &model.SQLExecRecoveryCoords{
					Engine:           model.DBExecEnginePostgreSQL,
					PGRollbackSchema: model.PGRollbackSchemaName,
					PGRollbackTable:  "rb_sqlexec_000010",
				},
			},
			Plan: model.ChangeSQLExecutionPlan{
				ID: 5, ExecutionMode: model.SQLExecModeDMLBatched,
				RenderedSteps: []model.SQLExecPlanStep{{Ordinal: 1, DatabaseName: "execpg", SchemaName: "public", TableName: "orders", PKColumn: "id"}},
			},
			Credential: model.DBExecCredentialRecord{
				DBExecCredential: model.DBExecCredential{ID: 2, Enabled: true, BoundHost: "10.0.0.11", BoundPort: 5432},
				SecretRef:        "fedcba9876543210fedcba9876543210", DSNCiphertext: pgCT,
			},
			LiveResource:          DBExecLiveResourceInfo{ResourceID: 11, ResourceType: "database_instance", ProfileHost: "10.0.0.11", ProfilePort: 5432},
			ParentEnvironmentTier: tier,
			TargetEnvironmentTier: *tier,
		}
	}

	// Active freeze blocks rollback.
	frozen := baseRB(&stgTier)
	frozen.BlockingFreezes = []model.GovernanceWindow{{ID: 99}}
	repo.rollbackCtx = frozen
	if _, err := svc.RollbackExecution(context.Background(), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "revert rows"}); !errors.Is(err, ErrChangeFreezeActive) {
		t.Fatalf("active freeze must block rollback, got %v", err)
	}

	// Production rollback without valid TOTP -> ErrSQLExecStepUpRequired.
	repo.rollbackCtx = baseRB(&prodTier)
	stepUp.err = ErrDBRemediationStepUpRequired
	ctxProd := WithActorMFAState(context.Background(), true, true)
	if _, err := svc.RollbackExecution(ctxProd, editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "revert prod rows"}); !errors.Is(err, ErrSQLExecStepUpRequired) {
		t.Fatalf("production rollback without TOTP expected ErrSQLExecStepUpRequired, got %v", err)
	}

	// Staging CAS drift-safe rollback succeeds and returns exact telemetry.
	stepUp.err = nil
	repo.rollbackCtx = baseRB(&stgTier)
	svc.WithPGRollbackExecutor(func(context.Context, string, sqlexec.DSNPolicy, sqlexec.TargetPin, model.SQLExecPlanStep, model.SQLExecRecoveryCoords, model.SQLExecPlanBounds) sqlexec.PGRollbackResult {
		return sqlexec.PGRollbackResult{
			Outcome: sqlexec.ExecOutcomeSucceeded,
			Telemetry: model.SQLExecRollbackTelemetry{
				RestoredRows:       19,
				SkippedDriftedRows: 1,
				FailedRows:         0,
				RollbackTable:      "rb_sqlexec_000010",
				RolledBackAtUTC:    time.Now().UTC().Format(time.RFC3339Nano),
			},
		}
	})
	resp, err := svc.RollbackExecution(context.Background(), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "revert staging rows"})
	if err != nil {
		t.Fatalf("staging rollback failed: %v", err)
	}
	if resp.Execution.Status != model.SQLExecStatusRolledBack || resp.Rollback.RestoredRows != 19 || resp.Rollback.SkippedDriftedRows != 1 {
		t.Fatalf("unexpected rollback response: %+v", resp)
	}
	if repo.rollbackBeginCnt != 1 || repo.rollbackFin == nil || repo.rollbackFin.LeaseToken == "" {
		t.Fatalf("expected lease-fenced rollback begin+finalize, got beginCnt=%d fin=%+v", repo.rollbackBeginCnt, repo.rollbackFin)
	}

	// P0 #1: Competing admission / active target DB lock blocks BeginRollbackWithAudit -> ErrSQLExecTargetBusy.
	repo.rollbackBeginErr = ErrSQLExecTargetBusy
	if _, err := svc.RollbackExecution(context.Background(), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "competing lock"}); !errors.Is(err, ErrSQLExecTargetBusy) {
		t.Fatalf("expected ErrSQLExecTargetBusy when lock busy, got %v", err)
	}
	repo.rollbackBeginErr = nil

	// P0 #1: Detached settlement survives HTTP client disconnect AFTER PG commit!
	reqCtx, cancelReq := context.WithCancel(context.Background())
	svc.WithPGRollbackExecutor(func(context.Context, string, sqlexec.DSNPolicy, sqlexec.TargetPin, model.SQLExecPlanStep, model.SQLExecRecoveryCoords, model.SQLExecPlanBounds) sqlexec.PGRollbackResult {
		// Simulate client disconnecting right after PG commits!
		cancelReq()
		return sqlexec.PGRollbackResult{
			Outcome: sqlexec.ExecOutcomeSucceeded,
			Telemetry: model.SQLExecRollbackTelemetry{
				RestoredRows:    5,
				RollbackTable:   "rb_sqlexec_000010",
				RolledBackAtUTC: time.Now().UTC().Format(time.RFC3339Nano),
			},
		}
	})
	respDetached, err := svc.RollbackExecution(reqCtx, editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "client disconnect after commit"})
	if err != nil || respDetached.Execution.Status != model.SQLExecStatusRolledBack {
		t.Fatalf("detached settlement after client disconnect failed: err=%v resp=%+v", err, respDetached)
	}
	if repo.rollbackFinCtxErr != nil {
		t.Fatalf("expected FinalizeRollbackWithAudit to receive non-cancelled detached context, got err=%v", repo.rollbackFinCtxErr)
	}

	// P0 #2: Policy version drift and tier drift block rollback!
	driftedPol := baseRB(&stgTier)
	driftedPol.Execution.ExecCredentialPolicyVersion = 2
	driftedPol.Credential.PolicyVersion = 3
	repo.rollbackCtx = driftedPol
	if _, err := svc.RollbackExecution(context.Background(), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "policy drift"}); !errors.Is(err, ErrSQLExecPlanMismatch) {
		t.Fatalf("policy_version drift must block rollback with ErrSQLExecPlanMismatch, got %v", err)
	}
	driftedTier := baseRB(&stgTier)
	driftedTier.Plan.TargetEnvironmentTier = model.EnvironmentTierStaging
	driftedTier.LiveResource.EnvironmentTier = model.EnvironmentTierProduction
	repo.rollbackCtx = driftedTier
	if _, err := svc.RollbackExecution(WithActorMFAState(context.Background(), true, true), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "tier drift"}); !errors.Is(err, ErrSQLExecPlanMismatch) {
		t.Fatalf("environment tier drift must block rollback with ErrSQLExecPlanMismatch, got %v", err)
	}

	// P1 #1: Uncertain PG rollback commit settles execution to unknown and returns ErrSQLExecCommitAmbiguous!
	repo.rollbackCtx = baseRB(&stgTier)
	svc.WithPGRollbackExecutor(func(context.Context, string, sqlexec.DSNPolicy, sqlexec.TargetPin, model.SQLExecPlanStep, model.SQLExecRecoveryCoords, model.SQLExecPlanBounds) sqlexec.PGRollbackResult {
		return sqlexec.PGRollbackResult{
			Outcome:      sqlexec.ExecOutcomeUnknown,
			ErrorCode:    model.SQLExecErrCommitAmbiguous,
			ErrorSummary: "rollback commit lost",
			Telemetry:    model.SQLExecRollbackTelemetry{RollbackTable: "rb_sqlexec_000010"},
		}
	})
	unkResp, unkErr := svc.RollbackExecution(context.Background(), editor, 1, model.ChangeSQLExecutionRollbackRequest{Reason: "ambiguous commit"})
	if !errors.Is(unkErr, ErrSQLExecCommitAmbiguous) || unkResp.Execution.Status != model.SQLExecStatusUnknown {
		t.Fatalf("expected ErrSQLExecCommitAmbiguous + status=unknown, got err=%v resp=%+v", unkErr, unkResp)
	}

	// P1 #1: ReconcileExecution accepts finalOutcome="rolled_back"!
	admin := AuthenticatedUser{ID: 1, Role: "admin"}
	repo.preflight = SQLExecAdmitPreflight{
		ChangeID: 1, ChangeStatus: model.ChangeStatusCompleted, ExecutionKind: model.ChangeExecutionKindManagedSQL,
		ParentEnvironmentTier: &stgTier, TargetEnvironmentTier: model.EnvironmentTierStaging,
		ExecutionStatus: model.SQLExecStatusUnknown,
	}
	if _, err := svc.ReconcileExecution(context.Background(), admin, 1, model.ChangeSQLExecutionReconcileRequest{
		FinalOutcome: model.SQLExecStatusRolledBack,
		Note:         "Verified target PostgreSQL rows were restored cleanly.",
	}); err != nil {
		t.Fatalf("reconcile finalOutcome=rolled_back failed: %v", err)
	}
}

func TestSQLExecPlanService_TiDBLintDialectMapping(t *testing.T) {
	kr := newTestExecKeyring(t)
	tidbCT, keyID, _ := kr.EncryptContext(context.Background(), DBExecCredentialAAD("11223344556677889900aabbccddeeff"), "exec:pw@tcp(10.0.0.12:4000)/appdb")
	credRepo := &stubDBExecCredRepo{
		creds: map[uint64]model.DBExecCredentialRecord{
			3: {
				DBExecCredential: model.DBExecCredential{
					ID: 3, Name: "tidb-rw", ResourceID: 12, Engine: model.DBExecEngineTiDB,
					BoundHost: "10.0.0.12", BoundPort: 4000, AllowedDatabases: []string{"appdb"},
					AllowedModes:        []string{model.SQLExecModeTiDBNative, model.SQLExecModeDMLSingleTX},
					MaxDMLRowsPerChange: 1000, KeyID: keyID, Enabled: true, PolicyVersion: 1,
				},
				SecretRef: "11223344556677889900aabbccddeeff", DSNCiphertext: tidbCT,
			},
		},
		liveRes: map[uint64]DBExecLiveResourceInfo{
			12: {ResourceID: 12, ResourceType: "database_instance", EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.12", ProfilePort: 4000},
		},
	}
	stgTier := model.EnvironmentTierStaging
	planRepo := &stubSQLExecPlanRepo{
		parent: SQLExecPlanCompileParent{
			ChangeID: 1, ChangeType: model.ChangeTypeDatabaseDML, ChangeStatus: model.ChangeStatusDraft,
			ChangeSpecSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			EnvironmentTier:  &stgTier,
		},
	}

	svc := NewSQLExecPlanService(planRepo, credRepo, kr, config.SQLExecConfig{AllowPrivate: true}, nil, nil).WithTableInspector(
		func(_ context.Context, engine, _, dbName, schemaName, tbl string, _ sqlexec.DSNPolicy, _ sqlexec.TargetPin) (sqlexec.TableSafetyMetadata, error) {
			return sqlexec.TableSafetyMetadata{
				Engine: engine, ServerFlavor: "tidb", EngineVersion: "7.5.2",
				DatabaseName: dbName, SchemaName: schemaName, TableName: tbl,
				Exists: true, IsBaseTable: true, StorageEngine: "InnoDB",
				PrimaryKeyColumns: []string{"id"}, PrimaryKeyDataType: "int64",
				Columns: map[string]sqlexec.ColumnMeta{
					"id":     {Name: "id", DataType: "bigint"},
					"status": {Name: "status", DataType: "varchar"},
				},
			}, nil
		},
	)

	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// 1. Inline SQL on a TiDB credential maps tidb -> mysql for sqllint while preserving PhysicalEngine=tidb.
	inlinePlan, err := svc.CompileAndAttach(context.Background(), editor, 1, model.ChangeSQLExecutionPlanCreateRequest{
		SQL:              "ALTER TABLE orders ADD COLUMN note VARCHAR(64) NULL",
		ExecCredentialID: 3,
		DatabaseName:     "appdb",
		ExecutionMode:    model.SQLExecModeTiDBNative,
	})
	if err != nil {
		t.Fatalf("compile inline TiDB DDL failed: %v", err)
	}
	if inlinePlan.PhysicalEngine != model.DBExecEngineTiDB || inlinePlan.ExecutionMode != model.SQLExecModeTiDBNative {
		t.Fatalf("unexpected TiDB inline plan metadata: %+v", inlinePlan)
	}

	// 2. Pinned precheck (stored with sqllint dialect Engine="mysql") compiles cleanly against a TiDB credential.
	precheckID := uint64(42)
	targetID := uint64(12)
	planRepo.parent.Precheck = &model.ChangeSQLPrecheck{
		ID:               precheckID,
		ChangeRequestID:  1,
		ChangeSpecSHA256: planRepo.parent.ChangeSpecSHA256,
		Engine:           "mysql",
		TargetResourceID: &targetID,
		DatabaseName:     "appdb",
		SQLText:          "ALTER TABLE orders ADD INDEX idx_status (status)",
		SQLSHA256:        "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	precheckPlan, err := svc.CompileAndAttach(context.Background(), editor, 1, model.ChangeSQLExecutionPlanCreateRequest{
		PrecheckID:       &precheckID,
		ExecCredentialID: 3,
		DatabaseName:     "appdb",
		ExecutionMode:    model.SQLExecModeTiDBNative,
	})
	if err != nil {
		t.Fatalf("compile pinned TiDB precheck failed: %v", err)
	}
	if precheckPlan.PhysicalEngine != model.DBExecEngineTiDB || precheckPlan.ExecutionMode != model.SQLExecModeTiDBNative {
		t.Fatalf("unexpected TiDB precheck plan metadata: %+v", precheckPlan)
	}
}
