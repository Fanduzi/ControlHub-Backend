package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeWorkloadRepo struct {
	DBDiagnosticsRepository
	live            *DBDiagLiveResourceInfo
	state           *DBDiagTargetWithLiveState
	curRows         []model.DBTableWorkloadSnapshotRow
	prevRows        []model.DBTableWorkloadSnapshotRow
	curTrunc        bool
	lagPoints       []model.DBWorkloadReplicationLagPoint
	lagTrunc        bool
	markers         []model.DBWorkloadTimelineMarker
	status          *model.DBTableWorkloadStatus
	statusReadErr   error
	writeErr        error
	skipPersist     bool
	rebindOnSkipTo  uint64
	statusUpsertCnt int
	recordedCnt     int
}

func (f *fakeWorkloadRepo) GetLiveResourceInfoWithScope(_ context.Context, resourceID uint64) (*DBDiagLiveResourceInfo, error) {
	if f.live != nil && f.live.ResourceID == resourceID {
		cp := *f.live
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeWorkloadRepo) GetTargetWithLiveStateByResourceID(_ context.Context, resourceID uint64) (*DBDiagTargetWithLiveState, error) {
	if f.state != nil && f.state.Target.ResourceID == resourceID {
		cp := *f.state
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeWorkloadRepo) RecordTableWorkloadSnapshotBatch(_ context.Context, _, _ uint64, _ string, _ time.Time, samples []model.DBTableWorkloadSample) (bool, error) {
	if f.writeErr != nil {
		return false, f.writeErr
	}
	if f.skipPersist {
		if f.rebindOnSkipTo > 0 && f.state != nil {
			f.state.Target.TargetGeneration = f.rebindOnSkipTo
		}
		return false, nil
	}
	f.recordedCnt += len(samples)
	return true, nil
}

func (f *fakeWorkloadRepo) UpsertTableWorkloadStatus(_ context.Context, status model.DBTableWorkloadStatus) error {
	f.statusUpsertCnt++
	// Mirror MySQL monotonic guard: VALUES(last_collected_at) >= last_collected_at.
	if f.status != nil &&
		f.status.ResourceID == status.ResourceID &&
		f.status.TargetGeneration == status.TargetGeneration &&
		status.LastCollectedAt.Before(f.status.LastCollectedAt) {
		return nil
	}
	cp := status
	f.status = &cp
	return nil
}

func (f *fakeWorkloadRepo) GetTableWorkloadStatus(_ context.Context, resourceID, targetGeneration uint64) (*model.DBTableWorkloadStatus, error) {
	if f.statusReadErr != nil {
		return nil, f.statusReadErr
	}
	if f.status != nil && f.status.ResourceID == resourceID && f.status.TargetGeneration == targetGeneration {
		cp := *f.status
		return &cp, nil
	}
	return nil, nil
}

func (f *fakeWorkloadRepo) ListTableWorkloadSnapshots(_ context.Context, _, _ uint64, from, to time.Time, _ string) ([]model.DBTableWorkloadSnapshotRow, bool, error) {
	if len(f.curRows) > 0 && !f.curRows[0].CapturedAt.Before(from) && !f.curRows[0].CapturedAt.After(to) {
		return f.curRows, f.curTrunc, nil
	}
	return f.prevRows, false, nil
}

func (f *fakeWorkloadRepo) ListDiagnosticLagPoints(_ context.Context, _, _ uint64, _, _ time.Time) ([]model.DBWorkloadReplicationLagPoint, bool, error) {
	return f.lagPoints, f.lagTrunc, nil
}

func (f *fakeWorkloadRepo) ListScopedWorkloadTimelineMarkers(_ context.Context, _ uint64, _, _ time.Time, _ int) ([]model.DBWorkloadTimelineMarker, error) {
	return f.markers, nil
}

func (f *fakeWorkloadRepo) PruneOldTableWorkloadSnapshots(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, nil
}

type fakeWorkloadCollector struct {
	calls int
	res   dbdiag.TableWorkloadCollectResult
	err   error
}

func (f *fakeWorkloadCollector) CollectTableWorkload(_ context.Context, _, _ string, _ dbdiag.DSNPolicy, _ dbdiag.TargetPin) (dbdiag.TableWorkloadCollectResult, error) {
	f.calls++
	return f.res, f.err
}

func makeTestWorkloadServiceFixture(t *testing.T, now time.Time) (*fakeWorkloadRepo, *fakeWorkloadCollector, *DBDiagnosticsService, *fixedForensicsClock) {
	t.Helper()
	clk := &fixedForensicsClock{now: now}
	keyring, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ct, keyID, err := keyring.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "fedcba9876543210fedcba9876543210"), "ro:pass@tcp(10.0.0.20:3306)/shop_demo")
	if err != nil {
		t.Fatal(err)
	}
	live := DBDiagLiveResourceInfo{
		ResourceID:      42,
		ResourceName:    "Shop Demo MySQL",
		ResourceType:    string(model.ResourceTypeDatabaseInstance),
		EnvironmentTier: model.EnvironmentTierStaging,
		ProfileEngine:   model.DBDiagEngineMySQL,
		ProfileHost:     "10.0.0.20",
		ProfilePort:     3306,
	}
	repo := &fakeWorkloadRepo{
		live: &live,
		state: &DBDiagTargetWithLiveState{
			Target: model.DBDiagTarget{
				ResourceID:         42,
				TargetGeneration:   1,
				Engine:             model.DBDiagEngineMySQL,
				BoundHost:          "10.0.0.20",
				BoundPort:          3306,
				Enabled:            true,
				BinlogServerConfig: []byte(`{"baseUrl":"https://internal.binlog.example"}`),
			},
			Live: live,
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: keyID},
				SecretRef:        "fedcba9876543210fedcba9876543210",
				DSNCiphertext:    ct,
			},
		},
	}
	wc := &fakeWorkloadCollector{}
	svc := NewDBDiagnosticsService(repo, keyring, nil, config.DBDiagnosticsConfig{}, clk).
		WithTableWorkloadRepo(repo).
		WithTableWorkloadCollector(wc)
	return repo, wc, svc, clk
}

