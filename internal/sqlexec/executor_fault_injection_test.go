package sqlexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func expectMySQLTableSafety(mock sqlmock.Sqlmock, dbName, tableName, storageEngine string, hasPK bool) {
	mock.ExpectQuery(`SELECT VERSION\(\)`).
		WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
	mock.ExpectQuery(`SELECT @@version_comment`).
		WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
	mock.ExpectQuery(`FROM information_schema\.TABLES`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME", "TABLE_TYPE", "ENGINE"}).
			AddRow(tableName, "BASE TABLE", storageEngine))
	mock.ExpectQuery(`FROM information_schema\.COLUMNS`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{
			"COLUMN_NAME", "DATA_TYPE", "COLUMN_TYPE", "EXTRA", "GENERATION_EXPRESSION",
			"IS_NULLABLE", "COLUMN_DEFAULT",
			"CHARACTER_MAXIMUM_LENGTH", "CHARACTER_OCTET_LENGTH",
			"NUMERIC_PRECISION", "NUMERIC_SCALE", "DATETIME_PRECISION",
			"CHARACTER_SET_NAME",
		}).
			AddRow("id", "bigint", "bigint unsigned", "auto_increment", "", "NO", nil, nil, nil, int64(20), int64(0), nil, "").
			AddRow("status", "varchar", "varchar(32)", "", "", "NO", nil, int64(32), int64(128), nil, nil, nil, "utf8mb4"))

	pkRows := sqlmock.NewRows([]string{"COLUMN_NAME"})
	if hasPK {
		pkRows.AddRow("id")
	}
	mock.ExpectQuery(`FROM information_schema\.KEY_COLUMN_USAGE`).
		WithArgs(dbName, tableName).
		WillReturnRows(pkRows)

	mock.ExpectQuery(`FROM information_schema\.TRIGGERS`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))
	mock.ExpectQuery(`FROM information_schema\.REFERENTIAL_CONSTRAINTS`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))
	mock.ExpectQuery(`FROM information_schema\.REFERENTIAL_CONSTRAINTS`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))
	mock.ExpectQuery(`FROM information_schema\.REFERENTIAL_CONSTRAINTS`).
		WithArgs(dbName, tableName).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))

	ukRows := sqlmock.NewRows([]string{"INDEX_NAME", "COLUMN_NAME", "IS_NULLABLE", "SUB_PART"})
	if hasPK {
		ukRows.AddRow("PRIMARY", "id", "NO", 0)
	}
	mock.ExpectQuery(`FROM information_schema\.STATISTICS s`).
		WithArgs(dbName, tableName).
		WillReturnRows(ukRows)

	mock.ExpectQuery(`SELECT @@global\.log_bin, @@global\.binlog_format, @@global\.binlog_row_image`).
		WillReturnRows(sqlmock.NewRows([]string{"lb", "bf", "bri"}).AddRow("1", "ROW", "FULL"))
	mock.ExpectQuery(`SHOW VARIABLES LIKE 'wsrep_on'`).
		WillReturnRows(sqlmock.NewRows([]string{"Variable_name", "Value"}))
	mock.ExpectQuery(`SELECT @@global\.read_only`).
		WillReturnRows(sqlmock.NewRows([]string{"ro"}).AddRow("0"))
	mock.ExpectQuery(`SELECT @@global\.super_read_only`).
		WillReturnRows(sqlmock.NewRows([]string{"sro"}).AddRow("0"))
	mock.ExpectQuery(`SHOW SLAVE STATUS`).
		WillReturnRows(sqlmock.NewRows([]string{"Slave_IO_State"}))
	mock.ExpectQuery(`FROM performance_schema\.replication_group_member_stats`).
		WillReturnRows(sqlmock.NewRows([]string{"cnt"}).AddRow(0))
	mock.ExpectQuery(`SHOW SLAVE HOSTS`).
		WillReturnRows(sqlmock.NewRows([]string{"Server_id"}))

	if strings.EqualFold(storageEngine, "InnoDB") {
		mock.ExpectQuery(`FROM information_schema\.INNODB_TABLES`).
			WithArgs(dbName + "/" + tableName).
			WillReturnRows(sqlmock.NewRows([]string{"TOTAL_ROW_VERSIONS"}).AddRow(0))
	}
}

