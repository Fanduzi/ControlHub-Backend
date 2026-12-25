package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/sqlexec"
	"github.com/fan/controlhub/internal/sqllint"
)

type fakeMaintRepo struct {
	liveInfo  *DBExecLiveResourceInfo
	liveErr   error
	lockResp  model.DBClusterMaintenanceLockResponse
	lockErr   error
	scopeKey  string
	memberIDs []uint64
	ghosts    []ActiveGhostExecutionRef
}

func (f *fakeMaintRepo) GetScopedDatabaseResourceInfo(context.Context, uint64) (*DBExecLiveResourceInfo, error) {
	return f.liveInfo, f.liveErr
}
func (f *fakeMaintRepo) GetClusterMaintenanceLockStatus(context.Context, uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return f.lockResp, f.lockErr
}
func (f *fakeMaintRepo) ResolveClusterMaintenanceScope(context.Context, uint64) (string, []uint64, error) {
	return f.scopeKey, f.memberIDs, nil
}
func (f *fakeMaintRepo) ListActiveGhostExecutionsOnCluster(context.Context, []uint64) ([]ActiveGhostExecutionRef, error) {
	return f.ghosts, nil
}

type fakeMaintCredRepo struct {
	DBExecCredentialRepository
	cred *model.DBExecCredentialRecord
	err  error
}

func (f *fakeMaintCredRepo) GetCredentialByID(context.Context, uint64) (*model.DBExecCredentialRecord, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.cred, nil
}

type fakeMaintDiagRepo struct {
	state *DBDiagTargetWithLiveState
	err   error
	cred  *model.DBDiagCredentialRecord
}

func (f *fakeMaintDiagRepo) GetTargetWithLiveStateByResourceID(context.Context, uint64) (*DBDiagTargetWithLiveState, error) {
	return f.state, f.err
}
func (f *fakeMaintDiagRepo) GetCredentialByID(context.Context, uint64) (*model.DBDiagCredentialRecord, error) {
	return f.cred, nil
}

type fixedMaintClock struct{ now time.Time }

func (c fixedMaintClock) Now() time.Time { return c.now }

