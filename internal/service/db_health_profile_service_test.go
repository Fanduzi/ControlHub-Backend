package service

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

func TestResolveHealthScoringPolicy_Precedence(t *testing.T) {
	defW := model.DefaultDBHealthScoringWeights()
	defT := model.DefaultDBHealthScoringThresholds()

	engineW := model.DBHealthScoringWeights{SchemaDesign: 40, IndexHygiene: 15, StorageBloat: 15, CapacityRunway: 15, RuntimeStability: 15}
	tierW := model.DBHealthScoringWeights{SchemaDesign: 10, IndexHygiene: 10, StorageBloat: 20, CapacityRunway: 30, RuntimeStability: 30}
	custDefW := model.DBHealthScoringWeights{SchemaDesign: 25, IndexHygiene: 25, StorageBloat: 20, CapacityRunway: 15, RuntimeStability: 15}

	policies := []model.DBHealthScoringPolicy{
		{ScopeKey: model.DBHealthPolicyScopeDefault, Version: 2, Weights: custDefW, Thresholds: defT},
		{ScopeKey: model.DBHealthPolicyScopeTierProduction, Version: 3, Weights: tierW, Thresholds: defT},
		{ScopeKey: model.DBHealthPolicyScopeEngineMySQL, Version: 4, Weights: engineW, Thresholds: defT},
	}

	// 1. Exact engine:<engine> wins over tier:<tier> and default.
	k, v, w, _ := ResolveHealthScoringPolicy(policies, "mysql", "production")
	if k != model.DBHealthPolicyScopeEngineMySQL || v != 4 || w != engineW {
		t.Fatalf("expected engine:mysql v4, got %s v%d %+v", k, v, w)
	}

	// 2. tier:<tier> wins when engine:<engine> is absent.
	k, v, w, _ = ResolveHealthScoringPolicy(policies, "postgresql", "production")
	if k != model.DBHealthPolicyScopeTierProduction || v != 3 || w != tierW {
		t.Fatalf("expected tier:production v3, got %s v%d %+v", k, v, w)
	}

	// 3. default wins when neither engine nor tier matches.
	k, v, w, _ = ResolveHealthScoringPolicy(policies, "postgresql", "staging")
	if k != model.DBHealthPolicyScopeDefault || v != 2 || w != custDefW {
		t.Fatalf("expected default v2, got %s v%d %+v", k, v, w)
	}

	// 4. Built-in defaults when DB table is empty.
	k, v, w, _ = ResolveHealthScoringPolicy(nil, "tidb", "development")
	if k != model.DBHealthPolicyScopeDefault || v != 1 || w != defW {
		t.Fatalf("expected built-in default v1, got %s v%d %+v", k, v, w)
	}
}

