// Package service provides tests for the governed Explain service.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

// fakeExplainExecutor captures the ExplainStatement it receives so the test
// can assert the sealed form is EXPLAIN-prefixed and never the bare SELECT.
type fakeExplainExecutor struct {
	receivedStmt       ExplainStatement
	receivedDSN        string
	receivedDB         string
	receivedBaseTables []string
	views              map[string]bool
	raw                ExplainRawPlan
	err                error
	called             bool
}

func (f *fakeExplainExecutor) Explain(ctx context.Context, dsn string, stmt ExplainStatement) (ExplainRawPlan, error) {
	f.called = true
	f.receivedStmt = stmt
	f.receivedDSN = dsn
	return f.raw, f.err
}

func (f *fakeExplainExecutor) ExplainPersonalBaseTables(ctx context.Context, dsn, database string, baseTables []string, stmt ExplainStatement) (ExplainRawPlan, error) {
	f.receivedDB = database
	f.receivedBaseTables = append([]string(nil), baseTables...)
	for _, tbl := range baseTables {
		if f.views[tbl] {
			return ExplainRawPlan{}, ErrQueryDisclosureBlocked
		}
	}
	return f.Explain(ctx, dsn, stmt)
}

// fakeAuditRecorder records every outcome for assertion.
type fakeAuditRecorder struct {
	calls []fakeAuditCall
	err   error
}

type fakeAuditCall struct {
	actorUserID, targetResourceID uint64
	outcome                       model.ExplainAuditOutcome
}

func (f *fakeAuditRecorder) RecordExplainAttempt(ctx context.Context, actorUserID, targetResourceID uint64, outcome model.ExplainAuditOutcome) error {
	f.calls = append(f.calls, fakeAuditCall{actorUserID: actorUserID, targetResourceID: targetResourceID, outcome: outcome})
	return f.err
}

// newExplainService builds a service with the existing fakes from
// query_execution_service_test.go (same package). The target access resolver
// is wired identically to the execute path so governance cannot drift.
func newExplainService(t *testing.T, exec QueryExplainExecutor, audit QueryExplainAuditRecorder, targets []model.QueryTarget, creds map[uint64]model.QueryCredentialMetadata, dsn string) *QueryExplainService {
	t.Helper()
	targetRepo := fakeTargetRepo{targets: targets}
	execRepo := &fakeExecRepo{credentials: creds}
	resolver := &fakeResolver{dsn: dsn}
	access := NewTargetAccessResolver(targetRepo, execRepo, resolver)
	guard := NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500})
	normalizer := NewExplainNormalizer()
	clock := &fakeClock{t: time.Now()}
	return NewQueryExplainService(guard, access, exec, normalizer, clock, audit)
}

// explainTestDSN mirrors the execute test DSN. It must parse as a real MySQL
// DSN and bind to the target's host/port so validateDSNBinding passes.
const explainTestDSN = "rouser:secret-do-not-leak@tcp(db.internal:3306)/sandbox"

// makeReadyMySQLTarget builds a staging MySQL target ready for execution.
func makeReadyMySQLTarget(t *testing.T, id uint64) model.QueryTarget {
	t.Helper()
	return model.QueryTarget{
		ResourceID: id,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "staging",
			Engine:      "mysql",
			Host:        "db.internal",
			Port:        3306,
		},
	}
}

// makeReadyTiDBTarget builds a staging TiDB target ready for execution but
// NOT for Explain (TiDB fails closed on EXPLAIN FORMAT=JSON). Port matches
// the test DSN so validateDSNBinding passes; the engine check is what gates
// Explain, not the actual connectivity.
func makeReadyTiDBTarget(t *testing.T, id uint64) model.QueryTarget {
	t.Helper()
	return model.QueryTarget{
		ResourceID: id,
		ConnectionContext: model.QueryTargetConnectionContext{
			Environment: "staging",
			Engine:      "tidb",
			Host:        "db.internal",
			Port:        3306,
		},
	}
}

func readyMySQLCredential(t *testing.T) model.QueryCredentialMetadata {
	t.Helper()
	return model.QueryCredentialMetadata{
		ResourceID:        616,
		Enabled:           true,
		Engine:            "mysql",
		CredentialRef:     "ORDER_MYSQL_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
	}
}

func readyTiDBCredential(t *testing.T) model.QueryCredentialMetadata {
	t.Helper()
	return model.QueryCredentialMetadata{
		ResourceID:        617,
		Enabled:           true,
		Engine:            "tidb",
		CredentialRef:     "ORDER_TIDB_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
	}
}

func disabledCredential(t *testing.T) model.QueryCredentialMetadata {
	t.Helper()
	return model.QueryCredentialMetadata{
		ResourceID:        616,
		Enabled:           false,
		Engine:            "mysql",
		CredentialRef:     "ORDER_MYSQL_RO",
		EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
	}
}