func wlU32Ptr(v uint32) *uint32   { return &v }
func wlF64Ptr(v float64) *float64 { return &v }

func TestDBDiagnosticsService_GetWorkloadAttribution_SurgeRedactionAndRefreshThrottle(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	repo, wc, svc, clk := makeTestWorkloadServiceFixture(t, now)

	lagMs := int64(4200)
	repo.curRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID:                 10,
			ResourceID:         42,
			TargetGeneration:   1,
			Engine:             model.DBDiagEngineMySQL,
			CapturedAt:         now.Add(-5 * time.Minute),
			IntervalSec:        wlU32Ptr(60),
			DatabaseName:       "shop_demo",
			TableName:          "orders",
			AttributionSource:  model.DBWorkloadSourceHybrid,
			DeltaUpdateRows:    u64Ptr(48000),
			DeltaStmtCount:     u64Ptr(1200),
			DeltaLatencyMs:     wlF64Ptr(3200.5),
			DeltaRowsExamined:  u64Ptr(96000),
			DominantOp:         model.DBWorkloadOpUpdate,
			TopDigestsHasDelta: true,
			TopDigests: []model.DBWorkloadDigestItem{
				{
					Digest:               "a1b2c3d4",
					DigestText:           "UPDATE `orders` JOIN `users` ON ... SET `orders`.`status` = ?",
					OpType:               model.DBWorkloadOpUpdate,
					StmtCount:            1200,
					RowsAffected:         48000,
					TotalLatencyMs:       3200.5,
					RowsExamined:         96000,
					WriteTargetConfirmed: true,
					ReadOnlyJoinedTables: []string{"shop_demo.users"},
				},
			},
		},
	}
	repo.prevRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID:                9,
			ResourceID:        42,
			TargetGeneration:  1,
			Engine:            model.DBDiagEngineMySQL,
			CapturedAt:        now.Add(-70 * time.Minute),
			IntervalSec:       wlU32Ptr(60),
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows:   u64Ptr(10000),
			DominantOp:        model.DBWorkloadOpUpdate,
		},
	}
	repo.lagPoints = []model.DBWorkloadReplicationLagPoint{
		{CapturedAt: now.Add(-5 * time.Minute), MaxLagMs: &lagMs, Status: model.DBDiagStatusWarning},
	}
	wc.res = dbdiag.TableWorkloadCollectResult{
		CapturedAt:       now,
		CapabilityStatus: model.DBWorkloadCapAvailable,
		Samples: []model.DBTableWorkloadSample{
			{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 50000},
		},
	}

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	// 1. Admin gets full digests, 4.8x surgeRatio, lag culprits, and zero-URL binlogIntegration hint.
	resp, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Op: "write", Metric: "rows_affected"})
	if err != nil {
		t.Fatalf("admin GetWorkloadAttribution: %v", err)
	}
	if resp.WholeInstanceRedacted || len(resp.Tables) != 1 || resp.Tables[0].SurgeRatio == nil || *resp.Tables[0].SurgeRatio != 4.8 {
		t.Fatalf("unexpected admin response: %+v", resp)
	}
	if len(resp.Tables[0].TopDigests) != 1 || len(resp.ReplicationLagCulprits) != 1 {
		t.Fatalf("expected 1 top digest and 1 lag culprit, got digests=%d culprits=%d", len(resp.Tables[0].TopDigests), len(resp.ReplicationLagCulprits))
	}
	if !resp.BinlogIntegration.Configured || resp.BinlogIntegration.Provider == nil || *resp.BinlogIntegration.Provider != "binlogserver" {
		t.Fatalf("unexpected binlog integration hint: %+v", resp.BinlogIntegration)
	}

	// 2. Scoped non-admin caller receives wholeInstanceRedacted=true and empty topDigests.
	env1 := uint64(1)
	scopedEditor := AuthenticatedUser{
		ID:          7,
		Role:        "editor",
		AccessMode:  model.AccessModeScoped,
		AccessScope: model.AccessScope{Rules: []model.AccessScopeRule{{EnvironmentID: &env1}}},
	}
	scopedResp, err := svc.GetWorkloadAttribution(context.Background(), &scopedEditor, 42, model.DBWorkloadQuery{Window: "1h"})
	if err != nil {
		t.Fatalf("scoped GetWorkloadAttribution: %v", err)
	}
	if !scopedResp.WholeInstanceRedacted || len(scopedResp.Tables) != 1 || len(scopedResp.Tables[0].TopDigests) != 0 {
		t.Fatalf("expected topDigests redacted for scoped viewer, got %+v", scopedResp)
	}

	// 3. Personal ops:read token with refresh=true NEVER calls live collector!
	personalCtx := WithPersonalMachineCaller(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), 1, 91)
	if _, err := svc.GetWorkloadAttribution(personalCtx, nil, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); err != nil {
		t.Fatalf("personal token GetWorkloadAttribution: %v", err)
	}
	if wc.calls != 0 {
		t.Fatalf("personal machine token triggered live probe (calls=%d), want 0", wc.calls)
	}

	// 4. Fresh operator session with refresh=true runs live probe once, then throttles within 15s.
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); err != nil {
		t.Fatalf("first human refresh: %v", err)
	}
	if wc.calls != 1 || repo.recordedCnt != 1 {
		t.Fatalf("expected 1 live probe and 1 persisted sample, got calls=%d recorded=%d", wc.calls, repo.recordedCnt)
	}
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); !errors.Is(err, ErrQueryRateLimited) {
		t.Fatalf("second refresh within 15s expected ErrQueryRateLimited, got %v", err)
	}
	clk.Set(now.Add(16 * time.Second))
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); err != nil {
		t.Fatalf("refresh after 16s should succeed, got %v", err)
	}
	if wc.calls != 2 {
		t.Fatalf("expected 2nd live probe after 15s cooldown, got calls=%d", wc.calls)
	}
}

