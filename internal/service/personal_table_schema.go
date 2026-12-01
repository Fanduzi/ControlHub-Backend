package service

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

type PersonalSchemaRepository interface {
	ListPersonalSchemaNames(ctx context.Context, targetID uint64, database, schema, table string, offset int) ([]string, error)
	InsertPersonalSchemaAudit(ctx context.Context, machineID, targetID uint64, result string) error
}

func (s *QueryExecutionService) WithPersonalTableSchema(repository PersonalSchemaRepository) *QueryExecutionService {
	s.personalSchema = repository
	return s
}

// DescribePersonalTable uses the same target and per-owner admission boundary
// as personal SQL. It reads catalog metadata and never enters SQL execution.
func (s *QueryExecutionService) DescribePersonalTable(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64, q model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	var empty model.PersonalTableSchemaResponse
	if identity.Kind != model.QueryExecutionActorMachine || identity.PersonalOwnerID == 0 || identity.Validate() != nil {
		return empty, ErrMachineScopeDenied
	}
	if targetID == 0 || q.Validate() != nil {
		return empty, ErrQueryValidationFailed
	}
	if s.personalBudget == nil || s.personalSchema == nil {
		return empty, ErrQueryBackendFailure
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, err := s.access.ResolveTarget(attempt, targetID)
	if err != nil || !eligiblePersonalTarget(target, s.pgHTTPEntries) {
		return empty, ErrQueryNotAllowed
	}
	if isPGEngine(target.ConnectionContext.Engine) != (q.Database != "") {
		return empty, ErrQueryValidationFailed
	}
	bound, err := s.access.ResolveMetadata(attempt, identity.ID, targetID, q.Database)
	if err != nil || !eligiblePersonalTarget(bound.Target, s.pgHTTPEntries) || bound.Target.ConnectionContext.Engine != target.ConnectionContext.Engine {
		return empty, ErrQueryNotAllowed
	}
	// A metadata read costs one call in the shared owner budget. Its one-row
	// reservation is settled at zero because it never returns business rows.
	reservation, err := s.personalBudget.Reserve(attempt, identity.PersonalOwnerID, 1)
	if err != nil {
		if errors.Is(err, ErrQueryRateLimited) || errors.Is(err, ErrQueryNotAllowed) {
			return empty, err
		}
		return empty, ErrQueryBackendFailure
	}
	result, readErr := s.readPersonalSchema(attempt, bound, q)
	if attempt.Err() != nil {
		readErr = ErrQueryTimeout
	}
	evidence, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	outcome := "success"
	if readErr != nil {
		outcome = "failed"
	}
	auditErr := s.personalSchema.InsertPersonalSchemaAudit(evidence, identity.ID, targetID, outcome)
	settleErr := s.personalBudget.Settle(evidence, identity.PersonalOwnerID, reservation, 0, 0)
	if auditErr != nil || settleErr != nil {
		return empty, ErrQueryBackendFailure
	}
	if readErr != nil {
		return empty, readErr
	}
	return result, nil
}

func (s *QueryExecutionService) readPersonalSchema(ctx context.Context, bound BoundTargetAccess, q model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	out := model.PersonalTableSchemaResponse{
		TargetID: bound.Target.ResourceID, Engine: bound.Target.ConnectionContext.Engine,
		Tables: []model.PersonalSchemaTable{},
	}
	if bound.pgConfig == nil {
		cfg, err := mysql.ParseDSN(bound.dsn)
		if err != nil || cfg.DBName == "" || slices.Contains(systemDatabases, strings.ToLower(cfg.DBName)) {
			return out, ErrQueryNotAllowed
		}
		out.Database = cfg.DBName
	} else {
		out.Database, out.Schema = bound.Credential.DatabaseName, bound.Credential.DefaultSchema
		if out.Schema == "" || slices.Contains(pgExcludedSchemas(), out.Schema) || strings.HasPrefix(out.Schema, "pg_") {
			return out, ErrQueryNotAllowed
		}
	}
	page := max(q.Page, 1)
	names, err := s.personalSchema.ListPersonalSchemaNames(ctx, out.TargetID, out.Database, out.Schema, q.Table, (page-1)*model.PersonalSchemaTablesPerPage)
	if err != nil {
		return out, ErrQueryBackendFailure
	}
	if len(names) == 0 {
		if q.Table != "" {
			return out, ErrQueryObjectNotFound
		}
		return out, nil
	}
	limit := model.PersonalSchemaTablesPerPage
	if q.Table != "" {
		limit = model.PersonalSchemaColumnLimit
	}
	if len(names) > limit {
		out.Truncated = true
		names = names[:limit]
		if q.Table == "" && page < model.PersonalSchemaMaxPage {
			next := page + 1
			out.NextPage = &next
		}
	}
	if bound.pgConfig == nil {
		err = readMySQLPersonalSchema(ctx, bound.dsn, q.Table, names, &out)
	} else {
		err = readPGPersonalSchema(ctx, bound, q.Table, names, &out)
	}
	if err != nil {
		return out, ErrQueryBackendFailure
	}
	if q.Table != "" && len(out.Tables) == 0 {
		return out, ErrQueryObjectNotFound
	}
	return out, nil
}

const mysqlPersonalSchemaTables = `SELECT t.TABLE_NAME, LEFT(t.TABLE_COMMENT,1024)
FROM information_schema.TABLES t
WHERE BINARY t.TABLE_SCHEMA = BINARY ? AND t.TABLE_TYPE IN ('BASE TABLE','VIEW')
  AND EXISTS (SELECT 1 FROM information_schema.COLUMNS c
    WHERE BINARY c.TABLE_SCHEMA = BINARY t.TABLE_SCHEMA AND BINARY c.TABLE_NAME = BINARY t.TABLE_NAME
      AND FIND_IN_SET('select',c.PRIVILEGES) > 0)
  AND BINARY t.TABLE_NAME IN (`

const mysqlPersonalSchemaColumns = `SELECT c.COLUMN_NAME, c.DATA_TYPE, c.IS_NULLABLE='YES', LEFT(c.COLUMN_COMMENT,1024), LEFT(t.TABLE_COMMENT,1024)
FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
  ON BINARY t.TABLE_SCHEMA = BINARY c.TABLE_SCHEMA AND BINARY t.TABLE_NAME = BINARY c.TABLE_NAME
WHERE BINARY c.TABLE_SCHEMA = BINARY ? AND BINARY c.TABLE_NAME = BINARY ?
  AND t.TABLE_TYPE IN ('BASE TABLE','VIEW') AND FIND_IN_SET('select', c.PRIVILEGES) > 0
  AND BINARY c.COLUMN_NAME IN (`

func readMySQLPersonalSchema(ctx context.Context, dsn, table string, names []string, out *model.PersonalTableSchemaResponse) error {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := []any{out.Database}
	query, order := mysqlPersonalSchemaTables, "TABLE_NAME"
	if table != "" {
		args = append(args, table)
		query, order = mysqlPersonalSchemaColumns, "c.ORDINAL_POSITION"
	}
	for _, name := range names {
		args = append(args, name)
	}
	query += strings.TrimSuffix(strings.Repeat("?,", len(names)), ",") + ") ORDER BY " + order
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return scanPersonalSchema(rows, table, out)
}

const pgPersonalSchemaTables = `SELECT c.relname, LEFT(COALESCE(pg_catalog.obj_description(c.oid, 'pg_class'),''),1024)
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relname=ANY($2::text[]) AND c.relkind IN ('r','p','v','m')
  AND pg_catalog.has_schema_privilege(n.oid,'USAGE') AND pg_catalog.has_any_column_privilege(c.oid,'SELECT')
ORDER BY c.relname`

const pgPersonalSchemaColumns = `SELECT a.attname, pg_catalog.format_type(a.atttypid,a.atttypmod), NOT a.attnotnull,
  LEFT(COALESCE(pg_catalog.col_description(c.oid,a.attnum),''),1024), LEFT(COALESCE(pg_catalog.obj_description(c.oid,'pg_class'),''),1024)
FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
WHERE n.nspname=$1 AND c.relname=$2 AND a.attname=ANY($3::text[]) AND c.relkind IN ('r','p','v','m')
  AND pg_catalog.has_schema_privilege(n.oid,'USAGE') AND pg_catalog.has_column_privilege(c.oid,a.attnum,'SELECT')
ORDER BY a.attnum`

func readPGPersonalSchema(ctx context.Context, bound BoundTargetAccess, table string, names []string, out *model.PersonalTableSchemaResponse) error {
	return withPGSchema(ctx, bound.pgConfig, out.Database, func(ctx context.Context, tx pgx.Tx) error {
		query, args := pgPersonalSchemaTables, []any{out.Schema, names}
		if table != "" {
			query, args = pgPersonalSchemaColumns, []any{out.Schema, table, names}
		}
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return scanPersonalSchema(rows, table, out)
	})
}

type personalSchemaRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func scanPersonalSchema(rows personalSchemaRows, table string, out *model.PersonalTableSchemaResponse) error {
	if table == "" {
		for rows.Next() {
			var summary model.PersonalSchemaTable
			if err := rows.Scan(&summary.Name, &summary.Comment); err != nil {
				return err
			}
			out.Tables = append(out.Tables, summary)
		}
		return rows.Err()
	}
	result := model.PersonalSchemaTable{Name: table}
	for rows.Next() {
		var col model.PersonalSchemaColumn
		if err := rows.Scan(&col.Name, &col.DataType, &col.Nullable, &col.Comment, &result.Comment); err != nil {
			return err
		}
		result.Columns = append(result.Columns, col)
	}
	if len(result.Columns) != 0 {
		out.Tables = append(out.Tables, result)
	}
	return rows.Err()
}
