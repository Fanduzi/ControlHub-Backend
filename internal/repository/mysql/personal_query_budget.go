// Package mysql provides persistent admission for personally owned query credentials.
package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/fan/controlhub/internal/service"
)

// Each transaction locks one existing owner row. The short lock protects both
// windows across processes and is released before a target database is contacted.
type PersonalQueryBudget struct {
	db       *sql.DB
	requests int
	rows     int
}

func NewPersonalQueryBudget(db *sql.DB, requests, rows int) *PersonalQueryBudget {
	return &PersonalQueryBudget{db: db, requests: requests, rows: rows}
}

func lockPersonalBudget(ctx context.Context, tx *sql.Tx, owner uint64) (int64, error) {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT is_active FROM users WHERE id=? FOR UPDATE`, owner).Scan(&active); err != nil || !active {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		return 0, service.ErrQueryNotAllowed
	}
	// Sample DB time after the lock. A backwards clock step must not create a new budget.
	var window int64
	err := tx.QueryRowContext(ctx, `SELECT GREATEST(UNIX_TIMESTAMP() DIV 60,COALESCE(MAX(charged_window),0),COALESCE(MAX(admitted_window),0)) FROM personal_query_reservations WHERE owner_user_id=?`, owner).Scan(&window)
	return window, err
}

// personalBudgetTx opens one budget transaction at READ COMMITTED. The
// per-owner serialization this package relies on is the users row lock, not
// gap locking: under the default REPEATABLE READ the retention DELETE locks
// index gaps that neighbouring owners' admissions also insert into, so two
// people querying at once could deadlock and surface a backend error.
func (b *PersonalQueryBudget) personalBudgetTx(ctx context.Context) (*sql.Tx, error) {
	return b.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
}

func (b *PersonalQueryBudget) Reserve(ctx context.Context, owner uint64, limit int) (uint64, error) {
	if owner == 0 || limit <= 0 || b.requests <= 0 || b.rows <= 0 {
		return 0, service.ErrQueryBackendFailure
	}
	tx, err := b.personalBudgetTx(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	window, err := lockPersonalBudget(ctx, tx, owner)
	if err != nil {
		return 0, err
	}
	// Keep the previous window for a query spanning the boundary. If an attempt
	// outlives this retention its settlement fails closed. Crashes keep the charge.
	if _, err = tx.ExecContext(ctx, `DELETE FROM personal_query_reservations WHERE owner_user_id=? AND admitted_window<? AND charged_window<?`, owner, window-1, window-1); err != nil {
		return 0, err
	}
	var calls, charged int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN admitted_window=? THEN 1 END),COALESCE(SUM(CASE WHEN charged_window=? THEN charged_rows ELSE 0 END),0) FROM personal_query_reservations WHERE owner_user_id=?`, window, window, owner).Scan(&calls, &charged); err != nil {
		return 0, err
	}
	if calls >= b.requests || limit > b.rows-charged {
		return 0, service.ErrQueryRateLimited
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO personal_query_reservations(owner_user_id,admitted_window,charged_window,charged_rows) VALUES(?,?,?,?)`, owner, window, window, limit)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return uint64(id), nil
}

// Settle records the actual delivery once, together with the terminal execution
// it paid for so the charge is reconcilable against a real execution row
// (executionID 0 means no execution was persisted). At a window boundary,
// reserve the delivery against the new minute before releasing any rows to the
// caller.
func (b *PersonalQueryBudget) Settle(ctx context.Context, owner, id, executionID uint64, delivered int) error {
	tx, err := b.personalBudgetTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	window, err := lockPersonalBudget(ctx, tx, owner)
	if err != nil {
		return err
	}
	var previous int64
	var reserved int
	if err = tx.QueryRowContext(ctx, `SELECT charged_window,charged_rows FROM personal_query_reservations WHERE id=? AND owner_user_id=? AND settled=FALSE FOR UPDATE`, id, owner).Scan(&previous, &reserved); err != nil {
		return err
	}
	if delivered < 0 || delivered > reserved {
		return fmt.Errorf("invalid personal query settlement")
	}
	var refused bool
	if previous != window && delivered > 0 {
		var used int
		if err = tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(charged_rows),0) FROM personal_query_reservations WHERE owner_user_id=? AND charged_window=?`, owner, window).Scan(&used); err != nil {
			return err
		}
		if delivered > b.rows-used {
			refused = true
			delivered = 0
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE personal_query_reservations SET charged_rows=?,charged_window=?,settled=TRUE,execution_id=NULLIF(?,0) WHERE id=? AND owner_user_id=?`, delivered, window, executionID, id, owner); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if refused {
		return service.ErrQueryRateLimited
	}
	return nil
}
