package mysql

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	gomysql "github.com/go-sql-driver/mysql"
)

func TestLoginRateLimitRepository_AllowBlockWindowResetRetryAndPrune(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewLoginRateLimitRepository(db)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	window := 60 * time.Second
	acctKey := "acct:1111"
	ipKey := "ip:2222"

	// 1. First attempt inserts both buckets in ascending scope_key order.
	mock.ExpectBegin()
	mock.ExpectQuery(`select scope_key, failure_count, window_started_at, blocked_until\s+from auth_login_rate_limits`).
		WithArgs(acctKey, ipKey).
		WillReturnRows(sqlmock.NewRows([]string{"scope_key", "failure_count", "window_started_at", "blocked_until"}))
	mock.ExpectExec(`insert into auth_login_rate_limits`).
		WithArgs(acctKey, 1, now, nil, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`insert into auth_login_rate_limits`).
		WithArgs(ipKey, 1, now, nil, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	allowed, err := repo.AllowLoginAttempt(context.Background(), ipKey, 10, acctKey, 2, window, now)
	if err != nil || !allowed {
		t.Fatalf("attempt 1 = (%v, %v), want (true, nil)", allowed, err)
	}

	// 2. Second attempt hits acct limit=2 -> sets blocked_until = windowStart + window.
	t2 := now.Add(5 * time.Second)
	mock.ExpectBegin()
	mock.ExpectQuery(`select scope_key, failure_count, window_started_at, blocked_until\s+from auth_login_rate_limits`).
		WithArgs(acctKey, ipKey).
		WillReturnRows(sqlmock.NewRows([]string{"scope_key", "failure_count", "window_started_at", "blocked_until"}).
			AddRow(acctKey, 1, now, nil).
			AddRow(ipKey, 1, now, nil))
	mock.ExpectExec(`update auth_login_rate_limits`).
		WithArgs(2, now, now.Add(window), t2, acctKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`update auth_login_rate_limits`).
		WithArgs(2, now, nil, t2, ipKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	allowed, err = repo.AllowLoginAttempt(context.Background(), ipKey, 10, acctKey, 2, window, t2)
	if err != nil || !allowed {
		t.Fatalf("attempt 2 = (%v, %v), want (true, nil)", allowed, err)
	}

	// 3. Third attempt sees acct blocked -> rolls back immediately without updating either bucket!
	t3 := now.Add(10 * time.Second)
	mock.ExpectBegin()
	mock.ExpectQuery(`select scope_key, failure_count, window_started_at, blocked_until\s+from auth_login_rate_limits`).
		WithArgs(acctKey, ipKey).
		WillReturnRows(sqlmock.NewRows([]string{"scope_key", "failure_count", "window_started_at", "blocked_until"}).
			AddRow(acctKey, 2, now, now.Add(window)).
			AddRow(ipKey, 2, now, nil))
	mock.ExpectRollback()

	allowed, err = repo.AllowLoginAttempt(context.Background(), ipKey, 10, acctKey, 2, window, t3)
	if err != nil || allowed {
		t.Fatalf("attempt 3 = (%v, %v), want (false, nil)", allowed, err)
	}

	// 4. Concurrent first-insert ER_DUP_ENTRY (1062) retries cleanly and succeeds!
	mock.ExpectBegin()
	mock.ExpectQuery(`select scope_key, failure_count, window_started_at, blocked_until\s+from auth_login_rate_limits`).
		WithArgs(acctKey, ipKey).
		WillReturnRows(sqlmock.NewRows([]string{"scope_key", "failure_count", "window_started_at", "blocked_until"}))
	mock.ExpectExec(`insert into auth_login_rate_limits`).
		WillReturnError(&gomysql.MySQLError{Number: 1062, Message: "Duplicate entry"})
	mock.ExpectRollback()

	mock.ExpectBegin()
	mock.ExpectQuery(`select scope_key, failure_count, window_started_at, blocked_until\s+from auth_login_rate_limits`).
		WithArgs(acctKey, ipKey).
		WillReturnRows(sqlmock.NewRows([]string{"scope_key", "failure_count", "window_started_at", "blocked_until"}).
			AddRow(acctKey, 1, now, nil))
	mock.ExpectExec(`update auth_login_rate_limits`).
		WithArgs(2, now, now.Add(window), now, acctKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`insert into auth_login_rate_limits`).
		WithArgs(ipKey, 1, now, nil, now).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	allowed, err = repo.AllowLoginAttempt(context.Background(), ipKey, 10, acctKey, 2, window, now)
	if err != nil || !allowed {
		t.Fatalf("attempt 4 (retry after 1062) = (%v, %v), want (true, nil)", allowed, err)
	}

	// 5. PruneExpiredLoginRateLimits deletes bounded batch.
	cutoff := now.Add(-5 * time.Minute)
	mock.ExpectExec(`delete from auth_login_rate_limits\s+where updated_at < \?\s+order by updated_at asc\s+limit \?`).
		WithArgs(cutoff, loginRateLimitPruneBatch).
		WillReturnResult(sqlmock.NewResult(0, 4))
	if err := repo.PruneExpiredLoginRateLimits(context.Background(), cutoff); err != nil {
		t.Fatalf("PruneExpiredLoginRateLimits: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}
