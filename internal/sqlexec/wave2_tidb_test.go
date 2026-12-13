package sqlexec

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"

	"github.com/fan/controlhub/internal/model"
)

func TestTiDBDDLCompilerAnd3GateAdminControl(t *testing.T) {
	meta := sampleMySQLTableMeta()
	meta.Engine = model.DBExecEngineTiDB
	meta.ServerFlavor = "tidb"
	meta.EngineVersion = "8.0.11-TiDB-v8.5.0"
	meta.DatabaseName = "appdb"
	meta.TableName = "orders"

	stAlter, err := CompileTiDBDDL(CompileInput{
		Engine: "tidb", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32)", TableMeta: meta,
	})
	if err != nil || len(stAlter) != 1 || stAlter[0].DDLSubKind != TiDBDDLSubNative {
		t.Fatalf("CompileTiDBDDL ALTER unexpected: err=%v st=%+v", err, stAlter)
	}
	stIdx, err := CompileTiDBDDL(CompileInput{
		Engine: "tidb", DatabaseName: "appdb", SQL: "CREATE INDEX idx_orders_status ON orders (status)", TableMeta: meta,
	})
	if err != nil || len(stIdx) != 1 || stIdx[0].DDLSubKind != TiDBDDLSubAddIndex {
		t.Fatalf("CompileTiDBDDL CREATE INDEX unexpected: err=%v st=%+v", err, stIdx)
	}
	stDropIdx, err := CompileTiDBDDL(CompileInput{
		Engine: "tidb", DatabaseName: "appdb", SQL: "DROP INDEX idx_orders_status ON orders", TableMeta: meta,
	})
	if err != nil || len(stDropIdx) != 1 {
		t.Fatalf("CompileTiDBDDL DROP INDEX unexpected: err=%v st=%+v", err, stDropIdx)
	}

	for _, bad := range []string{
		"DROP TABLE orders",
		"TRUNCATE TABLE orders",
		"DROP DATABASE appdb",
		"ALTER TABLE otherdb.orders ADD COLUMN x INT",
		"ALTER TABLE orders ADD COLUMN a INT; ALTER TABLE orders ADD COLUMN b INT",
	} {
		if _, err := CompileTiDBDDL(CompileInput{
			Engine: "tidb", DatabaseName: "appdb", SQL: bad, TableMeta: meta,
		}); !errors.Is(err, ErrPlanRejected) {
			t.Errorf("expected ErrPlanRejected for %q, got %v", bad, err)
		}
	}

	// Marker embedding & structural SHOW GRANTS parser (P0 #8).
	marked, marker, err := BuildTiDBMarkedDDL(stAlter[0].RenderedSQL, "SQLEXEC-000042")
	if err != nil || marker != "ch_exec:SQLEXEC-000042" || !strings.HasPrefix(marked, "/* ch_exec:SQLEXEC-000042 */ ") {
		t.Fatalf("unexpected marked TiDB DDL: marked=%q marker=%q err=%v", marked, marker, err)
	}
	if HasTiDBAdminDDLPrivilege([]string{
		"GRANT SELECT ON `super_db`.* TO 'ddl_admin'@'%'",
		"GRANT SELECT ON *.* TO 'ddl_admin'@'%'",
		"GRANT ALL PRIVILEGES ON `appdb`.* TO 'ops'@'%'",
	}) {
		t.Fatal("non-global or username/dbname substring grants must NOT satisfy global TiDB admin privilege")
	}
	for _, validGrant := range []string{
		"GRANT SUPER ON *.* TO 'ops'@'%'",
		"GRANT RESTRICTED_DDL_ADMIN ON *.* TO 'ops'@'%'",
		"GRANT SELECT, DDL_ADMIN ON *.* TO 'ops'@'%'",
		"GRANT ALL PRIVILEGES ON *.* TO 'root'@'%' WITH GRANT OPTION",
	} {
		if !HasTiDBAdminDDLPrivilege([]string{validGrant}) {
			t.Errorf("expected valid global admin grant %q to be accepted", validGrant)
		}
	}

	// 3-Gate matrix across TiDB 7.4, 7.5.2, 8.5.0, and 8.5.5 (DXF ADD INDEX vs general DDL).
	v74 := ParseServerIdentity("tidb", "8.0.11-TiDB-v7.4.0", "")
	v75 := ParseServerIdentity("tidb", "8.0.11-TiDB-v7.5.2", "")
	v850 := ParseServerIdentity("tidb", "8.0.11-TiDB-v8.5.0", "")
	v854 := ParseServerIdentity("tidb", "8.0.11-TiDB-v8.5.4", "")
	v855 := ParseServerIdentity("tidb", "8.0.11-TiDB-v8.5.5", "")

	unambig := TiDBJobCorrelation{Unambiguous: true, JobID: 4201, MatchCount: 1}
	ambig := TiDBJobCorrelation{Ambiguous: true, MatchCount: 2, Reason: "ambiguous"}

	gateCases := []struct {
		name    string
		ver     ServerIdentity
		action  string
		isDXF   bool
		hasPriv bool
		corr    TiDBJobCorrelation
		wantOK  bool
	}{
		{"7.4 pause refused", v74, "pause", false, true, unambig, false},
		{"7.5 pause allowed", v75, "pause", false, true, unambig, true},
		{"7.5 resume allowed", v75, "resume", false, true, unambig, true},
		{"7.5 cancel allowed", v75, "cancel", false, true, unambig, true},
		{"7.5 alter ddl refused", v75, "throttle_update", false, true, unambig, false},
		{"8.5.0 general alter ddl allowed", v850, "throttle_update", false, true, unambig, true},
		{"8.5.0 DXF ADD INDEX alter ddl refused", v850, "throttle_update", true, true, unambig, false},
		{"8.5.4 DXF ADD INDEX alter ddl refused", v854, "throttle_update", true, true, unambig, false},
		{"8.5.5 DXF ADD INDEX alter ddl allowed", v855, "throttle_update", true, true, unambig, true},
		{"missing privilege refused", v855, "pause", false, false, unambig, false},
		{"ambiguous job correlation refused", v855, "cancel", false, true, ambig, false},
		{"zero correlation refused", v855, "cancel", false, true, TiDBJobCorrelation{}, false},
	}
	for _, tc := range gateCases {
		ok, reason := CheckTiDBAdminDDLGate(tc.ver, tc.action, tc.isDXF, tc.hasPriv, tc.corr)
		if ok != tc.wantOK {
			t.Errorf("%s: got allowed=%v (reason=%q), want %v", tc.name, ok, reason, tc.wantOK)
		}
	}
}

