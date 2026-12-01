package mysql

import (
	"context"

	"github.com/fan/controlhub/internal/model"
)

// Credential rotation, revocation and quota retention do not change ownership
// of execution evidence. Only the immutable principal owner participates here.
func (r *QueryExecutionRepository) ListOwnAIExecutions(ctx context.Context, owner, executionID, beforeID uint64) (model.PersonalExecutionPage, error) {
	page := model.PersonalExecutionPage{Items: []model.PersonalExecutionSummary{}}
	query := `SELECT e.id, e.target_resource_id, COALESCE(t.display_name,''), e.engine, p.name,
		e.database_name, e.schema_name, e.status, e.row_count, e.created_at
		FROM machine_principals p JOIN query_executions e ON e.actor_machine_principal_id=p.id
		LEFT JOIN resources t ON t.id=e.target_resource_id
		WHERE p.owner_user_id=? AND e.actor_user_id IS NULL`
	args := []any{owner}
	if executionID != 0 {
		query += " AND e.id=?"
		args = append(args, executionID)
	}
	if beforeID != 0 {
		query += " AND e.id<?"
		args = append(args, beforeID)
	}
	query += " ORDER BY e.id DESC LIMIT ?"
	args = append(args, model.PersonalExecutionPageSize+1)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		if len(page.Items) == model.PersonalExecutionPageSize {
			page.NextBeforeID = page.Items[len(page.Items)-1].ExecutionID
			break
		}
		var item model.PersonalExecutionSummary
		if err := rows.Scan(&item.ExecutionID, &item.TargetID, &item.TargetName, &item.Engine, &item.Principal,
			&item.Database, &item.Schema, &item.Status, &item.RowCount, &item.CreatedAt); err != nil {
			return model.PersonalExecutionPage{}, err
		}
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}
