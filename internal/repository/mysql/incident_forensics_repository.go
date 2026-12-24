package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	maxForensicsHistoryRows       = 20
	maxCorrelatedChangesPerSource = 10
	maxCorrelatedChangesTotal     = 15
)

// IncidentForensicsRepository persists immutable incident_forensics_snapshots,
// handles cross-replica cooldown lookups, writes forensics_captured timeline
// events, and queries scoped correlated 24h changes/rollouts/deployments/executions.
type IncidentForensicsRepository struct {
	db *sql.DB
}

// NewIncidentForensicsRepository constructs a MySQL-backed IncidentForensicsRepository.
func NewIncidentForensicsRepository(db *sql.DB) *IncidentForensicsRepository {
	return &IncidentForensicsRepository{db: db}
}

const forensicsSnapshotSelectCols = `
	id, incident_id, alert_id, resource_id, target_generation, engine,
	trigger_source, capture_status, captured_at, is_clone, source_captured_at, capture_duration_ms,
	summary_headline, primary_root_cause_code, primary_confidence,
	rca_conclusions_json, snapshot_json, error_code, error_summary, created_by_user_id
`

// GetIncidentForForensics loads the incident enforcing live AccessScope via
// denormalized scope columns (matching IncidentRepository.GetIncidentByID).
func (r *IncidentForensicsRepository) GetIncidentForForensics(ctx context.Context, incidentID uint64) (*model.Incident, error) {
	incRepo := NewIncidentRepository(r.db)
	return incRepo.GetIncidentByID(ctx, incidentID)
}

// GetIncidentResourceSummary loads live CMDB resource metadata strictly inside
// the caller's live AccessScope (returns nil when out-of-scope or archived).
func (r *IncidentForensicsRepository) GetIncidentResourceSummary(ctx context.Context, resourceID uint64) (*model.IncidentResourceSummary, error) {
	incRepo := NewIncidentRepository(r.db)
	return incRepo.GetIncidentResourceSummary(ctx, resourceID)
}

// FindRecentReusableSnapshot returns the most recent non-clone succeeded or
// partial forensics snapshot for (resourceID, targetGeneration) whose original
// measurement timestamp (source_captured_at, fallback captured_at) is >= since.
// Clones (is_clone = 1) are strictly excluded so cooldown windows never renew.
func (r *IncidentForensicsRepository) FindRecentReusableSnapshot(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	since time.Time,
) (*model.IncidentForensicsSnapshot, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return nil, nil
	}
	row := r.db.QueryRowContext(ctx, `
		select `+forensicsSnapshotSelectCols+`
		from incident_forensics_snapshots
		where resource_id = ?
		  and target_generation = ?
		  and is_clone = 0
		  and capture_status in ('succeeded', 'partial')
		  and coalesce(source_captured_at, captured_at) >= ?
		order by coalesce(source_captured_at, captured_at) desc, id desc
		limit 1
	`, resourceID, targetGeneration, since.UTC().Truncate(time.Microsecond))
	snap, err := scanForensicsSnapshot(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("find recent reusable forensics snapshot: %w", err)
	}
	return &snap, nil
}