func TestTiDBJobCorrelationAndDisconnectUnknown(t *testing.T) {
	now := time.Now().UTC()
	jobs := []TiDBDDLJob{
		{JobID: 100, DBName: "appdb", TableName: "orders", State: "done", StartTime: now, Query: "/* ch_exec:SQLEXEC-000042 */ ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"},
		{JobID: 101, DBName: "appdb", TableName: "orders", State: "running", StartTime: now, Query: "/* ch_exec:SQLEXEC-000042 */ ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"},
		{JobID: 102, DBName: "appdb", TableName: "orders", State: "running", StartTime: now, Query: "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"}, // untagged!
	}

	// Strictly ignores 'done' row 100 and untagged running row 102 -> matches ONLY active marker row 101!
	corr := CorrelateTiDBDDLJob(jobs, "appdb", "orders", "SQLEXEC-000042")
	if !corr.Unambiguous || corr.JobID != 101 {
		t.Fatalf("expected unambiguous active marker job 101, got %+v", corr)
	}

	// No marker match -> refused (zero fallback to untagged job 102!).
	corrNone := CorrelateTiDBDDLJob(jobs, "appdb", "orders", "SQLEXEC-999999")
	if corrNone.Unambiguous || corrNone.MatchCount != 0 {
		t.Fatalf("expected 0 matches for unmatched execution key, got %+v", corrNone)
	}

	// Duplicate active matching marker jobs -> AMBIGUOUS refusal!
	jobsDup := append(jobs, TiDBDDLJob{
		JobID: 103, DBName: "appdb", TableName: "orders", State: "queueing", StartTime: now, Query: "/* ch_exec:SQLEXEC-000042 */ ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)",
	})
	corrDup := CorrelateTiDBDDLJob(jobsDup, "appdb", "orders", "SQLEXEC-000042")
	if corrDup.Unambiguous || !corrDup.Ambiguous || corrDup.MatchCount != 2 {
		t.Fatalf("expected ambiguous correlation on 2 active marker matches, got %+v", corrDup)
	}

	// Mid-DDL disconnect -> ExecOutcomeUnknown (requires manual reconciliation)!
	step := model.SQLExecPlanStep{Ordinal: 1, Kind: model.SQLExecModeTiDBNative}
	coords := &model.SQLExecRecoveryCoords{Engine: "tidb", TiDBStartTSO: "450000000000000001"}
	resEOF := classifyTiDBDDLError(io.EOF, coords, step, "tidb:ddl_job:101", 0, map[string]any{})
	if resEOF.Outcome != ExecOutcomeUnknown || resEOF.ErrorCode != model.SQLExecErrCommitAmbiguous {
		t.Fatalf("TiDB disconnect must return ExecOutcomeUnknown, got %+v", resEOF)
	}
	resTimeout := classifyTiDBDDLError(context.DeadlineExceeded, coords, step, "tidb:ddl_job:101", 0, map[string]any{})
	if resTimeout.Outcome != ExecOutcomeUnknown {
		t.Fatalf("TiDB timeout must return ExecOutcomeUnknown, got %+v", resTimeout)
	}

	// TiDB Error 8214 -> ExecOutcomeCancelled!
	resCancel := classifyTiDBDDLError(&mysqldriver.MySQLError{Number: 8214, Message: "Cancelled DDL job"}, coords, step, "tidb:ddl_job:101", 1, map[string]any{})
	if resCancel.Outcome != ExecOutcomeCancelled {
		t.Fatalf("TiDB 8214 must return ExecOutcomeCancelled, got %+v", resCancel)
	}

	// MySQL Error 1845/1846 -> sql_exec_ddl_algorithm_unsupported (NEVER COPY fallback!).
	ident := ParseServerIdentity("mysql", "8.0.46", "")
	res1846 := classifyMySQLDDLError(&mysqldriver.MySQLError{Number: 1846, Message: "ALGORITHM=INPLACE is not supported"}, coords, model.SQLExecPlanStep{Ordinal: 1, AlgorithmClause: "INPLACE"}, ident, 12)
	if res1846.Outcome != ExecOutcomeFailed || res1846.ErrorCode != model.SQLExecErrDDLAlgoUnsupported {
		t.Fatalf("MySQL 1846 must return sql_exec_ddl_algorithm_unsupported, got %+v", res1846)
	}

	// Rollback table naming & identifier regex safety.
	name, err := BuildPGRollbackTableName("SQLEXEC-000042")
	if err != nil || name != "rb_sqlexec_000042" || !model.IsValidPGRollbackTableName(name) {
		t.Fatalf("unexpected rollback table name: %q err=%v", name, err)
	}
	for _, badIdent := range []string{"orders", "rb_UPPER", "rb_1;DROP TABLE x", "rb_", "../etc"} {
		if model.IsValidPGRollbackTableName(badIdent) {
			t.Errorf("expected invalid rollback table identifier %q", badIdent)
		}
	}
}

