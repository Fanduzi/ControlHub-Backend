package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
)

type stubBlastRadiusAnalyzer struct {
	resp *model.BlastRadiusResponse
}

func (s stubBlastRadiusAnalyzer) Analyze(_ context.Context, _ uint64, _ int) (*model.BlastRadiusResponse, error) {
	return s.resp, nil
}

type stubTableLifecycleRepo struct {
	candidateDBs []string
	sizes        []model.DBTableSizeSnapshotRow
	schemas      []model.DBTableSchemaSnapshotRow
	govEvents    []model.DBTableLifecycleEvent
	teamNames    map[uint64]string

	gotSizeDB   string
	gotSchemaDB string
	gotGovDB    string
	sizeCalls   int
}

func (r *stubTableLifecycleRepo) ListTableCandidateDatabases(context.Context, uint64, uint64, string) ([]string, error) {
	return r.candidateDBs, nil
}
func (r *stubTableLifecycleRepo) ListTableSizeSnapshots(_ context.Context, _, _ uint64, databaseName, _ string, _ time.Time, _ int) ([]model.DBTableSizeSnapshotRow, error) {
	r.sizeCalls++
	r.gotSizeDB = databaseName
	return r.sizes, nil
}
func (r *stubTableLifecycleRepo) ListTableSchemaSnapshots(_ context.Context, _, _ uint64, databaseName, _ string) ([]model.DBTableSchemaSnapshotRow, error) {
	r.gotSchemaDB = databaseName
	return r.schemas, nil
}
func (r *stubTableLifecycleRepo) ListScopedTableGovernanceEvents(_ context.Context, _ uint64, databaseName, _ string, _ time.Time, _ int) ([]model.DBTableLifecycleEvent, error) {
	r.gotGovDB = databaseName
	return r.govEvents, nil
}
func (r *stubTableLifecycleRepo) GetTeamNamesByOwnerIDs(context.Context, []uint64) (map[uint64]string, error) {
	return r.teamNames, nil
}

type stubLifecycleDiagRepo struct {
	DBDiagnosticsRepository
	state *DBDiagTargetWithLiveState
}

func (r *stubLifecycleDiagRepo) GetTargetWithLiveStateByResourceID(context.Context, uint64) (*DBDiagTargetWithLiveState, error) {
	return r.state, nil
}

type stubLifecycleWorkloadRepo struct {
	DBTableWorkloadRepository
	live *DBDiagLiveResourceInfo
}

func (r *stubLifecycleWorkloadRepo) GetLiveResourceInfoWithScope(context.Context, uint64) (*DBDiagLiveResourceInfo, error) {
	return r.live, nil
}

type stubLifecycleHealthWriteRepo struct {
	DBHealthProfileRepository
	schemaErr       error
	schemaInserted  int
	gotSchemaWrites []TableSchemaCanonicalWrite
	gotSizeBatch    []dbdiag.RawTableSizeSample
}

func (r *stubLifecycleHealthWriteRepo) RecordTableSizeSnapshotBatch(_ context.Context, _, _ uint64, _ string, _ time.Time, samples []dbdiag.RawTableSizeSample) (bool, error) {
	r.gotSizeBatch = append([]dbdiag.RawTableSizeSample(nil), samples...)
	return true, nil
}
func (r *stubLifecycleHealthWriteRepo) RecordTableSchemaSnapshotsIfChanged(_ context.Context, _, _ uint64, _ string, _ time.Time, writes []TableSchemaCanonicalWrite) (int, error) {
	r.gotSchemaWrites = append([]TableSchemaCanonicalWrite(nil), writes...)
	if r.schemaErr != nil {
		return 0, r.schemaErr
	}
	return r.schemaInserted, nil
}

type stubSingleTableCollector struct {
	gotDB string
	res   dbdiag.SingleTableCaptureResult
	err   error
}

func (c *stubSingleTableCollector) CollectHealthProfile(context.Context, string, string, dbdiag.DSNPolicy, dbdiag.TargetPin) (dbdiag.RawHealthProfileCollectResult, error) {
	return dbdiag.RawHealthProfileCollectResult{}, nil
}
func (c *stubSingleTableCollector) CollectSingleTableSnapshot(_ context.Context, _, _ string, _ dbdiag.DSNPolicy, _ dbdiag.TargetPin, databaseName, _ string) (dbdiag.SingleTableCaptureResult, error) {
	c.gotDB = databaseName
	return c.res, c.err
}