func TestDBDiagnosticsService_WorkloadPersistedStatusAndWriteFailure(t *testing.T) {
	// P1 #14: permission_denied refresh with 0 samples persists status so subsequent
	// personal persisted read returns permission_denied; write failure returns error
	// instead of stale available data.
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	repo, wc, svc, clk := makeTestWorkloadServiceFixture(t, now)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	personalCtx := WithPersonalMachineCaller(model.WithAccessScope(context.Background(), model.UnrestrictedAccessScope()), 1, 91)

	wc.res = dbdiag.TableWorkloadCollectResult{
		CapturedAt:       now,
		CapabilityStatus: model.DBWorkloadCapPermissionDenied,
		CapabilityReason: "SELECT denied on performance_schema views",
		Samples:          nil,
	}
	refResp, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true})
	if err != nil {
		t.Fatalf("refresh permission_denied: %v", err)
	}
	if refResp.CapabilityStatus != model.DBWorkloadCapPermissionDenied {
		t.Fatalf("refresh status = %q, want permission_denied", refResp.CapabilityStatus)
	}

	persistedResp, err := svc.GetWorkloadAttribution(personalCtx, nil, 42, model.DBWorkloadQuery{Window: "1h"})
	if err != nil {
		t.Fatalf("personal persisted GET: %v", err)
	}
	if persistedResp.CapabilityStatus != model.DBWorkloadCapPermissionDenied || persistedResp.CapabilityReason == nil || !strings.Contains(*persistedResp.CapabilityReason, "SELECT denied") {
		t.Fatalf("persisted read must preserve permission_denied status, got status=%q reason=%v", persistedResp.CapabilityStatus, persistedResp.CapabilityReason)
	}

	// Write failure on refresh must return error and record LastWriteError.
	clk.Set(now.Add(20 * time.Second))
	wc.res = dbdiag.TableWorkloadCollectResult{
		CapturedAt:       now.Add(20 * time.Second),
		CapabilityStatus: model.DBWorkloadCapAvailable,
		Samples:          []model.DBTableWorkloadSample{{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 100}},
	}
	repo.writeErr = errors.New("disk full")
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); err == nil {
		t.Fatal("expected refresh persistence write error to propagate instead of returning stale available")
	}
	repo.writeErr = nil
	afterErrResp, err := svc.GetWorkloadAttribution(personalCtx, nil, 42, model.DBWorkloadQuery{Window: "1h"})
	if err != nil {
		t.Fatalf("persisted read after write error: %v", err)
	}
	if afterErrResp.CapabilityStatus == model.DBWorkloadCapAvailable {
		t.Fatalf("persisted read after write error must not report available, got %+v", afterErrResp)
	}

	// P1 #14 (monotonic status): an older slow collection finishing late MUST NOT
	// overwrite a newer permission_denied status.
	newerTime := now.Add(5 * time.Minute)
	olderTime := now.Add(2 * time.Minute)
	_ = repo.UpsertTableWorkloadStatus(context.Background(), model.DBTableWorkloadStatus{
		ResourceID:       42,
		TargetGeneration: 1,
		Engine:           model.DBDiagEngineMySQL,
		CapabilityStatus: model.DBWorkloadCapPermissionDenied,
		CapabilityReason: "permission denied at t=5m",
		LastCollectedAt:  newerTime,
	})
	_ = repo.UpsertTableWorkloadStatus(context.Background(), model.DBTableWorkloadStatus{
		ResourceID:       42,
		TargetGeneration: 1,
		Engine:           model.DBDiagEngineMySQL,
		CapabilityStatus: model.DBWorkloadCapAvailable,
		CapabilityReason: "",
		LastCollectedAt:  olderTime,
	})
	monotonicResp, err := svc.GetWorkloadAttribution(personalCtx, nil, 42, model.DBWorkloadQuery{Window: "1h"})
	if err != nil {
		t.Fatalf("persisted GET after monotonic status upsert: %v", err)
	}
	if monotonicResp.CapabilityStatus != model.DBWorkloadCapPermissionDenied {
		t.Fatalf("older available status overwrote newer permission_denied: got %q", monotonicResp.CapabilityStatus)
	}

	// P1 #14 (GetTableWorkloadStatus error): read error MUST propagate instead of silently defaulting to available.
	repo.statusReadErr = errors.New("status table unreachable")
	if _, err := svc.GetWorkloadAttribution(personalCtx, nil, 42, model.DBWorkloadQuery{Window: "1h"}); err == nil {
		t.Fatal("GetTableWorkloadStatus read error must propagate instead of defaulting to available")
	}
	repo.statusReadErr = nil

	// P1 #14 (skipped stale batch): when target rebinds mid-refresh so RecordTableWorkloadSnapshotBatch
	// returns (false, nil), refresh MUST fail (ErrDBDiagTargetDrift) and MUST NOT upsert status for gen 1!
	clk.Set(now.Add(10 * time.Minute))
	upsertsBeforeSkip := repo.statusUpsertCnt
	repo.skipPersist = true
	repo.rebindOnSkipTo = 2
	wc.res = dbdiag.TableWorkloadCollectResult{
		CapturedAt:       now.Add(10 * time.Minute),
		CapabilityStatus: model.DBWorkloadCapAvailable,
		Samples:          []model.DBTableWorkloadSample{{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 200}},
	}
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); !errors.Is(err, ErrDBDiagTargetDrift) {
		t.Fatalf("expected ErrDBDiagTargetDrift on skipped stale-generation refresh, got %v", err)
	}
	if repo.statusUpsertCnt != upsertsBeforeSkip {
		t.Fatalf("skipped stale-generation refresh must NOT upsert status (upserts=%d -> %d)", upsertsBeforeSkip, repo.statusUpsertCnt)
	}
	// Sweep path also skips status upsert when batch returns (false, nil).
	stateGen1 := *repo.state
	stateGen1.Target.TargetGeneration = 1
	svc.collectSweepTableWorkload(context.Background(), &stateGen1, "ro:pass@tcp(10.0.0.20:3306)/shop_demo", dbdiag.TargetPin{Host: "10.0.0.20", Port: 3306}, time.Now().Add(time.Second))
	if repo.statusUpsertCnt != upsertsBeforeSkip {
		t.Fatalf("skipped stale-generation sweep must NOT upsert status (upserts=%d -> %d)", upsertsBeforeSkip, repo.statusUpsertCnt)
	}
	repo.skipPersist = false
}