type mockTiDBSession struct {
	mu          sync.Mutex
	ddlCalls    int32
	lastMarked  string
	grants      []string
	job         TiDBDDLJob
	adminCmds   []string
	adminErr    error
	ddlBlock    chan struct{}
	pollsOnRes  int
	resumeToEnd bool
}

func (m *mockTiDBSession) ExecDDL(ctx context.Context, markedSQL string) error {
	atomic.AddInt32(&m.ddlCalls, 1)
	m.mu.Lock()
	m.lastMarked = markedSQL
	m.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-m.ddlBlock:
		return nil
	}
}

func (m *mockTiDBSession) QueryActiveJobs(context.Context, string, string) ([]TiDBDDLJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return []TiDBDDLJob{m.job}, nil
}

func (m *mockTiDBSession) QueryJobByID(_ context.Context, jobID int64) (*TiDBDDLJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.job.JobID != jobID {
		return nil, nil
	}
	if m.resumeToEnd && m.job.State == "running" {
		m.pollsOnRes++
		if m.pollsOnRes >= 2 {
			m.job.State = "done"
		}
	}
	cp := m.job
	return &cp, nil
}

func (m *mockTiDBSession) QueryGrants(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.grants...), nil
}

func (m *mockTiDBSession) ExecAdmin(_ context.Context, adminSQL string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.adminCmds = append(m.adminCmds, adminSQL)
	if m.adminErr != nil {
		return m.adminErr
	}
	if strings.HasPrefix(adminSQL, "ADMIN PAUSE DDL JOBS ") {
		m.job.State = "paused"
	} else if strings.HasPrefix(adminSQL, "ADMIN RESUME DDL JOBS ") {
		m.job.State = "running"
	}
	return nil
}

func (m *mockTiDBSession) PollInterval() time.Duration { return 10 * time.Millisecond }