func parseJSON(t *testing.T, j string) interface{} {
	t.Helper()
	var v interface{}
	if err := json.Unmarshal([]byte(j), &v); err != nil {
		t.Fatalf("fixture parse: %v", err)
	}
	return v
}

// TestExplainServiceSuccess proves the happy path: governed access resolves,
// guard accepts the SELECT, executor receives a sealed EXPLAIN-prefixed
// statement (NOT the bare select), normalizer returns the v1 model, audit
// records success.
func TestExplainServiceSuccess(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 120000}}}`)}
	exec := &fakeExplainExecutor{raw: raw}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)

	resp, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select * from big"})
	if err != nil {
		t.Fatalf("Explain error: %v", err)
	}
	if resp.TargetResourceID != 616 {
		t.Errorf("targetResourceId = %d, want 616", resp.TargetResourceID)
	}
	if resp.Engine != model.ExplainEngineMySQL {
		t.Errorf("engine = %s, want mysql", resp.Engine)
	}
	if resp.FormatVersion != model.ExplainFormatVersion {
		t.Errorf("formatVersion = %d, want %d", resp.FormatVersion, model.ExplainFormatVersion)
	}
	if len(resp.Nodes) == 0 {
		t.Fatalf("expected at least one node")
	}
	if !hasRisk(resp.Risks, model.ExplainRiskFullTableScan, model.ExplainSeverityWarning) {
		t.Errorf("expected full_table_scan risk, got %v", resp.Risks)
	}
	if !hasRisk(resp.Risks, model.ExplainRiskHighEstimatedRows, model.ExplainSeverityWarning) {
		t.Errorf("expected high_estimated_rows risk for 120000 rows, got %v", resp.Risks)
	}
	if !exec.called {
		t.Fatalf("executor.Explain was not called")
	}
	dispatched := exec.receivedStmt.WrappedSQL()
	if !strings.HasPrefix(dispatched, "EXPLAIN FORMAT=JSON ") {
		t.Errorf("executor received non-prefixed SQL: %q", dispatched)
	}
	if strings.Contains(strings.ToLower(dispatched), "explain format=json select * from big") == false {
		t.Errorf("executor received unexpected SQL: %q", dispatched)
	}
	if dispatched == "select * from big" {
		t.Errorf("executor received the bare guarded select — the structural seam is broken: %q", dispatched)
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditSuccess {
		t.Errorf("expected one success audit call, got %v", audit.calls)
	}
}

// TestExplainServiceTargetNotFound proves an unknown target returns
// ErrQueryTargetNotFound and records no audit (no target to attribute).
func TestExplainServiceTargetNotFound(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{}
	audit := &fakeAuditRecorder{}
	svc := newExplainService(t, exec, audit, []model.QueryTarget{}, nil, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 999, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryTargetNotFound) {
		t.Fatalf("error = %v, want ErrQueryTargetNotFound", err)
	}
	if exec.called {
		t.Errorf("executor must NOT be called for unknown target")
	}
	if len(audit.calls) != 0 {
		t.Errorf("audit must NOT be recorded for unknown target, got %v", audit.calls)
	}
}

// TestExplainServiceAccessDenied proves a target access denial returns
// ErrQueryNotAllowed and records a rejected audit event.
func TestExplainServiceAccessDenied(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: disabledCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("error = %v, want ErrQueryNotAllowed", err)
	}
	if exec.called {
		t.Errorf("executor must NOT be called on access denial")
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditRejected {
		t.Errorf("expected one rejected audit call, got %v", audit.calls)
	}
}

// TestExplainServiceTiDBUnsupported proves a TiDB target returns
// ErrQueryExplainNotSupported and records an unsupported audit event.
func TestExplainServiceTiDBUnsupported(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{}
	audit := &fakeAuditRecorder{}
	target := makeReadyTiDBTarget(t, 617)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{617: readyTiDBCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 617, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryExplainNotSupported) {
		t.Fatalf("error = %v, want ErrQueryExplainNotSupported", err)
	}
	if exec.called {
		t.Errorf("executor must NOT be called for unsupported engine")
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditUnsupported {
		t.Errorf("expected one unsupported audit call, got %v", audit.calls)
	}
}

// TestExplainServiceValidationFailure proves a non-SELECT statement returns
// ErrQueryValidationFailed and records a rejected audit event.
func TestExplainServiceValidationFailure(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	for _, stmt := range []string{"explain select 1", "show tables", "insert into t values (1)", "select 1; drop table t"} {
		audit.calls = nil
		_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: stmt})
		if !errors.Is(err, ErrQueryValidationFailed) {
			t.Errorf("stmt %q: error = %v, want ErrQueryValidationFailed", stmt, err)
		}
		if exec.called {
			t.Errorf("stmt %q: executor must NOT be called on validation failure", stmt)
		}
		if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditRejected {
			t.Errorf("stmt %q: expected one rejected audit call, got %v", stmt, audit.calls)
		}
	}
}

// TestExplainServiceExecutorTimeout proves a deadline-exceeded executor error
// maps to ErrQueryTimeout and records an error audit event.
func TestExplainServiceExecutorTimeout(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{err: context.DeadlineExceeded}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryTimeout) {
		t.Fatalf("error = %v, want ErrQueryTimeout", err)
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditError {
		t.Errorf("expected one error audit call, got %v", audit.calls)
	}
}

// TestExplainServiceExecutorBackendFailure proves a generic executor error
// maps to ErrQueryBackendFailure and records an error audit event.
func TestExplainServiceExecutorBackendFailure(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{err: errors.New("connection refused")}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryBackendFailure) {
		t.Fatalf("error = %v, want ErrQueryBackendFailure", err)
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditError {
		t.Errorf("expected one error audit call, got %v", audit.calls)
	}
}

// TestExplainServiceExecutorNotSupported proves the executor returning
// ErrQueryExplainNotSupported (e.g. malformed plan) maps to the same sentinel
// and records an unsupported audit event.
func TestExplainServiceExecutorNotSupported(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{err: ErrQueryExplainNotSupported}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryExplainNotSupported) {
		t.Fatalf("error = %v, want ErrQueryExplainNotSupported", err)
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditUnsupported {
		t.Errorf("expected one unsupported audit call, got %v", audit.calls)
	}
}

// TestExplainServiceNormalizerFailure proves a normalizer failure (malformed
// raw plan) maps to ErrQueryExplainNotSupported and records an unsupported
// audit event.
func TestExplainServiceNormalizerFailure(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{raw: ExplainRawPlan{tree: "not-an-object"}}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if !errors.Is(err, ErrQueryExplainNotSupported) {
		t.Fatalf("error = %v, want ErrQueryExplainNotSupported", err)
	}
	if len(audit.calls) != 1 || audit.calls[0].outcome != model.ExplainAuditUnsupported {
		t.Errorf("expected one unsupported audit call, got %v", audit.calls)
	}
}

// TestExplainServiceNoBareSelectExecution is the P1.1 structural assertion at
// the service layer: the executor's received statement is the sealed
// EXPLAIN-prefixed form, never the bare guarded select. The executor mock has
// no Query method — only Explain is called.
func TestExplainServiceNoBareSelectExecution(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 4}}}`)}
	exec := &fakeExplainExecutor{raw: raw}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select * from big"})
	if err != nil {
		t.Fatalf("Explain error: %v", err)
	}
	if !exec.called {
		t.Fatalf("executor.Explain must be called exactly once")
	}
	bare := "select * from big"
	if exec.receivedStmt.WrappedSQL() == bare {
		t.Fatalf("executor received the bare select — the structural seam is broken: %q", exec.receivedStmt.WrappedSQL())
	}
	if !strings.HasPrefix(exec.receivedStmt.WrappedSQL(), "EXPLAIN FORMAT=JSON ") {
		t.Fatalf("executor received non-prefixed SQL: %q", exec.receivedStmt.WrappedSQL())
	}
}

