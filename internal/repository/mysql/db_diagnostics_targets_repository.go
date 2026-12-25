package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func (r *DBDiagnosticsRepository) GetLiveResourceInfo(ctx context.Context, resourceID uint64) (*service.DBDiagLiveResourceInfo, error) {
	var info service.DBDiagLiveResourceInfo
	var archivedAt sql.NullTime
	var ownerID, teamID sql.Null[uint64]
	var profEngine, profHost sql.NullString
	var profPort sql.NullInt64
	err := r.db.QueryRowContext(ctx, `
		select r.id, r.name, r.resource_type, r.archived_at,
		       r.environment_id, e.name, e.slug, e.tier, r.owner_id,
		       (select t.id from teams t where t.owner_id = r.owner_id and t.archived_at is null order by t.id asc limit 1),
		       p.engine, p.host, p.port
		from resources r
		join environments e on e.id = r.environment_id
		left join resource_profiles_database_instance p on p.resource_id = r.id
		where r.id = ?
	`, resourceID).Scan(
		&info.ResourceID, &info.ResourceName, &info.ResourceType, &archivedAt,
		&info.EnvironmentID, &info.EnvironmentName, &info.EnvironmentSlug, &info.EnvironmentTier, &ownerID, &teamID,
		&profEngine, &profHost, &profPort,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get live database resource info: %w", err)
	}
	info.Archived = archivedAt.Valid
	info.OwnerID = nullUint64ToPtr(ownerID)
	info.OwningTeamID = nullUint64ToPtr(teamID)
	if profEngine.Valid {
		info.ProfileEngine = profEngine.String
	}
	if profHost.Valid {
		info.ProfileHost = profHost.String
	}
	if profPort.Valid {
		info.ProfilePort = int(profPort.Int64)
	}
	return &info, nil
}

const dbDiagTargetSelectCols = `
	t.id, t.resource_id, r.name, r.environment_id, e.name, e.tier,
	t.target_generation, t.engine, t.bound_host, t.bound_port,
	t.diag_credential_id, dc.name, t.remediation_credential_id, rc.name,
	t.monitored_replica_resource_ids_json, t.ticdc_config_json, t.binlog_server_config_json,
	t.thresholds_json, t.auto_incident_enabled, t.enabled, t.version,
	t.created_by_user_id, t.updated_by_user_id, t.created_at, t.updated_at
`

const dbDiagTargetFrom = `
	from db_diagnostic_targets t
	join resources r on r.id = t.resource_id
	join environments e on e.id = r.environment_id
	join db_diagnostic_credentials dc on dc.id = t.diag_credential_id
	left join db_diagnostic_credentials rc on rc.id = t.remediation_credential_id
`

