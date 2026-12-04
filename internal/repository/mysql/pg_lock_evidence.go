package mysql

import (
	"context"
	"database/sql"

	"github.com/fan/controlhub/internal/model"
)

// Personal machine ownership survives credential rotation, as in personal history.
const ownedPGLockEvidence = `SELECT e.id,e.target_resource_id,e.database_name,e.created_at,w.observed_at,w.blocking_sessions
	FROM pg_execution_lock_checks w JOIN query_executions e ON e.id=w.execution_id
	LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id
	WHERE lower(trim(e.engine))='postgresql' AND
	((e.actor_user_id=? AND e.actor_machine_principal_id IS NULL) OR (e.actor_user_id IS NULL AND p.owner_user_id=?))`

func (r *QueryExecutionRepository) OwnPGLockEvidence(ctx context.Context, owner, executionID uint64) (model.PGLockEvidence, string, error) {
	return scanPGLockEvidence(r.db.QueryRowContext(ctx, ownedPGLockEvidence+` AND e.id=?`, owner, owner, executionID))
}

// OwnExecutionSummary returns non-sensitive execution metadata for an execution
// owned directly by the user or by one of their personal machine principals.
func (r *QueryExecutionRepository) OwnExecutionSummary(ctx context.Context, owner, executionID uint64) (model.InvestigationExecutionSummary, error) {
	var summary model.InvestigationExecutionSummary
	err := r.db.QueryRowContext(ctx, `SELECT e.target_resource_id, COALESCE(r.display_name, ''), e.engine, e.status, e.row_count, e.created_at
		FROM query_executions e
		LEFT JOIN machine_principals p ON p.id = e.actor_machine_principal_id
		LEFT JOIN resources r ON r.id = e.target_resource_id
		WHERE e.id = ?
		  AND ((e.actor_user_id = ? AND e.actor_machine_principal_id IS NULL)
		    OR (e.actor_user_id IS NULL AND p.owner_user_id = ?))`, executionID, owner, owner).
		Scan(&summary.TargetID, &summary.TargetName, &summary.Engine, &summary.Status, &summary.RowCount, &summary.RecordedAt)
	if err != nil {
		return model.InvestigationExecutionSummary{}, err
	}
	summary.RecordedAt = summary.RecordedAt.UTC()
	return summary, nil
}

// History reads the samples for its bounded page in one owner-scoped query.
func (r *QueryExecutionRepository) OwnPGLockEvidencePage(ctx context.Context, owner, target uint64, ids []uint64) (map[string]*model.PGLockEvidence, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, 3+len(ids))
	args = append(args, owner, owner, target)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := r.db.QueryContext(ctx, ownedPGLockEvidence+` AND e.target_resource_id=? AND e.id IN (`+buildInClause(len(ids))+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make(map[string]*model.PGLockEvidence)
	for rows.Next() {
		evidence, _, err := scanPGLockEvidence(rows)
		if err != nil {
			return nil, err
		}
		page[evidence.ExecutionID] = &evidence
	}
	return page, rows.Err()
}

func scanPGLockEvidence(row interface{ Scan(...any) error }) (model.PGLockEvidence, string, error) {
	var result model.PGLockEvidence
	var database string
	var observed sql.NullTime
	var blockers sql.Null[uint32]
	if err := row.Scan(&result.ExecutionID, &result.TargetID, &database, &result.RecordedAt, &observed, &blockers); err != nil {
		return model.PGLockEvidence{}, "", err
	}
	result.RecordedAt = result.RecordedAt.UTC()
	result.Status = model.PGLockNotObserved
	if observed.Valid && blockers.Valid {
		result.Status = model.PGLockWaitObserved
		result.Wait = &model.PGLockWait{ObservedAt: observed.Time.UTC(), BlockingSessions: blockers.V}
	}
	return result, database, nil
}
