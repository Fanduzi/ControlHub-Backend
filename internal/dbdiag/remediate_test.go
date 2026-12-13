package dbdiag

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

func TestExecuteMySQLRemediation_PinnedConnAndStrictIdentityVerification(t *testing.T) {
	t.Run("MySQL 8 matching THREAD_ID+EVENT_ID cancels cleanly and postchecks statement event", func(t *testing.T) {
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
		if out.Status != model.DBRemStatusObservedEnded {
			t.Fatalf("status = %q, want observed_ended", out.Status)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Consecutive statement mismatch rejects stale without sending KILL", func(t *testing.T) {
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
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", ThreadID: &tid, EventID: &eid, DBUser: "app_user"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale || out.OutcomeCode != "db_session_changed" {
			t.Fatalf("outcome = (%+v, %v), want rejected_stale / db_session_changed", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Idle-to-active reuse without EventID refuses unverifiable KILL QUERY (zero signals)", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tid := uint64(801)
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(42), "app_user", "Query", "executing"))

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", ThreadID: &tid, EventID: nil, DBUser: "app_user"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("idle-to-active missing EventID = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Denied or unavailable performance_schema refuses KILL QUERY fail-closed (no weak fallback)", func(t *testing.T) {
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
			WillReturnError(&mysqldriver.MySQLError{Number: 1142, Message: "SELECT command denied"})

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", ThreadID: &tid, EventID: &eid, DBUser: "app_user"},
		})
		if err != nil || out.Status != model.DBRemStatusFailed || out.OutcomeCode != "db_remediation_denied" {
			t.Fatalf("denied performance_schema = (%+v, %v), want failed / db_remediation_denied", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Hard terminate verifies THREAD_ID and refuses recycled connection", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		tid := uint64(801)
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(42)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(42), "app_user", "Sleep", ""))
		mock.ExpectQuery(`FROM performance_schema\.threads\s+WHERE PROCESSLIST_ID = \?\s+AND THREAD_ID = \?`).
			WithArgs(uint64(42), tid).
			WillReturnError(sql.ErrNoRows)

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillConnection,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", ThreadID: &tid, DBUser: "app_user"},
		})
		if err != nil || out.Status != model.DBRemStatusRejectedStale {
			t.Fatalf("recycled thread hard terminate = (%+v, %v), want rejected_stale", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
		}
	})

	t.Run("Connection loss between verification and dispatch fails closed without sending KILL", func(t *testing.T) {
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
			WillReturnError(driver.ErrBadConn)

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "42",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "42", ThreadID: &tid, EventID: &eid, DBUser: "app_user"},
		})
		if err != ErrTargetUnreachable || out.Status != model.DBRemStatusFailed {
			t.Fatalf("mid-verification disconnect = (%+v, %v), want failed + ErrTargetUnreachable", out, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("expectations: %v", err)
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

		tid := uint64(801)
		eid := uint64(9001)
		mock.ExpectQuery(`SELECT CONNECTION_ID\(\)`).
			WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(10)))
		mock.ExpectQuery(`FROM information_schema\.PROCESSLIST`).
			WithArgs(uint64(77)).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "COMMAND", "STATE"}).AddRow(uint64(77), "app_user", "Query", "executing"))
		mock.ExpectQuery(`FROM performance_schema\.threads t\s+JOIN performance_schema\.events_statements_current esc`).
			WithArgs(uint64(77), tid, eid).
			WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(1))
		mock.ExpectExec(`KILL QUERY 77`).WillReturnError(io.ErrUnexpectedEOF)

		out, err := executeMySQLRemediationOnDB(context.Background(), db, RemediationInput{
			Engine:           model.DBDiagEngineMySQL,
			ActionKind:       model.DBRemActionMySQLKillQuery,
			TargetSessionRef: "77",
			Fingerprint:      model.DBRemediationFingerprint{SessionID: "77", ThreadID: &tid, EventID: &eid, DBUser: "app_user"},
		})
		if err != nil {
			t.Fatalf("post-dispatch unknown err = %v, want nil with status=unknown", err)
		}
		if out.Status != model.DBRemStatusUnknown {
			t.Fatalf("status = %q, want unknown (%+v)", out.Status, out)
		}
	})
}

func TestExecutePGRemediation_TruncatedReplyClassifiesUnknown(t *testing.T) {
	// Verify EOF / ErrUnexpectedEOF classification directly and against a real
	// pgx/v5 TCP connection whose server truncates the reply after receiving the
	// conditional signal query (P1-11).
	if !isPGTransportOrTimeoutError(io.EOF) || !isPGTransportOrTimeoutError(io.ErrUnexpectedEOF) {
		t.Fatal("io.EOF and io.ErrUnexpectedEOF must classify as ambiguous PG transport errors")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		c, aErr := ln.Accept()
		if aErr != nil {
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))

		// Read PG startup packet (length uint32 + payload).
		var lenBuf [4]byte
		if _, rErr := io.ReadFull(c, lenBuf[:]); rErr != nil {
			return
		}
		pktLen := int(binary.BigEndian.Uint32(lenBuf[:]))
		if pktLen > 4 && pktLen < 65536 {
			payload := make([]byte, pktLen-4)
			if _, rErr := io.ReadFull(c, payload); rErr != nil {
				return
			}
		}

		// Send AuthOK ('R' len=8 code=0) + ReadyForQuery ('Z' len=5 'I').
		var handshake []byte
		handshake = append(handshake, 'R', 0, 0, 0, 8, 0, 0, 0, 0)
		handshake = append(handshake, 'Z', 0, 0, 0, 5, 'I')
		_, _ = c.Write(handshake)

		// Read first byte(s) of client's conditional signal message, then write
		// a truncated PG wire header and abruptly close to force io.ErrUnexpectedEOF!
		var qBuf [16]byte
		_, _ = c.Read(qBuf[:])
		_, _ = c.Write([]byte{'T', 0, 0, 0, 40, 0, 2}) // truncated RowDescription!
	}()

	cfg, err := pgx.ParseConfig("postgres://rem:pw@" + ln.Addr().String() + "/postgres?sslmode=disable")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("ConnectConfig fake PG: %v", err)
	}
	defer conn.Close(context.Background())

	out, remErr := executePGRemediationOnConn(ctx, conn, RemediationInput{
		Engine:           model.DBDiagEnginePostgreSQL,
		ActionKind:       model.DBRemActionPGCancelBackend,
		TargetSessionRef: "4242",
		Fingerprint:      model.DBRemediationFingerprint{SessionID: "4242"},
	})
	<-srvDone
	if remErr != nil {
		t.Fatalf("unexpected error: %v", remErr)
	}
	if out.Status != model.DBRemStatusUnknown || out.OutcomeCode != "db_remediation_outcome_unknown" {
		t.Fatalf("truncated PG reply = %+v, want status=unknown / db_remediation_outcome_unknown", out)
	}
}