func TestTiDBDDL_PauseAdminErrorNoAckAndResumeWithoutResubmission(t *testing.T) {
	ident := ParseServerIdentity("tidb", "8.0.11-TiDB-v8.5.5", "")
	step := model.SQLExecPlanStep{
		Ordinal:      1,
		Kind:         model.SQLExecModeTiDBNative,
		DDLSubKind:   TiDBDDLSubNative,
		DatabaseName: "appdb",
		TableName:    "orders",
		RenderedSQL:  "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)",
	}
	coords := &model.SQLExecRecoveryCoords{Engine: "tidb", TiDBStartTSO: "450000000000000001"}

	// 1. Failed ADMIN PAUSE DDL JOBS MUST NOT ack the signal!
	failBlock := make(chan struct{})
	failSess := &mockTiDBSession{
		grants:   []string{"GRANT RESTRICTED_DDL_ADMIN ON *.* TO 'ops'@'%'"},
		job:      TiDBDDLJob{JobID: 4201, DBName: "appdb", TableName: "orders", State: "running", Query: "/* ch_exec:SQLEXEC-000077 */ ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"},
		adminErr: errors.New("tidb admin busy"),
		ddlBlock: failBlock,
	}
	go func() {
		time.Sleep(45 * time.Millisecond)
		close(failBlock)
	}()
	resFailAdmin := runTiDBDDLOnSession(context.Background(), failSess, ident, step, coords, TiDBDDLResumeState{
		ExecutionKey: "SQLEXEC-000077",
	}, BatchedExecCallbacks{
		PollControl: func(context.Context) (BatchedControlSnapshot, error) {
			return BatchedControlSnapshot{SignalSeq: 5, ControlSignal: model.SQLExecSignalPause}, nil
		},
	})
	if resFailAdmin.Outcome != ExecOutcomeSucceeded || resFailAdmin.AckedSignalSeq != 0 {
		t.Fatalf("failed ADMIN PAUSE must NOT ack signal seq 5, got outcome=%s acked=%d", resFailAdmin.Outcome, resFailAdmin.AckedSignalSeq)
	}
	if !strings.HasPrefix(failSess.lastMarked, "/* ch_exec:SQLEXEC-000077 */ ") {
		t.Fatalf("expected marker comment on submitted TiDB DDL, got %q", failSess.lastMarked)
	}

	// 2. Confirmed ADMIN PAUSE DDL JOBS -> ExecOutcomePaused with pinned external_job_ref!
	pauseSess := &mockTiDBSession{
		grants:   []string{"GRANT RESTRICTED_DDL_ADMIN ON *.* TO 'ops'@'%'"},
		job:      TiDBDDLJob{JobID: 4201, DBName: "appdb", TableName: "orders", State: "running", Query: "/* ch_exec:SQLEXEC-000077 */ ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"},
		ddlBlock: make(chan struct{}),
	}
	resPaused := runTiDBDDLOnSession(context.Background(), pauseSess, ident, step, coords, TiDBDDLResumeState{
		ExecutionKey: "SQLEXEC-000077",
	}, BatchedExecCallbacks{
		PollControl: func(context.Context) (BatchedControlSnapshot, error) {
			return BatchedControlSnapshot{SignalSeq: 2, ControlSignal: model.SQLExecSignalPause}, nil
		},
	})
	if resPaused.Outcome != ExecOutcomePaused || resPaused.ExternalJobRef != "tidb:ddl_job:4201" || resPaused.AckedSignalSeq != 2 {
		t.Fatalf("expected paused with external_job_ref=tidb:ddl_job:4201 acked=2, got %+v", resPaused)
	}

	// 3. Resume with pinned external_job_ref MUST execute ADMIN RESUME DDL JOBS 4201
	//    and observe to completion WITHOUT EVER resubmitting the original ALTER TABLE!
	pauseSess.ddlCalls = 0
	pauseSess.resumeToEnd = true
	resResumed := runTiDBDDLOnSession(context.Background(), pauseSess, ident, step, coords, TiDBDDLResumeState{
		ExecutionKey:   "SQLEXEC-000077",
		ExternalJobRef: resPaused.ExternalJobRef,
		AckedSignalSeq: resPaused.AckedSignalSeq,
	}, BatchedExecCallbacks{
		PollControl: func(context.Context) (BatchedControlSnapshot, error) {
			return BatchedControlSnapshot{SignalSeq: 3, ControlSignal: model.SQLExecSignalResume}, nil
		},
	})
	if resResumed.Outcome != ExecOutcomeSucceeded || resResumed.AckedSignalSeq != 3 || resResumed.ExternalJobRef != "tidb:ddl_job:4201" {
		t.Fatalf("expected resumed pinned TiDB DDL job to succeed, got %+v", resResumed)
	}
	if atomic.LoadInt32(&pauseSess.ddlCalls) != 0 {
		t.Fatalf("resume MUST NEVER resubmit original ALTER TABLE, got ddlCalls=%d", pauseSess.ddlCalls)
	}
	foundResumeCmd := false
	for _, cmd := range pauseSess.adminCmds {
		if cmd == "ADMIN RESUME DDL JOBS 4201" {
			foundResumeCmd = true
		}
	}
	if !foundResumeCmd {
		t.Fatalf("expected ADMIN RESUME DDL JOBS 4201, got %v", pauseSess.adminCmds)
	}
}