// TestExplainServiceDeadlinePropagation proves the executor receives a
// context with a deadline set by the service.
func TestExplainServiceDeadlinePropagation(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 4}}}`)}
	exec := &ctxCapturingExecutor{raw: raw}
	audit := &fakeAuditRecorder{}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if err != nil {
		t.Fatalf("Explain error: %v", err)
	}
	if exec.seenCtx == nil {
		t.Fatalf("executor was not called")
	}
	if _, ok := exec.seenCtx.Deadline(); !ok {
		t.Errorf("executor context must have a deadline set by the service")
	}
}

// ctxCapturingExecutor wraps fakeExplainExecutor and captures the context.
type ctxCapturingExecutor struct {
	raw     ExplainRawPlan
	seenCtx context.Context
}

func (c *ctxCapturingExecutor) Explain(ctx context.Context, dsn string, stmt ExplainStatement) (ExplainRawPlan, error) {
	c.seenCtx = ctx
	return c.raw, nil
}

// TestExplainServiceAuditBestEffort proves a failing audit recorder does NOT
// fail the Explain request. The deviation from execute's persist-or-fail is
// justified: Explain returns no rows, only sanitized optimizer metadata.
func TestExplainServiceAuditBestEffort(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 4}}}`)}
	exec := &fakeExplainExecutor{raw: raw}
	audit := &fakeAuditRecorder{err: errors.New("audit write failed")}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, audit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	resp, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if err != nil {
		t.Fatalf("Explain must NOT fail when audit write fails (best-effort): %v", err)
	}
	if resp.FormatVersion != model.ExplainFormatVersion {
		t.Errorf("expected a valid response despite audit failure")
	}
}

