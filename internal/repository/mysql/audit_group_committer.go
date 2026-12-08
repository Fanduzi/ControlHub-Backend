package mysql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fan/controlhub/internal/model"
)

const (
	defaultAuditGroupCommitWindow   = 200 * time.Microsecond
	defaultAuditGroupCommitMaxBatch = 32
	defaultAuditGroupCommitQueue    = 128
	defaultAuditGroupCommitTimeout  = 5 * time.Second
)

// AuditGroupCommitConfig tunes the synchronous execution+audit group committer.
type AuditGroupCommitConfig struct {
	Window   time.Duration
	MaxBatch int
}

type auditGroupCommitItem struct {
	ctx       context.Context
	rec       model.QueryExecutionRecord
	args      []any
	eventType string
	result    string
	done      chan auditGroupCommitOutcome
}

type auditGroupCommitOutcome struct {
	id  uint64
	err error
}

// AuditGroupCommitter coalesces concurrent keyless InsertExecutionWithAudit
// pairs into one synchronous MySQL transaction (multi-row query_executions +
// multi-row audit_events + single COMMIT fsync). No waiter ever receives a
// response until COMMIT durably succeeds, preserving Issue #34 fail-closed
// atomic evidence durability while amortizing InnoDB fsync overhead across
// concurrent writers.
//
// If a multi-row batch Exec fails (e.g. a single malformed row), the batch
// rolls back and each item retries individually on the direct single-tx path
// so one bad request never fails unrelated concurrent callers.
type AuditGroupCommitter struct {
	db       *sql.DB
	window   time.Duration
	maxBatch int

	autoIncOnce     sync.Once
	canMultiRowExec atomic.Bool

	mu        sync.Mutex
	started   bool
	closed    bool
	queue     chan auditGroupCommitItem
	done      chan struct{}
}

// NewAuditGroupCommitter creates a synchronous group committer backed by db.
// The background committer goroutine starts lazily on the first commit so
// read-only callers incur zero background goroutines. Callers should call
// Close() during graceful shutdown to drain all in-flight commits cleanly.
func NewAuditGroupCommitter(db *sql.DB, cfgs ...AuditGroupCommitConfig) *AuditGroupCommitter {
	window := defaultAuditGroupCommitWindow
	maxBatch := defaultAuditGroupCommitMaxBatch
	if len(cfgs) > 0 {
		if cfgs[0].Window > 0 {
			window = cfgs[0].Window
		}
		if cfgs[0].MaxBatch > 0 {
			maxBatch = cfgs[0].MaxBatch
		}
	}
	return &AuditGroupCommitter{
		db:       db,
		window:   window,
		maxBatch: maxBatch,
		queue:    make(chan auditGroupCommitItem, defaultAuditGroupCommitQueue),
		done:     make(chan struct{}),
	}
}

// Close stops accepting new batches, drains any queued commits synchronously,
// and waits for the background committer goroutine to exit.
func (c *AuditGroupCommitter) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		started := c.started
		c.mu.Unlock()
		if started {
			<-c.done
		}
		return
	}
	c.closed = true
	started := c.started
	if started {
		close(c.queue)
	} else {
		close(c.done)
	}
	c.mu.Unlock()
	if started {
		<-c.done
	}
}

// InsertExecutionWithAudit enqueues a keyless, non-reservation execution+audit
// pair and blocks until the batch transaction durably commits or rolls back.
func (c *AuditGroupCommitter) InsertExecutionWithAudit(
	ctx context.Context,
	rec model.QueryExecutionRecord,
	eventType, result string,
) (uint64, error) {
	if rec.ClientExecutionID != nil && *rec.ClientExecutionID != "" {
		return 0, ErrQueryExecutionClaimInvalid
	}
	args, err := executionRecordArgs(rec)
	if err != nil {
		return 0, err
	}
	if ctx.Err() != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}

	item := auditGroupCommitItem{
		ctx:       ctx,
		rec:       rec,
		args:      args,
		eventType: eventType,
		result:    result,
		done:      make(chan auditGroupCommitOutcome, 1),
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return c.insertDirect(ctx, rec, args, eventType, result)
	}
	if !c.started {
		c.started = true
		go c.loop()
	}
	select {
	case c.queue <- item:
		c.mu.Unlock()
	default:
		// Queue saturated: fall back synchronously to direct tx so callers
		// never deadlock or drop evidence.
		c.mu.Unlock()
		return c.insertDirect(ctx, rec, args, eventType, result)
	}

	out := <-item.done
	return out.id, out.err
}

