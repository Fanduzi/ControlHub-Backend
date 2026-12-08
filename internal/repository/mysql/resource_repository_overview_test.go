package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestGetOverviewSummaryLoadsFullRowsOnlyForActionableResources(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	// 3 resources: id=1 healthy running host (skipped), id=2 unknown running host (missing health obs),
	// id=3 critical running host (actionable).
	mock.ExpectQuery(`(?s)select id, resource_type, lifecycle_status, health_status from resources where archived_at is null`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "resource_type", "lifecycle_status", "health_status"}).
			AddRow(1, "host", "running", "healthy").
			AddRow(2, "host", "running", nil).
			AddRow(3, "host", "running", "critical"))
	mock.ExpectQuery(`(?s)select o\.resource_id, o\.health_status, o\.observed_at, o\.observer from resource_health_observations o`).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "health_status", "observed_at", "observer"}))

	// Only id=3 is fetched in full!
	createdAt := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`(?s)select r\.id, r\.resource_type.*from resources r where r\.id in \(\?\)`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "resource_type", "resource_subtype", "name", "display_name",
			"environment_id", "owner_id", "lifecycle_status", "health_status",
			"origin", "labels", "created_at", "updated_at",
			"archived_at", "archived_by", "archive_reason",
		}).AddRow(3, "host", "vm", "host-crit", "Host Critical", 1, 1, "running", "critical", "manual", "{}", createdAt, createdAt, nil, nil, nil))
	mock.ExpectQuery(`select resource_id, health_status, observed_at, observer from resource_health_observations where resource_id in \(\?\)`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "health_status", "observed_at", "observer"}))
	mock.ExpectQuery(`(?s)select from_resource_id, min\(to_resource_id\).*from resource_relations.*from_resource_id in \(\?\)`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"from_resource_id", "cluster_id"}))
	mock.ExpectQuery(`select resource_id, alias from resource_aliases where resource_id in \(\?\) order by resource_id, alias`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "alias"}))
	mock.ExpectQuery(`select resource_id, external_system, external_value from resource_external_identifiers where resource_id in \(\?\) order by resource_id, external_system, external_value`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "external_system", "external_value"}))
	mock.ExpectQuery(`select resource_id, hostname, ip_address from resource_profiles_host where resource_id in \(\?\)`).
		WithArgs(uint64(3)).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "hostname", "ip_address"}))
	mock.ExpectQuery(`(?s)from collector_ci_scan_states s`).
		WithArgs(uint64(3), sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"resource_id", "machine_principal_id", "name", "missing_since"}))

	summary, err := NewResourceRepository(db).GetOverviewSummary(context.Background(), nil)
	if err != nil {
		t.Fatalf("GetOverviewSummary: %v", err)
	}
	if summary.Metrics.Total != 3 || summary.Metrics.Critical != 1 || summary.Metrics.Warning != 0 || summary.Metrics.Pending != 1 {
		t.Fatalf("metrics = %+v, want total=3 critical=1 warning=0 pending=1", summary.Metrics)
	}
	if !summary.HasMissingHealthObservation {
		t.Fatal("expected HasMissingHealthObservation = true for running host with unknown health")
	}
	if len(summary.AttentionResources) != 1 || summary.AttentionResources[0].ID != 3 {
		t.Fatalf("attention = %+v, want [id=3]", summary.AttentionResources)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