func TestDBDiagnosticsService_LagCulpritsUnfilteredWriteOnlyAndTimeAligned(t *testing.T) {
	// P1 #15:
	// 1. Focus filter ?table=shop_demo.small (1 write) vs big (999 writes) -> culprit MUST be big (not small).
	// 2. Read spike (3x select/rows_examined) with flat writes -> MUST NOT blame read spike as "Write surge".
	// 3. Lag spike 4 hours before write spike -> MUST return 0 culprits.
	now := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	repo, _, svc, _ := makeTestWorkloadServiceFixture(t, now)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	lagMs := int64(4500)
	repo.curRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID: 1, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "small", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(1), DeltaSelectRows: u64Ptr(90000), DeltaRowsExamined: u64Ptr(90000), DominantOp: model.DBWorkloadOpSelect,
		},
		{
			ID: 2, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "big", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(999), DeltaSelectRows: u64Ptr(10), DeltaRowsExamined: u64Ptr(1000), DominantOp: model.DBWorkloadOpUpdate,
		},
	}
	repo.prevRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID: 10, CapturedAt: now.Add(-7 * time.Hour), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "small", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(1), DeltaSelectRows: u64Ptr(30000), DeltaRowsExamined: u64Ptr(30000), DominantOp: model.DBWorkloadOpSelect,
		},
		{
			ID: 11, CapturedAt: now.Add(-7 * time.Hour), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "big", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(999), DeltaSelectRows: u64Ptr(10), DeltaRowsExamined: u64Ptr(1000), DominantOp: model.DBWorkloadOpUpdate,
		},
	}
	repo.lagPoints = []model.DBWorkloadReplicationLagPoint{
		{CapturedAt: now.Add(-10 * time.Minute), MaxLagMs: &lagMs, Status: model.DBDiagStatusWarning},
	}

	// Focus ?table=shop_demo.small with metric=rows_examined (3x read spike on small, flat writes on both!).
	resp, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{
		Window: "6h", Op: "all", Metric: "rows_examined", Table: "shop_demo.small",
	})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution: %v", err)
	}
	if len(resp.Tables) != 1 || resp.Tables[0].TableKey != "shop_demo.small" {
		t.Fatalf("expected presentation table filter to return only small, got %+v", resp.Tables)
	}
	if resp.Tables[0].WriteSharePct >= 1.0 {
		t.Fatalf("small table true writeSharePct should be ~0.1%% (not 100%%), got %.1f%%", resp.Tables[0].WriteSharePct)
	}
	if len(resp.ReplicationLagCulprits) != 1 || resp.ReplicationLagCulprits[0].TableKey != "shop_demo.big" {
		t.Fatalf("expected unfiltered lag culprit=shop_demo.big (not small), got %+v", resp.ReplicationLagCulprits)
	}
	if strings.Contains(resp.ReplicationLagCulprits[0].Reason, "Write surge") {
		t.Fatalf("flat writes must NOT claim Write surge: %q", resp.ReplicationLagCulprits[0].Reason)
	}

	// Lag spike 4 hours away from writes -> ZERO culprits!
	repo.lagPoints = []model.DBWorkloadReplicationLagPoint{
		{CapturedAt: now.Add(-5 * time.Hour), MaxLagMs: &lagMs, Status: model.DBDiagStatusWarning},
	}
	respNoOverlap, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "6h"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution non-overlapping lag: %v", err)
	}
	if len(respNoOverlap.ReplicationLagCulprits) != 0 {
		t.Fatalf("lag 4h before writes must produce 0 culprits, got %+v", respNoOverlap.ReplicationLagCulprits)
	}

	// P1 #15 (exact off-peak surge case): 6h window where Table A had 999 writes 4h BEFORE lag
	// and only 1 write during lag (prev=100 -> 10x whole-window surge, 0.1% coincident share),
	// while Table B had 999 writes during lag -> MUST qualify ONLY B, NEVER A!
	repo.curRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID: 101, CapturedAt: now.Add(-4*time.Hour - 10*time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "table_a", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(999), DominantOp: model.DBWorkloadOpUpdate,
		},
		{
			ID: 102, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "table_a", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(1), DominantOp: model.DBWorkloadOpUpdate,
		},
		{
			ID: 103, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "table_b", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(999), DominantOp: model.DBWorkloadOpUpdate,
		},
	}
	repo.prevRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID: 100, CapturedAt: now.Add(-8 * time.Hour), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "table_a", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(100), DominantOp: model.DBWorkloadOpUpdate,
		},
	}
	repo.lagPoints = []model.DBWorkloadReplicationLagPoint{
		{CapturedAt: now.Add(-10 * time.Minute), MaxLagMs: &lagMs, Status: model.DBDiagStatusWarning},
	}
	respOffPeak, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "6h"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution off-peak surge: %v", err)
	}
	if len(respOffPeak.ReplicationLagCulprits) != 1 || respOffPeak.ReplicationLagCulprits[0].TableKey != "shop_demo.table_b" {
		t.Fatalf("off-peak spike on table_a (0.1%% coincident writes) must NEVER qualify; want only table_b, got %+v", respOffPeak.ReplicationLagCulprits)
	}

	// Genuine coincident surge (>= 2.0x over non-lag baseline AND >= 10% coincident share) DOES qualify!
	repo.curRows = []model.DBTableWorkloadSnapshotRow{
		{
			ID: 201, CapturedAt: now.Add(-3 * time.Hour), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "surger_c", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(50), DominantOp: model.DBWorkloadOpUpdate,
		},
		{
			ID: 202, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "surger_c", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(150), DominantOp: model.DBWorkloadOpUpdate, // 3.0x non-lag rate, 15% coincident share
		},
		{
			ID: 203, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(300),
			DatabaseName: "shop_demo", TableName: "heavy_d", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(850), DominantOp: model.DBWorkloadOpUpdate, // 85% coincident share
		},
	}
	repo.prevRows = nil
	respCoincidentSurge, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "6h"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution coincident surge: %v", err)
	}
	if len(respCoincidentSurge.ReplicationLagCulprits) != 2 ||
		respCoincidentSurge.ReplicationLagCulprits[0].TableKey != "shop_demo.heavy_d" ||
		respCoincidentSurge.ReplicationLagCulprits[1].TableKey != "shop_demo.surger_c" ||
		respCoincidentSurge.ReplicationLagCulprits[1].SurgeRatio == nil ||
		*respCoincidentSurge.ReplicationLagCulprits[1].SurgeRatio != 3.0 {
		t.Fatalf("expected heavy_d (85%%) + surger_c (15%%, 3.0x coincident surge), got %+v", respCoincidentSurge.ReplicationLagCulprits)
	}
}