func newTestLifecycleService(
	t *testing.T,
	engine string,
	lcRepo *stubTableLifecycleRepo,
	hpRepo *stubLifecycleHealthWriteRepo,
	collector *stubSingleTableCollector,
) *DBDiagnosticsService {
	t.Helper()
	kr, err := credvault.NewKeyring("k1", bytes.Repeat([]byte{0x55}, credvault.KeySizeBytes), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	aad := DBDiagCredentialAAD(model.DBDiagCredKindDiagnosticRO, "lc-ref")
	ct, _, err := kr.EncryptContext(context.Background(), aad, "dsn://stub")
	if err != nil {
		t.Fatalf("EncryptContext: %v", err)
	}
	diagRepo := &stubLifecycleDiagRepo{
		state: &DBDiagTargetWithLiveState{
			Target: model.DBDiagTarget{
				ResourceID: 102, TargetGeneration: 1, Engine: engine,
				BoundHost: "127.0.0.1", BoundPort: 5432, Enabled: true,
			},
			Live: DBDiagLiveResourceInfo{
				ResourceID: 102, ResourceName: "Test DB", ResourceType: string(model.ResourceTypeDatabaseInstance),
				EnvironmentTier: "staging", ProfileHost: "127.0.0.1", ProfilePort: 5432,
			},
			DiagCred: model.DBDiagCredentialRecord{
				DBDiagCredential: model.DBDiagCredential{CredentialKind: model.DBDiagCredKindDiagnosticRO},
				SecretRef:        "lc-ref",
				DSNCiphertext:    ct,
			},
		},
	}
	wlRepo := &stubLifecycleWorkloadRepo{
		live: &DBDiagLiveResourceInfo{
			ResourceID: 102, ResourceName: "Test DB", ResourceType: string(model.ResourceTypeDatabaseInstance),
			EnvironmentTier: "staging", ProfileEngine: engine,
		},
	}
	return NewDBDiagnosticsService(diagRepo, kr, nil, config.DBDiagnosticsConfig{}, nil).
		WithTableWorkloadRepo(wlRepo).
		WithHealthProfileRepo(hpRepo).
		WithHealthProfileCollector(collector).
		WithTableLifecycleDeps(lcRepo, nil)
}

func TestBuildTableSchemaVersionsAndEvents_AdjacentDiffsAndChronology(t *testing.T) {
	t1 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	v1DDL := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  `status` varchar(32) NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB"
	v2DDL := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  `status` varchar(32) NOT NULL,\n  `discount_cents` bigint NOT NULL DEFAULT '0',\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB"

	versions, events, truncated := buildTableSchemaVersionsAndEvents(model.DBDiagEngineMySQL, []model.DBTableSchemaSnapshotRow{
		{ID: 11, VersionNumber: 1, CapturedAt: t1, CanonicalDDLSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CanonicalDDL: v1DDL},
		{ID: 12, VersionNumber: 2, CapturedAt: t2, CanonicalDDLSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", CanonicalDDL: v2DDL},
	}, t1.Add(-time.Hour))

	if truncated {
		t.Fatal("2 small versions must not be truncated")
	}
	if len(versions) != 2 {
		t.Fatalf("expected 2 schema versions, got %d", len(versions))
	}
	// Newest version first.
	if versions[0].VersionNumber != 2 || versions[0].PreviousVersionNumber == nil || *versions[0].PreviousVersionNumber != 1 {
		t.Fatalf("expected v2 with previousVersionNumber=1 first, got %+v", versions[0])
	}
	if versions[0].AddedLines != 1 || versions[0].RemovedLines != 0 {
		t.Fatalf("expected +1/-0 diff lines on v2, got +%d/-%d", versions[0].AddedLines, versions[0].RemovedLines)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 schema_change events, got %d", len(events))
	}
}

func TestBuildTableSchemaVersionsAndEvents_EngineAwareSummary(t *testing.T) {
	t1 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)

	pgRows := []model.DBTableSchemaSnapshotRow{
		{ID: 21, VersionNumber: 1, CapturedAt: t1, CanonicalDDLSHA256: strings.Repeat("a", 64), CanonicalDDL: "CREATE TABLE \"public\".\"orders\" (\n  \"id\" bigint NOT NULL\n)"},
		{ID: 22, VersionNumber: 2, CapturedAt: t2, CanonicalDDLSHA256: strings.Repeat("b", 64), CanonicalDDL: "CREATE TABLE \"public\".\"orders\" (\n  \"id\" bigint NOT NULL,\n  \"discount_cents\" bigint NOT NULL DEFAULT 0\n)"},
	}
	_, pgEvents, _ := buildTableSchemaVersionsAndEvents(model.DBDiagEnginePostgreSQL, pgRows, t1.Add(-time.Hour))
	if len(pgEvents) != 2 {
		t.Fatalf("expected 2 PG schema_change events, got %d", len(pgEvents))
	}
	const wantPGSummary = "Normalized DDL changed (volatile table options excluded)."
	if pgEvents[1].Summary != wantPGSummary {
		t.Fatalf("PostgreSQL changed-version summary = %q, want %q", pgEvents[1].Summary, wantPGSummary)
	}
	if strings.Contains(pgEvents[1].Summary, "AUTO_INCREMENT") {
		t.Fatalf("PostgreSQL summary must not mention AUTO_INCREMENT: %q", pgEvents[1].Summary)
	}

	const wantMySQLSummary = "Normalized DDL changed (volatile AUTO_INCREMENT excluded)."
	for _, eng := range []string{model.DBDiagEngineMySQL, model.DBDiagEngineTiDB} {
		_, evs, _ := buildTableSchemaVersionsAndEvents(eng, pgRows, t1.Add(-time.Hour))
		if len(evs) != 2 {
			t.Fatalf("%s: expected 2 schema_change events, got %d", eng, len(evs))
		}
		if evs[1].Summary != wantMySQLSummary {
			t.Fatalf("%s changed-version summary = %q, want %q", eng, evs[1].Summary, wantMySQLSummary)
		}
	}
}

func TestBuildTableSchemaVersionsAndEvents_V201WindowAnd512KiBPayloadCap(t *testing.T) {
	// P1 #09: v201 against v200 with narrow time window (repo fetched v1..v201 -> 201 rows).
	tBase := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := make([]model.DBTableSchemaSnapshotRow, 201)
	for i := 0; i < 201; i++ {
		ver := uint32(i + 1)
		rows[i] = model.DBTableSchemaSnapshotRow{
			ID:                 uint64(ver),
			VersionNumber:      ver,
			CapturedAt:         tBase.Add(time.Duration(i) * 24 * time.Hour),
			CanonicalDDLSHA256: fmt.Sprintf("%064x", ver),
			CanonicalDDL:       fmt.Sprintf("CREATE TABLE `orders` (\n  `id` bigint NOT NULL,\n  `c_%d` int NOT NULL\n) ENGINE=InnoDB", ver),
		}
	}
	// Narrow window covering ONLY v201.
	since := rows[200].CapturedAt.Add(-time.Hour)
	versions, events, truncated := buildTableSchemaVersionsAndEvents(model.DBDiagEngineMySQL, rows, since)
	if !truncated {
		t.Fatal("201 versions must report bounded truncation")
	}
	if len(versions) != dbLifecycleMaxSchemaVersions {
		t.Fatalf("expected latest %d versions, got %d", dbLifecycleMaxSchemaVersions, len(versions))
	}
	if versions[0].VersionNumber != 201 || versions[0].PreviousVersionNumber == nil || *versions[0].PreviousVersionNumber != 200 {
		t.Fatalf("expected v201 diffed against v200 first, got %+v", versions[0])
	}
	if versions[0].AddedLines != 1 || versions[0].RemovedLines != 1 {
		t.Fatalf("expected +1/-1 diff on v201 vs v200, got +%d/-%d", versions[0].AddedLines, versions[0].RemovedLines)
	}
	if len(events) != 1 || events[0].SchemaVersionNumber == nil || *events[0].SchemaVersionNumber != 201 {
		t.Fatalf("narrow time window must emit v201 schema_change event, got %+v", events)
	}

	// P2 #4: Five 220 KiB versions must stay <= 512 KiB so MCP responses remain well under 1 MiB.
	bigRows := make([]model.DBTableSchemaSnapshotRow, 5)
	for i := 0; i < 5; i++ {
		ver := uint32(i + 1)
		pad := strings.Repeat(fmt.Sprintf("  `col_%d` varchar(64) NOT NULL COMMENT 'padding',\n", i), 4500)
		bigRows[i] = model.DBTableSchemaSnapshotRow{
			ID:                 uint64(ver),
			VersionNumber:      ver,
			CapturedAt:         tBase.Add(time.Duration(i) * time.Hour),
			CanonicalDDLSHA256: fmt.Sprintf("%064x", ver),
			CanonicalDDL:       "CREATE TABLE `wide` (\n" + pad + "  PRIMARY KEY (`id`)\n)",
		}
	}
	bigVers, _, bigTrunc := buildTableSchemaVersionsAndEvents(model.DBDiagEngineMySQL, bigRows, tBase)
	if !bigTrunc {
		t.Fatal("five ~220 KiB versions must trigger 512 KiB payload cap")
	}
	if len(bigVers) == 0 || len(bigVers) >= 5 {
		t.Fatalf("expected bounded subset of versions under 512 KiB cap, got %d", len(bigVers))
	}
	rawJSON, _ := json.Marshal(bigVers)
	if len(rawJSON) >= 1024*1024 {
		t.Fatalf("serialized schemaVersions (%d bytes) must remain safely under 1 MiB MCP cap", len(rawJSON))
	}
}

func TestGetTableLifecycle_DatabaseAmbiguityAndSingleDBResolution(t *testing.T) {
	// P1 #04a: Ambiguous persisted databases reject with ErrValidationFailed before reading size curves.
	lcRepoAmbig := &stubTableLifecycleRepo{candidateDBs: []string{"archive", "sales"}}
	svc := newTestLifecycleService(t, model.DBDiagEngineMySQL, lcRepoAmbig, &stubLifecycleHealthWriteRepo{}, &stubSingleTableCollector{})
	actor := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	_, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{Table: "orders", Days: 30})
	if !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("ambiguous empty database must fail with ErrValidationFailed, got %v", err)
	}
	if lcRepoAmbig.sizeCalls != 0 {
		t.Fatalf("ambiguous lookup must abort before reading size snapshots (sizeCalls=%d)", lcRepoAmbig.sizeCalls)
	}

	// P1 #04b: Single matching database resolves cleanly BEFORE querying size, schema, and governance rows.
	lcRepoSingle := &stubTableLifecycleRepo{
		candidateDBs: []string{"sales"},
		sizes: []model.DBTableSizeSnapshotRow{
			{ID: 1, DatabaseName: "sales", TableName: "orders", DataBytes: 1000, IndexBytes: 200, CapturedAt: time.Now().UTC()},
		},
	}
	svc2 := newTestLifecycleService(t, model.DBDiagEngineMySQL, lcRepoSingle, &stubLifecycleHealthWriteRepo{}, &stubSingleTableCollector{})
	resp, err := svc2.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{Table: "orders", Days: 30})
	if err != nil {
		t.Fatalf("single-DB resolution failed: %v", err)
	}
	if resp.DatabaseName != "sales" || lcRepoSingle.gotSizeDB != "sales" || lcRepoSingle.gotSchemaDB != "sales" || lcRepoSingle.gotGovDB != "sales" {
		t.Fatalf("expected resolved db='sales' passed to all lookups, got resp=%q size=%q schema=%q gov=%q",
			resp.DatabaseName, lcRepoSingle.gotSizeDB, lcRepoSingle.gotSchemaDB, lcRepoSingle.gotGovDB)
	}
}

