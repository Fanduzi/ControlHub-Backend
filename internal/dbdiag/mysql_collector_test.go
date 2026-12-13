package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func u64Ptr(v uint64) *uint64 { return &v }

func TestBuildLockSummary_BlockingTreeCyclesAndOutOfSampleWaiter(t *testing.T) {
	recType := "RECORD"
	recMode := "X"
	waiting := "WAITING"
	granted := "GRANTED"
	schema := "orders"
	tbl := "invoices"
	idx := "PRIMARY"

	summary := BuildLockSummary(
		[]rawProcessRow{
			{sessionID: 101, dbUser: "app", host: "10.0.0.10:50000", dbName: "orders", command: "Sleep", timeSec: 45},
			{sessionID: 102, dbUser: "app", host: "10.0.0.11:50001", dbName: "orders", command: "Query", state: "updating", timeSec: 8},
			{sessionID: 103, dbUser: "app", host: "10.0.0.12:50002", dbName: "orders", command: "Query", state: "updating", timeSec: 3},
		},
		[]rawTrxRow{
			{trxID: "9001", sessionID: 101, trxAgeSec: u64Ptr(45), rowsLocked: 1, rowsModified: 1},
			{trxID: "9002", sessionID: 102, trxAgeSec: u64Ptr(8), waitAgeMs: u64Ptr(8000), rowsLocked: 1},
			{trxID: "9003", sessionID: 103, trxAgeSec: u64Ptr(3), waitAgeMs: u64Ptr(3000), rowsLocked: 1},
		},
		[]rawLockWaitRow{
			{
				waiterSessionID: 102, blockerSessionID: 101,
				lockType: &recType, lockMode: &recMode, lockStatus: &waiting,
				objectSchema: &schema, objectName: &tbl, indexName: &idx,
				blockerLockType: &recType, blockerLockMode: &recMode, blockerStatus: &granted,
			},
			{
				waiterSessionID: 103, blockerSessionID: 102,
				lockType: &recType, lockMode: &recMode, lockStatus: &waiting,
				objectSchema: &schema, objectName: &tbl, indexName: &idx,
				blockerLockType: &recType, blockerLockMode: &recMode, blockerStatus: &granted,
			},
		},
	)

	if summary.PartialTree {
		t.Fatal("expected complete tree (partialTree=false)")
	}
	if summary.ActiveSessions == nil || *summary.ActiveSessions != 3 {
		t.Fatalf("activeSessions = %v, want 3", summary.ActiveSessions)
	}
	if summary.BlockedSessions == nil || *summary.BlockedSessions != 2 {
		t.Fatalf("blockedSessions = %v, want 2", summary.BlockedSessions)
	}
	if summary.RootBlockerCount == nil || *summary.RootBlockerCount != 1 {
		t.Fatalf("rootBlockerCount = %v, want 1", summary.RootBlockerCount)
	}
	if summary.MaxLockWaitMs == nil || *summary.MaxLockWaitMs != 8000 {
		t.Fatalf("maxLockWaitMs = %v, want 8000", summary.MaxLockWaitMs)
	}
	if summary.MaxTrxAgeSec == nil || *summary.MaxTrxAgeSec != 45 {
		t.Fatalf("maxTrxAgeSec = %v, want 45", summary.MaxTrxAgeSec)
	}
	if len(summary.Sessions) != 3 || summary.Sessions[0].SessionID != "101" || !summary.Sessions[0].IsRootBlocker || summary.Sessions[0].BlockedCount != 1 {
		t.Fatalf("unexpected root blocker ordering: %+v", summary.Sessions)
	}

	// P1-6: 200 older sleeping sessions + 1 new blocked waiter outside the processlist sample
	// MUST still report blockedSessions=1, rootBlockerCount=1, and partialTree=true.
	sleepers := make([]rawProcessRow, 0, maxSessionRows)
	for i := uint64(1); i <= maxSessionRows; i++ {
		sleepers = append(sleepers, rawProcessRow{sessionID: i, dbUser: "app", command: "Sleep", timeSec: 500 + i})
	}
	outOfSample := BuildLockSummary(
		sleepers,
		[]rawTrxRow{
			{trxID: "9901", sessionID: 501, trxAgeSec: u64Ptr(12)},
			{trxID: "9902", sessionID: 502, trxAgeSec: u64Ptr(4), waitAgeMs: u64Ptr(4200)},
		},
		[]rawLockWaitRow{
			{waiterSessionID: 502, blockerSessionID: 501},
		},
	)
	if !outOfSample.PartialTree {
		t.Fatal("expected partialTree=true when wait endpoints fall outside processlist sample")
	}
	if outOfSample.BlockedSessions == nil || *outOfSample.BlockedSessions != 1 {
		t.Fatalf("out-of-sample blockedSessions = %v, want 1", outOfSample.BlockedSessions)
	}
	if outOfSample.RootBlockerCount == nil || *outOfSample.RootBlockerCount != 1 {
		t.Fatalf("out-of-sample rootBlockerCount = %v, want 1", outOfSample.RootBlockerCount)
	}
	if outOfSample.MaxLockWaitMs == nil || *outOfSample.MaxLockWaitMs != 4200 {
		t.Fatalf("out-of-sample maxLockWaitMs = %v, want 4200", outOfSample.MaxLockWaitMs)
	}

	// Cycle handling: 201 -> 202 -> 201 must not hang and must mark partialTree=true.
	cyclic := BuildLockSummary(
		[]rawProcessRow{{sessionID: 201}, {sessionID: 202}},
		nil,
		[]rawLockWaitRow{{waiterSessionID: 201, blockerSessionID: 202}, {waiterSessionID: 202, blockerSessionID: 201}},
	)
	if !cyclic.PartialTree || cyclic.RootBlockerCount == nil || *cyclic.RootBlockerCount != 0 || cyclic.BlockedSessions == nil || *cyclic.BlockedSessions != 2 {
		t.Fatalf("expected cycle partialTree=true blocked=2 rootBlockerCount=0, got %+v", cyclic)
	}
}