func expectMySQLPreExecCoords(mock sqlmock.Sqlmock, tableName string) {
	mock.ExpectQuery(`SHOW CREATE TABLE`).
		WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
			AddRow(tableName, "CREATE TABLE `"+tableName+"` (`id` bigint unsigned NOT NULL, `status` varchar(32) NOT NULL, PRIMARY KEY (`id`)) ENGINE=InnoDB"))
	mock.ExpectQuery(`SELECT @@global\.binlog_format, @@global\.binlog_row_image`).
		WillReturnRows(sqlmock.NewRows([]string{"bf", "bri"}).AddRow("ROW", "FULL"))
	mock.ExpectQuery(`SELECT @@global\.gtid_executed`).
		WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow("11111111-1111-1111-1111-111111111111:1-4"))
	mock.ExpectQuery(`SHOW MASTER STATUS`).
		WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).
			AddRow("mysql-bin.000001", "154", "", "", "11111111-1111-1111-1111-111111111111:1-4"))
}

func expectMySQLPostExecCoords(mock sqlmock.Sqlmock, gtid string) {
	mock.ExpectQuery(`SELECT @@global\.gtid_executed`).
		WillReturnRows(sqlmock.NewRows([]string{"g"}).AddRow(gtid))
	mock.ExpectQuery(`SHOW MASTER STATUS`).
		WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB", "Binlog_Ignore_DB", "Executed_Gtid_Set"}).
			AddRow("mysql-bin.000001", "320", "", "", gtid))
}

func expectMySQLGTIDTrackerInit(mock sqlmock.Sqlmock, threadID uint64) {
	mock.ExpectQuery(`SELECT THREAD_ID FROM performance_schema\.threads`).
		WillReturnRows(sqlmock.NewRows([]string{"THREAD_ID"}).AddRow(threadID))
}

func expectMySQLGTIDPrepare(mock sqlmock.Sqlmock, threadID uint64, maxEventID int64) {
	mock.ExpectQuery(`SELECT COALESCE\(MAX\(EVENT_ID\), 0\) FROM performance_schema\.events_transactions_history`).
		WithArgs(threadID).
		WillReturnRows(sqlmock.NewRows([]string{"max_ev"}).AddRow(maxEventID))
}

func expectMySQLGTIDRecord(mock sqlmock.Sqlmock, threadID, prevEventID, newEventID uint64, gtid string) {
	mock.ExpectQuery(`SELECT EVENT_ID, GTID\s+FROM performance_schema\.events_transactions_history`).
		WithArgs(threadID, prevEventID).
		WillReturnRows(sqlmock.NewRows([]string{"EVENT_ID", "GTID"}).AddRow(newEventID, gtid))
}

func baseMySQLArchiveStep(action string) model.SQLExecPlanStep {
	step := model.SQLExecPlanStep{
		Ordinal:          1,
		Kind:             model.SQLExecModeThrottledArchive,
		DMLKind:          "delete",
		DatabaseName:     "shop",
		TableName:        "orders",
		StorageEngine:    "InnoDB",
		PKColumn:         "id",
		PKType:           "uint64",
		ArchiveAction:    action,
		LockSelectSQL:    "SELECT `id` FROM `shop`.`orders` WHERE " + cursorPredicatePlaceholder + "(`status` = 'old') ORDER BY `id` ASC LIMIT " + batchSizePlaceholder + " FOR UPDATE",
		ApplySQLTemplate: "DELETE FROM `shop`.`orders` WHERE `id` IN (" + pkListPlaceholder + ")",
	}
	if action == model.ArchiveActionCopyThenDelete {
		step.ArchiveTargetTable = "orders_archive"
		step.CopySQLTemplate = "INSERT INTO `shop`.`orders_archive` (`id`, `status`) SELECT `id`, `status` FROM `shop`.`orders` WHERE `id` IN (" + pkListPlaceholder + ")"
	}
	return step
}

func baseMySQLBatchedStep() model.SQLExecPlanStep {
	return model.SQLExecPlanStep{
		Ordinal:             1,
		Kind:                model.SQLExecModeDMLBatched,
		DMLKind:             "update",
		DatabaseName:        "shop",
		TableName:           "orders",
		StorageEngine:       "InnoDB",
		PKColumn:            "id",
		PKType:              "uint64",
		ModifiedColumns:     []string{"status"},
		ModifiedColumnTypes: map[string]string{"status": "varchar"},
		LockSelectSQL:       "SELECT `id` FROM `shop`.`orders` WHERE " + cursorPredicatePlaceholder + "(`status` = 'pending') ORDER BY `id` ASC LIMIT " + batchSizePlaceholder + " FOR UPDATE",
		ApplySQLTemplate:    "UPDATE `shop`.`orders` SET `status` = 'archived' WHERE `id` IN (" + pkListPlaceholder + ")",
	}
}