func TestGetTableLifecycle_PGQualifiedDatabaseNormalizedBeforeAllReadsAndWrites(t *testing.T) {
	// P1 #05: database=app.public normalizes to "public" before live refresh AND persisted lookups.
	lcRepo := &stubTableLifecycleRepo{
		schemas: []model.DBTableSchemaSnapshotRow{
			{ID: 77, DatabaseName: "public", TableName: "orders", VersionNumber: 1, CanonicalDDLSHA256: strings.Repeat("a", 64), CanonicalDDL: `CREATE TABLE "public"."orders" ("id" bigint NOT NULL)`, CapturedAt: time.Now().UTC()},
		},
	}
	hpRepo := &stubLifecycleHealthWriteRepo{}
	col := &stubSingleTableCollector{
		res: dbdiag.SingleTableCaptureResult{
			CapturedAt:   time.Now().UTC(),
			DatabaseName: "public",
			TableName:    "orders",
			SizeSample:   &dbdiag.RawTableSizeSample{DatabaseName: "public", TableName: "orders", DataBytes: 4096, IndexBytes: 1024},
			RawDDL:       `CREATE TABLE "public"."orders" ("id" bigint NOT NULL);`,
		},
	}
	svc := newTestLifecycleService(t, model.DBDiagEnginePostgreSQL, lcRepo, hpRepo, col)
	actor := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}

	respQual, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{
		Database: "app.public", Table: "orders", Days: 30, Refresh: true,
	})
	if err != nil {
		t.Fatalf("qualified PG lifecycle failed: %v", err)
	}
	if col.gotDB != "public" || lcRepo.gotSizeDB != "public" || lcRepo.gotSchemaDB != "public" || lcRepo.gotGovDB != "public" {
		t.Fatalf("expected normalized 'public' for collector and all repo reads, got col=%q size=%q schema=%q gov=%q",
			col.gotDB, lcRepo.gotSizeDB, lcRepo.gotSchemaDB, lcRepo.gotGovDB)
	}
	if len(hpRepo.gotSchemaWrites) != 1 || hpRepo.gotSchemaWrites[0].DatabaseName != "public" {
		t.Fatalf("expected schema write normalized to 'public', got %+v", hpRepo.gotSchemaWrites)
	}

	respUnqual, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{
		Database: "public", Table: "orders", Days: 30, Refresh: false,
	})
	if err != nil {
		t.Fatalf("unqualified PG lifecycle failed: %v", err)
	}
	if respQual.DatabaseName != "public" || len(respQual.SchemaVersions) != 1 || len(respUnqual.SchemaVersions) != 1 ||
		respQual.SchemaVersions[0].ID != respUnqual.SchemaVersions[0].ID {
		t.Fatalf("app.public and public must return identical version IDs: qual=%+v unqual=%+v", respQual.SchemaVersions, respUnqual.SchemaVersions)
	}
}

