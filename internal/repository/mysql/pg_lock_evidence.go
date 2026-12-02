package mysql

import (
	"context"
	"database/sql"

	"github.com/fan/controlhub/internal/model"
)

// Read the sample and execution under the same ownership predicate. Personal
// machine ownership survives credential rotation, as in personal history.
func (r *QueryExecutionRepository) OwnPGLockEvidence(ctx context.Context, owner, executionID uint64) (model.PGLockEvidence, string, error) {
	var result model.PGLockEvidence
	var database string
	var observed sql.NullTime
	var blockers sql.Null[uint32]
	err := r.db.QueryRowContext(ctx, `SELECT e.id,e.target_resource_id,e.database_name,e.created_at,w.observed_at,w.blocking_sessions
		FROM pg_execution_lock_checks w JOIN query_executions e ON e.id=w.execution_id
		LEFT JOIN machine_principals p ON p.id=e.actor_machine_principal_id
		WHERE e.id=? AND lower(trim(e.engine))='postgresql' AND
		((e.actor_user_id=? AND e.actor_machine_principal_id IS NULL) OR (e.actor_user_id IS NULL AND p.owner_user_id=?))`, executionID, owner, owner).
		Scan(&result.ExecutionID, &result.TargetID, &database, &result.RecordedAt, &observed, &blockers)
	if err != nil {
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
