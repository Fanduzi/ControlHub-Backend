package dbdiag

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestTiDBSemverAndFlavorDetection(t *testing.T) {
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
}

func TestCollectTiDBDeadlocks_RealColumnsGroupedBoundedEvents(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	occur1 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	occur2 := time.Date(2026, 12, 13, 9, 55, 0, 0, time.UTC)

	// Assert exact real columns (TRY_LOCK_TRX_ID, TRX_HOLDING_LOCK, CURRENT_SQL_DIGEST, INSTANCE)
	// and verify KEY_INFO is NEVER selected.
	mock.ExpectQuery(`SELECT DEADLOCK_ID, OCCUR_TIME,\s+COALESCE\(CAST\(TRY_LOCK_TRX_ID AS CHAR\), ''\),\s+COALESCE\(CAST\(TRX_HOLDING_LOCK AS CHAR\), ''\),\s+COALESCE\(CURRENT_SQL_DIGEST, ''\),\s+COALESCE\(INSTANCE, ''\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_DEADLOCKS`).
		WillReturnRows(sqlmock.NewRows([]string{
			"DEADLOCK_ID", "OCCUR_TIME", "TRY_LOCK_TRX_ID", "TRX_HOLDING_LOCK", "CURRENT_SQL_DIGEST", "INSTANCE",
		}).
			AddRow(uint64(77), occur1, "450001", "450002", "abcd1234", "tidb-0:10080").
			AddRow(uint64(77), occur1, "450002", "450001", "efgh5678", "tidb-0:10080").
			AddRow(uint64(76), occur2, "440001", "440002", "9999aaaa", "tidb-1:10080"))

	res, err := CollectTiDBDeadlocks(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBDeadlocks: %v", err)
	}
	if res.Status != model.DBDiagCapAvailable {
		t.Fatalf("status = %q, want available", res.Status)
	}
	if res.ObservationMode != model.DBDiagDeadlockModeBoundedEvents {
		t.Fatalf("observationMode = %q, want bounded_events", res.ObservationMode)
	}
	if res.TotalCount != nil || res.Delta != nil {
		t.Fatalf("bounded TiDB deadlocks must NEVER fabricate cumulative TotalCount/Delta: total=%v delta=%v", res.TotalCount, res.Delta)
	}
	if len(res.ObservedEvents) != 2 {
		t.Fatalf("grouped observedEvents len = %d, want 2", len(res.ObservedEvents))
	}
	if res.ObservedEvents[0].DeadlockID != 77 || res.ObservedEvents[0].EdgeCount != 2 || res.ObservedEvents[0].TryLockTrxID != "450001" || res.ObservedEvents[0].TrxHoldingLock != "450002" {
		t.Fatalf("unexpected first grouped event: %+v", res.ObservedEvents[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestCollectTiDBSlowDigests_ClusterFallbackAndDDLJobsNoQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// CLUSTER_STATEMENTS_SUMMARY unsupported (1109) -> falls back to STATEMENTS_SUMMARY with scope="single_node".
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
	if digests.Items[0].CopTaskCount == nil || *digests.Items[0].CopTaskCount != 12 {
		t.Fatalf("expected copTaskCount=12, got %v", digests.Items[0].CopTaskCount)
	}

	// DDL_JOBS omits QUERY completely.
	t0 := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`SELECT JOB_ID, COALESCE\(DB_NAME, ''\), COALESCE\(TABLE_NAME, ''\),\s+COALESCE\(JOB_TYPE, ''\), COALESCE\(SCHEMA_STATE, ''\),\s+COALESCE\(STATE, ''\), COALESCE\(ROW_COUNT, 0\),\s+START_TIME, END_TIME\s+FROM INFORMATION_SCHEMA\.DDL_JOBS`).
		WillReturnRows(sqlmock.NewRows([]string{
			"JOB_ID", "DB_NAME", "TABLE_NAME", "JOB_TYPE", "SCHEMA_STATE", "STATE", "ROW_COUNT", "START_TIME", "END_TIME",
		}).AddRow(int64(901), "orders", "invoices", "add index", "write reorganization", "running", int64(50000), t0, nil))

	ddl, err := CollectTiDBDDLJobs(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBDDLJobs: %v", err)
	}
	if ddl.Status != model.DBDiagCapAvailable || len(ddl.Items) != 1 || ddl.Items[0].JobID != 901 {
		t.Fatalf("unexpected ddl jobs: %+v", ddl)
	}
	rawJSON, _ := json.Marshal(ddl)
	if strings.Contains(strings.ToLower(string(rawJSON)), `"query"`) {
		t.Fatalf("DDL jobs JSON leaked query field: %s", string(rawJSON))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestExecuteTiDBRemediation_GlobalKillOnVsOff(t *testing.T) {
	t.Run("Global Kill ON cancels cross-node 64-bit session cleanly", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		const targetID uint64 = 9007199254740995 // > 2^53 (64-bit decimal ID)
		mock.ExpectQuery(`SELECT @@global\.tidb_enable_global_kill`).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("1"))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST`).
			WithArgs(targetID).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "INSTANCE", "TXNSTART"}).
				AddRow("9007199254740995", "app_ro", "Query", "tidb-2:10080", "12-13 10:00:00"))
		mock.ExpectExec(`KILL TIDB QUERY 9007199254740995`).
			WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT COALESCE\(COMMAND, ''\) FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST`).
			WithArgs(targetID).
			WillReturnRows(sqlmock.NewRows([]string{"cmd"}).AddRow("Sleep"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "9007199254740995",
			Fingerprint: model.DBRemediationFingerprint{
				SessionID: "9007199254740995",
				DBUser:    "app_ro",
				Instance:  "tidb-2:10080",
				TxnStart:  "12-13 10:00:00",
			},
		})
		if err != nil {
			t.Fatalf("executeTiDBRemediationOnDB: %v", err)
		}
		if out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("status = %q, want observed_ended (%+v)", out.Status, out)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Global Kill OFF fails closed when direct connection is on different TiDB instance", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		const targetID uint64 = 555
		mock.ExpectQuery(`SELECT @@global\.tidb_enable_global_kill`).
			WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("0"))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST`).
			WithArgs(targetID).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "INSTANCE", "TXNSTART"}).
				AddRow("555", "app_ro", "Query", "tidb-2:10080", ""))
		// Self instance lookup shows tidb-0:10080 != tidb-2:10080 -> refuse fail-closed!
		mock.ExpectQuery(`SELECT COALESCE\(INSTANCE, ''\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"inst"}).AddRow("tidb-0:10080"))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "555",
			Fingerprint: model.DBRemediationFingerprint{
				SessionID: "555",
				DBUser:    "app_ro",
				Instance:  "tidb-2:10080",
			},
		})
		if err != nil {
			t.Fatalf("err = %v, want nil with rejected_stale", err)
		}
		if out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("status = %q, want rejected_stale (%+v)", out.Status, out)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
