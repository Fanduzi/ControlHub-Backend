package sqlexec

import (
	"errors"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func baseGhostTableMeta() TableSafetyMetadata {
	return TableSafetyMetadata{
		Engine:            model.DBExecEngineMySQL,
		ServerFlavor:      "mysql_80",
		EngineVersion:     "8.0.40",
		DatabaseName:      "orders",
		TableName:         "order_items",
		Exists:            true,
		IsBaseTable:       true,
		StorageEngine:     "InnoDB",
		PrimaryKeyColumns: []string{"id"},
		NonNullUniqueKeys: []UniqueKeyMeta{
			{Name: "PRIMARY", Columns: []string{"id"}},
		},
		Columns: map[string]ColumnMeta{
			"id":     {Name: "id", DataType: "bigint", Nullable: false},
			"status": {Name: "status", DataType: "varchar", Nullable: false},
		},
		LogBin:         true,
		BinlogFormat:   "ROW",
		BinlogRowImage: "FULL",
		WsrepOn:        "",
		HasReplica:     true,
	}
}

func baseGhostBounds() model.SQLExecPlanBounds {
	return model.SQLExecPlanBounds{
		StatementTimeoutSec: 60,
		BatchSize:           1000,
		MaxLagMs:            2000,
		CutoverRequired:     true,
		CriticalLoad:        "Threads_running=50",
	}
}

func TestCompileMySQLGhostDDL_SuccessMySQLPerconaAndMariaDB(t *testing.T) {
	cases := []struct {
		name    string
		version string
		comment string
		sql     string
	}{
		{"mysql 5.7", "5.7.44", "MySQL Community Server", "ALTER TABLE order_items ADD COLUMN memo VARCHAR(255) NOT NULL DEFAULT ''"},
		{"mysql 8.0", "8.0.40", "MySQL Community Server", "ALTER TABLE `orders`.`order_items` ADD INDEX idx_status (status)"},
		{"mysql 8.4", "8.4.3", "MySQL Community Server", "ALTER TABLE order_items MODIFY COLUMN status VARCHAR(64) NOT NULL"},
		{"percona 8.0", "8.0.39-30", "Percona Server (GPL)", "ALTER TABLE order_items ADD COLUMN note TEXT"},
		{"mariadb 10.6", "10.6.20-MariaDB", "mariadb.org binary distribution", "ALTER TABLE order_items ADD COLUMN note VARCHAR(64)"},
		{"mariadb 11.4", "11.4.4-MariaDB", "mariadb.org binary distribution", "ALTER TABLE order_items ADD INDEX idx_status (status)"},
		{"mariadb 11.8", "11.8.1-MariaDB", "mariadb.org binary distribution", "ALTER TABLE order_items ADD COLUMN tag VARCHAR(32)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := baseGhostTableMeta()
			meta.EngineVersion = tc.version
			meta.VersionComment = tc.comment
			steps, err := CompilePlan(model.SQLExecModeMySQLGhost, CompileInput{
				Engine:       model.DBExecEngineMySQL,
				DatabaseName: "orders",
				SQL:          tc.sql,
				Bounds:       baseGhostBounds(),
				TableMeta:    meta,
				IsProduction: true,
			})
			if err != nil {
				t.Fatalf("CompilePlan failed: %v", err)
			}
			if len(steps) != 1 {
				t.Fatalf("steps len = %d, want 1", len(steps))
			}
			if steps[0].Kind != model.SQLExecModeMySQLGhost {
				t.Fatalf("step kind = %q, want mysql_ghost", steps[0].Kind)
			}
			if strings.TrimSpace(steps[0].GhostAlterClause) == "" {
				t.Fatalf("expected non-empty GhostAlterClause, got %+v", steps[0])
			}
			if strings.Contains(strings.ToUpper(steps[0].GhostAlterClause), "ALGORITHM=") ||
				strings.Contains(strings.ToUpper(steps[0].GhostAlterClause), "LOCK=") {
				t.Fatalf("ghost alter clause must not include ALGORITHM/LOCK: %q", steps[0].GhostAlterClause)
			}
		})
	}
}

