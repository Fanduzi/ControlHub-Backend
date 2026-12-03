package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const investigationRunColumns = `id,service_resource_id,environment_id,parent_run_id,conclusion,evidence,execution_id,captured_at`

// InvestigationRunRepository stores immutable, owner-scoped investigation runs.
type InvestigationRunRepository struct {
	db *sql.DB
}

func NewInvestigationRunRepository(db *sql.DB) *InvestigationRunRepository {
	return &InvestigationRunRepository{db: db}
}

// InsertInvestigationRun writes the run and its audit event in one transaction.
// The conclusion is stored but never copied into the audit trail.
func (r *InvestigationRunRepository) InsertInvestigationRun(ctx context.Context, owner uint64, run model.SavedInvestigationRun, evidence []byte, now time.Time) (model.SavedInvestigationRun, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.SavedInvestigationRun{}, err
	}
	defer func() { _ = tx.Rollback() }()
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
	rows, err := r.db.QueryContext(ctx, `select `+investigationRunColumns+` from service_investigation_runs
		where owner_user_id=? order by id desc limit ?`, owner, limit)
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
		`select `+investigationRunColumns+` from service_investigation_runs where id=? and owner_user_id=?`, id, owner))
}

func scanInvestigationRun(row interface{ Scan(...any) error }) (model.SavedInvestigationRun, error) {
	var (
		run        model.SavedInvestigationRun
		parent     sql.NullInt64
		execution  sql.NullInt64
		evidence   []byte
		capturedAt time.Time
	)
	if err := row.Scan(&run.ID, &run.ServiceID, &run.EnvironmentID, &parent, &run.Conclusion, &evidence, &execution, &capturedAt); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	if parent.Valid {
		value := uint64(parent.Int64)
		run.ParentRunID = &value
	}
	if execution.Valid {
		run.Execution = &model.InvestigationExecution{ExecutionID: uint64(execution.Int64)}
	}
	if err := json.Unmarshal(evidence, &run.Evidence); err != nil {
		return model.SavedInvestigationRun{}, err
	}
	run.CapturedAt = capturedAt.UTC()
	return run, nil
}