func TestComputeLinearRegressionCapacityForecast_HonestGuards(t *testing.T) {
	t0 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)

	// 0 points -> unavailable, nil storage & growth.
	fc0 := ComputeLinearRegressionCapacityForecast(nil, 100)
	if fc0.Status != model.DBHealthCheckUnavailable || fc0.TotalStorageBytes != nil || fc0.EstimatedDailyGrowthBytes != nil || fc0.DaysUntilThreshold != nil {
		t.Fatalf("expected unavailable empty forecast, got %+v", fc0)
	}

	// 1 point -> partial, nil daily growth & runway.
	fc1 := ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
		{CapturedAt: t0, TotalBytes: 10 << 30, DataBytes: 8 << 30, IndexBytes: 2 << 30},
	}, 100)
	if fc1.TotalStorageBytes == nil || *fc1.TotalStorageBytes != 10<<30 || fc1.EstimatedDailyGrowthBytes != nil || fc1.DaysUntilThreshold != nil {
		t.Fatalf("single point must keep growth/runway nil, got %+v", fc1)
	}

	// 2 points < 1h apart -> nil daily growth.
	fcShort := ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
		{CapturedAt: t0, TotalBytes: 10 << 30},
		{CapturedAt: t0.Add(30 * time.Minute), TotalBytes: 11 << 30},
	}, 100)
	if fcShort.EstimatedDailyGrowthBytes != nil || fcShort.DaysUntilThreshold != nil {
		t.Fatalf("sub-1h span must keep growth/runway nil, got %+v", fcShort)
	}

	// Steady +1 GiB/day growth from 10 GiB -> 13 GiB over 3 days against 100 GiB target -> 87 days runway.
	gib := uint64(1 << 30)
	fcGrow := ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
		{CapturedAt: t0, TotalBytes: 10 * gib},
		{CapturedAt: t0.Add(24 * time.Hour), TotalBytes: 11 * gib},
		{CapturedAt: t0.Add(48 * time.Hour), TotalBytes: 12 * gib},
		{CapturedAt: t0.Add(72 * time.Hour), TotalBytes: 13 * gib},
	}, 100)
	if fcGrow.Status != model.DBHealthCheckAvailable || fcGrow.EstimatedDailyGrowthBytes == nil || *fcGrow.EstimatedDailyGrowthBytes != int64(gib) {
		t.Fatalf("expected +1 GiB/day growth, got %+v", fcGrow)
	}
	if fcGrow.DaysUntilThreshold == nil || *fcGrow.DaysUntilThreshold != 87 {
		t.Fatalf("expected 87 days runway, got %+v", fcGrow.DaysUntilThreshold)
	}

	// Flat/shrinking storage -> DaysUntilThreshold MUST be nil.
	fcShrink := ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
		{CapturedAt: t0, TotalBytes: 20 * gib},
		{CapturedAt: t0.Add(24 * time.Hour), TotalBytes: 18 * gib},
	}, 100)
	if fcShrink.EstimatedDailyGrowthBytes == nil || *fcShrink.EstimatedDailyGrowthBytes >= 0 || fcShrink.DaysUntilThreshold != nil {
		t.Fatalf("non-positive growth must yield nil DaysUntilThreshold, got %+v", fcShrink)
	}
}

func TestEvaluateHealthProfileScore_ZeroChecksSucceededYieldsUnknownNilScore(t *testing.T) {
	raw := dbdiag.RawHealthProfileCollectResult{
		Checks: []model.DBHealthCheckStatus{
			{CheckKey: "missing_primary_key", Status: model.DBHealthCheckPermissionDenied},
			{CheckKey: "table_sizes_and_bloat", Status: model.DBHealthCheckPermissionDenied},
			{CheckKey: "unused_indexes", Status: model.DBHealthCheckPermissionDenied},
		},
	}
	capSt, _, score, grade, _ := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		raw,
		DBDiagRuntimeStabilitySignals{},
		ComputeLinearRegressionCapacityForecast(nil, 100),
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		model.DefaultDBHealthScoringThresholds(),
	)
	if score != nil || grade != model.DBHealthGradeUnknown || capSt != model.DBHealthCapPermissionDenied {
		t.Fatalf("expected nil score + unknown grade + permission_denied, got score=%v grade=%s cap=%s", score, grade, capSt)
	}
}

