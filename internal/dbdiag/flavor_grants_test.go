package dbdiag

import (
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestClassifyMySQLFlavor(t *testing.T) {
	cases := []struct {
		ver, comment string
		galera       bool
		wantFlavor   string
		dataLocks    bool
		replicaStmt  string
	}{
		{"5.7.44-log", "MySQL Community Server (GPL)", false, model.DBDiagFlavorMySQL57, false, "SHOW SLAVE STATUS"},
		{"8.0.21", "MySQL Community Server - GPL", false, model.DBDiagFlavorMySQL80, true, "SHOW SLAVE STATUS"},
		{"8.0.40", "MySQL Community Server - GPL", false, model.DBDiagFlavorMySQL80, true, "SHOW REPLICA STATUS"},
		{"8.4.3", "MySQL Community Server - GPL", false, model.DBDiagFlavorMySQL84, true, "SHOW REPLICA STATUS"},
		{"5.7.44-48", "Percona Server (GPL), Release 48", false, model.DBDiagFlavorPercona57, false, "SHOW SLAVE STATUS"},
		{"8.0.36-28", "Percona XtraDB Cluster (GPL), Release rel28", true, model.DBDiagFlavorPercona80, true, "SHOW REPLICA STATUS"},
		{"8.4.2-2", "Percona Server (GPL), Release 2", false, model.DBDiagFlavorPercona84, true, "SHOW REPLICA STATUS"},
		{"10.11.8-MariaDB-ubu2204", "mariadb.org binary distribution", false, model.DBDiagFlavorMariaDB, false, "SHOW ALL REPLICAS STATUS"},
		{"11.4.3-MariaDB", "MariaDB Server", true, model.DBDiagFlavorMariaDB, false, "SHOW ALL REPLICAS STATUS"},
		{"8.0.11-TiDB-v8.1.0", "TiDB Server (Apache License 2.0) Community Edition", false, model.DBDiagFlavorTiDB, false, "SHOW SLAVE STATUS"},
	}

	for _, tc := range cases {
		info := ClassifyMySQLFlavor(tc.ver, tc.comment, tc.galera)
		if info.Flavor != tc.wantFlavor {
			t.Fatalf("ClassifyMySQLFlavor(%q, %q) = %q, want %q", tc.ver, tc.comment, info.Flavor, tc.wantFlavor)
		}
		if info.SupportsDataLocks() != tc.dataLocks {
			t.Fatalf("SupportsDataLocks(%q) = %v, want %v", tc.ver, info.SupportsDataLocks(), tc.dataLocks)
		}
		if got := selectReplicationStatusSQL(info); got != tc.replicaStmt {
			t.Fatalf("selectReplicationStatusSQL(%q) = %q, want %q", tc.ver, got, tc.replicaStmt)
		}
	}
}

func TestAnalyzeMySQLGrants(t *testing.T) {
	t.Run("accepts least-privilege diagnostic_ro grants", func(t *testing.T) {
		over, warns := AnalyzeMySQLGrants([]string{
			"GRANT PROCESS, REPLICATION CLIENT ON *.* TO `diag_ro`@`%`",
			"GRANT SELECT ON `performance_schema`.* TO `diag_ro`@`%`",
		}, model.DBDiagCredKindDiagnosticRO)
		if over || len(warns) != 0 {
			t.Fatalf("least-privilege grants flagged: over=%v warns=%v", over, warns)
		}
	})

	t.Run("accepts MariaDB REPLICA MONITOR least-privilege grant", func(t *testing.T) {
		over, warns := AnalyzeMySQLGrants([]string{
			"GRANT PROCESS, REPLICA MONITOR ON *.* TO `diag_ro`@`%`",
		}, model.DBDiagCredKindDiagnosticRO)
		if over || len(warns) != 0 {
			t.Fatalf("MariaDB least-privilege flagged: over=%v warns=%v", over, warns)
		}
	})

	t.Run("rejects SUPER, ALL PRIVILEGES, DML, DDL, GRANT OPTION on diagnostic_ro", func(t *testing.T) {
		badGrants := [][]string{
			{"GRANT ALL PRIVILEGES ON *.* TO `root`@`%` WITH GRANT OPTION"},
			{"GRANT PROCESS, SUPER ON *.* TO `diag`@`%`"},
			{"GRANT SELECT, INSERT ON `orders`.* TO `diag`@`%`"},
			{"GRANT SELECT, DROP ON `orders`.* TO `diag`@`%`"},
			{"GRANT PROCESS ON *.* TO `diag`@`%` WITH GRANT OPTION"},
			{"GRANT CONNECTION_ADMIN ON *.* TO `diag`@`%`"},
		}
		for _, g := range badGrants {
			over, warns := AnalyzeMySQLGrants(g, model.DBDiagCredKindDiagnosticRO)
			if !over || len(warns) == 0 {
				t.Fatalf("expected overprivileged for %v, got over=%v warns=%v", g, over, warns)
			}
		}
	})

	t.Run("global SELECT ON *.* emits non-blocking warning only", func(t *testing.T) {
		over, warns := AnalyzeMySQLGrants([]string{
			"GRANT SELECT, PROCESS, REPLICATION CLIENT ON *.* TO `diag_ro`@`%`",
		}, model.DBDiagCredKindDiagnosticRO)
		if over || len(warns) == 0 {
			t.Fatalf("global SELECT ON *.* expected warning without overprivileged block, got over=%v warns=%v", over, warns)
		}
	})
}

func TestSanitizeNativeDigestText(t *testing.T) {
	txt, unavail := SanitizeNativeDigestText("SELECT * FROM `orders` WHERE `id` = ? ", true)
	if unavail || txt == nil || *txt != "SELECT * FROM `orders` WHERE `id` = ?" {
		t.Fatalf("valid digest text rejected: txt=%v unavail=%v", txt, unavail)
	}
	for _, unsafe := range []string{
		"SELECT /* sentinel-secret */ * FROM orders WHERE id = ?",
		"SELECT * FROM orders -- comment",
		"SELECT * FROM orders # comment",
		"SELECT * FROM orders WHERE email = 'alice@example.com'",
		`SELECT * FROM orders WHERE note = "secret"`,
	} {
		got, unavail := SanitizeNativeDigestText(unsafe, true)
		if !unavail || got != nil {
			t.Fatalf("unsafe digest text %q must be withheld, got %v unavail=%v", unsafe, got, unavail)
		}
	}
}
