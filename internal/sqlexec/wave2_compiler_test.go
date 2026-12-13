package sqlexec

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestParseServerIdentity(t *testing.T) {
	cases := []struct {
		engine         string
		ver            string
		comment        string
		wantFlavor     string
		wantMajor      int
		wantMinor      int
		wantPatch      int
		wantRowVers    bool
		wantInstantDDL bool
		wantShowBinlog bool
	}{
		{"mysql", "5.7.44-log", "MySQL Community Server (GPL)", "mysql_57", 5, 7, 44, false, false, false},
		{"mysql", "8.0.28", "MySQL Community Server - GPL", "mysql_80", 8, 0, 28, false, true, false},
		{"mysql", "8.0.46", "MySQL Community Server - GPL", "mysql_80", 8, 0, 46, true, true, false},
		{"mysql", "8.4.10", "MySQL Community Server - GPL", "mysql_84", 8, 4, 10, true, true, true},
		{"mysql", "5.7.44-48", "Percona Server (GPL), Release 48", "percona_57", 5, 7, 44, false, false, false},
		{"mysql", "8.0.36-28", "Percona Server (GPL), Release 28", "percona_80", 8, 0, 36, true, true, false},
		{"mysql", "8.4.3-3", "Percona Server (GPL)", "percona_84", 8, 4, 3, true, true, true},
		{"mysql", "10.6.18-MariaDB", "mariadb.org binary distribution", "mariadb_106", 10, 6, 18, false, true, false},
		{"mysql", "10.11.20-MariaDB-ubu2204", "mariadb.org binary distribution", "mariadb_1011", 10, 11, 20, false, true, false},
		{"mysql", "11.4.4-MariaDB-ubu2404", "mariadb.org binary distribution", "mariadb_114", 11, 4, 4, false, true, false},
		{"mysql", "11.8.10-MariaDB", "mariadb.org binary distribution", "mariadb_118", 11, 8, 10, false, true, false},
		{"tidb", "8.0.11-TiDB-v7.5.2", "TiDB Server", "tidb", 7, 5, 2, false, false, false},
		{"tidb", "8.0.11-TiDB-v8.5.0", "TiDB Server", "tidb", 8, 5, 0, false, false, false},
		{"tidb", "8.0.11-TiDB-v8.5.5", "TiDB Server", "tidb", 8, 5, 5, false, false, false},
		{"postgresql", "16.4 (Debian 16.4-1)", "", "postgresql", 16, 4, 0, false, false, false},
	}

	for _, tc := range cases {
		id := ParseServerIdentity(tc.engine, tc.ver, tc.comment)
		if id.Flavor != tc.wantFlavor || id.Major != tc.wantMajor || id.Minor != tc.wantMinor || id.Patch != tc.wantPatch {
			t.Errorf("ParseServerIdentity(%q,%q,%q) = (%s %d.%d.%d), want (%s %d.%d.%d)",
				tc.engine, tc.ver, tc.comment, id.Flavor, id.Major, id.Minor, id.Patch, tc.wantFlavor, tc.wantMajor, tc.wantMinor, tc.wantPatch)
		}
		if got := id.SupportsInnoDBRowVersionCounter(); got != tc.wantRowVers {
			t.Errorf("%s SupportsInnoDBRowVersionCounter = %v, want %v", tc.ver, got, tc.wantRowVers)
		}
		if got := id.SupportsMySQLInstantDDL(); got != tc.wantInstantDDL {
			t.Errorf("%s SupportsMySQLInstantDDL = %v, want %v", tc.ver, got, tc.wantInstantDDL)
		}
		if got := id.UsesShowBinaryLogStatus(); got != tc.wantShowBinlog {
			t.Errorf("%s UsesShowBinaryLogStatus = %v, want %v", tc.ver, got, tc.wantShowBinlog)
		}
	}
}