func TestExecuteMySQLArchiveOnConn_PurgeCommitAmbiguityReturnsUnknown(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	step := baseMySQLArchiveStep(model.ArchiveActionPurge)
	bounds := model.SQLExecPlanBounds{
		BatchSize:    50,
		LagCheckMode: model.SQLExecLagCheckOff,
		ArchiveOptions: &model.SQLExecArchiveBounds{
			MinBatchSize:         10,
			MaxBatchSize:         100,
			TargetBatchLatencyMs: 500,
			MaxThreadsRunning:    64,
		},
	}

	mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
	expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
	expectMySQLPreExecCoords(mock, "orders")
	expectMySQLGTIDTrackerInit(mock, 101)
	expectMySQLGTIDPrepare(mock, 101, 10)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`orders` WHERE (`status` = 'old') ORDER BY `id` ASC LIMIT 50 FOR UPDATE")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)).AddRow(uint64(2)))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `shop`.`orders` WHERE `id` IN (1, 2)")).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit().WillReturnError(io.EOF)

	exec := NewExecutor()
	st := newArchiveAIMDState(bounds, step, BatchedExecResumeState{})
	res := exec.executeMySQLArchiveOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, BatchedExecCallbacks{})
	if res.Outcome != ExecOutcomeUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous {
		t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeUnknown, model.SQLExecErrCommitAmbiguous)
	}
	if res.RecoveryCoords == nil {
		t.Fatal("expected non-nil RecoveryCoords on ambiguous archive commit")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations unmet: %v", err)
	}
}

func TestExecuteMySQLArchiveOnConn_CopyThenDeletePreCommitErrorReturnsFailed(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	step := baseMySQLArchiveStep(model.ArchiveActionCopyThenDelete)
	bounds := model.SQLExecPlanBounds{
		BatchSize:    50,
		LagCheckMode: model.SQLExecLagCheckOff,
		ArchiveOptions: &model.SQLExecArchiveBounds{
			MinBatchSize:         10,
			MaxBatchSize:         100,
			TargetBatchLatencyMs: 500,
			MaxThreadsRunning:    64,
		},
	}

	mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
	expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
	expectMySQLTableSafety(mock, "shop", "orders_archive", "InnoDB", true)
	expectMySQLPreExecCoords(mock, "orders")
	expectMySQLGTIDTrackerInit(mock, 202)
	expectMySQLGTIDPrepare(mock, 202, 20)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`orders` WHERE (`status` = 'old') ORDER BY `id` ASC LIMIT 50 FOR UPDATE")).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)).AddRow(uint64(11)))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO `shop`.`orders_archive` (`id`, `status`) SELECT `id`, `status` FROM `shop`.`orders` WHERE `id` IN (10, 11)")).
		WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `shop`.`orders` WHERE `id` IN (10, 11)")).
		WillReturnError(&mysqldriver.MySQLError{Number: 1213, Message: "Deadlock found when trying to get lock"})
	mock.ExpectRollback()
	expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-4")

	exec := NewExecutor()
	st := newArchiveAIMDState(bounds, step, BatchedExecResumeState{})
	res := exec.executeMySQLArchiveOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, BatchedExecCallbacks{})
	if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrTargetError {
		t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrTargetError)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations unmet: %v", err)
	}
}