func TestCollectMySQLLocks_AggregatesDecoupledAndTruncatedWaitGraph(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	// 201 processlist rows (hits maxSessionRows+1 -> truncated -> partialTree=true).
	procRows := sqlmock.NewRows([]string{"ID", "USER", "HOST", "DB", "COMMAND", "STATE", "TIME"})
	for i := 1; i <= maxSessionRows+1; i++ {
		procRows.AddRow(uint64(i), "app", "10.0.0.1:1234", "orders", "Sleep", "", 300+i)
	}
	mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WithArgs(maxSessionRows + 1).WillReturnRows(procRows)

	mock.ExpectQuery(`FROM information_schema\.INNODB_TRX`).WithArgs(maxSessionRows + 1).
		WillReturnRows(sqlmock.NewRows([]string{"trx_id", "trx_mysql_thread_id", "age", "wait_ms", "locked", "mod"}).
			AddRow("t1", 9001, 25, nil, 1, 1).
			AddRow("t2", 9002, 10, 9500, 1, 0))

	// Independent full-table active session aggregate returns 215 (larger than 200-row sample).
	mock.ExpectQuery(`SELECT COUNT\(\*\)`).WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(215))

	// Independent INNODB_TRX max-age aggregate.
	mock.ExpectQuery(`SELECT MAX\(CASE`).WillReturnRows(sqlmock.NewRows([]string{"max_age", "max_wait"}).AddRow(120, 14500))

	mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))

	// Wait graph detail hits maxLockWaitRows+1 -> truncated!
	waitRows := sqlmock.NewRows([]string{"wp", "bp", "wt", "wlt", "wlm", "wls", "os", "on", "idx", "blt", "blm", "bls"})
	for i := 0; i < maxLockWaitRows+1; i++ {
		waitRows.AddRow(uint64(9002+i), uint64(9001), uint64(500+i), "RECORD", "X", "WAITING", "orders", "t", "PRIMARY", "RECORD", "X", "GRANTED")
	}
	mock.ExpectQuery(`FROM performance_schema\.data_lock_waits`).WithArgs(maxLockWaitRows + 1).WillReturnRows(waitRows)

	// Independent wait-source aggregate reports true 250 distinct waiters and 3 root blockers.
	mock.ExpectQuery(`SELECT COUNT\(DISTINCT wt\.PROCESSLIST_ID\)`).
		WillReturnRows(sqlmock.NewRows([]string{"blocked", "roots"}).AddRow(250, 3))

	mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WithArgs(maxMetadataLockRows + 1).
		WillReturnRows(sqlmock.NewRows([]string{"pid", "ot", "os", "on", "lt", "ld", "ls"}))

	info := ClassifyMySQLFlavor("8.4.3", "MySQL Community Server", false)
	locks, sessionsCap, transportErr := CollectMySQLLocks(context.Background(), db, info, true, nil)
	if transportErr != nil {
		t.Fatalf("unexpected transport error: %v", transportErr)
	}
	if sessionsCap != model.DBDiagCapAvailable || locks.Status != model.DBDiagCapAvailable {
		t.Fatalf("unexpected caps: sessions=%s locks=%s", sessionsCap, locks.Status)
	}
	if !locks.PartialTree {
		t.Fatal("expected partialTree=true when processlist and wait queries hit row limits")
	}
	if len(locks.Sessions) != maxSessionRows || len(locks.BlockingWaits) != maxLockWaitRows {
		t.Fatalf("expected capped detail arrays (%d, %d), got (%d, %d)", maxSessionRows, maxLockWaitRows, len(locks.Sessions), len(locks.BlockingWaits))
	}
	if locks.ActiveSessions == nil || *locks.ActiveSessions != 215 {
		t.Fatalf("ActiveSessions = %v, want independent aggregate 215", locks.ActiveSessions)
	}
	if locks.BlockedSessions == nil || *locks.BlockedSessions != 250 {
		t.Fatalf("BlockedSessions = %v, want independent aggregate 250", locks.BlockedSessions)
	}
	if locks.RootBlockerCount == nil || *locks.RootBlockerCount != 3 {
		t.Fatalf("RootBlockerCount = %v, want independent aggregate 3", locks.RootBlockerCount)
	}
	if locks.MaxTrxAgeSec == nil || *locks.MaxTrxAgeSec != 120 || locks.MaxLockWaitMs == nil || *locks.MaxLockWaitMs != 14500 {
		t.Fatalf("expected full-table max ages (120s, 14500ms), got (%v, %v)", locks.MaxTrxAgeSec, locks.MaxLockWaitMs)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestDetectMySQLFlavor_GaleraVariablesSQLBoundary(t *testing.T) {
	cases := []struct {
		name         string
		ver, comment string
		wsrepRows    *sqlmock.Rows
		wantGalera   bool
		wantFlavor   string
	}{
		{
			name:       "Galera enabled via SHOW VARIABLES LIKE wsrep_on ON",
			ver:        "8.4.2-2",
			comment:    "Percona XtraDB Cluster (GPL)",
			wsrepRows:  sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("wsrep_on", "ON"),
			wantGalera: true,
			wantFlavor: model.DBDiagFlavorPercona84,
		},
		{
			name:       "Galera disabled via SHOW VARIABLES LIKE wsrep_on OFF",
			ver:        "11.4.3-MariaDB",
			comment:    "MariaDB Server",
			wsrepRows:  sqlmock.NewRows([]string{"Variable_name", "Value"}).AddRow("wsrep_on", "OFF"),
			wantGalera: false,
			wantFlavor: model.DBDiagFlavorMariaDB,
		},
		{
			name:       "Ordinary MySQL returns empty SHOW VARIABLES LIKE wsrep_on",
			ver:        "8.0.40",
			comment:    "MySQL Community Server - GPL",
			wsrepRows:  sqlmock.NewRows([]string{"Variable_name", "Value"}),
			wantGalera: false,
			wantFlavor: model.DBDiagFlavorMySQL80,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer db.Close()

			mock.ExpectQuery(`SELECT @@version, @@version_comment`).
				WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow(tc.ver, tc.comment))
			mock.ExpectQuery(`^SHOW VARIABLES LIKE 'wsrep_on'$`).WillReturnRows(tc.wsrepRows)

			info, err := DetectMySQLFlavor(context.Background(), db)
			if err != nil {
				t.Fatalf("DetectMySQLFlavor: %v", err)
			}
			if info.Flavor != tc.wantFlavor || info.GaleraActive != tc.wantGalera {
				t.Fatalf("got flavor=%s galera=%v, want flavor=%s galera=%v", info.Flavor, info.GaleraActive, tc.wantFlavor, tc.wantGalera)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sqlmock expectations: %v", err)
			}
		})
	}
}

