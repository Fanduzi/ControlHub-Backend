package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/service"
)

func TestEscalationRepository_InactiveAndEmptyPolicyEmitExhaustedWithoutDispatched(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	expectLockIncidentAndState := func(mock sqlmock.Sqlmock, incidentID, policyID uint64, stepOrder uint32, policyActive int) {
		mock.ExpectBegin()
		mock.ExpectQuery(`select i\.id, i\.incident_key, i\.title`).
			WithArgs(incidentID).
			WillReturnRows(sqlmock.NewRows([]string{
				"id", "incident_key", "title", "severity", "status", "source", "version",
				"resource_id", "scope_environment_id", "scope_owner_id", "owning_team_id",
				"env_slug", "team_slug", "resource_display_name", "now",
			}).AddRow(
				incidentID, "INC-20261212-0001", "DB down", "p1", "triggered", "manual", uint64(1),
				nil, uint64(1), nil, uint64(10),
				"prod", "platform", "", now,
			))
		mock.ExpectQuery(`select s\.policy_id, s\.current_step_order, s\.repeat_iteration`).
			WithArgs(incidentID).
			WillReturnRows(sqlmock.NewRows([]string{
				"policy_id", "current_step_order", "repeat_iteration",
				"repeat_count", "active", "fallback_webhook_id",
			}).AddRow(policyID, stepOrder, uint32(0), uint32(0), policyActive, nil))
	}

	t.Run("inactive policy records only exhausted and returns 0 dispatched", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		var outcomes []string
		repo := NewEscalationRepository(db).WithMetricsObserver(func(result string) {
			outcomes = append(outcomes, result)
		})
		ticker := service.NewEscalationTicker(repo, service.EscalationTickerOptions{
			OnOutcome: func(result string) {
				outcomes = append(outcomes, result)
			},
		})

		mock.ExpectQuery(`select incident_id\s+from incident_escalation_state`).
			WithArgs(service.DefaultEscalationBatchSize).
			WillReturnRows(sqlmock.NewRows([]string{"incident_id"}).AddRow(uint64(42)))
		expectLockIncidentAndState(mock, 42, 7, 1, 0)
		mock.ExpectExec(`update incident_escalation_state\s+set active = 0`).
			WithArgs(uint64(42)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		dispatched, err := ticker.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if dispatched != 0 {
			t.Fatalf("dispatched = %d, want 0", dispatched)
		}
		if len(outcomes) != 1 || outcomes[0] != "exhausted" {
			t.Fatalf("outcomes = %v, want [exhausted]", outcomes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("empty steps policy records only exhausted and returns 0 dispatched", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		var outcomes []string
		repo := NewEscalationRepository(db).WithMetricsObserver(func(result string) {
			outcomes = append(outcomes, result)
		})
		ticker := service.NewEscalationTicker(repo, service.EscalationTickerOptions{
			OnOutcome: func(result string) {
				outcomes = append(outcomes, result)
			},
		})

		mock.ExpectQuery(`select incident_id\s+from incident_escalation_state`).
			WithArgs(service.DefaultEscalationBatchSize).
			WillReturnRows(sqlmock.NewRows([]string{"incident_id"}).AddRow(uint64(43)))
		expectLockIncidentAndState(mock, 43, 8, 1, 1)
		mock.ExpectQuery(`select s\.id, s\.policy_id, s\.step_order, s\.delay_minutes, s\.target_type, s\.target_id`).
			WithArgs(uint64(8)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "policy_id", "step_order", "delay_minutes", "target_type", "target_id", "target_display_name"}))
		mock.ExpectExec(`update incident_escalation_state\s+set active = 0`).
			WithArgs(uint64(43)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		dispatched, err := ticker.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if dispatched != 0 {
			t.Fatalf("dispatched = %d, want 0", dispatched)
		}
		if len(outcomes) != 1 || outcomes[0] != "exhausted" {
			t.Fatalf("outcomes = %v, want [exhausted]", outcomes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})

	t.Run("step order past policy steps records only exhausted and returns 0 dispatched", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatalf("sqlmock: %v", err)
		}
		defer db.Close()

		var outcomes []string
		repo := NewEscalationRepository(db).WithMetricsObserver(func(result string) {
			outcomes = append(outcomes, result)
		})
		ticker := service.NewEscalationTicker(repo, service.EscalationTickerOptions{
			OnOutcome: func(result string) {
				outcomes = append(outcomes, result)
			},
		})

		mock.ExpectQuery(`select incident_id\s+from incident_escalation_state`).
			WithArgs(service.DefaultEscalationBatchSize).
			WillReturnRows(sqlmock.NewRows([]string{"incident_id"}).AddRow(uint64(44)))
		expectLockIncidentAndState(mock, 44, 9, 5, 1)
		mock.ExpectQuery(`select s\.id, s\.policy_id, s\.step_order, s\.delay_minutes, s\.target_type, s\.target_id`).
			WithArgs(uint64(9)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "policy_id", "step_order", "delay_minutes", "target_type", "target_id", "target_display_name"}).
				AddRow(uint64(1), uint64(9), uint32(1), uint32(5), "team_webhook", nil, nil))
		mock.ExpectExec(`update incident_escalation_state\s+set active = 0`).
			WithArgs(uint64(44)).
			WillReturnResult(sqlmock.NewResult(0, 1))
		mock.ExpectCommit()

		dispatched, err := ticker.ProcessOnce(context.Background())
		if err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if dispatched != 0 {
			t.Fatalf("dispatched = %d, want 0", dispatched)
		}
		if len(outcomes) != 1 || outcomes[0] != "exhausted" {
			t.Fatalf("outcomes = %v, want [exhausted]", outcomes)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatalf("sqlmock expectations: %v", err)
		}
	})
}
