package sqllint

import (
	"slices"
	"testing"
)

func TestBuiltinRuleCatalog_HasAll23RulesAndLockedInvariants(t *testing.T) {
	cat := BuiltinRuleCatalog()
	if len(cat) != 23 {
		t.Fatalf("BuiltinRuleCatalog len = %d, want 23", len(cat))
	}
	seen := make(map[string]bool, len(cat))
	var locked []string
	var disabledByDefault []string
	for _, entry := range cat {
		if seen[entry.RuleCode] {
			t.Fatalf("duplicate ruleCode %q in catalog", entry.RuleCode)
		}
		seen[entry.RuleCode] = true
		if !IsValidSeverity(entry.DefaultSeverity) {
			t.Fatalf("invalid default severity %q for %s", entry.DefaultSeverity, entry.RuleCode)
		}
		if entry.Locked {
			locked = append(locked, entry.RuleCode)
			if !entry.DefaultEnabled {
				t.Fatalf("locked rule %s must default enabled", entry.RuleCode)
			}
		}
		if !entry.DefaultEnabled {
			disabledByDefault = append(disabledByDefault, entry.RuleCode)
		}
	}
	wantLocked := []string{RuleRCEFileExfil, RulePrivilegeEscalation, RuleSQLParseError}
	if !slices.Equal(locked, wantLocked) {
		t.Fatalf("locked rules = %v, want %v", locked, wantLocked)
	}
	wantDisabled := []string{
		RuleDDLRequirePrimaryKey,
		RuleDDLRequireTableComment,
		RuleDDLRequireColumnComment,
		RuleDDLRequireUTF8MB4,
		RuleDDLMaxIndexesPerTable,
		RuleDDLDisallowForeignKey,
	}
	if !slices.Equal(disabledByDefault, wantDisabled) {
		t.Fatalf("default-disabled rules = %v, want %v", disabledByDefault, wantDisabled)
	}

	// Mutating returned catalog must not corrupt global catalog state.
	cat[0].Locked = false
	again, ok := LookupRuleCatalog(RuleRCEFileExfil)
	if !ok || !again.Locked {
		t.Fatalf("LookupRuleCatalog mutated by caller: %+v", again)
	}
}

func TestLintWithPolicy_BackwardCompatibilityWhenDefault(t *testing.T) {
	sqls := []struct {
		engine string
		sql    string
	}{
		{EngineMySQL, `CREATE TABLE no_pk_latin1 (a INT, b VARCHAR(32), FOREIGN KEY (a) REFERENCES other(id), KEY k1(a), KEY k2(b), KEY k3(a,b), KEY k4(b,a), KEY k5(a), KEY k6(b)) ENGINE=InnoDB DEFAULT CHARSET=latin1`},
		{EnginePostgreSQL, `CREATE TABLE no_pk_fk (a INT REFERENCES other(id), b TEXT UNIQUE, c TEXT UNIQUE, d TEXT UNIQUE, e TEXT UNIQUE, f TEXT UNIQUE, g TEXT UNIQUE)`},
	}
	for _, tc := range sqls {
		res, err := Lint(tc.engine, tc.sql)
		if err != nil {
			t.Fatalf("Lint(%s) error: %v", tc.engine, err)
		}
		if len(res.Findings) != 0 {
			t.Fatalf("default Lint(%s) must stay backward compatible with 0 new schema findings, got: %+v", tc.engine, res.Findings)
		}
	}
}