func TestDBMaintenanceService_LockArchiveEstimateAndGhostOrphans(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	kr, err := credvault.NewDerivedKeyring("v1240-maint-unit-secret", nil)
	if err != nil {
		t.Fatalf("NewDerivedKeyring: %v", err)
	}
	execCT, _, err := kr.EncryptContext(context.Background(), DBExecCredentialAAD("ref_exec_1"), "exec_rw:pw@tcp(10.0.0.10:3306)/shop_demo")
	if err != nil {
		t.Fatalf("encrypt exec dsn: %v", err)
	}
	diagCT, _, err := kr.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "ref_diag_1"), "diag_ro:pw@tcp(10.0.0.10:3306)/")
	if err != nil {
		t.Fatalf("encrypt diag dsn: %v", err)
	}

	maintRepo := &fakeMaintRepo{
		liveInfo: &DBExecLiveResourceInfo{
			ResourceID:      22,
			ResourceType:    string(model.ResourceTypeDatabaseInstance),
			EnvironmentTier: model.EnvironmentTierStaging,
			ProfileHost:     "10.0.0.10",
			ProfilePort:     3306,
		},
		lockResp: model.DBClusterMaintenanceLockResponse{
			ResourceID:        22,
			ClusterLockKey:    "cluster:10",
			ClusterKeySource:  model.ClusterKeySourceDatabaseCluster,
			MemberResourceIDs: []uint64{22, 23},
			Locked:            false,
		},
		scopeKey:  "cluster:10",
		memberIDs: []uint64{22, 23},
	}
	credRepo := &fakeMaintCredRepo{
		cred: &model.DBExecCredentialRecord{
			DBExecCredential: model.DBExecCredential{
				ID:                  1,
				ResourceID:          22,
				Engine:              model.DBExecEngineMySQL,
				Enabled:             true,
				BoundHost:           "10.0.0.10",
				BoundPort:           3306,
				AllowedDatabases:    []string{"shop_demo"},
				AllowedModes:        []string{model.SQLExecModeThrottledArchive},
				MaxDMLRowsPerChange: 50000,
			},
			SecretRef:     "ref_exec_1",
			DSNCiphertext: execCT,
		},
	}
	diagRepo := &fakeMaintDiagRepo{
		state: &DBDiagTargetWithLiveState{
			Target: model.DBDiagTarget{
				ID: 1, ResourceID: 22, Engine: model.DBDiagEngineMySQL, Enabled: true,
				BoundHost: "10.0.0.10", BoundPort: 3306, DiagCredentialID: 1,
			},
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{ID: 1, CredentialKind: model.DBDiagCredKindDiagnosticRO},
				SecretRef:        "ref_diag_1",
				DSNCiphertext:    diagCT,
			},
			Live: DBDiagLiveResourceInfo{
				ResourceID: 22, ResourceType: string(model.ResourceTypeDatabaseInstance),
				EnvironmentTier: model.EnvironmentTierStaging, ProfileHost: "10.0.0.10", ProfilePort: 3306,
			},
		},
	}

	svc := NewDBMaintenanceService(
		maintRepo,
		credRepo,
		diagRepo,
		kr,
		config.SQLExecConfig{AllowPrivate: true},
		config.DBDiagnosticsConfig{AllowPrivate: true},
		fixedMaintClock{now: now},
	).WithArchiveValidator(func(_ context.Context, in sqlexec.ArchiveValidateInput) (sqlexec.ArchiveValidationResult, error) {
		return sqlexec.ArchiveValidationResult{
			Estimate: model.DBArchiveEstimateResponse{
				ResourceID:           in.ResourceID,
				Engine:               in.Engine,
				DatabaseName:         in.DatabaseName,
				TableName:            in.TableName,
				PKColumn:             "id",
				PKType:               "bigint",
				ArchiveAction:        in.ArchiveAction,
				Safe:                 true,
				EstimatedRows:        420,
				IndexUsed:            "idx_created_at",
				AccessType:           "range",
				RecommendedBatchSize: 500,
				RecommendedSleepMs:   100,
				RejectionReasons:     []string{},
				Warnings:             []string{},
			},
		}, nil
	}).WithGhostOrphanScanner(func(_ context.Context, _ string, _ sqlexec.DSNPolicy, _ sqlexec.TargetPin, _ sqlexec.GhostOrphanScanOptions) ([]model.DBGhostOrphanItem, error) {
		return []model.DBGhostOrphanItem{
			{
				DatabaseName: "shop_demo", TableName: "_orders_gho", BaseTableName: "orders",
				Suffix: model.GhostOrphanSuffixGHO, SizeBytes: 4096, EstimatedRows: 50,
				IdleHours: 36, CooldownSatisfied: true, EligibleForCleanup: true,
			},
		}, nil
	})

	editor := AuthenticatedUser{ID: 7, Role: "editor"}
	viewer := AuthenticatedUser{ID: 9, Role: "viewer"}

	// 1. GetMaintenanceLockStatus succeeds for staging, fails closed on prod without MFA.
	lockResp, err := svc.GetMaintenanceLockStatus(context.Background(), 22)
	if err != nil || lockResp.ClusterLockKey != "cluster:10" || lockResp.Locked {
		t.Fatalf("GetMaintenanceLockStatus = (%+v, %v)", lockResp, err)
	}
	maintRepo.liveInfo.EnvironmentTier = model.EnvironmentTierProduction
	ctxNoMFA := WithActorMFAState(context.Background(), false, true)
	if _, err := svc.GetMaintenanceLockStatus(ctxNoMFA, 22); !errors.Is(err, ErrMFAEnrollmentRequired) {
		t.Fatalf("prod maintenance-lock without MFA expected ErrMFAEnrollmentRequired, got %v", err)
	}
	maintRepo.liveInfo.EnvironmentTier = model.EnvironmentTierStaging

	// 2. EstimateArchive rejects viewer, rejects purge + archiveTargetTable, rejects CMDB host drift, succeeds when valid.
	validReq := model.DBArchiveEstimateRequest{
		ExecCredentialID: 1, DatabaseName: "shop_demo", TableName: "orders",
		WherePredicate: "created_at < '2025-01-01'", ArchiveAction: model.ArchiveActionPurge,
	}
	if _, err := svc.EstimateArchive(context.Background(), viewer, 22, validReq); !errors.Is(err, ErrQueryCredentialForbidden) {
		t.Fatalf("viewer EstimateArchive expected forbidden, got %v", err)
	}
	badPurge := validReq
	badPurge.ArchiveTargetTable = "orders_archive"
	if _, err := svc.EstimateArchive(context.Background(), editor, 22, badPurge); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("purge with archiveTargetTable expected ErrValidationFailed, got %v", err)
	}
	maintRepo.liveInfo.ProfilePort = 3307
	if _, err := svc.EstimateArchive(context.Background(), editor, 22, validReq); !errors.Is(err, ErrDBDiagTargetDrift) {
		t.Fatalf("drifted host/port expected ErrDBDiagTargetDrift, got %v", err)
	}
	maintRepo.liveInfo.ProfilePort = 3306

	estResp, err := svc.EstimateArchive(context.Background(), editor, 22, validReq)
	if err != nil || !estResp.Safe || estResp.EstimatedRows != 420 || estResp.IndexUsed != "idx_created_at" {
		t.Fatalf("valid EstimateArchive = (%+v, %v)", estResp, err)
	}

	// 3. ScanGhostOrphans rejects PG/TiDB, rejects cooldown < 24, succeeds on MySQL.
	if _, err := svc.ScanGhostOrphans(context.Background(), viewer, 22, 12); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("cooldown=12 expected ErrValidationFailed, got %v", err)
	}
	diagRepo.state.Target.Engine = model.DBDiagEnginePostgreSQL
	if _, err := svc.ScanGhostOrphans(context.Background(), viewer, 22, 24); !errors.Is(err, ErrDBDiagTargetUnsupported) {
		t.Fatalf("PG ScanGhostOrphans expected ErrDBDiagTargetUnsupported, got %v", err)
	}
	diagRepo.state.Target.Engine = model.DBDiagEngineMySQL

	scanResp, err := svc.ScanGhostOrphans(context.Background(), viewer, 22, 24)
	if err != nil || scanResp.TotalOrphans != 1 || scanResp.EligibleCount != 1 || scanResp.TotalReclaimableBytes != 4096 {
		t.Fatalf("valid ScanGhostOrphans = (%+v, %v)", scanResp, err)
	}
}

