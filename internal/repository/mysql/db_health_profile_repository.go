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

	"github.com/fan/controlhub/internal/dbdiag"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

const (
	maxTableSizeBatchRows      = 200
	maxHealthProfileSeriesRows = 200
)

// ListHealthScoringPolicies returns all persisted scoring policies ordered by scope_key ASC.
func (r *DBDiagnosticsRepository) ListHealthScoringPolicies(ctx context.Context) ([]model.DBHealthScoringPolicy, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, scope_key, weights_json, thresholds_json, updated_by_user_id, version, created_at, updated_at
		FROM db_health_scoring_policies
		ORDER BY scope_key ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list health scoring policies: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBHealthScoringPolicy, 0)
	for rows.Next() {
		var (
			item            model.DBHealthScoringPolicy
			weightsRaw      []byte
			thresholdsRaw   []byte
			updatedByUserID sql.Null[uint64]
		)
		if scanErr := rows.Scan(
			&item.ID, &item.ScopeKey, &weightsRaw, &thresholdsRaw,
			&updatedByUserID, &item.Version, &item.CreatedAt, &item.UpdatedAt,
		); scanErr != nil {
			return nil, fmt.Errorf("scan health scoring policy: %w", scanErr)
		}
		if err := json.Unmarshal(weightsRaw, &item.Weights); err != nil {
			return nil, fmt.Errorf("decode scoring weights for %s: %w", item.ScopeKey, err)
		}
		if err := json.Unmarshal(thresholdsRaw, &item.Thresholds); err != nil {
			return nil, fmt.Errorf("decode scoring thresholds for %s: %w", item.ScopeKey, err)
		}
		item.UpdatedByUserID = nullUint64ToPtr(updatedByUserID)
		item.CreatedAt = item.CreatedAt.UTC()
		item.UpdatedAt = item.UpdatedAt.UTC()
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpsertHealthScoringPolicy atomically inserts or updates one scope_key scoring
// policy with optional optimistic expectedVersion protection and same-TX audit.
func (r *DBDiagnosticsRepository) UpsertHealthScoringPolicy(
	ctx context.Context,
	actorUserID uint64,
	scopeKey string,
	req model.DBHealthScoringPolicyUpsertRequest,
	now time.Time,
) (model.DBHealthScoringPolicy, error) {
	weightsRaw, err := json.Marshal(req.Weights)
	if err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("marshal scoring weights: %w", err)
	}
	thresholdsRaw, err := json.Marshal(req.Thresholds)
	if err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("marshal scoring thresholds: %w", err)
	}

	nowUTC := now.UTC().Truncate(time.Microsecond)
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("begin upsert health scoring policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingID  uint64
		existingVer uint64
		createdAt   time.Time
	)
	err = tx.QueryRowContext(ctx, `
		SELECT id, version, created_at
		FROM db_health_scoring_policies
		WHERE scope_key = ?
		FOR UPDATE
	`, scopeKey).Scan(&existingID, &existingVer, &createdAt)

	var out model.DBHealthScoringPolicy
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if req.ExpectedVersion != nil {
			return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: policy %s does not exist yet (expectedVersion=%d)", service.ErrConflict, scopeKey, *req.ExpectedVersion)
		}
		res, insErr := tx.ExecContext(ctx, `
			INSERT INTO db_health_scoring_policies (
				scope_key, weights_json, thresholds_json, updated_by_user_id, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, 1, ?, ?)
		`, scopeKey, string(weightsRaw), string(thresholdsRaw), nullableActorID(actorUserID), nowUTC, nowUTC)
		if insErr != nil {
			if isDuplicateKey(insErr) {
				return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: concurrent scoring policy creation", service.ErrConflict)
			}
			return model.DBHealthScoringPolicy{}, fmt.Errorf("insert health scoring policy: %w", insErr)
		}
		lastID, _ := res.LastInsertId()
		uid := actorUserID
		out = model.DBHealthScoringPolicy{
			ID:              uint64(lastID),
			ScopeKey:        scopeKey,
			Weights:         req.Weights,
			Thresholds:      req.Thresholds,
			UpdatedByUserID: &uid,
			Version:         1,
			CreatedAt:       nowUTC,
			UpdatedAt:       nowUTC,
		}
	case err != nil:
		return model.DBHealthScoringPolicy{}, fmt.Errorf("lock health scoring policy: %w", err)
	default:
		if req.ExpectedVersion != nil && *req.ExpectedVersion != existingVer {
			return model.DBHealthScoringPolicy{}, fmt.Errorf("%w: policy version mismatch (expected %d, current %d)", service.ErrConflict, *req.ExpectedVersion, existingVer)
		}
		nextVer := existingVer + 1
		if _, updErr := tx.ExecContext(ctx, `
			UPDATE db_health_scoring_policies
			SET weights_json = ?, thresholds_json = ?, updated_by_user_id = ?, version = ?, updated_at = ?
			WHERE id = ?
		`, string(weightsRaw), string(thresholdsRaw), nullableActorID(actorUserID), nextVer, nowUTC, existingID); updErr != nil {
			return model.DBHealthScoringPolicy{}, fmt.Errorf("update health scoring policy: %w", updErr)
		}
		uid := actorUserID
		out = model.DBHealthScoringPolicy{
			ID:              existingID,
			ScopeKey:        scopeKey,
			Weights:         req.Weights,
			Thresholds:      req.Thresholds,
			UpdatedByUserID: &uid,
			Version:         nextVer,
			CreatedAt:       createdAt.UTC(),
			UpdatedAt:       nowUTC,
		}
	}

	changes := []model.AuditChange{
		{Field: "scopeKey", Operation: model.AuditChangeUpdate, After: scopeKey},
		{Field: "version", Operation: model.AuditChangeUpdate, After: out.Version},
		{Field: "weights", Operation: model.AuditChangeUpdate, After: req.Weights},
		{Field: "thresholds", Operation: model.AuditChangeUpdate, After: req.Thresholds},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, 0, model.AuditEventDBHealthPolicyUpdated, "success", changes); err != nil {
		return model.DBHealthScoringPolicy{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.DBHealthScoringPolicy{}, fmt.Errorf("commit upsert health scoring policy tx: %w", err)
	}
	return out, nil
}