func TestLintWithPolicy_MySQLNewDBASchemaRules(t *testing.T) {
	allEnabled := BuildEffectivePolicy([]RuleOverride{
		{RuleCode: RuleDDLRequirePrimaryKey, Enabled: true, Severity: SeverityCritical},
		{RuleCode: RuleDDLRequireTableComment, Enabled: true, Severity: SeverityMedium},
		{RuleCode: RuleDDLRequireColumnComment, Enabled: true, Severity: SeverityLow},
		{RuleCode: RuleDDLRequireUTF8MB4, Enabled: true, Severity: SeverityHigh},
		{RuleCode: RuleDDLMaxIndexesPerTable, Enabled: true, Severity: SeverityHigh, ThresholdInt: intPtr(2)},
		{RuleCode: RuleDDLDisallowForeignKey, Enabled: true, Severity: SeverityHigh},
	}, nil)

	t.Run("CREATE TABLE violating all 6 rules", func(t *testing.T) {
		sql := `CREATE TABLE orders_bad (
			user_id BIGINT NOT NULL,
			code VARCHAR(32) UNIQUE,
			email VARCHAR(64),
			status VARCHAR(16),
			KEY idx_user (user_id),
			KEY idx_email (email),
			CONSTRAINT fk_orders_user FOREIGN KEY (user_id) REFERENCES users(id)
		) ENGINE=InnoDB DEFAULT CHARSET=latin1`
		res, err := LintWithPolicy(EngineMySQL, sql, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy error: %v", err)
		}
		if !res.HasCriticalFindings || res.RiskLevel != SeverityCritical {
			t.Fatalf("risk=%s critical=%v, want critical/true", res.RiskLevel, res.HasCriticalFindings)
		}
		got := map[string]string{}
		for _, f := range res.Findings {
			got[f.RuleCode] = f.Severity
		}
		want := map[string]string{
			RuleDDLRequirePrimaryKey:    SeverityCritical,
			RuleDDLRequireTableComment:  SeverityMedium,
			RuleDDLRequireColumnComment: SeverityLow,
			RuleDDLRequireUTF8MB4:       SeverityHigh,
			RuleDDLMaxIndexesPerTable:   SeverityHigh,
			RuleDDLDisallowForeignKey:   SeverityHigh,
		}
		for code, wantSev := range want {
			if got[code] != wantSev {
				t.Fatalf("rule %s severity = %q, want %q (all findings: %+v)", code, got[code], wantSev, res.Findings)
			}
		}
	})

	t.Run("compliant CREATE TABLE passes all 6 rules", func(t *testing.T) {
		sql := `CREATE TABLE orders_good (
			id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY COMMENT 'order pk',
			user_id BIGINT UNSIGNED NOT NULL COMMENT 'owner user id',
			code VARCHAR(32) NOT NULL COMMENT 'business code',
			UNIQUE KEY uk_code (code),
			KEY idx_user (user_id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci COMMENT='orders table'`
		res, err := LintWithPolicy(EngineMySQL, sql, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy error: %v", err)
		}
		if len(res.Findings) != 0 || res.RiskLevel != SeverityLow || res.HasCriticalFindings {
			t.Fatalf("expected clean compliant CREATE TABLE, got risk=%s critical=%v findings=%+v", res.RiskLevel, res.HasCriticalFindings, res.Findings)
		}
	})

	t.Run("CREATE TABLE with table-level PRIMARY KEY and LIKE", func(t *testing.T) {
		sqlPK := `CREATE TABLE orders_pk (
			id BIGINT NOT NULL COMMENT 'id',
			PRIMARY KEY (id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='ok'`
		res, err := LintWithPolicy(EngineMySQL, sqlPK, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy error: %v", err)
		}
		if len(res.Findings) != 0 {
			t.Fatalf("expected 0 findings for table-level PK, got %+v", res.Findings)
		}

		resLike, err := LintWithPolicy(EngineMySQL, `CREATE TABLE orders_copy LIKE orders_pk`, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy LIKE error: %v", err)
		}
		if len(resLike.Findings) != 0 {
			t.Fatalf("expected 0 findings for CREATE TABLE LIKE, got %+v", resLike.Findings)
		}
	})

	t.Run("CREATE TABLE column-level charset utf8 and inline REFERENCES", func(t *testing.T) {
		sql := `CREATE TABLE col_issues (
			id BIGINT PRIMARY KEY COMMENT 'pk',
			parent_id BIGINT COMMENT 'parent' REFERENCES parents(id),
			note VARCHAR(64) CHARACTER SET utf8 COMMENT 'note'
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='tbl'`
		res, err := LintWithPolicy(EngineMySQL, sql, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy error: %v", err)
		}
		got := map[string]bool{}
		for _, f := range res.Findings {
			got[f.RuleCode] = true
		}
		if !got[RuleDDLRequireUTF8MB4] || !got[RuleDDLDisallowForeignKey] {
			t.Fatalf("expected UTF8MB4 and FK findings, got %+v", res.Findings)
		}
	})

	t.Run("ALTER TABLE ADD COLUMN missing comment, charset, and ADD FOREIGN KEY", func(t *testing.T) {
		sqlAddCol := `ALTER TABLE orders ADD COLUMN note VARCHAR(64) CHARACTER SET utf8mb3`
		res1, err := LintWithPolicy(EngineMySQL, sqlAddCol, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy ADD COLUMN error: %v", err)
		}
		codes1 := map[string]bool{}
		for _, f := range res1.Findings {
			codes1[f.RuleCode] = true
		}
		if !codes1[RuleDDLRequireColumnComment] || !codes1[RuleDDLRequireUTF8MB4] {
			t.Fatalf("expected COLUMN_COMMENT + UTF8MB4 on ALTER ADD COLUMN, got %+v", res1.Findings)
		}

		sqlConvert := `ALTER TABLE orders CONVERT TO CHARACTER SET latin1`
		res2, err := LintWithPolicy(EngineMySQL, sqlConvert, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy CONVERT error: %v", err)
		}
		codes2 := map[string]bool{}
		for _, f := range res2.Findings {
			codes2[f.RuleCode] = true
		}
		if !codes2[RuleDDLRequireUTF8MB4] || !codes2[RuleDDLLockRisk] {
			t.Fatalf("expected UTF8MB4 + DDL_LOCK_RISK on ALTER CONVERT CHARSET, got %+v", res2.Findings)
		}

		sqlFK := `ALTER TABLE orders ADD CONSTRAINT fk_ord_user FOREIGN KEY (user_id) REFERENCES users(id)`
		res3, err := LintWithPolicy(EngineMySQL, sqlFK, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy ADD FK error: %v", err)
		}
		codes3 := map[string]bool{}
		for _, f := range res3.Findings {
			codes3[f.RuleCode] = true
		}
		if !codes3[RuleDDLDisallowForeignKey] {
			t.Fatalf("expected DDL_DISALLOW_FOREIGN_KEY on ALTER ADD FK, got %+v", res3.Findings)
		}
	})
}

