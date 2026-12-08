package mysql

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/fan/controlhub/internal/model"
)

func TestAuditGroupCommitter_CoalescesConcurrentWritesIntoSingleTx(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// Expect auto_increment_increment check + ONE transaction containing
	// multi-row execution INSERT + multi-row audit INSERT + ONE COMMIT.
	mock.ExpectQuery(`SELECT @@auto_increment_increment`).
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(1))
	mock.ExpectBegin()
	mock.ExpectExec(`insert into query_executions .* values \(.*\),\(.*\),\(.*\),\(.*\)`).
		WillReturnResult(sqlmock.NewResult(100, 4))
	mock.ExpectExec(`insert into audit_events .* values \(\?, \?, \?, \?, \?\),\(\?, \?, \?, \?, \?\),\(\?, \?, \?, \?, \?\),\(\?, \?, \?, \?, \?\)`).
		WillReturnResult(sqlmock.NewResult(500, 4))
	mock.ExpectCommit()

	committer := NewAuditGroupCommitter(db, AuditGroupCommitConfig{
		Window:   20 * time.Millisecond,
		MaxBatch: 4,
	})
	defer committer.Close()

	const n = 4
	ids := make([]uint64, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range n {
		go func(idx int) {
			defer wg.Done()
			rec := model.QueryExecutionRecord{
				TargetResourceID: uint64(10 + idx),
				ActorUserID:      1,
				Engine:           "mysql",
				StatementDigest:  "d",
				StatementPreview: "select 1",
				Status:           model.QueryExecutionSuccess,
			}
			ids[idx], errs[idx] = committer.InsertExecutionWithAudit(context.Background(), rec, "query.executed", "success")
		}(i)
	}
	wg.Wait()

	seen := make(map[uint64]bool, n)
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("caller %d err = %v", i, errs[i])
		}
		if ids[i] < 100 || ids[i] >= 104 {
			t.Fatalf("caller %d id = %d, want in [100, 103]", i, ids[i])
		}
		if seen[ids[i]] {
			t.Fatalf("duplicate execution id assigned: %d", ids[i])
		}
		seen[ids[i]] = true
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}

func TestAuditGroupCommitter_FailureIsolationAndFailClosedCounter(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	// Batch of 2 fails on Exec -> rolls back -> retries each individually:
	// first succeeds, second fails closed with errQueryEvidencePairFailed.
	mock.ExpectQuery(`SELECT @@auto_increment_increment`).
		WillReturnRows(sqlmock.NewRows([]string{"@@auto_increment_increment"}).AddRow(1))
	mock.ExpectBegin()
	mock.ExpectExec(`insert into query_executions`).
		WillReturnError(errors.New("fk violation on one row"))
	mock.ExpectRollback()

	// Individual retry #1 succeeds.
	mock.ExpectBegin()
	mock.ExpectExec(`insert into query_executions`).WillReturnResult(sqlmock.NewResult(201, 1))
	mock.ExpectExec(`insert into audit_events`).WillReturnResult(sqlmock.NewResult(301, 1))
	mock.ExpectCommit()

	// Individual retry #2 fails closed.
	mock.ExpectBegin()
	mock.ExpectExec(`insert into query_executions`).WillReturnError(errors.New("fk violation"))
	mock.ExpectRollback()

	committer := NewAuditGroupCommitter(db, AuditGroupCommitConfig{
		Window:   20 * time.Millisecond,
		MaxBatch: 2,
	})
	defer committer.Close()

	beforeFailures := QueryEvidencePersistenceFailures.Value()

	var wg sync.WaitGroup
	wg.Add(2)
	outcomes := make([]auditGroupCommitOutcome, 2)
	for i := range 2 {
		go func(idx int) {
			defer wg.Done()
			id, err := committer.InsertExecutionWithAudit(context.Background(), model.QueryExecutionRecord{
				TargetResourceID: uint64(idx + 1),
				ActorUserID:      1,
				Engine:           "mysql",
				Status:           model.QueryExecutionSuccess,
			}, "query.executed", "success")
			outcomes[idx] = auditGroupCommitOutcome{id: id, err: err}
		}(i)
	}
	wg.Wait()

	var succeeded, failed int
	for _, o := range outcomes {
		if o.err == nil {
			succeeded++
			if o.id != 201 {
				t.Fatalf("expected isolated survivor id=201, got %d", o.id)
			}
		} else {
			failed++
			if !errors.Is(o.err, errQueryEvidencePairFailed) {
				t.Fatalf("failed outcome err = %v, want errQueryEvidencePairFailed", o.err)
			}
		}
	}
	if succeeded != 1 || failed != 1 {
		t.Fatalf("got succeeded=%d failed=%d, want 1/1", succeeded, failed)
	}
	if got := QueryEvidencePersistenceFailures.Value(); got <= beforeFailures {
		t.Fatalf("expected QueryEvidencePersistenceFailures to increment: before=%d after=%d", beforeFailures, got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("sqlmock expectations: %v", err)
	}
}
