package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func TestAlertIntegrationRepository_IngestResolvedAlertMitigatedSemantics(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	var fp [32]byte
	fp[0] = 0xab
	in := service.IngestAlertTxInput{
		IntegrationID: 11,
		Provider:      model.AlertProviderAlertmanager,
		Alert: service.NormalizedAlert{
			FingerprintSHA256: fp,
			Status:            model.AlertStatusResolved,
			Severity:          "warning",
			Title:             "DB latency recovered",
			Labels:            map[string]string{"alertname": "DBLatency"},
		},
		IncidentSeverity: model.IncidentSeverityP2,
		WebhookTitle:     "DBLatency on prod-db",
		Now:              now,
	}

	expectBaseResolveLock := func(mock sqlmock.Sqlmock, incStatus, incSev string) {
		mock.ExpectBegin()
		mock.ExpectQuery(`select id, incident_id\s+from alerts`).
			WithArgs(uint64(11), fp[:]).
			WillReturnRows(sqlmock.NewRows([]string{"id", "incident_id"}).AddRow(uint64(50), uint64(90)))
		mock.ExpectExec(`update alerts\s+set status = 'resolved'`).
			WithArgs(now, now, uint64(50)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectQuery(`select i\.incident_key, i\.status, i\.severity, i\.title, i\.version`).
			WithArgs(uint64(90)).
			WillReturnRows(sqlmock.NewRows([]string{
				"incident_key", "status", "severity", "title", "version",
				"owning_team_id", "resource_id", "env_slug", "team_slug", "display_name",
			}).AddRow(
				"INC-20261212-0090", incStatus, incSev, "Prod DB Outage", uint64(3),
				uint64(4), uint64(7), "prod", "platform", "prod-db",
			))
	}

	t.Run("already-resolved incident does not set IncidentMitigated", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		expectBaseResolveLock(mock, model.IncidentStatusResolved, model.IncidentSeverityP1)
		mock.ExpectExec(`update alert_integrations set last_ingested_at = \? where id = \?`).
			WithArgs(now, uint64(11)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		repo := NewAlertIntegrationRepository(db)
		outcome, err := repo.IngestAlertTx(context.Background(), in)
		if err != nil {
			t.Fatalf("IngestAlertTx: %v", err)
		}
		if !outcome.Resolved || outcome.IncidentMitigated || outcome.IncidentUpdated {
			t.Fatalf("unexpected outcome for already-resolved incident: %+v", outcome)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("partial resolution with remaining firing alert does not set IncidentMitigated", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		expectBaseResolveLock(mock, model.IncidentStatusTriggered, model.IncidentSeverityP1)
		mock.ExpectExec(`insert into incident_timeline_events`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery(`select count\(\*\) from alerts where incident_id = \? and status = 'firing'`).
			WithArgs(uint64(90)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
		mock.ExpectExec(`update alert_integrations set last_ingested_at = \? where id = \?`).
			WithArgs(now, uint64(11)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		repo := NewAlertIntegrationRepository(db)
		outcome, err := repo.IngestAlertTx(context.Background(), in)
		if err != nil {
			t.Fatalf("IngestAlertTx: %v", err)
		}
		if !outcome.Resolved || !outcome.IncidentUpdated || outcome.IncidentMitigated {
			t.Fatalf("unexpected outcome for partial alert resolution: %+v", outcome)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("final firing alert clearing sets IncidentMitigated with persisted incident severity", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		expectBaseResolveLock(mock, model.IncidentStatusTriggered, model.IncidentSeverityP1)
		mock.ExpectExec(`insert into incident_timeline_events`).
			WillReturnResult(sqlmock.NewResult(1, 1))
		mock.ExpectQuery(`select count\(\*\) from alerts where incident_id = \? and status = 'firing'`).
			WithArgs(uint64(90)).
			WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectExec(`update incidents\s+set status = 'mitigated'`).
			WithArgs(now, uint64(4), now, uint64(90)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`update incident_escalation_state\s+set active = 0`).
			WithArgs(uint64(90)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectExec(`insert into incident_timeline_events`).
			WillReturnResult(sqlmock.NewResult(2, 1))
		mock.ExpectExec(`insert into ops_event_outbox`).
			WillReturnResult(sqlmock.NewResult(3, 1))
		mock.ExpectExec(`update alert_integrations set last_ingested_at = \? where id = \?`).
			WithArgs(now, uint64(11)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		repo := NewAlertIntegrationRepository(db)
		outcome, err := repo.IngestAlertTx(context.Background(), in)
		if err != nil {
			t.Fatalf("IngestAlertTx: %v", err)
		}
		if !outcome.Resolved || !outcome.IncidentMitigated || outcome.IncidentSeverity != model.IncidentSeverityP1 {
			t.Fatalf("expected IncidentMitigated=true IncidentSeverity=p1, got %+v", outcome)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}