func TestCollectMySQLReplication_GaleraIndependentAndGroupReplicationCounters(t *testing.T) {
	t.Run("Galera-only node with denied async replication still collects Galera counters and Role=galera", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`^SHOW ALL REPLICAS STATUS$`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		mock.ExpectQuery(`^SHOW STATUS LIKE 'wsrep_%'$`).
			WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}).
				AddRow("wsrep_cluster_size", "3").
				AddRow("wsrep_local_state_comment", "Synced").
				AddRow("wsrep_flow_control_paused", "0.02").
				AddRow("wsrep_local_recv_queue", "1").
				AddRow("wsrep_local_send_queue", "0"))

		rep, galeraCap, transportErr := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("11.4.3-MariaDB", "MariaDB Server", true))
		if transportErr != nil {
			t.Fatalf("unexpected transport error: %v", transportErr)
		}
		if galeraCap != model.DBDiagCapAvailable {
			t.Fatalf("galeraCap = %q, want available", galeraCap)
		}
		if rep.Role != model.DBDiagRoleGalera || rep.Galera == nil || !rep.Galera.Active || rep.Galera.ClusterSize == nil || *rep.Galera.ClusterSize != 3 || rep.Galera.LocalStateComment != "Synced" {
			t.Fatalf("expected active Galera role & counters, got %+v", rep)
		}
		if rep.Status != model.DBDiagCapDenied {
			t.Fatalf("async channel status should stay honestly denied when 1227 occurred, got %q", rep.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("MySQL 8.4 Group Replication reads COUNT_TRANSACTIONS_REMOTE_APPLIED distinct from queue", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`^SHOW REPLICA STATUS$`).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
		mock.ExpectQuery(`s\.COUNT_TRANSACTIONS_IN_QUEUE,\s*s\.COUNT_TRANSACTIONS_REMOTE_APPLIED`).
			WillReturnRows(sqlmock.NewRows([]string{"MEMBER_HOST", "MEMBER_PORT", "MEMBER_ROLE", "MEMBER_STATE", "COUNT_TRANSACTIONS_IN_QUEUE", "COUNT_TRANSACTIONS_REMOTE_APPLIED"}).
				AddRow("10.0.0.1", 3306, "PRIMARY", "ONLINE", 3, 50000).
				AddRow("10.0.0.2", 3306, "SECONDARY", "ONLINE", 0, 49998))

		rep, galeraCap, transportErr := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("8.4.3", "MySQL Community Server", false))
		if transportErr != nil {
			t.Fatalf("unexpected transport error: %v", transportErr)
		}
		if galeraCap != model.DBDiagCapUnsupported || rep.Role != model.DBDiagRoleGroupReplication || len(rep.GroupMembers) != 2 {
			t.Fatalf("unexpected GR summary: %+v galeraCap=%s", rep, galeraCap)
		}
		m0 := rep.GroupMembers[0]
		if m0.TxInQueue == nil || *m0.TxInQueue != 3 || m0.TxRemoteApplied == nil || *m0.TxRemoteApplied != 50000 {
			t.Fatalf("expected distinct queue=3 and remoteApplied=50000, got %+v", m0)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("MySQL 5.7 Group Replication uses 5.7 projection without MEMBER_ROLE or REMOTE_APPLIED", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`^SHOW SLAVE STATUS$`).WillReturnRows(sqlmock.NewRows([]string{"Master_Host"}))
		mock.ExpectQuery(`SELECT COALESCE\(m\.MEMBER_HOST, ''\), COALESCE\(m\.MEMBER_PORT, 0\),\s*COALESCE\(m\.MEMBER_STATE, ''\),\s*s\.COUNT_TRANSACTIONS_IN_QUEUE`).
			WillReturnRows(sqlmock.NewRows([]string{"MEMBER_HOST", "MEMBER_PORT", "MEMBER_STATE", "COUNT_TRANSACTIONS_IN_QUEUE"}).
				AddRow("10.0.5.7", 3306, "ONLINE", 7))

		rep, _, transportErr := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("5.7.44", "MySQL Community Server", false))
		if transportErr != nil {
			t.Fatalf("unexpected transport error: %v", transportErr)
		}
		if rep.Role != model.DBDiagRoleGroupReplication || len(rep.GroupMembers) != 1 {
			t.Fatalf("expected 5.7 GR member, got %+v", rep)
		}
		m0 := rep.GroupMembers[0]
		if m0.MemberRole != "unknown" || m0.TxInQueue == nil || *m0.TxInQueue != 7 || m0.TxRemoteApplied != nil {
			t.Fatalf("unexpected 5.7 GR member fields: %+v", m0)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("MySQL 8.4 auth error 1227 does NOT fall back to SHOW SLAVE STATUS", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`^SHOW REPLICA STATUS$`).WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		mock.ExpectQuery(`FROM performance_schema\.replication_group_members`).WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})
		rep, _, transportErr := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("8.4.3", "MySQL", false))
		if transportErr != nil {
			t.Fatalf("unexpected transport error: %v", transportErr)
		}
		if rep.Status != model.DBDiagCapDenied || rep.MaxLagMs != nil {
			t.Fatalf("expected denied with nil MaxLagMs, got %+v", rep)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unexpected extra query: %v", err)
		}
	})

	t.Run("MariaDB multi-source preserves NULL lag and stopped channel", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		rows := sqlmock.NewRows([]string{
			"Connection_name", "Master_Host", "Master_Port", "Slave_IO_Running", "Slave_SQL_Running",
			"Seconds_Behind_Master", "Last_IO_Errno", "Last_SQL_Errno",
		}).
			AddRow("shard_a", "10.0.0.1", "3306", "Yes", "Yes", "4", "0", "0").
			AddRow("shard_b", "10.0.0.2", "3306", "Yes", "No", nil, "0", "1062")
		mock.ExpectQuery(`^SHOW ALL REPLICAS STATUS$`).WillReturnRows(rows)

		rep, _, transportErr := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("10.11.8-MariaDB", "MariaDB", false))
		if transportErr != nil {
			t.Fatalf("unexpected transport error: %v", transportErr)
		}
		if rep.Status != model.DBDiagCapAvailable || rep.Role != model.DBDiagRoleReplica || len(rep.Channels) != 2 {
			t.Fatalf("unexpected replication summary: %+v", rep)
		}
		if rep.Channels[0].LagMs == nil || *rep.Channels[0].LagMs != 4000 || rep.Channels[0].State != "lagging" {
			t.Fatalf("channel 0 mismatch: %+v", rep.Channels[0])
		}
		if rep.Channels[1].LagMs != nil || rep.Channels[1].State != "error" || rep.Channels[1].LastSQLErrno != 1062 {
			t.Fatalf("channel 1 must preserve NULL lag and error state: %+v", rep.Channels[1])
		}
	})
}

