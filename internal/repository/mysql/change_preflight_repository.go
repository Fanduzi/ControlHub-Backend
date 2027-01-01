package mysql

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/sqllint"
)

// ChangePreflightRepository backs the 3-second change pre-flight engine with
// strictly read-only evaluation queries and immutable snapshot persistence.
type ChangePreflightRepository struct {
	db *sql.DB
}

// NewChangePreflightRepository constructs a MySQL-backed ChangePreflightRepository.
func NewChangePreflightRepository(db *sql.DB) *ChangePreflightRepository {
	return &ChangePreflightRepository{db: db}
}

func (r *ChangePreflightRepository) LoadPreflightChangeContext(ctx context.Context, changeID uint64) (*service.PreflightChangeContext, error) {
	query := `select ` + changeRequestSelectCols + changeRequestBaseFrom + ` where c.id = ?`
	args := []any{changeID}
	if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
		query += " and (" + pred + ")"
		args = append(args, predArgs...)
	}
	cr, _, err := scanChangeRequest(r.db.QueryRowContext(ctx, query, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrChangeRequestNotFound
		}
		return nil, fmt.Errorf("load change for preflight: %w", err)
	}

	out := &service.PreflightChangeContext{
		Change: cr,
	}

	// Load latest SQL precheck (full record including impact & findings).
	precheck, err := loadLatestFullChangeSQLPrecheckQ(ctx, r.db, cr.ID)
	if err != nil {
		return nil, err
	}
	out.LatestPrecheck = precheck

	// Load latest execution plan (full record including bounds & rendered steps).
	plan, err := loadLatestFullSQLExecPlanQ(ctx, r.db, cr.ID)
	if err != nil {
		return nil, err
	}
	out.LatestPlan = plan

	// Resolve effective target resource ID.
	var targetResID *uint64
	switch {
	case cr.ResourceID != nil && *cr.ResourceID > 0:
		id := *cr.ResourceID
		targetResID = &id
	case plan != nil && plan.TargetResourceID > 0:
		id := plan.TargetResourceID
		targetResID = &id
	case precheck != nil && precheck.TargetResourceID != nil && *precheck.TargetResourceID > 0:
		id := *precheck.TargetResourceID
		targetResID = &id
	}
	if targetResID != nil {
		out.TargetResourceID = targetResID
		var (
			dispName sql.NullString
			envID    sql.Null[uint64]
			ownerID  sql.Null[uint64]
			teamID   sql.Null[uint64]
			envTier  sql.NullString
		)
		err := r.db.QueryRowContext(ctx, `
			SELECT COALESCE(NULLIF(r.display_name, ''), r.name),
			       r.environment_id,
			       r.owner_id,
			       (SELECT t.id FROM teams t WHERE t.owner_id = r.owner_id AND t.archived_at IS NULL ORDER BY t.id ASC LIMIT 1),
			       e.tier
			FROM resources r
			LEFT JOIN environments e ON e.id = r.environment_id
			WHERE r.id = ?
		`, *targetResID).Scan(&dispName, &envID, &ownerID, &teamID, &envTier)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				// Target resource missing: fail closed for scoped callers.
				if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && scope.IsRestricted() {
					return nil, service.ErrChangeRequestNotFound
				}
			} else {
				return nil, fmt.Errorf("load preflight target metadata: %w", err)
			}
		} else {
			// Enforce live AccessScope resource visibility BEFORE populating
			// targetDisplayName or allowing target-scoped checks to run.
			if !liveResourceNameVisible(ctx, envID, ownerID) {
				return nil, service.ErrChangeRequestNotFound
			}
			out.TargetDisplayName = nullStringToPtr(dispName)
			out.TargetEnvironmentID = nullUint64ToPtr(envID)
			out.TargetOwnerID = nullUint64ToPtr(ownerID)
			out.TargetTeamID = nullUint64ToPtr(teamID)
			out.TargetTier = nullStringToPtr(envTier)
		}
	}

	var (
		savedID uint64
		savedAt time.Time
	)
	if err := r.db.QueryRowContext(ctx, `
		SELECT id, created_at
		FROM change_preflight_reports
		WHERE change_request_id = ?
		ORDER BY created_at DESC, id DESC
		LIMIT 1
	`, cr.ID).Scan(&savedID, &savedAt); err == nil {
		ts := savedAt.UTC()
		out.LatestSavedReportID = &savedID
		out.LatestSavedAt = &ts
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load latest preflight report metadata: %w", err)
	}

	return out, nil
}