func TestLintWithPolicy_PostgreSQLNewDBASchemaRules(t *testing.T) {
	allEnabled := BuildEffectivePolicy([]RuleOverride{
		{RuleCode: RuleDDLRequirePrimaryKey, Enabled: true, Severity: SeverityCritical},
		{RuleCode: RuleDDLMaxIndexesPerTable, Enabled: true, Severity: SeverityHigh, ThresholdInt: intPtr(2)},
		{RuleCode: RuleDDLDisallowForeignKey, Enabled: true, Severity: SeverityHigh},
		{RuleCode: RuleDDLRequireTableComment, Enabled: true, Severity: SeverityLow},
		{RuleCode: RuleDDLRequireColumnComment, Enabled: true, Severity: SeverityLow},
		{RuleCode: RuleDDLRequireUTF8MB4, Enabled: true, Severity: SeverityMedium},
	}, nil)

	t.Run("PG CREATE TABLE missing PK, too many unique constraints, and FK", func(t *testing.T) {
		sql := `CREATE TABLE orders_bad (
			user_id BIGINT NOT NULL REFERENCES users(id),
			c1 TEXT UNIQUE,
			c2 TEXT UNIQUE,
			c3 TEXT UNIQUE
		)`
		res, err := LintWithPolicy(EnginePostgreSQL, sql, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy PG error: %v", err)
		}
		got := map[string]string{}
		for _, f := range res.Findings {
			got[f.RuleCode] = f.Severity
		}
		if got[RuleDDLRequirePrimaryKey] != SeverityCritical {
			t.Fatalf("expected DDL_REQUIRE_PRIMARY_KEY critical, got %+v", res.Findings)
		}
		if got[RuleDDLMaxIndexesPerTable] != SeverityHigh {
			t.Fatalf("expected DDL_MAX_INDEXES_PER_TABLE high, got %+v", res.Findings)
		}
		if got[RuleDDLDisallowForeignKey] != SeverityHigh {
			t.Fatalf("expected DDL_DISALLOW_FOREIGN_KEY high, got %+v", res.Findings)
		}
		if _, hasComment := got[RuleDDLRequireTableComment]; hasComment {
			t.Fatalf("MySQL-only DDL_REQUIRE_TABLE_COMMENT must not fire on PostgreSQL")
		}
	})

	t.Run("PG compliant CREATE TABLE and partition child", func(t *testing.T) {
		sql := `CREATE TABLE orders_good (
			id BIGSERIAL PRIMARY KEY,
			code TEXT UNIQUE,
			slug TEXT UNIQUE
		)`
		res, err := LintWithPolicy(EnginePostgreSQL, sql, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy PG compliant error: %v", err)
		}
		if len(res.Findings) != 0 {
			t.Fatalf("expected 0 findings on compliant PG table, got %+v", res.Findings)
		}

		partSQL := `CREATE TABLE orders_2026 PARTITION OF orders_good FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`
		resPart, err := LintWithPolicy(EnginePostgreSQL, partSQL, allEnabled)
		if err != nil {
			t.Fatalf("LintWithPolicy PG partition error: %v", err)
		}
		if len(resPart.Findings) != 0 {
			t.Fatalf("expected 0 findings on PG partition child, got %+v", resPart.Findings)
		}
	})

	t.Run("PG ALTER TABLE ADD CONSTRAINT FOREIGN KEY and ADD COLUMN REFERENCES", func(t *testing.T) {
		res1, err := LintWithPolicy(EnginePostgreSQL, `ALTER TABLE orders ADD CONSTRAINT fk_u FOREIGN KEY (user_id) REFERENCES users(id) NOT VALID`, allEnabled)
		if err != nil {
			t.Fatalf("PG ALTER ADD FK error: %v", err)
		}
		if len(res1.Findings) != 1 || res1.Findings[0].RuleCode != RuleDDLDisallowForeignKey {
			t.Fatalf("expected DDL_DISALLOW_FOREIGN_KEY on PG ALTER ADD FK NOT VALID, got %+v", res1.Findings)
		}

		res2, err := LintWithPolicy(EnginePostgreSQL, `ALTER TABLE orders ADD COLUMN org_id BIGINT REFERENCES orgs(id)`, allEnabled)
		if err != nil {
			t.Fatalf("PG ALTER ADD COLUMN REFERENCES error: %v", err)
		}
		if len(res2.Findings) != 1 || res2.Findings[0].RuleCode != RuleDDLDisallowForeignKey {
			t.Fatalf("expected DDL_DISALLOW_FOREIGN_KEY on PG ALTER ADD COLUMN REFERENCES, got %+v", res2.Findings)
		}
	})
}

