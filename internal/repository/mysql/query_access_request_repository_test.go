// Package mysql provides unit tests for the query access request repository.
package mysql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestQueryAccessRequestRepository_AtomicTransitionConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewQueryAccessRequestRepository(db)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	mock.ExpectExec(`UPDATE query_access_requests`).
		WithArgs(now, uint64(5), uint64(7)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.Cancel(context.Background(), 5, 7, now); !errors.Is(err, service.ErrQueryAccessRequestConflict) {
		t.Fatalf("Cancel 0 rows = %v, want ErrQueryAccessRequestConflict", err)
	}

	mock.ExpectExec(`UPDATE query_access_requests`).
		WithArgs(uint64(1), "ok", 60, now, now.Add(time.Hour), now, uint64(5), uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.Approve(context.Background(), 5, 1, 60, "ok", now, now.Add(time.Hour)); !errors.Is(err, service.ErrQueryAccessRequestConflict) {
		t.Fatalf("Approve 0 rows = %v, want ErrQueryAccessRequestConflict", err)
	}

	mock.ExpectExec(`UPDATE query_access_requests`).
		WithArgs(uint64(1), "no", now, uint64(5), uint64(1)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.Reject(context.Background(), 5, 1, "no", now); !errors.Is(err, service.ErrQueryAccessRequestConflict) {
		t.Fatalf("Reject 0 rows = %v, want ErrQueryAccessRequestConflict", err)
	}

	mock.ExpectExec(`UPDATE query_access_requests`).
		WithArgs(uint64(1), "done", now, now, uint64(5), now).
		WillReturnResult(sqlmock.NewResult(0, 0))
	if _, err := repo.Revoke(context.Background(), 5, 1, "done", now); !errors.Is(err, service.ErrQueryAccessRequestConflict) {
		t.Fatalf("Revoke 0 rows = %v, want ErrQueryAccessRequestConflict", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestQueryAccessRequestRepository_ListActiveGrantsBatchesAndPicksLatestPerKind(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewQueryAccessRequestRepository(db)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	app1 := now.Add(-10 * time.Minute)
	expLater := now.Add(4 * time.Hour)
	expSooner := now.Add(1 * time.Hour)

	rows := sqlmock.NewRows([]string{"id", "target_resource_id", "kind", "database_name", "approved_at", "expires_at"}).
		AddRow(uint64(12), uint64(23), "target_access", "orders", app1, expLater).
		AddRow(uint64(11), uint64(23), "target_access", "legacy", app1, expSooner).
		AddRow(uint64(15), uint64(23), "export_exception", "orders", app1, expSooner)

	// Target IDs [23, 22, 23] deduplicate to [23, 22].
	mock.ExpectQuery(`SELECT id, target_resource_id, kind, database_name, approved_at, expires_at FROM query_access_requests`).
		WithArgs(uint64(7), uint64(23), uint64(22), now).
		WillReturnRows(rows)

	grants, err := repo.ListActiveGrantsForTargets(context.Background(), 7, []uint64{23, 22, 23}, now)
	if err != nil {
		t.Fatalf("ListActiveGrantsForTargets: %v", err)
	}
	got23 := grants[23]
	if len(got23) != 2 {
		t.Fatalf("target 23 grants = %+v, want 2 (1 per kind)", got23)
	}
	if got23[0].RequestID != 12 || got23[0].Kind != model.QueryAccessRequestKindTargetAccess {
		t.Fatalf("first grant = %+v, want latest target_access #12", got23[0])
	}
	if got23[1].RequestID != 15 || got23[1].Kind != model.QueryAccessRequestKindExportException {
		t.Fatalf("second grant = %+v, want export_exception #15", got23[1])
	}
	if len(grants[22]) != 0 {
		t.Fatalf("target 22 grants = %+v, want empty", grants[22])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestQueryAccessRequestRepository_CreateWithAuditLocksRequesterUserRowForDisclosureReveal(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewQueryAccessRequestRepository(db)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT id FROM users WHERE id = \? FOR UPDATE`).
		WithArgs(uint64(7)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(7)))
	mock.ExpectQuery(`SELECT 1\s+FROM query_access_requests`).
		WithArgs(uint64(7), uint64(23), "orders", "orders", "", "customers", "email").
		WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	mock.ExpectRollback()

	_, err = repo.CreateWithAudit(context.Background(), 7, model.QueryAccessRequestCreateInput{
		Kind:                     model.QueryAccessRequestKindDisclosureReveal,
		TargetResourceID:         23,
		DatabaseName:             "orders",
		ObjectName:               "customers",
		ColumnName:               "email",
		Reason:                   "Concurrent duplicate",
		RequestedDurationMinutes: 15,
	}, now, "query_access_request.submitted", "submitted", nil)
	if !errors.Is(err, service.ErrQueryAccessRequestConflict) {
		t.Fatalf("CreateWithAudit duplicate = %v, want ErrQueryAccessRequestConflict", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
