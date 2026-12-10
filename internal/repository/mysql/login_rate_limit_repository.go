package mysql

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

const (
	maxLoginRateLimitTxAttempts = 3
	loginRateLimitPruneBatch    = 1000
)

// LoginRateLimitRepository implements multi-replica shared login rate limiting
// backed by the auth_login_rate_limits MySQL table.
type LoginRateLimitRepository struct {
	db *sql.DB
}

// NewLoginRateLimitRepository constructs a MySQL-backed login rate-limit store.
func NewLoginRateLimitRepository(db *sql.DB) *LoginRateLimitRepository {
	return &LoginRateLimitRepository{db: db}
}

type loginRateBucketSpec struct {
	key   string
	limit int
}

type loginRateRow struct {
	failureCount    int
	windowStartedAt time.Time
	blockedUntil    sql.NullTime
}

// AllowLoginAttempt atomically checks and increments both the IP and account
// buckets inside a READ COMMITTED transaction with deterministic primary-key
// lock ordering. If either bucket is currently blocked or exhausted, neither
// bucket is incremented and (false, nil) is returned.
func (r *LoginRateLimitRepository) AllowLoginAttempt(
	ctx context.Context,
	ipScopeKey string,
	ipLimit int,
	accountScopeKey string,
	accountLimit int,
	window time.Duration,
	now time.Time,
) (bool, error) {
	if r == nil || r.db == nil {
		return false, errors.New("login rate limit database is not configured")
	}
	if ipScopeKey == "" || accountScopeKey == "" || ipLimit <= 0 || accountLimit <= 0 || window <= 0 {
		return false, errors.New("invalid login rate limit parameters")
	}
	nowUTC := now.UTC().Truncate(time.Microsecond)

	buckets := []loginRateBucketSpec{
		{key: ipScopeKey, limit: ipLimit},
		{key: accountScopeKey, limit: accountLimit},
	}
	slices.SortFunc(buckets, func(a, b loginRateBucketSpec) int {
		return cmp.Compare(a.key, b.key)
	})

	for attempt := 0; attempt < maxLoginRateLimitTxAttempts; attempt++ {
		allowed, retry, err := r.allowLoginAttemptOnce(ctx, buckets, window, nowUTC)
		if err != nil {
			if retry && attempt < maxLoginRateLimitTxAttempts-1 {
				continue
			}
			return false, err
		}
		return allowed, nil
	}
	return false, errors.New("login rate limit contention retry budget exhausted")
}

func (r *LoginRateLimitRepository) allowLoginAttemptOnce(
	ctx context.Context,
	buckets []loginRateBucketSpec,
	window time.Duration,
	nowUTC time.Time,
) (allowed bool, retry bool, err error) {
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, false, fmt.Errorf("begin login rate limit tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		select scope_key, failure_count, window_started_at, blocked_until
		from auth_login_rate_limits
		where scope_key in (?, ?)
		order by scope_key asc
		for update
	`, buckets[0].key, buckets[1].key)
	if err != nil {
		return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("lock login rate limit buckets: %w", err)
	}

	existing := make(map[string]loginRateRow, len(buckets))
	for rows.Next() {
		var (
			key string
			row loginRateRow
		)
		if scanErr := rows.Scan(&key, &row.failureCount, &row.windowStartedAt, &row.blockedUntil); scanErr != nil {
			_ = rows.Close()
			return false, false, fmt.Errorf("scan login rate limit bucket: %w", scanErr)
		}
		existing[key] = row
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, false, fmt.Errorf("iterate login rate limit buckets: %w", err)
	}
	_ = rows.Close()

	for _, b := range buckets {
		row, ok := existing[b.key]
		if !ok {
			continue
		}
		if row.blockedUntil.Valid && nowUTC.Before(row.blockedUntil.Time.UTC()) {
			return false, false, nil
		}
		if nowUTC.Sub(row.windowStartedAt.UTC()) < window && row.failureCount >= b.limit {
			return false, false, nil
		}
	}

	for _, b := range buckets {
		row, ok := existing[b.key]
		var (
			nextCount int
			nextStart time.Time
		)
		if !ok || nowUTC.Sub(row.windowStartedAt.UTC()) >= window {
			nextCount = 1
			nextStart = nowUTC
		} else {
			nextCount = row.failureCount + 1
			nextStart = row.windowStartedAt.UTC()
		}
		var nextBlocked any
		if nextCount >= b.limit {
			nextBlocked = nextStart.Add(window)
		}

		if ok {
			_, err = tx.ExecContext(ctx, `
				update auth_login_rate_limits
				set failure_count = ?, window_started_at = ?, blocked_until = ?, updated_at = ?
				where scope_key = ?
			`, nextCount, nextStart, nextBlocked, nowUTC, b.key)
		} else {
			_, err = tx.ExecContext(ctx, `
				insert into auth_login_rate_limits (scope_key, failure_count, window_started_at, blocked_until, updated_at)
				values (?, ?, ?, ?, ?)
			`, b.key, nextCount, nextStart, nextBlocked, nowUTC)
		}
		if err != nil {
			return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("write login rate limit bucket: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return false, isRetryableLoginRateMySQLError(err), fmt.Errorf("commit login rate limit tx: %w", err)
	}
	return true, false, nil
}

// PruneExpiredLoginRateLimits deletes a bounded batch of stale rate-limit rows
// whose updated_at < cutoff.
func (r *LoginRateLimitRepository) PruneExpiredLoginRateLimits(ctx context.Context, cutoff time.Time) error {
	if r == nil || r.db == nil {
		return nil
	}
	_, err := r.db.ExecContext(ctx, `
		delete from auth_login_rate_limits
		where updated_at < ?
		order by updated_at asc
		limit ?
	`, cutoff.UTC().Truncate(time.Microsecond), loginRateLimitPruneBatch)
	if err != nil {
		return fmt.Errorf("prune expired login rate limits: %w", err)
	}
	return nil
}

func isRetryableLoginRateMySQLError(err error) bool {
	var mysqlErr *gomysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return false
	}
	return mysqlErr.Number == 1062 || mysqlErr.Number == 1213
}
