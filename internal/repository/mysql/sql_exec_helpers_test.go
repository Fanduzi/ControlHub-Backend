package mysql

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
)

func TestTruncateUTF8Runes_PreservesMultibyteValidity(t *testing.T) {
	// A 500-rune Chinese note is 1500 UTF-8 bytes (> 1000 bytes!). Previously,
	// byte-slicing [:1000] corrupted the UTF-8 sequence mid-rune. Rune-safe
	// truncation preserves all 555 runes intact.
	cnNote := strings.Repeat("核", 500)
	if len(cnNote) != 1500 || utf8.RuneCountInString(cnNote) != 500 {
		t.Fatalf("unexpected fixture byte/rune lengths: bytes=%d runes=%d", len(cnNote), utf8.RuneCountInString(cnNote))
	}
	summary := "Reconciled unknown execution SQLEXEC-000001 as failed: " + cnNote
	got := truncateUTF8Runes(summary, model.MaxChangeOutcomeSummaryRunes)
	if !utf8.ValidString(got) {
		t.Fatalf("truncated string is invalid UTF-8: %q", got)
	}
	if got != summary || utf8.RuneCountInString(got) != utf8.RuneCountInString(summary) {
		t.Fatalf("expected 555-rune (1555-byte) summary preserved intact, got runes=%d", utf8.RuneCountInString(got))
	}

	// Over-limit multi-byte UTF-8 string is capped cleanly at exact rune count without splitting any rune.
	overLimit := "Reconciled unknown execution SQLEXEC-000001 as failed: " + strings.Repeat("核", 1200)
	gotCapped := truncateUTF8Runes(overLimit, model.MaxChangeOutcomeSummaryRunes)
	if !utf8.ValidString(gotCapped) {
		t.Fatalf("over-limit truncated string is invalid UTF-8")
	}
	if utf8.RuneCountInString(gotCapped) != model.MaxChangeOutcomeSummaryRunes {
		t.Fatalf("rune count = %d, want %d", utf8.RuneCountInString(gotCapped), model.MaxChangeOutcomeSummaryRunes)
	}
	if !strings.HasPrefix(gotCapped, "Reconciled unknown execution SQLEXEC-000001 as failed: 核") {
		t.Fatalf("unexpected truncated prefix: %q", gotCapped[:64])
	}

	// Exact rune limit leaves string unchanged.
	if exact := truncateUTF8Runes(cnNote, 500); exact != cnNote {
		t.Fatalf("exact-length string should be unchanged")
	}
	// Mixed 4-byte emoji + CJK + ASCII never splits a rune.
	mixed := "状态✅" + strings.Repeat("🚀中", 300)
	gotMixed := truncateUTF8Runes(mixed, 500)
	if !utf8.ValidString(gotMixed) || utf8.RuneCountInString(gotMixed) != 500 {
		t.Fatalf("mixed UTF-8 truncation failed: valid=%v runes=%d", utf8.ValidString(gotMixed), utf8.RuneCountInString(gotMixed))
	}
	if empty := truncateUTF8Runes("abc", 0); empty != "" {
		t.Fatalf("maxRunes=0 should return empty string, got %q", empty)
	}
}

func TestSweepExpiredRunningExecutions_DistinguishesRollbackVsForwardUnknown(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer func() { _ = db.Close() }()

	mock.ExpectBegin()
	rows := sqlmock.NewRows([]string{
		"id", "change_request_id", "plan_id", "execution_key", "target_resource_id",
		"initiated_by_user_id", "engine", "status", "execution_mode", "recovery_coords_json", "is_rollback",
	}).
		AddRow(10, 100, 1, "EX-000010", 5, 1, "mysql", "running", "dml_single_tx", nil, 0).
		AddRow(11, 101, 2, "EX-000011", 6, 1, "postgresql", "running", "dml_batched", nil, 1)
	mock.ExpectQuery(`select id, change_request_id.*binlogviz_flashback_apply.*pg_local_rollback`).WillReturnRows(rows)
	mock.ExpectExec(`update change_sql_executions.*binlogviz_flashback_plan`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`select date_format\(utc_timestamp\(6\)`).
		WillReturnRows(sqlmock.NewRows([]string{"now"}).AddRow("2026-12-25 10:00:00.000000"))

	for range 2 {
		mock.ExpectExec(`update change_sql_executions\s+set status = 'unknown'`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`UPDATE db_cluster_maintenance_locks\s+SET lock_state = 'unknown_held'`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`update change_sql_execution_steps\s+set status = 'unknown'`).WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`insert into audit_events`).WillReturnResult(sqlmock.NewResult(1, 1))
	}
	mock.ExpectCommit()
	mock.ExpectQuery(`select distinct r\.id.*from sql_rollout_runs`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "status", "error_summary"}))

	type sweptEvent struct {
		engine     string
		mode       string
		isRollback bool
	}
	var events []sweptEvent
	repo := NewSQLExecRepository(db).WithSweptUnknownObserver(func(engine, mode string, isRollback bool) {
		events = append(events, sweptEvent{engine: engine, mode: mode, isRollback: isRollback})
	})

	count, err := repo.SweepExpiredRunningExecutions(context.Background())
	if err != nil {
		t.Fatalf("SweepExpiredRunningExecutions: %v", err)
	}
	if count != 2 {
		t.Fatalf("swept count = %d, want 2", count)
	}
	if len(events) != 2 {
		t.Fatalf("observer calls = %d, want 2", len(events))
	}
	if events[0] != (sweptEvent{engine: "mysql", mode: "dml_single_tx", isRollback: false}) {
		t.Fatalf("events[0] = %+v, want forward mysql/dml_single_tx", events[0])
	}
	if events[1] != (sweptEvent{engine: "postgresql", mode: "dml_batched", isRollback: true}) {
		t.Fatalf("events[1] = %+v, want rollback postgresql/dml_batched", events[1])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