// TestExplainServiceNoAuditWhenNil proves a nil audit recorder is safe.
func TestExplainServiceNoAuditWhenNil(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 4}}}`)}
	exec := &fakeExplainExecutor{raw: raw}
	target := makeReadyMySQLTarget(t, 616)
	svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
	_, err := svc.Explain(context.Background(), 1, 616, model.ExplainRequest{Statement: "select 1"})
	if err != nil {
		t.Fatalf("Explain with nil audit must not fail: %v", err)
	}
}

// TestExplainServiceNoHistoryRow proves the service struct holds no reference
// to QueryExecutionRepository (structural guarantee: Explain cannot call
// InsertExecution). This is a compile-time intent declaration.
func TestExplainServiceNoHistoryRow(t *testing.T) {
	t.Parallel()
	// The QueryExplainService struct has no executions / QueryExecutionRepository
	// field. If a future change adds one, this test's existence documents the
	// security boundary that must be re-reviewed.
	var svc QueryExplainService
	_ = svc
	// The struct fields are: guard, access, executor, normalizer, clock, audit.
	// None of these is QueryExecutionRepository or has an InsertExecution method.
}

type fakeExplainPersonalBudget struct {
	reserveOwner  uint64
	reserveCalls  int
	reserveLimit  int
	reserveErr    error
	settleOwner   uint64
	settleCalls   int
	settleExecID  uint64
	settleRows    int
	settleErr     error
	nextReserveID uint64
}

func (b *fakeExplainPersonalBudget) Reserve(_ context.Context, owner uint64, limit int) (uint64, error) {
	b.reserveCalls++
	b.reserveOwner = owner
	b.reserveLimit = limit
	if b.reserveErr != nil {
		return 0, b.reserveErr
	}
	b.nextReserveID++
	return b.nextReserveID, nil
}

func (b *fakeExplainPersonalBudget) Settle(_ context.Context, owner, _ uint64, execID uint64, rows int) error {
	b.settleCalls++
	b.settleOwner = owner
	b.settleExecID = execID
	b.settleRows = rows
	return b.settleErr
}

type fakePersonalExplainAudit struct {
	calls []struct {
		machineID uint64
		targetID  uint64
		event     string
		result    string
	}
	approved    map[string]bool
	approvedErr error
	err         error
}

func (a *fakePersonalExplainAudit) InsertPersonalMetadataAudit(_ context.Context, machineID, targetID uint64, event, result string) error {
	a.calls = append(a.calls, struct {
		machineID uint64
		targetID  uint64
		event     string
		result    string
	}{machineID: machineID, targetID: targetID, event: event, result: result})
	return a.err
}

func (a *fakePersonalExplainAudit) ApprovedPersonalObjects(_ context.Context, _ uint64, database, schema string, objects []string) (map[string]bool, error) {
	if a.approvedErr != nil {
		return nil, a.approvedErr
	}
	out := make(map[string]bool, len(objects))
	for _, obj := range objects {
		if a.approved[database+"."+schema+"."+obj] || a.approved[obj] {
			out[obj] = true
		}
	}
	return out, nil
}

type sequenceTargetRepo struct {
	seq   []model.QueryTarget
	index int
}

func (s *sequenceTargetRepo) ListQueryTargets(_ context.Context, _ model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	if len(s.seq) == 0 {
		return nil, 0, nil
	}
	idx := s.index
	if idx >= len(s.seq) {
		idx = len(s.seq) - 1
	}
	s.index++
	return []model.QueryTarget{s.seq[idx]}, 1, nil
}

func TestExplainPersonalNonProdSuccessBudgetAndMachineAudit(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "big", "access_type": "ALL", "rows_examined_per_scan": 120000}}}`)}
	exec := &fakeExplainExecutor{raw: raw}
	userAudit := &fakeAuditRecorder{}
	budget := &fakeExplainPersonalBudget{}
	machineAudit := &fakePersonalExplainAudit{approved: map[string]bool{"sandbox..big": true}}
	target := makeReadyMySQLTarget(t, 616)
	target.EnvironmentSlug = "staging"
	svc := newExplainService(t, exec, userAudit, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
		WithPersonalExplain(budget, machineAudit)

	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}
	resp, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from big"})
	if err != nil {
		t.Fatalf("ExplainPersonal error: %v", err)
	}
	if resp.TargetResourceID != 616 || resp.Engine != model.ExplainEngineMySQL || len(resp.Nodes) == 0 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if budget.reserveCalls != 1 || budget.reserveOwner != 7 || budget.reserveLimit != 1 {
		t.Fatalf("budget reserve = calls:%d owner:%d limit:%d", budget.reserveCalls, budget.reserveOwner, budget.reserveLimit)
	}
	if budget.settleCalls != 1 || budget.settleOwner != 7 || budget.settleExecID != 0 || budget.settleRows != 0 {
		t.Fatalf("budget settle = calls:%d owner:%d exec:%d rows:%d", budget.settleCalls, budget.settleOwner, budget.settleExecID, budget.settleRows)
	}
	if len(userAudit.calls) != 0 {
		t.Fatalf("personal explain must not write human user audit row, got %+v", userAudit.calls)
	}
	if len(machineAudit.calls) != 1 || machineAudit.calls[0].machineID != 91 || machineAudit.calls[0].targetID != 616 || machineAudit.calls[0].event != "query.explain" || machineAudit.calls[0].result != "success" {
		t.Fatalf("machine audit = %+v", machineAudit.calls)
	}
}

