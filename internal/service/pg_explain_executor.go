// Package service provides the PostgreSQL Explain runner for governed
// EXPLAIN (FORMAT JSON). Explain reads only optimizer metadata — the bare
// SELECT is never executed (ANALYZE is never requested) — so it reuses the
// read-only transaction + pinned search_path + statement_timeout session
// contract from execution without claims, witness injection, or evidence
// rows.
package service

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgExplainMaxStatementBytes bounds the wrapped EXPLAIN text sent to the
// target. GuardPG already bounds the analyzed statement; this second cap is
// a defensive bound on the wire payload.
const pgExplainMaxStatementBytes = 1 << 20 // 1 MiB

// PGExplainExecutor is the narrow runner seam the service holds. It takes
// the already-validated ConnConfig, pinned schema, and guarded SELECT, and
// returns the raw plan tree — there is no path to pass arbitrary SQL or an
// unwrapped SELECT.
type PGExplainExecutor interface {
	Explain(ctx context.Context, cfg *pgx.ConnConfig, pinnedSchema, statement string) (ExplainRawPlan, error)
	ExplainVerbose(ctx context.Context, cfg *pgx.ConnConfig, pinnedSchema, statement string) (ExplainRawPlan, error)
}

// PGExplainRunner runs EXPLAIN (FORMAT JSON) against a PostgreSQL target
// inside a read-only transaction that is always rolled back. The pool is
// opened per request from the T2-validated ConnConfig — the same discipline
// OpenPostgresPool applies to governed execution — and closed on return.
type PGExplainRunner struct {
	openPool  func(ctx context.Context, cfg *pgx.ConnConfig) (*pgxpool.Pool, error)
	poolCache *TargetPoolCache
}

// NewPGExplainRunner builds the runner with the production pool factory.
func NewPGExplainRunner() *PGExplainRunner {
	return &PGExplainRunner{}
}

// WithTargetPoolCache enables bounded target connection pool reuse for PG Explain.
func (r *PGExplainRunner) WithTargetPoolCache(cache *TargetPoolCache) *PGExplainRunner {
	r.poolCache = cache
	return r
}

// Explain wraps the guarded SELECT in EXPLAIN (FORMAT JSON) and returns the
// parsed plan tree. pinnedSchema is the resolved connection schema; it is
// bound as a set_config value (never spliced) so unqualified names resolve
// exactly as governed execution resolves them. Errors map to the shared
// sentinels: ErrQueryTimeout, ErrQueryBackendFailure, or
// ErrQueryExplainNotSupported for an unreadable plan cell.
func (r *PGExplainRunner) Explain(ctx context.Context, cfg *pgx.ConnConfig, pinnedSchema, statement string) (ExplainRawPlan, error) {
	return r.explain(ctx, cfg, pinnedSchema, statement, false)
}

// ExplainVerbose wraps the guarded SELECT in EXPLAIN (FORMAT JSON, VERBOSE) so
// PostgreSQL emits explicit "Schema" alongside "Relation Name" on every scan
// node for personal-token disclosure verification. PGExplainNormalizer strips
// all verbose Output/filter expressions before any response leaves the service.
func (r *PGExplainRunner) ExplainVerbose(ctx context.Context, cfg *pgx.ConnConfig, pinnedSchema, statement string) (ExplainRawPlan, error) {
	return r.explain(ctx, cfg, pinnedSchema, statement, true)
}

func (r *PGExplainRunner) explain(ctx context.Context, cfg *pgx.ConnConfig, pinnedSchema, statement string, verbose bool) (ExplainRawPlan, error) {
	if cfg == nil {
		return ExplainRawPlan{}, ErrQueryBackendFailure
	}
	prefix := "EXPLAIN (FORMAT JSON) "
	if verbose {
		prefix = "EXPLAIN (FORMAT JSON, VERBOSE) "
	}
	wrapped := prefix + statement
	if len(wrapped) > pgExplainMaxStatementBytes {
		return ExplainRawPlan{}, ErrQueryExplainNotSupported
	}

	var (
		pool    *pgxpool.Pool
		release func()
		err     error
	)
	switch {
	case r.openPool != nil:
		pool, err = r.openPool(ctx, cfg)
		if err == nil {
			release = pool.Close
		}
	case r.poolCache != nil:
		pool, release, err = r.poolCache.AcquirePG(ctx, cfg)
	default:
		pool, err = OpenPostgresPool(ctx, cfg)
		if err == nil {
			release = pool.Close
		}
	}
	if err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	defer release()

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	destroyConn := false
	defer func() {
		if destroyConn && r.poolCache != nil && r.openPool == nil {
			cleanup, cleanupCancel := context.WithTimeout(context.Background(), pgExecCleanupWindow)
			_ = conn.Conn().Close(cleanup)
			cleanupCancel()
		}
		conn.Release()
	}()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		destroyConn = true
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	defer func() {
		cleanup, cleanupCancel := context.WithTimeout(context.Background(), pgExecCleanupWindow)
		defer cleanupCancel()
		if rbErr := tx.Rollback(cleanup); rbErr != nil || ctx.Err() != nil {
			destroyConn = true
		}
	}()

	// Frozen session contract, same shape as governed execution: pinned
	// search_path bound as a value, UTC, then the statement budget armed
	// from the remaining attempt deadline.
	if _, err := tx.Exec(ctx,
		`SELECT pg_catalog.set_config('search_path', $1, true)`,
		pgQuoteIdent(pinnedSchema)+",pg_catalog"); err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	if _, err := tx.Exec(ctx,
		`SELECT pg_catalog.set_config('TimeZone', 'UTC', true)`); err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	if err := armExplainStatementTimeout(ctx, tx); err != nil {
		return ExplainRawPlan{}, err
	}

	rows, err := tx.Query(ctx, wrapped)
	if err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	defer rows.Close()

	if !rows.Next() {
		return ExplainRawPlan{}, ErrQueryExplainNotSupported
	}
	var raw []byte
	if err := rows.Scan(&raw); err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	if err := rows.Err(); err != nil {
		return ExplainRawPlan{}, classifyExplainDriverError(err)
	}
	if len(raw) == 0 || len(raw) > MaxExplainPlanBytes {
		return ExplainRawPlan{}, ErrQueryExplainNotSupported
	}
	var tree interface{}
	if err := json.Unmarshal(raw, &tree); err != nil {
		return ExplainRawPlan{}, ErrQueryExplainNotSupported
	}
	return ExplainRawPlan{tree: tree}, nil
}

// armExplainStatementTimeout issues SET LOCAL statement_timeout from the
// attempt deadline, identical to pgAttemptBudget.arm. A spent budget is
// classified as timeout before anything else is sent.
func armExplainStatementTimeout(ctx context.Context, tx pgx.Tx) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		return ErrQueryBackendFailure
	}
	ms, ok := pgRemainingStatementTimeoutMs(deadline, time.Now())
	if !ok {
		return ErrQueryTimeout
	}
	_, err := tx.Exec(ctx,
		`SELECT pg_catalog.set_config('statement_timeout', $1, true)`,
		strconv.FormatInt(ms, 10)+"ms")
	if err != nil {
		return classifyExplainDriverError(err)
	}
	return nil
}
