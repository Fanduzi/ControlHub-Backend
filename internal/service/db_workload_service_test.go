package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type fakeWorkloadRepo struct {
	DBDiagnosticsRepository
	live        *DBDiagLiveResourceInfo
	state       *DBDiagTargetWithLiveState
	curRows     []model.DBTableWorkloadSnapshotRow
	prevRows    []model.DBTableWorkloadSnapshotRow
	lagPoints   []model.DBWorkloadReplicationLagPoint
	markers     []model.DBWorkloadTimelineMarker
	recordedCnt int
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
	f.recordedCnt += len(samples)
	return true, nil
}

func (f *fakeWorkloadRepo) ListTableWorkloadSnapshots(_ context.Context, _, _ uint64, from, to time.Time, _ string) ([]model.DBTableWorkloadSnapshotRow, error) {
	// Return curRows for the later window and prevRows for the earlier window.
	if len(f.curRows) > 0 && !f.curRows[0].CapturedAt.Before(from) && !f.curRows[0].CapturedAt.After(to) {
		return f.curRows, nil
	}
	return f.prevRows, nil
}

func (f *fakeWorkloadRepo) ListDiagnosticLagPoints(_ context.Context, _, _ uint64, _, _ time.Time) ([]model.DBWorkloadReplicationLagPoint, error) {
	return f.lagPoints, nil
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

func TestDBDiagnosticsService_GetWorkloadAttribution_SurgeRedactionAndRefreshThrottle(t *testing.T) {
	now := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	clk := &fixedForensicsClock{now: now}
	keyring, err := credvault.NewKeyring("k1", []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ct, keyID, err := keyring.EncryptContext(context.Background(), DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "fedcba9876543210fedcba9876543210"), "ro:pass@tcp(10.0.0.20:3306)/shop_demo")
	if err != nil {
		t.Fatal(err)
	}

	int60 := uint32(60)
	curUpd := uint64(48000)
	prevUpd := uint64(10000)
	curStmt := uint64(1200)
	curLat := 3200.5
	curExam := uint64(96000)
	lagMs := int64(4200)

	repo := &fakeWorkloadRepo{
		live: &DBDiagLiveResourceInfo{
			ResourceID:      42,
			ResourceName:    "Shop Demo MySQL",
			ResourceType:    string(model.ResourceTypeDatabaseInstance),
			EnvironmentTier: model.EnvironmentTierStaging,
			ProfileEngine:   model.DBDiagEngineMySQL,
			ProfileHost:     "10.0.0.20",
			ProfilePort:     3306,
		},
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
			Live: DBDiagLiveResourceInfo{
				ResourceID:      42,
				ResourceName:    "Shop Demo MySQL",
				ResourceType:    string(model.ResourceTypeDatabaseInstance),
				EnvironmentTier: model.EnvironmentTierStaging,
				ProfileEngine:   model.DBDiagEngineMySQL,
				ProfileHost:     "10.0.0.20",
				ProfilePort:     3306,
			},
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO, KeyID: keyID},
				SecretRef:        "fedcba9876543210fedcba9876543210",
				DSNCiphertext:    ct,
			},
		},
		curRows: []model.DBTableWorkloadSnapshotRow{
			{
				ID:                10,
				ResourceID:        42,
				TargetGeneration:  1,
				Engine:            model.DBDiagEngineMySQL,
				CapturedAt:        now.Add(-5 * time.Minute),
				IntervalSec:       &int60,
				DatabaseName:      "shop_demo",
				TableName:         "orders",
				AttributionSource: model.DBWorkloadSourceHybrid,
				DeltaUpdateRows:   &curUpd,
				DeltaStmtCount:    &curStmt,
				DeltaLatencyMs:    &curLat,
				DeltaRowsExamined: &curExam,
				DominantOp:        model.DBWorkloadOpUpdate,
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
		},
		prevRows: []model.DBTableWorkloadSnapshotRow{
			{
				ID:                9,
				ResourceID:        42,
				TargetGeneration:  1,
				Engine:            model.DBDiagEngineMySQL,
				CapturedAt:        now.Add(-70 * time.Minute),
				IntervalSec:       &int60,
				DatabaseName:      "shop_demo",
				TableName:         "orders",
				AttributionSource: model.DBWorkloadSourceHybrid,
				DeltaUpdateRows:   &prevUpd,
				DominantOp:        model.DBWorkloadOpUpdate,
			},
		},
		lagPoints: []model.DBWorkloadReplicationLagPoint{
			{CapturedAt: now.Add(-5 * time.Minute), MaxLagMs: &lagMs, Status: model.DBDiagStatusWarning},
		},
	}

	wc := &fakeWorkloadCollector{
		res: dbdiag.TableWorkloadCollectResult{
			CapturedAt:       now,
			CapabilityStatus: model.DBWorkloadCapAvailable,
			Samples: []model.DBTableWorkloadSample{
				{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 50000},
			},
		},
	}
	svc := NewDBDiagnosticsService(repo, keyring, nil, config.DBDiagnosticsConfig{}, clk).
		WithTableWorkloadRepo(repo).
		WithTableWorkloadCollector(wc)

	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	// 1. Admin gets full digests, 4.8x surgeRatio, lag culprits, and zero-URL binlogIntegration hint.
	resp, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Op: "write", Metric: "rows_affected"})
	if err != nil {
		t.Fatalf("admin GetWorkloadAttribution: %v", err)
	}
	if resp.WholeInstanceRedacted || len(resp.Tables) != 1 || resp.Tables[0].SurgeRatio != 4.8 {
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
	clk.now = now.Add(16 * time.Second)
	if _, err := svc.GetWorkloadAttribution(context.Background(), &admin, 42, model.DBWorkloadQuery{Window: "1h", Refresh: true}); err != nil {
		t.Fatalf("refresh after 16s should succeed, got %v", err)
	}
	if wc.calls != 2 {
		t.Fatalf("expected 2nd live probe after 15s cooldown, got calls=%d", wc.calls)
	}
}