func TestLintWithPolicy_InheritanceLockedRulesAndRiskRecalculation(t *testing.T) {
	// Attempt to disable and downgrade locked rules — must be silently enforced fail-closed.
	hostilePolicy := BuildEffectivePolicy(
		[]RuleOverride{
			{RuleCode: RuleRCEFileExfil, Enabled: false, Severity: SeverityLow},
			{RuleCode: RulePrivilegeEscalation, Enabled: false, Severity: SeverityLow},
			{RuleCode: RuleSQLParseError, Enabled: false, Severity: SeverityLow},
			{RuleCode: RuleDMLMissingWhere, Enabled: true, Severity: SeverityMedium},
			{RuleCode: RuleDDLMaxIndexesPerTable, Enabled: true, Severity: SeverityMedium, ThresholdInt: intPtr(4)},
		},
		[]RuleOverride{
			// Environment overrides global: disable SELECT_STAR, raise DDL_MAX_INDEXES threshold to 1 and severity to critical.
			{RuleCode: RuleSelectStarOrMissingLimit, Enabled: false, Severity: SeverityLow},
			{RuleCode: RuleDDLMaxIndexesPerTable, Enabled: true, Severity: SeverityCritical, ThresholdInt: intPtr(1)},
		},
	)

	// 1. Locked RCE rule cannot be disabled or downgraded.
	rceRes, err := LintWithPolicy(EngineMySQL, `SELECT LOAD_FILE('/etc/passwd')`, hostilePolicy)
	if err != nil {
		t.Fatalf("RCE lint error: %v", err)
	}
	if !rceRes.HasCriticalFindings || rceRes.RiskLevel != SeverityCritical {
		t.Fatalf("locked RCE rule must remain critical, got risk=%s critical=%v findings=%+v", rceRes.RiskLevel, rceRes.HasCriticalFindings, rceRes.Findings)
	}

	// 2. Locked SQL_PARSE_ERROR cannot be disabled or downgraded below high.
	parseRes, err := LintWithPolicy(EngineMySQL, `SELECT 'unterminated`, hostilePolicy)
	if err != nil {
		t.Fatalf("parse error lint error: %v", err)
	}
	if parseRes.RiskLevel != SeverityHigh {
		t.Fatalf("locked SQL_PARSE_ERROR must stay at least high, got risk=%s findings=%+v", parseRes.RiskLevel, parseRes.Findings)
	}

	// 3. Non-locked critical rule downgraded to medium recomputes RiskLevel and HasCriticalFindings=false.
	dmlRes, err := LintWithPolicy(EngineMySQL, `UPDATE orders SET status = 'done'`, hostilePolicy)
	if err != nil {
		t.Fatalf("DML lint error: %v", err)
	}
	if dmlRes.HasCriticalFindings || dmlRes.RiskLevel != SeverityMedium {
		t.Fatalf("downgraded DML_MISSING_WHERE expected risk=medium critical=false, got risk=%s critical=%v findings=%+v", dmlRes.RiskLevel, dmlRes.HasCriticalFindings, dmlRes.Findings)
	}

	// 4. Disabled non-locked rule produces 0 findings.
	selRes, err := LintWithPolicy(EngineMySQL, `SELECT * FROM orders`, hostilePolicy)
	if err != nil {
		t.Fatalf("SELECT lint error: %v", err)
	}
	if len(selRes.Findings) != 0 || selRes.RiskLevel != SeverityLow {
		t.Fatalf("disabled SELECT_STAR expected 0 findings, got %+v", selRes.Findings)
	}

	// 5. Environment override wins over Global override for DDL_MAX_INDEXES_PER_TABLE (threshold 1, severity critical).
	idxRes, err := LintWithPolicy(EngineMySQL, `CREATE TABLE t (id INT PRIMARY KEY, a INT, b INT, KEY k1(a), KEY k2(b))`, hostilePolicy)
	if err != nil {
		t.Fatalf("DDL max indexes error: %v", err)
	}
	if !idxRes.HasCriticalFindings || idxRes.RiskLevel != SeverityCritical || len(idxRes.Findings) != 1 || idxRes.Findings[0].RuleCode != RuleDDLMaxIndexesPerTable {
		t.Fatalf("expected env-overridden critical DDL_MAX_INDEXES_PER_TABLE, got risk=%s critical=%v findings=%+v", idxRes.RiskLevel, idxRes.HasCriticalFindings, idxRes.Findings)
	}
}