func TestEvaluateHealthProfileScore_FindingsAndActionHintsAreSafeRelativePaths(t *testing.T) {
	bloat := 45.5
	freeB := uint64(450 << 20)
	raw := dbdiag.RawHealthProfileCollectResult{
		Checks: []model.DBHealthCheckStatus{
			{CheckKey: "missing_primary_key", Status: model.DBHealthCheckAvailable},
			{CheckKey: "table_sizes_and_bloat", Status: model.DBHealthCheckAvailable},
			{CheckKey: "unused_indexes", Status: model.DBHealthCheckAvailable},
			{CheckKey: "redundant_indexes", Status: model.DBHealthCheckAvailable},
			{CheckKey: "auto_increment_saturation", Status: model.DBHealthCheckAvailable},
		},
		MissingPrimaryKeyTables: []dbdiag.RawMissingPKTable{
			{DatabaseName: "shop_demo", TableName: "audit_scratch", EstimatedRows: 420000, TotalBytes: 128 << 20},
		},
		TableSizes: []dbdiag.RawTableSizeSample{
			{DatabaseName: "shop_demo", TableName: "orders", DataBytes: 800 << 20, IndexBytes: 200 << 20, FreeOrDeadBytes: &freeB, EstimatedRows: 500000, BloatRatioPct: &bloat},
		},
		RedundantIndexes: []dbdiag.RawRedundantIndex{
			{DatabaseName: "shop_demo", TableName: "orders", IndexName: "idx_cust", CoveredByIndex: "idx_cust_created", IndexColumns: []string{"customer_id"}, CoveredByColumns: []string{"customer_id", "created_at"}},
		},
		AutoIncRisks: []dbdiag.RawAutoIncRisk{
			{DatabaseName: "shop_demo", TableName: "orders", ColumnName: "id", DataType: "int", ColumnType: "int", CurrentValue: 1900000000, MaxValue: 2147483647, SaturationPct: 88.48},
		},
	}

	capSt, _, score, grade, stored := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		raw,
		DBDiagRuntimeStabilitySignals{Available: true, Status: model.DBDiagStatusHealthy},
		ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
			{CapturedAt: time.Now().UTC().Add(-48 * time.Hour), TotalBytes: 10 << 30},
			{CapturedAt: time.Now().UTC(), TotalBytes: 10 << 30},
		}, 100),
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		model.DefaultDBHealthScoringThresholds(),
	)

	if capSt != model.DBHealthCapAvailable || score == nil || *score >= 90 || grade == model.DBHealthGradeUnknown {
		t.Fatalf("expected degraded measurable score, got cap=%s score=%v grade=%s", capSt, score, grade)
	}
	if len(stored.Findings) != 4 {
		t.Fatalf("expected 4 findings, got %d: %+v", len(stored.Findings), stored.Findings)
	}
	for _, f := range stored.Findings {
		if !strings.HasPrefix(f.ActionHint.Href, "/") || strings.HasPrefix(f.ActionHint.Href, "//") {
			t.Fatalf("unsafe actionHint href %q on finding %s", f.ActionHint.Href, f.ID)
		}
		if f.ActionHint.LifecycleHref != nil && !strings.HasPrefix(*f.ActionHint.LifecycleHref, "/databases/dictionary?") {
			t.Fatalf("unexpected lifecycleHref %q", *f.ActionHint.LifecycleHref)
		}
	}
}

func TestComputeWorkloadDiurnalProfile_HotColdAndUTCHours(t *testing.T) {
	u := func(v uint64) *uint64 { return &v }
	t1 := time.Date(2026, 12, 24, 3, 15, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 24, 14, 15, 0, 0, time.UTC)
	rows := []model.DBTableWorkloadSnapshotRow{
		{DatabaseName: "shop_demo", TableName: "orders", CapturedAt: t1, DeltaInsertRows: u(100), DeltaUpdateRows: u(50), DeltaDeleteRows: u(0), DeltaSelectRows: u(200)},
		{DatabaseName: "shop_demo", TableName: "orders", CapturedAt: t2, DeltaInsertRows: u(5000), DeltaUpdateRows: u(4000), DeltaDeleteRows: u(500), DeltaSelectRows: u(10000)},
		{DatabaseName: "shop_demo", TableName: "archive_old", CapturedAt: t2, DeltaInsertRows: u(0), DeltaUpdateRows: u(0), DeltaDeleteRows: u(0), DeltaSelectRows: u(5)},
		{DatabaseName: "shop_demo", TableName: "customers", CapturedAt: t2, DeltaInsertRows: u(100), DeltaUpdateRows: u(50), DeltaDeleteRows: u(0), DeltaSelectRows: u(500)},
	}
	prof := ComputeWorkloadDiurnalProfile(102, rows)
	if prof.Status != model.DBHealthCheckAvailable {
		t.Fatalf("expected available workload profile, got %s", prof.Status)
	}
	if prof.PeakHourUTC == nil || *prof.PeakHourUTC != 14 {
		t.Fatalf("expected peakHourUtc=14, got %v", prof.PeakHourUTC)
	}
	if prof.QuietHourUTC == nil || *prof.QuietHourUTC != 3 {
		t.Fatalf("expected quietHourUtc=3, got %v", prof.QuietHourUTC)
	}
	if len(prof.HotTables) == 0 || prof.HotTables[0].TableKey != "shop_demo.orders" {
		t.Fatalf("expected shop_demo.orders as hottest table, got %+v", prof.HotTables)
	}
	if len(prof.ColdTables) == 0 || prof.ColdTables[0].TableKey != "shop_demo.archive_old" {
		t.Fatalf("expected shop_demo.archive_old as coldest table, got %+v", prof.ColdTables)
	}
}