func TestCompileMySQLGhostDDL_PrecheckHardGates(t *testing.T) {
	tests := []struct {
		name     string
		engine   string
		sql      string
		isProd   bool
		mutate   func(meta *TableSafetyMetadata, bounds *model.SQLExecPlanBounds)
		wantPart string
	}{
		{
			name:     "rejects TiDB target",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN note VARCHAR(32)",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.EngineVersion = "8.0.11-TiDB-v8.5.0" },
			wantPart: "not supported on tidb",
		},
		{
			name:     "rejects PostgreSQL engine",
			engine:   model.DBExecEnginePostgreSQL,
			sql:      "ALTER TABLE order_items ADD COLUMN note VARCHAR(32)",
			wantPart: "only supported on MySQL",
		},
		{
			name:     "rejects DROP TABLE",
			engine:   model.DBExecEngineMySQL,
			sql:      "DROP TABLE order_items",
			wantPart: "only single-table ALTER TABLE",
		},
		{
			name:     "rejects TRUNCATE TABLE",
			engine:   model.DBExecEngineMySQL,
			sql:      "TRUNCATE TABLE order_items",
			wantPart: "only single-table ALTER TABLE",
		},
		{
			name:     "rejects RENAME TABLE",
			engine:   model.DBExecEngineMySQL,
			sql:      "RENAME TABLE order_items TO order_items_old",
			wantPart: "only single-table ALTER TABLE",
		},
		{
			name:     "rejects ALTER TABLE RENAME TO",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items RENAME TO order_items_new",
			wantPart: "table rename is forbidden",
		},
		{
			name:     "rejects cross-database reference",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE other_db.order_items ADD COLUMN x INT",
			wantPart: "cross-database",
		},
		{
			name:     "rejects multi-statement SQL",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT; ALTER TABLE order_items ADD COLUMN y INT",
			wantPart: "multi-statement",
		},
		{
			name:     "rejects explicit ALGORITHM clause",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT, ALGORITHM=INPLACE",
			wantPart: "ALGORITHM=",
		},
		{
			name:     "rejects explicit LOCK clause",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT, LOCK=NONE",
			wantPart: "LOCK=",
		},
		{
			name:     "rejects inbound FK",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.InboundFKCount = 1 },
			wantPart: "foreign keys in either direction",
		},
		{
			name:     "rejects outbound FK",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.OutboundFKCount = 1 },
			wantPart: "foreign keys in either direction",
		},
		{
			name:     "rejects ADD FOREIGN KEY in ALTER",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD CONSTRAINT fk_o FOREIGN KEY (id) REFERENCES orders(id)",
			wantPart: "foreign key constraints",
		},
		{
			name:     "rejects triggers",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.TriggerCount = 1 },
			wantPart: "forbids triggers",
		},
		{
			name:   "rejects missing non-null PK/UK",
			engine: model.DBExecEngineMySQL,
			sql:    "ALTER TABLE order_items ADD COLUMN x INT",
			mutate: func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) {
				m.PrimaryKeyColumns = nil
				m.NonNullUniqueKeys = nil
			},
			wantPart: "non-null primary key or unique key",
		},
		{
			name:     "rejects ALTER dropping sole PK",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items DROP PRIMARY KEY",
			wantPart: "drops or makes nullable every shared non-null",
		},
		{
			name:     "rejects ALTER making sole PK column nullable",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items MODIFY COLUMN id BIGINT NULL",
			wantPart: "drops or makes nullable every shared non-null",
		},
		{
			name:     "rejects binlog_format != ROW",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.BinlogFormat = "MIXED" },
			wantPart: "binlog_format=ROW",
		},
		{
			name:     "rejects binlog_row_image != FULL",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.BinlogRowImage = "MINIMAL" },
			wantPart: "binlog_row_image=FULL",
		},
		{
			name:     "rejects log_bin disabled",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.LogBin = false },
			wantPart: "log_bin=ON",
		},
		{
			name:     "rejects PXC / MariaDB Galera wsrep_on=ON",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			mutate:   func(m *TableSafetyMetadata, _ *model.SQLExecPlanBounds) { m.WsrepOn = "ON" },
			wantPart: "Galera",
		},
		{
			name:   "rejects implicit master without allowOnMaster",
			engine: model.DBExecEngineMySQL,
			sql:    "ALTER TABLE order_items ADD COLUMN x INT",
			mutate: func(m *TableSafetyMetadata, b *model.SQLExecPlanBounds) {
				m.HasReplica = false
				b.AllowOnMaster = false
			},
			wantPart: "allowOnMaster=true",
		},
		{
			name:     "rejects cutoverRequired=false on production",
			engine:   model.DBExecEngineMySQL,
			sql:      "ALTER TABLE order_items ADD COLUMN x INT",
			isProd:   true,
			mutate:   func(_ *TableSafetyMetadata, b *model.SQLExecPlanBounds) { b.CutoverRequired = false },
			wantPart: "cutoverRequired must be true",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := baseGhostTableMeta()
			bounds := baseGhostBounds()
			if tc.mutate != nil {
				tc.mutate(&meta, &bounds)
			}
			_, err := CompilePlan(model.SQLExecModeMySQLGhost, CompileInput{
				Engine:       tc.engine,
				DatabaseName: "orders",
				SQL:          tc.sql,
				Bounds:       bounds,
				TableMeta:    meta,
				IsProduction: tc.isProd,
			})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantPart)
			}
			if !errors.Is(err, ErrPlanRejected) {
				t.Fatalf("expected ErrPlanRejected, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantPart)
			}
		})
	}
}

