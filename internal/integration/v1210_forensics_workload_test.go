//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func TestV1210_Migration00073_GuardUpDownUpAndRepoDeltas(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1210_mig_it")
	adminID := insertAuthzTestUser(t, db, "v1210-mig-admin@example.com", "admin")

	var env1ID, env2ID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&env1ID); err != nil {
		t.Fatalf("select env1: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE id <> ? ORDER BY id ASC LIMIT 1`, env1ID).Scan(&env2ID); err != nil {
		t.Fatalf("select env2: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	r1, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v1210-wl-db-1", ResourceType: "database_instance", EnvironmentID: env1ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 1: %v", err)
	}
	r2, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v1210-wl-db-2", ResourceType: "database_instance", EnvironmentID: env2ID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource 2: %v", err)
	}

	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('v1210-mig-ro', 'mysql', 'diagnostic_ro', 'fedcba9876543210fedcba9876543210', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("seed diag cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	for _, resID := range []uint64{r1.ID, r2.ID} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_targets (
				resource_id, target_generation, engine, bound_host, bound_port,
				diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
				created_by_user_id, created_at, updated_at
			) VALUES (?, 1, 'mysql', '10.0.0.21', 3306, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
		`, resID, credID, adminID); err != nil {
			t.Fatalf("seed diag target %d: %v", resID, err)
		}
	}

	wlRepo := mysql.NewDBDiagnosticsRepository(db)
	t0 := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	t1 := t0.Add(5 * time.Minute)
	t2 := t1.Add(5 * time.Minute)

	// 1. Baseline snapshot -> NULL deltas, CounterResetDetected=false.
	p1, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t0, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     100,
			CumUpdateRows:     500,
			CumDeleteRows:     10,
			CumSelectRows:     2000,
			CumStmtCount:      300,
			CumLatencyMs:      420.5,
			CumRowsExamined:   9000,
		},
	})
	if err != nil || !p1 {
		t.Fatalf("batch 1: persisted=%v err=%v", p1, err)
	}

	// 2. Second snapshot -> non-negative deltas.
	p2, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t1, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     160,
			CumUpdateRows:     1700,
			CumDeleteRows:     25,
			CumSelectRows:     3500,
			CumStmtCount:      900,
			CumLatencyMs:      1320.75,
			CumRowsExamined:   19000,
		},
	})
	if err != nil || !p2 {
		t.Fatalf("batch 2: persisted=%v err=%v", p2, err)
	}

	// 3. Third snapshot simulates server restart / counter reset -> NULL deltas & CounterResetDetected=true.
	p3, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t2, []model.DBTableWorkloadSample{
		{
			DatabaseName:      "shop_demo",
			TableName:         "orders",
			AttributionSource: model.DBWorkloadSourceHybrid,
			CumInsertRows:     10,
			CumUpdateRows:     20,
			CumDeleteRows:     0,
			CumSelectRows:     50,
			CumStmtCount:      12,
			CumLatencyMs:      18.0,
			CumRowsExamined:   200,
		},
	})
	if err != nil || !p3 {
		t.Fatalf("batch 3: persisted=%v err=%v", p3, err)
	}

	// 4. Out-of-order and equal timestamps are rejected cleanly.
	pOld, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r1.ID, 1, model.DBDiagEngineMySQL, t1, []model.DBTableWorkloadSample{
		{DatabaseName: "shop_demo", TableName: "orders", AttributionSource: model.DBWorkloadSourceHybrid, CumUpdateRows: 9999},
	})
	if err != nil || pOld {
		t.Fatalf("out-of-order batch must be skipped, persisted=%v err=%v", pOld, err)
	}

	rows, trunc, err := wlRepo.ListTableWorkloadSnapshots(context.Background(), r1.ID, 1, t0.Add(-time.Minute), t2.Add(time.Minute), "")
	if err != nil {
		t.Fatalf("ListTableWorkloadSnapshots: %v", err)
	}
	if trunc || len(rows) != 3 {
		t.Fatalf("expected 3 non-truncated snapshots, got len=%d trunc=%v", len(rows), trunc)
	}
	if rows[0].DeltaUpdateRows != nil || rows[0].CounterResetDetected {
		t.Fatalf("baseline row should have nil delta & reset=false, got %+v", rows[0])
	}
	if rows[1].DeltaUpdateRows == nil || *rows[1].DeltaUpdateRows != 1200 || rows[1].DeltaInsertRows == nil || *rows[1].DeltaInsertRows != 60 || rows[1].IntervalSec == nil || *rows[1].IntervalSec != 300 {
		t.Fatalf("unexpected delta row: %+v", rows[1])
	}
	if !rows[2].CounterResetDetected || rows[2].DeltaUpdateRows != nil {
		t.Fatalf("expected counter reset on row 3, got %+v", rows[2])
	}

	// 5. Scoped pruning deletes only in-scope old rows (r1 in env1, leaving r2 in env2 intact).
	oldTime := time.Now().UTC().Add(-40 * 24 * time.Hour).Truncate(time.Microsecond)
	if _, err := wlRepo.RecordTableWorkloadSnapshotBatch(context.Background(), r2.ID, 1, model.DBDiagEngineMySQL, oldTime, []model.DBTableWorkloadSample{
		{DatabaseName: "billing", TableName: "invoices", AttributionSource: model.DBWorkloadSourceTableIO, CumInsertRows: 50},
	}); err != nil {
		t.Fatalf("seed old r2 workload: %v", err)
	}
	if _, err := db.Exec(`UPDATE db_table_workload_snapshots SET captured_at = ? WHERE resource_id = ?`, oldTime, r1.ID); err != nil {
		t.Fatalf("age r1 workload rows: %v", err)
	}
	scopedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{
		{EnvironmentID: &env1ID},
	}))
	pruned, err := wlRepo.PruneOldTableWorkloadSnapshots(scopedCtx, time.Now().UTC().Add(-30*24*time.Hour), 100)
	if err != nil {
		t.Fatalf("scoped PruneOldTableWorkloadSnapshots: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("pruned = %d, want 3 (only r1)", pruned)
	}

	// 6. Seed an incident + forensics snapshot and verify cooldown lookup + guard_v121_down refusal & clean Up/Down/Up.
	now := time.Now().UTC().Truncate(time.Microsecond)
	incExec, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, summary, severity, status, source, resource_id, scope_environment_id, triggered_at, created_at, updated_at)
		VALUES ('INC-V1210-001', 'Migration 00073 guard test', '', 'p2', 'triggered', 'manual', ?, ?, ?, ?, ?)
	`, r2.ID, env2ID, now, now, now)
	if err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	incIDInt, _ := incExec.LastInsertId()
	incID := uint64(incIDInt)

	forensicsRepo := mysql.NewIncidentForensicsRepository(db)
	gen1 := uint64(1)
	bucketKey := fmt.Sprintf("res:%d:gen:%d", r2.ID, gen1)
	code := model.ForensicsRCATableWriteStorm
	savedSnap, err := forensicsRepo.PersistForensicsSnapshotAndTimeline(context.Background(), service.ForensicsSnapshotWrite{
		IncidentID:           incID,
		ResourceID:           &r2.ID,
		TargetGeneration:     &gen1,
		Engine:               model.DBDiagEngineMySQL,
		TriggerSource:        model.ForensicsTriggerManual,
		CaptureStatus:        model.ForensicsStatusSucceeded,
		CapturedAt:           now,
		CaptureDurationMs:    210,
		CooldownBucketKey:    bucketKey,
		SummaryHeadline:      "Write storm detected on billing.invoices",
		PrimaryRootCauseCode: &code,
		PrimaryConfidence:    82,
		RCAConclusions: []model.ForensicsRCAConclusion{{
			Code:       code,
			Severity:   model.ForensicsRCASeverityWarning,
			Confidence: 82,
			Title:      "Table write storm",
			Summary:    "billing.invoices write spike",
			Evidence:   []model.ForensicsRCAEvidence{{Label: "table", Value: "billing.invoices"}},
		}},
		Snapshot: model.ForensicsSnapshotPayload{
			OverviewStatus: "warning",
		},
	})
	if err != nil || savedSnap.ID == 0 {
		t.Fatalf("PersistForensicsSnapshotAndTimeline: id=%d err=%v", savedSnap.ID, err)
	}
	reused, err := forensicsRepo.FindRecentReusableSnapshot(context.Background(), r2.ID, gen1, now.Add(-90*time.Second))
	if err != nil || reused == nil || reused.ID != savedSnap.ID {
		t.Fatalf("FindRecentReusableSnapshot: reused=%+v err=%v", reused, err)
	}
	// Generation 2 lookup must NOT reuse generation 1 snapshot!
	if reusedGen2, err := forensicsRepo.FindRecentReusableSnapshot(context.Background(), r2.ID, 2, now.Add(-90*time.Second)); err != nil || reusedGen2 != nil {
		t.Fatalf("generation 2 must not reuse generation 1 snapshot: reused=%+v err=%v", reusedGen2, err)
	}
	// Verify clone row (is_clone=1) is excluded from FindRecentReusableSnapshot, and real MySQL claim acquire/release/takeover works!
	cloneSnap, err := forensicsRepo.PersistForensicsSnapshotAndTimeline(context.Background(), service.ForensicsSnapshotWrite{
		IncidentID:        incID,
		ResourceID:        &r2.ID,
		TargetGeneration:  &gen1,
		Engine:            model.DBDiagEngineMySQL,
		TriggerSource:     model.ForensicsTriggerManual,
		CaptureStatus:     model.ForensicsStatusSucceeded,
		CapturedAt:        now.Add(60 * time.Second),
		IsClone:           true,
		SourceCapturedAt:  &now,
		CaptureDurationMs: 5,
		SummaryHeadline:   "Cloned headline",
		Snapshot:          model.ForensicsSnapshotPayload{OverviewStatus: "warning", CooldownReused: true},
	})
	if err != nil || !cloneSnap.IsClone {
		t.Fatalf("persist clone forensics snapshot: %+v err=%v", cloneSnap, err)
	}
	if reusedAfterOrigExp, err := forensicsRepo.FindRecentReusableSnapshot(context.Background(), r2.ID, gen1, now.Add(10*time.Second)); err != nil || reusedAfterOrigExp != nil {
		t.Fatalf("clone at +60s must NOT be eligible once original at t=0 expired, got %+v err=%v", reusedAfterOrigExp, err)
	}
	// Verify forensics_captured timeline row stored neutral zero-telemetry message & metadata!
	var tlMsg, tlMeta string
	if err := db.QueryRow(`SELECT message, CAST(metadata_json AS CHAR) FROM incident_timeline_events WHERE incident_id = ? AND event_type = 'forensics_captured' ORDER BY id ASC LIMIT 1`, incID).Scan(&tlMsg, &tlMeta); err != nil {
		t.Fatalf("query neutral forensics timeline: %v", err)
	}
	if tlMsg != "Database forensics snapshot captured" || strings.Contains(tlMeta, "billing.invoices") || strings.Contains(tlMeta, "mysql") || strings.Contains(tlMeta, "table_write_storm") {
		t.Fatalf("forensics_captured timeline leaked telemetry: msg=%q meta=%s", tlMsg, tlMeta)
	}
	// Verify atomic claim acquisition, contention rejection, expired takeover,
	// rebind stale-generation rejection (P1 #3), and token-checked release!
	if acq, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, gen1, "tok-a", now, 5*time.Second); err != nil || !acq {
		t.Fatalf("acquire claim tok-a: acq=%v err=%v", acq, err)
	}
	if acq2, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, gen1, "tok-b", now.Add(1*time.Second), 5*time.Second); err != nil || acq2 {
		t.Fatalf("contending claim tok-b must be rejected: acq=%v err=%v", acq2, err)
	}
	if acqTakeover, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, gen1, "tok-b", now.Add(6*time.Second), 5*time.Second); err != nil || !acqTakeover {
		t.Fatalf("expired claim takeover must succeed: acq=%v err=%v", acqTakeover, err)
	}
	// Rebind r2 to generation 2: B acquires gen 2 -> stale A (gen 1) MUST be rejected without displacing B's lease -> C (gen 2) sees B's active lease!
	if _, err := db.Exec(`UPDATE db_diagnostic_targets SET target_generation = 2 WHERE resource_id = ?`, r2.ID); err != nil {
		t.Fatalf("rebind r2 target_generation to 2: %v", err)
	}
	if acqB, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, 2, "tok-b-gen2", now.Add(7*time.Second), 10*time.Second); err != nil || !acqB {
		t.Fatalf("gen-2 caller B must acquire claim: acq=%v err=%v", acqB, err)
	}
	if acqStaleA, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, gen1, "tok-a-stale", now.Add(8*time.Second), 10*time.Second); err != nil || acqStaleA {
		t.Fatalf("stale gen-1 caller A must be rejected after rebind to gen 2: acq=%v err=%v", acqStaleA, err)
	}
	// Wrong-token release by A must leave B's lease untouched!
	if err := forensicsRepo.ReleaseForensicsCaptureClaim(context.Background(), r2.ID, "tok-a-stale"); err != nil {
		t.Fatalf("wrong-token release: %v", err)
	}
	if acqC, err := forensicsRepo.AcquireForensicsCaptureClaim(context.Background(), r2.ID, 2, "tok-c-gen2", now.Add(9*time.Second), 10*time.Second); err != nil || acqC {
		t.Fatalf("gen-2 caller C must see B's active lease untouched: acq=%v err=%v", acqC, err)
	}
	if err := forensicsRepo.ReleaseForensicsCaptureClaim(context.Background(), r2.ID, "tok-b-gen2"); err != nil {
		t.Fatalf("release claim tok-b-gen2: %v", err)
	}
	if _, err := db.Exec(`UPDATE db_diagnostic_targets SET target_generation = 1 WHERE resource_id = ?`, r2.ID); err != nil {
		t.Fatalf("restore r2 target_generation to 1: %v", err)
	}

	// Verify db_table_workload_status persistence, monotonic timestamp guard (P1 #14), & Down guard!
	if err := wlRepo.UpsertTableWorkloadStatus(context.Background(), model.DBTableWorkloadStatus{
		ResourceID:       r2.ID,
		TargetGeneration: gen1,
		Engine:           model.DBDiagEngineMySQL,
		CapabilityStatus: model.DBWorkloadCapPermissionDenied,
		CapabilityReason: "SELECT denied",
		LastCollectedAt:  now,
	}); err != nil {
		t.Fatalf("UpsertTableWorkloadStatus: %v", err)
	}
	// Older collection finishing late MUST NOT overwrite newer permission_denied status!
	if err := wlRepo.UpsertTableWorkloadStatus(context.Background(), model.DBTableWorkloadStatus{
		ResourceID:       r2.ID,
		TargetGeneration: gen1,
		Engine:           model.DBDiagEngineMySQL,
		CapabilityStatus: model.DBWorkloadCapAvailable,
		CapabilityReason: "",
		LastCollectedAt:  now.Add(-2 * time.Minute),
	}); err != nil {
		t.Fatalf("stale UpsertTableWorkloadStatus: %v", err)
	}
	gotSt, err := wlRepo.GetTableWorkloadStatus(context.Background(), r2.ID, gen1)
	if err != nil || gotSt == nil || gotSt.CapabilityStatus != model.DBWorkloadCapPermissionDenied || gotSt.CapabilityReason != "SELECT denied" {
		t.Fatalf("monotonic guard failed: older status overwrote newer permission_denied: %+v err=%v", gotSt, err)
	}

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err == nil || !strings.Contains(err.Error(), "incident_forensics_snapshots") {
		t.Fatalf("expected guard_v121_down refusal on incident_forensics_snapshots, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM incident_forensics_snapshots`); err != nil {
		t.Fatalf("delete forensics snapshots: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err == nil || !strings.Contains(err.Error(), "db_table_workload_snapshots") {
		t.Fatalf("expected guard_v121_down refusal on db_table_workload_snapshots, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM db_table_workload_snapshots`); err != nil {
		t.Fatalf("delete workload snapshots: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err == nil || !strings.Contains(err.Error(), "db_table_workload_status") {
		t.Fatalf("expected guard_v121_down refusal on db_table_workload_status, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM db_table_workload_status`); err != nil {
		t.Fatalf("delete workload status: %v", err)
	}
	if err := goose.DownTo(db, ".", 72); err != nil {
		t.Fatalf("clean DownTo(72): %v", err)
	}
	if err := goose.UpTo(db, ".", 73); err != nil {
		t.Fatalf("clean re-up UpTo(73): %v", err)
	}
}

func TestV1210_LiveMySQLAndPGWorkloadAndForensicsE2E(t *testing.T) {
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1210_live_it")
	adminDB := setupTestDB(t)

	// 1. Provision real MySQL 8.0 target schema with UPDATE ... JOIN workload and least-privilege ro user.
	const (
		targetSchema    = "ch_v1210_wl_target"
		roUser          = "ch_v1210_diag_ro"
		roPass          = "diag-ro-secret-v1210"
		sentinelLiteral = "SUPER_SECRET_PII_CUSTOMER_99123@example.com"
	)
	dropDatabase(t, adminDB, targetSchema)
	createDatabase(t, adminDB, targetSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, targetSchema) })

	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.customers (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			email VARCHAR(191) NOT NULL,
			tier VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY,
			customer_id BIGINT UNSIGNED NOT NULL,
			status VARCHAR(32) NOT NULL,
			amount_cents BIGINT NOT NULL
		) ENGINE=InnoDB
	`, targetSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.customers (id, email, tier) VALUES (1, '%s', 'enterprise'), (2, 'bob@example.com', 'pro')
	`, targetSchema, sentinelLiteral))
	mustExec(t, adminDB, fmt.Sprintf(`
		INSERT INTO %s.orders (customer_id, status, amount_cents) VALUES (1, 'pending', 1000), (1, 'pending', 2000), (2, 'pending', 3000)
	`, targetSchema))

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse mysql test dsn: %v", err)
	}
	workloadCfg := *dsnCfg
	workloadCfg.DBName = targetSchema
	workloadDB, err := sql.Open("mysql", workloadCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open workload db: %v", err)
	}
	t.Cleanup(func() { _ = workloadDB.Close() })

	mustExec(t, adminDB, `TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)
	for i := range 6 {
		if _, err := workloadDB.Exec(fmt.Sprintf(
			`UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = 'paid', o.amount_cents = o.amount_cents + %d WHERE c.email = '%s'`,
			i+1, sentinelLiteral,
		)); err != nil {
			t.Fatalf("run mysql UPDATE JOIN workload: %v", err)
		}
	}

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT PROCESS, REPLICATION CLIENT ON *.* TO '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON performance_schema.* TO '%s'@'%%'`, roUser))
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split mysql addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)
	roCfg := *dsnCfg
	roCfg.User = roUser
	roCfg.Passwd = roPass
	roCfg.DBName = ""
	roCfg.MultiStatements = false
	mysqlRODSN := roCfg.FormatDSN()

	// 2. Spin up real disposable PostgreSQL 16 Testcontainer (with pg_stat_statements) for live PG table workload + forensics.
	pgStartCtx, pgStartCancel := context.WithTimeout(ctx, 2*time.Minute)
	defer pgStartCancel()
	pgContainer, err := pgc.Run(pgStartCtx, "postgres:16-alpine",
		pgc.WithDatabase("workloadpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_v1210_secret"),
		testcontainers.WithCmd("postgres", "-c", "shared_preload_libraries=pg_stat_statements"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer stopCancel()
		_ = pgContainer.Terminate(stopCtx)
	})
	pgHost, err := pgContainer.Host(pgStartCtx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	pgMappedPort, err := pgContainer.MappedPort(pgStartCtx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMappedPort.Port())
	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_v1210_secret@%s:%d/workloadpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}

	for _, stmt := range []string{
		`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`,
		`CREATE ROLE ch_diag_ro LOGIN PASSWORD 'ch_diag_ro_v1210' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_monitor TO ch_diag_ro`,
		`CREATE TABLE public.pg_customers (id BIGSERIAL PRIMARY KEY, tier TEXT NOT NULL)`,
		`CREATE TABLE public.pg_orders (id BIGSERIAL PRIMARY KEY, customer_id BIGINT NOT NULL, status TEXT NOT NULL, amount INT NOT NULL)`,
		`INSERT INTO public.pg_customers (tier) VALUES ('enterprise'), ('pro')`,
		`INSERT INTO public.pg_orders (customer_id, status, amount) SELECT 1 + (g % 2), 'pending', g FROM generate_series(1, 200) AS g`,
		`UPDATE public.pg_orders o SET status = 'paid' FROM public.pg_customers c WHERE o.customer_id = c.id AND c.tier = 'enterprise'`,
		`DELETE FROM public.pg_orders WHERE id > 180`,
		`ANALYZE public.pg_orders`,
		`SELECT pg_stat_force_next_flush()`,
	} {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}
	_ = pgAdminConn.Close(ctx)
	pgRODSN := fmt.Sprintf("postgres://ch_diag_ro:ch_diag_ro_v1210@%s:%d/workloadpg?sslmode=disable", pgHost, pgPort)

	// 3. Boot ControlHub API router via serverboot.Build (real workers + real MySQL metadata DB).
	adminEmail := "v1210-live-admin@example.com"
	editorEmail := "v1210-live-scoped-editor@example.com"
	viewerEmail := "v1210-live-viewer@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	scopedEditorID := insertAuthzTestUser(t, db, editorEmail, "editor")
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("find nonprod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}
	// Put scoped editor in a team scoped ONLY to stagingEnvID so wholeInstanceRedacted triggers.
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedEditorID); err != nil {
		t.Fatalf("set scoped editor: %v", err)
	}
	teamExec, err := db.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v1210-scoped', 'V1210 Scoped', '', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("create team: %v", err)
	}
	teamID, _ := teamExec.LastInsertId()
	if _, err := db.Exec(`INSERT INTO team_members (team_id, user_id, role, created_at) VALUES (?, ?, 'member', UTC_TIMESTAMP(6))`, teamID, scopedEditorID); err != nil {
		t.Fatalf("add team member: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, stagingEnvID); err != nil {
		t.Fatalf("add team scope: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1210-live-mysql", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create mysql resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", dsnHost, dsnPort, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1210-live-pg16", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	scopedEditorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// Mint personal ops:read machine token for admin.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", adminToken, map[string]any{
		"name": "v1210-personal-ops", "scopes": []string{"ops:read"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create personal ops:read token = %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpIssue model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpIssue); err != nil || mpIssue.Secret == "" {
		t.Fatalf("decode personal token: %v", err)
	}
	personalOpsToken := mpIssue.Secret

	// Register MySQL + PG diagnostic_ro credentials and targets.
	bindTarget := func(name, engine, dsn string, resID uint64) {
		t.Helper()
		credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
			"name": name, "engine": engine, "credentialKind": "diagnostic_ro", "dsn": dsn,
		})
		if credRec.Code != http.StatusCreated {
			t.Fatalf("create %s diag cred = %d %s", engine, credRec.Code, credRec.Body.String())
		}
		var cred model.DBDiagCredential
		_ = json.Unmarshal(credRec.Body.Bytes(), &cred)
		bindRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, map[string]any{
			"resourceId": resID, "engine": engine, "diagCredentialId": cred.ID, "enabled": true,
		})
		if bindRec.Code != http.StatusCreated {
			t.Fatalf("bind %s diag target = %d %s", engine, bindRec.Code, bindRec.Body.String())
		}
	}
	bindTarget("v1210-mysql-ro", "mysql", mysqlRODSN, mysqlRes.ID)
	bindTarget("v1210-pg-ro", "postgresql", pgRODSN, pgRes.ID)

	// Reset both performance_schema summary tables right before the live workload
	// burst so tables from earlier integration tests on the shared MySQL container
	// never evict targetSchema.customers from the top-50 table I/O sample.
	mustExec(t, adminDB, `TRUNCATE TABLE performance_schema.table_io_waits_summary_by_table`)
	mustExec(t, adminDB, `TRUNCATE TABLE performance_schema.events_statements_summary_by_digest`)
	for i := range 6 {
		if _, err := workloadDB.Exec(fmt.Sprintf(
			`UPDATE orders o JOIN customers c ON o.customer_id = c.id SET o.status = 'paid', o.amount_cents = o.amount_cents + %d WHERE c.email = '%s'`,
			i+1, sentinelLiteral,
		)); err != nil {
			t.Fatalf("run mysql UPDATE JOIN workload before refresh: %v", err)
		}
	}

	// 4. Live MySQL Table Workload collection via refresh=true (baseline), then verify AST write-target attribution,
	// zero literal leakage, table filter, personal ops:read persisted-only read, and scoped redaction.
	wl1Rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true&limit=50", mysqlRes.ID), adminToken, nil)
	if wl1Rec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload #1 = %d %s", wl1Rec.Code, wl1Rec.Body.String())
	}
	if strings.Contains(wl1Rec.Body.String(), sentinelLiteral) {
		t.Fatal("GET /databases/{id}/workload leaked raw SQL literal!")
	}
	var wl1 model.DBWorkloadAttributionResponse
	if err := json.Unmarshal(wl1Rec.Body.Bytes(), &wl1); err != nil {
		t.Fatalf("decode mysql workload #1: %v", err)
	}
	if wl1.CapabilityStatus != model.DBWorkloadCapAvailable || wl1.SampleCount < 1 {
		t.Fatalf("unexpected mysql workload #1: cap=%q samples=%d", wl1.CapabilityStatus, wl1.SampleCount)
	}
	// Verify AST write-target attribution on orders and zero write-digest leakage onto joined table customers.
	// Query with table filter to isolate targetSchema cleanly from shared-container metadata tables.
	ordersRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&table=%s.orders", mysqlRes.ID, targetSchema), adminToken, nil)
	if ordersRec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload table=orders = %d %s", ordersRec.Code, ordersRec.Body.String())
	}
	var ordersResp model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(ordersRec.Body.Bytes(), &ordersResp)
	var foundOrders, foundCustomers bool
	for _, tbl := range ordersResp.Tables {
		if tbl.DatabaseName == targetSchema && tbl.TableName == "orders" {
			foundOrders = true
			if len(tbl.TopDigests) == 0 {
				t.Fatalf("expected AST-attributed write digest on %s.orders, got 0", targetSchema)
			}
			var sawConfirmedJoin bool
			for _, d := range tbl.TopDigests {
				if d.WriteTargetConfirmed && d.OpType == model.DBWorkloadOpUpdate {
					for _, ro := range d.ReadOnlyJoinedTables {
						if ro == targetSchema+".customers" {
							sawConfirmedJoin = true
						}
					}
				}
			}
			if !sawConfirmedJoin {
				t.Fatalf("expected UPDATE digest on orders with readOnlyJoinedTables=[%s.customers], got %+v", targetSchema, tbl.TopDigests)
			}
		}
	}
	custRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&table=%s.customers", mysqlRes.ID, targetSchema), adminToken, nil)
	if custRec.Code != http.StatusOK {
		t.Fatalf("GET mysql workload table=customers = %d %s", custRec.Code, custRec.Body.String())
	}
	var custResp model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(custRec.Body.Bytes(), &custResp)
	for _, tbl := range custResp.Tables {
		if tbl.DatabaseName == targetSchema && tbl.TableName == "customers" {
			foundCustomers = true
			for _, d := range tbl.TopDigests {
				if d.OpType == model.DBWorkloadOpUpdate {
					t.Fatalf("read-only joined table customers must not receive UPDATE digest: %+v", d)
				}
			}
		}
	}
	if !foundOrders || !foundCustomers {
		t.Fatalf("expected both %s.orders and %s.customers in live MySQL workload response (foundOrders=%v foundCustomers=%v)", targetSchema, targetSchema, foundOrders, foundCustomers)
	}
	// Verify zero literal leakage in persisted db_table_workload_snapshots.
	var wlLeak int
	if err := db.QueryRow(`SELECT COUNT(*) FROM db_table_workload_snapshots WHERE CAST(top_digests_json AS CHAR) LIKE ?`, "%"+sentinelLiteral+"%").Scan(&wlLeak); err != nil {
		t.Fatalf("check workload literal leak: %v", err)
	}
	if wlLeak != 0 {
		t.Fatalf("found %d persisted workload rows containing raw literal!", wlLeak)
	}

	// Personal ops:read token reads persisted workload (ignores refresh=true cleanly).
	pReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true", mysqlRes.ID), nil)
	pReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	pRec := httptest.NewRecorder()
	router.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("personal ops:read workload status = %d %s", pRec.Code, pRec.Body.String())
	}

	// Scoped editor sees wholeInstanceRedacted=true with empty topDigests.
	scWlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h", mysqlRes.ID), scopedEditorToken, nil)
	if scWlRec.Code != http.StatusOK {
		t.Fatalf("scoped editor workload = %d %s", scWlRec.Code, scWlRec.Body.String())
	}
	var scWl model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(scWlRec.Body.Bytes(), &scWl)
	if !scWl.WholeInstanceRedacted {
		t.Fatalf("expected wholeInstanceRedacted=true for scoped editor")
	}
	for _, tbl := range scWl.Tables {
		if len(tbl.TopDigests) != 0 {
			t.Fatalf("scoped editor must not see topDigests on %s: %+v", tbl.TableKey, tbl.TopDigests)
		}
	}

	// 5. Live PostgreSQL Table Workload collection via refresh=true.
	pgWlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/workload?window=1h&refresh=true", pgRes.ID), adminToken, nil)
	if pgWlRec.Code != http.StatusOK {
		t.Fatalf("GET pg workload = %d %s", pgWlRec.Code, pgWlRec.Body.String())
	}
	var pgWl model.DBWorkloadAttributionResponse
	_ = json.Unmarshal(pgWlRec.Body.Bytes(), &pgWl)
	if pgWl.Engine != model.DBDiagEnginePostgreSQL || pgWl.SampleCount < 1 {
		t.Fatalf("unexpected pg workload response: engine=%q cap=%q samples=%d", pgWl.Engine, pgWl.CapabilityStatus, pgWl.SampleCount)
	}
	var sawPGOrders bool
	for _, tbl := range pgWl.Tables {
		if tbl.DatabaseName == "public" && tbl.TableName == "pg_orders" {
			sawPGOrders = true
		}
	}
	if !sawPGOrders {
		t.Fatalf("expected public.pg_orders in live PG workload tables, got %+v", pgWl.Tables)
	}

	// 6. Alert Auto-Forensics E2E: create AlertIntegration -> ingest alert correlated to mysqlRes -> wait for async capture -> inspect GET + cooldown POST capture.
	aiRec := doWave2JSON(t, router, http.MethodPost, "/admin/alert-integrations", adminToken, map[string]any{
		"name":                 "v1210-auto-forensics-hook",
		"provider":             "alertmanager",
		"hmacEnabled":          true,
		"isActive":             true,
		"defaultEnvironmentId": stagingEnvID,
	})
	if aiRec.Code != http.StatusCreated {
		t.Fatalf("create alert integration = %d %s", aiRec.Code, aiRec.Body.String())
	}
	var aiCreated model.AlertIntegrationWithSecret
	_ = json.Unmarshal(aiRec.Body.Bytes(), &aiCreated)

	alertPayload, _ := json.Marshal(map[string]any{
		"alerts": []map[string]any{{
			"status":      "firing",
			"fingerprint": "v1210-mysql-write-storm-fp-1",
			"labels": map[string]string{
				"alertname": "MySQLWriteStorm",
				"severity":  "critical",
				"resource":  mysqlRes.Name,
			},
			"annotations": map[string]string{
				"summary": "Write surge detected on v1210-live-mysql",
			},
		}},
	})
	ts, sig := signAlertBody(aiCreated.Secret, time.Now().Unix(), alertPayload)
	ingRec := doAlertWebhookPost(t, router, aiCreated.Integration.IntakePath, aiCreated.Secret, ts, sig, "", "10.0.0.9:4321", alertPayload)
	if ingRec.Code != http.StatusOK {
		t.Fatalf("alert ingest = %d %s", ingRec.Code, ingRec.Body.String())
	}

	// Resolve created incident ID and wait up to 8s for async post-TX auto-forensics snapshot to land.
	var mysqlIncID uint64
	if err := db.QueryRow(`SELECT id FROM incidents WHERE resource_id = ? ORDER BY id DESC LIMIT 1`, mysqlRes.ID).Scan(&mysqlIncID); err != nil {
		t.Fatalf("find auto-created incident for mysqlRes: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	var autoSnapCount int
	for time.Now().Before(deadline) {
		_ = db.QueryRow(`SELECT COUNT(*) FROM incident_forensics_snapshots WHERE incident_id = ?`, mysqlIncID).Scan(&autoSnapCount)
		if autoSnapCount > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if autoSnapCount == 0 {
		t.Fatalf("timed out waiting for async post-TX auto-forensics snapshot on incident %d", mysqlIncID)
	}

	// Confirm forensics_captured timeline event was appended.
	var tlCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events WHERE incident_id = ? AND event_type = 'forensics_captured'`, mysqlIncID).Scan(&tlCount); err != nil {
		t.Fatalf("query forensics_captured timeline: %v", err)
	}
	if tlCount == 0 {
		t.Fatalf("expected forensics_captured timeline event on incident %d", mysqlIncID)
	}

	// Admin GET /incidents/{id}/forensics -> full snapshot, canManualCapture=true, wholeInstanceRedacted=false.
	fAdminRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), adminToken, nil)
	if fAdminRec.Code != http.StatusOK {
		t.Fatalf("admin GET forensics = %d %s", fAdminRec.Code, fAdminRec.Body.String())
	}
	var fAdmin model.IncidentForensicsResponse
	_ = json.Unmarshal(fAdminRec.Body.Bytes(), &fAdmin)
	if fAdmin.Latest == nil || fAdmin.Latest.TriggerSource != model.ForensicsTriggerAlertCreated || fAdmin.WholeInstanceRedacted || !fAdmin.CanManualCapture {
		t.Fatalf("unexpected admin forensics response: %+v", fAdmin)
	}

	// Personal ops:read token GET /incidents/{id}/forensics -> 200 OK with canManualCapture=false.
	fpReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), nil)
	fpReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	fpRec := httptest.NewRecorder()
	router.ServeHTTP(fpRec, fpReq)
	if fpRec.Code != http.StatusOK {
		t.Fatalf("personal ops:read forensics = %d %s", fpRec.Code, fpRec.Body.String())
	}
	var fPersonal model.IncidentForensicsResponse
	_ = json.Unmarshal(fpRec.Body.Bytes(), &fPersonal)
	if fPersonal.CanManualCapture || fPersonal.Latest == nil {
		t.Fatalf("unexpected personal ops:read forensics response: %+v", fPersonal)
	}

	// Scoped editor GET /incidents/{id}/forensics -> wholeInstanceRedacted=true with redacted session/blocker arrays.
	fScopedRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), scopedEditorToken, nil)
	if fScopedRec.Code != http.StatusOK {
		t.Fatalf("scoped editor GET forensics = %d %s", fScopedRec.Code, fScopedRec.Body.String())
	}
	var fScoped model.IncidentForensicsResponse
	_ = json.Unmarshal(fScopedRec.Body.Bytes(), &fScoped)
	if !fScoped.WholeInstanceRedacted || fScoped.Latest == nil || len(fScoped.Latest.Snapshot.SessionStates) != 0 || len(fScoped.Latest.Snapshot.RootBlockers) != 0 {
		t.Fatalf("scoped editor must receive wholeInstanceRedacted=true with redacted session/blocker details, got %+v", fScoped)
	}

	// POST /incidents/{id}/forensics/capture auth boundaries + 90s cooldown reuse (200).
	viewerCapRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), viewerToken, map[string]any{})
	if viewerCapRec.Code != http.StatusForbidden {
		t.Fatalf("viewer manual capture = %d, want 403", viewerCapRec.Code)
	}
	mpCapReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), strings.NewReader("{}"))
	mpCapReq.Header.Set("Authorization", "Bearer "+personalOpsToken)
	mpCapReq.Header.Set("Content-Type", "application/json")
	mpCapRec := httptest.NewRecorder()
	router.ServeHTTP(mpCapRec, mpCapReq)
	if mpCapRec.Code != http.StatusForbidden || !strings.Contains(mpCapRec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("machine token manual capture = %d %s, want 403 machine_scope_denied", mpCapRec.Code, mpCapRec.Body.String())
	}
	cooldownCapRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", mysqlIncID), adminToken, map[string]any{})
	if cooldownCapRec.Code != http.StatusOK {
		t.Fatalf("manual capture during 90s cooldown = %d %s, want 200", cooldownCapRec.Code, cooldownCapRec.Body.String())
	}
	var cooldownCap model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(cooldownCapRec.Body.Bytes(), &cooldownCap)
	if !cooldownCap.ReusedExisting || cooldownCap.CooldownRemainingSec <= 0 {
		t.Fatalf("expected reusedExisting=true & cooldownRemainingSec>0, got %+v", cooldownCap)
	}

	// 7. Manual forensics capture on a fresh PostgreSQL incident: first capture 201 Created, immediate repeat 200 OK (cooldown reused).
	pgIncRec := doWave2JSON(t, router, http.MethodPost, "/incidents", adminToken, map[string]any{
		"title":         "PG16 manual forensics verification",
		"summary":       "Verify live PG forensics capture & cooldown",
		"severity":      "p2",
		"resourceId":    pgRes.ID,
		"environmentId": stagingEnvID,
	})
	if pgIncRec.Code != http.StatusCreated {
		t.Fatalf("create pg incident = %d %s", pgIncRec.Code, pgIncRec.Body.String())
	}
	var pgInc struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(pgIncRec.Body.Bytes(), &pgInc)

	pgCap1Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", pgInc.ID), adminToken, map[string]any{})
	if pgCap1Rec.Code != http.StatusCreated {
		t.Fatalf("pg manual capture #1 = %d %s, want 201", pgCap1Rec.Code, pgCap1Rec.Body.String())
	}
	var pgCap1 model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(pgCap1Rec.Body.Bytes(), &pgCap1)
	if pgCap1.ReusedExisting || pgCap1.Snapshot.Engine != model.DBDiagEnginePostgreSQL ||
		(pgCap1.Snapshot.CaptureStatus != model.ForensicsStatusSucceeded && pgCap1.Snapshot.CaptureStatus != model.ForensicsStatusPartial) {
		t.Fatalf("unexpected pg manual capture #1: %+v", pgCap1)
	}

	pgCap2Rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/incidents/%d/forensics/capture", pgInc.ID), adminToken, map[string]any{})
	if pgCap2Rec.Code != http.StatusOK {
		t.Fatalf("pg manual capture #2 (cooldown) = %d %s, want 200", pgCap2Rec.Code, pgCap2Rec.Body.String())
	}
	var pgCap2 model.IncidentForensicsCaptureResponse
	_ = json.Unmarshal(pgCap2Rec.Body.Bytes(), &pgCap2)
	if !pgCap2.ReusedExisting {
		t.Fatalf("expected pg manual capture #2 reusedExisting=true, got %+v", pgCap2)
	}

	// 8. P1 #1 regression: Reassign mysqlRes to a different environment outside scopedEditor's live AccessScope.
	// Scoped editor still retains visibility of the original incident via denormalized scope_environment_id,
	// yet BOTH GET /incidents/{id} AND GET /incidents/{id}/forensics MUST hide all DB telemetry!
	var otherEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE id <> ? ORDER BY id ASC LIMIT 1`, stagingEnvID).Scan(&otherEnvID); err != nil {
		t.Fatalf("find second environment: %v", err)
	}
	if _, err := db.Exec(`UPDATE resources SET environment_id = ? WHERE id = ?`, otherEnvID, mysqlRes.ID); err != nil {
		t.Fatalf("reassign mysqlRes to other env: %v", err)
	}
	reassignedDetailRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d", mysqlIncID), scopedEditorToken, nil)
	if reassignedDetailRec.Code != http.StatusOK {
		t.Fatalf("scoped GET /incidents/%d after DB reassignment = %d %s", mysqlIncID, reassignedDetailRec.Code, reassignedDetailRec.Body.String())
	}
	var reassignedDetail model.IncidentDetail
	if err := json.Unmarshal(reassignedDetailRec.Body.Bytes(), &reassignedDetail); err != nil {
		t.Fatalf("decode incident detail: %v", err)
	}
	if reassignedDetail.Resource == nil || !reassignedDetail.Resource.Restricted {
		t.Fatalf("expected restricted resource stub after reassignment, got %+v", reassignedDetail.Resource)
	}
	for _, ev := range reassignedDetail.Timeline {
		if ev.EventType == model.IncidentTimelineForensicsCaptured {
			evRaw, _ := json.Marshal(ev)
			for _, leak := range []string{targetSchema, "mysql", "primaryRootCauseCode", "lock_blocking_chain", "write_storm"} {
				if strings.Contains(string(evRaw), leak) {
					t.Fatalf("GET /incidents/{id} timeline leaked %q after DB left scope: %s", leak, string(evRaw))
				}
			}
		}
	}
	reassignedForensicsRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/incidents/%d/forensics", mysqlIncID), scopedEditorToken, nil)
	if reassignedForensicsRec.Code != http.StatusOK {
		t.Fatalf("scoped GET /incidents/%d/forensics after reassignment = %d %s", mysqlIncID, reassignedForensicsRec.Code, reassignedForensicsRec.Body.String())
	}
	var reassignedForensics model.IncidentForensicsResponse
	_ = json.Unmarshal(reassignedForensicsRec.Body.Bytes(), &reassignedForensics)
	if !reassignedForensics.ResourceRestricted || reassignedForensics.Latest != nil || len(reassignedForensics.History) != 0 {
		t.Fatalf("GET /incidents/{id}/forensics must hide snapshot & history after DB left scope, got %+v", reassignedForensics)
	}
}

func TestV1210_DemoSeedSQL_24hDenseWindowAndMaintenanceMarkerHref(t *testing.T) {
	// Verifies:
	// 1. P1 #21 & P2 #23: The EXACT SQL block from deploy/demo/seed.sh executes cleanly against real MySQL 8.0
	//    (zero MySQL 1060 duplicate column errors) and reads back exact op_breakdown delta QPS & topDigests!
	// 2. P1 #13: A 24h window with >5,000 rows retains the spike in the final capture (never silently dropped!).
	// 3. FE P1 #10: Maintenance timeline markers emit href="/changes?tab=windows".
	ctx := context.Background()
	db := setupIsolatedV160DB(t, "ch_v1210_seed_it")
	adminID := insertAuthzTestUser(t, db, "v1210-seed-admin@example.com", "admin")

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(db)
	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "seed-shop-mysql", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create mysql resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", "10.0.0.50", 3306, "primary"); err != nil {
		t.Fatalf("upsert mysql profile: %v", err)
	}
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "seed-analytics-pg", ResourceType: "database_instance", EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create pg resource: %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", "10.0.0.51", 5432, "primary"); err != nil {
		t.Fatalf("upsert pg profile: %v", err)
	}

	credExec, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (
			name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
			version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES ('seed-ro', 'mysql', 'diagnostic_ro', '00112233445566778899aabbccddeeff', 'cv1.k1.stub', 'k1', 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, adminID)
	if err != nil {
		t.Fatalf("insert diag cred: %v", err)
	}
	credID, _ := credExec.LastInsertId()
	for _, item := range []struct {
		resID  uint64
		engine string
		host   string
		port   int
	}{
		{mysqlRes.ID, "mysql", "10.0.0.50", 3306},
		{pgRes.ID, "postgresql", "10.0.0.51", 5432},
	} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_targets (
				resource_id, target_generation, engine, bound_host, bound_port,
				diag_credential_id, thresholds_json, auto_incident_enabled, enabled, version,
				created_by_user_id, created_at, updated_at
			) VALUES (?, 1, ?, ?, ?, ?, JSON_OBJECT(), 0, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
		`, item.resID, item.engine, item.host, item.port, credID, adminID); err != nil {
			t.Fatalf("seed target %d: %v", item.resID, err)
		}
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	incExec, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, summary, severity, status, source, resource_id, scope_environment_id, triggered_at, created_at, updated_at)
		VALUES ('INC-SEED-001', 'Seed forensics test', '', 'p2', 'triggered', 'manual', ?, ?, ?, ?, ?)
	`, mysqlRes.ID, envID, now, now, now)
	if err != nil {
		t.Fatalf("seed incident: %v", err)
	}
	incIDInt, _ := incExec.LastInsertId()
	incID := uint64(incIDInt)

	// Extract and execute the EXACT v1.21.0 SQL block from deploy/demo/seed.sh!
	seedPath := filepath.Join("..", "..", "deploy", "demo", "seed.sh")
	seedRaw, err := os.ReadFile(seedPath)
	if err != nil {
		t.Fatalf("read deploy/demo/seed.sh: %v", err)
	}
	seedText := string(seedRaw)
	startMarker := "SET @mysql_gen := COALESCE"
	endMarker := "\nSQL\n"
	startIdx := strings.Index(seedText, startMarker)
	if startIdx < 0 {
		t.Fatalf("could not locate v1.21.0 SQL block in %s", seedPath)
	}
	relEnd := strings.Index(seedText[startIdx:], endMarker)
	if relEnd < 0 {
		t.Fatalf("could not locate end of v1.21.0 SQL block in %s", seedPath)
	}
	sqlBlock := seedText[startIdx : startIdx+relEnd]
	sqlBlock = strings.ReplaceAll(sqlBlock, "${RES_MYSQL_SHOP}", strconv.FormatUint(mysqlRes.ID, 10))
	sqlBlock = strings.ReplaceAll(sqlBlock, "${RES_PG_ANALYTICS}", strconv.FormatUint(pgRes.ID, 10))
	sqlBlock = strings.ReplaceAll(sqlBlock, "${MYSQL_INCIDENT_ID}", strconv.FormatUint(incID, 10))
	sqlBlock = strings.ReplaceAll(sqlBlock, `\$`, `$`)

	// Execute with a multiStatements-enabled handle against the isolated test DB.
	multiCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	multiCfg.DBName = "ch_v1210_seed_it"
	multiCfg.MultiStatements = true
	multiDB, err := sql.Open("mysql", multiCfg.FormatDSN())
	if err != nil {
		t.Fatalf("open multiStatements db: %v", err)
	}
	defer multiDB.Close()
	if _, err := multiDB.ExecContext(ctx, sqlBlock); err != nil {
		t.Fatalf("deploy/demo/seed.sh v1.21.0 SQL failed on MySQL 8.0: %v", err)
	}

	// Verify exact seeded op_breakdown_json delta values are read by DBDiagnosticsService!
	diagRepo := mysql.NewDBDiagnosticsRepository(db)
	diagSvc := service.NewDBDiagnosticsService(diagRepo, nil, nil, config.DBDiagnosticsConfig{}, nil).WithTableWorkloadRepo(diagRepo)
	admin := service.AuthenticatedUser{ID: adminID, Role: "admin", AccessMode: model.AccessModeGlobal, AccessScope: model.UnrestrictedAccessScope()}
	wlResp, err := diagSvc.GetWorkloadAttribution(ctx, &admin, mysqlRes.ID, model.DBWorkloadQuery{Window: "1h", Op: "update"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution on seeded MySQL rows: %v", err)
	}
	var ordersTbl *model.DBWorkloadTableSummary
	for i := range wlResp.Tables {
		if wlResp.Tables[i].TableKey == "shop_demo.orders" {
			ordersTbl = &wlResp.Tables[i]
			break
		}
	}
	if ordersTbl == nil {
		t.Fatalf("missing shop_demo.orders in seeded response: %+v", wlResp.Tables)
	}
	// Seeded update statements = 1100 + 7200 + 11900 = 20200 over 2700s => 7.48 QPS (exact op_breakdown delta, NOT fallback!).
	if ordersTbl.RowsAffected != 67800 || ordersTbl.QPS != 7.48 || len(ordersTbl.TopDigests) != 1 || ordersTbl.TopDigests[0].StmtCount != 20200 {
		t.Fatalf("seeded op_breakdown/topDigests not read accurately: %+v", ordersTbl)
	}

	// Verify maintenance governance window marker emits href="/changes?tab=windows" (FE P1 #10)!
	if _, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, resource_id, scope_environment_id,
			starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('maintenance_window', 'DB Maintenance', 'Routine patch', ?, ?, ?, ?, ?, ?, ?)
	`, mysqlRes.ID, envID, now.Add(-15*time.Minute), now.Add(15*time.Minute), adminID, now, now); err != nil {
		t.Fatalf("seed governance_window: %v", err)
	}
	markers, err := diagRepo.ListScopedWorkloadTimelineMarkers(ctx, mysqlRes.ID, now.Add(-time.Hour), now, 50)
	if err != nil {
		t.Fatalf("ListScopedWorkloadTimelineMarkers: %v", err)
	}
	var foundMaint bool
	for _, m := range markers {
		if m.Kind == model.DBWorkloadMarkerMaintenance {
			foundMaint = true
			if m.Href != "/changes?tab=windows" {
				t.Fatalf("maintenance marker href = %q, want /changes?tab=windows", m.Href)
			}
		}
	}
	if !foundMaint {
		t.Fatalf("expected maintenance timeline marker in %+v", markers)
	}

	// P1 #13: Insert 5,200 rows across 24h for pgRes with a huge spike in the FINAL capture,
	// proving 24h reads NEVER drop the newest capture!
	if _, err := db.Exec(`DELETE FROM db_table_workload_snapshots WHERE resource_id = ?`, pgRes.ID); err != nil {
		t.Fatalf("clear pgRes snapshots: %v", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin bulk insert tx: %v", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO db_table_workload_snapshots (
			resource_id, target_generation, engine, captured_at, interval_sec,
			database_name, table_name, attribution_source,
			cum_update_rows, delta_update_rows, dominant_op, counter_reset_detected
		) VALUES (?, 1, 'postgresql', ?, 300, 'public', ?, 'table_io', ?, ?, 'update', 0)
	`)
	if err != nil {
		t.Fatalf("prepare bulk insert: %v", err)
	}
	base24h := now.Add(-23 * time.Hour)
	for capIdx := range 260 { // 260 captures x 20 tables = 5,200 rows (> old 5,000 cap!)
		ts := base24h.Add(time.Duration(capIdx) * 5 * time.Minute)
		for tblIdx := range 20 {
			tblName := fmt.Sprintf("tbl_%02d", tblIdx)
			delta := uint64(10)
			if capIdx == 259 && tblIdx == 0 {
				delta = 999999 // Massive spike in the VERY LAST capture!
			}
			if _, err := stmt.ExecContext(ctx, pgRes.ID, ts, tblName, uint64(capIdx+1)*delta, delta); err != nil {
				t.Fatalf("exec bulk insert (%d,%d): %v", capIdx, tblIdx, err)
			}
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit bulk insert: %v", err)
	}

	denseResp, err := diagSvc.GetWorkloadAttribution(ctx, &admin, pgRes.ID, model.DBWorkloadQuery{Window: "24h", Op: "write", Metric: "rows_affected"})
	if err != nil {
		t.Fatalf("GetWorkloadAttribution 24h dense window: %v", err)
	}
	if denseResp.Truncated || denseResp.SampleCount != 260 {
		t.Fatalf("expected all 260 captures retained without truncation, got sampleCount=%d truncated=%v", denseResp.SampleCount, denseResp.Truncated)
	}
	if len(denseResp.Tables) == 0 || denseResp.Tables[0].TableKey != "public.tbl_00" || denseResp.Tables[0].RowsAffected < 999999 {
		t.Fatalf("final-capture spike in 5,200-row 24h window was dropped! top tables=%+v", denseResp.Tables)
	}
}
