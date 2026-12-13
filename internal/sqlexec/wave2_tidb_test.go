package sqlexec

import (
	"context"
	"errors"
	"io"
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

	// Accepts ALTER TABLE, CREATE INDEX, DROP INDEX; distinguishes ADD INDEX.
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

	// Rejects destructive statements and cross-DB refs.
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
		{JobID: 101, DBName: "appdb", TableName: "orders", State: "running", StartTime: now, Query: "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)"},
		{JobID: 102, DBName: "appdb", TableName: "other", State: "running", StartTime: now, Query: "ALTER TABLE `appdb`.`other` ADD COLUMN `tag` VARCHAR(32)"},
	}

	corr := CorrelateTiDBDDLJob(jobs, "appdb", "orders", "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)", now.Add(-time.Second), now.Add(time.Second))
	if !corr.Unambiguous || corr.JobID != 101 {
		t.Fatalf("expected unambiguous job 101, got %+v", corr)
	}

	// Duplicate concurrent matching jobs -> AMBIGUOUS refusal!
	jobsDup := append(jobs, TiDBDDLJob{
		JobID: 103, DBName: "appdb", TableName: "orders", State: "queueing", StartTime: now, Query: "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)",
	})
	corrDup := CorrelateTiDBDDLJob(jobsDup, "appdb", "orders", "ALTER TABLE `appdb`.`orders` ADD COLUMN `tag` VARCHAR(32)", now.Add(-time.Second), now.Add(time.Second))
	if corrDup.Unambiguous || !corrDup.Ambiguous || corrDup.MatchCount != 2 {
		t.Fatalf("expected ambiguous correlation on 2 concurrent matches, got %+v", corrDup)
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
