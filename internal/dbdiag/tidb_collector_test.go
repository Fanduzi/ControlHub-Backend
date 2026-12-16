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

	// InspectTiDBConfig parses @@tidb_config JSON using status.status-port (default 10080),
	// custom status-port (e.g. 10081), and Enhanced Security Mode (security.enable-sem).
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()
	mock.ExpectQuery(`SELECT @@tidb_config`).
		WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"host":"0.0.0.0","advertise-address":"10.0.0.11","port":4000,"enable-global-kill":true}`))
	cfgInfo, err := InspectTiDBConfig(context.Background(), db)
	if err != nil || cfgInfo.GlobalKill == nil || !*cfgInfo.GlobalKill || cfgInfo.LocalInstance != "10.0.0.11:10080" || cfgInfo.StatusPort != 10080 {
		t.Fatalf("InspectTiDBConfig(default status-port) = (%+v, %v), want globalKill=true local=10.0.0.11:10080", cfgInfo, err)
	}

	mock.ExpectQuery(`SELECT @@tidb_config`).
		WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.11","port":4000,"status":{"status-port":10081},"enable-global-kill":false}`))
	cfgCustom, err := InspectTiDBConfig(context.Background(), db)
	if err != nil || cfgCustom.GlobalKill == nil || *cfgCustom.GlobalKill || cfgCustom.LocalInstance != "10.0.0.11:10081" || cfgCustom.StatusPort != 10081 {
		t.Fatalf("InspectTiDBConfig(custom status-port) = (%+v, %v), want globalKill=false local=10.0.0.11:10081", cfgCustom, err)
	}

	mock.ExpectQuery(`SELECT @@tidb_config`).
		WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.11","port":4000,"status":{"status-port":10080},"security":{"enable-sem":true},"enable-global-kill":false}`))
	cfgSEM, err := InspectTiDBConfig(context.Background(), db)
	if err != nil || !cfgSEM.EnhancedSecurityMode || cfgSEM.LocalInstance != "" {
		t.Fatalf("InspectTiDBConfig(SEM) = (%+v, %v), want EnhancedSecurityMode=true LocalInstance=''", cfgSEM, err)
	}
}

