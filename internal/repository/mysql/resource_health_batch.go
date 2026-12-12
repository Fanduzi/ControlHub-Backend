package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// UpsertHealthObservationNoNotify stores a health observation and atomically
// increments the hourly resource_health_probe_buckets rollup without invoking
// notifyReadModel. Callers performing batched scheduled probing MUST invoke
// NotifyReadModelOnce at the end of the batch to avoid N-fold RCU rebuild
// storms (ADR-3 / W1-P0-5).
func (r *ResourceRepository) UpsertHealthObservationNoNotify(ctx context.Context, resourceID uint64, observation model.HealthObservation) error {
	if resourceID == 0 {
		return errors.New("resource id is required")
	}
	if err := observation.Status.Validate(); err != nil {
		return fmt.Errorf("health status: %w", err)
	}
	observation.Observer = strings.TrimSpace(observation.Observer)
	if observation.Observer == "" || len(observation.Observer) > 191 {
		return errors.New("observer must be between 1 and 191 characters")
	}
	if observation.ObservedAt.IsZero() {
		return errors.New("observedAt is required")
	}
	observedAtUTC := observation.ObservedAt.UTC().Truncate(time.Microsecond)

	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin batch health observation tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var prevObservedAt time.Time
	hasPrev := true
	if err := tx.QueryRowContext(ctx, `
		select observed_at from resource_health_observations
		where resource_id = ? and observer = ?
		for update
	`, resourceID, observation.Observer).Scan(&prevObservedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			hasPrev = false
		} else {
			return fmt.Errorf("lock health observation: %w", err)
		}
	}

	var isNewer bool
	if !hasPrev {
		res, err := tx.ExecContext(ctx, `
			insert ignore into resource_health_observations
				(resource_id, observer, health_status, observed_at)
			values (?, ?, ?, ?)
		`, resourceID, observation.Observer, observation.Status, observedAtUTC)
		if err != nil {
			return fmt.Errorf("insert health observation: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			isNewer = true
		} else {
			if err := tx.QueryRowContext(ctx, `
				select observed_at from resource_health_observations
				where resource_id = ? and observer = ?
				for update
			`, resourceID, observation.Observer).Scan(&prevObservedAt); err != nil {
				return fmt.Errorf("relock health observation: %w", err)
			}
			hasPrev = true
		}
	}
	if hasPrev {
		isNewer = observedAtUTC.After(prevObservedAt.UTC())
		if !observedAtUTC.Before(prevObservedAt.UTC()) {
			if _, err := tx.ExecContext(ctx, `
				update resource_health_observations
				set health_status = ?, observed_at = ?
				where resource_id = ? and observer = ?
			`, observation.Status, observedAtUTC, resourceID, observation.Observer); err != nil {
				return fmt.Errorf("update health observation: %w", err)
			}
		}
	}

	if isNewer {
		nowUTC, err := queryDBUTCNowTx(ctx, tx)
		if err != nil {
			return err
		}
		if !observedAtUTC.Before(nowUTC.Add(-90*24*time.Hour)) && !observedAtUTC.After(nowUTC.Add(5*time.Minute)) {
			bucketStart := observedAtUTC.Truncate(time.Hour)
			var healthyInc, warningInc, criticalInc, unknownInc uint32
			switch observation.Status {
			case model.HealthStatusHealthy:
				healthyInc = 1
			case model.HealthStatusWarning:
				warningInc = 1
			case model.HealthStatusCritical:
				criticalInc = 1
			default:
				unknownInc = 1
			}
			if _, err := tx.ExecContext(ctx, `
				insert into resource_health_probe_buckets
					(resource_id, bucket_start, total_count, healthy_count, warning_count, critical_count, unknown_count)
				values (?, ?, 1, ?, ?, ?, ?)
				on duplicate key update
					total_count = total_count + 1,
					healthy_count = healthy_count + values(healthy_count),
					warning_count = warning_count + values(warning_count),
					critical_count = critical_count + values(critical_count),
					unknown_count = unknown_count + values(unknown_count)
			`, resourceID, bucketStart, healthyInc, warningInc, criticalInc, unknownInc); err != nil {
				return fmt.Errorf("upsert health probe bucket: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit batch health observation tx: %w", err)
	}
	return nil
}

// NotifyReadModelOnce bumps the RCU control-plane snapshot epoch once after a
// batched scheduled probe run completes.
func (r *ResourceRepository) NotifyReadModelOnce(ctx context.Context) {
	if r == nil {
		return
	}
	r.notifyReadModel(ctx)
}