func TestCompileDMLBatched_MySQLAndPostgreSQL(t *testing.T) {
	mysqlMeta := sampleMySQLTableMeta()
	mysqlMeta.DatabaseName = "appdb"
	mysqlMeta.TableName = "orders"
	pgMeta := samplePGTableMeta()
	pgMeta.DatabaseName = "execpg"
	pgMeta.TableName = "orders"

	// Batched DML allows non-PK closed-grammar WHERE predicate.
	steps, err := CompileDMLBatched(CompileInput{
		Engine:       model.DBExecEngineMySQL,
		DatabaseName: "appdb",
		SQL:          "UPDATE orders SET status = 'archived' WHERE status = 'pending'",
		Bounds: model.SQLExecPlanBounds{
			MaxAffectedRows: 50000,
			BatchSize:       1000,
			SleepMs:         50,
			MaxLagMs:        2000,
			LagCheckMode:    model.SQLExecLagCheckAuto,
		},
		TableMeta: mysqlMeta,
	})
	if err != nil {
		t.Fatalf("CompileDMLBatched MySQL failed: %v", err)
	}
	if len(steps) != 1 || steps[0].Kind != model.SQLExecModeDMLBatched {
		t.Fatalf("unexpected step: %+v", steps)
	}
	if !strings.Contains(steps[0].LockSelectSQL, cursorPredicatePlaceholder) || !strings.Contains(steps[0].LockSelectSQL, batchSizePlaceholder) {
		t.Fatalf("missing cursor/batch placeholders in %q", steps[0].LockSelectSQL)
	}

	// Reject enableLocalRollback on MySQL.
	_, err = CompileDMLBatched(CompileInput{
		Engine:       model.DBExecEngineMySQL,
		DatabaseName: "appdb",
		SQL:          "UPDATE orders SET status = 'archived' WHERE status = 'pending'",
		Bounds: model.SQLExecPlanBounds{
			MaxAffectedRows:     5000,
			BatchSize:           500,
			EnableLocalRollback: true,
			RollbackTTLHours:    24,
		},
		TableMeta: mysqlMeta,
	})
	if !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("expected ErrPlanRejected for enableLocalRollback on MySQL, got %v", err)
	}

	// Accept enableLocalRollback on PostgreSQL with valid TTL.
	pgSteps, err := CompileDMLBatched(CompileInput{
		Engine:       model.DBExecEnginePostgreSQL,
		DatabaseName: "execpg",
		SchemaName:   "public",
		SQL:          "DELETE FROM orders WHERE status = 'expired'",
		Bounds: model.SQLExecPlanBounds{
			MaxAffectedRows:     20000,
			BatchSize:           500,
			SleepMs:             25,
			MaxLagMs:            0,
			LagCheckMode:        model.SQLExecLagCheckAuto,
			EnableLocalRollback: true,
			RollbackTTLHours:    24,
		},
		TableMeta: pgMeta,
	})
	if err != nil {
		t.Fatalf("CompileDMLBatched PG failed: %v", err)
	}
	if len(pgSteps) != 1 || pgSteps[0].DMLKind != "delete" || pgSteps[0].SchemaName != "public" {
		t.Fatalf("unexpected PG batched step: %+v", pgSteps)
	}

	// Reject PG ONLY / inheritance / tautology / missing WHERE / invalid batchSize.
	badInputs := []struct {
		name string
		in   CompileInput
	}{
		{"missing where", CompileInput{Engine: "mysql", DatabaseName: "appdb", SQL: "UPDATE orders SET status='x'", Bounds: model.SQLExecPlanBounds{MaxAffectedRows: 1000, BatchSize: 500}, TableMeta: mysqlMeta}},
		{"tautology", CompileInput{Engine: "mysql", DatabaseName: "appdb", SQL: "UPDATE orders SET status='x' WHERE 1=1", Bounds: model.SQLExecPlanBounds{MaxAffectedRows: 1000, BatchSize: 500}, TableMeta: mysqlMeta}},
		{"batchSize too small", CompileInput{Engine: "mysql", DatabaseName: "appdb", SQL: "UPDATE orders SET status='x' WHERE status='pending'", Bounds: model.SQLExecPlanBounds{MaxAffectedRows: 1000, BatchSize: 50}, TableMeta: mysqlMeta}},
		{"pg ONLY", CompileInput{Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public", SQL: "UPDATE ONLY orders SET status='x' WHERE status='pending'", Bounds: model.SQLExecPlanBounds{MaxAffectedRows: 1000, BatchSize: 500}, TableMeta: pgMeta}},
		{"required lag with maxLagMs=0", CompileInput{Engine: "mysql", DatabaseName: "appdb", SQL: "UPDATE orders SET status='x' WHERE status='pending'", Bounds: model.SQLExecPlanBounds{MaxAffectedRows: 1000, BatchSize: 500, MaxLagMs: 0, LagCheckMode: "required"}, TableMeta: mysqlMeta}},
	}
	for _, tc := range badInputs {
		if _, err := CompileDMLBatched(tc.in); !errors.Is(err, ErrPlanRejected) {
			t.Errorf("%s: expected ErrPlanRejected, got %v", tc.name, err)
		}
	}
}

func TestCompileMySQLDDL_InstantInplaceAndRowVersionCap(t *testing.T) {
	baseMeta := sampleMySQLTableMeta()
	baseMeta.DatabaseName = "appdb"
	baseMeta.TableName = "orders"

	// 1. MySQL 5.7 MUST reject mysql_instant!
	meta57 := baseMeta
	meta57.EngineVersion = "5.7.44"
	meta57.ServerFlavor = "mysql_57"
	if _, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: meta57,
	}); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("MySQL 5.7 must reject mysql_instant, got %v", err)
	}

	// 2. MySQL 5.7 accepts mysql_inplace with ALGORITHM=INPLACE, LOCK=NONE.
	steps57, err := CompileMySQLDDL(model.SQLExecModeMySQLInplace, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD INDEX idx_status (status)", TableMeta: meta57,
	})
	if err != nil {
		t.Fatalf("MySQL 5.7 mysql_inplace failed: %v", err)
	}
	if !strings.Contains(steps57[0].RenderedSQL, "ALGORITHM=INPLACE, LOCK=NONE") {
		t.Fatalf("MySQL 5.7 mysql_inplace rendered = %q", steps57[0].RenderedSQL)
	}

	// 3. MySQL 8.0/8.4 mysql_instant MUST render ALGORITHM=INSTANT and STRICTLY OMIT LOCK=...
	rv63 := int64(63)
	meta80 := baseMeta
	meta80.EngineVersion = "8.0.46"
	meta80.ServerFlavor = "mysql_80"
	meta80.InnoDBTotalRowVers = &rv63
	steps80, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: meta80,
	})
	if err != nil {
		t.Fatalf("MySQL 8.0 mysql_instant (row_versions=63) failed: %v", err)
	}
	if !strings.HasSuffix(steps80[0].RenderedSQL, "ALGORITHM=INSTANT") || strings.Contains(strings.ToUpper(steps80[0].RenderedSQL), "LOCK=") {
		t.Fatalf("MySQL 8.0 mysql_instant must render ALGORITHM=INSTANT without LOCK=, got %q", steps80[0].RenderedSQL)
	}

	// 4. MySQL 8.0/8.4 TOTAL_ROW_VERSIONS >= 64 MUST fail closed!
	rv64 := int64(64)
	meta80Cap := meta80
	meta80Cap.InnoDBTotalRowVers = &rv64
	if _, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: meta80Cap,
	}); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("expected ErrPlanRejected when TOTAL_ROW_VERSIONS=64, got %v", err)
	}

	// 4b. MySQL 8.0.29+ unreadable TOTAL_ROW_VERSIONS (nil) MUST fail closed!
	meta80Nil := meta80
	meta80Nil.InnoDBTotalRowVers = nil
	meta80Nil.InnoDBTotalRowVersErr = "access denied"
	if _, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: meta80Nil,
	}); !errors.Is(err, ErrPlanRejected) {
		t.Fatalf("expected ErrPlanRejected when TOTAL_ROW_VERSIONS is unreadable on MySQL 8.0.46, got %v", err)
	}
	// MySQL 8.0.28 (< 8.0.29) does not expose TOTAL_ROW_VERSIONS and must remain unaffected.
	meta8028 := meta80
	meta8028.EngineVersion = "8.0.28"
	meta8028.InnoDBTotalRowVers = nil
	if _, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: meta8028,
	}); err != nil {
		t.Fatalf("MySQL 8.0.28 (< 8.0.29) should not require TOTAL_ROW_VERSIONS, got %v", err)
	}

	// 5. MariaDB 11.4: mysql_instant renders ALGORITHM=INSTANT (no LOCK); mysql_inplace renders ALGORITHM=NOCOPY, LOCK=NONE.
	metaMaria := baseMeta
	metaMaria.EngineVersion = "11.4.4-MariaDB"
	metaMaria.ServerFlavor = "mariadb_114"
	metaMaria.InnoDBTotalRowVers = nil
	mInst, err := CompileMySQLDDL(model.SQLExecModeMySQLInstant, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD COLUMN tag VARCHAR(32) NULL", TableMeta: metaMaria,
	})
	if err != nil || !strings.HasSuffix(mInst[0].RenderedSQL, "ALGORITHM=INSTANT") || strings.Contains(strings.ToUpper(mInst[0].RenderedSQL), "LOCK=") {
		t.Fatalf("MariaDB mysql_instant unexpected: err=%v steps=%+v", err, mInst)
	}
	mInpl, err := CompileMySQLDDL(model.SQLExecModeMySQLInplace, CompileInput{
		Engine: "mysql", DatabaseName: "appdb", SQL: "ALTER TABLE orders ADD INDEX idx_status (status)", TableMeta: metaMaria,
	})
	if err != nil || !strings.Contains(mInpl[0].RenderedSQL, "ALGORITHM=NOCOPY, LOCK=NONE") {
		t.Fatalf("MariaDB mysql_inplace must render ALGORITHM=NOCOPY, LOCK=NONE, got err=%v steps=%+v", err, mInpl)
	}

	// 6. Reject destructive / forbidden DDL clauses.
	for _, badSQL := range []string{
		"DROP TABLE orders",
		"DROP DATABASE appdb",
		"TRUNCATE TABLE orders",
		"ALTER TABLE otherdb.orders ADD COLUMN x INT",
		"ALTER TABLE orders ADD COLUMN x INT, ALGORITHM=COPY",
		"ALTER TABLE orders ADD COLUMN x INT, LOCK=EXCLUSIVE",
		"ALTER TABLE orders ADD COLUMN x INT, LOCK=SHARED",
		"ALTER TABLE orders ENGINE=MyISAM",
		"ALTER TABLE orders ADD COLUMN a INT; ALTER TABLE orders ADD COLUMN b INT",
	} {
		if _, err := CompileMySQLDDL(model.SQLExecModeMySQLInplace, CompileInput{
			Engine: "mysql", DatabaseName: "appdb", SQL: badSQL, TableMeta: meta80,
		}); !errors.Is(err, ErrPlanRejected) {
			t.Errorf("expected ErrPlanRejected for %q, got %v", badSQL, err)
		}
	}
}