func TestBuildDBHealthDigestMarkdown_IncludesHealthProfileSections(t *testing.T) {
	avg := 74.5
	md := BuildDBHealthDigestMarkdown(model.DBHealthDigestSummary{
		GeneratedAt:   time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC),
		LookbackHours: 24,
		FleetHealth:   model.DBHealthDigestFleetHealth{TotalTargets: 2, HealthyCount: 1, WarningCount: 1},
		HealthProfileSummary: model.DBHealthDigestProfileSummary{
			ScoredTargets: 2,
			AverageScore:  &avg,
			GradeB:        1,
			GradeD:        1,
			DegradedCount: 1,
		},
		TopScoreDrops: []model.DBHealthDigestScoreDrop{
			{ResourceID: 102, ResourceName: "Shop Demo MySQL", Engine: "mysql", EnvironmentSlug: "staging", OverallScore: 64, Grade: "D", ScoreDelta24h: -12, CriticalFindings: 1, TopFindingSummary: "Missing PK on audit_scratch"},
		},
		TopCapacityRisks: []model.DBHealthDigestCapacityRisk{
			{ResourceID: 102, ResourceName: "Shop Demo MySQL", Engine: "mysql", TotalStorageBytes: 80 << 30, EstimatedDailyGrowthBytes: 2 << 30, DaysUntilThreshold: 10},
		},
	})
	for _, want := range []string{"Health Profile Posture", "74.5/100", "Top 24h Health Score Drops", "Top Capacity Runway Risks", "runway=10 days"} {
		if !strings.Contains(md, want) {
			t.Fatalf("expected markdown to contain %q:\n%s", want, md)
		}
	}
}

func TestHealthScoringPolicyAdminAuthAndValidation(t *testing.T) {
	svc := NewDBDiagnosticsService(nil, nil, nil, config.DBDiagnosticsConfig{}, nil)
	nonAdmin := AuthenticatedUser{ID: 7, Role: "editor", AccessScope: model.UnrestrictedAccessScope()}
	if _, err := svc.ListHealthScoringPolicies(context.Background(), nonAdmin); err == nil {
		t.Fatal("expected non-admin ListHealthScoringPolicies to fail")
	}
	admin := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	// Invalid weights sum != 100 must fail validation before touching repo.
	svc.WithHealthProfileRepo(&stubHealthPolicyRepo{})
	_, err := svc.UpsertHealthScoringPolicy(context.Background(), admin, "default", model.DBHealthScoringPolicyUpsertRequest{
		Weights:    model.DBHealthScoringWeights{SchemaDesign: 50, IndexHygiene: 20, StorageBloat: 20, CapacityRunway: 20, RuntimeStability: 20},
		Thresholds: model.DefaultDBHealthScoringThresholds(),
	})
	if err == nil || !strings.Contains(err.Error(), "sum to 100") {
		t.Fatalf("expected sum-to-100 validation error, got %v", err)
	}
}

type stubHealthPolicyRepo struct {
	DBHealthProfileRepository
	recordedRow *model.DBHealthProfileSnapshotRow
	series      []model.DBHealthCapacityPoint
}

