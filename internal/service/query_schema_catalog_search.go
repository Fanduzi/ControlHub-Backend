package service

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

const (
	catalogTargetLimit     = 20
	catalogConnectionLimit = 24
	catalogRowLimit        = 100
	catalogSearchWorkers   = 6
	catalogBudget          = 8 * time.Second
	catalogConnectionTime  = 1500 * time.Millisecond
	auditSchemaCatalog     = "query.schema.catalog.searched"
)

type catalogProbe struct {
	database   string
	rows       []model.SchemaCatalogMatch
	skipReason string
}

type catalogTargetPlan struct {
	target model.QueryTarget
	skips  []model.SchemaCatalogSkip
	probes []catalogProbe
}

type catalogProbeJob struct {
	planIdx  int
	probeIdx int
	targetID uint64
	database string
}

type readyPGDatabaseKey struct {
	targetID uint64
	database string
}

func isCatalogSQLEngine(engine string) bool {
	e := strings.ToLower(strings.TrimSpace(engine))
	return e == "mysql" || e == "tidb" || isPGEngine(e)
}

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
	if len(list) == 0 {
		return out, nil
	}

	eligibleList := make([]model.QueryTarget, 0, len(list))
	eligibleTargets := make(map[uint64]model.QueryTarget, len(list))
	eligibleTargetIDs := make([]uint64, 0, len(list))
	for _, target := range list {
		if !isCatalogSQLEngine(target.ConnectionContext.Engine) || target.IsProductionEnvironment() {
			continue
		}
		if _, exists := eligibleTargets[target.ResourceID]; !exists {
			eligibleTargets[target.ResourceID] = target
			eligibleTargetIDs = append(eligibleTargetIDs, target.ResourceID)
			eligibleList = append(eligibleList, target)
		}
	}
	if len(eligibleList) == 0 {
		return out, nil
	}

	// Pre-fetch PostgreSQL connection metadata in one batched query when supported.
	var (
		batchPGCreds   map[uint64][]model.QueryCredentialMetadata
		batchPGInvalid map[uint64]bool
		batchPGErr     error
		haveBatchPG    bool
	)
	if targets.connections != nil {
		if batchReader, ok := targets.connections.(QueryCredentialBatchReader); ok {
			pgIDs := make([]uint64, 0, len(eligibleList))
			for _, target := range eligibleList {
				if isPGEngine(target.ConnectionContext.Engine) {
					pgIDs = append(pgIDs, target.ResourceID)
				}
			}
			if len(pgIDs) > 0 {
				batchPGCreds, batchPGInvalid, batchPGErr = batchReader.ListCredentialsByResourceIDs(searchCtx, pgIDs)
				haveBatchPG = true
			}
		}
	}

	plans := make([]catalogTargetPlan, 0, len(eligibleList))
	jobs := make([]catalogProbeJob, 0, min(len(eligibleList), catalogConnectionLimit))
	connectionsPlanned := 0

	for _, target := range eligibleList {
		if searchCtx.Err() != nil || connectionsPlanned >= catalogConnectionLimit {
			out.Truncated = true
			break
		}
		plan := catalogTargetPlan{target: target}
		addSkip := func(database, reason string) {
			plan.skips = append(plan.skips, model.SchemaCatalogSkip{
				TargetID:    target.ResourceID,
				DisplayName: target.DisplayName,
				Database:    database,
				Reason:      reason,
			})
		}

		if !isPGEngine(target.ConnectionContext.Engine) {
			connectionsPlanned++
			plan.probes = append(plan.probes, catalogProbe{database: ""})
		} else if targets.connections == nil {
			addSkip("", "credential_unavailable")
		} else {
			var (
				connections []model.QueryCredentialMetadata
				listErr     error
			)
			if haveBatchPG {
				listErr = batchPGErr
				if listErr == nil && batchPGInvalid[target.ResourceID] {
					listErr = model.ErrInvalidCredentialMetadata
				}
				if listErr == nil {
					connections = batchPGCreds[target.ResourceID]
				}
			} else {
				connections, listErr = targets.connections.ListCredentials(searchCtx, target.ResourceID)
			}
			switch {
			case searchCtx.Err() != nil:
				addSkip("", "timeout")
			case listErr != nil:
				addSkip("", "unavailable")
			case len(connections) == 0:
				addSkip("", "credential_unavailable")
			default:
				for _, connection := range connections {
					if connectionsPlanned >= catalogConnectionLimit || searchCtx.Err() != nil {
						out.Truncated = true
						break
					}
					connectionsPlanned++
					if connection.DatabaseName == "" || !connection.Enabled {
						addSkip(connection.DatabaseName, "credential_unavailable")
						continue
					}
					plan.probes = append(plan.probes, catalogProbe{database: connection.DatabaseName})
				}
			}
		}

		planIdx := len(plans)
		for probeIdx, probe := range plan.probes {
			jobs = append(jobs, catalogProbeJob{
				planIdx:  planIdx,
				probeIdx: probeIdx,
				targetID: target.ResourceID,
				database: probe.database,
			})
		}
		plans = append(plans, plan)
	}

	if len(jobs) > 0 {
		workerCount := min(catalogSearchWorkers, len(jobs))
		jobCh := make(chan catalogProbeJob, len(jobs))
		for _, job := range jobs {
			jobCh <- job
		}
		close(jobCh)

		var wg sync.WaitGroup
		wg.Add(workerCount)
		for range workerCount {
			go func() {
				defer wg.Done()
				for job := range jobCh {
					connCtx, connCancel := context.WithTimeout(searchCtx, catalogConnectionTime)
					rows, probeErr := s.searchCatalogConnection(connCtx, actorID, job.targetID, job.database, term)
					timedOut := connCtx.Err() != nil
					connCancel()
					slot := &plans[job.planIdx].probes[job.probeIdx]
					if probeErr != nil {
						switch {
						case errors.Is(probeErr, ErrSchemaNotAllowed):
							slot.skipReason = "credential_unavailable"
						case errors.Is(probeErr, ErrSchemaTimeout), timedOut:
							slot.skipReason = "timeout"
						default:
							slot.skipReason = "unavailable"
						}
					} else {
						slot.rows = rows
					}
				}
			}()
		}
		wg.Wait()
	}

	readyNonPGTargets := make(map[uint64]bool, len(plans))
	readyPGDatabases := make(map[readyPGDatabaseKey]bool)
	for _, plan := range plans {
		out.TargetsChecked++
		failed := len(plan.skips) > 0
		out.Skipped = append(out.Skipped, plan.skips...)
		for _, probe := range plan.probes {
			if probe.skipReason != "" {
				failed = true
				out.Skipped = append(out.Skipped, model.SchemaCatalogSkip{
					TargetID:    plan.target.ResourceID,
					DisplayName: plan.target.DisplayName,
					Database:    probe.database,
					Reason:      probe.skipReason,
				})
				continue
			}
			if isPGEngine(plan.target.ConnectionContext.Engine) {
				readyPGDatabases[readyPGDatabaseKey{
					targetID: plan.target.ResourceID,
					database: probe.database,
				}] = true
			} else {
				readyNonPGTargets[plan.target.ResourceID] = true
			}
			if len(probe.rows) == 0 {
				continue
			}
			remaining := catalogRowLimit - len(out.Items)
			if remaining <= 0 {
				out.Truncated = true
				continue
			}
			rows := probe.rows
			if len(rows) > remaining {
				out.Truncated = true
				rows = rows[:remaining]
			}
			for _, row := range rows {
				row.TargetID = plan.target.ResourceID
				row.DisplayName = plan.target.DisplayName
				row.Engine = plan.target.ConnectionContext.Engine
				row.Environment = plan.target.ConnectionContext.Environment
				row.Readiness = string(model.ReadinessReady)
				out.Items = append(out.Items, row)
			}
		}

		result := "success"
		if failed {
			result = "failed"
		}
		if err := s.audit.InsertAuditEvent(requestCtx, actorID, plan.target.ResourceID, auditSchemaCatalog, result); err != nil {
			return model.SchemaCatalogSearchResponse{}, ErrSchemaBackendError
		}
	}
	if err := s.enrichAndMergeCatalogNotes(requestCtx, actorID, environmentID, term, eligibleTargets, eligibleTargetIDs, readyNonPGTargets, readyPGDatabases, &out); err != nil {
		return model.SchemaCatalogSearchResponse{}, ErrSchemaBackendError
	}
	return out, nil
}

