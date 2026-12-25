package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqllint"
)

const (
	lifecycleSchemaHistoryFetchLimit = 201
	lifecycleGovernanceScanMaxRows   = 1000
)

// ListTableCandidateDatabases returns up to 10 distinct non-empty database_name
// values persisted for (resourceID, targetGeneration, tableName) across size and
// canonical schema snapshots, ordered ascending.
func (r *DBDiagnosticsRepository) ListTableCandidateDatabases(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	tableName string,
) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT database_name
		FROM (
			SELECT DISTINCT database_name
			FROM db_table_size_snapshots
			WHERE resource_id = ?
			  AND target_generation = ?
			  AND table_name = ?
			  AND database_name <> ''
			UNION
			SELECT DISTINCT database_name
			FROM db_table_schema_snapshots
			WHERE resource_id = ?
			  AND target_generation = ?
			  AND table_name = ?
			  AND database_name <> ''
		) d
		ORDER BY database_name ASC
		LIMIT 10
	`, resourceID, targetGeneration, tableName, resourceID, targetGeneration, tableName)
	if err != nil {
		return nil, fmt.Errorf("list table candidate databases: %w", err)
	}
	defer rows.Close()

	out := make([]string, 0, 2)
	for rows.Next() {
		var dbName string
		if scanErr := rows.Scan(&dbName); scanErr != nil {
			return nil, fmt.Errorf("scan table candidate database: %w", scanErr)
		}
		if trimmed := strings.TrimSpace(dbName); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out, rows.Err()
}

// ListTableSizeSnapshots returns chronological table size snapshots for one table
// inside (resourceID, targetGeneration) since the requested cutoff.
func (r *DBDiagnosticsRepository) ListTableSizeSnapshots(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableSizeSnapshotRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 300
	}
	query := `
		SELECT id, resource_id, target_generation, engine, captured_at,
		       database_name, table_name, data_bytes, index_bytes,
		       free_or_dead_bytes, estimated_rows, bloat_ratio_pct
		FROM db_table_size_snapshots
		WHERE resource_id = ?
		  AND target_generation = ?
		  AND table_name = ?
		  AND captured_at >= ?
	`
	args := []any{resourceID, targetGeneration, tableName, since.UTC().Truncate(time.Microsecond)}
	if strings.TrimSpace(databaseName) != "" {
		query += ` AND database_name = ?`
		args = append(args, databaseName)
	}
	query += ` ORDER BY captured_at DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list table size snapshots: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableSizeSnapshotRow, 0)
	for rows.Next() {
		var (
			row   model.DBTableSizeSnapshotRow
			freeB sql.Null[uint64]
			bloat sql.NullFloat64
		)
		if scanErr := rows.Scan(
			&row.ID, &row.ResourceID, &row.TargetGeneration, &row.Engine, &row.CapturedAt,
			&row.DatabaseName, &row.TableName, &row.DataBytes, &row.IndexBytes,
			&freeB, &row.EstimatedRows, &bloat,
		); scanErr != nil {
			return nil, fmt.Errorf("scan table size snapshot: %w", scanErr)
		}
		row.CapturedAt = row.CapturedAt.UTC()
		if freeB.Valid {
			v := freeB.V
			row.FreeOrDeadBytes = &v
		}
		if bloat.Valid {
			v := model.RoundTwoDecimals(bloat.Float64)
			row.BloatRatioPct = &v
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListTableSchemaSnapshots fetches the newest bounded window of canonical DDL
// versions (up to 200 newest versions + 1 predecessor row for the oldest
// returned diff) ordered newest-first in SQL, then reverses to chronological ASC.
func (r *DBDiagnosticsRepository) ListTableSchemaSnapshots(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	databaseName, tableName string,
) ([]model.DBTableSchemaSnapshotRow, error) {
	query := `
		SELECT id, resource_id, target_generation, engine, database_name, table_name,
		       version_number, canonical_ddl_sha256, canonical_ddl, captured_at
		FROM db_table_schema_snapshots
		WHERE resource_id = ?
		  AND target_generation = ?
		  AND table_name = ?
	`
	args := []any{resourceID, targetGeneration, tableName}
	if strings.TrimSpace(databaseName) != "" {
		query += ` AND database_name = ?`
		args = append(args, databaseName)
	}
	query += ` ORDER BY version_number DESC, id DESC LIMIT ?`
	args = append(args, lifecycleSchemaHistoryFetchLimit)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list table schema snapshots: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableSchemaSnapshotRow, 0)
	for rows.Next() {
		var row model.DBTableSchemaSnapshotRow
		if scanErr := rows.Scan(
			&row.ID, &row.ResourceID, &row.TargetGeneration, &row.Engine,
			&row.DatabaseName, &row.TableName, &row.VersionNumber,
			&row.CanonicalDDLSHA256, &row.CanonicalDDL, &row.CapturedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan table schema snapshot: %w", scanErr)
		}
		row.CapturedAt = row.CapturedAt.UTC()
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListScopedTableGovernanceEvents gathers strictly AccessScope-filtered SQL
// change requests, progressive SQL rollouts, managed SQL/maintenance executions,
// and column disclosure policy audit events referencing (resourceID, databaseName, tableName).
// Table matching uses AST/structured SQL relation extraction (never free-text
// titles/descriptions or string literals) and emits zero free-text PII.
func (r *DBDiagnosticsRepository) ListScopedTableGovernanceEvents(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limitPerKind int,
) ([]model.DBTableLifecycleEvent, error) {
	if limitPerKind <= 0 || limitPerKind > 100 {
		limitPerKind = 50
	}
	sinceUTC := since.UTC().Truncate(time.Microsecond)
	events := make([]model.DBTableLifecycleEvent, 0, 32)

	// 1. Linked SQL Change Requests (strictly scoped via denormalizedScopePredicate).
	sqlChanges, err := r.listScopedTableSQLChanges(ctx, resourceID, databaseName, tableName, sinceUTC, limitPerKind)
	if err != nil {
		return nil, err
	}
	events = append(events, sqlChanges...)

	// 2. Linked Progressive SQL Rollouts (strictly scoped via AccessScope on target resource & team).
	rollouts, err := r.listScopedTableSQLRollouts(ctx, resourceID, databaseName, tableName, sinceUTC, limitPerKind)
	if err != nil {
		return nil, err
	}
	events = append(events, rollouts...)

	// 3. Linked Managed SQL / Maintenance Executions (strictly scoped via change_requests scope).
	execs, err := r.listScopedTableSQLExecutions(ctx, resourceID, databaseName, tableName, sinceUTC, limitPerKind)
	if err != nil {
		return nil, err
	}
	events = append(events, execs...)

	// 4. Sensitive Column / Disclosure Policy Audit History (zero PII plaintext).
	discEvents, err := r.listScopedTableDisclosureAudits(ctx, resourceID, databaseName, tableName, sinceUTC, limitPerKind)
	if err != nil {
		return nil, err
	}
	events = append(events, discEvents...)

	return events, nil
}

func governanceScanLimit(limit int) int {
	scan := limit * 10
	if scan < 200 {
		scan = 200
	}
	if scan > lifecycleGovernanceScanMaxRows {
		scan = lifecycleGovernanceScanMaxRows
	}
	return scan
}

func escapeSQLLikeLiteral(s string) string {
	r := strings.NewReplacer("|", "||", "%", "|%", "_", "|_")
	return r.Replace(strings.ToLower(strings.TrimSpace(s)))
}

func (r *DBDiagnosticsRepository) listScopedTableSQLChanges(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableLifecycleEvent, error) {
	query := `
		SELECT c.id, c.change_key, c.change_type, c.risk_level, c.status,
		       c.created_at, c.requester_user_id,
		       COALESCE(u.display_name, ''),
		       p.engine, COALESCE(p.database_name, ''), COALESCE(p.schema_name, ''), COALESCE(p.sql_text, '')
		FROM change_requests c
		INNER JOIN (
			SELECT change_request_id, engine, database_name, schema_name, sql_text,
			       ROW_NUMBER() OVER (PARTITION BY change_request_id ORDER BY id DESC) AS rn
			FROM change_sql_prechecks
		) p ON p.change_request_id = c.id AND p.rn = 1
		LEFT JOIN users u ON u.id = c.requester_user_id
		WHERE c.resource_id = ?
		  AND c.created_at >= ?
		  AND LOWER(p.sql_text) LIKE ? ESCAPE '|'
	`
	args := []any{resourceID, since, "%" + escapeSQLLikeLiteral(tableName) + "%"}
	if db := strings.TrimSpace(databaseName); db != "" {
		query += ` AND (LOWER(p.database_name) = LOWER(?) OR LOWER(p.schema_name) = LOWER(?) OR LOWER(p.sql_text) LIKE ? ESCAPE '|')`
		args = append(args, db, db, "%"+escapeSQLLikeLiteral(db)+"%")
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY c.created_at DESC, c.id DESC LIMIT ?"
	args = append(args, governanceScanLimit(limit))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql changes: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id, requesterID                                             uint64
			key, changeType, risk, status, actor, pEng, pDB, pSch, sqlT string
			createdAt                                                   time.Time
		)
		if scanErr := rows.Scan(&id, &key, &changeType, &risk, &status, &createdAt, &requesterID, &actor, &pEng, &pDB, &pSch, &sqlT); scanErr != nil {
			return nil, fmt.Errorf("scan table sql change: %w", scanErr)
		}
		if !sqlReferencesTable(pEng, sqlT, pDB, pSch, databaseName, tableName) {
			continue
		}
		href := fmt.Sprintf("/changes/%d", id)
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("sql_change:%d", id),
			EventType:  model.DBLifecycleEventSQLChange,
			OccurredAt: createdAt.UTC(),
			Title:      fmt.Sprintf("%s · %s (%s)", key, changeType, status),
			Status:     status,
			ActorLabel: sanitizeLifecycleActorLabel(actor, requesterID, 0),
			Summary:    fmt.Sprintf("Governed %s change (%s risk, status %s).", changeType, risk, status),
			Href:       &href,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (r *DBDiagnosticsRepository) listScopedTableSQLRollouts(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableLifecycleEvent, error) {
	query := `
		SELECT sr.id, sr.run_key, sr.change_type, sr.status, sr.created_at,
		       sr.created_by_user_id,
		       COALESCE(u.display_name, ''),
		       COALESCE(ec.engine, ''),
		       t.database_name, t.schema_name, t.stage_ordinal, t.execution_mode,
		       sr.sql_text
		FROM sql_rollout_run_targets t
		JOIN sql_rollout_runs sr ON sr.id = t.rollout_run_id
		JOIN change_requests c ON c.id = t.change_request_id
		LEFT JOIN db_execution_credentials ec ON ec.id = t.exec_credential_id
		LEFT JOIN users u ON u.id = sr.created_by_user_id
		WHERE t.target_resource_id = ?
		  AND sr.created_at >= ?
		  AND LOWER(sr.sql_text) LIKE ? ESCAPE '|'
	`
	args := []any{resourceID, since, "%" + escapeSQLLikeLiteral(tableName) + "%"}
	if db := strings.TrimSpace(databaseName); db != "" {
		query += ` AND (LOWER(t.database_name) = LOWER(?) OR LOWER(t.schema_name) = LOWER(?) OR LOWER(sr.sql_text) LIKE ? ESCAPE '|')`
		args = append(args, db, db, "%"+escapeSQLLikeLiteral(db)+"%")
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY sr.created_at DESC, sr.id DESC LIMIT ?"
	args = append(args, governanceScanLimit(limit))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql rollouts: %w", err)
	}
	defer rows.Close()

	seenRun := make(map[uint64]struct{})
	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id, createdByID                                               uint64
			stageOrd                                                      uint32
			runKey, changeType, status, actor, eng, dbN, schN, mode, sqlT string
			createdAt                                                     time.Time
		)
		if scanErr := rows.Scan(&id, &runKey, &changeType, &status, &createdAt, &createdByID, &actor, &eng, &dbN, &schN, &stageOrd, &mode, &sqlT); scanErr != nil {
			return nil, fmt.Errorf("scan table sql rollout: %w", scanErr)
		}
		if _, dup := seenRun[id]; dup {
			continue
		}
		if strings.TrimSpace(eng) == "" {
			if mode == "pg_safe_ddl" {
				eng = model.DBDiagEnginePostgreSQL
			} else {
				eng = model.DBDiagEngineMySQL
			}
		}
		if !sqlReferencesTable(eng, sqlT, dbN, schN, databaseName, tableName) {
			continue
		}
		seenRun[id] = struct{}{}
		href := fmt.Sprintf("/changes/rollouts/%d", id)
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("sql_rollout:%d", id),
			EventType:  model.DBLifecycleEventSQLRollout,
			OccurredAt: createdAt.UTC(),
			Title:      fmt.Sprintf("%s · %s (%s)", runKey, changeType, status),
			Status:     status,
			ActorLabel: sanitizeLifecycleActorLabel(actor, createdByID, 0),
			Summary:    fmt.Sprintf("Progressive %s rollout (stage %d, mode %s, status %s).", changeType, stageOrd, mode, status),
			Href:       &href,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

func (r *DBDiagnosticsRepository) listScopedTableSQLExecutions(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableLifecycleEvent, error) {
	tblLike := "%" + escapeSQLLikeLiteral(tableName) + "%"
	query := `
		SELECT e.id, e.execution_key, e.change_request_id, e.engine, e.execution_mode, e.status,
		       e.rows_affected, COALESCE(e.finished_at, e.started_at, e.created_at),
		       e.initiated_by_user_id,
		       COALESCE(u.display_name, ''),
		       COALESCE(p.engine, ''), COALESCE(p.database_name, ''), COALESCE(p.schema_name, ''), COALESCE(p.sql_text, ''),
		       COALESCE(pl.database_name, ''), COALESCE(pl.schema_name, ''),
		       pl.rendered_steps_json, pl.bounds_json
		FROM change_sql_executions e
		JOIN change_requests c ON c.id = e.change_request_id
		INNER JOIN change_sql_prechecks p ON p.id = e.precheck_id
		LEFT JOIN change_sql_execution_plans pl ON pl.id = e.plan_id
		LEFT JOIN users u ON u.id = e.initiated_by_user_id
		WHERE e.target_resource_id = ?
		  AND e.created_at >= ?
		  AND (
		      LOWER(p.sql_text) LIKE ? ESCAPE '|'
		      OR LOWER(CAST(pl.rendered_steps_json AS CHAR)) LIKE ? ESCAPE '|'
		      OR LOWER(CAST(pl.bounds_json AS CHAR)) LIKE ? ESCAPE '|'
		  )
	`
	args := []any{resourceID, since, tblLike, tblLike, tblLike}
	if db := strings.TrimSpace(databaseName); db != "" {
		dbLike := "%" + escapeSQLLikeLiteral(db) + "%"
		query += ` AND (LOWER(p.database_name) = LOWER(?) OR LOWER(p.schema_name) = LOWER(?) OR LOWER(p.sql_text) LIKE ? ESCAPE '|' OR LOWER(pl.database_name) = LOWER(?) OR LOWER(pl.schema_name) = LOWER(?) OR LOWER(CAST(pl.rendered_steps_json AS CHAR)) LIKE ? ESCAPE '|' OR LOWER(CAST(pl.bounds_json AS CHAR)) LIKE ? ESCAPE '|')`
		args = append(args, db, db, dbLike, db, db, dbLike, dbLike)
	}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY e.created_at DESC, e.id DESC LIMIT ?"
	args = append(args, governanceScanLimit(limit))

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql executions: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id, changeID, rowsAff, initiatorID                                        uint64
			execKey, execEng, mode, status, actor, pEng, pDB, pSch, sqlT, plDB, plSch string
			stepsRaw, boundsRaw                                                       []byte
			occurredAt                                                                time.Time
		)
		if scanErr := rows.Scan(
			&id, &execKey, &changeID, &execEng, &mode, &status, &rowsAff, &occurredAt, &initiatorID, &actor,
			&pEng, &pDB, &pSch, &sqlT, &plDB, &plSch, &stepsRaw, &boundsRaw,
		); scanErr != nil {
			return nil, fmt.Errorf("scan table sql execution: %w", scanErr)
		}
		eng := strings.TrimSpace(execEng)
		if eng == "" {
			eng = pEng
		}
		matched := sqlReferencesTable(eng, sqlT, pDB, pSch, databaseName, tableName) ||
			executionPlanMatchesTable(eng, plDB, plSch, stepsRaw, boundsRaw, databaseName, tableName)
		if !matched {
			continue
		}
		href := fmt.Sprintf("/changes/%d", changeID)
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("maintenance_execution:%d", id),
			EventType:  model.DBLifecycleEventMaintenanceExecution,
			OccurredAt: occurredAt.UTC(),
			Title:      fmt.Sprintf("%s (%s)", execKey, mode),
			Status:     status,
			ActorLabel: sanitizeLifecycleActorLabel(actor, initiatorID, 0),
			Summary:    fmt.Sprintf("Managed SQL/maintenance execution finished with status %s (%d rows affected).", status, rowsAff),
			Href:       &href,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// executionPlanMatchesTable checks structured plan rendered_steps_json and
// bounds_json (including throttled_archive archiveOptions.tableName and
// ghost_orphan_cleanup ghostOrphanCleanupOptions.tables[].baseTableName) so
// governed archive and gh-ost orphan cleanup executions always appear on the
// base table's lifecycle timeline.
func executionPlanMatchesTable(
	engine, planDB, planSchema string,
	stepsRaw, boundsRaw []byte,
	filterDB, tableName string,
) bool {
	tbl := strings.TrimSpace(tableName)
	if tbl == "" {
		return false
	}
	isPG := strings.EqualFold(strings.TrimSpace(engine), model.DBDiagEnginePostgreSQL)
	fDB := strings.TrimSpace(filterDB)
	if isPG {
		if dot := strings.LastIndexByte(fDB, '.'); dot > 0 && dot < len(fDB)-1 {
			fDB = strings.TrimSpace(fDB[dot+1:])
		}
	}
	identEq := func(a, b string) bool {
		if isPG {
			return a == b
		}
		return strings.EqualFold(a, b)
	}
	dbOK := func(rowDB, rowSch string) bool {
		if fDB == "" {
			return true
		}
		return matchesKnownDatabaseContext(isPG, fDB, rowDB, rowSch)
	}

	if len(stepsRaw) > 0 && string(stepsRaw) != "null" {
		var steps []model.SQLExecPlanStep
		if json.Unmarshal(stepsRaw, &steps) == nil {
			for _, st := range steps {
				sDB := strings.TrimSpace(st.DatabaseName)
				if sDB == "" {
					sDB = planDB
				}
				sSch := strings.TrimSpace(st.SchemaName)
				if sSch == "" {
					sSch = planSchema
				}
				if !dbOK(sDB, sSch) {
					continue
				}
				if identEq(strings.TrimSpace(st.TableName), tbl) ||
					identEq(strings.TrimSpace(st.BaseTableName), tbl) ||
					identEq(strings.TrimSpace(st.ObjectName), tbl) {
					return true
				}
			}
		}
	}

	if len(boundsRaw) > 0 && string(boundsRaw) != "null" {
		var bounds model.SQLExecPlanBounds
		if json.Unmarshal(boundsRaw, &bounds) == nil {
			if bounds.ArchiveOptions != nil {
				if dbOK(planDB, planSchema) && identEq(strings.TrimSpace(bounds.ArchiveOptions.TableName), tbl) {
					return true
				}
			}
			if bounds.GhostOrphanCleanupOptions != nil {
				for _, t := range bounds.GhostOrphanCleanupOptions.Tables {
					tDB := strings.TrimSpace(t.DatabaseName)
					if tDB == "" {
						tDB = planDB
					}
					if !dbOK(tDB, "") {
						continue
					}
					if identEq(strings.TrimSpace(t.BaseTableName), tbl) || identEq(strings.TrimSpace(t.TableName), tbl) {
						return true
					}
				}
			}
		}
	}
	return false
}

func (r *DBDiagnosticsRepository) listScopedTableDisclosureAudits(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableLifecycleEvent, error) {
	query := `
		SELECT a.id, a.event_type, a.result, a.created_at, a.changes,
		       a.actor_user_id, a.actor_machine_principal_id,
		       COALESCE(u.display_name, '')
		FROM audit_events a
		LEFT JOIN users u ON u.id = a.actor_user_id
		WHERE a.target_resource_id = ?
		  AND (a.event_type LIKE 'query.disclosure_policy.%' OR a.event_type LIKE 'query_result_disclosure_policy.%')
		  AND a.created_at >= ?
		  AND LOWER(CAST(a.changes AS CHAR)) LIKE ? ESCAPE '|'
		ORDER BY a.created_at DESC, a.id DESC
		LIMIT ?
	`
	rows, err := r.db.QueryContext(ctx, query, resourceID, since, "%"+escapeSQLLikeLiteral(tableName)+"%", governanceScanLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("list table disclosure audit events: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id                           uint64
			eventType, result, actorName string
			createdAt                    time.Time
			changesRaw                   sql.NullString
			actorUserID, actorMachineID  sql.Null[uint64]
		)
		if scanErr := rows.Scan(&id, &eventType, &result, &createdAt, &changesRaw, &actorUserID, &actorMachineID, &actorName); scanErr != nil {
			return nil, fmt.Errorf("scan table disclosure audit: %w", scanErr)
		}
		matched, colName, modeName := matchDisclosureAuditChanges(changesRaw.String, databaseName, tableName)
		if !matched {
			continue
		}
		var uid, mid uint64
		if actorUserID.Valid {
			uid = actorUserID.V
		}
		if actorMachineID.Valid {
			mid = actorMachineID.V
		}
		actorPtr := sanitizeLifecycleActorLabel(actorName, uid, mid)
		summary := fmt.Sprintf("Disclosure policy event %s recorded for table %s.", eventType, tableName)
		if strings.HasSuffix(eventType, ".bulk_updated") {
			summary = fmt.Sprintf("Bulk disclosure policy update included table %s (%s).", tableName, eventType)
		} else if colName != "" && modeName != "" {
			summary = fmt.Sprintf("Column %s disclosure mode set to %s (%s).", colName, modeName, eventType)
		} else if colName != "" {
			summary = fmt.Sprintf("Column %s disclosure policy updated (%s).", colName, eventType)
		}
		href := fmt.Sprintf("/query?targetId=%d", resourceID)
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("disclosure_policy:%d", id),
			EventType:  model.DBLifecycleEventDisclosurePolicy,
			OccurredAt: createdAt.UTC(),
			Title:      formatDisclosureEventTitle(eventType, colName),
			Status:     result,
			ActorLabel: actorPtr,
			Summary:    summary,
			Href:       &href,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// GetTeamNamesByOwnerIDs resolves active team display names for a bounded set of owner IDs.
func (r *DBDiagnosticsRepository) GetTeamNamesByOwnerIDs(ctx context.Context, ownerIDs []uint64) (map[uint64]string, error) {
	out := make(map[uint64]string, len(ownerIDs))
	if len(ownerIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ownerIDs))
	placeholders := make([]string, 0, len(ownerIDs))
	for _, id := range ownerIDs {
		args = append(args, id)
		placeholders = append(placeholders, "?")
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT owner_id, name
		FROM teams
		WHERE archived_at IS NULL
		  AND owner_id IN (`+strings.Join(placeholders, ",")+`)
		ORDER BY id ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("get team names by owner ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var oid uint64
		var name string
		if scanErr := rows.Scan(&oid, &name); scanErr != nil {
			return nil, scanErr
		}
		if _, exists := out[oid]; !exists {
			out[oid] = name
		}
	}
	return out, rows.Err()
}

// sqlReferencesTable checks whether sqlText structurally references tableName
// (and matches filterDB via either an explicit SQL table qualifier or a known
// non-empty precheck/rollout database/schema scope) using AST extraction.
func sqlReferencesTable(engine, sqlText, rowDB, rowSchema, filterDB, tableName string) bool {
	tbl := strings.TrimSpace(tableName)
	if tbl == "" || strings.TrimSpace(sqlText) == "" {
		return false
	}
	eng := strings.ToLower(strings.TrimSpace(engine))
	if eng == "" {
		eng = model.DBDiagEngineMySQL
	}
	isPG := eng == model.DBDiagEnginePostgreSQL
	fDB := strings.TrimSpace(filterDB)
	if isPG {
		if dot := strings.LastIndexByte(fDB, '.'); dot > 0 && dot < len(fDB)-1 {
			fDB = strings.TrimSpace(fDB[dot+1:])
		}
	}

	identMatches := func(a, b string) bool {
		if isPG {
			return a == b
		}
		return strings.EqualFold(a, b)
	}

	refs := sqllint.ExtractTableRefs(eng, sqlText)
	for _, ref := range refs {
		if !identMatches(ref.Table, tbl) {
			continue
		}
		if fDB == "" {
			return true
		}
		if ref.Schema != "" {
			if identMatches(ref.Schema, fDB) {
				return true
			}
			continue
		}
		// Unqualified table reference in SQL: require known matching context DB/schema
		// and NEVER accept an unknown empty (rowDB="", rowSchema="") scope.
		if matchesKnownDatabaseContext(isPG, fDB, rowDB, rowSchema) {
			return true
		}
	}
	return false
}

func matchesKnownDatabaseContext(isPG bool, filterDB, rowDB, rowSchema string) bool {
	f := strings.TrimSpace(filterDB)
	if f == "" {
		return true
	}
	rDB := strings.TrimSpace(rowDB)
	rSch := strings.TrimSpace(rowSchema)
	if rDB == "" && rSch == "" {
		return false
	}
	if isPG {
		if rSch != "" {
			return rSch == f
		}
		if dot := strings.LastIndexByte(rDB, '.'); dot > 0 && dot < len(rDB)-1 {
			return strings.TrimSpace(rDB[dot+1:]) == f
		}
		return rDB == f
	}
	if rDB != "" && strings.EqualFold(rDB, f) {
		return true
	}
	if rDB == "" && rSch != "" && strings.EqualFold(rSch, f) {
		return true
	}
	if rDB != "" && rSch != "" && strings.EqualFold(rDB+"."+rSch, f) {
		return true
	}
	return false
}

func matchDisclosureAuditChanges(rawJSON, filterDB, tableName string) (matched bool, colName, modeName string) {
	if strings.TrimSpace(rawJSON) == "" {
		return false, "", ""
	}
	var changes []model.AuditChange
	if err := json.Unmarshal([]byte(rawJSON), &changes); err != nil {
		return false, "", ""
	}
	var (
		obj       string
		bulkObjs  []string
		dbN, schN string
		col, mode string
	)
	valStr := func(c model.AuditChange) string {
		if s, ok := c.After.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if s, ok := c.Before.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		return ""
	}
	extractStrSlice := func(v any) []string {
		rawList, ok := v.([]any)
		if !ok {
			return nil
		}
		out := make([]string, 0, len(rawList))
		for _, item := range rawList {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	for _, ch := range changes {
		switch ch.Field {
		case "objectName", "tableName":
			obj = valStr(ch)
		case "objectNames", "tableNames":
			if list := extractStrSlice(ch.After); len(list) > 0 {
				bulkObjs = append(bulkObjs, list...)
			} else if list := extractStrSlice(ch.Before); len(list) > 0 {
				bulkObjs = append(bulkObjs, list...)
			}
		case "databaseName":
			dbN = valStr(ch)
		case "schemaName":
			schN = valStr(ch)
		case "columnName":
			col = valStr(ch)
		case "mode":
			mode = valStr(ch)
		}
	}

	tableMatched := false
	if obj != "" && strings.EqualFold(obj, tableName) {
		tableMatched = true
	}
	if !tableMatched {
		for _, candidate := range bulkObjs {
			if strings.EqualFold(candidate, tableName) {
				tableMatched = true
				break
			}
		}
	}
	if !tableMatched {
		return false, "", ""
	}
	if strings.TrimSpace(filterDB) != "" {
		f := strings.TrimSpace(filterDB)
		if dbN == "" && schN == "" {
			return false, "", ""
		}
		dbOK := strings.EqualFold(dbN, f) ||
			strings.EqualFold(schN, f) ||
			(dbN != "" && schN != "" && strings.EqualFold(dbN+"."+schN, f))
		if !dbOK {
			return false, "", ""
		}
	}
	return true, col, mode
}

// sanitizeLifecycleActorLabel guarantees zero email-like PII leaks in timeline
// actor labels, falling back to opaque numeric actor IDs when display names
// contain email addresses or are empty.
func sanitizeLifecycleActorLabel(rawDisplayName string, userID, machineID uint64) *string {
	clean := strings.TrimSpace(rawDisplayName)
	if clean != "" && !looksEmailLike(clean) {
		return &clean
	}
	if userID > 0 {
		s := fmt.Sprintf("user#%d", userID)
		return &s
	}
	if machineID > 0 {
		s := fmt.Sprintf("machine#%d", machineID)
		return &s
	}
	if clean != "" {
		s := "redacted"
		return &s
	}
	return nil
}

func looksEmailLike(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at >= len(s)-1 {
		return false
	}
	// Check for non-whitespace immediately before and after '@' and a dot after '@'.
	after := s[at+1:]
	if after[0] == ' ' || after[0] == '\t' || s[at-1] == ' ' || s[at-1] == '\t' {
		return false
	}
	return strings.Contains(after, ".")
}

func formatDisclosureEventTitle(eventType, colName string) string {
	action := "Disclosure policy updated"
	switch {
	case strings.HasSuffix(eventType, ".created"):
		action = "Disclosure policy created"
	case strings.HasSuffix(eventType, ".deleted"):
		action = "Disclosure policy removed"
	case strings.HasSuffix(eventType, ".bulk_updated"):
		action = "Disclosure policy bulk updated"
	}
	if colName != "" {
		return fmt.Sprintf("%s (%s)", action, colName)
	}
	return action
}

var _ service.DBTableLifecycleRepository = (*DBDiagnosticsRepository)(nil)