func (r *DBDiagnosticsRepository) ListTargets(ctx context.Context) ([]model.DBDiagTarget, error) {
	rows, err := r.db.QueryContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` order by r.name asc, t.id asc`)
	if err != nil {
		return nil, fmt.Errorf("list db diagnostic targets: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBDiagTarget, 0)
	for rows.Next() {
		t, scanErr := scanDBDiagTarget(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

func (r *DBDiagnosticsRepository) GetTargetByID(ctx context.Context, id uint64) (*model.DBDiagTarget, error) {
	t, err := scanDBDiagTarget(r.db.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrDBDiagTargetNotFound
		}
		return nil, fmt.Errorf("get db diagnostic target: %w", err)
	}
	return &t, nil
}

func (r *DBDiagnosticsRepository) GetTargetWithLiveStateByResourceID(ctx context.Context, resourceID uint64) (*service.DBDiagTargetWithLiveState, error) {
	whereClause := "where t.resource_id = ?"
	args := []any{resourceID}
	if scopeSQL, scopeArgs, applied := accessScopePredicate(ctx, "r"); applied {
		whereClause += " and " + scopeSQL
		args = append(args, scopeArgs...)
	}

	target, err := scanDBDiagTarget(r.db.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` `+whereClause, args...))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get db diagnostic target by resource: %w", err)
	}
	live, err := r.GetLiveResourceInfo(ctx, resourceID)
	if err != nil {
		return nil, err
	}
	if live == nil {
		return nil, nil
	}
	cred, err := r.GetCredentialByID(ctx, target.DiagCredentialID)
	if err != nil {
		return nil, err
	}
	var remCred *model.DBDiagCredentialRecord
	if target.RemediationCredentialID != nil && *target.RemediationCredentialID > 0 {
		rc, rErr := r.GetCredentialByID(ctx, *target.RemediationCredentialID)
		if rErr != nil {
			return nil, rErr
		}
		remCred = rc
	}
	return &service.DBDiagTargetWithLiveState{
		Target:   target,
		Live:     *live,
		DiagCred: *cred,
		RemCred:  remCred,
	}, nil
}

func allocateNextTargetGenerationTx(
	ctx context.Context,
	tx *sql.Tx,
	resourceID, minFloor uint64,
	nowUTC time.Time,
) (uint64, error) {
	if _, err := tx.ExecContext(ctx, `
		insert into db_diagnostic_target_generations (resource_id, last_generation, updated_at)
		values (?, ?, ?)
		on duplicate key update
			last_generation = greatest(last_generation, ?) + 1,
			updated_at = ?
	`, resourceID, minFloor+1, nowUTC, minFloor, nowUTC); err != nil {
		return 0, fmt.Errorf("allocate db diagnostic target generation: %w", err)
	}
	var nextGen uint64
	if err := tx.QueryRowContext(ctx, `
		select last_generation
		from db_diagnostic_target_generations
		where resource_id = ?
		for update
	`, resourceID).Scan(&nextGen); err != nil {
		return 0, fmt.Errorf("read allocated db diagnostic target generation: %w", err)
	}
	return nextGen, nil
}

func (r *DBDiagnosticsRepository) CreateTargetWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBDiagTarget,
	now time.Time,
) (model.DBDiagTarget, error) {
	replicasArg, ticdcArg, binlogArg, threshRaw, err := marshalTargetJSONFields(rec)
	if err != nil {
		return model.DBDiagTarget{}, err
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("begin create db diag target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Serialize monitored-replica topology mutations with cluster maintenance lock
	// admissions by locking affected resource rows in ascending ID order first.
	if err := lockResourcesAscendingForUpdateTx(ctx, tx, deduplicateAndSortResourceIDs(rec.ResourceID, rec.MonitoredReplicaResourceIDs)); err != nil {
		return model.DBDiagTarget{}, err
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	nextGen, err := allocateNextTargetGenerationTx(ctx, tx, rec.ResourceID, 0, nowUTC)
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	res, err := tx.ExecContext(ctx, `
		insert into db_diagnostic_targets (
			resource_id, target_generation, engine, bound_host, bound_port,
			diag_credential_id, remediation_credential_id,
			monitored_replica_resource_ids_json, ticdc_config_json, binlog_server_config_json,
			thresholds_json, auto_incident_enabled, enabled, version,
			created_by_user_id, created_at, updated_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`, rec.ResourceID, nextGen, rec.Engine, rec.BoundHost, rec.BoundPort,
		rec.DiagCredentialID, nullableUint64Ptr(rec.RemediationCredentialID),
		replicasArg, ticdcArg, binlogArg, string(threshRaw),
		boolToTinyInt(rec.AutoIncidentEnabled), boolToTinyInt(rec.Enabled),
		actorUserID, nowUTC, nowUTC)
	if err != nil {
		if mapped := classifyDBDiagError(err); mapped != nil {
			return model.DBDiagTarget{}, mapped
		}
		return model.DBDiagTarget{}, fmt.Errorf("insert db diagnostic target: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	targetID := uint64(id64)

	resIDCopy := rec.ResourceID
	changes := []model.AuditChange{
		{Field: "dbDiagTarget.id", Operation: model.AuditChangeAdd, After: targetID},
		{Field: "dbDiagTarget.resourceId", Operation: model.AuditChangeAdd, After: rec.ResourceID},
		{Field: "dbDiagTarget.targetGeneration", Operation: model.AuditChangeAdd, After: nextGen},
		{Field: "dbDiagTarget.engine", Operation: model.AuditChangeAdd, After: rec.Engine},
		{Field: "dbDiagTarget.boundHost", Operation: model.AuditChangeAdd, After: rec.BoundHost},
		{Field: "dbDiagTarget.boundPort", Operation: model.AuditChangeAdd, After: rec.BoundPort},
		{Field: "dbDiagTarget.diagCredentialId", Operation: model.AuditChangeAdd, After: rec.DiagCredentialID},
		{Field: "dbDiagTarget.enabled", Operation: model.AuditChangeAdd, After: rec.Enabled},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "db_diag.target.created", changes); err != nil {
		return model.DBDiagTarget{}, err
	}

	created, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ?`, targetID))
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("commit create db diag target tx: %w", err)
	}
	return created, nil
}

func (r *DBDiagnosticsRepository) UpdateTargetWithAudit(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBDiagTarget,
	bumpGeneration bool,
	loadedVersion uint64,
	expectedVersion *uint64,
	now time.Time,
) (model.DBDiagTarget, error) {
	replicasArg, ticdcArg, binlogArg, threshRaw, err := marshalTargetJSONFields(rec)
	if err != nil {
		return model.DBDiagTarget{}, err
	}

	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		updated, err := r.updateTargetWithAuditOnce(ctx, actorUserID, rec, replicasArg, ticdcArg, binlogArg, threshRaw, bumpGeneration, loadedVersion, expectedVersion, now)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return updated, err
	}
	return model.DBDiagTarget{}, service.ErrDBDiagTargetConflict
}

func (r *DBDiagnosticsRepository) updateTargetWithAuditOnce(
	ctx context.Context,
	actorUserID uint64,
	rec model.DBDiagTarget,
	replicasArg, ticdcArg, binlogArg any,
	threshRaw []byte,
	bumpGeneration bool,
	loadedVersion uint64,
	expectedVersion *uint64,
	now time.Time,
) (model.DBDiagTarget, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("begin update db diag target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	peekCur, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ?`, rec.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBDiagTarget{}, service.ErrDBDiagTargetNotFound
		}
		return model.DBDiagTarget{}, err
	}
	affectedIDs := deduplicateAndSortResourceIDs(peekCur.ResourceID, append(append([]uint64(nil), peekCur.MonitoredReplicaResourceIDs...), rec.MonitoredReplicaResourceIDs...))
	if err := lockResourcesAscendingForUpdateTx(ctx, tx, affectedIDs); err != nil {
		return model.DBDiagTarget{}, err
	}

	cur, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ? for update of t`, rec.ID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.DBDiagTarget{}, service.ErrDBDiagTargetNotFound
		}
		return model.DBDiagTarget{}, err
	}
	curAffected := deduplicateAndSortResourceIDs(cur.ResourceID, append(append([]uint64(nil), cur.MonitoredReplicaResourceIDs...), rec.MonitoredReplicaResourceIDs...))
	if !slices.Equal(affectedIDs, curAffected) {
		return model.DBDiagTarget{}, errClusterScopeChanged
	}
	if cur.Version != loadedVersion || (expectedVersion != nil && cur.Version != *expectedVersion) {
		return model.DBDiagTarget{}, service.ErrDBDiagTargetConflict
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	nextGen := cur.TargetGeneration
	if bumpGeneration {
		nextGen, err = allocateNextTargetGenerationTx(ctx, tx, cur.ResourceID, cur.TargetGeneration, nowUTC)
		if err != nil {
			return model.DBDiagTarget{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		update db_diagnostic_targets
		set target_generation = ?, bound_host = ?, bound_port = ?,
		    diag_credential_id = ?, remediation_credential_id = ?,
		    monitored_replica_resource_ids_json = ?, ticdc_config_json = ?, binlog_server_config_json = ?,
		    thresholds_json = ?, auto_incident_enabled = ?, enabled = ?,
		    version = version + 1, updated_by_user_id = ?, updated_at = ?
		where id = ?
	`, nextGen, rec.BoundHost, rec.BoundPort,
		rec.DiagCredentialID, nullableUint64Ptr(rec.RemediationCredentialID),
		replicasArg, ticdcArg, binlogArg, string(threshRaw),
		boolToTinyInt(rec.AutoIncidentEnabled), boolToTinyInt(rec.Enabled),
		actorUserID, nowUTC, cur.ID); err != nil {
		if mapped := classifyDBDiagError(err); mapped != nil {
			return model.DBDiagTarget{}, mapped
		}
		return model.DBDiagTarget{}, fmt.Errorf("update db diagnostic target: %w", err)
	}

	resIDCopy := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "dbDiagTarget.id", Operation: model.AuditChangeUpdate, After: cur.ID},
		{Field: "dbDiagTarget.targetGeneration", Operation: model.AuditChangeUpdate, Before: cur.TargetGeneration, After: nextGen},
		{Field: "dbDiagTarget.boundHost", Operation: model.AuditChangeUpdate, Before: cur.BoundHost, After: rec.BoundHost},
		{Field: "dbDiagTarget.boundPort", Operation: model.AuditChangeUpdate, Before: cur.BoundPort, After: rec.BoundPort},
		{Field: "dbDiagTarget.diagCredentialId", Operation: model.AuditChangeUpdate, Before: cur.DiagCredentialID, After: rec.DiagCredentialID},
		{Field: "dbDiagTarget.enabled", Operation: model.AuditChangeUpdate, Before: cur.Enabled, After: rec.Enabled},
		{Field: "dbDiagTarget.version", Operation: model.AuditChangeUpdate, Before: cur.Version, After: cur.Version + 1},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "db_diag.target.updated", changes); err != nil {
		return model.DBDiagTarget{}, err
	}

	updated, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ?`, cur.ID))
	if err != nil {
		return model.DBDiagTarget{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBDiagTarget{}, fmt.Errorf("commit update db diag target tx: %w", err)
	}
	return updated, nil
}

func (r *DBDiagnosticsRepository) DeleteTargetWithAudit(ctx context.Context, actorUserID, id uint64) error {
	for attempt := 0; attempt < maxClusterScopeLockRetries; attempt++ {
		err := r.deleteTargetWithAuditOnce(ctx, actorUserID, id)
		if errors.Is(err, errClusterScopeChanged) {
			continue
		}
		return err
	}
	return service.ErrDBDiagTargetConflict
}

func (r *DBDiagnosticsRepository) deleteTargetWithAuditOnce(ctx context.Context, actorUserID, id uint64) error {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin delete db diag target tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	peekCur, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBDiagTargetNotFound
		}
		return err
	}
	affectedIDs := deduplicateAndSortResourceIDs(peekCur.ResourceID, peekCur.MonitoredReplicaResourceIDs)
	if err := lockResourcesAscendingForUpdateTx(ctx, tx, affectedIDs); err != nil {
		return err
	}

	cur, err := scanDBDiagTarget(tx.QueryRowContext(ctx, `select `+dbDiagTargetSelectCols+dbDiagTargetFrom+` where t.id = ? for update of t`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.ErrDBDiagTargetNotFound
		}
		return err
	}
	if !slices.Equal(affectedIDs, deduplicateAndSortResourceIDs(cur.ResourceID, cur.MonitoredReplicaResourceIDs)) {
		return errClusterScopeChanged
	}
	if _, err := tx.ExecContext(ctx, `delete from db_diagnostic_targets where id = ?`, cur.ID); err != nil {
		return fmt.Errorf("delete db diagnostic target: %w", err)
	}
	resIDCopy := cur.ResourceID
	changes := []model.AuditChange{
		{Field: "dbDiagTarget.id", Operation: model.AuditChangeRemove, Before: cur.ID},
		{Field: "dbDiagTarget.resourceId", Operation: model.AuditChangeRemove, Before: cur.ResourceID},
	}
	if err := insertOperationalAuditTx(ctx, tx, actorUserID, &resIDCopy, "db_diag.target.deleted", changes); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordOverviewSnapshot serializes deadlock-delta baseline resolution and
// snapshot insertion under a short FOR UPDATE lock on db_diagnostic_targets
// strictly AFTER remote collection completes. If the binding was deleted or
// moved to a newer generation while collection was in flight, it skips
// persistence cleanly (StaleBinding=true) without mixing histories.
func (r *DBDiagnosticsRepository) RecordOverviewSnapshot(
	ctx context.Context,
	snap service.DBDiagOverviewSnapshotWrite,
) (service.DBDiagOverviewSnapshotWriteResult, error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("begin record db diagnostic snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var lockedGen uint64
	if err := tx.QueryRowContext(ctx, `
		select target_generation
		from db_diagnostic_targets
		where resource_id = ?
		for update
	`, snap.ResourceID).Scan(&lockedGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.DBDiagOverviewSnapshotWriteResult{
				Persisted:    false,
				StaleBinding: true,
				Status:       snap.Status,
			}, nil
		}
		return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("lock db diagnostic target for snapshot: %w", err)
	}
	if lockedGen != snap.ExpectedGeneration {
		return service.DBDiagOverviewSnapshotWriteResult{
			Persisted:    false,
			StaleBinding: true,
			Status:       snap.Status,
		}, nil
	}

	capturedAt := snap.CapturedAt.UTC().Truncate(time.Microsecond)
	if capturedAt.IsZero() {
		capturedAt = time.Now().UTC().Truncate(time.Microsecond)
	}

	var delta *uint64
	if snap.DeadlockTotal != nil {
		measuredTime := capturedAt
		if snap.DeadlockMeasuredAt != nil && !snap.DeadlockMeasuredAt.IsZero() {
			measuredTime = snap.DeadlockMeasuredAt.UTC().Truncate(time.Microsecond)
		}
		measuredAtStr := service.FormatDBDiagMeasuredAt(measuredTime)

		const measurableDeadlockFilter = `
			and json_type(json_extract(summary_json, '$.deadlockTotal')) in ('INTEGER', 'UNSIGNED INTEGER')
			and json_type(json_extract(summary_json, '$.deadlockMeasuredAt')) = 'STRING'
		`
		const measuredAtExpr = `json_unquote(json_extract(summary_json, '$.deadlockMeasuredAt')) collate utf8mb4_0900_bin`

		// Both hasNewer and priorBaseline apply the EXACT same measurable-row
		// eligibility predicate and order strictly by target-server measurement
		// time (summary_json.deadlockMeasuredAt) so non-measurable snapshots
		// (unreachable/disabled) never suppress deltas and reversed request vs
		// measurement interleavings never double-count or fabricate resets.
		var hasNewer bool
		if err := tx.QueryRowContext(ctx, `
			select exists(
				select 1
				from db_diagnostic_snapshots
				where resource_id = ? and target_generation = ?
				`+measurableDeadlockFilter+`
				  and `+measuredAtExpr+` > ?
				limit 1
			)
		`, snap.ResourceID, lockedGen, measuredAtStr).Scan(&hasNewer); err != nil {
			return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("check newer measurable db diagnostic snapshots: %w", err)
		}
		if !hasNewer {
			var prevSummaryRaw []byte
			prevErr := tx.QueryRowContext(ctx, `
				select summary_json
				from db_diagnostic_snapshots
				where resource_id = ? and target_generation = ?
				`+measurableDeadlockFilter+`
				  and `+measuredAtExpr+` <= ?
				order by `+measuredAtExpr+` desc, id desc
				limit 1
			`, snap.ResourceID, lockedGen, measuredAtStr).Scan(&prevSummaryRaw)
			if prevErr != nil && !errors.Is(prevErr, sql.ErrNoRows) {
				return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("read prior deadlock baseline snapshot: %w", prevErr)
			}
			if prevErr == nil {
				var curResetStr string
				if snap.DeadlockStatsResetAt != nil && !snap.DeadlockStatsResetAt.IsZero() {
					curResetStr = service.FormatDBDiagMeasuredAt(*snap.DeadlockStatsResetAt)
				}
				prevResetStr := service.ExtractDeadlockStatsResetAtFromSummary(prevSummaryRaw)
				if curResetStr == prevResetStr {
					if prevTotal, _, ok := service.ExtractDeadlockMeasurementFromSummary(prevSummaryRaw); ok && *snap.DeadlockTotal >= prevTotal {
						d := *snap.DeadlockTotal - prevTotal
						delta = &d
					}
				}
			}
		}
	}

	finalStatus := snap.Status
	finalSummary := snap.SummaryJSON
	if snap.FinalizeWithDelta != nil {
		finalStatus, finalSummary = snap.FinalizeWithDelta(delta)
	}
	if strings.TrimSpace(finalSummary) == "" {
		finalSummary = "{}"
	}

	res, err := tx.ExecContext(ctx, `
		insert into db_diagnostic_snapshots (
			resource_id, target_generation, engine, server_flavor, captured_at, status,
			active_sessions, blocked_sessions, max_lock_wait_ms, max_trx_age_sec,
			replication_lag_ms, deadlock_delta, pg_xid_freeze_ratio_pct, pg_inactive_slot_count,
			summary_json, error_code
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, snap.ResourceID, lockedGen, snap.Engine, snap.ServerFlavor, capturedAt, finalStatus,
		nullableUint64MetricPtr(snap.ActiveSessions), nullableUint64MetricPtr(snap.BlockedSessions),
		nullableUint64MetricPtr(snap.MaxLockWaitMs), nullableUint64MetricPtr(snap.MaxTrxAgeSec),
		nullableInt64Ptr(snap.ReplicationLagMs), nullableUint64MetricPtr(delta),
		nullableFloat64Ptr(snap.PGXIDFreezeRatioPct), nullableUint64MetricPtr(snap.PGInactiveSlotCount),
		finalSummary, nullableStringPtr(snap.ErrorCode))
	if err != nil {
		return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("insert db diagnostic snapshot: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return service.DBDiagOverviewSnapshotWriteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return service.DBDiagOverviewSnapshotWriteResult{}, fmt.Errorf("commit db diagnostic snapshot tx: %w", err)
	}
	return service.DBDiagOverviewSnapshotWriteResult{
		ID:            uint64(id64),
		Persisted:     true,
		StaleBinding:  false,
		Status:        finalStatus,
		DeadlockDelta: delta,
	}, nil
}

func (r *DBDiagnosticsRepository) ListSnapshots(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	page, pageSize int,
) ([]model.DBDiagSnapshotRecord, int, error) {
	var total int
	if err := r.db.QueryRowContext(ctx, `
		select count(*)
		from db_diagnostic_snapshots
		where resource_id = ? and target_generation = ?
	`, resourceID, targetGeneration).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count db diagnostic snapshots: %w", err)
	}

	offset := (page - 1) * pageSize
	rows, err := r.db.QueryContext(ctx, `
		select id, resource_id, target_generation, engine, server_flavor, captured_at, status,
		       active_sessions, blocked_sessions, max_lock_wait_ms, max_trx_age_sec,
		       replication_lag_ms, deadlock_delta, pg_xid_freeze_ratio_pct, pg_inactive_slot_count,
		       summary_json, error_code
		from db_diagnostic_snapshots
		where resource_id = ? and target_generation = ?
		order by captured_at desc, id desc
		limit ? offset ?
	`, resourceID, targetGeneration, pageSize, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list db diagnostic snapshots: %w", err)
	}
	defer rows.Close()

	items := make([]model.DBDiagSnapshotRecord, 0)
	for rows.Next() {
		rec, scanErr := scanDBDiagSnapshot(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, rec)
	}
	return items, total, rows.Err()
}

