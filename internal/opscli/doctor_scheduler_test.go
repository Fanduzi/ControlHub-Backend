package opscli

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestCheckDoctorBuiltinScheduler(t *testing.T) {
	t.Run("fails closed on invalid scheduler config", func(t *testing.T) {
		chk := checkDoctorBuiltinScheduler(context.Background(), func(k string) string {
			if k == "CONTROLHUB_BUILTIN_SCHEDULER" {
				return "true"
			}
			return ""
		}, nil)
		if chk.Name != "builtin_scheduler" || chk.Status != DoctorFail {
			t.Fatalf("got %+v, want fail", chk)
		}
	})

	t.Run("reports ok with healthy tables and zero stuck leases", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`select\s+count\(\*\).*from ops_scheduled_jobs`).
			WillReturnRows(sqlmock.NewRows([]string{"total", "enabled", "stuck"}).AddRow(4, 3, 0))
		mock.ExpectQuery(`select count\(\*\) from resource_tls_certificates`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(12))
		mock.ExpectQuery(`select count\(\*\) from expiry_alert_dispatches`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(7))

		env := map[string]string{
			"CONTROLHUB_BUILTIN_SCHEDULER":           "on",
			"CONTROLHUB_SCHEDULER_POLL_INTERVAL":     "10s",
			"CONTROLHUB_SCHEDULER_LEASE_DURATION":    "60s",
			"CONTROLHUB_SCHEDULER_CONCURRENCY":       "4",
			"CONTROLHUB_SCHEDULER_PROBE_ALLOW_CIDRS": "10.20.0.0/16",
		}
		chk := checkDoctorBuiltinScheduler(context.Background(), func(k string) string { return env[k] }, db)
		if chk.Status != DoctorOK {
			t.Fatalf("got %+v, want ok", chk)
		}
		if chk.Details["enabledJobs"] != 3 || chk.Details["stuckExpiredLeases"] != 0 || chk.Details["probeAllowCidrCount"] != 1 {
			t.Fatalf("unexpected details: %+v", chk.Details)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("warns when stuck expired leases exist", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`select\s+count\(\*\).*from ops_scheduled_jobs`).
			WillReturnRows(sqlmock.NewRows([]string{"total", "enabled", "stuck"}).AddRow(2, 2, 1))
		mock.ExpectQuery(`select count\(\*\) from resource_tls_certificates`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))
		mock.ExpectQuery(`select count\(\*\) from expiry_alert_dispatches`).
			WillReturnRows(sqlmock.NewRows([]string{"c"}).AddRow(0))

		chk := checkDoctorBuiltinScheduler(context.Background(), func(string) string { return "" }, db)
		if chk.Status != DoctorWarn || chk.Details["stuckExpiredLeases"] != 1 {
			t.Fatalf("got %+v, want warn with stuckExpiredLeases=1", chk)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})

	t.Run("fails when Phase 2 tables are inaccessible", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		mock.ExpectQuery(`select\s+count\(\*\).*from ops_scheduled_jobs`).
			WillReturnError(errors.New("table ops_scheduled_jobs does not exist"))

		chk := checkDoctorBuiltinScheduler(context.Background(), func(string) string { return "" }, db)
		if chk.Status != DoctorFail {
			t.Fatalf("got %+v, want fail", chk)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("unmet expectations: %v", err)
		}
	})
}