func TestExecuteMySQLArchiveOnConn_ResumeCursorAndAIMDLagBackoff(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	step := baseMySQLArchiveStep(model.ArchiveActionPurge)
	bounds := model.SQLExecPlanBounds{
		BatchSize:         20,
		MaxLagMs:          500,
		LagCheckMode:      model.SQLExecLagCheckRequired,
		LagHoldTimeoutSec: 10,
		SleepMs:           1,
		ArchiveOptions: &model.SQLExecArchiveBounds{
			MinBatchSize:         10,
			MaxBatchSize:         100,
			TargetBatchLatencyMs: 500,
			MaxThreadsRunning:    64,
			EstimatedRows:        100,
		},
	}
	resume := BatchedExecResumeState{
		HasCursor:    true,
		LastCursorPK: "100",
		StartBatch:   2,
		RowsMatched:  40,
		RowsAffected: 40,
	}

	mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
	expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
	expectMySQLPreExecCoords(mock, "orders")
	expectMySQLGTIDTrackerInit(mock, 303)
	expectMySQLGTIDPrepare(mock, 303, 30)
	mock.ExpectBegin()

	// First lag probe reports 1200ms (> 500ms) -> AIMD halves batch size 20 -> 10 before locking.
	// Resumed cursor MUST bind (`id` > 100) AND LIMIT 10.
	pkRows := sqlmock.NewRows([]string{"id"})
	pkListParts := make([]string, 0, 10)
	for pk := uint64(101); pk <= 110; pk++ {
		pkRows.AddRow(pk)
		pkListParts = append(pkListParts, fmt.Sprintf("%d", pk))
	}
	mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`orders` WHERE (`id` > 100) AND (`status` = 'old') ORDER BY `id` ASC LIMIT 10 FOR UPDATE")).
		WillReturnRows(pkRows)
	mock.ExpectExec(regexp.QuoteMeta("DELETE FROM `shop`.`orders` WHERE `id` IN (" + strings.Join(pkListParts, ", ") + ")")).
		WillReturnResult(sqlmock.NewResult(0, 10))
	mock.ExpectCommit()
	expectMySQLGTIDRecord(mock, 303, 30, 31, "11111111-1111-1111-1111-111111111111:5")
	expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-5")

	var (
		lagCalls     atomic.Int32
		controlCalls atomic.Int32
		progressMu   sync.Mutex
		progressLog  []BatchedProgressUpdate
	)
	cb := BatchedExecCallbacks{
		LagProbeOverride: func(context.Context) (ReplicaLagProbe, error) {
			if lagCalls.Add(1) == 1 {
				return ReplicaLagProbe{HasReplica: true, Measured: true, LagMs: 1200}, nil
			}
			return ReplicaLagProbe{HasReplica: true, Measured: true, LagMs: 100}, nil
		},
		ThreadsProbeOverride: func(context.Context) (int64, bool, error) {
			return 12, true, nil
		},
		PollControl: func(context.Context) (BatchedControlSnapshot, error) {
			// Calls 1 & 2 happen before/during lag hold on batch 3; call 3 pauses before batch 4.
			if controlCalls.Add(1) >= 3 {
				return BatchedControlSnapshot{
					SignalSeq:     9,
					ControlSignal: model.SQLExecSignalPause,
				}, nil
			}
			return BatchedControlSnapshot{}, nil
		},
		ReportProgress: func(_ context.Context, upd BatchedProgressUpdate) error {
			progressMu.Lock()
			progressLog = append(progressLog, upd)
			progressMu.Unlock()
			return nil
		},
	}

	exec := NewExecutor()
	st := newArchiveAIMDState(bounds, step, resume)
	res := exec.executeMySQLArchiveOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, cb)
	if res.Outcome != ExecOutcomePaused {
		t.Fatalf("got outcome=%q code=%q summary=%q, want paused", res.Outcome, res.ErrorCode, res.ErrorSummary)
	}
	if !res.HasCursor || res.LastCursorPK != "110" || res.BatchCount != 3 || res.AckedSignalSeq != 9 {
		t.Fatalf("unexpected paused checkpoint: hasCursor=%v lastPK=%q batch=%d ackSeq=%d", res.HasCursor, res.LastCursorPK, res.BatchCount, res.AckedSignalSeq)
	}
	if res.RowsAffected != 50 {
		t.Fatalf("RowsAffected = %d, want 50 (40 resumed + 10 new)", res.RowsAffected)
	}

	progressMu.Lock()
	defer progressMu.Unlock()
	var sawLagHoldBackoff, sawCheckpointCursor bool
	for _, upd := range progressLog {
		if upd.ThrottleState != nil && upd.ThrottleState.Throttled && upd.ThrottleState.ThrottleReason == model.ThrottleReasonLagHold && upd.ThrottleState.BatchSize == 10 && upd.ThrottleState.AIMDAction == model.AIMDActionDecrease {
			sawLagHoldBackoff = true
		}
		if upd.HasCursor && upd.LastCursorPK == "110" && upd.CurrentBatch == 3 {
			sawCheckpointCursor = true
		}
	}
	if !sawLagHoldBackoff {
		t.Fatalf("expected throttled AIMD lag-hold backoff progress update (batchSize 20 -> 10), got %+v", progressLog)
	}
	if !sawCheckpointCursor {
		t.Fatalf("expected checkpoint progress update with cursor 110 on batch 3, got %+v", progressLog)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations unmet: %v", err)
	}
}

