package service

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

// BrowseDisclosureCatalog finds selectable columns before a disclosure policy
// exists. Its administrator-only result is independent of the personal catalog.
func (s *QueryExecutionService) BrowseDisclosureCatalog(ctx context.Context, actor AuthenticatedUser, targetID uint64, q model.PersonalTableSchemaQuery) (model.PersonalTableSchemaResponse, error) {
	var empty model.PersonalTableSchemaResponse
	if actor.ID == 0 || actor.Role != "admin" {
		return empty, ErrQueryNotAllowed
	}
	if targetID == 0 || q.Validate() != nil {
		return empty, ErrQueryValidationFailed
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	bound, err := s.resolvePersonalSchemaScope(attempt, actor.ID, targetID, q.Database)
	if err != nil {
		return empty, err
	}
	if bound.Target.ConnectionContext.Engine != "mysql" && !isPGEngine(bound.Target.ConnectionContext.Engine) {
		return empty, ErrQueryNotAllowed
	}
	out, err := personalSchemaScope(bound)
	if err != nil {
		return empty, err
	}
	page := max(q.Page, 1)
	if bound.pgConfig == nil {
		err = readMySQLDisclosureCatalog(attempt, s.poolCache, bound.dsn, q.Table, page, &out)
	} else {
		err = readPGDisclosureCatalog(attempt, s.poolCache, bound, q.Table, page, &out)
	}
	if errors.Is(err, ErrSchemaTimeout) || attempt.Err() != nil {
		return empty, ErrQueryTimeout
	}
	if err != nil {
		return empty, ErrQueryBackendFailure
	}
	evidence, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.executions.InsertAuditEvent(evidence, actor.ID, targetID, "query.schema.disclosure_catalog.read", "success"); err != nil {
		return empty, ErrQueryBackendFailure
	}
	if q.Table != "" && len(out.Tables) == 0 {
		return empty, ErrQueryObjectNotFound
	}
	boundDisclosureCatalogPage(&out, q.Table, page)
	return out, nil
}

func readMySQLDisclosureCatalog(ctx context.Context, poolCache *TargetPoolCache, dsn, table string, page int, out *model.PersonalTableSchemaResponse) error {
	var (
		db      *sql.DB
		release func()
		err     error
	)
	if poolCache != nil {
		db, release, err = poolCache.AcquireMySQL(dsn)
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
	query := `SELECT DISTINCT BINARY c.TABLE_NAME,LEFT(t.TABLE_COMMENT,1024)` + mysqlPersonalCatalog + `TRUE ORDER BY 1 LIMIT ? OFFSET ?`
	args := []any{out.Database, model.PersonalSchemaTablesPerPage + 1, (page - 1) * model.PersonalSchemaTablesPerPage}
	if table != "" {
		query = "SELECT " + mysqlCatalogTableProjection + mysqlCatalogColumnProjection + mysqlPersonalCatalog + `BINARY c.TABLE_NAME=BINARY ? ORDER BY c.ORDINAL_POSITION LIMIT ?`
		args = []any{out.Database, table, model.PersonalSchemaColumnLimit + 1}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return scanPersonalSchema(rows, table, out)
}

func readPGDisclosureCatalog(ctx context.Context, poolCache *TargetPoolCache, bound BoundTargetAccess, table string, page int, out *model.PersonalTableSchemaResponse) error {
	return withPGSchemaPooled(ctx, poolCache, bound.pgConfig, out.Database, func(ctx context.Context, tx pgx.Tx) error {
		// The governed PostgreSQL binding gate verifies the complete relation
		// shape before it executes a projection.
		const bindable = `pg_catalog.has_table_privilege(c.oid,'SELECT') AND `
		query := `SELECT DISTINCT c.relname::text COLLATE "C",LEFT(COALESCE(pg_catalog.obj_description(c.oid,'pg_class'),''),1024)` + pgPersonalCatalog + bindable + `TRUE ORDER BY 1 LIMIT $2 OFFSET $3`
		args := []any{out.Schema, model.PersonalSchemaTablesPerPage + 1, (page - 1) * model.PersonalSchemaTablesPerPage}
		if table != "" {
			query = "SELECT " + pgCatalogTableProjection + pgCatalogColumnProjection + pgPersonalCatalog + bindable + `c.relname::text COLLATE "C"=$2 ORDER BY a.attnum LIMIT $3`
			args = []any{out.Schema, table, model.PersonalSchemaColumnLimit + 1}
		}
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		return scanPersonalSchema(rows, table, out)
	})
}

func boundDisclosureCatalogPage(out *model.PersonalTableSchemaResponse, table string, page int) {
	if table != "" {
		columns := out.Tables[0].Columns
		if len(columns) > model.PersonalSchemaColumnLimit {
			out.Tables[0].Columns = columns[:model.PersonalSchemaColumnLimit]
			out.Truncated = true
		}
		return
	}
	if len(out.Tables) > model.PersonalSchemaTablesPerPage {
		out.Tables = out.Tables[:model.PersonalSchemaTablesPerPage]
		out.Truncated = true
		if page < model.PersonalSchemaMaxPage {
			next := page + 1
			out.NextPage = &next
		}
	}
}