func (r *stubHealthPolicyRepo) ListHealthScoringPolicies(context.Context) ([]model.DBHealthScoringPolicy, error) {
	return nil, nil
}
func (r *stubHealthPolicyRepo) RecordTableSizeSnapshotBatch(context.Context, uint64, uint64, string, time.Time, []dbdiag.RawTableSizeSample) (bool, error) {
	return true, nil
}
func (r *stubHealthPolicyRepo) RecordTableSchemaSnapshotsIfChanged(context.Context, uint64, uint64, string, time.Time, []TableSchemaCanonicalWrite) (int, error) {
	return 0, nil
}
func (r *stubHealthPolicyRepo) ListTargetStorageSeries(context.Context, uint64, uint64, time.Time, int) ([]model.DBHealthCapacityPoint, error) {
	return r.series, nil
}
func (r *stubHealthPolicyRepo) GetLatestDiagnosticRuntimeSignals(context.Context, uint64, uint64) (DBDiagRuntimeStabilitySignals, error) {
	return DBDiagRuntimeStabilitySignals{}, nil
}
func (r *stubHealthPolicyRepo) RecordHealthProfileSnapshot(_ context.Context, _, _ uint64, row model.DBHealthProfileSnapshotRow) (bool, error) {
	cp := row
	r.recordedRow = &cp
	return true, nil
}

type stubTruncatedWorkloadRepo struct {
	DBTableWorkloadRepository
	rows      []model.DBTableWorkloadSnapshotRow
	truncated bool
}

func (r *stubTruncatedWorkloadRepo) ListTableWorkloadSnapshots(context.Context, uint64, uint64, time.Time, time.Time, string) ([]model.DBTableWorkloadSnapshotRow, bool, error) {
	return r.rows, r.truncated, nil
}

type stubHealthCollector struct {
	res dbdiag.RawHealthProfileCollectResult
}

func (c *stubHealthCollector) CollectHealthProfile(context.Context, string, string, dbdiag.DSNPolicy, dbdiag.TargetPin) (dbdiag.RawHealthProfileCollectResult, error) {
	return c.res, nil
}
func (c *stubHealthCollector) CollectSingleTableSnapshot(context.Context, string, string, dbdiag.DSNPolicy, dbdiag.TargetPin, string, string) (dbdiag.SingleTableCaptureResult, error) {
	return dbdiag.SingleTableCaptureResult{}, nil
}

func TestEvaluateHealthProfileScore_CountsAndRanksAllFindingsBeforeCap(t *testing.T) {
	// P1 #12: 80 small missing-PK warnings + 1 critical capacity exhaustion finding.
	missingPKs := make([]dbdiag.RawMissingPKTable, 80)
	for i := 0; i < 80; i++ {
		missingPKs[i] = dbdiag.RawMissingPKTable{
			DatabaseName:  "shop",
			TableName:     fmt.Sprintf("small_no_pk_%02d", i),
			EstimatedRows: 10,
			TotalBytes:    16384,
		}
	}
	raw := dbdiag.RawHealthProfileCollectResult{
		Checks: []model.DBHealthCheckStatus{
			{CheckKey: "missing_primary_key", Status: model.DBHealthCheckAvailable},
			{CheckKey: "table_sizes_and_bloat", Status: model.DBHealthCheckAvailable},
		},
		MissingPrimaryKeyTables: missingPKs,
	}
	t0 := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	capFC := ComputeLinearRegressionCapacityForecast([]model.DBHealthCapacityPoint{
		{CapturedAt: t0, TotalBytes: 110 << 30},
		{CapturedAt: t0.Add(24 * time.Hour), TotalBytes: 120 << 30},
	}, 100)

	_, _, _, _, stored := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		raw,
		DBDiagRuntimeStabilitySignals{},
		capFC,
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		model.DefaultDBHealthScoringThresholds(),
	)

	if stored.CriticalFindings != 1 || stored.WarningFindings != 80 {
		t.Fatalf("expected CriticalFindings=1 WarningFindings=80 across all findings before cap, got crit=%d warn=%d",
			stored.CriticalFindings, stored.WarningFindings)
	}
	if len(stored.Findings) != maxHealthFindings {
		t.Fatalf("expected capped findings len=%d, got %d", maxHealthFindings, len(stored.Findings))
	}
	if stored.Findings[0].Code != model.DBHealthFindingCapacityRunwayRisk || stored.Findings[0].Severity != model.DBHealthSeverityCritical {
		t.Fatalf("critical capacity finding must rank #1 and survive 80-item cap, got %+v", stored.Findings[0])
	}
	for _, dim := range stored.Dimensions {
		if dim.Key == model.DBHealthDimCapacityRunway {
			if !strings.Contains(dim.Summary, "1 actionable finding") {
				t.Fatalf("capacity_runway dimension summary must reflect finding (not 'within limits'): %q", dim.Summary)
			}
		}
	}
}

