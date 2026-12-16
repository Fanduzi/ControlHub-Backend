package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fan/controlhub/internal/pgsql"
)

// openExecution builds the execution pool, acquires the single connection,
// and opens the READ ONLY transaction with the frozen G4 session settings:
// pinned search_path as a bound value (the pinned name is one identifier,
// never a spliced search_path fragment), UTC, then the first armed
// statement_timeout from the remaining budget.
func (a *pgExecAttempt) openExecution() error {
	var (
		pool *pgxpool.Pool
		err  error
	)
	if a.poolCache != nil {
		pool, a.poolRelease, err = a.poolCache.AcquirePG(a.ctx, a.cfg)
	} else {
		pool, err = OpenPostgresPool(a.ctx, a.cfg)
	}
	if err != nil {
		return err
	}
	a.execPool = pool
	conn, err := pool.Acquire(a.ctx)
	if err != nil {
		return err
	}
	a.execConn = conn
	// The backend pid is known the moment Acquire returns — record it now
	// so a later BEGIN/session/identity failure cannot erase an identity
	// the connection already proved. backend_start and the virtual xid are
	// still filled by the real identity query below; they stay absent if
	// that query never completes, never fabricated.
	a.backendPID = int32(conn.Conn().PgConn().PID())
	if pgExecAfterAcquireHook != nil {
		pgExecAfterAcquireHook(a.ctx)
	}
	tx, err := conn.BeginTx(a.ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	a.tx = tx
	ms, ok := pgRemainingStatementTimeoutMs(a.budget.deadline, time.Now())
	if !ok {
		return ErrQueryTimeout
	}
	if _, err := tx.Exec(a.ctx,
		`SELECT pg_catalog.set_config('search_path', $1, true),
		        pg_catalog.set_config('TimeZone', 'UTC', true),
		        pg_catalog.set_config('statement_timeout', $2, true)`,
		pgQuoteIdent(a.pinned)+",pg_catalog",
		strconv.FormatInt(ms, 10)+"ms",
	); err != nil {
		return err
	}
	return nil
}

// readTransactionIdentity records this backend's pid, this transaction's
// virtualtransaction, and the backend's session start — the held-lock
// evidence key the independent audit later matches, plus the identity fact a
// later remote-state probe uses to reject pid reuse. The probe reads our own
// already-granted virtualxid ExclusiveLock row while the connection is
// confirmed live — never a post-hoc lookup after the statement ends — and
// must yield exactly one non-empty identity; anything else is missing
// internal evidence, never a guessed substitute like a permanent xid. The
// session start comes from pg_stat_get_backend_* functions, NOT the
// pg_stat_activity view: a view reference would hold an AccessShareLock the
// lock audit cannot explain.
func (a *pgExecAttempt) readTransactionIdentity() error {
	ms, ok := pgRemainingStatementTimeoutMs(a.budget.deadline, time.Now())
	if !ok {
		return ErrQueryTimeout
	}
	if pgExecPreIdentityHook != nil {
		pgExecPreIdentityHook(a.ctx)
	}
	if err := a.ctx.Err(); err != nil {
		return err
	}
	// Pipeline re-arming statement_timeout with the identity SELECT in a single
	// round-trip so the timeout update takes effect before the identity probe
	// executes without adding an extra network RTT.
	var batch pgx.Batch
	batch.Queue(`SELECT pg_catalog.set_config('statement_timeout', $1, true)`, strconv.FormatInt(ms, 10)+"ms")
	batch.Queue(
		`SELECT pg_catalog.pg_backend_pid(), l.virtualtransaction,
		        pg_catalog.pg_stat_get_backend_start((
		          SELECT s.id FROM pg_catalog.pg_stat_get_backend_idset() s(id)
		           WHERE pg_catalog.pg_stat_get_backend_pid(s.id) = pg_catalog.pg_backend_pid()))
		   FROM pg_catalog.pg_locks l
		  WHERE l.pid = pg_catalog.pg_backend_pid()
		    AND l.locktype = 'virtualxid'
		    AND l.mode = 'ExclusiveLock'
		    AND l.granted`)
	br := a.tx.SendBatch(a.ctx, &batch)
	defer br.Close()

	if _, err := br.Exec(); err != nil {
		return err
	}
	rows, err := br.Query()
	if err != nil {
		return err
	}
	var (
		pid          int32
		vxid         string
		backendStart *time.Time
		n            int
	)
	for rows.Next() {
		n++
		if scanErr := rows.Scan(&pid, &vxid, &backendStart); scanErr != nil {
			rows.Close()
			return scanErr
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if err := br.Close(); err != nil {
		return err
	}
	if n != 1 || pid == 0 || vxid == "" || backendStart == nil || backendStart.IsZero() {
		return fmt.Errorf("%w: attempt transaction identity absent", pgsql.ErrEvidenceUnavailable)
	}
	a.backendPID = pid
	a.backendStart = *backendStart
	a.virtualXID = vxid
	return nil
}

// executeAndMaterialize arms the remaining budget, runs the transport SQL via
// a fresh ExecParams parse (never the prepared-statement cache), copies the
// FieldDescriptions while they are current, and streams rows into the
// private bounded buffer. The reader is always closed so the protocol
// converges before any later statement or rollback.
func (a *pgExecAttempt) executeAndMaterialize(sql string, win pgsql.PageWindow) error {
	if err := a.budget.arm(a.ctx, a.tx); err != nil {
		return err
	}
	if pgExecPreSendHook != nil {
		pgExecPreSendHook(a.ctx)
	}
	pgExecTransportCalls.Add(1)
	// Dispatched to the transport: from here the statement's remote fate is
	// indeterminate until the reader proves completion or the server
	// delivers an ErrorResponse.
	a.stmtFate = pgStmtIndeterminate
	rr := a.tx.Conn().PgConn().ExecParams(a.ctx, sql, a.paramValues, nil, nil, []int16{0})

	fds := rr.FieldDescriptions()
	a.fds = make([]pgconn.FieldDescription, len(fds))
	copy(a.fds, fds)

	var readErr error
	if len(a.fds) > pgMaxTransportColumns {
		readErr = fmt.Errorf("%w: transport carries %d columns beyond bound %d",
			pgsql.ErrEvidenceUnavailable, len(a.fds), pgMaxTransportColumns)
	}
	totalBytes := 0
	for readErr == nil {
		if err := a.ctx.Err(); err != nil {
			readErr = err
			break
		}
		if !rr.NextRow() {
			break
		}
		if int64(len(a.rows)) >= win.FetchCount {
			// A row beyond the rewritten fetch window is an internal
			// anomaly — stop now, never collect the surplus first.
			readErr = fmt.Errorf("%w: transport row %d exceeds fetch window %d",
				pgsql.ErrEvidenceUnavailable, len(a.rows)+1, win.FetchCount)
			break
		}
		vals := rr.Values()
		row := make([]*string, len(vals))
		rowOK := true
		for i, v := range vals {
			if v == nil {
				continue // SQL NULL stays nil
			}
			// Check the remaining budget before copying — an oversized
			// value is rejected without being duplicated, and the
			// subtraction cannot underflow because totalBytes never
			// exceeds the cap.
			if len(v) > pgMaxResultBytes-totalBytes {
				readErr = ErrQueryResultTooLarge
				rowOK = false
				break
			}
			s := string(v) // native wire text, copied before the next read
			row[i] = &s
			totalBytes += len(s)
		}
		if !rowOK {
			break
		}
		a.rows = append(a.rows, row)
	}
	_, closeErr := rr.Close()
	// The remote-fate fact is folded from both outcomes — a delivered
	// ErrorResponse is the server's own termination proof, a clean close
	// through ReadyForQuery is completion even when a local error already
	// ended our read, and the driver's pre-send mark proves nothing was
	// dispatched. The primary error keeps its own priority below and
	// never carries remote facts.
	a.stmtFate = pgStmtFateAfterRead(readErr, closeErr)
	if readErr != nil {
		return a.classifyTransportError(readErr)
	}
	if closeErr != nil {
		return a.classifyTransportError(closeErr)
	}
	return nil
}

// classifyPGExecTransportError narrows user-transport-stage failures onto
// controlled rejections: missing relation/privilege (frozen not-found verdict)
// and SQLSTATE 42703 (undefined_column) / 42601 (syntax_error) user validation
// errors. Only the user's own statement goes through here — observer probes
// and internal catalog reads never turn a 42501 into a user rejection.
func classifyPGExecTransportError(err error) error {
	if c := classifyPGRelationAccess(err); c != nil {
		return c
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42703":
			return &pgsql.RejectError{Code: "validation_failed", Message: "unknown column referenced in query"}
		case "42601":
			return &pgsql.RejectError{Code: "validation_failed", Message: "SQL syntax error"}
		}
	}
	return err
}

// classifyTransportError is classifyPGExecTransportError — R1-1 removed the
// plan-based SQLSTATE mapping entirely: a result-path conversion failure
// keeps the ordinary taxonomy because the parameter provenance seam has
// already isolated the caller's values on their own protocol surface.
// Timeout and cancel classification keep their existing priority in fail().
func (a *pgExecAttempt) classifyTransportError(err error) error {
	return classifyPGExecTransportError(err)
}

// fail maps an executor error onto the frozen terminal vocabulary, mirroring
// the binding gate's classifier: the attempt context is authoritative for
// cancelled-vs-timeout, controlled rejections and known sentinels pass
// through, 57014 is timeout, and everything else is the redacted internal
// failure.
func (a *pgExecAttempt) fail(err error) error {
	if err == nil {
		return nil
	}
	var re *pgsql.RejectError
	if errors.As(err, &re) {
		return re
	}
	if cerr := a.ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.Canceled) {
			return context.Canceled
		}
		return ErrQueryTimeout
	}
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return ErrQueryTimeout
	case errors.Is(err, ErrQueryTimeout), errors.Is(err, ErrQueryBackendFailure),
		errors.Is(err, ErrQueryResultTooLarge), errors.Is(err, ErrQueryValidationFailed),
		errors.Is(err, ErrQueryDisclosureBlocked), errors.Is(err, ErrQueryDisclosureBackendFailure),
		errors.Is(err, pgsql.ErrEvidenceUnavailable),
		errors.Is(err, ErrPGVersionUnsupported), errors.Is(err, ErrPGConnectFailed),
		errors.Is(err, ErrPGVersionReadFailed):
		// Classified sentinels keep their identity — the version gate's
		// verdict must stay recognizable, never flattened into a generic
		// backend failure.
		return err
	case isPGQueryCanceled(err):
		return ErrQueryTimeout
	default:
		return errPGExecInternal
	}
}