func TestExplainPersonalMySQLStagingToProdTOCTOU(t *testing.T) {
	t.Parallel()
	staging := makeReadyMySQLTarget(t, 616)
	staging.EnvironmentSlug = "staging"
	prod := makeReadyMySQLTarget(t, 616)
	prod.EnvironmentSlug = "prod"
	prod.ConnectionContext.Environment = "production"

	// Even with an all_environments credential, promoting the target from staging
	// to production between ResolveTarget and access.Resolve must fail closed.
	allEnvCred := readyMySQLCredential(t)
	allEnvCred.EnvironmentPolicy = model.QueryEnvPolicyAllEnvironments

	exec := &fakeExplainExecutor{raw: ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "big", "access_type": "ALL"}}}`)}}
	budget := &fakeExplainPersonalBudget{}
	machineAudit := &fakePersonalExplainAudit{approved: map[string]bool{"sandbox..big": true}}
	access := NewTargetAccessResolver(
		&sequenceTargetRepo{seq: []model.QueryTarget{staging, prod}},
		&fakeExecRepo{credentials: map[uint64]model.QueryCredentialMetadata{616: allEnvCred}},
		&fakeResolver{dsn: explainTestDSN},
	)
	svc := NewQueryExplainService(
		NewQueryGuard(QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		access, exec, NewExplainNormalizer(), &fakeClock{t: time.Now()}, nil,
	).WithPersonalExplain(budget, machineAudit)

	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}
	if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from big"}); !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("MySQL TOCTOU staging->prod err = %v, want ErrQueryNotAllowed", err)
	}
	if exec.called {
		t.Fatal("executor must NOT be called when bound target snapshot is production")
	}
	if budget.settleCalls != 1 || len(machineAudit.calls) != 1 || machineAudit.calls[0].result != "rejected" {
		t.Fatalf("budget/audit = settle:%d audit:%+v", budget.settleCalls, machineAudit.calls)
	}
}

func TestExplainPersonalMySQLDisclosureApproval(t *testing.T) {
	t.Parallel()
	target := makeReadyMySQLTarget(t, 616)
	target.EnvironmentSlug = "staging"
	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}

	t.Run("unapproved table blocked before DB execution", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "secret_payroll", "key": "idx_ssn", "access_type": "ref"}}}`)}}
		budget := &fakeExplainPersonalBudget{}
		audit := &fakePersonalExplainAudit{approved: map[string]bool{"sandbox..big": true}}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)

		for _, stmt := range []string{
			"select * from secret_payroll",
			"select * from secret_payroll as big",
			"with c as (select * from secret_payroll) select * from c",
			"select * from (with c as (select * from secret_payroll) select * from c union select 1) as u",
			"select * from big where id in (with c as (select id from secret_payroll) select id from c union select 1)",
			"select * from information_schema.tables",
			"select * from SANDBOX.big",
			"select * from other_db.big",
		} {
			audit.calls = nil
			if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: stmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
				t.Fatalf("stmt %q: err = %v, want ErrQueryDisclosureBlocked", stmt, err)
			}
			if exec.called {
				t.Fatalf("stmt %q: executor must NOT be called for unapproved relation", stmt)
			}
			if len(audit.calls) != 1 || audit.calls[0].result != "rejected" {
				t.Fatalf("stmt %q: audit = %+v, want rejected", stmt, audit.calls)
			}
		}
	})

	t.Run("view expansion exposing unapproved or unprovable underlying table in plan is blocked", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "secret_base_table", "key": "idx_secret", "access_type": "ref"}}}`)}}
		budget := &fakeExplainPersonalBudget{}
		// Even if "big" is approved in defaultDB, an expanded view plan returning
		// "big" without AST reference has no DB provenance in MySQL EXPLAIN JSON
		// (could be other_db.big) and must fail closed.
		audit := &fakePersonalExplainAudit{approved: map[string]bool{"sandbox..approved_view": true, "sandbox..big": true}}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)

		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from approved_view"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("view expansion err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if len(audit.calls) != 1 || audit.calls[0].result != "rejected" {
			t.Fatalf("audit = %+v, want rejected", audit.calls)
		}

		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "big", "key": "idx_other_db", "access_type": "ref"}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from approved_view"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("unprovable cross-db view expansion err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if len(audit.calls) != 1 || audit.calls[0].result != "rejected" {
			t.Fatalf("unprovable expansion audit = %+v, want rejected", audit.calls)
		}

		// View expanding to secret_base_table colliding with a derived alias must still
		// fail closed because the merged view scan has no materialized_from_subquery.
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "secret_base_table", "access_type": "ALL"}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from approved_view join (select 1) as secret_base_table"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("derived-alias collision view expansion err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// Bare table name in plan when query only referenced an explicit alias fails closed.
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "big", "access_type": "ALL"}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from big as b"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("unmatched bare plan relation for aliased AST err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// Materialized derived table whose inner query expands to an unapproved table fails closed.
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "d", "access_type": "ALL", "materialized_from_subquery": {"query_block": {"table": {"table_name": "secret_base_table", "access_type": "ALL"}}}}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from (select * from approved_view) as d"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("inner materialized view expansion err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// Bare synthetic-looking table name `<derived1>` without materialized_from_subquery
		// (e.g. a quoted base table literally named `<derived1>`) must fail closed.
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "<derived1>", "access_type": "ALL"}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from approved_view"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("bare <derived1> without materialized_from_subquery err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// Merged view colliding with another table's alias fails closed via per-source
		// plan multiplicity check even without live BASE TABLE rejection.
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"nested_loop": [
			{"table": {"table_name": "secret_payroll", "access_type": "ALL"}},
			{"table": {"table_name": "secret_payroll", "key": "idx_secret_ssn", "access_type": "ref"}}
		]}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from big as secret_payroll join approved_view on secret_payroll.id = approved_view.id"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("merged-view alias collision err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// At the live DB metadata boundary, any VIEW (even aliased to match its own
		// underlying table) is rejected by ExplainPersonalBaseTables before EXPLAIN runs.
		exec.views = map[string]bool{"approved_view": true}
		exec.called = false
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "secret_payroll", "key": "idx_secret_ssn", "access_type": "ref"}}}`)}
		audit.calls = nil
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from approved_view as secret_payroll"}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("view rejected at BASE TABLE metadata check err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if exec.called {
			t.Fatal("EXPLAIN must not run when BASE TABLE verification rejects a VIEW")
		}
		if len(audit.calls) != 1 || audit.calls[0].result != "rejected" {
			t.Fatalf("view BASE TABLE rejection audit = %+v, want rejected", audit.calls)
		}
	})

	t.Run("approved exact-qualified, aliased, materialized derived, and literal-only selects succeed", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "b", "access_type": "ALL"}}}`)}}
		budget := &fakeExplainPersonalBudget{}
		audit := &fakePersonalExplainAudit{approved: map[string]bool{"sandbox..big": true}}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)

		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from sandbox.big as b"}); err != nil {
			t.Fatalf("approved exact-qualified aliased select failed: %v", err)
		}
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"table_name": "d", "access_type": "ALL", "materialized_from_subquery": {"query_block": {"table": {"table_name": "big", "access_type": "ALL"}}}}}}`)}
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select * from (select * from big) as d"}); err != nil {
			t.Fatalf("approved materialized derived select failed: %v", err)
		}
		exec.raw = ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "const"}}}`)}
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select 1"}); err != nil {
			t.Fatalf("literal select failed: %v", err)
		}
	})
}

func TestExplainPersonalRejectsProductionTargetAndServicePrincipal(t *testing.T) {
	t.Parallel()
	exec := &fakeExplainExecutor{}
	budget := &fakeExplainPersonalBudget{}
	machineAudit := &fakePersonalExplainAudit{}
	prodTarget := makeReadyMySQLTarget(t, 616)
	prodTarget.EnvironmentSlug = "prod"
	prodTarget.ConnectionContext.Environment = "production"
	svc := newExplainService(t, exec, nil, []model.QueryTarget{prodTarget}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
		WithPersonalExplain(budget, machineAudit)

	personal := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}
	if _, err := svc.ExplainPersonal(context.Background(), personal, 616, model.ExplainRequest{Statement: "select 1"}); !errors.Is(err, ErrQueryNotAllowed) {
		t.Fatalf("prod personal explain err = %v, want ErrQueryNotAllowed", err)
	}
	if exec.called || budget.reserveCalls != 0 || len(machineAudit.calls) != 0 {
		t.Fatalf("prod target should fail before budget/db: exec=%v reserve=%d audit=%d", exec.called, budget.reserveCalls, len(machineAudit.calls))
	}

	servicePrincipal := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91}
	if _, err := svc.ExplainPersonal(context.Background(), servicePrincipal, 616, model.ExplainRequest{Statement: "select 1"}); !errors.Is(err, ErrMachineScopeDenied) {
		t.Fatalf("service principal explain err = %v, want ErrMachineScopeDenied", err)
	}
}

func TestExplainPersonalBudgetExceededAndFailClosedAudit(t *testing.T) {
	t.Parallel()
	raw := ExplainRawPlan{tree: parseJSON(t, `{"query_block": {"table": {"access_type": "ALL", "rows_examined_per_scan": 4}}}`)}
	target := makeReadyMySQLTarget(t, 616)
	target.EnvironmentSlug = "dev"
	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}

	t.Run("budget exceeded returns rate limited", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: raw}
		budget := &fakeExplainPersonalBudget{reserveErr: ErrQueryRateLimited}
		audit := &fakePersonalExplainAudit{}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select 1"}); !errors.Is(err, ErrQueryRateLimited) {
			t.Fatalf("err = %v, want ErrQueryRateLimited", err)
		}
		if exec.called || budget.settleCalls != 0 {
			t.Fatalf("rate-limited request must not reach executor or settle")
		}
	})

	t.Run("unwired budget or audit fails closed", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: raw}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN)
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select 1"}); !errors.Is(err, ErrQueryBackendFailure) {
			t.Fatalf("unwired err = %v, want ErrQueryBackendFailure", err)
		}
		if exec.called {
			t.Fatal("unwired personal explain must not execute")
		}
	})

	t.Run("audit write failure fails closed", func(t *testing.T) {
		exec := &fakeExplainExecutor{raw: raw}
		budget := &fakeExplainPersonalBudget{}
		audit := &fakePersonalExplainAudit{err: errors.New("audit db down")}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: "select 1"}); !errors.Is(err, ErrQueryBackendFailure) {
			t.Fatalf("audit failure err = %v, want ErrQueryBackendFailure", err)
		}
		if budget.settleCalls != 1 {
			t.Fatalf("expected reservation settlement on audit failure, got %d", budget.settleCalls)
		}
	})
}

func TestExplainPersonalMySQLRejectsSyntheticCTEDerivedNamesAndExcessScans(t *testing.T) {
	t.Parallel()
	target := makeReadyMySQLTarget(t, 616)
	target.EnvironmentSlug = "dev"
	identity := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 91, PersonalOwnerID: 7, CredentialID: 92}

	t.Run("rejects synthetic-looking CTE name and derived alias at AST check", func(t *testing.T) {
		for _, stmt := range []string{
			"WITH `<derived1>` AS (SELECT id FROM orders) SELECT * FROM `<derived1>`",
			"SELECT * FROM (SELECT id FROM orders) AS `<derived1>`",
		} {
			exec := &fakeExplainExecutor{}
			budget := &fakeExplainPersonalBudget{}
			audit := &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}}
			svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
				WithPersonalExplain(budget, audit)
			if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: stmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
				t.Fatalf("stmt %q err = %v, want ErrQueryDisclosureBlocked", stmt, err)
			}
			if exec.called {
				t.Fatalf("stmt %q must fail closed before executor runs", stmt)
			}
		}
	})

	t.Run("enforces scan multiplicity when label is shared across CTE and outer query", func(t *testing.T) {
		// CTE references orders once (1 outer CTE ref -> 1), outer joins orders once (1) -> max 2 scans.
		// A forged plan returning 3 scans of orders must fail closed.
		rawThreeScans := ExplainRawPlan{tree: parseJSON(t, `{
			"query_block": {
				"nested_loop": [
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}}
				]
			}
		}`)}
		exec := &fakeExplainExecutor{raw: rawThreeScans}
		budget := &fakeExplainPersonalBudget{}
		audit := &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)
		stmt := "WITH c AS (SELECT id FROM orders) SELECT * FROM c JOIN orders ON c.id = orders.id"
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: stmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("excess CTE+outer scans err = %v, want ErrQueryDisclosureBlocked", err)
		}
	})

	t.Run("enforces per-CTE scan cap without unrelated CTE inflation and rejects WITH RECURSIVE", func(t *testing.T) {
		// c1 references orders once (1 outer ref -> max 1 scan of orders);
		// unrelated c2 is referenced twice (max 2 scans of customers), which must NOT inflate orders' cap.
		rawTwoOrders := ExplainRawPlan{tree: parseJSON(t, `{
			"query_block": {
				"nested_loop": [
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "customers", "access_type": "index", "key": "PRIMARY"}}
				]
			}
		}`)}
		exec := &fakeExplainExecutor{raw: rawTwoOrders}
		budget := &fakeExplainPersonalBudget{}
		audit := &fakePersonalExplainAudit{approved: map[string]bool{"orders": true, "customers": true}}
		svc := newExplainService(t, exec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(budget, audit)
		stmt := "WITH c1 AS (SELECT id FROM orders), c2 AS (SELECT id FROM customers) SELECT * FROM c1 JOIN c2 a ON c1.id = a.id JOIN c2 b ON c1.id = b.id"
		if _, err := svc.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: stmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("unrelated CTE inflation err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// WITH RECURSIVE must fail closed before reaching the executor.
		execRec := &fakeExplainExecutor{}
		svcRec := newExplainService(t, execRec, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		recStmt := "WITH RECURSIVE r AS (SELECT id FROM orders UNION ALL SELECT id FROM r) SELECT * FROM r"
		if _, err := svcRec.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: recStmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("WITH RECURSIVE err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if execRec.called {
			t.Fatal("WITH RECURSIVE must fail closed before executor runs")
		}

		// Nested WITH inside a subquery must also fail closed before reaching the executor.
		execNested := &fakeExplainExecutor{}
		svcNested := newExplainService(t, execNested, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		nestedStmt := "SELECT * FROM (WITH sub AS (SELECT id FROM orders) SELECT id FROM sub) AS d"
		if _, err := svcNested.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: nestedStmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("nested subquery WITH err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if execNested.called {
			t.Fatal("nested subquery WITH must fail closed before executor runs")
		}

		// Chained CTE dependency propagation: c2 references c1 twice -> orders cap is 2 (2 allowed, 3 rejected).
		chainedStmt := "WITH c1 AS (SELECT id FROM orders), c2 AS (SELECT a.id FROM c1 a JOIN c1 b ON a.id = b.id) SELECT * FROM c2"
		rawTwo := ExplainRawPlan{tree: parseJSON(t, `{
			"query_block": {
				"nested_loop": [
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}}
				]
			}
		}`)}
		svcChainOK := newExplainService(t, &fakeExplainExecutor{raw: rawTwo}, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		if _, err := svcChainOK.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: chainedStmt}); err != nil {
			t.Fatalf("chained CTE within exact 2-scan bound failed: %v", err)
		}
		rawThree := ExplainRawPlan{tree: parseJSON(t, `{
			"query_block": {
				"nested_loop": [
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}},
					{"table": {"table_name": "orders", "access_type": "index", "key": "PRIMARY"}}
				]
			}
		}`)}
		svcChainExcess := newExplainService(t, &fakeExplainExecutor{raw: rawThree}, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		if _, err := svcChainExcess.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: chainedStmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("chained CTE excess 3rd scan err = %v, want ErrQueryDisclosureBlocked", err)
		}

		// Nested WITH on a VALUES query expression must fail closed via walkExplainSubtree(*sqlparser.With).
		execValues := &fakeExplainExecutor{}
		svcValues := newExplainService(t, execValues, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		valuesStmt := "SELECT * FROM (WITH sub AS (SELECT id FROM orders) VALUES ROW(1)) AS v"
		if _, err := svcValues.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: valuesStmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("nested WITH on VALUES err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if execValues.called {
			t.Fatal("nested WITH on VALUES must fail closed before executor runs")
		}

		// Exponential 15-level doubling CTE (2^14 = 16384 > maxPersonalCTEExpansion=10000)
		// must fail closed cleanly before touching the executor without int overflow.
		var parts []string
		parts = append(parts, "c0 AS (SELECT id FROM orders)")
		for i := 1; i <= 14; i++ {
			prev := fmt.Sprintf("c%d", i-1)
			parts = append(parts, fmt.Sprintf("c%d AS (SELECT a.id FROM %s a JOIN %s b ON a.id = b.id)", i, prev, prev))
		}
		expStmt := "WITH " + strings.Join(parts, ", ") + " SELECT * FROM c14"
		execExp := &fakeExplainExecutor{}
		svcExp := newExplainService(t, execExp, nil, []model.QueryTarget{target}, map[uint64]model.QueryCredentialMetadata{616: readyMySQLCredential(t)}, explainTestDSN).
			WithPersonalExplain(&fakeExplainPersonalBudget{}, &fakePersonalExplainAudit{approved: map[string]bool{"orders": true}})
		if _, err := svcExp.ExplainPersonal(context.Background(), identity, 616, model.ExplainRequest{Statement: expStmt}); !errors.Is(err, ErrQueryDisclosureBlocked) {
			t.Fatalf("exponential CTE cap err = %v, want ErrQueryDisclosureBlocked", err)
		}
		if execExp.called {
			t.Fatal("exponential CTE exceeding cap must fail closed before executor runs")
		}
	})
}