func TestCollectMySQLDeadlocks_MySQLAndMariaDB(t *testing.T) {
	mysqlInfo := ClassifyMySQLFlavor("8.0.40", "MySQL Community Server", false)
	mariaInfo := ClassifyMySQLFlavor("11.4.3-MariaDB", "MariaDB Server", false)

	t.Run("MySQL STATUS disabled vs enabled", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tMeasure := time.Date(2026, 12, 13, 12, 30, 45, 123456000, time.UTC)
		mock.ExpectQuery(`SELECT COUNT, STATUS, UTC_TIMESTAMP\(6\)\s+FROM information_schema\.INNODB_METRICS`).
			WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS", "UTC_TIMESTAMP(6)"}).AddRow(0, "disabled", tMeasure))
		res, terr := CollectMySQLDeadlocks(context.Background(), db, mysqlInfo)
		if terr != nil || res.Status != model.DBDiagCapDisabled || res.MetricEnabled || res.TotalCount != nil || res.MeasuredAt != nil {
			t.Fatalf("disabled deadlock metric = (%+v, %v)", res, terr)
		}

		mock.ExpectQuery(`SELECT COUNT, STATUS, UTC_TIMESTAMP\(6\)\s+FROM information_schema\.INNODB_METRICS`).
			WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS", "UTC_TIMESTAMP(6)"}).AddRow(7, "enabled", tMeasure))
		res, terr = CollectMySQLDeadlocks(context.Background(), db, mysqlInfo)
		if terr != nil || res.Status != model.DBDiagCapAvailable || !res.MetricEnabled || res.TotalCount == nil || *res.TotalCount != 7 || res.MeasuredAt == nil || !res.MeasuredAt.Equal(tMeasure) {
			t.Fatalf("enabled deadlock metric = (%+v, %v), want count=7 measuredAt=%v", res, terr, tMeasure)
		}
	})

	t.Run("MariaDB numeric ENABLED 0, enabled 0 count, and enabled nonzero", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tMeasure := time.Date(2026, 12, 13, 12, 31, 0, 654321000, time.UTC)
		mock.ExpectQuery(`SELECT COUNT, ENABLED, UTC_TIMESTAMP\(6\)\s+FROM information_schema\.INNODB_METRICS`).
			WillReturnRows(sqlmock.NewRows([]string{"COUNT", "ENABLED", "UTC_TIMESTAMP(6)"}).AddRow(0, 0, tMeasure))
		res, terr := CollectMySQLDeadlocks(context.Background(), db, mariaInfo)
		if terr != nil || res.Status != model.DBDiagCapDisabled || res.MetricEnabled || res.TotalCount != nil || res.MeasuredAt != nil {
			t.Fatalf("MariaDB disabled = (%+v, %v)", res, terr)
		}

		mock.ExpectQuery(`SELECT COUNT, ENABLED, UTC_TIMESTAMP\(6\)\s+FROM information_schema\.INNODB_METRICS`).
			WillReturnRows(sqlmock.NewRows([]string{"COUNT", "ENABLED", "UTC_TIMESTAMP(6)"}).AddRow(0, 1, tMeasure))
		res, terr = CollectMySQLDeadlocks(context.Background(), db, mariaInfo)
		if terr != nil || res.Status != model.DBDiagCapAvailable || !res.MetricEnabled || res.TotalCount == nil || *res.TotalCount != 0 || res.MeasuredAt == nil || !res.MeasuredAt.Equal(tMeasure) {
			t.Fatalf("MariaDB enabled-zero = (%+v, %v)", res, terr)
		}

		mock.ExpectQuery(`SELECT COUNT, ENABLED, UTC_TIMESTAMP\(6\)\s+FROM information_schema\.INNODB_METRICS`).
			WillReturnRows(sqlmock.NewRows([]string{"COUNT", "ENABLED", "UTC_TIMESTAMP(6)"}).AddRow(12, 1, tMeasure))
		res, terr = CollectMySQLDeadlocks(context.Background(), db, mariaInfo)
		if terr != nil || res.Status != model.DBDiagCapAvailable || !res.MetricEnabled || res.TotalCount == nil || *res.TotalCount != 12 || res.MeasuredAt == nil || !res.MeasuredAt.Equal(tMeasure) {
			t.Fatalf("MariaDB enabled-nonzero = (%+v, %v)", res, terr)
		}
	})
}

