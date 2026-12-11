package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/fan/controlhub/internal/service"
)

const (
	maxAlertRateLimitTxAttempts = 3
	alertRateLimitPruneBatch    = 1000
)

// AlertIngestRateLimitRepository implements multi-replica shared rate limiting
// on alert_ingest_rate_limits (reusing the 00050 auth_login_rate_limits pattern)
// for both failed authentication (ip+integrationKey) and authenticated intake
// (integration_id).
type AlertIngestRateLimitRepository struct {
	db *sql.DB
}

// NewAlertIngestRateLimitRepository constructs a MySQL-backed AlertIngestRateLimitRepository.
func NewAlertIngestRateLimitRepository(db *sql.DB) *AlertIngestRateLimitRepository {
	return &AlertIngestRateLimitRepository{db: db}
}

// CheckAlertIngestBucket atomically increments scopeKey within window and
// returns true if the request is within limit, or false when throttled.
func (r *AlertIngestRateLimitRepository) CheckAlertIngestBucket(
	ctx context.Context,
	scopeKey string,
	limit int,
	window time.Duration,
	now time.Time,
) (bool, error) {
	if r == nil || r.db == nil || scopeKey == "" || limit <= 0 || window <= 0 {
		return true, nil
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)
	for attempt := 0; attempt < maxAlertRateLimitTxAttempts; attempt++ {
		allowed, retry, err := r.checkOnce(ctx, scopeKey, limit, window, nowUTC)
		if err != nil {
			if retry && attempt < maxAlertRateLimitTxAttempts-1 {
				continue
			}
			return false, err
		}
		return allowed, nil
	}
	return false, errors.New("alert ingest rate limit retry budget exhausted")
}

func (r *AlertIngestRateLimitRepository) checkOnce(
	ctx context.Context,
	scopeKey string,
	limit int,
	window time.Duration,
	nowUTC time.Time,
) (allowed bool, retry bool, err error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, false, fmt.Errorf("begin alert rate limit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		reqCount    int
		windowStart time.Time
		blocked     sql.NullTime
		exists      = true
	)
	err = tx.QueryRowContext(ctx, `
		select request_count, window_started_at, blocked_until
		from alert_ingest_rate_limits
		where scope_key = ?
		for update
	`, scopeKey).Scan(&reqCount, &windowStart, &blocked)
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
	} else if err != nil {
		return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("lock alert rate limit bucket: %w", err)
	}

	if exists {
		if blocked.Valid && nowUTC.Before(blocked.Time.UTC()) {
			return false, false, nil
		}
		if nowUTC.Sub(windowStart.UTC()) < window && reqCount >= limit {
			return false, false, nil
		}
	}

	var nextCount int
	var nextStart time.Time
	if !exists || nowUTC.Sub(windowStart.UTC()) >= window {
		nextCount = 1
		nextStart = nowUTC
	} else {
		nextCount = reqCount + 1
		nextStart = windowStart.UTC()
	}
	var nextBlocked any
	if nextCount > limit {
		nextBlocked = nextStart.Add(window)
	}

	if exists {
		_, err = tx.ExecContext(ctx, `
			update alert_ingest_rate_limits
			set request_count = ?, window_started_at = ?, blocked_until = ?, updated_at = ?
			where scope_key = ?
		`, nextCount, nextStart, nextBlocked, nowUTC, scopeKey)
	} else {
		_, err = tx.ExecContext(ctx, `
			insert into alert_ingest_rate_limits (scope_key, request_count, window_started_at, blocked_until, updated_at)
			values (?, ?, ?, ?, ?)
		`, scopeKey, nextCount, nextStart, nextBlocked, nowUTC)
	}
	if err != nil {
		return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("write alert rate limit bucket: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("commit alert rate limit tx: %w", err)
	}
	return true, false, nil
}

// PruneExpired removes a bounded batch of stale alert_ingest_rate_limits rows.
func (r *AlertIngestRateLimitRepository) PruneExpired(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	_, err := r.db.ExecContext(ctx, `
		delete from alert_ingest_rate_limits
		where updated_at < ?
		order by updated_at asc
		limit ?
	`, cutoff.UTC().Truncate(time.Microsecond), alertRateLimitPruneBatch)
	return err
}

var _ service.AlertIngestRateLimitStore = (*AlertIngestRateLimitRepository)(nil)