func loadLatestFullChangeSQLPrecheckQ(ctx context.Context, q sqlQuerier, changeID uint64) (*model.ChangeSQLPrecheck, error) {
	var (
		item           model.ChangeSQLPrecheck
		targetResID    sql.Null[uint64]
		targetEnvTier  sql.NullString
		actorMachineID sql.Null[uint64]
		hasCritInt     int
		truncInt       int
		findingsRaw    []byte
		impactRaw      sql.NullString
		createdAt      time.Time
	)
	err := q.QueryRowContext(ctx, `
		SELECT id, change_request_id, change_spec_sha256, engine,
		       target_resource_id, target_environment_tier, database_name, schema_name,
		       sql_text, sql_sha256, statement_count, risk_level,
		       has_critical_findings, findings_truncated, findings_json,
		       live_check_status, impact_json, created_by_user_id, actor_machine_principal_id, created_at
		FROM change_sql_prechecks
		WHERE change_request_id = ?
		ORDER BY id DESC
		LIMIT 1
	`, changeID).Scan(
		&item.ID, &item.ChangeRequestID, &item.ChangeSpecSHA256, &item.Engine,
		&targetResID, &targetEnvTier, &item.DatabaseName, &item.SchemaName,
		&item.SQLText, &item.SQLSHA256, &item.StatementCount, &item.RiskLevel,
		&hasCritInt, &truncInt, &findingsRaw,
		&item.LiveCheckStatus, &impactRaw, &item.CreatedByUserID, &actorMachineID, &createdAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest full sql precheck: %w", err)
	}
	item.TargetResourceID = nullUint64ToPtr(targetResID)
	item.TargetEnvironmentTier = nullStringToPtr(targetEnvTier)
	item.ActorMachinePrincipalID = nullUint64ToPtr(actorMachineID)
	item.HasCriticalFindings = hasCritInt != 0
	item.FindingsTruncated = truncInt != 0
	item.CreatedAt = createdAt.UTC()
	if len(findingsRaw) > 0 {
		_ = json.Unmarshal(findingsRaw, &item.Findings)
	}
	if item.Findings == nil {
		item.Findings = []model.SQLPrecheckFinding{}
	}
	if impactRaw.Valid && strings.TrimSpace(impactRaw.String) != "" && impactRaw.String != "null" {
		var imp model.SQLPrecheckImpact
		if json.Unmarshal([]byte(impactRaw.String), &imp) == nil {
			item.Impact = &imp
		}
	}
	return &item, nil
}