func TestCollectorToScoring_AllChecksDeniedYieldsNilScoreUnknownNeverZeroF(t *testing.T) {
	// P1 #13: Full MySQL collector -> scoring path under permission denied.
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	denied := &mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"}
	mock.ExpectQuery("FROM information_schema.TABLES t").WillReturnError(denied)
	mock.ExpectQuery("SELECT TABLE_SCHEMA").WillReturnError(denied)
	mock.ExpectQuery("SELECT @@performance_schema").WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow(1))
	mock.ExpectQuery("FROM performance_schema.table_io_waits_summary_by_index_usage").WillReturnError(denied)
	mock.ExpectQuery("FROM information_schema.STATISTICS").WillReturnError(denied)
	mock.ExpectQuery("LOWER\\(c.EXTRA\\) LIKE '%auto_increment%'").WillReturnError(denied)

	raw, err := dbdiag.CollectMySQLHealthProfileFromDB(context.Background(), db, dbdiag.ServerInfo{Flavor: model.DBDiagFlavorMySQL80}, time.Now().UTC())
	if err != nil {
		t.Fatalf("CollectMySQLHealthProfileFromDB: %v", err)
	}
	capSt, _, score, grade, _ := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		raw,
		DBDiagRuntimeStabilitySignals{},
		ComputeLinearRegressionCapacityForecast(nil, 100),
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		model.DefaultDBHealthScoringThresholds(),
	)
	if score != nil || grade != model.DBHealthGradeUnknown || capSt != model.DBHealthCapPermissionDenied {
		t.Fatalf("all-denied collector->scoring must yield nil/unknown/permission_denied, got score=%v grade=%s cap=%s", score, grade, capSt)
	}

	// Defense-in-depth: even if an unscored check reports available while zero scored dimensions are measurable,
	// EvaluateHealthProfileScore MUST still return nil / unknown (never 0 / F).
	rawOnlyUnscored := dbdiag.RawHealthProfileCollectResult{
		Checks: []model.DBHealthCheckStatus{
			{CheckKey: "missing_primary_key", Status: model.DBHealthCheckPermissionDenied},
			{CheckKey: "schema_snapshot", Status: model.DBHealthCheckAvailable},
		},
	}
	_, _, score2, grade2, _ := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		rawOnlyUnscored,
		DBDiagRuntimeStabilitySignals{},
		ComputeLinearRegressionCapacityForecast(nil, 100),
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		model.DefaultDBHealthScoringThresholds(),
	)
	if score2 != nil || grade2 != model.DBHealthGradeUnknown {
		t.Fatalf("zero measurable scored dimensions must yield nil/unknown, got score=%v grade=%s", score2, grade2)
	}
}