func TestExecuteMySQLArchiveOnConn_SourceTableDriftFailsClosed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		storageEngine string
		hasPK         bool
	}{
		{name: "wrong_storage_engine_myisam", storageEngine: "MyISAM", hasPK: true},
		{name: "missing_primary_key", storageEngine: "InnoDB", hasPK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			conn, err := db.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()

			step := baseMySQLArchiveStep(model.ArchiveActionPurge)
			bounds := model.SQLExecPlanBounds{
				BatchSize:    50,
				LagCheckMode: model.SQLExecLagCheckOff,
			}

			mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
			expectMySQLTableSafety(mock, "shop", "orders", tc.storageEngine, tc.hasPK)
			// No ExpectBegin(): drift MUST fail closed before any write transaction starts.

			exec := NewExecutor()
			st := newArchiveAIMDState(bounds, step, BatchedExecResumeState{})
			res := exec.executeMySQLArchiveOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, BatchedExecCallbacks{})
			if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrPlanMismatch {
				t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrPlanMismatch)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatalf("sqlmock expectations unmet: %v", err)
			}
		})
	}
}

func TestExecuteMySQLBatchedOnConn_CommitAmbiguityAndMaxRowsGuard(t *testing.T) {
	t.Parallel()

	t.Run("commit_ambiguity_returns_unknown", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		step := baseMySQLBatchedStep()
		bounds := model.SQLExecPlanBounds{
			MaxAffectedRows: 10,
			BatchSize:       100,
			LagCheckMode:    model.SQLExecLagCheckOff,
		}

		mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
		expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
		expectMySQLPreExecCoords(mock, "orders")
		expectMySQLGTIDTrackerInit(mock, 401)
		expectMySQLGTIDPrepare(mock, 401, 40)
		mock.ExpectBegin()
		// remaining=10 -> fetchLimit = min(BatchSize=100, remaining+1=11) = 11.
		mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`orders` WHERE (`status` = 'pending') ORDER BY `id` ASC LIMIT 11 FOR UPDATE")).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)).AddRow(uint64(2)))
		mock.ExpectExec(regexp.QuoteMeta("UPDATE `shop`.`orders` SET `status` = 'archived' WHERE `id` IN (1, 2)")).
			WillReturnResult(sqlmock.NewResult(0, 2))
		mock.ExpectCommit().WillReturnError(io.EOF)

		exec := NewExecutor()
		st := newBatchedRuntimeState(bounds, BatchedExecResumeState{})
		res := exec.executeMySQLBatchedOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, BatchedExecCallbacks{})
		if res.Outcome != ExecOutcomeUnknown || res.ErrorCode != model.SQLExecErrCommitAmbiguous {
			t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeUnknown, model.SQLExecErrCommitAmbiguous)
		}
		if res.RecoveryCoords == nil {
			t.Fatal("expected non-nil RecoveryCoords on ambiguous batched commit")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("max_affected_rows_exceeded_rolls_back_without_apply", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		step := baseMySQLBatchedStep()
		bounds := model.SQLExecPlanBounds{
			MaxAffectedRows: 2,
			BatchSize:       100,
			LagCheckMode:    model.SQLExecLagCheckOff,
		}

		mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
		expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
		expectMySQLPreExecCoords(mock, "orders")
		expectMySQLGTIDTrackerInit(mock, 402)
		expectMySQLGTIDPrepare(mock, 402, 41)
		mock.ExpectBegin()
		// fetchLimit = min(BatchSize=100, remaining+1=3) = 3; returning 3 rows exceeds MaxAffectedRows=2.
		mock.ExpectQuery(regexp.QuoteMeta("SELECT `id` FROM `shop`.`orders` WHERE (`status` = 'pending') ORDER BY `id` ASC LIMIT 3 FOR UPDATE")).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(1)).AddRow(uint64(2)).AddRow(uint64(3)))
		mock.ExpectRollback()
		expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-4")

		exec := NewExecutor()
		st := newBatchedRuntimeState(bounds, BatchedExecResumeState{})
		res := exec.executeMySQLBatchedOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, BatchedExecCallbacks{})
		if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrRowCapExceeded {
			t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrRowCapExceeded)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0 (ApplySQLTemplate must never run)", res.RowsAffected)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("active_freeze_halts_cleanly_without_opening_write_tx", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		step := baseMySQLBatchedStep()
		bounds := model.SQLExecPlanBounds{
			MaxAffectedRows: 10,
			BatchSize:       100,
			LagCheckMode:    model.SQLExecLagCheckOff,
		}

		mock.ExpectExec(`SET SESSION innodb_lock_wait_timeout = 5`).WillReturnResult(sqlmock.NewResult(0, 0))
		expectMySQLTableSafety(mock, "shop", "orders", "InnoDB", true)
		expectMySQLPreExecCoords(mock, "orders")
		expectMySQLGTIDTrackerInit(mock, 403)
		// No ExpectBegin(): active freeze MUST pause cleanly before opening a write transaction.
		expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-4")

		cb := BatchedExecCallbacks{
			PollControl: func(context.Context) (BatchedControlSnapshot, error) {
				return BatchedControlSnapshot{FreezeActive: true}, nil
			},
		}

		exec := NewExecutor()
		st := newBatchedRuntimeState(bounds, BatchedExecResumeState{})
		res := exec.executeMySQLBatchedOnConn(context.Background(), conn, model.DBExecEngineMySQL, step, bounds, st, 5*time.Second, cb)
		if res.Outcome != ExecOutcomePaused || res.ErrorCode != model.SQLExecErrFreezeActive {
			t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomePaused, model.SQLExecErrFreezeActive)
		}
		if res.BatchCount != 0 || res.RowsAffected != 0 {
			t.Fatalf("expected zero batches/rows under freeze, got batches=%d rows=%d", res.BatchCount, res.RowsAffected)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})
}

