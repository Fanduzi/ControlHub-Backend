package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const investigationRunColumns = `i.id,i.service_resource_id,i.environment_id,i.parent_run_id,i.conclusion,i.evidence,i.captured_at`
const investigationRunScope = ` from service_investigation_runs i
	join resources r on r.id=i.service_resource_id and r.environment_id=i.environment_id
	join environments e on e.id=i.environment_id
	where r.archived_at is null and r.resource_type='service' and ` + nonProductionDeploymentEnvironment

type investigationCapture struct {
	Service   model.ServiceInvestigation    `json:"service"`
	Execution *model.InvestigationExecution `json:"execution,omitempty"`
}

// InvestigationRunRepository stores immutable, owner-scoped investigation runs.
type InvestigationRunRepository struct {
	db *sql.DB
}

func NewInvestigationRunRepository(db *sql.DB) *InvestigationRunRepository {
	return &InvestigationRunRepository{db: db}
}

// InsertInvestigationRun writes the run and its audit event in one transaction.
// The conclusion is stored but never copied into the audit trail.
func (r *InvestigationRunRepository) InsertInvestigationRun(ctx context.Context, owner uint64, run model.SavedInvestigationRun, now time.Time) (model.SavedInvestigationRun, error) {
	evidence, err := json.Marshal(investigationCapture{Service: run.Evidence, Execution: run.Execution})
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var serviceID uint64
	err = tx.QueryRowContext(ctx, `select r.id from resources r join environments e on e.id=r.environment_id
		where r.id=? and r.environment_id=? and r.resource_type='service' and r.archived_at is null and `+nonProductionDeploymentEnvironment+` for share`, run.ServiceID, run.EnvironmentID).Scan(&serviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return model.SavedInvestigationRun{}, service.ErrResourceNotFound
	}
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	var executionID any
	if run.Execution != nil {
		executionID = run.Execution.ExecutionID
	}
	var parentID any
	if run.ParentRunID != nil {
		parentID = *run.ParentRunID
	}
	result, err := tx.ExecContext(ctx, `insert into service_investigation_runs
		(service_resource_id,environment_id,owner_user_id,parent_run_id,execution_id,conclusion,evidence,captured_at)
		values (?,?,?,?,?,?,?,?)`,
		run.ServiceID, run.EnvironmentID, owner, parentID, executionID, run.Conclusion, evidence, now)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	changes := []model.AuditChange{
		{Field: "investigation.runId", Operation: model.AuditChangeAdd, After: id},
		{Field: "investigation.serviceId", Operation: model.AuditChangeAdd, After: run.ServiceID},
	}
	if run.Evidence.Selected != nil {
		changes = append(changes, model.AuditChange{Field: "investigation.deploymentEventId", Operation: model.AuditChangeAdd, After: run.Evidence.Selected.EventID})
	}
	if run.Execution != nil {
		changes = append(changes, model.AuditChange{Field: "investigation.executionId", Operation: model.AuditChangeAdd, After: run.Execution.ExecutionID})
	}
	if run.ParentRunID != nil {
		changes = append(changes, model.AuditChange{Field: "investigation.parentRunId", Operation: model.AuditChangeAdd, After: *run.ParentRunID})
	}
	if err := insertInventoryAuditTx(ctx, tx, owner, run.ServiceID, "service.investigation.saved", changes); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run.ID, run.CapturedAt = uint64(id), now
	return run, nil
}

func (r *InvestigationRunRepository) ListInvestigationRuns(ctx context.Context, owner uint64, limit int) ([]model.SavedInvestigationRun, error) {
	rows, err := r.db.QueryContext(ctx, `select `+investigationRunColumns+investigationRunScope+`
		and i.owner_user_id=? order by i.id desc limit ?`, owner, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	runs := make([]model.SavedInvestigationRun, 0, limit)
	for rows.Next() {
		run, err := scanInvestigationRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	return runs, rows.Err()
}

// GetInvestigationRun reads exactly one owner's run; a foreign ID is no rows.
func (r *InvestigationRunRepository) GetInvestigationRun(ctx context.Context, owner, id uint64) (model.SavedInvestigationRun, error) {
	return scanInvestigationRun(r.db.QueryRowContext(ctx,
		`select `+investigationRunColumns+investigationRunScope+` and i.id=? and i.owner_user_id=?`, id, owner))
}

func scanInvestigationRun(row interface{ Scan(...any) error }) (model.SavedInvestigationRun, error) {
	var (
		run        model.SavedInvestigationRun
		parent     sql.Null[uint64]
		evidence   []byte
		capturedAt time.Time
	)
	if err := row.Scan(&run.ID, &run.ServiceID, &run.EnvironmentID, &parent, &run.Conclusion, &evidence, &capturedAt); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if parent.Valid {
		run.ParentRunID = &parent.V
	}
	var capture investigationCapture
	if err := json.Unmarshal(evidence, &capture); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run.Evidence, run.Execution, run.CapturedAt = capture.Service, capture.Execution, capturedAt.UTC()
	return run, nil
}