type fakePreflightWithClusterLockRepo struct {
	lockResp model.DBClusterMaintenanceLockResponse
}

func (*fakePreflightWithClusterLockRepo) LoadPreflightChangeContext(context.Context, uint64) (*PreflightChangeContext, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) ListOverlappingGovernanceWindows(context.Context, time.Time, *time.Time, *time.Time) ([]model.GovernanceWindow, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) ListClusterPeerResourceIDs(_ context.Context, id uint64) ([]uint64, error) {
	return []uint64{id}, nil
}
func (*fakePreflightWithClusterLockRepo) ListOpenHighSevIncidentsForResources(context.Context, []uint64) ([]PreflightIncidentSignal, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) GetLatestDiagnosticStateForPreflight(context.Context, uint64) (PreflightDiagSnapshotState, error) {
	return PreflightDiagSnapshotState{}, nil
}
func (*fakePreflightWithClusterLockRepo) ListActiveExecutionConflictsForResources(context.Context, uint64, []uint64) ([]PreflightConflictSignal, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) ListTableWorkloadSnapshots24h(context.Context, uint64, uint64, []sqllint.TableRef, string, time.Time) ([]model.DBTableWorkloadSnapshotRow, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) ListTeamLeadDisplayNames(context.Context, []uint64) (map[uint64][]string, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) SavePreflightReportWithAudit(context.Context, AuthenticatedUser, *uint64, model.ChangePreflightResult, time.Time) (model.ChangePreflightResult, error) {
	return model.ChangePreflightResult{}, nil
}
func (*fakePreflightWithClusterLockRepo) ListPreflightHistory(context.Context, uint64, int) ([]model.ChangePreflightResult, error) {
	return nil, nil
}
func (*fakePreflightWithClusterLockRepo) LoadRolloutStageForPreflight(context.Context, uint64, uint32) (*PreflightRolloutStageContext, error) {
	return nil, nil
}
func (f *fakePreflightWithClusterLockRepo) GetClusterMaintenanceLockForPreflight(context.Context, uint64, uint64) (model.DBClusterMaintenanceLockResponse, error) {
	return f.lockResp, nil
}