func marshalTargetJSONFields(rec model.DBDiagTarget) (replicasArg, ticdcArg, binlogArg any, threshRaw []byte, err error) {
	if len(rec.MonitoredReplicaResourceIDs) > 0 {
		raw, mErr := json.Marshal(rec.MonitoredReplicaResourceIDs)
		if mErr != nil {
			return nil, nil, nil, nil, fmt.Errorf("marshal monitored replica ids: %w", mErr)
		}
		replicasArg = string(raw)
	}
	if len(rec.TiCDCConfig) > 0 {
		ticdcArg = string(rec.TiCDCConfig)
	}
	if len(rec.BinlogServerConfig) > 0 {
		binlogArg = string(rec.BinlogServerConfig)
	}
	threshRaw, err = json.Marshal(rec.Thresholds)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("marshal diagnostic thresholds: %w", err)
	}
	return replicasArg, ticdcArg, binlogArg, threshRaw, nil
}

func scanDBDiagTarget(s alertRowScanner) (model.DBDiagTarget, error) {
	var t model.DBDiagTarget
	var remCredID sql.Null[uint64]
	var remCredName sql.NullString
	var replicasRaw, ticdcRaw, binlogRaw, threshRaw []byte
	var autoIncInt, enabledInt int
	var updatedBy sql.Null[uint64]
	if err := s.Scan(
		&t.ID, &t.ResourceID, &t.ResourceName, &t.EnvironmentID, &t.EnvironmentName, &t.EnvironmentTier,
		&t.TargetGeneration, &t.Engine, &t.BoundHost, &t.BoundPort,
		&t.DiagCredentialID, &t.DiagCredentialName, &remCredID, &remCredName,
		&replicasRaw, &ticdcRaw, &binlogRaw,
		&threshRaw, &autoIncInt, &enabledInt, &t.Version,
		&t.CreatedByUserID, &updatedBy, &t.CreatedAt, &t.UpdatedAt,
	); err != nil {
		return model.DBDiagTarget{}, err
	}
	t.RemediationCredentialID = nullUint64ToPtr(remCredID)
	t.RemediationCredentialName = nullStringToPtr(remCredName)
	t.MonitoredReplicaResourceIDs = []uint64{}
	if len(replicasRaw) > 0 {
		_ = json.Unmarshal(replicasRaw, &t.MonitoredReplicaResourceIDs)
		if t.MonitoredReplicaResourceIDs == nil {
			t.MonitoredReplicaResourceIDs = []uint64{}
		}
	}
	if len(ticdcRaw) > 0 {
		t.TiCDCConfig = json.RawMessage(append([]byte(nil), ticdcRaw...))
	}
	if len(binlogRaw) > 0 {
		t.BinlogServerConfig = json.RawMessage(append([]byte(nil), binlogRaw...))
	}
	t.Thresholds = model.DefaultDBDiagThresholds()
	if len(threshRaw) > 0 {
		_ = json.Unmarshal(threshRaw, &t.Thresholds)
	}
	t.AutoIncidentEnabled = autoIncInt != 0
	t.Enabled = enabledInt != 0
	t.UpdatedByUserID = nullUint64ToPtr(updatedBy)
	t.CreatedAt = t.CreatedAt.UTC()
	t.UpdatedAt = t.UpdatedAt.UTC()
	return t, nil
}

