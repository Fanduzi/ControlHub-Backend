package mysql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
)

func TestQueryAccessRequestRepository_CreateWithAuditRollsBackOnAuditFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	now := time.Date(2026, 12, 8, 2, 0, 0, 0, time.UTC)
	auditErr := errors.New("audit insert failed")

	mock.ExpectBegin()
	mock.ExpectExec(`INSERT INTO query_access_requests`).WillReturnResult(sqlmock.NewResult(55, 1))
	mock.ExpectExec(`insert into audit_events`).WillReturnError(auditErr)
	mock.ExpectRollback()

	_, err = NewQueryAccessRequestRepository(db).CreateWithAudit(
		context.Background(),
		7,
		model.QueryAccessRequestCreateInput{
			Kind:                     model.QueryAccessRequestKindTargetAccess,
			TargetResourceID:         22,
			Reason:                   "investigate latency",
			RequestedDurationMinutes: 60,
		},
		now,
		"query_access_request.submitted",
		"submitted",
		[]model.AuditChange{{Field: "kind", Operation: model.AuditChangeAdd, After: "target_access"}},
	)
	if !errors.Is(err, auditErr) {
		t.Fatalf("CreateWithAudit err = %v, want %v", err, auditErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestQueryDisclosureRepository_InsertWithAuditRollsBackOnAuditFailure(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	auditErr := errors.New("audit failure")
	mock.ExpectBegin()
	mock.ExpectExec(`insert into query_result_disclosure_policies`).WillReturnResult(sqlmock.NewResult(9, 1))
	mock.ExpectExec(`insert into audit_events`).WillReturnError(auditErr)
	mock.ExpectRollback()

	_, err = NewQueryDisclosureRepository(db).InsertWithAudit(context.Background(), 1, model.ResultDisclosurePolicyUpsertRequest{
		TargetResourceID: 22,
		DatabaseName:     "orders",
		ObjectName:       "customers",
		ColumnName:       "email",
		Mode:             model.ResultDisclosureMaskedNoCopy,
	})
	if !errors.Is(err, auditErr) {
		t.Fatalf("InsertWithAudit err = %v, want %v", err, auditErr)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestAuditRepository_ListByResourceIDContextAppliesLimit500(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`select audit_events\.id.*where audit_events\.target_resource_id = \?.*order by audit_events\.created_at desc, audit_events\.id desc\s+limit \?`).
		WithArgs(uint64(12), maxResourceAuditEvents).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "actor_user_id", "actor_machine_principal_id", "target_resource_id",
			"event_type", "result", "changes", "created_at", "display_name", "email", "name",
		}))

	items, err := NewAuditRepository(db).ListByResourceIDContext(context.Background(), 12)
	if err != nil {
		t.Fatalf("ListByResourceIDContext: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("len(items) = %d, want 0", len(items))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestRelationRepository_ListClusterMembersContextBatchesProfiles(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(`select m\.id, m\.name, m\.display_name, m\.resource_type, m\.resource_subtype`).
		WithArgs(uint64(100)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "name", "display_name", "resource_type", "resource_subtype", "lifecycle_status", "health_status",
		}).
			AddRow(1, "db-1", "DB 1", "database_instance", "mysql", "running", "healthy").
			AddRow(2, "db-2", "DB 2", "database_instance", "mysql", "running", "healthy").
			AddRow(3, "host-1", "Host 1", "host", "linux", "running", "healthy"))

	mock.ExpectQuery(`select resource_id, health_status, observed_at, observer\s+from resource_health_observations where resource_id in \(\?, \?, \?\)`).
		WithArgs(uint64(1), uint64(2), uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "health_status", "observed_at", "observer"}))

	mock.ExpectQuery(`select resource_id, engine, version, host, port, role\s+from resource_profiles_database_instance\s+where resource_id in \(\?, \?\)`).
		WithArgs(uint64(1), uint64(2)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "engine", "version", "host", "port", "role"}).
			AddRow(1, "mysql", "8.0", "10.0.0.1", 3306, "primary").
			AddRow(2, "mysql", "8.0", "10.0.0.2", 3306, "replica"))

	mock.ExpectQuery(`select resource_id, hostname, ip_address\s+from resource_profiles_host\s+where resource_id in \(\?\)`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "hostname", "ip_address"}).
			AddRow(3, "node-1", "10.0.1.1"))

	members, err := NewRelationRepository(db).ListClusterMembersContext(context.Background(), 100)
	if err != nil {
		t.Fatalf("ListClusterMembersContext: %v", err)
	}
	if len(members) != 3 {
		t.Fatalf("len(members) = %d, want 3", len(members))
	}
	if members[0].ProfileSummary == nil || members[0].ProfileSummary.Role != "primary" {
		t.Fatalf("member 0 profile = %+v", members[0].ProfileSummary)
	}
	if members[2].ProfileSummary == nil || members[2].ProfileSummary.IP != "10.0.1.1" {
		t.Fatalf("member 2 profile = %+v", members[2].ProfileSummary)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