func (c *AuditGroupCommitter) loop() {
	defer close(c.done)
	batch := make([]auditGroupCommitItem, 0, c.maxBatch)
	var timer *time.Timer
	for {
		first, ok := <-c.queue
		if !ok {
			return
		}
		batch = append(batch[:0], first)

		if len(batch) < c.maxBatch {
			if timer == nil {
				timer = time.NewTimer(c.window)
			} else {
				timer.Reset(c.window)
			}
			collecting := true
			for collecting && len(batch) < c.maxBatch {
				select {
				case next, ok := <-c.queue:
					if !ok {
						collecting = false
					} else {
						batch = append(batch, next)
					}
				case <-timer.C:
					collecting = false
				}
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}

		c.flushBatch(batch)
	}
}

func (c *AuditGroupCommitter) checkAutoIncrementOne(ctx context.Context) bool {
	c.autoIncOnce.Do(func() {
		var inc int
		if err := c.db.QueryRowContext(ctx, `SELECT @@auto_increment_increment`).Scan(&inc); err == nil && inc == 1 {
			c.canMultiRowExec.Store(true)
		}
	})
	return c.canMultiRowExec.Load()
}

func (c *AuditGroupCommitter) flushBatch(batch []auditGroupCommitItem) {
	if len(batch) == 0 {
		return
	}
	if len(batch) == 1 {
		item := batch[0]
		id, err := c.insertDirect(item.ctx, item.rec, item.args, item.eventType, item.result)
		item.done <- auditGroupCommitOutcome{id: id, err: err}
		return
	}

	batchCtx, cancel := context.WithTimeout(context.Background(), defaultAuditGroupCommitTimeout)
	defer cancel()

	ids, err := c.commitBatchTx(batchCtx, batch)
	if err == nil {
		for i, item := range batch {
			item.done <- auditGroupCommitOutcome{id: ids[i], err: nil}
		}
		return
	}

	// Failure isolation: if a multi-item batch failed (e.g. one invalid row
	// or transient lock/deadlock), roll back already happened inside
	// commitBatchTx; retry each item individually so valid sibling callers
	// still commit durably and only truly failing attempts fail closed.
	for _, item := range batch {
		id, singleErr := c.insertDirect(item.ctx, item.rec, item.args, item.eventType, item.result)
		item.done <- auditGroupCommitOutcome{id: id, err: singleErr}
	}
}

func (c *AuditGroupCommitter) commitBatchTx(ctx context.Context, batch []auditGroupCommitItem) ([]uint64, error) {
	useMultiRow := c.checkAutoIncrementOne(ctx)

	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	ids := make([]uint64, len(batch))
	if useMultiRow {
		const singleTuple = "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, COALESCE(?, CURRENT_TIMESTAMP(6)))"
		var execSQL strings.Builder
		execSQL.WriteString(`insert into query_executions (target_resource_id, actor_user_id, actor_machine_principal_id, engine, database_name, schema_name, statement_digest, statement_preview, full_statement, status, row_count, duration_ms, error_code, error_message, backend_pid, remote_state, client_execution_id, created_at) values `)
		execArgs := make([]any, 0, len(batch)*18)
		for i, item := range batch {
			if i > 0 {
				execSQL.WriteByte(',')
			}
			execSQL.WriteString(singleTuple)
			execArgs = append(execArgs, item.args...)
		}
		res, err := tx.ExecContext(ctx, execSQL.String(), execArgs...)
		if err != nil {
			return nil, err
		}
		affected, err := res.RowsAffected()
		if err != nil || affected != int64(len(batch)) {
			return nil, errors.New("unexpected multi-row execution insert count")
		}
		firstID, err := res.LastInsertId()
		if err != nil || firstID <= 0 {
			return nil, errors.New("invalid multi-row last insert id")
		}
		for i := range batch {
			ids[i] = uint64(firstID) + uint64(i)
		}
	} else {
		for i, item := range batch {
			res, err := tx.ExecContext(ctx, insertExecutionSQL, item.args...)
			if err != nil {
				return nil, err
			}
			id, err := res.LastInsertId()
			if err != nil || id <= 0 {
				return nil, errors.New("invalid execution last insert id")
			}
			ids[i] = uint64(id)
		}
	}

	var auditSQL strings.Builder
	auditSQL.WriteString(`insert into audit_events (actor_user_id, actor_machine_principal_id, target_resource_id, event_type, result) values `)
	auditArgs := make([]any, 0, len(batch)*5)
	for i, item := range batch {
		if i > 0 {
			auditSQL.WriteByte(',')
		}
		auditSQL.WriteString("(?, ?, ?, ?, ?)")
		auditArgs = append(auditArgs, item.args[1], item.args[2], item.rec.TargetResourceID, item.eventType, item.result)
	}
	if _, err := tx.ExecContext(ctx, auditSQL.String(), auditArgs...); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return ids, nil
}

func (c *AuditGroupCommitter) insertDirect(
	ctx context.Context,
	rec model.QueryExecutionRecord,
	args []any,
	eventType, result string,
) (uint64, error) {
	actorUserID, actorMachinePrincipalID := args[1], args[2]
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, insertExecutionSQL, args...)
	if err != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}
	id, err := res.LastInsertId()
	if err != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}
	if _, err := tx.ExecContext(ctx, insertExecutionAuditSQL, actorUserID, actorMachinePrincipalID, rec.TargetResourceID, eventType, result); err != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}
	if err := tx.Commit(); err != nil {
		recordQueryEvidencePersistenceFailure()
		return 0, errQueryEvidencePairFailed
	}
	return uint64(id), nil
}
