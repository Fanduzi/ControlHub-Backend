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
	ListPersonalSchemaTables(ctx context.Context, targetID uint64, database, schema, table string, offset int) ([]string, error)
	ApprovedPersonalSchemaFields(ctx context.Context, targetID uint64, database, schema string, fields []model.PersonalSchemaField) (map[model.PersonalSchemaField]bool, error)
	InsertPersonalMetadataAudit(ctx context.Context, machineID, targetID uint64, event, result string) error
}

func (s *QueryExecutionService) WithPersonalTableSchema(repository PersonalSchemaRepository) *QueryExecutionService {
	s.personalSchema = repository
	return s
}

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
	bound, err := s.resolvePersonalSchemaScope(attempt, identity.ID, targetID, q.Database)
	if err != nil {
		return empty, err
	}
	return readPersonalMetadata(attempt, s, identity, bound.Target, "query.schema.personal.read", func(ctx context.Context) (model.PersonalTableSchemaResponse, error) {
		return s.readPersonalSchema(ctx, bound, q)
	})
}

func (s *QueryExecutionService) resolvePersonalSchemaScope(ctx context.Context, actorID, targetID uint64, database string) (BoundTargetAccess, error) {
	target, err := s.access.ResolveTarget(ctx, targetID)
	if err != nil || !isNonProductionSQLTarget(target) || !eligiblePersonalTarget(target, s.pgHTTPEntries) {
		return BoundTargetAccess{}, ErrQueryNotAllowed
	}
	if isPGEngine(target.ConnectionContext.Engine) != (database != "") {
		return BoundTargetAccess{}, ErrQueryValidationFailed
	}
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if err != nil || !isNonProductionSQLTarget(bound.Target) || !eligiblePersonalTarget(bound.Target, s.pgHTTPEntries) || bound.Target.ConnectionContext.Engine != target.ConnectionContext.Engine {
		return BoundTargetAccess{}, ErrQueryNotAllowed
	}
	return bound, nil
}

func (s *QueryExecutionService) readPersonalSchema(ctx context.Context, bound BoundTargetAccess, q model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	out, err := personalSchemaScope(bound)
	if err != nil {
		return out, err
	}
	page := max(q.Page, 1)
	names, err := s.personalSchema.ListPersonalSchemaTables(ctx, out.TargetID, out.Database, out.Schema, q.Table, (page-1)*model.PersonalSchemaTablesPerPage)
	if err != nil {
		return out, ErrQueryBackendFailure
	}
	if len(names) > model.PersonalSchemaTablesPerPage {
		names = names[:model.PersonalSchemaTablesPerPage]
		out.Truncated = true
		if page < model.PersonalSchemaMaxPage {
			next := page + 1
			out.NextPage = &next
		}
	}
	if len(names) > 0 {
		if bound.pgConfig == nil {
			err = s.readMySQLPersonalSchema(ctx, bound.dsn, q.Table, names, &out)
		} else {
			err = s.readPGPersonalSchema(ctx, bound, q.Table, names, &out)
		}
		if errors.Is(err, ErrSchemaTimeout) {
			return out, ErrQueryTimeout
		}
		if err != nil {
			return out, ErrQueryBackendFailure
		}
	}
	if q.Table != "" && len(out.Tables) == 0 {
		return out, ErrQueryObjectNotFound
	}
	return out, nil
}

func personalSchemaScope(bound BoundTargetAccess) (model.PersonalTableSchemaResponse, error) {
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
	return out, nil
}

const mysqlCatalogTableProjection = "c.TABLE_NAME,LEFT(t.TABLE_COMMENT,1024)"
const mysqlCatalogColumnProjection = ",c.COLUMN_NAME,c.COLUMN_TYPE,c.IS_NULLABLE='YES',LEFT(c.COLUMN_COMMENT,1024)"
const pgCatalogTableProjection = `c.relname,LEFT(COALESCE(pg_catalog.obj_description(c.oid,'pg_class'),''),1024)`
const pgCatalogColumnProjection = `,a.attname,pg_catalog.format_type(a.atttypid,a.atttypmod),NOT (a.attnotnull OR (t.typtype='d' AND t.typnotnull)),LEFT(COALESCE(pg_catalog.col_description(c.oid,a.attnum),''),1024)`

const mysqlPersonalCatalog = ` FROM information_schema.COLUMNS c JOIN information_schema.TABLES t
 ON BINARY t.TABLE_SCHEMA=BINARY c.TABLE_SCHEMA AND BINARY t.TABLE_NAME=BINARY c.TABLE_NAME
 WHERE BINARY c.TABLE_SCHEMA=BINARY ? AND t.TABLE_TYPE IN ('BASE TABLE','VIEW')
 AND FIND_IN_SET('select',c.PRIVILEGES)>0 AND `