func (s *QuerySchemaService) enrichAndMergeCatalogNotes(
	ctx context.Context,
	actorID uint64,
	environmentID uint64,
	term string,
	eligibleTargets map[uint64]model.QueryTarget,
	eligibleTargetIDs []uint64,
	readyNonPGTargets map[uint64]bool,
	readyPGDatabases map[readyPGDatabaseKey]bool,
	out *model.SchemaCatalogSearchResponse,
) error {
	if s == nil || s.dataDict == nil || len(eligibleTargetIDs) == 0 {
		return nil
	}

	favKeys, err := s.dataDict.ListFavoriteTableKeysForUser(ctx, actorID)
	if err != nil {
		return err
	}

	targetIDSet := make(map[uint64]struct{}, len(out.Items))
	targetIDs := make([]uint64, 0, len(out.Items))
	for _, it := range out.Items {
		if _, seen := targetIDSet[it.TargetID]; !seen {
			targetIDSet[it.TargetID] = struct{}{}
			targetIDs = append(targetIDs, it.TargetID)
		}
	}

	noteByKey := make(map[model.CatalogObjectKey]model.SchemaCatalogNote)
	if len(targetIDs) > 0 {
		targetNotes, err := s.dataDict.ListNotesForTargets(ctx, targetIDs)
		if err != nil {
			return err
		}
		for _, n := range targetNotes {
			noteByKey[model.CatalogObjectKey{
				ResourceID: n.ResourceID,
				Database:   n.Database,
				Schema:     n.Schema,
				Table:      n.Table,
				Column:     n.Column,
			}] = n
		}
	}

	itemIdxByKey := make(map[model.CatalogObjectKey]int, len(out.Items))
	for i := range out.Items {
		it := &out.Items[i]
		objKey := model.CatalogObjectKey{
			ResourceID: it.TargetID,
			Database:   it.Database,
			Schema:     it.Schema,
			Table:      it.Object,
			Column:     it.Column,
		}
		itemIdxByKey[objKey] = i
		if n, ok := noteByKey[objKey]; ok {
			it.BusinessNote = n.BusinessNote
			if len(n.Tags) > 0 {
				it.Tags = append([]string(nil), n.Tags...)
			}
		}
		if favKeys[model.TableIdentityKey{
			ResourceID: it.TargetID,
			Database:   it.Database,
			Schema:     it.Schema,
			Table:      it.Object,
		}] {
			it.IsFavorite = true
		}
	}

	matchedNotes, err := s.dataDict.SearchScopedNotes(ctx, environmentID, eligibleTargetIDs, term, catalogRowLimit+1)
	if err != nil {
		return err
	}
	for _, n := range matchedNotes {
		target, eligible := eligibleTargets[n.ResourceID]
		if !eligible {
			continue
		}
		engine := strings.ToLower(strings.TrimSpace(target.ConnectionContext.Engine))
		if engine == "" {
			engine = strings.ToLower(strings.TrimSpace(n.Engine))
		}
		if !isCatalogSQLEngine(engine) {
			continue
		}
		objKey := model.CatalogObjectKey{
			ResourceID: n.ResourceID,
			Database:   n.Database,
			Schema:     n.Schema,
			Table:      n.Table,
			Column:     n.Column,
		}
		if idx, exists := itemIdxByKey[objKey]; exists {
			if out.Items[idx].BusinessNote == "" {
				out.Items[idx].BusinessNote = n.BusinessNote
			}
			if len(out.Items[idx].Tags) == 0 && len(n.Tags) > 0 {
				out.Items[idx].Tags = append([]string(nil), n.Tags...)
			}
			continue
		}
		if len(out.Items) >= catalogRowLimit {
			out.Truncated = true
			break
		}
		readiness := "metadata_only"
		if isPGEngine(engine) {
			if readyPGDatabases[readyPGDatabaseKey{targetID: n.ResourceID, database: n.Database}] {
				readiness = string(model.ReadinessReady)
			}
		} else if readyNonPGTargets[n.ResourceID] {
			readiness = string(model.ReadinessReady)
		}
		var tagsCopy []string
		if len(n.Tags) > 0 {
			tagsCopy = append([]string(nil), n.Tags...)
		}
		displayName := target.DisplayName
		if displayName == "" {
			displayName = n.ResourceDisplayName
		}
		environment := target.ConnectionContext.Environment
		if environment == "" {
			environment = n.Environment
		}
		itemIdxByKey[objKey] = len(out.Items)
		out.Items = append(out.Items, model.SchemaCatalogMatch{
			TargetID:     n.ResourceID,
			DisplayName:  displayName,
			Engine:       engine,
			Environment:  environment,
			Readiness:    readiness,
			Database:     n.Database,
			Schema:       n.Schema,
			Object:       n.Table,
			Kind:         "table",
			Column:       n.Column,
			BusinessNote: n.BusinessNote,
			Tags:         tagsCopy,
			IsFavorite: favKeys[model.TableIdentityKey{
				ResourceID: n.ResourceID,
				Database:   n.Database,
				Schema:     n.Schema,
				Table:      n.Table,
			}],
		})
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
	if s.cache != nil {
		if cached, ok := s.cache.Get(key); ok {
			return cached.([]model.SchemaCatalogMatch), nil
		}
	}
	var rows []model.SchemaCatalogMatch
	if bound.pgConfig != nil {
		rows, err = searchPGCatalog(ctx, s.poolCache, bound, term)
	} else {
		rows, err = searchMySQLCatalog(ctx, s.poolCache, bound.dsn, term)
	}
	if err == nil && s.cache != nil {
		s.cache.Set(key, rows)
	}
	return rows, err
}

// The database's catalog limits MySQL and TiDB visibility to columns accessible
// to the reader. SELECT privilege also excludes metadata visible via writes.
// Table-level matches (table name or table comment, matched_column = ”) and
// column-level matches (column name or column comment when table name does not
// itself match) are emitted as disjoint UNION ALL branches so a matching table
// comment never erases matching column rows on the same table.
const mysqlCatalogSearchSQL = `
SELECT matched_schema, matched_table, matched_kind, matched_column, matched_comment
FROM (
  SELECT DISTINCT
    c.TABLE_SCHEMA AS matched_schema,
    c.TABLE_NAME AS matched_table,
    CASE t.TABLE_TYPE WHEN 'VIEW' THEN 'view' ELSE 'table' END AS matched_kind,
    '' AS matched_column,
    COALESCE(t.TABLE_COMMENT, '') AS matched_comment
  FROM information_schema.COLUMNS c
  JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
  WHERE c.TABLE_SCHEMA NOT IN (?, ?, ?, ?)
    AND t.TABLE_TYPE IN ('BASE TABLE', 'VIEW')
    AND FIND_IN_SET('select', c.PRIVILEGES) > 0
    AND (
      LOCATE(LOWER(?), LOWER(c.TABLE_NAME)) > 0
      OR LOCATE(LOWER(?), LOWER(COALESCE(t.TABLE_COMMENT, ''))) > 0
    )
  UNION ALL
  SELECT
    c.TABLE_SCHEMA AS matched_schema,
    c.TABLE_NAME AS matched_table,
    CASE t.TABLE_TYPE WHEN 'VIEW' THEN 'view' ELSE 'table' END AS matched_kind,
    c.COLUMN_NAME AS matched_column,
    COALESCE(c.COLUMN_COMMENT, '') AS matched_comment
  FROM information_schema.COLUMNS c
  JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
  WHERE c.TABLE_SCHEMA NOT IN (?, ?, ?, ?)
    AND t.TABLE_TYPE IN ('BASE TABLE', 'VIEW')
    AND FIND_IN_SET('select', c.PRIVILEGES) > 0
    AND LOCATE(LOWER(?), LOWER(c.TABLE_NAME)) = 0
    AND (
      LOCATE(LOWER(?), LOWER(c.COLUMN_NAME)) > 0
      OR LOCATE(LOWER(?), LOWER(COALESCE(c.COLUMN_COMMENT, ''))) > 0
    )
) AS catalog_hits
ORDER BY matched_schema, matched_table, matched_column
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
	tx, err := beginMySQLReadOnlyTx(ctx, db)
	if err != nil {
		return nil, ErrSchemaBackendError
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, mysqlCatalogSearchSQL,
		systemDatabases[0], systemDatabases[1], systemDatabases[2], systemDatabases[3],
		term, term,
		systemDatabases[0], systemDatabases[1], systemDatabases[2], systemDatabases[3],
		term, term, term,
		catalogRowLimit+1,
	)
	if err != nil {
		return nil, ErrSchemaBackendError
	}
	defer rows.Close()
	var matches []model.SchemaCatalogMatch
	for rows.Next() {
		var match model.SchemaCatalogMatch
		if err := rows.Scan(&match.Database, &match.Object, &match.Kind, &match.Column, &match.Comment); err != nil {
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
SELECT matched_schema, matched_table, matched_kind, matched_column, matched_comment
FROM (
  SELECT DISTINCT
    n.nspname AS matched_schema,
    c.relname AS matched_table,
    CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END AS matched_kind,
    ''::text AS matched_column,
    coalesce(pg_catalog.obj_description(c.oid, 'pg_class'), '') AS matched_comment
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
  WHERE n.nspname <> ALL($2::text[]) AND left(n.nspname, 3) <> 'pg_'
    AND c.relkind IN ('r','p','v','m')
    AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
    AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT')
    AND (
      strpos(lower(c.relname), lower($1)) > 0
      OR strpos(lower(coalesce(pg_catalog.obj_description(c.oid, 'pg_class'), '')), lower($1)) > 0
    )
  UNION ALL
  SELECT
    n.nspname AS matched_schema,
    c.relname AS matched_table,
    CASE WHEN c.relkind IN ('v','m') THEN 'view' ELSE 'table' END AS matched_kind,
    a.attname::text AS matched_column,
    coalesce(pg_catalog.col_description(c.oid, a.attnum), '') AS matched_comment
  FROM pg_catalog.pg_class c
  JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
  WHERE n.nspname <> ALL($2::text[]) AND left(n.nspname, 3) <> 'pg_'
    AND c.relkind IN ('r','p','v','m')
    AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
    AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT')
    AND strpos(lower(c.relname), lower($1)) = 0
    AND (
      strpos(lower(a.attname), lower($1)) > 0
      OR strpos(lower(coalesce(pg_catalog.col_description(c.oid, a.attnum), '')), lower($1)) > 0
    )
) AS catalog_hits
ORDER BY matched_schema, matched_table, matched_column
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
			if err := rows.Scan(&match.Schema, &match.Object, &match.Kind, &match.Column, &match.Comment); err != nil {
				return err
			}
			matches = append(matches, match)
		}
		return rows.Err()
	})
	return matches, err
}