// DeleteHealthScoringPolicy removes a customized scoring policy row and writes a same-TX audit event.
func (r *DBDiagnosticsRepository) DeleteHealthScoringPolicy(
	ctx context.Context,
	actorUserID uint64,
	scopeKey string,
) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin delete health scoring policy tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `DELETE FROM db_health_scoring_policies WHERE scope_key = ?`, scopeKey)
	if err != nil {
		return false, fmt.Errorf("delete health scoring policy: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false, nil
	}
	changes := []model.AuditChange{
		{Field: "scopeKey", Operation: model.AuditChangeRemove, Before: scopeKey},
	}
	if err := insertAuditEventWithChanges(ctx, tx, actorUserID, 0, model.AuditEventDBHealthPolicyDeleted, "success", changes); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit delete health scoring policy tx: %w", err)
	}
	return true, nil
}

// RecordTableSizeSnapshotBatch atomically verifies target_generation and
// persists per-table size samples into db_table_size_snapshots.
func (r *DBDiagnosticsRepository) RecordTableSizeSnapshotBatch(
	ctx context.Context,
	resourceID, expectedGeneration uint64,
	engine string,
	capturedAt time.Time,
	samples []dbdiag.RawTableSizeSample,
) (bool, error) {
	if len(samples) == 0 {
		return true, nil
	}
	if len(samples) > maxTableSizeBatchRows {
		samples = samples[:maxTableSizeBatchRows]
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin table size batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curGen uint64
	var enabled bool
	if err := tx.QueryRowContext(ctx, `
		SELECT target_generation, enabled
		FROM db_diagnostic_targets
		WHERE resource_id = ?
		FOR SHARE
	`, resourceID).Scan(&curGen, &enabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("verify target generation for table sizes: %w", err)
	}
	if !enabled || curGen != expectedGeneration {
		return false, nil
	}

	ts := capturedAt.UTC().Truncate(time.Microsecond)
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO db_table_size_snapshots (
			resource_id, target_generation, engine, captured_at,
			database_name, table_name, data_bytes, index_bytes,
			free_or_dead_bytes, estimated_rows, bloat_ratio_pct
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return false, fmt.Errorf("prepare table size insert: %w", err)
	}
	defer stmt.Close()

	for _, s := range samples {
		if strings.TrimSpace(s.TableName) == "" {
			continue
		}
		var freeArg any
		if s.FreeOrDeadBytes != nil {
			freeArg = *s.FreeOrDeadBytes
		}
		var bloatArg any
		if s.BloatRatioPct != nil {
			bloatArg = *s.BloatRatioPct
		}
		if _, err := stmt.ExecContext(ctx,
			resourceID, expectedGeneration, engine, ts,
			s.DatabaseName, s.TableName, s.DataBytes, s.IndexBytes,
			freeArg, s.EstimatedRows, bloatArg,
		); err != nil {
			return false, fmt.Errorf("insert table size snapshot %s.%s: %w", s.DatabaseName, s.TableName, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit table size batch tx: %w", err)
	}
	return true, nil
}

// RecordTableSchemaSnapshotsIfChanged deduplicates each table's normalized
// canonical DDL by canonical_ddl_sha256 and ONLY inserts a new monotonic
// version_number when the table's canonical DDL actually changed.
func (r *DBDiagnosticsRepository) RecordTableSchemaSnapshotsIfChanged(
	ctx context.Context,
	resourceID, expectedGeneration uint64,
	engine string,
	capturedAt time.Time,
	captures []service.TableSchemaCanonicalWrite,
) (int, error) {
	if len(captures) == 0 {
		return 0, nil
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin table schema snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curGen uint64
	var enabled bool
	if err := tx.QueryRowContext(ctx, `
		SELECT target_generation, enabled
		FROM db_diagnostic_targets
		WHERE resource_id = ?
		FOR SHARE
	`, resourceID).Scan(&curGen, &enabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("verify target generation for schema snapshots: %w", err)
	}
	if !enabled || curGen != expectedGeneration {
		return 0, nil
	}

	ts := capturedAt.UTC().Truncate(time.Microsecond)
	inserted := 0
	for _, capItem := range captures {
		if strings.TrimSpace(capItem.TableName) == "" || len(capItem.CanonicalDDLSHA256) != 64 {
			continue
		}
		var latestVer uint32
		var latestSHA string
		qErr := tx.QueryRowContext(ctx, `
			SELECT version_number, canonical_ddl_sha256
			FROM db_table_schema_snapshots
			WHERE resource_id = ? AND target_generation = ? AND database_name = ? AND table_name = ?
			ORDER BY version_number DESC
			LIMIT 1
			FOR UPDATE
		`, resourceID, expectedGeneration, capItem.DatabaseName, capItem.TableName).Scan(&latestVer, &latestSHA)
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return inserted, fmt.Errorf("check latest schema snapshot %s.%s: %w", capItem.DatabaseName, capItem.TableName, qErr)
		}
		if qErr == nil && latestSHA == capItem.CanonicalDDLSHA256 {
			// Exact canonical hash match — noise-filtered idempotency!
			continue
		}
		nextVer := latestVer + 1
		if _, insErr := tx.ExecContext(ctx, `
			INSERT INTO db_table_schema_snapshots (
				resource_id, target_generation, engine, database_name, table_name,
				version_number, canonical_ddl_sha256, canonical_ddl, captured_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, resourceID, expectedGeneration, engine, capItem.DatabaseName, capItem.TableName,
			nextVer, capItem.CanonicalDDLSHA256, capItem.CanonicalDDL, ts); insErr != nil {
			if isDuplicateKey(insErr) {
				continue
			}
			return inserted, fmt.Errorf("insert schema snapshot %s.%s v%d: %w", capItem.DatabaseName, capItem.TableName, nextVer, insErr)
		}
		inserted++
	}

	if err := tx.Commit(); err != nil {
		return inserted, fmt.Errorf("commit table schema snapshot tx: %w", err)
	}
	return inserted, nil
}

// RecordHealthProfileSnapshot persists one generation-guarded snapshot row into db_health_profile_snapshots.
func (r *DBDiagnosticsRepository) RecordHealthProfileSnapshot(
	ctx context.Context,
	resourceID, expectedGeneration uint64,
	row model.DBHealthProfileSnapshotRow,
) (bool, error) {
	payloadRaw, err := json.Marshal(row.Profile)
	if err != nil {
		return false, fmt.Errorf("marshal health profile json: %w", err)
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin health profile snapshot tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var curGen uint64
	var enabled bool
	if err := tx.QueryRowContext(ctx, `
		SELECT target_generation, enabled
		FROM db_diagnostic_targets
		WHERE resource_id = ?
		FOR SHARE
	`, resourceID).Scan(&curGen, &enabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("verify target generation for health profile: %w", err)
	}
	if !enabled || curGen != expectedGeneration {
		return false, nil
	}

	var scoreArg, storageArg, growthArg, runwayArg any
	if row.OverallScore != nil {
		scoreArg = *row.OverallScore
	}
	if row.TotalStorageBytes != nil {
		storageArg = *row.TotalStorageBytes
	}
	if row.EstimatedDailyGrowthBytes != nil {
		growthArg = *row.EstimatedDailyGrowthBytes
	}
	if row.DaysUntilCapacityThreshold != nil {
		runwayArg = *row.DaysUntilCapacityThreshold
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO db_health_profile_snapshots (
			resource_id, target_generation, engine, captured_at, capability_status,
			overall_score, grade, policy_scope_key, policy_version,
			total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold,
			profile_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		resourceID, expectedGeneration, row.Engine, row.CapturedAt.UTC().Truncate(time.Microsecond),
		row.CapabilityStatus, scoreArg, row.Grade, row.PolicyScopeKey, row.PolicyVersion,
		storageArg, growthArg, runwayArg, string(payloadRaw),
	); err != nil {
		return false, fmt.Errorf("insert health profile snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit health profile snapshot tx: %w", err)
	}
	return true, nil
}

// GetLatestHealthProfileSnapshot returns the most recent snapshot for (resourceID, targetGeneration).
func (r *DBDiagnosticsRepository) GetLatestHealthProfileSnapshot(
	ctx context.Context,
	resourceID, targetGeneration uint64,
) (*model.DBHealthProfileSnapshotRow, error) {
	var (
		row        model.DBHealthProfileSnapshotRow
		score      sql.NullInt64
		totalBytes sql.Null[uint64]
		dailyGrow  sql.NullInt64
		runway     sql.Null[uint32]
		payloadRaw []byte
	)
	err := r.db.QueryRowContext(ctx, `
		SELECT id, resource_id, target_generation, engine, captured_at, capability_status,
		       overall_score, grade, policy_scope_key, policy_version,
		       total_storage_bytes, estimated_daily_growth_bytes, days_until_capacity_threshold,
		       profile_json
		FROM db_health_profile_snapshots
		WHERE resource_id = ? AND target_generation = ?
		ORDER BY captured_at DESC, id DESC
		LIMIT 1
	`, resourceID, targetGeneration).Scan(
		&row.ID, &row.ResourceID, &row.TargetGeneration, &row.Engine, &row.CapturedAt, &row.CapabilityStatus,
		&score, &row.Grade, &row.PolicyScopeKey, &row.PolicyVersion,
		&totalBytes, &dailyGrow, &runway, &payloadRaw,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get latest health profile snapshot: %w", err)
	}
	row.CapturedAt = row.CapturedAt.UTC()
	if score.Valid {
		v := int(score.Int64)
		row.OverallScore = &v
	}
	if totalBytes.Valid {
		v := totalBytes.V
		row.TotalStorageBytes = &v
	}
	if dailyGrow.Valid {
		v := dailyGrow.Int64
		row.EstimatedDailyGrowthBytes = &v
	}
	if runway.Valid {
		v := runway.V
		row.DaysUntilCapacityThreshold = &v
	}
	if len(payloadRaw) > 0 {
		_ = json.Unmarshal(payloadRaw, &row.Profile)
	}
	return &row, nil
}

// GetHealthProfileScoreNearTime returns the most recent non-null overall_score
// recorded at or before targetTime for computing 24h scoreDelta24h.
func (r *DBDiagnosticsRepository) GetHealthProfileScoreNearTime(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	targetTime time.Time,
) (*int, error) {
	var score sql.NullInt64
	err := r.db.QueryRowContext(ctx, `
		SELECT overall_score
		FROM db_health_profile_snapshots
		WHERE resource_id = ? AND target_generation = ?
		  AND captured_at <= ?
		  AND overall_score IS NOT NULL
		ORDER BY captured_at DESC, id DESC
		LIMIT 1
	`, resourceID, targetGeneration, targetTime.UTC().Truncate(time.Microsecond)).Scan(&score)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get historical health profile score: %w", err)
	}
	if !score.Valid {
		return nil, nil
	}
	v := int(score.Int64)
	return &v, nil
}

// ListHealthProfileScoreHistory returns recent score history points ordered chronologically ASC.
func (r *DBDiagnosticsRepository) ListHealthProfileScoreHistory(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	limit int,
) ([]model.DBHealthScoreHistoryPoint, error) {
	if limit <= 0 || limit > 200 {
		limit = 60
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT captured_at, overall_score, grade
		FROM db_health_profile_snapshots
		WHERE resource_id = ? AND target_generation = ?
		ORDER BY captured_at DESC, id DESC
		LIMIT ?
	`, resourceID, targetGeneration, limit)
	if err != nil {
		return nil, fmt.Errorf("list health score history: %w", err)
	}
	defer rows.Close()

	out := make([]model.DBHealthScoreHistoryPoint, 0, limit)
	for rows.Next() {
		var (
			ts    time.Time
			score sql.NullInt64
			grade string
		)
		if scanErr := rows.Scan(&ts, &score, &grade); scanErr != nil {
			return nil, fmt.Errorf("scan health score history: %w", scanErr)
		}
		pt := model.DBHealthScoreHistoryPoint{
			CapturedAt: ts.UTC(),
			Grade:      grade,
		}
		if score.Valid {
			v := int(score.Int64)
			pt.OverallScore = &v
		}
		out = append(out, pt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological ascending order for charts.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListTargetStorageSeries returns chronological full-target total storage points
// strictly from db_health_profile_snapshots.total_storage_bytes (never from
// db_table_size_snapshots) so single-table lifecycle refreshes and per-table
// top-N caps never distort target-level capacity forecasting.
func (r *DBDiagnosticsRepository) ListTargetStorageSeries(
	ctx context.Context,
	resourceID, targetGeneration uint64,
	since time.Time,
	limit int,
) ([]model.DBHealthCapacityPoint, error) {
	if limit <= 0 || limit > maxHealthProfileSeriesRows {
		limit = 120
	}
	rows, err := r.db.QueryContext(ctx, `
		SELECT captured_at,
		       total_storage_bytes,
		       profile_json
		FROM db_health_profile_snapshots
		WHERE resource_id = ?
		  AND target_generation = ?
		  AND captured_at >= ?
		  AND total_storage_bytes IS NOT NULL
		ORDER BY captured_at DESC, id DESC
		LIMIT ?
	`, resourceID, targetGeneration, since.UTC().Truncate(time.Microsecond), limit)
	if err != nil {
		return nil, fmt.Errorf("list target storage series: %w", err)
	}
	defer rows.Close()

	type profileSeriesEnvelope struct {
		CapacityForecast struct {
			Series []model.DBHealthCapacityPoint `json:"series"`
		} `json:"capacityForecast"`
	}

	out := make([]model.DBHealthCapacityPoint, 0, limit)
	for rows.Next() {
		var (
			ts         time.Time
			totalBytes uint64
			profileRaw []byte
		)
		if scanErr := rows.Scan(&ts, &totalBytes, &profileRaw); scanErr != nil {
			return nil, fmt.Errorf("scan target storage series: %w", scanErr)
		}
		dataBytes := totalBytes
		idxBytes := uint64(0)
		if len(profileRaw) > 0 {
			var env profileSeriesEnvelope
			if json.Unmarshal(profileRaw, &env) == nil && len(env.CapacityForecast.Series) > 0 {
				last := env.CapacityForecast.Series[len(env.CapacityForecast.Series)-1]
				if last.TotalBytes == totalBytes {
					dataBytes = last.DataBytes
					idxBytes = last.IndexBytes
				}
			}
		}
		out = append(out, model.DBHealthCapacityPoint{
			CapturedAt: ts.UTC(),
			TotalBytes: totalBytes,
			DataBytes:  dataBytes,
			IndexBytes: idxBytes,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// GetLatestDiagnosticRuntimeSignals fetches the latest persisted runtime
// diagnostics posture for (resourceID, targetGeneration).
func (r *DBDiagnosticsRepository) GetLatestDiagnosticRuntimeSignals(
	ctx context.Context,
	resourceID, targetGeneration uint64,
) (service.DBDiagRuntimeStabilitySignals, error) {
	var (
		status  string
		lagMs   sql.NullInt64
		blocked sql.Null[uint32]
		lockMs  sql.Null[uint64]
		dlDelta sql.Null[uint32]
	)
	err := r.db.QueryRowContext(ctx, `
		SELECT status, replication_lag_ms, blocked_sessions, max_lock_wait_ms, deadlock_delta
		FROM db_diagnostic_snapshots
		WHERE resource_id = ? AND target_generation = ?
		ORDER BY captured_at DESC, id DESC
		LIMIT 1
	`, resourceID, targetGeneration).Scan(&status, &lagMs, &blocked, &lockMs, &dlDelta)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return service.DBDiagRuntimeStabilitySignals{}, nil
		}
		return service.DBDiagRuntimeStabilitySignals{}, fmt.Errorf("get latest diagnostic runtime signals: %w", err)
	}
	out := service.DBDiagRuntimeStabilitySignals{
		Available: true,
		Status:    status,
	}
	if lagMs.Valid {
		v := lagMs.Int64
		out.ReplicationLagMs = &v
	}
	if blocked.Valid {
		v := blocked.V
		out.BlockedSessions = &v
	}
	if lockMs.Valid {
		v := lockMs.V
		out.MaxLockWaitMs = &v
	}
	if dlDelta.Valid {
		v := dlDelta.V
		out.DeadlockDelta = &v
	}
	return out, nil
}

// ListFleetHealthSummary executes ONE batched scoped query returning the latest
// health profile summary and 24h score delta across visible database targets.
func (r *DBDiagnosticsRepository) ListFleetHealthSummary(
	ctx context.Context,
	environmentID *uint64,
	gradeFilter string,
	excludeProduction bool,
	now time.Time,
) (model.DBFleetHealthSummaryResponse, error) {
	nowUTC := now.UTC().Truncate(time.Microsecond)
	query := `
		SELECT t.resource_id,
		       COALESCE(NULLIF(r.display_name, ''), r.name),
		       t.engine,
		       t.target_generation,
		       s.overall_score,
		       s.grade,
		       s.capability_status,
		       s.total_storage_bytes,
		       s.days_until_capacity_threshold,
		       s.captured_at,
		       s.profile_json,
		       (
		           SELECT p.overall_score
		           FROM db_health_profile_snapshots p
		           WHERE p.resource_id = t.resource_id
		             AND p.target_generation = t.target_generation
		             AND p.overall_score IS NOT NULL
		             AND s.captured_at IS NOT NULL
		             AND p.captured_at <= DATE_SUB(s.captured_at, INTERVAL 24 HOUR)
		           ORDER BY p.captured_at DESC, p.id DESC
		           LIMIT 1
		       ) AS prev_score_24h
		FROM db_diagnostic_targets t
		JOIN resources r ON r.id = t.resource_id
		LEFT JOIN environments e ON e.id = r.environment_id
		LEFT JOIN (
			SELECT resource_id, target_generation, overall_score, grade, capability_status,
			       total_storage_bytes, days_until_capacity_threshold, captured_at, profile_json,
			       ROW_NUMBER() OVER (PARTITION BY resource_id, target_generation ORDER BY captured_at DESC, id DESC) AS rn
			FROM db_health_profile_snapshots
		) s ON s.resource_id = t.resource_id AND s.target_generation = t.target_generation AND s.rn = 1
		WHERE t.enabled = 1
		  AND r.archived_at IS NULL
		  AND r.resource_type = 'database_instance'
	`
	var args []any
	if pred, predArgs, restricted := accessScopePredicate(ctx, "r"); restricted {
		query += " AND (" + pred + ")"
		args = append(args, predArgs...)
	}
	if environmentID != nil && *environmentID > 0 {
		query += " AND r.environment_id = ?"
		args = append(args, *environmentID)
	}
	if excludeProduction {
		query += " AND e.tier IS NOT NULL AND e.tier <> 'production'"
	}
	query += " ORDER BY t.resource_id ASC"

	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return model.DBFleetHealthSummaryResponse{}, fmt.Errorf("list fleet health summary: %w", err)
	}
	defer rows.Close()

	resp := model.DBFleetHealthSummaryResponse{
		GeneratedAt: nowUTC,
		Items:       make([]model.DBFleetHealthSummaryItem, 0),
	}
	for rows.Next() {
		var (
			resID, targetGen uint64
			resName, engine  string
			score            sql.NullInt64
			grade            sql.NullString
			capStatus        sql.NullString
			totalStorage     sql.Null[uint64]
			runwayDays       sql.Null[uint32]
			capturedAt       sql.NullTime
			profileRaw       []byte
			prevScore24h     sql.NullInt64
		)
		if scanErr := rows.Scan(
			&resID, &resName, &engine, &targetGen,
			&score, &grade, &capStatus, &totalStorage, &runwayDays, &capturedAt, &profileRaw, &prevScore24h,
		); scanErr != nil {
			return model.DBFleetHealthSummaryResponse{}, fmt.Errorf("scan fleet health summary row: %w", scanErr)
		}

		item := model.DBFleetHealthSummaryItem{
			ResourceID:       resID,
			ResourceName:     resName,
			Engine:           engine,
			TargetGeneration: targetGen,
			Grade:            model.DBHealthGradeUnknown,
			CapabilityStatus: model.DBHealthCapUnavailable,
		}
		if score.Valid {
			v := int(score.Int64)
			item.OverallScore = &v
		}
		if grade.Valid && grade.String != "" {
			item.Grade = grade.String
		}
		if capStatus.Valid && capStatus.String != "" {
			item.CapabilityStatus = capStatus.String
		}
		if totalStorage.Valid {
			v := totalStorage.V
			item.TotalStorageBytes = &v
		}
		if runwayDays.Valid {
			v := runwayDays.V
			item.DaysUntilCapacityThreshold = &v
		}
		if capturedAt.Valid {
			ts := capturedAt.Time.UTC()
			item.CapturedAt = &ts
		}
		if item.OverallScore != nil && prevScore24h.Valid {
			d := *item.OverallScore - int(prevScore24h.Int64)
			item.ScoreDelta24h = &d
		}
		if len(profileRaw) > 0 {
			var payload model.DBHealthProfileStoredPayload
			if json.Unmarshal(profileRaw, &payload) == nil {
				item.CriticalFindings = payload.CriticalFindings
				item.WarningFindings = payload.WarningFindings
			}
		}

		// Fleet counts always reflect the scoped (and environment-filtered) fleet before grade filtering.
		resp.Counts.Total++
		switch item.Grade {
		case model.DBHealthGradeA:
			resp.Counts.GradeA++
		case model.DBHealthGradeB:
			resp.Counts.GradeB++
		case model.DBHealthGradeC:
			resp.Counts.GradeC++
		case model.DBHealthGradeD:
			resp.Counts.GradeD++
		case model.DBHealthGradeF:
			resp.Counts.GradeF++
		default:
			resp.Counts.Unscored++
		}

		if gradeFilter != "" && item.Grade != gradeFilter {
			continue
		}
		resp.Items = append(resp.Items, item)
	}
	if err := rows.Err(); err != nil {
		return model.DBFleetHealthSummaryResponse{}, err
	}

	// Sort items: worst score first (unscored last), then resourceId ASC.
	sort.Slice(resp.Items, func(i, j int) bool {
		si, sj := resp.Items[i].OverallScore, resp.Items[j].OverallScore
		if (si == nil) != (sj == nil) {
			return si != nil
		}
		if si != nil && sj != nil && *si != *sj {
			return *si < *sj
		}
		return resp.Items[i].ResourceID < resp.Items[j].ResourceID
	})
	return resp, nil
}

// PruneOldHealthProfileData deletes expired db_health_profile_snapshots and
// db_table_size_snapshots rows in bounded batches strictly inside the caller's AccessScope.
func (r *DBDiagnosticsRepository) PruneOldHealthProfileData(ctx context.Context, cutoff time.Time, batchLimit int) (int64, error) {
	if batchLimit <= 0 || batchLimit > 2000 {
		batchLimit = 500
	}
	cutoffUTC := cutoff.UTC().Truncate(time.Microsecond)
	scopeSQL, scopeArgs, scoped := accessScopePredicate(ctx, "r")

	var totalDeleted int64
	for _, table := range []string{"db_health_profile_snapshots", "db_table_size_snapshots"} {
		for range 20 {
			if ctx.Err() != nil {
				break
			}
			if !scoped {
				res, err := r.db.ExecContext(ctx,
					"DELETE FROM "+table+" WHERE captured_at < ? ORDER BY captured_at ASC, id ASC LIMIT ?",
					cutoffUTC, batchLimit,
				)
				if err != nil {
					return totalDeleted, fmt.Errorf("prune %s: %w", table, err)
				}
				n, _ := res.RowsAffected()
				totalDeleted += n
				if n < int64(batchLimit) {
					break
				}
				continue
			}

			selArgs := make([]any, 0, 2+len(scopeArgs))
			selArgs = append(selArgs, cutoffUTC)
			selArgs = append(selArgs, scopeArgs...)
			selArgs = append(selArgs, batchLimit)
			rows, err := r.db.QueryContext(ctx,
				"SELECT s.id FROM "+table+" s JOIN resources r ON r.id = s.resource_id WHERE s.captured_at < ? AND ("+scopeSQL+") ORDER BY s.captured_at ASC, s.id ASC LIMIT ?",
				selArgs...,
			)
			if err != nil {
				return totalDeleted, fmt.Errorf("select scoped %s to prune: %w", table, err)
			}
			ids := make([]any, 0, batchLimit)
			placeholders := make([]string, 0, batchLimit)
			for rows.Next() {
				var id uint64
				if scanErr := rows.Scan(&id); scanErr != nil {
					_ = rows.Close()
					return totalDeleted, scanErr
				}
				ids = append(ids, id)
				placeholders = append(placeholders, "?")
			}
			_ = rows.Close()
			if len(ids) == 0 {
				break
			}
			delArgs := make([]any, 0, len(ids)+1+len(scopeArgs))
			delArgs = append(delArgs, ids...)
			delArgs = append(delArgs, cutoffUTC)
			delArgs = append(delArgs, scopeArgs...)
			res, err := r.db.ExecContext(ctx,
				"DELETE s FROM "+table+" s INNER JOIN resources r ON r.id = s.resource_id WHERE s.id IN ("+strings.Join(placeholders, ",")+") AND s.captured_at < ? AND ("+scopeSQL+")",
				delArgs...,
			)
			if err != nil {
				return totalDeleted, fmt.Errorf("delete scoped %s: %w", table, err)
			}
			n, _ := res.RowsAffected()
			totalDeleted += n
			if len(ids) < batchLimit {
				break
			}
		}
	}
	return totalDeleted, nil
}

var _ service.DBHealthProfileRepository = (*DBDiagnosticsRepository)(nil)
