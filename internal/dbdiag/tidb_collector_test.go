package dbdiag

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestTiDBSemverFlavorMismatchAndConfigDetection(t *testing.T) {
	maj, min, pat, ok := ParseTiDBSemver("8.0.11-TiDB-v7.5.4")
	if !ok || maj != 7 || min != 5 || pat != 4 {
		t.Fatalf("ParseTiDBSemver(7.5.4) = (%d,%d,%d,%v), want (7,5,4,true)", maj, min, pat, ok)
	}
	maj, min, pat, ok = ParseTiDBSemver("8.0.11-TiDB-v8.5.0-alpha")
	if !ok || maj != 8 || min != 5 || pat != 0 {
		t.Fatalf("ParseTiDBSemver(8.5.0) = (%d,%d,%d,%v), want (8,5,0,true)", maj, min, pat, ok)
	}
	info := ClassifyMySQLFlavor("8.0.11-TiDB-v8.5.1", "TiDB Server (Apache License 2.0) Community Edition", false)
	if info.Flavor != model.DBDiagFlavorTiDB || info.Major != 8 || info.Minor != 5 || info.Patch != 1 {
		t.Fatalf("ClassifyMySQLFlavor(TiDB) = %+v, want tidb 8.5.1", info)
	}

	// Non-TiDB server MUST return ErrUnsupportedEngine on both ProbeCredential and CollectOverview (P1-14)!
	for _, method := range []string{"probe", "overview"} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		mock.ExpectQuery(`SELECT @@version, @@version_comment`).
			WillReturnRows(sqlmock.NewRows([]string{"v", "vc"}).AddRow("8.0.40", "MySQL Community Server - GPL"))
		mock.ExpectQuery(`SHOW STATUS LIKE 'wsrep_on'`).
			WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))

		col := &TiDBCollector{
			openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
			now:    time.Now,
		}
		if method == "probe" {
			_, pErr := col.ProbeCredential(context.Background(), "u:p@tcp(10.0.0.1:4000)/", model.DBDiagCredKindDiagnosticRO, DSNPolicy{})
			if !errors.Is(pErr, ErrUnsupportedEngine) {
				t.Fatalf("ProbeCredential on MySQL server = %v, want ErrUnsupportedEngine", pErr)
			}
		} else {
			_, oErr := col.CollectOverview(context.Background(), "u:p@tcp(10.0.0.1:4000)/", DSNPolicy{}, TargetPin{Host: "10.0.0.1", Port: 4000}, model.DefaultDBDiagThresholds(), CollectOptions{})
			if !errors.Is(oErr, ErrUnsupportedEngine) {
				t.Fatalf("CollectOverview on MySQL server = %v, want ErrUnsupportedEngine", oErr)
			}
		}
		_ = db.Close()
	}

	// InspectTiDBConfig parses @@tidb_config JSON (enable-global-kill + advertise-address:port).
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT @@tidb_config`).
		WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"host":"0.0.0.0","advertise-address":"10.0.0.11","port":4000,"enable-global-kill":true}`))
	cfgInfo, err := InspectTiDBConfig(context.Background(), db)
	if err != nil || cfgInfo.GlobalKill == nil || !*cfgInfo.GlobalKill || cfgInfo.LocalInstance != "10.0.0.11:4000" {
		t.Fatalf("InspectTiDBConfig = (%+v, %v), want globalKill=true local=10.0.0.11:4000", cfgInfo, err)
	}
}

func TestBuildTiDBLockSummary_PreservesInstanceIDWithDuplicateLocalIDs(t *testing.T) {
	// Two TiDB nodes with enable-global-kill=false can both have local session ID 42!
	ageA := uint64(30)
	ageB := uint64(15)
	procs := []tidbProcessRow{
		{sessionID: 42, dbUser: "app_a", command: "Query", timeSec: 30, instance: "10.0.0.1:4000"},
		{sessionID: 42, dbUser: "app_b", command: "Query", timeSec: 15, instance: "10.0.0.2:4000"},
	}
	trxs := []tidbTrxRow{
		{trxID: 1001, sessionID: 42, instance: "10.0.0.1:4000", trxAgeSec: &ageA},
		{trxID: 1002, sessionID: 42, instance: "10.0.0.2:4000", trxAgeSec: &ageB},
	}
	waits := []tidbLockWaitRow{
		{trxID: 1002, holdingTrxID: 1001},
	}

	summary := BuildTiDBLockSummary(procs, trxs, waits)
	if len(summary.Sessions) != 2 {
		t.Fatalf("expected 2 distinct sessions across two nodes with duplicate ID 42, got %d (%+v)", len(summary.Sessions), summary.Sessions)
	}
	if summary.BlockedSessions == nil || *summary.BlockedSessions != 1 || summary.RootBlockerCount == nil || *summary.RootBlockerCount != 1 {
		t.Fatalf("unexpected counts for cross-node colliding IDs: blocked=%v roots=%v", summary.BlockedSessions, summary.RootBlockerCount)
	}
	if !summary.Sessions[0].IsRootBlocker || summary.Sessions[0].Instance == nil || *summary.Sessions[0].Instance != "10.0.0.1:4000" {
		t.Fatalf("expected node 10.0.0.1:4000 to be root blocker, got %+v", summary.Sessions[0])
	}
	if summary.Sessions[1].IsRootBlocker || summary.Sessions[1].Instance == nil || *summary.Sessions[1].Instance != "10.0.0.2:4000" || summary.Sessions[1].BlockingSessionID == nil {
		t.Fatalf("expected node 10.0.0.2:4000 to be waiter, got %+v", summary.Sessions[1])
	}
}