func TestBuildTiDBLockSummary_PreservesInstanceIDWithDuplicateLocalIDs(t *testing.T) {
	// Two TiDB nodes with enable-global-kill=false can both have local session ID 42!
	// Serialized wait edges MUST carry waiterInstance & blockerInstance so 42 on
	// node B waiting on 42 on node A never renders as a false self-edge 42 -> 42.
	ageA := uint64(30)
	ageB := uint64(15)
	procs := []tidbProcessRow{
		{sessionID: 42, dbUser: "app_a", command: "Query", timeSec: 30, instance: "10.0.0.1:10080"},
		{sessionID: 42, dbUser: "app_b", command: "Query", timeSec: 15, instance: "10.0.0.2:10080"},
	}
	trxs := []tidbTrxRow{
		{trxID: 1001, sessionID: 42, instance: "10.0.0.1:10080", trxAgeSec: &ageA},
		{trxID: 1002, sessionID: 42, instance: "10.0.0.2:10080", trxAgeSec: &ageB},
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
	if !summary.Sessions[0].IsRootBlocker || summary.Sessions[0].Instance == nil || *summary.Sessions[0].Instance != "10.0.0.1:10080" {
		t.Fatalf("expected node 10.0.0.1:10080 to be root blocker, got %+v", summary.Sessions[0])
	}
	if summary.Sessions[1].IsRootBlocker || summary.Sessions[1].Instance == nil || *summary.Sessions[1].Instance != "10.0.0.2:10080" ||
		summary.Sessions[1].BlockingSessionID == nil || summary.Sessions[1].BlockingInstance == nil || *summary.Sessions[1].BlockingInstance != "10.0.0.1:10080" {
		t.Fatalf("expected node 10.0.0.2:10080 to be waiter with blockingInstance=10.0.0.1:10080, got %+v", summary.Sessions[1])
	}
	if len(summary.BlockingWaits) != 1 ||
		summary.BlockingWaits[0].WaiterInstance == nil || *summary.BlockingWaits[0].WaiterInstance != "10.0.0.2:10080" ||
		summary.BlockingWaits[0].BlockerInstance == nil || *summary.BlockingWaits[0].BlockerInstance != "10.0.0.1:10080" {
		t.Fatalf("wait edge failed to disambiguate duplicate local ID 42 across nodes: %+v", summary.BlockingWaits)
	}
}

func TestTiDBTrxAgeFromStartTS_ImmuneToProcessTimezones(t *testing.T) {
	// P1-14: Even when TiDB nodes run in UTC-05 or UTC+08 under a UTC session,
	// CLUSTER_TIDB_TRX ages MUST be derived from ID (StartTS TSO >> 18) against
	// UTC epoch ms — never shifting a 10s txn into 18,010s false critical or 0s!
	nowUTC := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	trxStartUTC := nowUTC.Add(-10 * time.Second)
	startTS := uint64(trxStartUTC.UnixMilli()) << 18

	for _, tzName := range []string{"UTC-05:00", "UTC+08:00"} {
		t.Run(tzName, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()

			mock.ExpectQuery(`SELECT ID, SESSION_ID, COALESCE\(INSTANCE, ''\), COALESCE\(STATE, ''\),\s+CAST\(FLOOR\(UNIX_TIMESTAMP\(NOW\(6\)\) \* 1000\) AS SIGNED\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_TIDB_TRX`).
				WithArgs(maxSessionRows + 1).
				WillReturnRows(sqlmock.NewRows([]string{"ID", "SESSION_ID", "INSTANCE", "STATE", "NOW_MS"}).
					AddRow(startTS, uint64(42), "10.0.0.1:10080", "Normal", nowUTC.UnixMilli()))

			trxs, trunc, err := queryTiDBClusterTrxSafe(context.Background(), db)
			if err != nil || trunc || len(trxs) != 1 || trxs[0].trxAgeSec == nil || *trxs[0].trxAgeSec != 10 {
				t.Fatalf("queryTiDBClusterTrxSafe(%s) = (%+v, %v, %v), want exact 10s", tzName, trxs, trunc, err)
			}

			mock.ExpectQuery(`SELECT CAST\(MIN\(ID\) AS CHAR\), CAST\(FLOOR\(UNIX_TIMESTAMP\(NOW\(6\)\) \* 1000\) AS SIGNED\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_TIDB_TRX`).
				WillReturnRows(sqlmock.NewRows([]string{"MIN_ID", "NOW_MS"}).
					AddRow(startTS, nowUTC.UnixMilli()))

			maxAge, err := queryTiDBMaxTrxAgeSafe(context.Background(), db)
			if err != nil || maxAge == nil || *maxAge != 10 {
				t.Fatalf("queryTiDBMaxTrxAgeSafe(%s) = (%v, %v), want exact 10s", tzName, maxAge, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("expectations: %v", err)
			}
		})
	}
}

func TestCollectTiDBDeadlocks_RealColumnsGroupedAndTimezoneAware(t *testing.T) {
	// 1. Positive offset (+08:00) and negative offset (-05:00) local-node deadlocks
	//    normalize accurately to UTC; remote-node bare wall clocks stay nil!
	for _, tc := range []struct {
		name         string
		sysTZ        string
		localWallStr string
		wantUTC      time.Time
	}{
		{
			name:         "positive_UTC+08",
			sysTZ:        "+08:00",
			localWallStr: "2026-12-13 19:59:50",
			wantUTC:      time.Date(2026, 12, 13, 11, 59, 50, 0, time.UTC),
		},
		{
			name:         "negative_UTC-05",
			sysTZ:        "-05:00",
			localWallStr: "2026-12-13 06:59:50",
			wantUTC:      time.Date(2026, 12, 13, 11, 59, 50, 0, time.UTC),
		},
		{
			name:         "canonical_IANA_New_York",
			sysTZ:        "America/New_York",
			localWallStr: "2026-12-13 06:59:50",
			wantUTC:      time.Date(2026, 12, 13, 11, 59, 50, 0, time.UTC),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()

			mock.ExpectQuery(`SELECT COALESCE\(@@system_time_zone, ''\)`).
				WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow(tc.sysTZ))
			mock.ExpectQuery(`SELECT DEADLOCK_ID, OCCUR_TIME,\s+COALESCE\(CAST\(TRY_LOCK_TRX_ID AS CHAR\), ''\),\s+COALESCE\(CAST\(TRX_HOLDING_LOCK AS CHAR\), ''\),\s+COALESCE\(CURRENT_SQL_DIGEST, ''\),\s+COALESCE\(INSTANCE, ''\)\s+FROM INFORMATION_SCHEMA\.CLUSTER_DEADLOCKS`).
				WillReturnRows(sqlmock.NewRows([]string{
					"DEADLOCK_ID", "OCCUR_TIME", "TRY_LOCK_TRX_ID", "TRX_HOLDING_LOCK", "CURRENT_SQL_DIGEST", "INSTANCE",
				}).
					AddRow(uint64(77), tc.localWallStr, "450001", "450002", "abcd1234", "tidb-0:10080").
					AddRow(uint64(77), tc.localWallStr, "450002", "450001", "efgh5678", "tidb-0:10080").
					AddRow(uint64(76), "2026-12-13 09:55:00", "440001", "440002", "9999aaaa", "tidb-1:10080"))

			res, err := CollectTiDBDeadlocksWithConfig(context.Background(), db, TiDBConfigInfo{LocalInstance: "tidb-0:10080"})
			if err != nil {
				t.Fatalf("CollectTiDBDeadlocksWithConfig: %v", err)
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
			if res.ObservedEvents[0].OccurTime == nil || !res.ObservedEvents[0].OccurTime.Equal(tc.wantUTC) {
				t.Fatalf("local deadlock occurTime = %v, want UTC %v", res.ObservedEvents[0].OccurTime, tc.wantUTC)
			}
			// Remote node bare wall-clock MUST remain nil (unverified remote process TZ)!
			if res.ObservedEvents[1].OccurTime != nil {
				t.Fatalf("remote node bare wall-clock should be nil, got %v", res.ObservedEvents[1].OccurTime)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sqlmock expectations: %v", err)
			}
		})
	}

	// 2. Ambiguous @@system_time_zone ("CST") MUST leave OccurTime nil while preserving grouping!
	t.Run("ambiguous_CST_leaves_occurTime_nil", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT COALESCE\(@@system_time_zone, ''\)`).
			WillReturnRows(sqlmock.NewRows([]string{"tz"}).AddRow("CST"))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_DEADLOCKS`).
			WillReturnRows(sqlmock.NewRows([]string{
				"DEADLOCK_ID", "OCCUR_TIME", "TRY_LOCK_TRX_ID", "TRX_HOLDING_LOCK", "CURRENT_SQL_DIGEST", "INSTANCE",
			}).
				AddRow(uint64(88), "2026-12-13 10:00:00", "550001", "550002", "aaaa1111", "tidb-0:10080").
				AddRow(uint64(88), "2026-12-13 10:00:00", "550002", "550001", "bbbb2222", "tidb-0:10080"))

		res, err := CollectTiDBDeadlocksWithConfig(context.Background(), db, TiDBConfigInfo{LocalInstance: "tidb-0:10080"})
		if err != nil {
			t.Fatalf("CollectTiDBDeadlocksWithConfig(CST): %v", err)
		}
		if len(res.ObservedEvents) != 1 || res.ObservedEvents[0].EdgeCount != 2 || res.ObservedEvents[0].OccurTime != nil {
			t.Fatalf("expected 1 grouped event with nil OccurTime for ambiguous CST, got %+v", res.ObservedEvents)
		}
	})
}