func TestCompileMySQLGhostDDL_AllowsDropPKWhenAnotherNonNullUniqueKeySurvivesAndExplicitAllowOnMaster(t *testing.T) {
	meta := baseGhostTableMeta()
	meta.HasReplica = false
	meta.NonNullUniqueKeys = []UniqueKeyMeta{
		{Name: "PRIMARY", Columns: []string{"id"}},
		{Name: "uk_order_code", Columns: []string{"status"}},
	}
	bounds := baseGhostBounds()
	bounds.AllowOnMaster = true
	bounds.CutoverRequired = false // allowed on non-production staging

	steps, err := CompilePlan(model.SQLExecModeMySQLGhost, CompileInput{
		Engine:       model.DBExecEngineMySQL,
		DatabaseName: "orders",
		SQL:          "ALTER TABLE order_items DROP PRIMARY KEY",
		Bounds:       bounds,
		TableMeta:    meta,
		IsProduction: false,
	})
	if err != nil {
		t.Fatalf("expected compile success with surviving non-null UK & explicit allowOnMaster: %v", err)
	}
	if len(steps) != 1 || steps[0].GhostAlterClause == "" {
		t.Fatalf("unexpected compiled steps: %+v", steps)
	}
}

func TestComputeExecutedGTIDDiff(t *testing.T) {
	mysqlDiff, err := ComputeExecutedGTIDDiff(
		"mysql_80",
		"3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5,aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-2",
		"3e11fa47-71ca-11e1-9e33-c80aa9429562:1-8,aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-2",
	)
	if err != nil {
		t.Fatalf("mysql diff error: %v", err)
	}
	if len(mysqlDiff) != 1 || mysqlDiff[0] != "3e11fa47-71ca-11e1-9e33-c80aa9429562:6-8" {
		t.Fatalf("mysql diff = %v, want [3e11fa47-71ca-11e1-9e33-c80aa9429562:6-8]", mysqlDiff)
	}

	mariaDiff, err := ComputeExecutedGTIDDiff("mariadb_114", "0-1-10", "0-1-12")
	if err != nil {
		t.Fatalf("mariadb diff error: %v", err)
	}
	if len(mariaDiff) != 2 || mariaDiff[0] != "0-1-11" || mariaDiff[1] != "0-1-12" {
		t.Fatalf("mariadb diff = %v, want [0-1-11 0-1-12]", mariaDiff)
	}
}

func TestCompileMySQLGhostDDL_RejectsReplicaReadOnlyAndProbeErrors(t *testing.T) {
	cases := []struct {
		name     string
		mutate   func(*TableSafetyMetadata)
		wantPart string
	}{
		{
			name:     "target CI is itself a replica",
			mutate:   func(m *TableSafetyMetadata) { m.IsReplica = true },
			wantPart: "writable primary, not a downstream replica",
		},
		{
			name:     "target CI has read_only=ON",
			mutate:   func(m *TableSafetyMetadata) { m.ReadOnly = true },
			wantPart: "must be writable",
		},
		{
			name:     "target CI has super_read_only=ON",
			mutate:   func(m *TableSafetyMetadata) { m.SuperReadOnly = true },
			wantPart: "must be writable",
		},
		{
			name:     "wsrep_on probe error fails closed",
			mutate:   func(m *TableSafetyMetadata) { m.WsrepProbeError = "failed to query wsrep_on variable" },
			wantPart: "wsrep_on",
		},
		{
			name:     "replica status probe error fails closed",
			mutate:   func(m *TableSafetyMetadata) { m.ReplicaStatusProbeError = "failed to verify replica status" },
			wantPart: "replica status",
		},
		{
			name:     "read_only probe error fails closed",
			mutate:   func(m *TableSafetyMetadata) { m.ReadOnlyProbeError = "failed to verify global read_only posture" },
			wantPart: "read_only",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta := baseGhostTableMeta()
			tc.mutate(&meta)
			_, err := CompilePlan(model.SQLExecModeMySQLGhost, CompileInput{
				Engine:       model.DBExecEngineMySQL,
				DatabaseName: "orders",
				SQL:          "ALTER TABLE order_items ADD COLUMN note VARCHAR(32) NULL",
				Bounds:       baseGhostBounds(),
				TableMeta:    meta,
				IsProduction: true,
			})
			if !errors.Is(err, ErrPlanRejected) {
				t.Fatalf("expected ErrPlanRejected, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantPart)
			}
		})
	}
}
