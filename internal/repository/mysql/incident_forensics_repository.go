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
	trigger_source, capture_status, captured_at, capture_duration_ms,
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

// FindRecentReusableSnapshot returns the most recent succeeded or partial
// forensics snapshot for resourceID captured at or after since for cross-replica
// 90s storm cooldown deduplication.
func (r *IncidentForensicsRepository) FindRecentReusableSnapshot(
	ctx context.Context,
	resourceID uint64,
	since time.Time,
) (*model.IncidentForensicsSnapshot, error) {
	if resourceID == 0 {
		return nil, nil
	}
	row := r.db.QueryRowContext(ctx, `
		select `+forensicsSnapshotSelectCols+`
		from incident_forensics_snapshots
		where resource_id = ?
		  and capture_status in ('succeeded', 'partial')
		  and captured_at >= ?
		order by captured_at desc, id desc
		limit 1
	`, resourceID, since.UTC().Truncate(time.Microsecond))
	snap, err := scanForensicsSnapshot(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("find recent reusable forensics snapshot: %w", err)
	}
	return &snap, nil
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
			trigger_source, capture_status, captured_at, capture_duration_ms,
			cooldown_bucket_key, summary_headline, primary_root_cause_code, primary_confidence,
			rca_conclusions_json, snapshot_json, error_code, error_summary, created_by_user_id, created_at
		) values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		write.IncidentID,
		nullableUint64Ptr(write.AlertID),
		nullableUint64Ptr(write.ResourceID),
		nullableUint64Ptr(write.TargetGeneration),
		engine,
		write.TriggerSource,
		write.CaptureStatus,
		capturedUTC,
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

	timelineMsg := headline
	if timelineMsg == "" {
		timelineMsg = fmt.Sprintf("Database forensics capture finished (%s)", write.CaptureStatus)
	}
	meta := map[string]any{
		"forensicsSnapshotId": snapID,
		"triggerSource":       write.TriggerSource,
		"captureStatus":       write.CaptureStatus,
		"engine":              engine,
		"cooldownReused":      write.Snapshot.CooldownReused,
	}
	if write.PrimaryRootCauseCode != nil {
		meta["primaryRootCauseCode"] = *write.PrimaryRootCauseCode
		meta["primaryConfidence"] = conf
	}
	metaRaw, _ := json.Marshal(meta)
	if err := insertIncidentTimelineTx(
		ctx,
		tx,
		write.IncidentID,
		model.IncidentTimelineForensicsCaptured,
		write.CreatedByUserID,
		model.CleanAlertText(timelineMsg, model.MaxIncidentNoteRunes, false),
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
		primaryCode, errCode, errSum   sql.NullString
		rcaRaw, payloadRaw             []byte
	)
	if err := s.Scan(
		&snap.ID, &snap.IncidentID, &alertID, &resID, &gen, &snap.Engine,
		&snap.TriggerSource, &snap.CaptureStatus, &snap.CapturedAt, &snap.CaptureDurationMs,
		&snap.SummaryHeadline, &primaryCode, &snap.PrimaryConfidence,
		&rcaRaw, &payloadRaw, &errCode, &errSum, &createdBy,
	); err != nil {
		return model.IncidentForensicsSnapshot{}, err
	}
	snap.AlertID = nullUint64ToPtr(alertID)
	snap.ResourceID = nullUint64ToPtr(resID)
	snap.TargetGeneration = nullUint64ToPtr(gen)
	snap.CapturedAt = snap.CapturedAt.UTC()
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