func TestCollectTiDBSlowDigests_ClusterFallbackAndDDLJobsUTCAndNoQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_STATEMENTS_SUMMARY[\s\S]*GROUP BY`).
		WillReturnError(&mysqldriver.MySQLError{Number: 1109, Message: "Unknown table 'CLUSTER_STATEMENTS_SUMMARY'"})
	mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.STATEMENTS_SUMMARY[\s\S]*GROUP BY`).
		WillReturnRows(sqlmock.NewRows([]string{
			"schema_key", "digest_key", "sample_digest_text", "sum_exec", "sum_lat", "max_lat", "sum_cop", "sum_proc_keys",
		}).AddRow("orders", "deadbeef", "SELECT * FROM `orders` WHERE `id` = ?", uint64(42), uint64(250_000_000), uint64(20_000_000), uint64(12), float64(42)*1234.5))

	digests, err := CollectTiDBSlowDigests(context.Background(), db)
	if err != nil {
		t.Fatalf("CollectTiDBSlowDigests: %v", err)
	}
	if digests.Status != model.DBDiagCapAvailable || len(digests.Items) != 1 || digests.Items[0].Scope != "single_node" ||
		digests.Items[0].RowsExamined != 51849 || digests.Items[0].AvgProcessedKeys == nil || *digests.Items[0].AvgProcessedKeys != 1234.5 {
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

	t.Run("Global Kill OFF matches local node via status-port (10080 default & custom 10081), not SQL port 4000", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			cfgJSON  string
			instance string
		}{
			{
				name:     "default_status_port_10080",
				cfgJSON:  `{"advertise-address":"10.0.0.1","port":4000,"enable-global-kill":false}`,
				instance: "10.0.0.1:10080",
			},
			{
				name:     "custom_status_port_10081",
				cfgJSON:  `{"advertise-address":"10.0.0.1","port":4000,"status":{"status-port":10081},"enable-global-kill":false}`,
				instance: "10.0.0.1:10081",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				if err != nil {
					t.Fatalf("sqlmock: %v", err)
				}
				defer db.Close()

				mock.ExpectQuery(`SELECT @@tidb_config`).
					WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(tc.cfgJSON))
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
					Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: tc.instance},
				})
				if err != nil || out.Status != model.DBRemStatusObservedEnded {
					t.Fatalf("local Global Kill OFF (%s) = (%+v, %v), want observed_ended", tc.name, out, err)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Fatalf("expectations: %v", err)
				}
			})
		}
	})

	t.Run("Global Kill OFF fails closed on different node even with identical local ID", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"status":{"status-port":10080},"enable-global-kill":false}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "10.0.0.2:10080"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("cross-node Global Kill OFF = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Global Kill OFF with SEM opaque server ID disambiguates colliding selfID via local PROCESSLIST", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@tidb_config`).
			WillReturnRows(sqlmock.NewRows([]string{"cfg"}).AddRow(`{"advertise-address":"10.0.0.1","port":4000,"status":{"status-port":10080},"security":{"enable-sem":true},"enable-global-kill":false}`))
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(100)))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \?\s+LIMIT 2`).
			WithArgs(uint64(100)).
			WillReturnRows(sqlmock.NewRows([]string{"inst"}).AddRow("server-opaque-a").AddRow("server-opaque-b"))
		mock.ExpectQuery(`SELECT COALESCE\(USER, ''\), COALESCE\(HOST, ''\)\s+FROM INFORMATION_SCHEMA\.PROCESSLIST\s+WHERE ID = \?`).
			WithArgs(uint64(100)).
			WillReturnRows(sqlmock.NewRows([]string{"USER", "HOST"}).AddRow("rem_kill", "10.9.0.5:51234"))
		mock.ExpectQuery(`FROM INFORMATION_SCHEMA\.CLUSTER_PROCESSLIST\s+WHERE ID = \? AND COALESCE\(USER, ''\) = \? AND COALESCE\(HOST, ''\) = \?\s+LIMIT 2`).
			WithArgs(uint64(100), "rem_kill", "10.9.0.5:51234").
			WillReturnRows(sqlmock.NewRows([]string{"inst"}).AddRow("server-opaque-a"))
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
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "server-opaque-a"},
		})
		if err != nil || out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("SEM opaque local node = (%+v, %v), want observed_ended", out, err)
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
			WillReturnRows(sqlmock.NewRows([]string{"inst"}).AddRow("10.0.0.1:10080").AddRow("10.0.0.2:10080"))
		mock.ExpectQuery(`SELECT COALESCE\(USER, ''\), COALESCE\(HOST, ''\)\s+FROM INFORMATION_SCHEMA\.PROCESSLIST\s+WHERE ID = \?`).
			WithArgs(uint64(100)).
			WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})

		out, err := executeTiDBRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineTiDB,
			ActionKind:       model.DBRemActionTiDBKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", DBUser: "app_ro", Instance: "10.0.0.1:10080"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("ambiguous local node = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})
}
