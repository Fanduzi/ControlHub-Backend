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

func TestInsertPersonalMachineInvestigationRunAuditFailureMapsToBackendError(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	repo := NewInvestigationRunRepository(db)
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	run := model.SavedInvestigationRun{
		ServiceID:     5,
		EnvironmentID: 1,
		Visibility:    model.InvestigationVisibilityPersonal,
		Conclusion:    "private draft conclusion must not leak",
		Evidence: model.ServiceInvestigation{
			Service:       model.InvestigationService{ServiceID: 5},
			EnvironmentID: 1,
			Selected:      &model.DeploymentReceipt{EventID: "deploy-1", ServiceID: 5, EnvironmentID: 1},
		},
	}

	mock.ExpectBegin()
	mock.ExpectQuery(`select r\.id from resources r join environments e`).
		WithArgs(uint64(5), uint64(1)).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(uint64(5)))
	mock.ExpectExec(`insert into service_investigation_runs`).
		WithArgs(
			uint64(5), uint64(1), uint64(7), model.InvestigationVisibilityPersonal,
			nil, nil, run.Conclusion, sqlmock.AnyArg(), now,
		).
		WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectExec(`insert into audit_events`).
		WithArgs(uint64(91), uint64(5), "service.investigation.saved", sqlmock.AnyArg()).
		WillReturnError(errors.New("audit_events disk full"))
	mock.ExpectRollback()

	_, err = repo.InsertPersonalMachineInvestigationRun(context.Background(), 7, 91, run, now)
	if !errors.Is(err, service.ErrQueryBackendFailure) {
		t.Fatalf("err = %v, want service.ErrQueryBackendFailure", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