func TestEvaluateHealthProfileScore_UnusedIndexMinMibHandlesSmallLargeUnknown(t *testing.T) {
	// P1 #14: Known-small filtered out, known-large flagged, unknown size flagged with honest metadata.
	smallBytes := uint64(2 << 20)
	largeBytes := uint64(64 << 20)
	raw := dbdiag.RawHealthProfileCollectResult{
		Checks: []model.DBHealthCheckStatus{
			{CheckKey: "unused_indexes", Status: model.DBHealthCheckPartial},
		},
		UnusedIndexes: []dbdiag.RawUnusedIndex{
			{DatabaseName: "shop", TableName: "orders", IndexName: "idx_small", IndexSizeBytes: &smallBytes},
			{DatabaseName: "shop", TableName: "orders", IndexName: "idx_large", IndexSizeBytes: &largeBytes},
			{DatabaseName: "shop", TableName: "orders", IndexName: "idx_unknown", IndexSizeBytes: nil},
		},
	}
	thresholds := model.DefaultDBHealthScoringThresholds() // UnusedIndexMinMiB = 10
	_, _, _, _, stored := EvaluateHealthProfileScore(
		102,
		model.DBDiagEngineMySQL,
		raw,
		DBDiagRuntimeStabilitySignals{},
		ComputeLinearRegressionCapacityForecast(nil, 100),
		ComputeWorkloadDiurnalProfile(102, nil),
		model.DBHealthPolicyScopeDefault,
		1,
		model.DefaultDBHealthScoringWeights(),
		thresholds,
	)
	if len(stored.Findings) != 2 {
		t.Fatalf("expected 2 findings (idx_large + idx_unknown, excluding idx_small), got %d: %+v", len(stored.Findings), stored.Findings)
	}
	foundLarge, foundUnknown := false, false
	for _, f := range stored.Findings {
		if f.ObjectName == nil {
			continue
		}
		switch *f.ObjectName {
		case "idx_small":
			t.Fatal("known-small index below unusedIndexMinMib must be excluded")
		case "idx_large":
			foundLarge = true
		case "idx_unknown":
			foundUnknown = true
			if f.Metrics["indexSizeKnown"] != false || !strings.Contains(f.Summary, "unusedIndexMinMib") {
				t.Fatalf("unknown-size unused index must disclose unmeasured threshold: %+v", f)
			}
		}
	}
	if !foundLarge || !foundUnknown {
		t.Fatalf("missing expected findings: large=%v unknown=%v", foundLarge, foundUnknown)
	}
}

func TestCaptureHealthProfile_TruncatedWorkloadMarksWorkloadProfilePartial(t *testing.T) {
	// P2 #1: Truncated 24h workload query propagates into workloadProfile.status = "partial".
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x42}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	aad := DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "ref-1")
	ct, _, err := kr.EncryptContext(context.Background(), aad, "user:pass@tcp(127.0.0.1:3306)/")
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	u := func(v uint64) *uint64 { return &v }
	hpRepo := &stubHealthPolicyRepo{}
	wlRepo := &stubTruncatedWorkloadRepo{
		truncated: true,
		rows: []model.DBTableWorkloadSnapshotRow{
			{DatabaseName: "shop", TableName: "orders", CapturedAt: now.Add(-time.Hour), DeltaInsertRows: u(500), DeltaSelectRows: u(1000)},
		},
	}
	hc := &stubHealthCollector{
		res: dbdiag.RawHealthProfileCollectResult{
			CapturedAt: now,
			Checks: []model.DBHealthCheckStatus{
				{CheckKey: "missing_primary_key", Status: model.DBHealthCheckAvailable},
				{CheckKey: "table_sizes_and_bloat", Status: model.DBHealthCheckAvailable},
			},
			TotalUserStorage: &dbdiag.RawTargetStorageTotal{DataBytes: 50 << 30, IndexBytes: 10 << 30, TotalBytes: 60 << 30},
		},
	}

	svc := NewDBDiagnosticsService(nil, kr, nil, config.DBDiagnosticsConfig{}, nil).
		WithHealthProfileRepo(hpRepo).
		WithHealthProfileCollector(hc).
		WithTableWorkloadRepo(wlRepo)
	state := &DBDiagTargetWithLiveState{
		Target: model.DBDiagTarget{ResourceID: 102, TargetGeneration: 1, Engine: model.DBDiagEngineMySQL, Enabled: true},
		Live:   DBDiagLiveResourceInfo{ResourceID: 102, ProfileHost: "127.0.0.1", ProfilePort: 3306, EnvironmentTier: "staging"},
		DiagCred: model.DBDiagCredentialRecord{
			DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO},
			SecretRef:        "ref-1",
			DSNCiphertext:    ct,
		},
	}

	if err := svc.captureAndPersistHealthProfile(context.Background(), state, nil, time.Time{}, false); err != nil {
		t.Fatalf("captureAndPersistHealthProfile: %v", err)
	}
	if hpRepo.recordedRow == nil || hpRepo.recordedRow.Profile.WorkloadProfile.Status != model.DBHealthCheckPartial {
		t.Fatalf("expected workloadProfile.Status=partial when workload query truncated, got %+v", hpRepo.recordedRow)
	}
}