func TestDBDiagnosticsService_TrueStatementQPSDurationWeightedAndWindowDigestDeltas(t *testing.T) {
	// P1 #17 & #18:
	// 1. table_io-only 6,000-row UPDATE in 60s -> QPS MUST be 0 (never 100!).
	// 2. Duration-weighted QPS: 60 stmts/60s (1 QPS) + 6000 stmts/600s (10 QPS) + baseline -> 6060/660 = 9.18 QPS (NOT 5.5!).
	// 3. Active 5,000-row digest strictly outranks idle 0-delta digest (idle omitted!).
	// 4. Case-distinct PostgreSQL tables public."Orders" and public.orders stay separate.
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	repo, _, svc, _ := makeTestWorkloadServiceFixture(t, now)
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	repo.curRows = []model.DBTableWorkloadSnapshotRow{
		// Table 1: table_io only, 6000 update rows in 60s -> QPS MUST BE 0!
		{
			ID: 1, CapturedAt: now.Add(-20 * time.Minute), IntervalSec: wlU32Ptr(60),
			DatabaseName: "shop_demo", TableName: "io_only", AttributionSource: model.DBWorkloadSourceTableIO,
			DeltaUpdateRows: u64Ptr(6000), DominantOp: model.DBWorkloadOpUpdate,
		},
		// Table 2: baseline + 60s@1QPS + 600s@10QPS -> duration-weighted 9.18 QPS!
		{
			ID: 2, CapturedAt: now.Add(-30 * time.Minute), IntervalSec: nil,
			DatabaseName: "public", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid,
			DominantOp: model.DBWorkloadOpUpdate,
		},
		{
			ID: 3, CapturedAt: now.Add(-20 * time.Minute), IntervalSec: wlU32Ptr(60),
			DatabaseName: "public", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(60), DeltaStmtCount: u64Ptr(60), DominantOp: model.DBWorkloadOpUpdate,
			TopDigestsHasDelta: true,
			TopDigests: []model.DBWorkloadDigestItem{
				{Digest: "idle_1m", DigestText: "UPDATE public.orders SET old = ?", OpType: model.DBWorkloadOpUpdate, RowsAffected: 0, StmtCount: 0},
				{Digest: "active_5k", DigestText: "UPDATE public.orders SET status = ?", OpType: model.DBWorkloadOpUpdate, RowsAffected: 2000, StmtCount: 60},
			},
		},
		{
			ID: 4, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(600),
			DatabaseName: "public", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(6000), DeltaStmtCount: u64Ptr(6000), DominantOp: model.DBWorkloadOpUpdate,
			TopDigestsHasDelta: true,
			TopDigests: []model.DBWorkloadDigestItem{
				{Digest: "idle_1m", DigestText: "UPDATE public.orders SET old = ?", OpType: model.DBWorkloadOpUpdate, RowsAffected: 0, StmtCount: 0},
				{Digest: "active_5k", DigestText: "UPDATE public.orders SET status = ?", OpType: model.DBWorkloadOpUpdate, RowsAffected: 3000, StmtCount: 6000},
			},
		},
		// Case-distinct quoted table public."Orders"
		{
			ID: 5, CapturedAt: now.Add(-10 * time.Minute), IntervalSec: wlU32Ptr(60),
			DatabaseName: "public", TableName: "Orders", AttributionSource: model.DBWorkloadSourceHybrid,
			DeltaUpdateRows: u64Ptr(500), DeltaStmtCount: u64Ptr(120), DominantOp: model.DBWorkloadOpUpdate,
		},
	}

	resp, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Metric: "qps"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution: %v", err)
	}
	byKey := make(map[string]model.DBWorkloadTableSummary, len(resp.Tables))
	for _, tbl := range resp.Tables {
		byKey[tbl.TableKey] = tbl
	}

	ioOnly := byKey["shop_demo.io_only"]
	if ioOnly.QPS != 0 {
		t.Fatalf("table_io-only 6000-row UPDATE must report QPS=0 (not 100), got %.2f", ioOnly.QPS)
	}
	if ioOnly.SurgeRatio != nil {
		t.Fatalf("missing baseline must report surgeRatio=nil, got %v", *ioOnly.SurgeRatio)
	}

	ord := byKey["public.orders"]
	if ord.QPS != 9.18 {
		t.Fatalf("expected duration-weighted QPS = 9.18 (6060/660), got %.2f", ord.QPS)
	}
	if resp.Tables[0].TableKey != "public.orders" {
		t.Fatalf("expected public.orders (9.18 QPS) ranked #1 by QPS, got %s", resp.Tables[0].TableKey)
	}
	if len(ord.TopDigests) != 1 || ord.TopDigests[0].Digest != "active_5k" || ord.TopDigests[0].RowsAffected != 5000 {
		t.Fatalf("expected only active_5k summed to 5000 rows (idle omitted), got %+v", ord.TopDigests)
	}

	// Case-distinct public.Orders stays separate from public.orders!
	quotedOrd, ok := byKey["public.Orders"]
	if !ok || quotedOrd.QPS != 2.0 {
		t.Fatalf("expected case-distinct public.Orders with QPS=2.0, got ok=%v %+v", ok, quotedOrd)
	}
}
