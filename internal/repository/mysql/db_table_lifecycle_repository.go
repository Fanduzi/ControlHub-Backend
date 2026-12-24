package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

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

// ListTableSchemaSnapshots returns all deduplicated canonical DDL versions for
// one table ordered by version_number ASC.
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
	query += ` ORDER BY version_number ASC, id ASC LIMIT 200`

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
	return out, rows.Err()
}

// ListScopedTableGovernanceEvents gathers strictly AccessScope-filtered SQL
// change requests, progressive SQL rollouts, managed SQL/maintenance executions,
// and column disclosure policy audit events referencing (resourceID, databaseName, tableName).
// Strictly zero PII plaintext or raw SQL parameter literals are returned.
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

func (r *DBDiagnosticsRepository) listScopedTableSQLChanges(
	ctx context.Context,
	resourceID uint64,
	databaseName, tableName string,
	since time.Time,
	limit int,
) ([]model.DBTableLifecycleEvent, error) {
	query := `
		SELECT c.id, c.change_key, c.title, c.change_type, c.risk_level, c.status,
		       c.created_at,
		       COALESCE(NULLIF(u.display_name, ''), CONCAT('user#', c.requester_user_id)),
		       COALESCE(p.database_name, ''), COALESCE(p.schema_name, ''), COALESCE(p.sql_text, ''),
		       COALESCE(c.description, '')
		FROM change_requests c
		LEFT JOIN users u ON u.id = c.requester_user_id
		LEFT JOIN (
			SELECT change_request_id, database_name, schema_name, sql_text,
			       ROW_NUMBER() OVER (PARTITION BY change_request_id ORDER BY id DESC) AS rn
			FROM change_sql_prechecks
		) p ON p.change_request_id = c.id AND p.rn = 1
		WHERE c.resource_id = ?
		  AND c.created_at >= ?
	`
	args := []any{resourceID, since}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY c.created_at DESC, c.id DESC LIMIT ?"
	args = append(args, limit*3)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql changes: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id                                                                 uint64
			key, title, changeType, risk, status, actor, pDB, pSch, sqlT, desc string
			createdAt                                                          time.Time
		)
		if scanErr := rows.Scan(&id, &key, &title, &changeType, &risk, &status, &createdAt, &actor, &pDB, &pSch, &sqlT, &desc); scanErr != nil {
			return nil, fmt.Errorf("scan table sql change: %w", scanErr)
		}
		if !matchesDatabaseScope(databaseName, pDB, pSch) {
			continue
		}
		if !textMentionsTable(sqlT, tableName) && !textMentionsTable(title, tableName) && !textMentionsTable(desc, tableName) {
			continue
		}
		href := fmt.Sprintf("/changes/%d", id)
		actorCopy := actor
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("sql_change:%d", id),
			EventType:  model.DBLifecycleEventSQLChange,
			OccurredAt: createdAt.UTC(),
			Title:      fmt.Sprintf("%s: %s", key, truncateSafeText(title, 140)),
			Status:     status,
			ActorLabel: &actorCopy,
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
		SELECT sr.id, sr.run_key, sr.title, sr.change_type, sr.status, sr.created_at,
		       COALESCE(NULLIF(u.display_name, ''), CONCAT('user#', sr.created_by_user_id)),
		       t.database_name, t.schema_name, t.stage_name, t.execution_mode,
		       sr.sql_text
		FROM sql_rollout_run_targets t
		JOIN sql_rollout_runs sr ON sr.id = t.rollout_run_id
		JOIN change_requests c ON c.id = t.change_request_id
		LEFT JOIN users u ON u.id = sr.created_by_user_id
		WHERE t.target_resource_id = ?
		  AND sr.created_at >= ?
	`
	args := []any{resourceID, since}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY sr.created_at DESC, sr.id DESC LIMIT ?"
	args = append(args, limit*3)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql rollouts: %w", err)
	}
	defer rows.Close()

	seenRun := make(map[uint64]struct{})
	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id                                                                   uint64
			runKey, title, changeType, status, actor, dbN, schN, stg, mode, sqlT string
			createdAt                                                            time.Time
		)
		if scanErr := rows.Scan(&id, &runKey, &title, &changeType, &status, &createdAt, &actor, &dbN, &schN, &stg, &mode, &sqlT); scanErr != nil {
			return nil, fmt.Errorf("scan table sql rollout: %w", scanErr)
		}
		if _, dup := seenRun[id]; dup {
			continue
		}
		if !matchesDatabaseScope(databaseName, dbN, schN) {
			continue
		}
		if !textMentionsTable(sqlT, tableName) && !textMentionsTable(title, tableName) {
			continue
		}
		seenRun[id] = struct{}{}
		href := fmt.Sprintf("/changes/rollouts/%d", id)
		actorCopy := actor
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("sql_rollout:%d", id),
			EventType:  model.DBLifecycleEventSQLRollout,
			OccurredAt: createdAt.UTC(),
			Title:      fmt.Sprintf("%s: %s", runKey, truncateSafeText(title, 140)),
			Status:     status,
			ActorLabel: &actorCopy,
			Summary:    fmt.Sprintf("Progressive %s rollout (stage %s, mode %s, status %s).", changeType, stg, mode, status),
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
	query := `
		SELECT e.id, e.execution_key, e.change_request_id, e.execution_mode, e.status,
		       e.rows_affected, COALESCE(e.finished_at, e.started_at, e.created_at),
		       COALESCE(NULLIF(u.display_name, ''), CONCAT('user#', e.initiated_by_user_id)),
		       COALESCE(p.database_name, ''), COALESCE(p.schema_name, ''), COALESCE(p.sql_text, ''),
		       COALESCE(c.title, '')
		FROM change_sql_executions e
		JOIN change_requests c ON c.id = e.change_request_id
		LEFT JOIN change_sql_prechecks p ON p.id = e.precheck_id
		LEFT JOIN users u ON u.id = e.initiated_by_user_id
		WHERE e.target_resource_id = ?
		  AND e.created_at >= ?
	`
	args := []any{resourceID, since}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	query += " ORDER BY e.created_at DESC, e.id DESC LIMIT ?"
	args = append(args, limit*3)

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list scoped table sql executions: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id, changeID, rowsAff                                      uint64
			execKey, mode, status, actor, pDB, pSch, sqlT, changeTitle string
			occurredAt                                                 time.Time
		)
		if scanErr := rows.Scan(&id, &execKey, &changeID, &mode, &status, &rowsAff, &occurredAt, &actor, &pDB, &pSch, &sqlT, &changeTitle); scanErr != nil {
			return nil, fmt.Errorf("scan table sql execution: %w", scanErr)
		}
		if !matchesDatabaseScope(databaseName, pDB, pSch) {
			continue
		}
		if !textMentionsTable(sqlT, tableName) && !textMentionsTable(changeTitle, tableName) {
			continue
		}
		href := fmt.Sprintf("/changes/%d", changeID)
		actorCopy := actor
		out = append(out, model.DBTableLifecycleEvent{
			ID:         fmt.Sprintf("maintenance_execution:%d", id),
			EventType:  model.DBLifecycleEventMaintenanceExecution,
			OccurredAt: occurredAt.UTC(),
			Title:      fmt.Sprintf("%s (%s)", execKey, mode),
			Status:     status,
			ActorLabel: &actorCopy,
			Summary:    fmt.Sprintf("Managed SQL/maintenance execution finished with status %s (%d rows affected).", status, rowsAff),
			Href:       &href,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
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
		       CASE
		           WHEN a.actor_user_id IS NOT NULL THEN COALESCE(NULLIF(u.display_name, ''), CONCAT('user#', a.actor_user_id))
		           WHEN a.actor_machine_principal_id IS NOT NULL THEN CONCAT('machine#', a.actor_machine_principal_id)
		           ELSE ''
		       END AS actor_label
		FROM audit_events a
		LEFT JOIN users u ON u.id = a.actor_user_id
		WHERE a.target_resource_id = ?
		  AND (a.event_type LIKE 'query.disclosure_policy.%' OR a.event_type LIKE 'query_result_disclosure_policy.%')
		  AND a.created_at >= ?
		ORDER BY a.created_at DESC, a.id DESC
		LIMIT ?
	`
	rows, err := r.db.QueryContext(ctx, query, resourceID, since, limit*4)
	if err != nil {
		return nil, fmt.Errorf("list table disclosure audit events: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBTableLifecycleEvent, 0)
	for rows.Next() {
		var (
			id                            uint64
			eventType, result, actorLabel string
			createdAt                     time.Time
			changesRaw                    sql.NullString
		)
		if scanErr := rows.Scan(&id, &eventType, &result, &createdAt, &changesRaw, &actorLabel); scanErr != nil {
			return nil, fmt.Errorf("scan table disclosure audit: %w", scanErr)
		}
		matched, colName, modeName := matchDisclosureAuditChanges(changesRaw.String, databaseName, tableName)
		if !matched {
			continue
		}
		var actorPtr *string
		if strings.TrimSpace(actorLabel) != "" {
			aCopy := actorLabel
			actorPtr = &aCopy
		}
		summary := fmt.Sprintf("Disclosure policy event %s recorded for table %s.", eventType, tableName)
		if colName != "" && modeName != "" {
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

func matchesDatabaseScope(filterDB, rowDB, rowSchema string) bool {
	f := strings.TrimSpace(filterDB)
	if f == "" {
		return true
	}
	if rowDB == "" && rowSchema == "" {
		return true
	}
	if strings.EqualFold(rowDB, f) || strings.EqualFold(rowSchema, f) {
		return true
	}
	if rowDB != "" && rowSchema != "" && strings.EqualFold(rowDB+"."+rowSchema, f) {
		return true
	}
	return false
}

// textMentionsTable performs an identifier-boundary-aware case-insensitive match
// so looking up table "orders" matches "`orders`" / "shop_demo.orders" / "orders"
// without falsely matching "customer_orders_archive".
func textMentionsTable(text, tableName string) bool {
	t := strings.ToLower(strings.TrimSpace(tableName))
	if t == "" || strings.TrimSpace(text) == "" {
		return false
	}
	hay := strings.ToLower(text)
	offset := 0
	for {
		idx := strings.Index(hay[offset:], t)
		if idx < 0 {
			return false
		}
		pos := offset + idx
		leftOK := pos == 0 || !isIdentChar(rune(hay[pos-1]))
		end := pos + len(t)
		rightOK := end >= len(hay) || !isIdentChar(rune(hay[end]))
		if leftOK && rightOK {
			return true
		}
		offset = pos + len(t)
		if offset >= len(hay) {
			return false
		}
	}
}

func isIdentChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func matchDisclosureAuditChanges(rawJSON, filterDB, tableName string) (matched bool, colName, modeName string) {
	if strings.TrimSpace(rawJSON) == "" {
		return false, "", ""
	}
	var changes []model.AuditChange
	if err := json.Unmarshal([]byte(rawJSON), &changes); err != nil {
		return false, "", ""
	}
	var obj, dbN, schN, col, mode string
	valStr := func(c model.AuditChange) string {
		if s, ok := c.After.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		if s, ok := c.Before.(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		return ""
	}
	for _, ch := range changes {
		switch ch.Field {
		case "objectName", "tableName":
			obj = valStr(ch)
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
	if !strings.EqualFold(obj, tableName) {
		return false, "", ""
	}
	if !matchesDatabaseScope(filterDB, dbN, schN) {
		return false, "", ""
	}
	return true, col, mode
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

func truncateSafeText(s string, maxLen int) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= maxLen {
		return trimmed
	}
	return trimmed[:maxLen] + "..."
}

var _ service.DBTableLifecycleRepository = (*DBDiagnosticsRepository)(nil)
