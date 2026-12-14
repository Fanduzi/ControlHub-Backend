package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// ListPoliciesByScope returns all disclosure policies matching the exact
// canonical (targetResourceID, database, schema) ordered deterministically.
func (r *MySQLQueryDisclosureRepository) ListPoliciesByScope(
	ctx context.Context,
	targetResourceID uint64,
	database, schema string,
) ([]model.ResultDisclosurePolicy, error) {
	const q = `select id, target_resource_id, database_name, schema_name, object_name, column_name, mode, created_at, updated_at
	           from query_result_disclosure_policies
	           where target_resource_id = ? and database_name = ? and schema_name = ?
	           order by object_name, column_name, id`
	rows, err := r.db.QueryContext(ctx, q, targetResourceID, database, schema)
	if err != nil {
		return nil, fmt.Errorf("list disclosure policies by scope: %w", err)
	}
	defer rows.Close()

	items := make([]model.ResultDisclosurePolicy, 0)
	for rows.Next() {
		var p model.ResultDisclosurePolicy
		var mode string
		if err := rows.Scan(
			&p.ID, &p.TargetResourceID, &p.DatabaseName, &p.SchemaName, &p.ObjectName, &p.ColumnName,
			&mode, &p.CreatedAt, &p.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan disclosure policy: %w", err)
		}
		p.Mode = model.ResultDisclosureMode(mode)
		items = append(items, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate disclosure policies: %w", err)
	}
	return items, nil
}

// RecordDiscoveryScanAudit persists a counts-only discovery scan audit event.
func (r *MySQLQueryDisclosureRepository) RecordDiscoveryScanAudit(
	ctx context.Context,
	actorUserID, targetResourceID uint64,
	changes []model.AuditChange,
) error {
	return insertAuditEventWithChanges(ctx, r.db, actorUserID, targetResourceID, "query.disclosure.discovery.scanned", "success", changes)
}

// ApplyTighteningBatchWithAudit atomically tightens existing exposed_raw rows
// (either updating mode to masked_no_copy or deleting the policy row back to the
// fail-closed absent/blocked state). Never inserts or persists blocked rows.
// Aborts with service.ErrDisclosureDiscoveryStale if any selected row was deleted
// or modified concurrently.
func (r *MySQLQueryDisclosureRepository) ApplyTighteningBatchWithAudit(
	ctx context.Context,
	actorUserID, targetResourceID uint64,
	database, schema string,
	items []model.DisclosureDiscoveryApplyItem,
) (model.DisclosureDiscoveryApplyResponse, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("begin disclosure discovery apply tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock selected policy rows in deterministic ID order (FOR UPDATE) to prevent
	// deadlocks and detect concurrent deletes or mode edits reliably.
	ordered := slices.Clone(items)
	slices.SortFunc(ordered, func(a, b model.DisclosureDiscoveryApplyItem) int {
		if a.PolicyID < b.PolicyID {
			return -1
		}
		if a.PolicyID > b.PolicyID {
			return 1
		}
		return 0
	})

	idArgs := make([]any, 0, len(ordered))
	for _, it := range ordered {
		idArgs = append(idArgs, it.PolicyID)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ordered)), ",")
	lockSQL := `select id, target_resource_id, database_name, schema_name, object_name, column_name, mode
	            from query_result_disclosure_policies
	            where id in (` + placeholders + `)
	            order by id asc
	            for update`
	rows, err := tx.QueryContext(ctx, lockSQL, idArgs...)
	if err != nil {
		return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("lock disclosure policy rows: %w", err)
	}
	type lockedRow struct {
		targetID uint64
		dbName   string
		schema   string
		object   string
		column   string
		mode     string
	}
	locked := make(map[uint64]lockedRow, len(ordered))
	for rows.Next() {
		var (
			id  uint64
			row lockedRow
		)
		if scanErr := rows.Scan(&id, &row.targetID, &row.dbName, &row.schema, &row.object, &row.column, &row.mode); scanErr != nil {
			_ = rows.Close()
			return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("scan locked disclosure policy: %w", scanErr)
		}
		locked[id] = row
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return model.DisclosureDiscoveryApplyResponse{}, err
	}
	_ = rows.Close()

	var resp model.DisclosureDiscoveryApplyResponse
	for _, it := range ordered {
		row, exists := locked[it.PolicyID]
		if !exists {
			return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: policy %d no longer exists", service.ErrDisclosureDiscoveryStale, it.PolicyID)
		}
		if row.targetID != targetResourceID || row.dbName != database || row.schema != schema ||
			row.object != it.ObjectName || row.column != it.ColumnName {
			return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: policy %d scope drifted", service.ErrDisclosureDiscoveryStale, it.PolicyID)
		}
		if row.mode != string(model.ResultDisclosureRawCopyAllowed) {
			return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: policy %d is no longer raw_copy_allowed (now %s)", service.ErrDisclosureDiscoveryStale, it.PolicyID, row.mode)
		}

		switch it.Action {
		case model.DisclosureTightenToMasked:
			res, execErr := tx.ExecContext(ctx, `
				update query_result_disclosure_policies
				set mode = 'masked_no_copy'
				where id = ? and mode = 'raw_copy_allowed'
			`, it.PolicyID)
			if execErr != nil {
				return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("update disclosure policy %d: %w", it.PolicyID, execErr)
			}
			aff, _ := res.RowsAffected()
			if aff != 1 {
				return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: concurrent modification on policy %d", service.ErrDisclosureDiscoveryStale, it.PolicyID)
			}
			resp.UpdatedToMaskedCount++

		case model.DisclosureTightenDeleteRow:
			res, execErr := tx.ExecContext(ctx, `
				delete from query_result_disclosure_policies
				where id = ? and mode = 'raw_copy_allowed'
			`, it.PolicyID)
			if execErr != nil {
				return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("delete disclosure policy %d: %w", it.PolicyID, execErr)
			}
			aff, _ := res.RowsAffected()
			if aff != 1 {
				return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: concurrent deletion on policy %d", service.ErrDisclosureDiscoveryStale, it.PolicyID)
			}
			resp.DeletedPolicyCount++

		default:
			return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("%w: unsupported tightening action %q", service.ErrValidationFailed, it.Action)
		}
	}
	resp.TotalTightenedCount = resp.UpdatedToMaskedCount + resp.DeletedPolicyCount

	confirmedAuditChanges := []model.AuditChange{
		{Field: "updatedToMaskedCount", Operation: model.AuditChangeAdd, After: resp.UpdatedToMaskedCount},
		{Field: "deletedPolicyCount", Operation: model.AuditChangeAdd, After: resp.DeletedPolicyCount},
		{Field: "totalTightenedCount", Operation: model.AuditChangeAdd, After: resp.TotalTightenedCount},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, targetResourceID, "query.disclosure.discovery.applied", "success", confirmedAuditChanges); err != nil {
		return model.DisclosureDiscoveryApplyResponse{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DisclosureDiscoveryApplyResponse{}, fmt.Errorf("commit disclosure discovery apply tx: %w", err)
	}
	return resp, nil
}

var _ service.DisclosureDiscoveryStore = (*MySQLQueryDisclosureRepository)(nil)