// close converges every owned resource on every exit path in a fixed order:
// ROLLBACK and execution-connection release first — under an independent
// bounded context so an already-canceled request still releases the
// transaction's locks — then the bounded remote-state observation, then the
// audit-observation pool teardown. The probe waits on no execution lock and
// no execution lock waits on the probe. A connection is always released
// before its pool is closed (Pool.Close waits on outstanding acquisitions).
// A rollback failure is reported; it never turns cached rows into a
// delivered result.
func (a *pgExecAttempt) close() error {
	first := a.releaseExecution()
	a.observeRemoteState()
	a.releasePools()
	return first
}

// releaseExecution rolls the attempt transaction back, releases the
// execution connection, and closes the execution pool. This is the fast
// half of close(): it must complete before remote observation spends its
// own window, so a canceled or failed attempt frees its locks at once.
func (a *pgExecAttempt) releaseExecution() error {
	base := a.ctx
	if base == nil {
		base = context.Background()
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(base), pgExecCleanupWindow)
	defer cancel()
	var first error
	if a.tx != nil {
		if err := a.tx.Rollback(cleanup); err != nil {
			first = fmt.Errorf("%w: attempt rollback", ErrQueryBackendFailure)
		}
		a.tx = nil
	}
	if a.execConn != nil {
		// On cancellation, timeout, rollback failure, or indeterminate remote
		// fate, close the underlying physical PG backend before releasing back
		// to a shared pool so post-cancel/timeout PID death stays deterministic.
		if a.poolRelease != nil && (first != nil || a.ctx.Err() != nil || a.stmtFate == pgStmtIndeterminate) {
			_ = a.execConn.Conn().Close(cleanup)
		}
		a.execConn.Release()
		a.execConn = nil
	}
	return first
}

// releasePools tears down both pools after the remote probe. A dead
// execution connection's destruction is asynchronous (puddle runs the
// destructor in a goroutine), so execConn.Release above has already returned
// it — Pool.Close here only waits for that bounded teardown to finish. The
// probe therefore overlaps the dead connection's drain instead of queuing
// behind it.
func (a *pgExecAttempt) releasePools() {
	if a.poolRelease != nil {
		a.poolRelease()
		a.poolRelease = nil
		a.execPool = nil
	} else if a.execPool != nil {
		a.execPool.Close()
		a.execPool = nil
	}
	if a.obsConn != nil {
		a.obsConn.Release()
		a.obsConn = nil
	}
	if a.obsPool != nil {
		a.obsPool.Close()
		a.obsPool = nil
	}
}