func TestCollectTiDBDeadlocks_RealColumnsGroupedBoundedEvents(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	occur1 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	mock.ExpectQuery(`SELECT DEADLOCK_ID, OCCUR_TIME,\s+COALESCE\(CAST\(TRY_LOCK_TRX_ID AS CHAR\), ''\),\s+COALESCE\(CAST\(TRX_HOLDING_LOCK AS CHAR\), ''\),\s+COALESCE\(CURRENT_SQL_DIGEST, ''\),\s+COALESCE\(INSTANCE, ''\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_DEADLOCKS`).
		WillReturnRows(sqlmock.NewRows([]string{
			"DEADLOCK_ID", "OCCUR_TIME", "TRY_LOCK_TRX_ID", "TRX_HOLDING_LOCK", "CURRENT_SQL_DIGEST", "INSTANCE",
		}).
			AddRow(uint64(77), occur1, "450001", "450002", "abcd1234", "tidb-0:4000").
			AddRow(uint64(77), occur1, "450002", "450001", "efgh5678", "tidb-0:4000").
			AddRow(uint64(76), "2026-12-13 09:55:00", "440001", "440002", "9999aaaa", "tidb-1:4000"))

	res, err := CollectTiDBDeadlocks(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBDeadlocks: %v", err)
	}
	if res.Status != model.DBDiagCapAvailable || res.ObservationMode != model.DBDiagDeadlockModeBoundedEvents {
		t.Fatalf("unexpected deadlock summary: %+v", res)
	}
	if res.TotalCount != nil || res.Delta != nil {
		t.Fatalf("bounded TiDB deadlocks must NEVER fabricate cumulative TotalCount/Delta: total=%v delta=%v", res.TotalCount, res.Delta)
	}
	if len(res.ObservedEvents) != 2 || res.ObservedEvents[0].EdgeCount != 2 {
		t.Fatalf("unexpected grouped events: %+v", res.ObservedEvents)
	}
	// Verify UTC string timestamp parsed without local offset drift (P1-14).
	wantOccur2 := time.Date(2026, 12, 13, 9, 55, 0, 0, time.UTC)
	if !res.ObservedEvents[1].OccurTime.Equal(wantOccur2) {
		t.Fatalf("occur2 = %v, want UTC %v", res.ObservedEvents[1].OccurTime, wantOccur2)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestCollectTiDBSlowDigests_ClusterFallbackAndDDLJobsUTCAndNoQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY`).
		WillReturnError(&mysqldriver.MySQLError{Number: 1109, Message: "Unknown table 'CLUSTER_STATEMENTS_SUMMARY'"})
	mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.STATEMENTS_SUMMARY`).
		WillReturnRows(sqlmock.NewRows([]string{
			"SCHEMA_NAME", "DIGEST", "DIGEST_TEXT", "EXEC_COUNT", "SUM_LATENCY", "AVG_LATENCY", "MAX_LATENCY", "SUM_COP_TASK_NUM", "AVG_PROCESSED_KEYS",
		}).AddRow("orders", "deadbeef", "SELECT * FROM `orders` WHERE `id` = ?", uint64(42), uint64(250_000_000), uint64(5_950_000), uint64(20_000_000), uint64(12), 1234.5))

	digests, err := CollectTiDBSlowDigests(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBSlowDigests: %v", err)
	}
	if digests.Status != model.DBDiagCapAvailable || len(digests.Items) != 1 || digests.Items[0].Scope != "single_node" {
		t.Fatalf("unexpected fallback digests: %+v", digests)
	}

	// DDL_JOBS with DATETIME/VARCHAR string in UTC (pinned session time_zone='+00:00') and zero QUERY column.
	mock.ExpectQuery(`SELECT JOB_ID, COALESCE\(DB_NAME, ''\), COALESCE\(TABLE_NAME, ''\),\s+COALESCE\(JOB_TYPE, ''\), COALESCE\(SCHEMA_STATE, ''\),\s+COALESCE\(STATE, ''\), COALESCE\(ROW_COUNT, 0\),\s+START_TIME, END_TIME\s+FROM INFORMATION_SCHEMA\.DDL_JOBS`).
		WillReturnRows(sqlmock.NewRows([]string{
			"JOB_ID", "DB_NAME", "TABLE_NAME", "JOB_TYPE", "SCHEMA_STATE", "STATE", "ROW_COUNT", "START_TIME", "END_TIME",
		}).AddRow(int64(901), "orders", "invoices", "add index", "write reorganization", "running", int64(50000), "2026-12-13 08:00:00", nil))

	ddl, err := CollectTiDBDDLJobs(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBDDLJobs: %v", err)
	}
	wantStart := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	if ddl.Status != model.DBDiagCapAvailable || len(ddl.Items) != 1 || ddl.Items[0].StartTime == nil || !ddl.Items[0].StartTime.Equal(wantStart) {
		t.Fatalf("unexpected ddl jobs: %+v", ddl)
	}
	rawJSON, _ := json.Marshal(ddl)
	if strings.Contains(strings.ToLower(string(rawJSON)), `"query"`) {
		t.Fatalf("DDL jobs JSON leaked query field: %s", string(rawJSON))
	}
}