func TestCompilePGDDL_ConcurrentIndexTwoPhaseConstraintAndFastAlter(t *testing.T) {
	pgMeta := samplePGTableMeta()
	pgMeta.DatabaseName = "execpg"
	pgMeta.TableName = "orders"

	// 1. CREATE INDEX CONCURRENTLY -> 1 step with objectName.
	idxSteps, err := CompilePGDDL(CompileInput{
		Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public",
		SQL: "CREATE UNIQUE INDEX CONCURRENTLY idx_orders_status ON orders (status)", TableMeta: pgMeta,
	})
	if err != nil || len(idxSteps) != 1 || idxSteps[0].DDLSubKind != PGDDLSubCreateIndexConcurrent || idxSteps[0].ObjectName != "idx_orders_status" {
		t.Fatalf("CREATE INDEX CONCURRENTLY unexpected: err=%v steps=%+v", err, idxSteps)
	}

	// 2. DROP INDEX CONCURRENTLY -> 1 step.
	dropSteps, err := CompilePGDDL(CompileInput{
		Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public",
		SQL: "DROP INDEX CONCURRENTLY IF EXISTS idx_orders_status", TableMeta: pgMeta,
	})
	if err != nil || len(dropSteps) != 1 || dropSteps[0].DDLSubKind != PGDDLSubDropIndexConcurrent {
		t.Fatalf("DROP INDEX CONCURRENTLY unexpected: err=%v steps=%+v", err, dropSteps)
	}

	// 3. Two-phase ADD CONSTRAINT CHECK -> 2 durable steps (NOT VALID + VALIDATE).
	chkSteps, err := CompilePGDDL(CompileInput{
		Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public",
		SQL: "ALTER TABLE orders ADD CONSTRAINT chk_status_nonempty CHECK (status <> '')", TableMeta: pgMeta,
	})
	if err != nil || len(chkSteps) != 2 {
		t.Fatalf("two-phase CHECK expected 2 steps, got err=%v steps=%+v", err, chkSteps)
	}
	if chkSteps[0].DDLSubKind != PGDDLSubAddConstraintNotValid || !strings.Contains(strings.ToUpper(chkSteps[0].RenderedSQL), "NOT VALID") {
		t.Fatalf("step 1 must render NOT VALID, got %+v", chkSteps[0])
	}
	if chkSteps[1].DDLSubKind != PGDDLSubValidateConstraint || !strings.Contains(strings.ToUpper(chkSteps[1].RenderedSQL), "VALIDATE CONSTRAINT") {
		t.Fatalf("step 2 must render VALIDATE CONSTRAINT, got %+v", chkSteps[1])
	}

	// 4. Metadata-only fast ALTER TABLE (ADD COLUMN nullable, ADD COLUMN NOT NULL DEFAULT const, DROP NOT NULL, SET/DROP DEFAULT, RENAME COLUMN).
	for _, okSQL := range []string{
		"ALTER TABLE orders ADD COLUMN note TEXT",
		"ALTER TABLE orders ADD COLUMN active BOOLEAN NOT NULL DEFAULT FALSE",
		"ALTER TABLE orders ALTER COLUMN status DROP NOT NULL",
		"ALTER TABLE orders ALTER COLUMN status SET DEFAULT 'open'",
		"ALTER TABLE orders ALTER COLUMN status DROP DEFAULT",
		"ALTER TABLE orders RENAME COLUMN status TO order_status",
	} {
		st, err := CompilePGDDL(CompileInput{
			Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public",
			SQL: okSQL, TableMeta: pgMeta,
		})
		if err != nil || len(st) != 1 || st[0].DDLSubKind != PGDDLSubFastAlter {
			t.Errorf("expected pg_fast_alter for %q, got err=%v st=%+v", okSQL, err, st)
		}
	}

	// 5. Reject unsafe PG DDL!
	for _, badSQL := range []string{
		"CREATE INDEX idx_non_concurrent ON orders (status)",
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_ifne ON orders (status)",
		"CREATE INDEX CONCURRENTLY ON orders (status)", // unnamed!
		"DROP INDEX idx_non_concurrent",
		"DROP INDEX CONCURRENTLY idx_orders_status CASCADE",
		"DROP TABLE orders",
		"TRUNCATE TABLE orders",
		"CLUSTER orders",
		"VACUUM FULL orders",
		"REINDEX TABLE orders",
		"ALTER TABLE orders ALTER COLUMN status TYPE INT USING status::int",
		"ALTER TABLE orders ALTER COLUMN status SET NOT NULL",
		"ALTER TABLE orders DROP COLUMN status",
		"ALTER TABLE orders ADD COLUMN seq SERIAL",
		"ALTER TABLE orders ADD COLUMN rnd DOUBLE PRECISION DEFAULT random()",
		"ALTER TABLE orders ADD CONSTRAINT CHECK (status <> '')", // unnamed constraint
		"ALTER TABLE otherdb.public.orders ADD COLUMN x TEXT",
	} {
		if _, err := CompilePGDDL(CompileInput{
			Engine: "postgresql", DatabaseName: "execpg", SchemaName: "public",
			SQL: badSQL, TableMeta: pgMeta,
		}); !errors.Is(err, ErrPlanRejected) {
			t.Errorf("expected ErrPlanRejected for %q, got %v", badSQL, err)
		}
	}
}