func (s *QueryExecutionService) readMySQLPersonalSchema(ctx context.Context, dsn, table string, names []string, out *model.PersonalTableSchemaResponse) error {
	var (
		db      *sql.DB
		release func()
		err     error
	)
	if s.poolCache != nil {
		db, release, err = s.poolCache.AcquireMySQL(dsn)
	} else {
		db, err = sql.Open("mysql", dsn)
		if err == nil {
			release = func() { _ = db.Close() }
		}
	}
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	args := []any{out.Database}
	for _, name := range names {
		args = append(args, name)
	}
	list := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	query := "SELECT c.TABLE_NAME,c.COLUMN_NAME" + mysqlPersonalCatalog + "BINARY c.TABLE_NAME IN (" + list + ") ORDER BY BINARY c.TABLE_NAME,c.ORDINAL_POSITION"
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	fields, err := s.approvedCatalogFields(ctx, rows, table, len(names), out)
	closeErr := rows.Close()
	if err != nil || closeErr != nil || len(fields) == 0 {
		return errors.Join(err, closeErr)
	}
	projection := mysqlCatalogTableProjection
	if table != "" {
		projection += mysqlCatalogColumnProjection
	}
	args = []any{out.Database}
	for _, f := range fields {
		args = append(args, f.Table, f.Column)
	}
	pairs := strings.TrimSuffix(strings.Repeat("(?,?),", len(fields)), ",")
	query = "SELECT " + projection + mysqlPersonalCatalog + "(BINARY c.TABLE_NAME,BINARY c.COLUMN_NAME) IN (" + pairs + ") ORDER BY BINARY c.TABLE_NAME,c.ORDINAL_POSITION"
	rows, err = tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return scanPersonalSchema(rows, table, out)
}

const pgPersonalCatalog = ` FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
 JOIN pg_catalog.pg_type t ON t.oid=a.atttypid
 WHERE n.nspname::text COLLATE "C"=$1 AND c.relkind IN ('r','p','v','m')
 AND pg_catalog.has_schema_privilege(n.oid,'USAGE') AND pg_catalog.has_column_privilege(c.oid,a.attnum,'SELECT') AND `

func (s *QueryExecutionService) readPGPersonalSchema(ctx context.Context, bound BoundTargetAccess, table string, names []string, out *model.PersonalTableSchemaResponse) error {
	return withPGSchemaPooled(ctx, s.poolCache, bound.pgConfig, out.Database, func(ctx context.Context, tx pgx.Tx) error {
		const order = ` ORDER BY c.relname COLLATE "C",a.attnum`
		query := `SELECT c.relname,a.attname` + pgPersonalCatalog + `c.relname::text COLLATE "C"=ANY($2::text[])` + order
		rows, err := tx.Query(ctx, query, out.Schema, names)
		if err != nil {
			return err
		}
		fields, err := s.approvedCatalogFields(ctx, rows, table, len(names), out)
		rows.Close()
		if err != nil || len(fields) == 0 {
			return err
		}
		objects, columns := make([]string, 0, len(fields)), make([]string, 0, len(fields))
		for _, f := range fields {
			objects = append(objects, f.Table)
			columns = append(columns, f.Column)
		}
		projection := pgCatalogTableProjection
		if table != "" {
			projection += pgCatalogColumnProjection
		}
		query = `SELECT ` + projection + pgPersonalCatalog + `(c.relname::text COLLATE "C",a.attname::text COLLATE "C") IN (SELECT * FROM unnest($2::text[], $3::text[]))` + order
		rows, err = tx.Query(ctx, query, out.Schema, objects, columns)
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

// Read selectable names in declaration order. Fetch comments only for a column
// with an exact policy match, keeping one such column per directory entry.
func (s *QueryExecutionService) approvedCatalogFields(ctx context.Context, rows personalSchemaRows, table string, tableCount int, out *model.PersonalTableSchemaResponse) ([]model.PersonalSchemaField, error) {
	const batchSize = 128
	seen := make(map[string]bool, tableCount)
	var selected []model.PersonalSchemaField
	for {
		batch := make([]model.PersonalSchemaField, 0, batchSize)
		for len(batch) < batchSize && rows.Next() {
			var f model.PersonalSchemaField
			if err := rows.Scan(&f.Table, &f.Column); err != nil {
				return nil, err
			}
			if !seen[f.Table] {
				batch = append(batch, f)
			}
		}
		if err := rows.Err(); err != nil || len(batch) == 0 {
			return selected, err
		}
		approved, err := s.personalSchema.ApprovedPersonalSchemaFields(ctx, out.TargetID, out.Database, out.Schema, batch)
		if err != nil {
			return nil, err
		}
		for _, f := range batch {
			if !approved[f] || seen[f.Table] {
				continue
			}
			if table == "" {
				seen[f.Table] = true
			} else if len(selected) == model.PersonalSchemaColumnLimit {
				out.Truncated = true
				return selected, nil
			}
			selected = append(selected, f)
		}
		if len(batch) < batchSize || len(seen) == tableCount {
			return selected, nil
		}
	}
}

func scanPersonalSchema(rows personalSchemaRows, table string, out *model.PersonalTableSchemaResponse) error {
	var detail model.PersonalSchemaTable
	for rows.Next() {
		if table == "" {
			var summary model.PersonalSchemaTable
			if err := rows.Scan(&summary.Name, &summary.Comment); err != nil {
				return err
			}
			out.Tables = append(out.Tables, summary)
		} else {
			var col model.PersonalSchemaColumn
			if err := rows.Scan(&detail.Name, &detail.Comment, &col.Name, &col.DataType, &col.Nullable, &col.Comment); err != nil {
				return err
			}
			detail.Columns = append(detail.Columns, col)
		}
	}
	if len(detail.Columns) > 0 {
		out.Tables = append(out.Tables, detail)
	}
	return rows.Err()
}