func TestExecuteTiDBRemediation_TiDBConfigGlobalKillNodesAndShowWarnings(t *testing.T) {
	t.Run("Global Kill ON cancels cross-node 64-bit session, checks SHOW WARNINGS, and postchecks (ID, INSTANCE)", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		const targetID uint64 = 9007199254740995
		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"enable-global-kill":true}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \? AND INSTANCE = \?`).
			WithArgs(targetID, "10.0.0.2:4000").
			WillReturnRows(sqlmock.NewRows([]string{"USER", "COMMAND", "INSTANCE", "TXNSTART"}).
				AddRow("app_ro", "Query", "10.0.0.2:4000", "12-13 10:00:00"))
		mock.ExpectExec(`KILL TIDB QUERY 9007199254740995`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SHOW WARNINGS`).
			WillReturnRows(sqlmock.NewRows([]string{"Level", "Code", "Message"}))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \? AND INSTANCE = \?`).
			WithArgs(targetID, "10.0.0.2:4000").
			WillReturnRows(sqlmock.NewRows([]string{"cmd"}).AddRow("Sleep"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "9007199254740995",
			Fingerprint: model.DBRemediationFingerprint{
				SessionID: "9007199254740995",
				DBUser:    "app_ro",
				Instance:  "10.0.0.2:4000",
				TxnStart:  "12-13 10:00:00",
			},
		})
		if err != nil || out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("Global Kill ON = (%+v, %v), want observed_ended", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Global Kill ON remote delivery warning in SHOW WARNINGS MUST NOT report delivered", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		const targetID uint64 = 9007199254740995
		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"enable-global-kill":true}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \? AND INSTANCE = \?`).
			WithArgs(targetID, "10.0.0.2:4000").
			WillReturnRows(sqlmock.NewRows([]string{"USER", "COMMAND", "INSTANCE", "TXNSTART"}).
				AddRow("app_ro", "Query", "10.0.0.2:4000", ""))
		mock.ExpectExec(`KILL TIDB QUERY 9007199254740995`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SHOW WARNINGS`).
			WillReturnRows(sqlmock.NewRows([]string{"Level", "Code", "Message"}).
				AddRow("Warning", 1105, "global kill forward to 10.0.0.2:4000 failed: context deadline exceeded"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "9007199254740995",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "9007199254740995", DBUser: "app_ro", Instance: "10.0.0.2:4000"},
		})
		if err != nil || out.Status != model.DBRemStatusUnknown {
			t.Fatalf("remote delivery warning = (%+v, %v), want status=unknown (never delivered!)", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Global Kill OFF succeeds strictly on matching local node using local PROCESSLIST", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"enable-global-kill":false}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.PROCESSLIST\s+WHERE ID = \?`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"USER", "COMMAND", "TXNSTART"}).AddRow("app_ro", "Query", ""))
		mock.ExpectExec(`KILL TIDB QUERY 42`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SHOW WARNINGS`).
			WillReturnRows(sqlmock.NewRows([]string{"Level", "Code", "Message"}))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.PROCESSLIST\s+WHERE ID = \?`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"cmd"}).AddRow("Sleep"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "10.0.0.1:4000"},
		})
		if err != nil || out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("local Global Kill OFF = (%+v, %v), want observed_ended", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Global Kill OFF fails closed on different node even with identical local ID", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"enable-global-kill":false}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "10.0.0.2:4000"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("cross-node Global Kill OFF = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Unknown @@tidb_config with duplicate local selfID across two nodes fails closed as ambiguous", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1193, Message: "Unknown system variable 'tidb_config'"})
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \?\s+LIMIT 2`).
			WithArgs(uint64(100)).
			WillReturnRows(sqlmock.NewRows([]string{"inst"}).AddRow("10.0.0.1:4000").AddRow("10.0.0.2:4000"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "10.0.0.1:4000"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("ambiguous local node = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