func TestWave2ReviewHardening_UnitGuards(t *testing.T) {
	// P0 #7: 4-gate PG INVALID index ownership verification.
	pre := map[uint32]struct{}{1001: {}}
	if pgIndexEligibleForInvalidCleanup(pgIndexInfo{oid: 1001, indrelid: 50, relname: "idx_a", indisvalid: false}, 50, "idx_a", pre) {
		t.Fatal("pre-existing OID must NOT be eligible for cleanup")
	}
	if pgIndexEligibleForInvalidCleanup(pgIndexInfo{oid: 1002, indrelid: 99, relname: "idx_a", indisvalid: false}, 50, "idx_a", pre) {
		t.Fatal("index on different table OID must NOT be eligible for cleanup")
	}
	if pgIndexEligibleForInvalidCleanup(pgIndexInfo{oid: 1002, indrelid: 50, relname: "idx_other", indisvalid: false}, 50, "idx_a", pre) {
		t.Fatal("index with different name must NOT be eligible for cleanup")
	}
	if pgIndexEligibleForInvalidCleanup(pgIndexInfo{oid: 1002, indrelid: 50, relname: "idx_a", indisvalid: true}, 50, "idx_a", pre) {
		t.Fatal("valid index must NOT be eligible for cleanup")
	}
	if !pgIndexEligibleForInvalidCleanup(pgIndexInfo{oid: 1002, indrelid: 50, relname: "idx_a", indisvalid: false}, 50, "idx_a", pre) {
		t.Fatal("newly created invalid index matching table+name must be eligible for cleanup")
	}

	// P1 #4: PG NOT VALID constraint resume definition verification.
	step1Chk := `ALTER TABLE public.orders ADD CONSTRAINT chk_amt CHECK (amount >= 0) NOT VALID`
	if err := VerifyPGConstraintResumeMatch(step1Chk, "chk_amt", "c", "CHECK ((amount >= 0)) NOT VALID"); err != nil {
		t.Fatalf("expected normalized CHECK match, got %v", err)
	}
	if err := VerifyPGConstraintResumeMatch(step1Chk, "chk_amt", "c", "CHECK ((amount > 100)) NOT VALID"); err == nil {
		t.Fatal("expected drifted CHECK expression to fail verification")
	}
	if err := VerifyPGConstraintResumeMatch(step1Chk, "chk_amt", "f", "FOREIGN KEY (user_id) REFERENCES users(id) NOT VALID"); err == nil {
		t.Fatal("expected mismatched contype to fail verification")
	}
	step1FK := `ALTER TABLE public.orders ADD CONSTRAINT fk_user FOREIGN KEY (user_id) REFERENCES users (id) NOT VALID`
	if err := VerifyPGConstraintResumeMatch(step1FK, "fk_user", "f", "FOREIGN KEY (user_id) REFERENCES public.users(id) NOT VALID"); err != nil {
		t.Fatalf("expected normalized FK match, got %v", err)
	}
	if err := VerifyPGConstraintResumeMatch(step1FK, "fk_user", "f", "FOREIGN KEY (user_id) REFERENCES other_users(id) NOT VALID"); err == nil {
		t.Fatal("expected drifted FK target to fail verification")
	}

	// P0 #6: checkControlAndFreeze MUST fail closed (pause) on persistent PollControl errors.
	st := &batchedRuntimeState{batchNo: 2, totalMatched: 200, totalAffected: 200, hasCursor: true, lastCursorPK: "200", curBatchSize: 100}
	cbErr := BatchedExecCallbacks{
		PollControl: func(context.Context) (BatchedControlSnapshot, error) {
			return BatchedControlSnapshot{}, errors.New("control-plane db timeout")
		},
	}
	res, stop := checkControlAndFreeze(context.Background(), cbErr, st, model.SQLExecPlanBounds{MaxAffectedRows: 1000})
	if !stop || res.Outcome != ExecOutcomePaused || res.ThrottleState == nil || res.ThrottleState.ThrottleReason != "control_plane_poll_failed" {
		t.Fatalf("PollControl error must fail closed to paused, got stop=%v res=%+v", stop, res)
	}

	// P1 #1: batchedUnknown MUST keep RowsAffected == committed totalAffected (NOT + attempted).
	unk := batchedUnknown(st, 75, "commit lost on batch 3")
	if unk.Outcome != ExecOutcomeUnknown || unk.RowsAffected != 200 {
		t.Fatalf("batchedUnknown must preserve committed rows only (200), got %+v", unk)
	}
	if unk.Telemetry["uncertainBatchAttemptedRows"] != uint64(75) {
		t.Fatalf("expected uncertainBatchAttemptedRows=75 in telemetry, got %+v", unk.Telemetry)
	}

	// P1 #2: lagCheckMode=required MUST hold and time out on unmeasured connected replica!
	lagBounds := model.SQLExecPlanBounds{MaxAffectedRows: 1000, MaxLagMs: 1000, LagCheckMode: model.SQLExecLagCheckRequired, LagHoldTimeoutSec: 1}
	lagRes, lagStopped := waitBatchedLagGate(context.Background(), func(context.Context) (ReplicaLagProbe, error) {
		return ReplicaLagProbe{HasReplica: true, Measured: false, LagMs: 0}, nil
	}, BatchedExecCallbacks{}, st, lagBounds)
	if !lagStopped || lagRes.ErrorCode != model.SQLExecErrLagTimeout {
		t.Fatalf("lagCheckMode=required must hold/timeout when Measured=false, got stopped=%v res=%+v", lagStopped, lagRes)
	}

	// P1 #7: GTID 16 KiB cap + truncation flag & TiDB positive TSO parsing.
	longGTID := strings.Repeat("a", maxMySQLGTIDBytes+10)
	gotGTID, trunc := sanitizeBoundedASCIIWithFlag(longGTID, maxMySQLGTIDBytes)
	if !trunc || len(gotGTID) != maxMySQLGTIDBytes {
		t.Fatalf("expected truncated=true at %d bytes, got len=%d trunc=%v", maxMySQLGTIDBytes, len(gotGTID), trunc)
	}
	shortGTID := strings.Repeat("b", 1024)
	gotShort, truncShort := sanitizeBoundedASCIIWithFlag(shortGTID, maxMySQLGTIDBytes)
	if truncShort || len(gotShort) != 1024 {
		t.Fatalf("expected 1024-byte GTID untruncated, got len=%d trunc=%v", len(gotShort), truncShort)
	}
	if _, ok := parsePositiveTiDBTSO("0"); ok {
		t.Fatal("TiDB TSO=0 must be rejected as incomplete")
	}
	if v, ok := parsePositiveTiDBTSO("450000000000000001"); !ok || v != 450000000000000001 {
		t.Fatalf("expected valid positive TiDB TSO, got %d ok=%v", v, ok)
	}
}