func TestChangePreflightService_ClusterLockCheck6AndRedaction(t *testing.T) {
	targetID := uint64(22)
	pctx := &PreflightChangeContext{
		Change:           model.ChangeRequest{ID: 100},
		TargetResourceID: &targetID,
	}
	getPeers := func(context.Context) ([]uint64, error) { return []uint64{22}, nil }

	// 1. Active visible lock -> cluster_maintenance_lock_held + visible key + lockState=active
	execKey := "SQLEXEC-000042"
	repoActive := &fakePreflightWithClusterLockRepo{
		lockResp: model.DBClusterMaintenanceLockResponse{
			ResourceID:        22,
			ClusterLockKey:    "cluster:10",
			ClusterKeySource:  model.ClusterKeySourceDatabaseCluster,
			MemberResourceIDs: []uint64{22, 23},
			Locked:            true,
			Lock: &model.DBClusterMaintenanceLockView{
				ID:                 1,
				ClusterLockKey:     "cluster:10",
				LockState:          model.ClusterLockStateActive,
				ExecutionMode:      model.SQLExecModeThrottledArchive,
				HolderExecutionKey: &execKey,
				HolderRestricted:   false,
			},
		},
	}
	svcActive := NewChangePreflightService(repoActive, nil, nil)
	outActive := svcActive.evaluateClusterConflictsCheck(context.Background(), pctx, getPeers)
	if outActive.item.Status != model.PreflightStatusRed || outActive.item.DetailCode != "cluster_maintenance_lock_held" {
		t.Fatalf("active lock check = %+v, want red/cluster_maintenance_lock_held", outActive.item)
	}
	if outActive.item.Metrics["clusterLockKey"] != "cluster:10" || outActive.item.Metrics["lockState"] != model.ClusterLockStateActive {
		t.Fatalf("active lock metrics = %+v", outActive.item.Metrics)
	}

	// 2. Unknown held + restricted holder -> cluster_lock_unknown_held, zero visible keys leaked, restrictedConflictCount=1
	repoUnknown := &fakePreflightWithClusterLockRepo{
		lockResp: model.DBClusterMaintenanceLockResponse{
			ResourceID:        22,
			ClusterLockKey:    "cluster:10",
			ClusterKeySource:  model.ClusterKeySourceDatabaseCluster,
			MemberResourceIDs: []uint64{22, 23},
			Locked:            true,
			Lock: &model.DBClusterMaintenanceLockView{
				ID:               1,
				ClusterLockKey:   "cluster:10",
				LockState:        model.ClusterLockStateUnknownHeld,
				ExecutionMode:    model.SQLExecModeMySQLGhost,
				HolderRestricted: true,
			},
		},
	}
	svcUnknown := NewChangePreflightService(repoUnknown, nil, nil)
	outUnknown := svcUnknown.evaluateClusterConflictsCheck(context.Background(), pctx, getPeers)
	if outUnknown.item.Status != model.PreflightStatusRed || outUnknown.item.DetailCode != "cluster_lock_unknown_held" {
		t.Fatalf("unknown_held check = %+v, want red/cluster_lock_unknown_held", outUnknown.item)
	}
	if outUnknown.item.Metrics["lockState"] != model.ClusterLockStateUnknownHeld ||
		outUnknown.item.Metrics["restrictedConflictCount"] != 1 {
		t.Fatalf("unknown_held metrics = %+v", outUnknown.item.Metrics)
	}
	if vis, _ := outUnknown.item.Metrics["visibleExecutionKeys"].([]string); len(vis) != 0 {
		t.Fatalf("restricted holder leaked visibleExecutionKeys: %v", vis)
	}
}