func TestProbeAndOverview_PartialVisibilityAndUnavailableLockWaitTables(t *testing.T) {
	t.Run("missing global PROCESS denies sessions on both probe and overview without fabricating 0", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		info := ClassifyMySQLFlavor("8.4.3", "MySQL Community Server", false)
		// Probe expectations: account has USAGE only (no PROCESS), and data_lock_waits is denied.
		mock.ExpectQuery(`SELECT CURRENT_USER\(\)`).WillReturnRows(sqlmock.NewRows([]string{"u"}).AddRow("weak@%"))
		mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"g"}).
			AddRow("GRANT USAGE ON *.* TO `weak`@`%`").
			AddRow("GRANT SELECT ON `performance_schema`.`data_locks` TO `weak`@`%`"))
		mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`SELECT ENGINE_LOCK_ID FROM performance_schema\.data_locks LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
		mock.ExpectQuery(`SELECT REQUESTING_ENGINE_LOCK_ID FROM performance_schema\.data_lock_waits LIMIT 1`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})
		mock.ExpectQuery(`SELECT THREAD_ID FROM performance_schema\.threads LIMIT 1`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})
		mock.ExpectQuery(`SELECT trx_id FROM information_schema\.INNODB_TRX LIMIT 1`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied; you need PROCESS"})
		mock.ExpectQuery(`^SHOW REPLICA STATUS$`).WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		mock.ExpectQuery(`FROM performance_schema\.replication_group_members`).WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "denied"})
		mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`SELECT DIGEST FROM performance_schema\.events_statements_summary_by_digest LIMIT 1`).
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "denied"})

		res, err := ProbeMySQLCapabilities(context.Background(), db, info, model.DBDiagCredKindDiagnosticRO)
		if err != nil {
			t.Fatalf("ProbeMySQLCapabilities: %v", err)
		}
		if res.Capabilities.Sessions != model.DBDiagCapDenied || res.Capabilities.Locks != model.DBDiagCapDenied {
			t.Fatalf("expected sessions=denied and locks=denied, got %+v", res.Capabilities)
		}

		// Overview lock collection with hasProcessPriv=false must keep ActiveSessions=nil and sessionsCap=denied.
		mock.ExpectQuery(`FROM information_schema\.INNODB_TRX`).WithArgs(maxSessionRows + 1).
			WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		locks, sessCap, terr := CollectMySQLLocks(context.Background(), db, info, false, nil)
		if terr != nil {
			t.Fatalf("unexpected transport error: %v", terr)
		}
		if sessCap != model.DBDiagCapDenied || locks.ActiveSessions != nil || locks.Status != model.DBDiagCapDenied || locks.BlockedSessions != nil {
			t.Fatalf("partial visibility must stay denied with nil counts, got sessCap=%s locks=%+v", sessCap, locks)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("probeSingleQueryCapability checks rows.Err()", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		rows := sqlmock.NewRows([]string{"ID"}).AddRow(1).AddRow(2).RowError(1, fmt.Errorf("stream broken"))
		mock.ExpectQuery(`SELECT ID FROM information_schema\.PROCESSLIST LIMIT 1`).WillReturnRows(rows)
		capStatus, terr := probeSingleQueryCapability(context.Background(), db, `SELECT ID FROM information_schema.PROCESSLIST LIMIT 1`)
		if terr != nil || capStatus != model.DBDiagCapUnknown {
			t.Fatalf("expected rows.Err() to surface unknown instead of available, got cap=%q err=%v", capStatus, terr)
		}
	})
}

func TestMySQLCollector_PostVersionTimeoutIsUnreachable_DisabledOptionalPanelPreservesHealthy(t *testing.T) {
	t.Run("version read succeeds then panel 1 times out -> ErrTargetUnreachable", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@version, @@version_comment`).
			WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.40", "MySQL Community Server"))
		mock.ExpectQuery(`SHOW VARIABLES LIKE 'wsrep_on'`).WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))
		mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT PROCESS, REPLICATION CLIENT ON *.* TO `diag`@`%`"))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WithArgs(maxSessionRows + 1).
			WillReturnError(context.DeadlineExceeded)

		collector := &MySQLCollector{
			openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
			now:    time.Now,
		}
		_, colErr := collector.CollectOverview(context.Background(), "ignored", DSNPolicy{}, TargetPin{Host: "10.0.0.1", Port: 3306}, model.DefaultDBDiagThresholds())
		if !errors.Is(colErr, ErrTargetUnreachable) {
			t.Fatalf("expected ErrTargetUnreachable on panel timeout after version read, got %v", colErr)
		}
	})

	t.Run("optional disabled deadlock metric preserves healthy status and available panels", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT @@version, @@version_comment`).
			WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.40", "MySQL Community Server"))
		mock.ExpectQuery(`SHOW VARIABLES LIKE 'wsrep_on'`).WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))
		mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT PROCESS, REPLICATION CLIENT ON *.* TO `diag`@`%`"))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WithArgs(maxSessionRows + 1).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "DB", "COMMAND", "STATE", "TIME"}))
		mock.ExpectQuery(`FROM information_schema\.INNODB_TRX`).WithArgs(maxSessionRows + 1).
			WillReturnRows(sqlmock.NewRows([]string{"id", "tid", "age", "wait", "rl", "rm"}))
		mock.ExpectQuery(`SELECT COUNT\(\*\)`).WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))
		mock.ExpectQuery(`SELECT MAX\(CASE`).WillReturnRows(sqlmock.NewRows([]string{"ma", "mw"}).AddRow(nil, nil))
		mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`FROM performance_schema\.data_lock_waits`).WithArgs(maxLockWaitRows + 1).
			WillReturnRows(sqlmock.NewRows([]string{"wp", "bp", "wt", "wlt", "wlm", "wls", "os", "on", "idx", "blt", "blm", "bls"}))
		mock.ExpectQuery(`SELECT COUNT\(DISTINCT wt\.PROCESSLIST_ID\)`).WillReturnRows(sqlmock.NewRows([]string{"b", "r"}).AddRow(0, 0))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WithArgs(maxMetadataLockRows + 1).
			WillReturnRows(sqlmock.NewRows([]string{"pid", "ot", "os", "on", "lt", "ld", "ls"}))
		mock.ExpectQuery(`^SHOW REPLICA STATUS$`).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
		mock.ExpectQuery(`FROM performance_schema\.replication_group_members`).WillReturnRows(sqlmock.NewRows([]string{"h", "p", "r", "s", "q", "a"}))
		mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS", "UTC_TIMESTAMP(6)"}).AddRow(0, "disabled", time.Now().UTC()))
		mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
		mock.ExpectQuery(`FROM performance_schema\.events_statements_summary_by_digest`).WithArgs(maxSlowDigestRows).
			WillReturnRows(sqlmock.NewRows([]string{"sn", "d", "dt", "cs", "sw", "aw", "mw", "re", "rs", "tmp", "fs"}))

		collector := &MySQLCollector{
			openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
			now:    time.Now,
		}
		ov, colErr := collector.CollectOverview(context.Background(), "ignored", DSNPolicy{}, TargetPin{Host: "10.0.0.1", Port: 3306}, model.DefaultDBDiagThresholds())
		if colErr != nil {
			t.Fatalf("unexpected error: %v", colErr)
		}
		if ov.Status != model.DBDiagStatusHealthy || ov.Deadlocks.Status != model.DBDiagCapDisabled || ov.Locks.Status != model.DBDiagCapAvailable || ov.Replication.Status != model.DBDiagCapAvailable {
			t.Fatalf("unexpected overview with disabled deadlocks: %+v", ov)
		}
	})
}

func TestMySQLCollector_ProbeProductionOverprivilegedRejected(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT @@version, @@version_comment`).
		WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.40", "MySQL Community Server"))
	mock.ExpectQuery(`SHOW VARIABLES LIKE 'wsrep_on'`).WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))
	mock.ExpectQuery(`SELECT CURRENT_USER\(\)`).WillReturnRows(sqlmock.NewRows([]string{"u"}).AddRow("root@%"))
	mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"))
	mock.ExpectQuery(`SELECT ID FROM information_schema\.PROCESSLIST LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"ID"}))
	mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
	mock.ExpectQuery(`SELECT ENGINE_LOCK_ID FROM performance_schema\.data_locks LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT REQUESTING_ENGINE_LOCK_ID FROM performance_schema\.data_lock_waits LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT THREAD_ID FROM performance_schema\.threads LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT trx_id FROM information_schema\.INNODB_TRX LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SHOW REPLICA STATUS`).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
	mock.ExpectQuery(`FROM performance_schema\.replication_group_members`).WillReturnRows(sqlmock.NewRows([]string{"h", "p", "r", "s", "q", "a"}))
	mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS", "UTC_TIMESTAMP(6)"}).AddRow(0, "enabled", time.Now().UTC()))
	mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
	mock.ExpectQuery(`SELECT DIGEST FROM performance_schema\.events_statements_summary_by_digest LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"DIGEST"}))

	collector := &MySQLCollector{
		openDB: func(context.Context, string, DSNPolicy, *TargetPin) (*sql.DB, error) { return db, nil },
		now:    time.Now,
	}
	res, probeErr := collector.ProbeCredential(context.Background(), "ignored", model.DBDiagCredKindDiagnosticRO, DSNPolicy{IsProduction: true})
	if !errors.Is(probeErr, ErrCredentialOverprivileged) || !res.Overprivileged {
		t.Fatalf("expected ErrCredentialOverprivileged in production, got res=%+v err=%v", res, probeErr)
	}
}
