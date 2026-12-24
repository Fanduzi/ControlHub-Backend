// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

// QueryDisclosureReader reads disclosure policies.
type QueryDisclosureReader interface {
	ListByTarget(ctx context.Context, targetResourceID uint64) ([]model.ResultDisclosurePolicy, error)
	GetByScope(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosurePolicy, error)
}

// QueryDisclosureWriter writes disclosure policies.
type QueryDisclosureWriter interface {
	Insert(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error)
	Update(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) error
	Delete(ctx context.Context, targetResourceID uint64, database, schema, object, column string) error
}

// MySQLQueryDisclosureRepository implements QueryDisclosureReader and
// QueryDisclosureWriter against the query_result_disclosure_policies table. It
// never stores raw result values, DSNs, credentials, or actor data.
type MySQLQueryDisclosureRepository struct {
	db *sql.DB
}

// NewQueryDisclosureRepository constructs a MySQLQueryDisclosureRepository.
func NewQueryDisclosureRepository(db *sql.DB) *MySQLQueryDisclosureRepository {
	return &MySQLQueryDisclosureRepository{db: db}
}

// ListByTarget returns all disclosure policies for a target, ordered by the
// canonical key segments: database_name, schema_name, object_name, column_name.
func (r *MySQLQueryDisclosureRepository) ListByTarget(ctx context.Context, targetResourceID uint64) ([]model.ResultDisclosurePolicy, error) {
	const q = `select id, target_resource_id, database_name, schema_name, object_name, column_name, mode, created_at, updated_at
	           from query_result_disclosure_policies
	           where target_resource_id = ?
	           order by database_name, schema_name, object_name, column_name`
	rows, err := r.db.QueryContext(ctx, q, targetResourceID)
	if err != nil {
		return nil, fmt.Errorf("list disclosure policies: %w", err)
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

const personalSchemaPolicyScope = ` FROM query_result_disclosure_policies
WHERE target_resource_id=? AND database_name=? AND schema_name=? AND mode='raw_copy_allowed'`

func (r *MySQLQueryDisclosureRepository) ListPersonalSchemaTables(ctx context.Context, targetID uint64, database, schema, table string, offset int) ([]string, error) {
	query := "SELECT DISTINCT object_name" + personalSchemaPolicyScope
	args := []any{targetID, database, schema}
	if table != "" {
		query += " AND object_name=?"
		args = append(args, table)
	}
	query += " ORDER BY object_name LIMIT ? OFFSET ?"
	args = append(args, model.PersonalSchemaTablesPerPage+1, offset)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

// ApprovedPersonalSchemaFields intersects a bounded batch of selectable catalog
// columns with the canonical raw-copy policy for the exact table/column pair.
func (r *MySQLQueryDisclosureRepository) ApprovedPersonalSchemaFields(ctx context.Context, targetID uint64, database, schema string, fields []model.PersonalSchemaField) (map[model.PersonalSchemaField]bool, error) {
	if len(fields) == 0 {
		return nil, nil
	}
	args := []any{targetID, database, schema}
	for _, field := range fields {
		args = append(args, field.Table, field.Column)
	}
	pairs := strings.TrimSuffix(strings.Repeat("(?,?),", len(fields)), ",")
	rows, err := r.db.QueryContext(ctx, "SELECT object_name,column_name"+personalSchemaPolicyScope+" AND (object_name,column_name) IN ("+pairs+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	approved := make(map[model.PersonalSchemaField]bool)
	for rows.Next() {
		var field model.PersonalSchemaField
		if err := rows.Scan(&field.Table, &field.Column); err != nil {
			return nil, err
		}
		approved[field] = true
	}
	return approved, rows.Err()
}

// ApprovedPersonalObjects reports which object names in the canonical
// (target, database, schema) scope have at least one raw_copy_allowed
// disclosure policy.
func (r *MySQLQueryDisclosureRepository) ApprovedPersonalObjects(ctx context.Context, targetID uint64, database, schema string, objects []string) (map[string]bool, error) {
	if len(objects) == 0 {
		return map[string]bool{}, nil
	}
	args := make([]any, 0, 3+len(objects))
	args = append(args, targetID, database, schema)
	for _, obj := range objects {
		args = append(args, obj)
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(objects)), ",")
	rows, err := r.db.QueryContext(ctx, "SELECT DISTINCT object_name"+personalSchemaPolicyScope+" AND object_name IN ("+placeholders+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	approved := make(map[string]bool, len(objects))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		approved[name] = true
	}
	return approved, rows.Err()
}

// InsertPersonalMetadataAudit attributes a metadata read independently from SQL execution history.
func (r *MySQLQueryDisclosureRepository) InsertPersonalMetadataAudit(ctx context.Context, machineID, targetID uint64, event, result string) error {
	_, err := r.db.ExecContext(ctx, insertExecutionAuditSQL, nil, machineID, targetID, event, result)
	return err
}

// GetByScope returns the disclosure policy for the exact canonical scope
// (target_resource_id, database_name, schema_name, object_name, column_name).
// All five segments are bound parameters: a missing-schema lookup can never
// silently hit a schema-scoped sibling row, and vice versa.
// Returns sql.ErrNoRows when no matching policy exists (caller treats as blocked).
func (r *MySQLQueryDisclosureRepository) GetByScope(ctx context.Context, targetResourceID uint64, database, schema, object, column string) (model.ResultDisclosurePolicy, error) {
	const q = `select id, target_resource_id, database_name, schema_name, object_name, column_name, mode, created_at, updated_at
	           from query_result_disclosure_policies
	           where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`
	var p model.ResultDisclosurePolicy
	var mode string
	err := r.db.QueryRowContext(ctx, q, targetResourceID, database, schema, object, column).Scan(
		&p.ID, &p.TargetResourceID, &p.DatabaseName, &p.SchemaName, &p.ObjectName, &p.ColumnName,
		&mode, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ResultDisclosurePolicy{}, sql.ErrNoRows
		}
		return model.ResultDisclosurePolicy{}, fmt.Errorf("get disclosure policy: %w", err)
	}
	p.Mode = model.ResultDisclosureMode(mode)
	return p, nil
}

// GetByScopes fetches multiple canonical disclosure policy scopes for one
// target in a single batched query (chunked for safety on wide projections).
func (r *MySQLQueryDisclosureRepository) GetByScopes(
	ctx context.Context,
	targetResourceID uint64,
	scopes []service.DisclosurePolicyScope,
) (map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy, error) {
	result := make(map[service.DisclosurePolicyScope]model.ResultDisclosurePolicy, len(scopes))
	if len(scopes) == 0 {
		return result, nil
	}
	const chunkSize = 200
	for start := 0; start < len(scopes); start += chunkSize {
		end := start + chunkSize
		if end > len(scopes) {
			end = len(scopes)
		}
		chunk := scopes[start:end]
		args := make([]any, 0, 1+len(chunk)*4)
		args = append(args, targetResourceID)
		for _, s := range chunk {
			args = append(args, s.Database, s.Schema, s.Object, s.Column)
		}
		tuples := strings.TrimSuffix(strings.Repeat("(?,?,?,?),", len(chunk)), ",")
		q := `select id, target_resource_id, database_name, schema_name, object_name, column_name, mode, created_at, updated_at
		      from query_result_disclosure_policies
		      where target_resource_id = ? and (database_name, schema_name, object_name, column_name) in (` + tuples + `)`
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("get disclosure policies batch: %w", err)
		}
		for rows.Next() {
			var p model.ResultDisclosurePolicy
			var mode string
			if err := rows.Scan(
				&p.ID, &p.TargetResourceID, &p.DatabaseName, &p.SchemaName, &p.ObjectName, &p.ColumnName,
				&mode, &p.CreatedAt, &p.UpdatedAt,
			); err != nil {
				rows.Close()
				return nil, fmt.Errorf("scan disclosure policy batch: %w", err)
			}
			p.Mode = model.ResultDisclosureMode(mode)
			key := service.DisclosurePolicyScope{
				Database: p.DatabaseName,
				Schema:   p.SchemaName,
				Object:   p.ObjectName,
				Column:   p.ColumnName,
			}
			result[key] = p
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate disclosure policy batch: %w", err)
		}
		rows.Close()
	}
	return result, nil
}

// Insert creates a new disclosure policy. Returns the new row ID. Returns
// service.ErrQueryDisclosurePolicyConflict if a policy with the same canonical
// scope already exists (UNIQUE constraint on target_resource_id,
// database_name, schema_name, object_name, column_name).
func (r *MySQLQueryDisclosureRepository) Insert(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	const q = `insert into query_result_disclosure_policies
	           (target_resource_id, database_name, schema_name, object_name, column_name, mode)
	           values (?, ?, ?, ?, ?, ?)`
	res, err := r.db.ExecContext(ctx, q,
		req.TargetResourceID, req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName, string(req.Mode),
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, service.ErrQueryDisclosurePolicyConflict
		}
		return 0, fmt.Errorf("insert disclosure policy: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("disclosure policy last insert id: %w", err)
	}
	return uint64(id), nil
}

// Update modifies the mode of an existing disclosure policy identified by its
// exact canonical scope (all five segments bound).
// Returns sql.ErrNoRows when no matching policy exists.
func (r *MySQLQueryDisclosureRepository) Update(ctx context.Context, req model.ResultDisclosurePolicyUpsertRequest) error {
	const q = `update query_result_disclosure_policies
	           set mode = ?
	           where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`
	res, err := r.db.ExecContext(ctx, q,
		string(req.Mode), req.TargetResourceID, req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName,
	)
	if err != nil {
		return fmt.Errorf("update disclosure policy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update disclosure policy rows affected: %w", err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// Delete removes a disclosure policy by its exact canonical scope (all five
// segments bound). It is idempotent: deleting a scope that has no row is not
// an error.
func (r *MySQLQueryDisclosureRepository) Delete(ctx context.Context, targetResourceID uint64, database, schema, object, column string) error {
	const q = `delete from query_result_disclosure_policies
	           where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`
	if _, err := r.db.ExecContext(ctx, q, targetResourceID, database, schema, object, column); err != nil {
		return fmt.Errorf("delete disclosure policy: %w", err)
	}
	return nil
}

func disclosurePolicyAuditChanges(database, schema, object, column string, mode model.ResultDisclosureMode, op model.AuditChangeOperation) []model.AuditChange {
	changes := []model.AuditChange{
		{Field: "databaseName", Operation: op, After: database},
		{Field: "objectName", Operation: op, After: object},
		{Field: "columnName", Operation: op, After: column},
	}
	if schema != "" {
		changes = append(changes, model.AuditChange{Field: "schemaName", Operation: op, After: schema})
	}
	if mode != "" {
		changes = append(changes, model.AuditChange{Field: "mode", Operation: op, After: string(mode)})
	}
	return changes
}

// InsertWithAudit creates a disclosure policy and records its structured audit
// event in one database transaction.
func (r *MySQLQueryDisclosureRepository) InsertWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) (uint64, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin insert disclosure policy tx: %w", err)
	}
	defer tx.Rollback()

	const q = `insert into query_result_disclosure_policies
	           (target_resource_id, database_name, schema_name, object_name, column_name, mode)
	           values (?, ?, ?, ?, ?, ?)`
	res, err := tx.ExecContext(ctx, q,
		req.TargetResourceID, req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName, string(req.Mode),
	)
	if err != nil {
		if isDuplicateKey(err) {
			return 0, service.ErrQueryDisclosurePolicyConflict
		}
		return 0, fmt.Errorf("insert disclosure policy: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("disclosure policy last insert id: %w", err)
	}
	changes := disclosurePolicyAuditChanges(req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName, req.Mode, model.AuditChangeAdd)
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, req.TargetResourceID, "query.disclosure_policy.created", "success", changes); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit insert disclosure policy tx: %w", err)
	}
	return uint64(id), nil
}

// UpdateWithAudit modifies a disclosure policy and records its structured audit
// event in one database transaction.
func (r *MySQLQueryDisclosureRepository) UpdateWithAudit(ctx context.Context, actorUserID uint64, req model.ResultDisclosurePolicyUpsertRequest) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin update disclosure policy tx: %w", err)
	}
	defer tx.Rollback()

	const q = `update query_result_disclosure_policies
	           set mode = ?
	           where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`
	res, err := tx.ExecContext(ctx, q,
		string(req.Mode), req.TargetResourceID, req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName,
	)
	if err != nil {
		return fmt.Errorf("update disclosure policy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update disclosure policy rows affected: %w", err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	changes := disclosurePolicyAuditChanges(req.DatabaseName, req.SchemaName, req.ObjectName, req.ColumnName, req.Mode, model.AuditChangeUpdate)
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, req.TargetResourceID, "query.disclosure_policy.updated", "success", changes); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit update disclosure policy tx: %w", err)
	}
	return nil
}