// AcquireForensicsCaptureClaim atomically acquires a short-lived cross-replica
// mutual-exclusion lease for (resourceID, targetGeneration) before any target
// database network I/O begins. Inside the short transaction it locks the live
// db_diagnostic_targets row FOR SHARE and strictly rejects any stale caller
// whose targetGeneration does not match the active target_generation, ensuring
// a delayed old-generation request can never displace a newer generation's lease.
func (r *IncidentForensicsRepository) AcquireForensicsCaptureClaim(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	claimToken string,
	now time.Time,
	ttl time.Duration,
) (bool, error) {
	if resourceID == 0 || targetGeneration == 0 || strings.TrimSpace(claimToken) == "" {
		return false, nil
	}
	if ttl <= 0 {
		ttl = 8 * time.Second
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	expiresUTC := nowUTC.Add(ttl).Truncate(time.Microsecond)

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, fmt.Errorf("begin forensics claim tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Lock the live target row FOR SHARE so a concurrent rebind cannot advance
	// target_generation mid-claim, and reject any stale-generation caller before
	// touching incident_forensics_capture_claims.
	var activeGen uint64
	if err := tx.QueryRowContext(ctx, `
		select target_generation
		from db_diagnostic_targets
		where resource_id = ?
		for share
	`, resourceID).Scan(&activeGen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("lock diagnostic target for forensics capture claim: %w", err)
	}
	if activeGen != targetGeneration {
		return false, nil
	}

	res, err := tx.ExecContext(ctx, `
		insert ignore into incident_forensics_capture_claims (
			resource_id, target_generation, claim_token, claimed_at, expires_at
		) values (?, ?, ?, ?, ?)
	`, resourceID, targetGeneration, claimToken, nowUTC, expiresUTC)
	if err != nil {
		return false, fmt.Errorf("insert forensics capture claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit forensics capture claim: %w", err)
		}
		return true, nil
	}

	var (
		existingGen uint64
		expiresAt   time.Time
	)
	selErr := tx.QueryRowContext(ctx, `
		select target_generation, expires_at
		from incident_forensics_capture_claims
		where resource_id = ?
		for update
	`, resourceID).Scan(&existingGen, &expiresAt)
	if selErr != nil {
		if errors.Is(selErr, sql.ErrNoRows) {
			retryRes, retryErr := tx.ExecContext(ctx, `
				insert ignore into incident_forensics_capture_claims (
					resource_id, target_generation, claim_token, claimed_at, expires_at
				) values (?, ?, ?, ?, ?)
			`, resourceID, targetGeneration, claimToken, nowUTC, expiresUTC)
			if retryErr != nil {
				return false, fmt.Errorf("retry insert forensics capture claim: %w", retryErr)
			}
			if n, _ := retryRes.RowsAffected(); n == 1 {
				if err := tx.Commit(); err != nil {
					return false, fmt.Errorf("commit retried forensics capture claim: %w", err)
				}
				return true, nil
			}
			return false, nil
		}
		return false, fmt.Errorf("lock forensics capture claim: %w", selErr)
	}

	// Only the verified active generation (targetGeneration == activeGen) reaches
	// here, so existingGen != targetGeneration strictly means an obsolete lease.
	if !expiresAt.UTC().After(nowUTC) || existingGen != activeGen {
		if _, err := tx.ExecContext(ctx, `
			update incident_forensics_capture_claims
			set target_generation = ?, claim_token = ?, claimed_at = ?, expires_at = ?
			where resource_id = ?
		`, targetGeneration, claimToken, nowUTC, expiresUTC, resourceID); err != nil {
			return false, fmt.Errorf("takeover expired forensics capture claim: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return false, fmt.Errorf("commit forensics capture claim takeover: %w", err)
		}
		return true, nil
	}

	return false, nil
}

// ReleaseForensicsCaptureClaim releases a previously acquired capture lease
// strictly matching claimToken so a worker never deletes another worker's lease.
func (r *IncidentForensicsRepository) ReleaseForensicsCaptureClaim(
	ctx context.Context,
	resourceID uint64,
	claimToken string,
) error {
	if resourceID == 0 || strings.TrimSpace(claimToken) == "" {
		return nil
	}
	if _, err := r.db.ExecContext(ctx, `
		delete from incident_forensics_capture_claims
		where resource_id = ? and claim_token = ?
	`, resourceID, claimToken); err != nil {
		return fmt.Errorf("release forensics capture claim: %w", err)
	}
	return nil
}

// GetPriorDeadlockBaseline resolves the latest measurable deadlock counter
// baseline for (resourceID, targetGeneration) at or before measuredAt from
// db_diagnostic_snapshots using the exact same measurement-time ordering and
// reset-safety rules as DBDiagnosticsRepository.RecordOverviewSnapshot.
func (r *IncidentForensicsRepository) GetPriorDeadlockBaseline(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	measuredAt time.Time,
) (service.ForensicsDeadlockBaseline, error) {
	if resourceID == 0 || targetGeneration == 0 {
		return service.ForensicsDeadlockBaseline{}, nil
	}
	measuredAtStr := service.FormatDBDiagMeasuredAt(measuredAt)

	const measurableDeadlockFilter = `
		and json_type(json_extract(summary_json, '$.deadlockTotal')) in ('INTEGER', 'UNSIGNED INTEGER')
		and json_type(json_extract(summary_json, '$.deadlockMeasuredAt')) = 'STRING'
	`
	const measuredAtExpr = `json_unquote(json_extract(summary_json, '$.deadlockMeasuredAt')) collate utf8mb4_0900_bin`

	var hasNewer bool
	if err := r.db.QueryRowContext(ctx, `
		select exists(
			select 1
			from db_diagnostic_snapshots
			where resource_id = ? and target_generation = ?
			`+measurableDeadlockFilter+`
			  and `+measuredAtExpr+` > ?
			limit 1
		)
	`, resourceID, targetGeneration, measuredAtStr).Scan(&hasNewer); err != nil {
		return service.ForensicsDeadlockBaseline{}, fmt.Errorf("check newer measurable deadlock snapshots: %w", err)
	}
	if hasNewer {
		return service.ForensicsDeadlockBaseline{HasNewer: true}, nil
	}

	var prevSummaryRaw []byte
	prevErr := r.db.QueryRowContext(ctx, `
		select summary_json
		from db_diagnostic_snapshots
		where resource_id = ? and target_generation = ?
		`+measurableDeadlockFilter+`
		  and `+measuredAtExpr+` <= ?
		order by `+measuredAtExpr+` desc, id desc
		limit 1
	`, resourceID, targetGeneration, measuredAtStr).Scan(&prevSummaryRaw)
	if prevErr != nil {
		if errors.Is(prevErr, sql.ErrNoRows) {
			return service.ForensicsDeadlockBaseline{}, nil
		}
		return service.ForensicsDeadlockBaseline{}, fmt.Errorf("read prior deadlock baseline snapshot: %w", prevErr)
	}
	prevTotal, _, ok := service.ExtractDeadlockMeasurementFromSummary(prevSummaryRaw)
	if !ok {
		return service.ForensicsDeadlockBaseline{}, nil
	}
	return service.ForensicsDeadlockBaseline{
		Found:        true,
		TotalCount:   prevTotal,
		StatsResetAt: service.ExtractDeadlockStatsResetAtFromSummary(prevSummaryRaw),
	}, nil
}

// GetForensicsSnapshotByID loads one specific forensics snapshot belonging
// strictly to incidentID (foreign or missing snapshotId returns ErrNotFound).
func (r *IncidentForensicsRepository) GetForensicsSnapshotByID(
	ctx context.Context,
	incidentID, snapshotID uint64,
) (*model.IncidentForensicsSnapshot, error) {
	row := r.db.QueryRowContext(ctx, `
		select `+forensicsSnapshotSelectCols+`
		from incident_forensics_snapshots
		where id = ? and incident_id = ?
	`, snapshotID, incidentID)
	snap, err := scanForensicsSnapshot(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, service.ErrForensicsSnapshotNotFound
		}
		return nil, fmt.Errorf("get forensics snapshot by id: %w", err)
	}
	return &snap, nil
}

// GetLatestForensicsSnapshot returns the latest forensics snapshot for incidentID,
// or nil when none has been captured yet.
func (r *IncidentForensicsRepository) GetLatestForensicsSnapshot(
	ctx context.Context,
	incidentID uint64,
) (*model.IncidentForensicsSnapshot, error) {
	row := r.db.QueryRowContext(ctx, `
		select `+forensicsSnapshotSelectCols+`
		from incident_forensics_snapshots
		where incident_id = ?
		order by captured_at desc, id desc
		limit 1
	`, incidentID)
	snap, err := scanForensicsSnapshot(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get latest forensics snapshot: %w", err)
	}
	return &snap, nil
}

// ListForensicsHistory returns bounded reverse-chronological history items for incidentID.
func (r *IncidentForensicsRepository) ListForensicsHistory(
	ctx context.Context,
	incidentID uint64,
	limit int,
) ([]model.IncidentForensicsHistoryItem, error) {
	if limit <= 0 || limit > maxForensicsHistoryRows {
		limit = maxForensicsHistoryRows
	}
	rows, err := r.db.QueryContext(ctx, `
		select id, trigger_source, capture_status, captured_at, capture_duration_ms,
		       summary_headline, primary_root_cause_code, primary_confidence
		from incident_forensics_snapshots
		where incident_id = ?
		order by captured_at desc, id desc
		limit ?
	`, incidentID, limit)
	if err != nil {
		return nil, fmt.Errorf("list forensics history: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentForensicsHistoryItem, 0, 8)
	for rows.Next() {
		var (
			it   model.IncidentForensicsHistoryItem
			code sql.NullString
		)
		if scanErr := rows.Scan(
			&it.ID, &it.TriggerSource, &it.CaptureStatus, &it.CapturedAt, &it.CaptureDurationMs,
			&it.SummaryHeadline, &code, &it.PrimaryConfidence,
		); scanErr != nil {
			return nil, fmt.Errorf("scan forensics history item: %w", scanErr)
		}
		it.CapturedAt = it.CapturedAt.UTC()
		it.PrimaryRootCauseCode = nullStringToPtr(code)
		items = append(items, it)
	}
	return items, rows.Err()
}

// ListForensicsSnapshots returns up to limit complete reverse-chronological
// forensics snapshots for incidentID so scoped callers can project both latest
// and history headlines consistently without leaking redacted evidence.
func (r *IncidentForensicsRepository) ListForensicsSnapshots(
	ctx context.Context,
	incidentID uint64,
	limit int,
) ([]model.IncidentForensicsSnapshot, error) {
	if limit <= 0 || limit > maxForensicsHistoryRows {
		limit = maxForensicsHistoryRows
	}
	rows, err := r.db.QueryContext(ctx, `
		select `+forensicsSnapshotSelectCols+`
		from incident_forensics_snapshots
		where incident_id = ?
		order by captured_at desc, id desc
		limit ?
	`, incidentID, limit)
	if err != nil {
		return nil, fmt.Errorf("list forensics snapshots: %w", err)
	}
	defer rows.Close()

	items := make([]model.IncidentForensicsSnapshot, 0, 8)
	for rows.Next() {
		snap, scanErr := scanForensicsSnapshot(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan forensics snapshot: %w", scanErr)
		}
		items = append(items, snap)
	}
	return items, rows.Err()
}

// PersistForensicsSnapshotAndTimeline atomically inserts one forensics snapshot
// and appends a sanitized `forensics_captured` timeline event to the incident.
func (r *IncidentForensicsRepository) PersistForensicsSnapshotAndTimeline(
	ctx context.Context,
	write service.ForensicsSnapshotWrite,
) (model.IncidentForensicsSnapshot, error) {
	conclusions := write.RCAConclusions
	if conclusions == nil {
		conclusions = []model.ForensicsRCAConclusion{}
	}
	rcaRaw, err := json.Marshal(conclusions)
	if err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("marshal forensics rca conclusions: %w", err)
	}
	normalizeForensicsPayload(&write.Snapshot)
	snapRaw, err := json.Marshal(write.Snapshot)
	if err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("marshal forensics snapshot payload: %w", err)
	}

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("begin persist forensics tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	capturedUTC := write.CapturedAt.UTC().Truncate(time.Microsecond)
	sourceCapturedUTC := capturedUTC
	if write.SourceCapturedAt != nil && !write.SourceCapturedAt.IsZero() {
		sourceCapturedUTC = write.SourceCapturedAt.UTC().Truncate(time.Microsecond)
	}
	isCloneFlag := 0
	if write.IsClone {
		isCloneFlag = 1
	}
	engine := write.Engine
	if engine != model.DBDiagEngineMySQL && engine != model.DBDiagEngineTiDB && engine != model.DBDiagEnginePostgreSQL {
		engine = "unknown"
	}
	headline := model.CleanAlertText(write.SummaryHeadline, 256, false)
	var errSummaryArg any
	if write.ErrorSummary != nil && strings.TrimSpace(*write.ErrorSummary) != "" {
		errSummaryArg = model.CleanAlertText(*write.ErrorSummary, 256, false)
	}
	var bucketArg any
	if strings.TrimSpace(write.CooldownBucketKey) != "" {
		bucketArg = strings.TrimSpace(write.CooldownBucketKey)
	}
	conf := write.PrimaryConfidence
	if conf < 0 {
		conf = 0
	}
	if conf > 100 {
		conf = 100
	}

	res, err := tx.ExecContext(ctx, `
		insert into incident_forensics_snapshots (
			incident_id, alert_id, resource_id, target_generation, engine,
			trigger_source, capture_status, captured_at, is_clone, source_captured_at, capture_duration_ms,
			cooldown_bucket_key, summary_headline, primary_root_cause_code, primary_confidence,
			rca_conclusions_json, snapshot_json, error_code, error_summary, created_by_user_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		write.IncidentID,
		nullableUint64Ptr(write.AlertID),
		nullableUint64Ptr(write.ResourceID),
		nullableUint64Ptr(write.TargetGeneration),
		engine,
		write.TriggerSource,
		write.CaptureStatus,
		capturedUTC,
		isCloneFlag,
		sourceCapturedUTC,
		write.CaptureDurationMs,
		bucketArg,
		headline,
		nullableStringPtr(write.PrimaryRootCauseCode),
		conf,
		string(rcaRaw),
		string(snapRaw),
		nullableStringPtr(write.ErrorCode),
		errSummaryArg,
		nullableUint64Ptr(write.CreatedByUserID),
		capturedUTC,
	)
	if err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("insert incident_forensics_snapshots: %w", err)
	}
	id64, err := res.LastInsertId()
	if err != nil {
		return model.IncidentForensicsSnapshot{}, err
	}
	snapID := uint64(id64)

	// Store strictly neutral, zero-telemetry text and metadata on the shared
	// incident timeline so moving a database out of scope never leaks physical
	// table names, lag, blocker counts, engine, or RCA prose via GET /incidents/{id}.
	const neutralTimelineMsg = "Database forensics snapshot captured"
	meta := map[string]any{
		"forensicsSnapshotId": snapID,
		"captureStatus":       write.CaptureStatus,
	}
	metaRaw, _ := json.Marshal(meta)
	if err := insertIncidentTimelineTx(
		ctx,
		tx,
		write.IncidentID,
		model.IncidentTimelineForensicsCaptured,
		write.CreatedByUserID,
		neutralTimelineMsg,
		string(metaRaw),
		capturedUTC,
	); err != nil {
		return model.IncidentForensicsSnapshot{}, err
	}

	persisted, err := scanForensicsSnapshot(tx.QueryRowContext(ctx, `select `+forensicsSnapshotSelectCols+` from incident_forensics_snapshots where id = ?`, snapID))
	if err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("read back persisted forensics snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.IncidentForensicsSnapshot{}, fmt.Errorf("commit persist forensics tx: %w", err)
	}
	return persisted, nil
}

// ListCorrelatedChangesForResource loads bounded recent (24h) changes,
// progressive SQL rollouts, managed SQL executions, and upstream service
// deployments related to resourceID strictly within the caller's AccessScope.
func (r *IncidentForensicsRepository) ListCorrelatedChangesForResource(
	ctx context.Context,
	resourceID uint64,
	since, until time.Time,
) ([]model.ForensicsCorrelatedChange, error) {
	if resourceID == 0 {
		return []model.ForensicsCorrelatedChange{}, nil
	}
	sinceUTC := since.UTC().Truncate(time.Microsecond)
	untilUTC := until.UTC().Truncate(time.Microsecond)
	out := make([]model.ForensicsCorrelatedChange, 0, 8)

	// 1. Change requests targeting resourceID.
	{
		q := `
			select c.id, c.change_key, c.title, c.status,
			       coalesce(c.started_at, c.completed_at, c.updated_at, c.created_at) as occurred_at
			from change_requests c
			where c.resource_id = ?
			  and coalesce(c.started_at, c.completed_at, c.updated_at, c.created_at) >= ?
			  and coalesce(c.started_at, c.completed_at, c.updated_at, c.created_at) <= ?
		`
		args := []any{resourceID, sinceUTC, untilUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by occurred_at desc limit ?"
		args = append(args, maxCorrelatedChangesPerSource)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id               uint64
					key, title, stat string
					ts               time.Time
				)
				if rows.Scan(&id, &key, &title, &stat, &ts) == nil {
					out = append(out, model.ForensicsCorrelatedChange{
						Kind:       "change",
						ID:         id,
						Key:        key,
						Title:      model.CleanAlertText(title, 160, false),
						Status:     stat,
						OccurredAt: ts.UTC(),
						Href:       fmt.Sprintf("/changes/%d", id),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 2. Managed SQL executions targeting resourceID.
	{
		q := `
			select e.id, e.execution_key, e.execution_mode, e.status, e.change_request_id, e.updated_at
			from change_sql_executions e
			join change_requests c on c.id = e.change_request_id
			where e.target_resource_id = ?
			  and e.updated_at >= ? and e.updated_at <= ?
		`
		args := []any{resourceID, sinceUTC, untilUTC}
		if pred, predArgs, restricted := denormalizedScopePredicate(ctx, "c.scope_environment_id", "c.scope_owner_id", "c.owning_team_id"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by e.updated_at desc limit ?"
		args = append(args, maxCorrelatedChangesPerSource)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id, changeID      uint64
					key, mode, status string
					ts                time.Time
				)
				if rows.Scan(&id, &key, &mode, &status, &changeID, &ts) == nil {
					out = append(out, model.ForensicsCorrelatedChange{
						Kind:       "sql_execution",
						ID:         id,
						Key:        key,
						Title:      fmt.Sprintf("Managed SQL execution (%s)", mode),
						Status:     status,
						OccurredAt: ts.UTC(),
						Href:       fmt.Sprintf("/changes/%d", changeID),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 3. Progressive SQL rollouts touching resourceID.
	{
		q := `
			select distinct sr.id, sr.run_key, sr.title, sr.status, sr.updated_at
			from sql_rollout_runs sr
			join sql_rollout_run_targets srt on srt.rollout_run_id = sr.id
			where srt.target_resource_id = ?
			  and sr.updated_at >= ? and sr.updated_at <= ?
		`
		args := []any{resourceID, sinceUTC, untilUTC}
		if scope, ok := model.AccessScopeFromContext(ctx); ok && scope.IsRestricted() {
			if len(scope.TeamIDs) == 0 {
				q += " and 1 = 0"
			} else {
				q += " and sr.owning_team_id in (" + buildInClause(len(scope.TeamIDs)) + ")"
				for _, tid := range scope.TeamIDs {
					args = append(args, tid)
				}
			}
		}
		q += " order by sr.updated_at desc limit ?"
		args = append(args, maxCorrelatedChangesPerSource)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id               uint64
					key, title, stat string
					ts               time.Time
				)
				if rows.Scan(&id, &key, &title, &stat, &ts) == nil {
					out = append(out, model.ForensicsCorrelatedChange{
						Kind:       "rollout",
						ID:         id,
						Key:        key,
						Title:      model.CleanAlertText(title, 160, false),
						Status:     stat,
						OccurredAt: ts.UTC(),
						Href:       fmt.Sprintf("/changes/rollouts/%d", id),
					})
				}
			}
			_ = rows.Close()
		}
	}

	// 4. Recent service deployments on directly connected upstream services.
	{
		q := `
			select sd.id, sd.event_id, r.name, sd.deployed_at, sd.service_resource_id
			from service_deployments sd
			join resources r on r.id = sd.service_resource_id
			join resource_relations rr on rr.from_resource_id = r.id and rr.to_resource_id = ?
			where r.archived_at is null
			  and sd.deployed_at >= ? and sd.deployed_at <= ?
		`
		args := []any{resourceID, sinceUTC, untilUTC}
		if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
			q += " and (" + pred + ")"
			args = append(args, predArgs...)
		}
		q += " order by sd.deployed_at desc limit ?"
		args = append(args, maxCorrelatedChangesPerSource)
		if rows, err := r.db.QueryContext(ctx, q, args...); err == nil {
			for rows.Next() {
				var (
					id, svcID uint64
					eventID   []byte
					svcName   string
					ts        time.Time
				)
				if rows.Scan(&id, &eventID, &svcName, &ts, &svcID) == nil {
					key := model.CleanAlertText(string(eventID), 48, false)
					if key == "" {
						key = fmt.Sprintf("DEP-%d", id)
					}
					out = append(out, model.ForensicsCorrelatedChange{
						Kind:       "deployment",
						ID:         id,
						Key:        key,
						Title:      model.CleanAlertText("Deployment on "+svcName, 160, false),
						Status:     "completed",
						OccurredAt: ts.UTC(),
						Href:       fmt.Sprintf("/resources/%d", svcID),
					})
				}
			}
			_ = rows.Close()
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].OccurredAt.Equal(out[j].OccurredAt) {
			return out[i].OccurredAt.After(out[j].OccurredAt)
		}
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].ID > out[j].ID
	})
	if len(out) > maxCorrelatedChangesTotal {
		out = out[:maxCorrelatedChangesTotal]
	}
	return out, nil
}

func scanForensicsSnapshot(s alertRowScanner) (model.IncidentForensicsSnapshot, error) {
	var (
		snap                           model.IncidentForensicsSnapshot
		alertID, resID, gen, createdBy sql.Null[uint64]
		isCloneInt                     int
		sourceCapNull                  sql.NullTime
		primaryCode, errCode, errSum   sql.NullString
		rcaRaw, payloadRaw             []byte
	)
	if err := s.Scan(
		&snap.ID, &snap.IncidentID, &alertID, &resID, &gen, &snap.Engine,
		&snap.TriggerSource, &snap.CaptureStatus, &snap.CapturedAt, &isCloneInt, &sourceCapNull, &snap.CaptureDurationMs,
		&snap.SummaryHeadline, &primaryCode, &snap.PrimaryConfidence,
		&rcaRaw, &payloadRaw, &errCode, &errSum, &createdBy,
	); err != nil {
		return model.IncidentForensicsSnapshot{}, err
	}
	snap.AlertID = nullUint64ToPtr(alertID)
	snap.ResourceID = nullUint64ToPtr(resID)
	snap.TargetGeneration = nullUint64ToPtr(gen)
	snap.CapturedAt = snap.CapturedAt.UTC()
	snap.IsClone = isCloneInt != 0
	if sourceCapNull.Valid {
		ts := sourceCapNull.Time.UTC()
		snap.SourceCapturedAt = &ts
	}
	snap.PrimaryRootCauseCode = nullStringToPtr(primaryCode)
	snap.ErrorCode = nullStringToPtr(errCode)
	snap.ErrorSummary = nullStringToPtr(errSum)
	snap.CreatedByUserID = nullUint64ToPtr(createdBy)

	if len(rcaRaw) > 0 {
		_ = json.Unmarshal(rcaRaw, &snap.RCAConclusions)
	}
	if snap.RCAConclusions == nil {
		snap.RCAConclusions = []model.ForensicsRCAConclusion{}
	}
	for i := range snap.RCAConclusions {
		if snap.RCAConclusions[i].Evidence == nil {
			snap.RCAConclusions[i].Evidence = []model.ForensicsRCAEvidence{}
		}
	}
	if len(payloadRaw) > 0 {
		_ = json.Unmarshal(payloadRaw, &snap.Snapshot)
	}
	normalizeForensicsPayload(&snap.Snapshot)
	return snap, nil
}

func normalizeForensicsPayload(p *model.ForensicsSnapshotPayload) {
	if p.SessionStates == nil {
		p.SessionStates = []model.ForensicsSessionStateItem{}
	}
	if p.RootBlockers == nil {
		p.RootBlockers = []model.ForensicsRootBlocker{}
	}
	if p.LongTransactions == nil {
		p.LongTransactions = []model.ForensicsLongTransaction{}
	}
	if p.WriteStormTables == nil {
		p.WriteStormTables = []model.ForensicsWriteStormTable{}
	}
	if p.CorrelatedChanges == nil {
		p.CorrelatedChanges = []model.ForensicsCorrelatedChange{}
	}
}

var _ service.IncidentForensicsRepository = (*IncidentForensicsRepository)(nil)