func TestGetTableLifecycle_RefreshSurfacesSchemaWriteAndDDLErrorsSeparatelyFromNoopHash(t *testing.T) {
	actor := AuthenticatedUser{ID: 1, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	baseDDL := "CREATE TABLE `orders` (`id` bigint NOT NULL, PRIMARY KEY (`id`)) ENGINE=InnoDB"

	t.Run("failing schema writer propagates error", func(t *testing.T) {
		hpRepo := &stubLifecycleHealthWriteRepo{schemaErr: errors.New("db write timeout")}
		col := &stubSingleTableCollector{
			res: dbdiag.SingleTableCaptureResult{
				CapturedAt:   time.Now().UTC(),
				DatabaseName: "sales",
				TableName:    "orders",
				SizeSample:   &dbdiag.RawTableSizeSample{DatabaseName: "sales", TableName: "orders", DataBytes: 100},
				RawDDL:       baseDDL,
			},
		}
		svc := newTestLifecycleService(t, model.DBDiagEngineMySQL, &stubTableLifecycleRepo{}, hpRepo, col)
		if _, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{Database: "sales", Table: "orders", Refresh: true}); err == nil {
			t.Fatal("failing schema snapshot write must NOT silently succeed")
		}
	})

	t.Run("unchanged SHA-256 hash succeeds cleanly with available status", func(t *testing.T) {
		hpRepo := &stubLifecycleHealthWriteRepo{schemaInserted: 0}
		col := &stubSingleTableCollector{
			res: dbdiag.SingleTableCaptureResult{
				CapturedAt:   time.Now().UTC(),
				DatabaseName: "sales",
				TableName:    "orders",
				SizeSample:   &dbdiag.RawTableSizeSample{DatabaseName: "sales", TableName: "orders", DataBytes: 100},
				RawDDL:       baseDDL,
			},
		}
		svc := newTestLifecycleService(t, model.DBDiagEngineMySQL, &stubTableLifecycleRepo{}, hpRepo, col)
		resp, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{Database: "sales", Table: "orders", Refresh: true})
		if err != nil {
			t.Fatalf("unchanged hash must succeed cleanly: %v", err)
		}
		if resp.CapabilityStatus != model.DBHealthCapAvailable || resp.CapabilityReason != nil {
			t.Fatalf("expected available with nil reason on unchanged hash, got status=%s reason=%v", resp.CapabilityStatus, resp.CapabilityReason)
		}
	})

	t.Run("denied DDL capture downgrades capabilityStatus to partial with explicit reason", func(t *testing.T) {
		hpRepo := &stubLifecycleHealthWriteRepo{}
		col := &stubSingleTableCollector{
			res: dbdiag.SingleTableCaptureResult{
				CapturedAt:           time.Now().UTC(),
				DatabaseName:         "sales",
				TableName:            "orders",
				SizeSample:           &dbdiag.RawTableSizeSample{DatabaseName: "sales", TableName: "orders", DataBytes: 100},
				DDLUnavailableReason: "Permission denied executing SHOW CREATE TABLE during single-table refresh.",
			},
		}
		svc := newTestLifecycleService(t, model.DBDiagEngineMySQL, &stubTableLifecycleRepo{}, hpRepo, col)
		resp, err := svc.GetTableLifecycle(context.Background(), &actor, 102, model.DBTableLifecycleQuery{Database: "sales", Table: "orders", Refresh: true})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resp.CapabilityStatus != model.DBHealthCapPartial || resp.CapabilityReason == nil || !strings.Contains(*resp.CapabilityReason, "SHOW CREATE TABLE") {
			t.Fatalf("expected partial capabilityStatus with explicit DDL reason, got status=%s reason=%v", resp.CapabilityStatus, resp.CapabilityReason)
		}
	})
}

