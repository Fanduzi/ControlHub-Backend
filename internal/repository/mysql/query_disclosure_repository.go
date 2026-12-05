// Package mysql provides MySQL-backed repository implementations.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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
