package dbdiag

import (
	"context"
	"database/sql"
	"io"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
)

func TestExecuteMySQLRemediation_StatementEventMatchingStaleSelfAndPostDispatchUnknown(t *testing.T) {
	t.Run("MySQL 8 matching THREAD_ID+EVENT_ID cancels cleanly and observes ended", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tid := uint64(801)
		eid := uint64(9001)
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(42), "app_user", "Query", "User sleep"))
		mock.ExpectQuery(`FROM performance_schema\.threads t\s+JOIN performance_schema\.events_statements_current esc`).
			WithArgs(uint64(42), tid, eid).
			WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(1))
		mock.ExpectExec(`KILL QUERY 42`).WillReturnResult(sqlmock.NewResult(0, 0))
		mock.ExpectQuery(`SELECT COALESCE\(COMMAND, ''\) FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"cmd"}).AddRow("Sleep"))

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "42",
			Fingerprint: model.DBRemediationFingerprint{
				SessionID: "42",
				ThreadID:  &tid,
				EventID:   &eid,
				DBUser:    "app_user",
			},
		})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("status = %q, want observed_ended", out.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("MySQL 8 mismatched statement event rejects stale without sending KILL", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tid := uint64(801)
		eid := uint64(9001)
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(42), "app_user", "Query", "executing"))
		mock.ExpectQuery(`FROM performance_schema\.threads t\s+JOIN performance_schema\.events_statements_current esc`).
			WithArgs(uint64(42), tid, eid).
			WillReturnError(sql.ErrNoRows)

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "42",
			Fingerprint: model.DBRemediationFingerprint{
				SessionID: "42",
				ThreadID:  &tid,
				EventID:   &eid,
				DBUser:    "app_user",
			},
		})
		if err != nil {
			t.Fatalf("err = %v", err)
		}
		if out.Status != model.DBRemStatusRejectedStale || out.OutcomeCode != "db_session_changed" {
			t.Fatalf("outcome = %+v, want rejected_stale / db_session_changed", out)
		}
	})

	t.Run("Refuses self and protected system/binlog threads", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(42)))
		outSelf, _ := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine: model.DBDiagEngineMySQL, ActionKind: model.DBRemActionMySQLKillQuery, TargetSessionRef: "42",
		})
		if outSelf.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("self kill status = %q, want rejected_stale", outSelf.Status)
		}

		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(5)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(5), "repl_user", "Binlog Dump GTID", "Master has sent all binlog"))
		outRepl, _ := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine: model.DBDiagEngineMySQL, ActionKind: model.DBRemActionMySQLKillConnection, TargetSessionRef: "5",
		})
		if outRepl.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("binlog dump kill status = %q, want rejected_stale", outRepl.Status)
		}
	})

	t.Run("Transport error AFTER KILL dispatch transitions to unknown (never retries)", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(77)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(77), "app_user", "Query", "executing"))
		mock.ExpectExec(`KILL QUERY 77`).WillReturnError(io.ErrUnexpectedEOF)

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "77",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "77", DBUser: "app_user"},
		})
		if err != nil {
			t.Fatalf("post-dispatch unknown err = %v, want nil with status=unknown", err)
		}
		if out.Status != model.DBRemStatusUnknown {
			t.Fatalf("status = %q, want unknown (%+v)", out.Status, out)
		}
	})
}
