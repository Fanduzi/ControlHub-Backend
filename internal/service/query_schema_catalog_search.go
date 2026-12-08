package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const (
	catalogTargetLimit     = 20
	catalogConnectionLimit = 24
	catalogRowLimit        = 100
	catalogBudget          = 8 * time.Second
	catalogConnectionTime  = 1500 * time.Millisecond
	auditSchemaCatalog     = "query.schema.catalog.searched"
)

// SearchCatalog searches schema identifiers via the same credentials used by
// target-local schema browsing. The target read model keeps PostgreSQL
// connection discovery behind the normal assembly gate.
func (s *QuerySchemaService) SearchCatalog(ctx context.Context, actorID uint64, targets *QueryTargetService, environmentID uint64, term string) (model.SchemaCatalogSearchResponse, error) {
	term = strings.TrimSpace(term)
	if !utf8.ValidString(term) || len(term) == 0 || utf8.RuneCountInString(term) > 128 || strings.ContainsRune(term, 0) {
		return model.SchemaCatalogSearchResponse{}, ErrSchemaValidationFailed
	}

	requestCtx, finish := context.WithTimeout(ctx, catalogBudget+time.Second)
	defer finish()
	searchCtx, cancel := context.WithTimeout(requestCtx, catalogBudget)
	defer cancel()
	list, total, err := targets.repo.ListQueryTargets(searchCtx, model.QueryTargetListQuery{
		NonProductionCatalog: true, EnvironmentID: environmentID, Page: 1, PageSize: catalogTargetLimit,
	})
	if err != nil {
		return model.SchemaCatalogSearchResponse{}, s.mapInspectorError(err)
	}
	out := model.SchemaCatalogSearchResponse{Items: []model.SchemaCatalogMatch{}, Skipped: []model.SchemaCatalogSkip{}, TargetLimit: catalogTargetLimit}
	out.Truncated = total > len(list)
	var connectionsChecked int
	for _, target := range list {
		if searchCtx.Err() != nil || connectionsChecked == catalogConnectionLimit || len(out.Items) == catalogRowLimit {
			out.Truncated = true
			break
		}
		out.TargetsChecked++
		if err := s.searchCatalogTarget(requestCtx, searchCtx, actorID, target, targets.connections, term, &connectionsChecked, &out); err != nil {
			return model.SchemaCatalogSearchResponse{}, err
		}
	}
	return out, nil
}

func (s *QuerySchemaService) searchCatalogTarget(ctx, searchCtx context.Context, actorID uint64, target model.QueryTarget, lister QueryConnectionLister, term string, checked *int, out *model.SchemaCatalogSearchResponse) error {
	failed := false
	skip := func(database, reason string) {
		failed = true
		out.Skipped = append(out.Skipped, model.SchemaCatalogSkip{TargetID: target.ResourceID, DisplayName: target.DisplayName, Database: database, Reason: reason})
	}
	search := func(database string) {
		*checked += 1
		connCtx, cancel := context.WithTimeout(searchCtx, catalogConnectionTime)
		defer cancel()
		rows, err := s.searchCatalogConnection(connCtx, actorID, target.ResourceID, database, term)
		if err != nil {
			switch {
			case errors.Is(err, ErrSchemaNotAllowed):
				skip(database, "credential_unavailable")
			case errors.Is(err, ErrSchemaTimeout), connCtx.Err() != nil:
				skip(database, "timeout")
			default:
				skip(database, "unavailable")
			}
			return
		}
		if remaining := catalogRowLimit - len(out.Items); len(rows) > remaining {
			out.Truncated = true
			rows = rows[:remaining]
		}
		for _, row := range rows {
			row.TargetID = target.ResourceID
			row.DisplayName = target.DisplayName
			row.Engine = target.ConnectionContext.Engine
			row.Environment = target.ConnectionContext.Environment
			row.Readiness = string(model.ReadinessReady)
			out.Items = append(out.Items, row)
		}
	}

	if !isPGEngine(target.ConnectionContext.Engine) {
		search("")
	} else if lister == nil {
		skip("", "credential_unavailable")
	} else {
		connections, err := lister.ListCredentials(searchCtx, target.ResourceID)
		switch {
		case searchCtx.Err() != nil:
			skip("", "timeout")
		case err != nil:
			skip("", "unavailable")
		case len(connections) == 0:
			skip("", "credential_unavailable")
		}
		for _, connection := range connections {
			if *checked == catalogConnectionLimit || len(out.Items) == catalogRowLimit || searchCtx.Err() != nil {
				out.Truncated = true
				break
			}
			if connection.DatabaseName == "" || !connection.Enabled {
				*checked += 1
				skip(connection.DatabaseName, "credential_unavailable")
				continue
			}
			search(connection.DatabaseName)
		}
	}

	result := "success"
	if failed {
		result = "failed"
	}
	if err := s.audit.InsertAuditEvent(ctx, actorID, target.ResourceID, auditSchemaCatalog, result); err != nil {
		return ErrSchemaBackendError
	}
	return nil
}