func loadLatestFullSQLExecPlanQ(ctx context.Context, q sqlQuerier, changeID uint64) (*model.ChangeSQLExecutionPlan, error) {
	plan, err := scanSQLExecPlan(q.QueryRowContext(ctx, `
		SELECT `+sqlExecPlanSelectCols+`
		FROM change_sql_execution_plans p
		WHERE p.change_request_id = ?
		ORDER BY p.id DESC
		LIMIT 1
	`, changeID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load latest full sql execution plan: %w", err)
	}
	return &plan, nil
}

func (r *ChangePreflightRepository) ListOverlappingGovernanceWindows(
	ctx context.Context,
	now time.Time,
	plannedStart, plannedEnd *time.Time,
) ([]model.GovernanceWindow, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	minStart := nowUTC
	maxEnd := nowUTC.Add(time.Second)
	if plannedStart != nil && plannedStart.UTC().Before(minStart) {
		minStart = plannedStart.UTC()
	}
	if plannedEnd != nil && plannedEnd.UTC().After(maxEnd) {
		maxEnd = plannedEnd.UTC()
	} else if plannedStart != nil && plannedStart.UTC().After(maxEnd) {
		maxEnd = plannedStart.UTC().Add(time.Second)
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
		       scope_environment_id, scope_owner_id, team_id, resource_id, starts_at, ends_at
		FROM governance_windows
		WHERE cancelled_at IS NULL
		  AND starts_at < ?
		  AND ends_at > ?
		ORDER BY starts_at ASC, id ASC
		LIMIT 200
	`, maxEnd, minStart)
	if err != nil {
		return nil, fmt.Errorf("list overlapping governance windows: %w", err)
	}
	defer rows.Close()

	out := make([]model.GovernanceWindow, 0)
	for rows.Next() {
		var (
			w                  model.GovernanceWindow
			supInt, blkInt, ov int
			envID, ownerID     sql.Null[uint64]
			teamID, resID      sql.Null[uint64]
		)
		if err := rows.Scan(
			&w.ID, &w.WindowKind, &w.Name, &w.Reason, &supInt, &blkInt, &ov,
			&envID, &ownerID, &teamID, &resID, &w.StartsAt, &w.EndsAt,
		); err != nil {
			return nil, err
		}
		w.SuppressAlerts = supInt != 0
		w.BlockChanges = blkInt != 0
		w.AllowEmergencyOverride = ov != 0
		w.ScopeEnvironmentID = nullUint64ToPtr(envID)
		w.ScopeOwnerID = nullUint64ToPtr(ownerID)
		w.TeamID = nullUint64ToPtr(teamID)
		w.ResourceID = nullUint64ToPtr(resID)
		w.StartsAt = w.StartsAt.UTC()
		w.EndsAt = w.EndsAt.UTC()
		out = append(out, w)
	}
	return out, rows.Err()
}

const (
	clusterPeerPageSize = 512
	maxClusterPeersCap  = 10240
)

func (r *ChangePreflightRepository) ListClusterPeerResourceIDs(ctx context.Context, resourceID uint64) ([]uint64, error) {
	return listClusterPeerResourceIDsQ(ctx, r.db, resourceID)
}

func listClusterPeerResourceIDsQ(ctx context.Context, q sqlQuerier, resourceID uint64) ([]uint64, error) {
	if resourceID == 0 {
		return nil, nil
	}
	// Collect direct member_of / replicates_to neighbors AND sibling members of
	// any shared cluster parent using cursor pagination so clusters larger than
	// 64 members are never silently truncated. Fail closed if exceeding safety cap.
	out := make([]uint64, 0)
	var afterID uint64
	for {
		rows, err := q.QueryContext(ctx, `
			SELECT DISTINCT peer_id
			FROM (
				SELECT to_resource_id AS peer_id
				FROM resource_relations
				WHERE from_resource_id = ? AND relation_type IN ('member_of','replicates_to')
				UNION
				SELECT from_resource_id AS peer_id
				FROM resource_relations
				WHERE to_resource_id = ? AND relation_type IN ('member_of','replicates_to')
				UNION
				SELECT r2.from_resource_id AS peer_id
				FROM resource_relations r1
				JOIN resource_relations r2
				  ON r2.to_resource_id = r1.to_resource_id
				 AND r2.relation_type = 'member_of'
				WHERE r1.from_resource_id = ? AND r1.relation_type = 'member_of'
			) peers
			WHERE peer_id > ?
			ORDER BY peer_id ASC
			LIMIT ?
		`, resourceID, resourceID, resourceID, afterID, clusterPeerPageSize+1)
		if err != nil {
			return nil, fmt.Errorf("list cluster peer resources: %w", err)
		}
		pageCount := 0
		hasMore := false
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			if id == 0 {
				continue
			}
			pageCount++
			if pageCount > clusterPeerPageSize {
				hasMore = true
				break
			}
			out = append(out, id)
			afterID = id
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
		if len(out) > maxClusterPeersCap || (hasMore && len(out) >= maxClusterPeersCap) {
			return nil, fmt.Errorf("cluster peer list exceeded safety cap of %d resources", maxClusterPeersCap)
		}
		if !hasMore {
			break
		}
	}
	return out, nil
}

func (r *ChangePreflightRepository) ListOpenHighSevIncidentsForResources(ctx context.Context, resourceIDs []uint64) ([]service.PreflightIncidentSignal, error) {
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(resourceIDs))
	for _, id := range resourceIDs {
		args = append(args, id)
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT i.incident_key, i.severity, i.scope_environment_id, i.scope_owner_id, i.owning_team_id
		FROM incidents i
		WHERE i.status <> 'resolved'
		  AND i.severity IN ('p1','p2')
		  AND i.resource_id IN (`+buildInClause(len(resourceIDs))+`)
		ORDER BY i.severity ASC, i.id DESC
		LIMIT 100
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list open high-sev incidents for preflight: %w", err)
	}
	defer rows.Close()

	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && !scope.Unrestricted
	out := make([]service.PreflightIncidentSignal, 0)
	for rows.Next() {
		var (
			key            string
			sev            string
			envID, ownerID sql.Null[uint64]
			teamID         sql.Null[uint64]
		)
		if err := rows.Scan(&key, &sev, &envID, &ownerID, &teamID); err != nil {
			return nil, err
		}
		visible := true
		if restricted {
			visible = denormalizedScopeAllows(scope, nullUint64ToPtr(envID), nullUint64ToPtr(ownerID), nullUint64ToPtr(teamID))
		}
		sig := service.PreflightIncidentSignal{
			Severity: sev,
			Visible:  visible,
		}
		if visible {
			sig.IncidentKey = key
		}
		out = append(out, sig)
	}
	return out, rows.Err()
}

func denormalizedScopeAllows(scope model.AccessScope, envID, ownerID, teamID *uint64) bool {
	if scope.Unrestricted {
		return true
	}
	if teamID != nil {
		for _, tid := range scope.TeamIDs {
			if tid == *teamID {
				return true
			}
		}
	}
	var eVal, oVal uint64
	if envID != nil {
		eVal = *envID
	}
	if ownerID != nil {
		oVal = *ownerID
	}
	if eVal > 0 || oVal > 0 {
		return scope.Allows(eVal, oVal)
	}
	return false
}

func (r *ChangePreflightRepository) GetLatestDiagnosticStateForPreflight(ctx context.Context, resourceID uint64) (service.PreflightDiagSnapshotState, error) {
	return getLatestDiagnosticStateForPreflightQ(ctx, r.db, resourceID)
}

func getLatestDiagnosticStateForPreflightQ(ctx context.Context, q sqlQuerier, resourceID uint64) (service.PreflightDiagSnapshotState, error) {
	var (
		enabledInt int
		targetGen  uint64
		boundHost  string
		boundPort  int
		liveHost   sql.NullString
		livePort   sql.NullInt64
	)
	err := q.QueryRowContext(ctx, `
		SELECT t.enabled, t.target_generation, t.bound_host, t.bound_port, p.host, p.port
		FROM db_diagnostic_targets t
		LEFT JOIN resource_profiles_database_instance p ON p.resource_id = t.resource_id
		WHERE t.resource_id = ?
		LIMIT 1
	`, resourceID).Scan(&enabledInt, &targetGen, &boundHost, &boundPort, &liveHost, &livePort)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.PreflightDiagSnapshotState{Configured: false}, nil
		}
		return service.PreflightDiagSnapshotState{}, fmt.Errorf("load diagnostic target for preflight: %w", err)
	}
	drift := !liveHost.Valid || !livePort.Valid ||
		!strings.EqualFold(strings.TrimSpace(boundHost), strings.TrimSpace(liveHost.String)) ||
		boundPort != int(livePort.Int64)

	state := service.PreflightDiagSnapshotState{
		Configured:       true,
		Enabled:          enabledInt != 0,
		EndpointDrift:    drift,
		TargetGeneration: targetGen,
	}
	if !state.Enabled || state.EndpointDrift {
		return state, nil
	}

	var (
		capturedAt time.Time
		status     string
		active     sql.Null[uint32]
		blocked    sql.Null[uint32]
		maxTrx     sql.Null[uint32]
		repLag     sql.NullInt64
	)
	err = q.QueryRowContext(ctx, `
		SELECT captured_at, status, active_sessions, blocked_sessions, max_trx_age_sec, replication_lag_ms
		FROM db_diagnostic_snapshots
		WHERE resource_id = ? AND target_generation = ?
		ORDER BY captured_at DESC, id DESC
		LIMIT 1
	`, resourceID, targetGen).Scan(&capturedAt, &status, &active, &blocked, &maxTrx, &repLag)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, nil
		}
		return service.PreflightDiagSnapshotState{}, fmt.Errorf("load latest diagnostic snapshot for preflight: %w", err)
	}
	state.HasSnapshot = true
	state.CapturedAt = capturedAt.UTC()
	state.Status = status
	if active.Valid {
		v := active.V
		state.ActiveSessions = &v
	}
	if blocked.Valid {
		v := blocked.V
		state.BlockedSessions = &v
	}
	if maxTrx.Valid {
		v := maxTrx.V
		state.MaxTrxAgeSec = &v
	}
	if repLag.Valid {
		v := repLag.Int64
		state.ReplicationLagMs = &v
	}
	return state, nil
}

func (r *ChangePreflightRepository) ListActiveExecutionConflictsForResources(
	ctx context.Context,
	excludeChangeID uint64,
	resourceIDs []uint64,
) ([]service.PreflightConflictSignal, error) {
	return listActiveExecutionConflictsForResourcesQ(ctx, r.db, excludeChangeID, resourceIDs)
}

func listActiveExecutionConflictsForResourcesQ(
	ctx context.Context,
	q sqlQuerier,
	excludeChangeID uint64,
	resourceIDs []uint64,
) ([]service.PreflightConflictSignal, error) {
	if len(resourceIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(resourceIDs)+1)
	args = append(args, excludeChangeID)
	for _, id := range resourceIDs {
		args = append(args, id)
	}
	rows, err := q.QueryContext(ctx, `
		SELECT e.execution_key, e.status, c.scope_environment_id, c.scope_owner_id, c.owning_team_id
		FROM change_sql_executions e
		JOIN change_requests c ON c.id = e.change_request_id
		WHERE e.change_request_id <> ?
		  AND e.target_resource_id IN (`+buildInClause(len(resourceIDs))+`)
		  AND e.status IN ('queued','running','paused','awaiting_cutover','unknown')
		ORDER BY e.id DESC
		LIMIT 50
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list active sql execution conflicts for preflight: %w", err)
	}
	defer rows.Close()

	scope, hasScope := model.AccessScopeFromContext(ctx)
	restricted := hasScope && !scope.Unrestricted
	out := make([]service.PreflightConflictSignal, 0)
	for rows.Next() {
		var (
			execKey        string
			status         string
			envID, ownerID sql.Null[uint64]
			teamID         sql.Null[uint64]
		)
		if err := rows.Scan(&execKey, &status, &envID, &ownerID, &teamID); err != nil {
			return nil, err
		}
		visible := true
		if restricted {
			visible = denormalizedScopeAllows(scope, nullUint64ToPtr(envID), nullUint64ToPtr(ownerID), nullUint64ToPtr(teamID))
		}
		sig := service.PreflightConflictSignal{
			Status:  status,
			Visible: visible,
		}
		if visible {
			sig.ExecutionKey = execKey
		}
		out = append(out, sig)
	}
	return out, rows.Err()
}

func (r *ChangePreflightRepository) ListTableWorkloadSnapshots24h(
	ctx context.Context,
	resourceID, targetGen uint64,
	tables []sqllint.TableRef,
	defaultDB string,
	since time.Time,
) ([]model.DBTableWorkloadSnapshotRow, error) {
	if resourceID == 0 || targetGen == 0 || len(tables) == 0 {
		return nil, nil
	}

	defDBLower := strings.ToLower(strings.TrimSpace(defaultDB))
	wantExact := make(map[string]struct{}, len(tables))
	wantTableOnly := make(map[string]struct{}, len(tables))
	hasExplicitSchema := make(map[string]struct{}, len(tables))
	allowUnqualifiedFallback := make(map[string]struct{}, len(tables))
	wantAnyDB := make(map[string]struct{}, len(tables))

	sqlTableNames := make([]string, 0, len(tables))
	seenSQLName := make(map[string]struct{}, len(tables))
	addSQLTableName := func(name string) {
		if name == "" {
			return
		}
		if _, dup := seenSQLName[name]; dup {
			return
		}
		seenSQLName[name] = struct{}{}
		sqlTableNames = append(sqlTableNames, name)
	}

	for _, t := range tables {
		tblTrim := strings.TrimSpace(t.Table)
		if tblTrim == "" {
			continue
		}
		tblLower := strings.ToLower(tblTrim)
		wantTableOnly[tblLower] = struct{}{}
		// db_table_workload_snapshots.table_name uses utf8mb4_0900_bin (case-sensitive),
		// so bind exact trimmed case plus lowercase when distinct to preserve quoted
		// PostgreSQL names while matching case-folded MySQL/TiDB identifiers.
		addSQLTableName(tblTrim)
		if tblLower != tblTrim {
			addSQLTableName(tblLower)
		}
		if schLower := strings.ToLower(strings.TrimSpace(t.Schema)); schLower != "" {
			hasExplicitSchema[tblLower] = struct{}{}
			wantExact[schLower+"\x00"+tblLower] = struct{}{}
		}
	}
	if len(sqlTableNames) == 0 {
		return nil, nil
	}
	for _, t := range tables {
		tblLower := strings.ToLower(strings.TrimSpace(t.Table))
		if tblLower == "" {
			continue
		}
		if strings.TrimSpace(t.Schema) != "" {
			continue
		}
		if defDBLower != "" {
			wantExact[defDBLower+"\x00"+tblLower] = struct{}{}
			if _, explicit := hasExplicitSchema[tblLower]; !explicit {
				// PostgreSQL persists schema names (e.g. "public") in database_name while
				// defaultDB holds the database name (e.g. "shop_db"), so keep a fallback
				// for unqualified refs when no snapshot row matches defaultDB directly.
				allowUnqualifiedFallback[tblLower] = struct{}{}
			}
		} else if _, explicit := hasExplicitSchema[tblLower]; !explicit {
			wantAnyDB[tblLower] = struct{}{}
		}
	}

	args := make([]any, 0, len(sqlTableNames)+3)
	args = append(args, resourceID, targetGen, since.UTC().Truncate(time.Microsecond))
	for _, name := range sqlTableNames {
		args = append(args, name)
	}
	// Omit database_name from SQL WHERE because PostgreSQL persists schema names
	// (pg_stat_user_tables.schemaname) in database_name while defaultDB holds the
	// database name, and unqualified digest rows may store database_name = ''.
	// Query newest-first so the 2,000-row cap never drops recent write activity,
	// then reverse back to chronological ASC order for callers.
	rows, err := r.db.QueryContext(ctx, `
		SELECT captured_at, interval_sec, database_name, table_name,
		       delta_insert_rows, delta_update_rows, delta_delete_rows, delta_select_rows,
		       counter_reset_detected
		FROM db_table_workload_snapshots
		WHERE resource_id = ?
		  AND target_generation = ?
		  AND captured_at >= ?
		  AND table_name IN (`+buildInClause(len(sqlTableNames))+`)
		ORDER BY captured_at DESC, id DESC
		LIMIT 2000
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list table workload snapshots for preflight: %w", err)
	}
	defer rows.Close()

	type candidateRow struct {
		row        model.DBTableWorkloadSnapshotRow
		tblLower   string
		keepAlways bool
	}
	candidates := make([]candidateRow, 0)
	hasExactForTable := make(map[string]struct{}, len(wantTableOnly))
	for rows.Next() {
		var (
			row                    model.DBTableWorkloadSnapshotRow
			intervalSec            sql.Null[uint32]
			dIns, dUpd, dDel, dSel sql.Null[uint64]
			resetInt               int
		)
		if err := rows.Scan(
			&row.CapturedAt, &intervalSec, &row.DatabaseName, &row.TableName,
			&dIns, &dUpd, &dDel, &dSel, &resetInt,
		); err != nil {
			return nil, err
		}
		dbLower := strings.ToLower(strings.TrimSpace(row.DatabaseName))
		tblLower := strings.ToLower(strings.TrimSpace(row.TableName))
		if _, ok := wantTableOnly[tblLower]; !ok {
			continue
		}
		_, exactMatch := wantExact[dbLower+"\x00"+tblLower]
		_, anyDBMatch := wantAnyDB[tblLower]
		_, canFallback := allowUnqualifiedFallback[tblLower]
		keepAlways := exactMatch || anyDBMatch || dbLower == ""
		if !keepAlways && !canFallback {
			continue
		}
		if dbLower != "" && exactMatch {
			hasExactForTable[tblLower] = struct{}{}
		}
		row.CapturedAt = row.CapturedAt.UTC()
		if intervalSec.Valid {
			v := intervalSec.V
			row.IntervalSec = &v
		}
		row.DeltaInsertRows = nullUint64ToPtr(dIns)
		row.DeltaUpdateRows = nullUint64ToPtr(dUpd)
		row.DeltaDeleteRows = nullUint64ToPtr(dDel)
		row.DeltaSelectRows = nullUint64ToPtr(dSel)
		row.CounterResetDetected = resetInt != 0
		candidates = append(candidates, candidateRow{
			row:        row,
			tblLower:   tblLower,
			keepAlways: keepAlways,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]model.DBTableWorkloadSnapshotRow, 0, len(candidates))
	for _, c := range candidates {
		if c.keepAlways {
			out = append(out, c.row)
			continue
		}
		if _, hasExact := hasExactForTable[c.tblLower]; !hasExact {
			out = append(out, c.row)
		}
	}
	slices.Reverse(out)
	return out, nil
}

func (r *ChangePreflightRepository) ListTeamLeadDisplayNames(ctx context.Context, teamIDs []uint64) (map[uint64][]string, error) {
	out := make(map[uint64][]string, len(teamIDs))
	if len(teamIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(teamIDs))
	for _, id := range teamIDs {
		args = append(args, id)
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT tm.team_id, COALESCE(u.display_name, '')
		FROM team_members tm
		JOIN users u ON u.id = tm.user_id AND u.is_active = 1
		WHERE tm.role = 'lead'
		  AND tm.team_id IN (`+buildInClause(len(teamIDs))+`)
		ORDER BY tm.team_id ASC, u.display_name ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list team lead display names: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var tid uint64
		var name string
		if err := rows.Scan(&tid, &name); err != nil {
			return nil, err
		}
		name = strings.TrimSpace(name)
		if name != "" && !strings.Contains(name, "@") {
			out[tid] = append(out[tid], name)
		}
	}
	return out, rows.Err()
}

func (r *ChangePreflightRepository) SavePreflightReportWithAudit(
	ctx context.Context,
	actor service.AuthenticatedUser,
	actorMachineID *uint64,
	res model.ChangePreflightResult,
	now time.Time,
) (model.ChangePreflightResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.ChangePreflightResult{}, fmt.Errorf("begin save preflight report tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	specBytes, err := hex.DecodeString(res.ChangeSpecSHA256)
	if err != nil || len(specBytes) != 32 {
		return model.ChangePreflightResult{}, fmt.Errorf("invalid change spec sha256")
	}
	checksJSON, err := json.Marshal(res.Checks)
	if err != nil {
		return model.ChangePreflightResult{}, fmt.Errorf("marshal preflight checks_json: %w", err)
	}
	ownersJSON, err := json.Marshal(res.AffectedOwners)
	if err != nil {
		return model.ChangePreflightResult{}, fmt.Errorf("marshal preflight affected_owners_json: %w", err)
	}

	ts := now.UTC().Truncate(time.Microsecond)
	insRes, err := tx.ExecContext(ctx, `
		INSERT INTO change_preflight_reports (
			change_request_id, change_spec_sha256, precheck_id, plan_id, target_resource_id,
			verdict, hard_block_count, warning_count, unknown_count,
			duration_ms, timed_out, checks_json, affected_owners_json, notification_draft,
			triggered_by_user_id, actor_machine_principal_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		res.ChangeRequestID, specBytes,
		nullableUint64Ptr(res.PrecheckID), nullableUint64Ptr(res.PlanID), nullableUint64Ptr(res.TargetResourceID),
		res.Verdict, res.HardBlockCount, res.WarningCount, res.UnknownCount,
		uint64(max(res.DurationMs, 0)), boolToTinyInt(res.TimedOut),
		string(checksJSON), string(ownersJSON), res.NotificationDraft,
		actor.ID, nullableUint64Ptr(actorMachineID), ts,
	)
	if err != nil {
		return model.ChangePreflightResult{}, fmt.Errorf("insert change preflight report: %w", err)
	}
	id64, err := insRes.LastInsertId()
	if err != nil || id64 <= 0 {
		return model.ChangePreflightResult{}, fmt.Errorf("change preflight report last insert id: %w", err)
	}
	reportID := uint64(id64)

	auditChanges := []model.AuditChange{
		{Field: "change.id", Operation: model.AuditChangeUpdate, After: res.ChangeRequestID},
		{Field: "preflight.reportId", Operation: model.AuditChangeAdd, After: reportID},
		{Field: "preflight.verdict", Operation: model.AuditChangeAdd, After: res.Verdict},
		{Field: "preflight.hardBlockCount", Operation: model.AuditChangeAdd, After: res.HardBlockCount},
		{Field: "preflight.warningCount", Operation: model.AuditChangeAdd, After: res.WarningCount},
		{Field: "preflight.unknownCount", Operation: model.AuditChangeAdd, After: res.UnknownCount},
		{Field: "preflight.timedOut", Operation: model.AuditChangeAdd, After: res.TimedOut},
	}
	if err := insertOperationalAuditTx(ctx, tx, actor.ID, res.TargetResourceID, "change.preflight_checked", auditChanges); err != nil {
		return model.ChangePreflightResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ChangePreflightResult{}, fmt.Errorf("commit save preflight report tx: %w", err)
	}

	res.ReportID = &reportID
	res.LatestSavedReportID = &reportID
	res.LatestSavedAt = &ts
	actorID := actor.ID
	res.TriggeredByUserID = &actorID
	res.CreatedAt = &ts
	return res, nil
}

func (r *ChangePreflightRepository) ListPreflightHistory(ctx context.Context, changeID uint64, limit int) ([]model.ChangePreflightResult, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT r.id, r.change_request_id, c.change_key, r.change_spec_sha256,
		       r.precheck_id, r.plan_id, r.target_resource_id,
		       COALESCE(NULLIF(res.display_name, ''), res.name),
		       r.verdict, r.hard_block_count, r.warning_count, r.unknown_count,
		       r.duration_ms, r.timed_out, r.checks_json, r.affected_owners_json,
		       r.notification_draft, r.triggered_by_user_id, r.created_at
		FROM change_preflight_reports r
		JOIN change_requests c ON c.id = r.change_request_id
		LEFT JOIN resources res ON res.id = r.target_resource_id
		WHERE r.change_request_id = ?
		ORDER BY r.created_at DESC, r.id DESC
		LIMIT ?
	`, changeID, limit)
	if err != nil {
		return nil, fmt.Errorf("list preflight history: %w", err)
	}
	defer rows.Close()

	items := make([]model.ChangePreflightResult, 0)
	for rows.Next() {
		var (
			reportID                                uint64
			item                                    model.ChangePreflightResult
			specHash                                []byte
			precheckID, planID, targetResID, trigBy sql.Null[uint64]
			targetDispName                          sql.NullString
			timedOutInt                             int
			checksRaw, ownersRaw                    []byte
			createdAt                               time.Time
		)
		if err := rows.Scan(
			&reportID, &item.ChangeRequestID, &item.ChangeKey, &specHash,
			&precheckID, &planID, &targetResID, &targetDispName,
			&item.Verdict, &item.HardBlockCount, &item.WarningCount, &item.UnknownCount,
			&item.DurationMs, &timedOutInt, &checksRaw, &ownersRaw,
			&item.NotificationDraft, &trigBy, &createdAt,
		); err != nil {
			return nil, err
		}
		rid := reportID
		ts := createdAt.UTC()
		item.ReportID = &rid
		item.ChangeSpecSHA256 = hex.EncodeToString(specHash)
		item.PrecheckID = nullUint64ToPtr(precheckID)
		item.PlanID = nullUint64ToPtr(planID)
		item.TargetResourceID = nullUint64ToPtr(targetResID)
		item.TargetDisplayName = nullStringToPtr(targetDispName)
		item.TimedOut = timedOutInt != 0
		item.EvaluatedAt = ts
		item.CreatedAt = &ts
		item.LatestSavedReportID = &rid
		item.LatestSavedAt = &ts
		item.TriggeredByUserID = nullUint64ToPtr(trigBy)
		if len(checksRaw) > 0 {
			_ = json.Unmarshal(checksRaw, &item.Checks)
		}
		if item.Checks == nil {
			item.Checks = []model.ChangePreflightCheckItem{}
		}
		if len(ownersRaw) > 0 {
			_ = json.Unmarshal(ownersRaw, &item.AffectedOwners)
		}
		if item.AffectedOwners == nil {
			item.AffectedOwners = []model.ChangePreflightAffectedOwner{}
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *ChangePreflightRepository) LoadRolloutStageForPreflight(
	ctx context.Context,
	rolloutID uint64,
	stageOrdinal uint32,
) (*service.PreflightRolloutStageContext, error) {
	// Verify parent rollout exists and is visible under live AccessScope.
	runQuery := `SELECT rr.id, rr.owning_team_id FROM sql_rollout_runs rr WHERE rr.id = ?`
	args := []any{rolloutID}
	if scope, hasScope := model.AccessScopeFromContext(ctx); hasScope && !scope.Unrestricted {
		if len(scope.TeamIDs) == 0 {
			return nil, service.ErrSQLRolloutRunNotFound
		}
		runQuery += " AND rr.owning_team_id IN (" + buildInClause(len(scope.TeamIDs)) + ")"
		for _, tid := range scope.TeamIDs {
			args = append(args, tid)
		}
	}
	var runID, owningTeamID uint64
	if err := r.db.QueryRowContext(ctx, runQuery, args...).Scan(&runID, &owningTeamID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrSQLRolloutRunNotFound
		}
		return nil, fmt.Errorf("load rollout run for preflight: %w", err)
	}
	_ = owningTeamID

	rows, err := r.db.QueryContext(ctx, `
		SELECT rt.id, rt.stage_ordinal, rt.target_ordinal, rt.target_resource_id,
		       COALESCE(NULLIF(res.display_name, ''), res.name),
		       res.environment_id, res.owner_id,
		       e.tier, rt.database_name, rt.schema_name, rt.canonical_db_key,
		       rt.exec_credential_id, rt.execution_mode,
		       rt.change_request_id, c.change_key, c.status
		FROM sql_rollout_run_targets rt
		JOIN change_requests c ON c.id = rt.change_request_id
		LEFT JOIN resources res ON res.id = rt.target_resource_id
		LEFT JOIN environments e ON e.id = res.environment_id
		WHERE rt.rollout_run_id = ? AND rt.stage_ordinal = ?
		ORDER BY rt.target_ordinal ASC
	`, rolloutID, stageOrdinal)
	if err != nil {
		return nil, fmt.Errorf("load rollout stage targets for preflight: %w", err)
	}
	defer rows.Close()

	targets := make([]model.SQLRolloutRunTargetView, 0)
	restrictedChanges := make(map[uint64]bool)
	touchesProd := false
	for rows.Next() {
		var (
			t             model.SQLRolloutRunTargetView
			targetDisplay sql.NullString
			resEnvID      sql.Null[uint64]
			resOwnerID    sql.Null[uint64]
			envTier       sql.NullString
			dbName        string
			schemaName    string
		)
		if err := rows.Scan(
			&t.ID, &t.StageOrdinal, &t.TargetOrdinal, &t.TargetResourceID,
			&targetDisplay, &resEnvID, &resOwnerID,
			&envTier, &dbName, &schemaName, &t.CanonicalDBKey,
			&t.ExecCredentialID, &t.ExecutionMode,
			&t.ChangeRequestID, &t.ChangeKey, &t.ChangeStatus,
		); err != nil {
			return nil, err
		}
		t.EnvironmentTier = nullStringToPtr(envTier)
		if !model.IsNonProductionEnvironmentTier(t.EnvironmentTier) {
			touchesProd = true
		}
		// Enforce live resource visibility BEFORE populating TargetDisplayName
		// or DatabaseName so neither success, timeout, nor error paths leak
		// out-of-scope target metadata.
		if liveResourceNameVisible(ctx, resEnvID, resOwnerID) {
			t.TargetDisplayName = targetDisplay.String
			t.DatabaseName = dbName
			t.SchemaName = schemaName
		} else {
			t.TargetDisplayName = ""
			t.DatabaseName = ""
			t.SchemaName = ""
			restrictedChanges[t.ChangeRequestID] = true
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, service.ErrSQLRolloutRunNotFound
	}
	return &service.PreflightRolloutStageContext{
		RolloutRunID:        rolloutID,
		StageOrdinal:        stageOrdinal,
		TouchesProd:         touchesProd,
		Targets:             targets,
		RestrictedChangeIDs: restrictedChanges,
	}, nil
}

// FilterPreflightHistoryVisibility evaluates live AccessScope visibility for
// saved history snapshot identifiers so narrower readers (or readers whose
// scope narrowed after persistence) never receive out-of-scope incident keys,
// execution keys, team/lead names, service names, or target display names.
func (r *ChangePreflightRepository) FilterPreflightHistoryVisibility(
	ctx context.Context,
	req service.PreflightHistoryVisibilityRequest,
) (service.PreflightHistoryVisibilityResult, error) {
	scope, hasScope := model.AccessScopeFromContext(ctx)
	if !hasScope || !scope.IsRestricted() {
		return service.PreflightHistoryVisibilityResult{Restricted: false}, nil
	}
	out := service.PreflightHistoryVisibilityResult{
		Restricted:          true,
		VisibleIncidentKeys: make(map[string]bool),
		VisibleExecKeys:     make(map[string]bool),
		VisibleTeamIDs:      make(map[uint64]bool),
		VisibleTeamServices: make(map[uint64]map[string]bool),
		VisibleTargetIDs:    make(map[uint64]bool),
	}

	if len(req.IncidentKeys) > 0 {
		args := make([]any, 0, len(req.IncidentKeys)+4)
		for _, k := range req.IncidentKeys {
			args = append(args, k)
		}
		q := `SELECT i.incident_key FROM incidents i WHERE i.incident_key IN (` + buildInClause(len(req.IncidentKeys)) + `)`
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "i.scope_environment_id", "i.scope_owner_id", "i.owning_team_id"); restricted {
			q += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return service.PreflightHistoryVisibilityResult{}, fmt.Errorf("filter preflight history incident keys: %w", err)
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				return service.PreflightHistoryVisibilityResult{}, err
			}
			out.VisibleIncidentKeys[k] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return service.PreflightHistoryVisibilityResult{}, err
		}
		_ = rows.Close()
	}

	if len(req.ExecutionKeys) > 0 {
		args := make([]any, 0, len(req.ExecutionKeys)+4)
		for _, k := range req.ExecutionKeys {
			args = append(args, k)
		}
		q := `
			SELECT e.execution_key
			FROM change_sql_executions e
			JOIN change_requests c ON c.id = e.change_request_id
			WHERE e.execution_key IN (` + buildInClause(len(req.ExecutionKeys)) + `)
		`
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
			q += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return service.PreflightHistoryVisibilityResult{}, fmt.Errorf("filter preflight history execution keys: %w", err)
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				return service.PreflightHistoryVisibilityResult{}, err
			}
			out.VisibleExecKeys[k] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return service.PreflightHistoryVisibilityResult{}, err
		}
		_ = rows.Close()
	}

	if len(req.TargetResourceIDs) > 0 {
		args := make([]any, 0, len(req.TargetResourceIDs)+4)
		for _, id := range req.TargetResourceIDs {
			args = append(args, id)
		}
		q := `SELECT r.id FROM resources r WHERE r.id IN (` + buildInClause(len(req.TargetResourceIDs)) + `)`
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			q += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return service.PreflightHistoryVisibilityResult{}, fmt.Errorf("filter preflight history target resources: %w", err)
		}
		for rows.Next() {
			var id uint64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return service.PreflightHistoryVisibilityResult{}, err
			}
			out.VisibleTargetIDs[id] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return service.PreflightHistoryVisibilityResult{}, err
		}
		_ = rows.Close()
	}

	if len(req.TeamIDs) > 0 {
		for _, tid := range req.TeamIDs {
			if scope.HasTeam(tid) {
				out.VisibleTeamIDs[tid] = true
			}
		}
		args := make([]any, 0, len(req.TeamIDs)+4)
		for _, tid := range req.TeamIDs {
			args = append(args, tid)
		}
		q := `
			SELECT t.id, r.name, COALESCE(r.display_name, '')
			FROM teams t
			JOIN resources r ON r.owner_id = t.owner_id AND r.archived_at IS NULL AND r.resource_type = 'service'
			WHERE t.archived_at IS NULL
			  AND t.id IN (` + buildInClause(len(req.TeamIDs)) + `)
		`
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			q += " AND (" + pred + ")"
			args = append(args, predArgs...)
		}
		rows, err := r.db.QueryContext(ctx, q, args...)
		if err != nil {
			return service.PreflightHistoryVisibilityResult{}, fmt.Errorf("filter preflight history teams/services: %w", err)
		}
		for rows.Next() {
			var (
				tid      uint64
				name     string
				dispName string
			)
			if err := rows.Scan(&tid, &name, &dispName); err != nil {
				_ = rows.Close()
				return service.PreflightHistoryVisibilityResult{}, err
			}
			out.VisibleTeamIDs[tid] = true
			if out.VisibleTeamServices[tid] == nil {
				out.VisibleTeamServices[tid] = make(map[string]bool)
			}
			if clean := strings.ToLower(service.SanitizePreflightDisplayText(name)); clean != "" {
				out.VisibleTeamServices[tid][clean] = true
			}
			if clean := strings.ToLower(service.SanitizePreflightDisplayText(dispName)); clean != "" {
				out.VisibleTeamServices[tid][clean] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return service.PreflightHistoryVisibilityResult{}, err
		}
		_ = rows.Close()
	}

	return out, nil
}

var (
	_ service.ChangePreflightRepository        = (*ChangePreflightRepository)(nil)
	_ service.PreflightHistoryVisibilityFilter = (*ChangePreflightRepository)(nil)
)