func TestExecutePGLocalRollback_InputValidationGuards(t *testing.T) {
	t.Parallel()

	exec := NewExecutor()
	unreachableDSN := "postgres://user:pass@127.0.0.1:1/nonexistent?sslmode=disable"

	t.Run("invalid_rollback_schema_or_table_fails_before_connect", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name   string
			schema string
			table  string
		}{
			{name: "wrong_schema", schema: "public", table: "rb_sqlexec_000001"},
			{name: "empty_schema", schema: "", table: "rb_sqlexec_000001"},
			{name: "empty_table", schema: model.PGRollbackSchemaName, table: ""},
			{name: "non_rb_prefix", schema: model.PGRollbackSchemaName, table: "orders"},
			{name: "sql_injection_table", schema: model.PGRollbackSchemaName, table: "rb_1;DROP TABLE orders"},
		}
		for _, tc := range cases {
			res := exec.ExecutePGLocalRollback(
				context.Background(),
				unreachableDSN,
				DSNPolicy{},
				TargetPin{Host: "127.0.0.1", Port: 1},
				model.SQLExecPlanStep{
					DatabaseName:    "appdb",
					SchemaName:      "public",
					TableName:       "orders",
					PKColumn:        "id",
					DMLKind:         "update",
					ModifiedColumns: []string{"status"},
				},
				model.SQLExecRecoveryCoords{
					PGRollbackSchema: tc.schema,
					PGRollbackTable:  tc.table,
				},
				model.SQLExecPlanBounds{},
			)
			if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrRollbackUnavailable {
				t.Fatalf("%s: got outcome=%q code=%q summary=%q, want (%q, %q)", tc.name, res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrRollbackUnavailable)
			}
		}
	})

	t.Run("invalid_dml_kind_or_missing_modified_columns", func(t *testing.T) {
		t.Parallel()

		validCoords := model.SQLExecRecoveryCoords{
			PGRollbackSchema: model.PGRollbackSchemaName,
			PGRollbackTable:  "rb_sqlexec_000042",
		}

		resInvalidOp := exec.ExecutePGLocalRollback(
			context.Background(),
			unreachableDSN,
			DSNPolicy{},
			TargetPin{Host: "127.0.0.1", Port: 1},
			model.SQLExecPlanStep{
				Kind:         "invalid_step_kind",
				DMLKind:      "insert",
				DatabaseName: "appdb",
				SchemaName:   "public",
				TableName:    "orders",
				PKColumn:     "id",
			},
			validCoords,
			model.SQLExecPlanBounds{},
		)
		if resInvalidOp.Outcome != ExecOutcomeFailed || resInvalidOp.ErrorCode != model.SQLExecErrPlanMismatch {
			t.Fatalf("invalid DML kind: got outcome=%q code=%q, want (%q, %q)", resInvalidOp.Outcome, resInvalidOp.ErrorCode, ExecOutcomeFailed, model.SQLExecErrPlanMismatch)
		}

		resMissingModCols := exec.ExecutePGLocalRollback(
			context.Background(),
			unreachableDSN,
			DSNPolicy{},
			TargetPin{Host: "127.0.0.1", Port: 1},
			model.SQLExecPlanStep{
				Kind:            model.SQLExecModeDMLBatched,
				DMLKind:         "update",
				DatabaseName:    "appdb",
				SchemaName:      "public",
				TableName:       "orders",
				PKColumn:        "id",
				ModifiedColumns: nil,
			},
			validCoords,
			model.SQLExecPlanBounds{},
		)
		if resMissingModCols.Outcome != ExecOutcomeFailed || resMissingModCols.ErrorCode != model.SQLExecErrPlanMismatch {
			t.Fatalf("missing modifiedColumns: got outcome=%q code=%q, want (%q, %q)", resMissingModCols.Outcome, resMissingModCols.ErrorCode, ExecOutcomeFailed, model.SQLExecErrPlanMismatch)
		}
	})

	t.Run("build_pg_in_db_rollback_ctes_and_guards", func(t *testing.T) {
		t.Parallel()

		cols := []pgTargetColumn{
			{name: "id", pgType: "bigint", identity: "a"},
			{name: "status", pgType: "character varying(32)"},
			{name: "note", pgType: "text"},
			{name: "computed", pgType: "text", generated: true},
		}
		step := model.SQLExecPlanStep{
			SchemaName:      "public",
			TableName:       "orders",
			PKColumn:        "id",
			ModifiedColumns: []string{"status"},
		}

		firstUpd, nextUpd, err := buildPGInDBRollbackCTEs(step, "rb_exec_1", "update", cols)
		if err != nil {
			t.Fatalf("buildPGInDBRollbackCTEs(update) failed: %v", err)
		}
		if !strings.Contains(firstUpd, `t."status" IS NOT DISTINCT FROM after_rec."status"`) ||
			!strings.Contains(firstUpd, `SET "status" = before_rec."status"`) ||
			strings.Contains(firstUpd, `"note"`) {
			t.Fatalf("update CTE must compare and restore ONLY modifiedColumns, got:\n%s", firstUpd)
		}
		if !strings.Contains(nextUpd, `WHERE id < $1 `) {
			t.Fatalf("next batch update CTE missing descending id cursor predicate:\n%s", nextUpd)
		}

		firstDel, nextDel, err := buildPGInDBRollbackCTEs(step, "rb_exec_1", "delete", cols)
		if err != nil {
			t.Fatalf("buildPGInDBRollbackCTEs(delete) failed: %v", err)
		}
		if !strings.Contains(firstDel, `OVERRIDING SYSTEM VALUE `) ||
			!strings.Contains(firstDel, `ON CONFLICT ("id") DO NOTHING`) ||
			strings.Contains(firstDel, `"computed"`) {
			t.Fatalf("delete CTE missing OVERRIDING SYSTEM VALUE / ON CONFLICT / generated skip:\n%s", firstDel)
		}
		if !strings.Contains(nextDel, `WHERE id < $1 `) {
			t.Fatalf("next batch delete CTE missing descending id cursor predicate:\n%s", nextDel)
		}

		// Reject unsafe formatted column type, generated modified column, PK modified column, and missing column.
		badCols := []pgTargetColumn{{name: "id", pgType: "bigint; DROP TABLE orders"}}
		if _, _, err := buildPGInDBRollbackCTEs(step, "rb_exec_1", "update", badCols); err == nil {
			t.Fatal("expected unsafe formatted PG type to be rejected")
		}
		for _, badMod := range [][]string{{"computed"}, {"id"}, {"does_not_exist"}} {
			badStep := step
			badStep.ModifiedColumns = badMod
			if _, _, err := buildPGInDBRollbackCTEs(badStep, "rb_exec_1", "update", cols); err == nil {
				t.Fatalf("expected modifiedColumns=%v to be rejected", badMod)
			}
		}
	})
}