func (s *QuerySchemaService) searchCatalogConnection(ctx context.Context, actorID, targetID uint64, database, term string) ([]model.SchemaCatalogMatch, error) {
	bound, err := s.access.ResolveMetadata(ctx, actorID, targetID, database)
	if ctx.Err() != nil {
		return nil, ErrSchemaTimeout
	}
	if err != nil || !isNonProductionSQLTarget(bound.Target) {
		return nil, ErrSchemaNotAllowed
	}
	key := cacheKey("catalog-search", targetID, bound.Credential.CredentialRef, database, "", "", term, 1, catalogRowLimit+1, false)
	if cached, ok := s.cache.Get(key); ok {
		return cached.([]model.SchemaCatalogMatch), nil
	}
	var rows []model.SchemaCatalogMatch
	if bound.pgConfig != nil {
		rows, err = searchPGCatalog(ctx, s.poolCache, bound, term)
	} else {
		rows, err = searchMySQLCatalog(ctx, s.poolCache, bound.dsn, term)
	}
	if err == nil {
		s.cache.Set(key, rows)
	}
	return rows, err
}

// The database's catalog limits MySQL and TiDB visibility to columns accessible
// to the reader. SELECT privilege also excludes metadata visible via writes.
const mysqlCatalogSearchSQL = `
SELECT DISTINCT c.TABLE_SCHEMA, c.TABLE_NAME,
  CASE t.TABLE_TYPE WHEN 'VIEW' THEN 'view' ELSE 'table' END,
  CASE WHEN LOCATE(LOWER(?), LOWER(c.TABLE_NAME)) > 0 THEN '' ELSE c.COLUMN_NAME END AS matched_column
FROM information_schema.COLUMNS c
JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
WHERE c.TABLE_SCHEMA NOT IN (?, ?, ?, ?)
  AND t.TABLE_TYPE IN ('BASE TABLE', 'VIEW')
  AND FIND_IN_SET('select', c.PRIVILEGES) > 0
  AND (LOCATE(LOWER(?), LOWER(c.TABLE_NAME)) > 0 OR LOCATE(LOWER(?), LOWER(c.COLUMN_NAME)) > 0)
ORDER BY c.TABLE_SCHEMA, c.TABLE_NAME, matched_column
LIMIT ?`

func searchMySQLCatalog(ctx context.Context, poolCache *TargetPoolCache, dsn, term string) ([]model.SchemaCatalogMatch, error) {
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
		return nil, ErrSchemaBackendError
	}
	defer release()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, ErrSchemaBackendError
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, mysqlCatalogSearchSQL, term, systemDatabases[0], systemDatabases[1], systemDatabases[2], systemDatabases[3], term, term, catalogRowLimit+1)
	if err != nil {
		return nil, ErrSchemaBackendError
	}
	defer rows.Close()
	var matches []model.SchemaCatalogMatch
	for rows.Next() {
		var match model.SchemaCatalogMatch
		if err := rows.Scan(&match.Database, &match.Object, &match.Kind, &match.Column); err != nil {
			return nil, ErrSchemaBackendError
		}
		matches = append(matches, match)
	}
	if rows.Err() != nil {
		return nil, ErrSchemaBackendError
	}
	return matches, nil
}

const pgCatalogSearchSQL = `
SELECT DISTINCT n.nspname, c.relname,
  CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END,
  CASE WHEN strpos(lower(c.relname), lower($1)) > 0 THEN '' ELSE a.attname END AS matched_column
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE n.nspname <> ALL($2::text[]) AND left(n.nspname, 3) <> 'pg_'
  AND c.relkind IN ('r','p','v','m')
  AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
  AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT')
  AND (strpos(lower(c.relname), lower($1)) > 0 OR strpos(lower(a.attname), lower($1)) > 0)
ORDER BY n.nspname, c.relname, matched_column
LIMIT $3`

func searchPGCatalog(ctx context.Context, poolCache *TargetPoolCache, bound BoundTargetAccess, term string) ([]model.SchemaCatalogMatch, error) {
	var matches []model.SchemaCatalogMatch
	err := withPGSchemaPooled(ctx, poolCache, bound.pgConfig, bound.Credential.DatabaseName, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, pgCatalogSearchSQL, term, pgExcludedSchemas(), catalogRowLimit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			match := model.SchemaCatalogMatch{Database: bound.Credential.DatabaseName}
			if err := rows.Scan(&match.Schema, &match.Object, &match.Kind, &match.Column); err != nil {
				return err
			}
			matches = append(matches, match)
		}
		return rows.Err()
	})
	return matches, err
}
