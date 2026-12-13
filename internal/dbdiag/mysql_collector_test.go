package dbdiag

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestBuildLockSummary_BlockingTreeAndCycles(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 10, 0, time.UTC)
	started := now.Add(-45 * time.Second)
	waitStarted := now.Add(-8 * time.Second)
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
			{trxID: "9001", sessionID: 101, startedAt: &started, rowsLocked: 1, rowsModified: 1},
			{trxID: "9002", sessionID: 102, startedAt: &waitStarted, waitStartAt: &waitStarted, rowsLocked: 1},
			{trxID: "9003", sessionID: 103, startedAt: &waitStarted, waitStartAt: &waitStarted, rowsLocked: 1},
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
		now,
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
	// Root blocker 101 must sort first.
	if len(summary.Sessions) != 3 || summary.Sessions[0].SessionID != "101" || !summary.Sessions[0].IsRootBlocker || summary.Sessions[0].BlockedCount != 1 {
		t.Fatalf("unexpected root blocker ordering: %+v", summary.Sessions)
	}

	// Cycle handling: 201 -> 202 -> 201 must not hang and must mark partialTree=true.
	cyclic := BuildLockSummary(
		[]rawProcessRow{{sessionID: 201}, {sessionID: 202}},
		nil,
		[]rawLockWaitRow{{waiterSessionID: 201, blockerSessionID: 202}, {waiterSessionID: 202, blockerSessionID: 201}},
		now,
	)
	if !cyclic.PartialTree || cyclic.RootBlockerCount == nil || *cyclic.RootBlockerCount != 0 {
		t.Fatalf("expected cycle partialTree=true rootBlockerCount=0, got %+v", cyclic)
	}
}

func TestCollectMySQLReplication_NeverRetries1227AndPreservesNullLag(t *testing.T) {
	t.Run("MySQL 8.4 auth error 1227 does NOT fall back to SHOW SLAVE STATUS", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`^SHOW REPLICA STATUS$`).WillReturnError(&mysqldriver.MySQLError{Number: 1227, Message: "Access denied"})
		rep := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("8.4.3", "MySQL", false))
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

		rep := CollectMySQLReplication(context.Background(), db, ClassifyMySQLFlavor("10.11.8-MariaDB", "MariaDB", false))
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

func TestCollectMySQLDeadlocks_DisabledVsEnabled(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS"}).AddRow(0, "disabled"))
	res := CollectMySQLDeadlocks(context.Background(), db)
	if res.Status != model.DBDiagCapDisabled || res.MetricEnabled || res.TotalCount != nil {
		t.Fatalf("disabled deadlock metric must return status=disabled and TotalCount=nil, got %+v", res)
	}

	mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).
		WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS"}).AddRow(7, "enabled"))
	res = CollectMySQLDeadlocks(context.Background(), db)
	if res.Status != model.DBDiagCapAvailable || !res.MetricEnabled || res.TotalCount == nil || *res.TotalCount != 7 {
		t.Fatalf("enabled deadlock metric = %+v, want count=7", res)
	}
}

func TestMySQLCollector_ProbeProductionOverprivilegedRejected(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`SELECT @@version, @@version_comment`).
		WillReturnRows(sqlmock.NewRows([]string{"v", "c"}).AddRow("8.0.40", "MySQL Community Server"))
	mock.ExpectQuery(`SHOW STATUS LIKE 'wsrep_on'`).WillReturnRows(sqlmock.NewRows([]string{"k", "v"}))
	mock.ExpectQuery(`SELECT CURRENT_USER\(\)`).WillReturnRows(sqlmock.NewRows([]string{"u"}).AddRow("root@%"))
	mock.ExpectQuery(`SHOW GRANTS`).WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"))
	mock.ExpectQuery(`SELECT ID FROM information_schema\.PROCESSLIST LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"ID"}))
	mock.ExpectQuery(`SELECT @@performance_schema`).WillReturnRows(sqlmock.NewRows([]string{"ps"}).AddRow("1"))
	mock.ExpectQuery(`SELECT ENGINE_LOCK_ID FROM performance_schema\.data_locks LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SELECT trx_id FROM information_schema\.INNODB_TRX LIMIT 1`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(`SHOW REPLICA STATUS`).WillReturnRows(sqlmock.NewRows([]string{"Channel_Name"}))
	mock.ExpectQuery(`FROM performance_schema\.replication_group_members`).WillReturnRows(sqlmock.NewRows([]string{"h", "p", "r", "s", "q", "a"}))
	mock.ExpectQuery(`FROM information_schema\.INNODB_METRICS`).WillReturnRows(sqlmock.NewRows([]string{"COUNT", "STATUS"}).AddRow(0, "enabled"))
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