func scanDBDiagSnapshot(s alertRowScanner) (model.DBDiagSnapshotRecord, error) {
	var rec model.DBDiagSnapshotRecord
	var active, blocked, maxWait, maxTrx, deadlocks, pgSlots sql.Null[uint64]
	var repLag sql.NullInt64
	var pgXid sql.NullFloat64
	var summaryRaw []byte
	var errCode sql.NullString
	if err := s.Scan(
		&rec.ID, &rec.ResourceID, &rec.TargetGeneration, &rec.Engine, &rec.ServerFlavor, &rec.CapturedAt, &rec.Status,
		&active, &blocked, &maxWait, &maxTrx, &repLag, &deadlocks, &pgXid, &pgSlots,
		&summaryRaw, &errCode,
	); err != nil {
		return model.DBDiagSnapshotRecord{}, err
	}
	rec.CapturedAt = rec.CapturedAt.UTC()
	rec.ActiveSessions = nullUint64ToPtr(active)
	rec.BlockedSessions = nullUint64ToPtr(blocked)
	rec.MaxLockWaitMs = nullUint64ToPtr(maxWait)
	rec.MaxTrxAgeSec = nullUint64ToPtr(maxTrx)
	if repLag.Valid {
		v := repLag.Int64
		rec.ReplicationLagMs = &v
	}
	rec.DeadlockDelta = nullUint64ToPtr(deadlocks)
	if pgXid.Valid {
		v := pgXid.Float64
		rec.PGXIDFreezeRatioPct = &v
	}
	rec.PGInactiveSlotCount = nullUint64ToPtr(pgSlots)
	if len(summaryRaw) > 0 {
		rec.SummaryJSON = json.RawMessage(append([]byte(nil), summaryRaw...))
	} else {
		rec.SummaryJSON = json.RawMessage("{}")
	}
	rec.ErrorCode = nullStringToPtr(errCode)
	return rec, nil
}