func TestLoadLifecycleUpstreamServices_RedactsOutOfScopeServicesAsStubs(t *testing.T) {
	svc := &DBDiagnosticsService{
		lifecycleRepo: &stubTableLifecycleRepo{
			teamNames: map[uint64]string{9: "Core Commerce"},
		},
		blastRadius: stubBlastRadiusAnalyzer{
			resp: &model.BlastRadiusResponse{
				RootResourceID: 102,
				ScopeTruncated: true,
				Nodes: []model.BlastRadiusNode{
					{ID: 102, ResourceType: model.ResourceTypeDatabaseInstance, Hop: 0},
					{ID: 205, ResourceType: model.ResourceTypeService, Name: "checkout-api", DisplayName: "Checkout API", EnvironmentSlug: "staging", OwnerID: 9, Hop: 1, Restricted: false},
					{ID: 309, ResourceType: model.ResourceTypeService, Hop: 2, Restricted: true},
					{ID: 400, ResourceType: model.ResourceTypeHost, Name: "db-host", Hop: 1, Restricted: false},
				},
			},
		},
	}

	services, truncated := svc.loadLifecycleUpstreamServices(context.Background(), 102)
	if !truncated {
		t.Fatal("expected upstreamServicesTruncated=true when ScopeTruncated=true")
	}
	if len(services) != 2 {
		t.Fatalf("expected 2 upstream services (1 visible + 1 restricted stub, excluding root & host), got %+v", services)
	}
	if services[0].ResourceID != 205 || services[0].Restricted || services[0].DisplayName == nil || *services[0].DisplayName != "Checkout API" || services[0].OwningTeamName == nil || *services[0].OwningTeamName != "Core Commerce" {
		t.Fatalf("unexpected visible upstream service: %+v", services[0])
	}
	if services[1].ResourceID != 309 || !services[1].Restricted || services[1].DisplayName != nil || services[1].ResourceType != nil || services[1].EnvironmentSlug != nil || services[1].OwningTeamName != nil {
		t.Fatalf("restricted upstream service must redact all non-ID metadata fields to nil: %+v", services[1])
	}
}