func TestExecuteGhostOrphanCleanupOnConn_HappyDropAndNonOrphanGuard(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldTime := now.Add(-48 * time.Hour)

	t.Run("happy_drop_succeeds_and_records_step_telemetry", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		steps := []model.SQLExecPlanStep{{
			Ordinal:          1,
			Kind:             model.SQLExecModeGhostOrphanCleanup,
			DatabaseName:     "shop",
			TableName:        "_orders_gho",
			BaseTableName:    "orders",
			OrphanSuffix:     model.GhostOrphanSuffixGHO,
			RequiresPreDrain: false,
			RenderedSQL:      "DROP TABLE IF EXISTS `shop`.`_orders_gho`",
		}}
		bounds := model.SQLExecPlanBounds{
			LagCheckMode: model.SQLExecLagCheckOff,
			GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
				MinCooldownHours: 24,
				DrainLargeTables: false,
			},
		}

		mock.ExpectQuery(`SELECT VERSION\(\)`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
		expectMySQLPreExecCoords(mock, "_orders_gho")
		mock.ExpectQuery(`FROM information_schema\.TABLES`).WillReturnRows(
			sqlmock.NewRows([]string{"TABLE_SCHEMA", "TABLE_NAME", "rows", "sz", "CREATE_TIME", "UPDATE_TIME"}).
				AddRow("shop", "_orders_gho", 10, 16384, oldTime, oldTime),
		)
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).WillReturnRows(sqlmock.NewRows([]string{"DB", "STATE", "INFO"}))
		mock.ExpectQuery(`FROM performance_schema\.metadata_locks`).WillReturnRows(sqlmock.NewRows([]string{"OBJECT_SCHEMA", "OBJECT_NAME"}))
		mock.ExpectExec(`SET SESSION lock_wait_timeout = 10`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectExec(regexp.QuoteMeta("DROP TABLE IF EXISTS `shop`.`_orders_gho`")).WillReturnResult(sqlmock.NewResult(0, 0))
		expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-5")

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeSucceeded {
			t.Fatalf("got outcome=%q code=%q summary=%q, want succeeded", res.Outcome, res.ErrorCode, res.ErrorSummary)
		}
		if len(res.StepResults) != 1 || res.StepResults[0].Status != model.SQLExecStepSucceeded {
			t.Fatalf("unexpected step results: %+v", res.StepResults)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("non_orphan_table_rejected_before_scan_or_drop", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		steps := []model.SQLExecPlanStep{{
			Ordinal:      1,
			Kind:         model.SQLExecModeGhostOrphanCleanup,
			DatabaseName: "shop",
			TableName:    "orders",
			RenderedSQL:  "DROP TABLE IF EXISTS `shop`.`orders`",
		}}
		bounds := model.SQLExecPlanBounds{
			LagCheckMode: model.SQLExecLagCheckOff,
			GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
				MinCooldownHours: 24,
			},
		}

		mock.ExpectQuery(`SELECT VERSION\(\)`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
		expectMySQLPreExecCoords(mock, "orders")
		expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-4")

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, BatchedExecCallbacks{}, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrPlanMismatch {
			t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrPlanMismatch)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})

	t.Run("active_migration_check_error_fails_before_drop", func(t *testing.T) {
		t.Parallel()

		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		conn, err := db.Conn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		steps := []model.SQLExecPlanStep{{
			Ordinal:      1,
			Kind:         model.SQLExecModeGhostOrphanCleanup,
			DatabaseName: "shop",
			TableName:    "_orders_gho",
			RenderedSQL:  "DROP TABLE IF EXISTS `shop`.`_orders_gho`",
		}}
		bounds := model.SQLExecPlanBounds{
			LagCheckMode: model.SQLExecLagCheckOff,
			GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
				MinCooldownHours: 24,
			},
		}

		mock.ExpectQuery(`SELECT VERSION\(\)`).WillReturnRows(sqlmock.NewRows([]string{"v"}).AddRow("8.0.40"))
		mock.ExpectQuery(`SELECT @@version_comment`).WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow("MySQL Community Server"))
		expectMySQLPreExecCoords(mock, "_orders_gho")
		expectMySQLPostExecCoords(mock, "11111111-1111-1111-1111-111111111111:1-4")

		cb := BatchedExecCallbacks{
			LoadActiveGhostExecutions: func(context.Context) ([]ActiveGhostExecution, error) {
				return nil, errors.New("control plane unavailable")
			},
		}

		exec := NewExecutor()
		st := &batchedRuntimeState{curBatchSize: 100}
		res := exec.executeGhostOrphanCleanupOnConn(context.Background(), conn, steps, bounds, nil, now, cb, st, 24, 100, 0, 5*time.Second, 50)
		if res.Outcome != ExecOutcomeFailed || res.ErrorCode != model.SQLExecErrTargetError {
			t.Fatalf("got outcome=%q code=%q summary=%q, want (%q, %q)", res.Outcome, res.ErrorCode, res.ErrorSummary, ExecOutcomeFailed, model.SQLExecErrTargetError)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations unmet: %v", err)
		}
	})
}