// DeleteWithAudit removes a disclosure policy and records its structured audit
// event in one database transaction when a row was actually deleted.
func (r *MySQLQueryDisclosureRepository) DeleteWithAudit(ctx context.Context, actorUserID, targetResourceID uint64, database, schema, object, column string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete disclosure policy tx: %w", err)
	}
	defer tx.Rollback()

	const q = `delete from query_result_disclosure_policies
	           where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`
	res, err := tx.ExecContext(ctx, q, targetResourceID, database, schema, object, column)
	if err != nil {
		return fmt.Errorf("delete disclosure policy: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete disclosure policy rows affected: %w", err)
	}
	if n > 0 {
		changes := disclosurePolicyAuditChanges(database, schema, object, column, "", model.AuditChangeRemove)
		if err := insertAuditEventWithChanges(ctx, tx, actorUserID, targetResourceID, "query.disclosure_policy.deleted", "success", changes); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete disclosure policy tx: %w", err)
	}
	return nil
}

// BulkUpsertWithAudit applies up to 200 disclosure policy mutations for one
// (target, database, schema) scope in ONE transaction: upserting
// raw_copy_allowed/masked_no_copy via INSERT ... ON DUPLICATE KEY UPDATE and
// deleting any existing row for "blocked" (preserving the fail-closed
// absent=blocked invariant), plus ONE atomic audit event.
func (r *MySQLQueryDisclosureRepository) BulkUpsertWithAudit(
	ctx context.Context,
	actorUserID uint64,
	req model.ResultDisclosurePolicyBulkRequest,
) (int, int, error) {
	items := append([]model.ResultDisclosurePolicyBulkItem(nil), req.Items...)
	sort.Slice(items, func(i, j int) bool {
		if items[i].ObjectName != items[j].ObjectName {
			return items[i].ObjectName < items[j].ObjectName
		}
		return items[i].ColumnName < items[j].ColumnName
	})

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin bulk disclosure policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const upsertQ = `insert into query_result_disclosure_policies
		(target_resource_id, database_name, schema_name, object_name, column_name, mode)
		values (?, ?, ?, ?, ?, ?)
		on duplicate key update mode = values(mode)`
	const deleteQ = `delete from query_result_disclosure_policies
		where target_resource_id = ? and database_name = ? and schema_name = ? and object_name = ? and column_name = ?`

	upserted := 0
	deleted := 0
	for _, item := range items {
		if item.Mode == model.ResultDisclosureBlocked {
			res, dErr := tx.ExecContext(ctx, deleteQ,
				req.TargetResourceID, req.DatabaseName, req.SchemaName, item.ObjectName, item.ColumnName,
			)
			if dErr != nil {
				return 0, 0, fmt.Errorf("bulk delete disclosure policy %s.%s: %w", item.ObjectName, item.ColumnName, dErr)
			}
			n, _ := res.RowsAffected()
			deleted += int(n)
			continue
		}
		if _, uErr := tx.ExecContext(ctx, upsertQ,
			req.TargetResourceID, req.DatabaseName, req.SchemaName, item.ObjectName, item.ColumnName, string(item.Mode),
		); uErr != nil {
			return 0, 0, fmt.Errorf("bulk upsert disclosure policy %s.%s: %w", item.ObjectName, item.ColumnName, uErr)
		}
		upserted++
	}

	const maxAuditedBulkObjectNames = 50
	uniqueObjects := make([]string, 0, len(items))
	seenObj := make(map[string]struct{}, len(items))
	for _, item := range items {
		obj := strings.TrimSpace(item.ObjectName)
		if obj == "" {
			continue
		}
		if _, ok := seenObj[obj]; !ok {
			seenObj[obj] = struct{}{}
			uniqueObjects = append(uniqueObjects, obj)
		}
	}
	sort.Strings(uniqueObjects)
	objectsTruncated := false
	if len(uniqueObjects) > maxAuditedBulkObjectNames {
		uniqueObjects = uniqueObjects[:maxAuditedBulkObjectNames]
		objectsTruncated = true
	}

	changes := []model.AuditChange{
		{Field: "databaseName", Operation: model.AuditChangeUpdate, After: req.DatabaseName},
		{Field: "upsertedCount", Operation: model.AuditChangeUpdate, After: upserted},
		{Field: "deletedCount", Operation: model.AuditChangeUpdate, After: deleted},
		{Field: "totalCount", Operation: model.AuditChangeUpdate, After: len(items)},
	}
	if len(uniqueObjects) > 0 {
		changes = append(changes, model.AuditChange{Field: "objectNames", Operation: model.AuditChangeUpdate, After: uniqueObjects})
	}
	if objectsTruncated {
		changes = append(changes, model.AuditChange{Field: "objectNamesTruncated", Operation: model.AuditChangeUpdate, After: true})
	}
	if req.SchemaName != "" {
		changes = append(changes, model.AuditChange{Field: "schemaName", Operation: model.AuditChangeUpdate, After: req.SchemaName})
	}
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, req.TargetResourceID, "query.disclosure_policy.bulk_updated", "success", changes); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit bulk disclosure policy tx: %w", err)
	}
	return upserted, deleted, nil
}
