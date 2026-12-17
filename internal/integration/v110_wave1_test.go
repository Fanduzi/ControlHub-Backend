//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestV110Wave1_MySQL80_MariaDB114_SchemaDiff_And_DraftCreate(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w1_mysql")
	adminDB := setupTestDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Start real MariaDB 11.4 target container.
	mariaC, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "mariadb:11.4",
			ExposedPorts: []string{"3306/tcp"},
			Env: map[string]string{
				"MARIADB_ROOT_PASSWORD": "test",
				"TZ":                    "UTC",
			},
			WaitingFor: wait.ForLog("ready for connections").
				WithOccurrence(2).
				WithStartupTimeout(120 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start mariadb:11.4 container: %v", err)
	}
	t.Cleanup(func() { _ = mariaC.Terminate(context.Background()) })

	mariaHost, err := mariaC.Host(ctx)
	if err != nil {
		t.Fatalf("mariadb host: %v", err)
	}
	if mariaHost == "localhost" {
		mariaHost = "127.0.0.1"
	}
	mariaMapped, err := mariaC.MappedPort(ctx, "3306")
	if err != nil {
		t.Fatalf("mariadb port: %v", err)
	}
	mariaPort, err := strconv.Atoi(mariaMapped.Port())
	if err != nil {
		t.Fatalf("parse mariadb port: %v", err)
	}
	mariaRootDSN := fmt.Sprintf("root:test@tcp(%s:%d)/?parseTime=true", mariaHost, mariaPort)
	mariaDB, err := sql.Open("mysql", mariaRootDSN)
	if err != nil {
		t.Fatalf("open mariadb root: %v", err)
	}
	defer mariaDB.Close()
	if err := mariaDB.PingContext(ctx); err != nil {
		t.Fatalf("ping mariadb: %v", err)
	}

	const (
		srcSchema = "v110_diff_src"
		dstSchema = "v110_diff_dst"
		roUser    = "v110_diff_ro"
		roPass    = "v110-diff-ro-secret"
		rwUser    = "v110_diff_rw"
		rwPass    = "v110-diff-rw-secret"
	)
	dropDatabase(t, adminDB, srcSchema)
	createDatabase(t, adminDB, srcSchema)
	t.Cleanup(func() { dropDatabase(t, adminDB, srcSchema) })
	mustExec(t, mariaDB, "CREATE DATABASE `"+dstSchema+"`")

	// Seed source MySQL 8.0 schema with special identifiers, composite unique key,
	// secondary key, defaults, an unchanged table, and a brand-new table.
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.identical_tbl (
			id BIGINT NOT NULL PRIMARY KEY,
			code VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, srcSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.%s (
			id BIGINT NOT NULL PRIMARY KEY,
			tenant_id BIGINT NOT NULL,
			region_code VARCHAR(64) NULL DEFAULT 'cn-east',
			%s VARCHAR(32) NOT NULL DEFAULT 'open',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE KEY uq_tenant_region (tenant_id, region_code),
			KEY idx_created_at (created_at)
		) ENGINE=InnoDB
	`, srcSchema, "`app-items`", "`order-state`"))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.audit_trail_new (
			id BIGINT NOT NULL PRIMARY KEY,
			note VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`, srcSchema))

	// Seed target MariaDB 11.4 schema missing region_code + uq_tenant_region + audit_trail_new,
	// while keeping identical_tbl unchanged and having MariaDB-specific quoted/NULL/apostrophe defaults
	// plus an extra column legacy_note and a FULLTEXT index for reverse MariaDB -> MySQL verification.
	mustExec(t, mariaDB, fmt.Sprintf(`
		CREATE TABLE %s.identical_tbl (
			id BIGINT NOT NULL PRIMARY KEY,
			code VARCHAR(32) NOT NULL
		) ENGINE=InnoDB
	`, dstSchema))
	mustExec(t, mariaDB, fmt.Sprintf(`
		CREATE TABLE %s.%s (
			id BIGINT NOT NULL PRIMARY KEY,
			tenant_id BIGINT NOT NULL,
			%s VARCHAR(32) NOT NULL DEFAULT 'open',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			legacy_note VARCHAR(64) NULL DEFAULT NULL,
			literal_null_str VARCHAR(16) NOT NULL DEFAULT 'NULL',
			empty_str VARCHAR(16) NOT NULL DEFAULT '',
			owner_quote VARCHAR(32) NOT NULL DEFAULT 'O''Brien',
			FULLTEXT KEY ft_legacy_note (legacy_note)
		) ENGINE=InnoDB
	`, dstSchema, "`app-items`", "`order-state`"))

	// Create least-privilege RO accounts on both instances + RW account on MariaDB for plan compile.
	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, roUser)) })
	mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, srcSchema, roUser))

	mustExec(t, mariaDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	mustExec(t, mariaDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, dstSchema, roUser))
	mustExec(t, mariaDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, rwUser, rwPass))
	mustExec(t, mariaDB, fmt.Sprintf(`GRANT SELECT, ALTER, INDEX ON %s.* TO '%s'@'%%'`, dstSchema, rwUser))

	mysqlCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	mysqlHost, mysqlPortStr, err := net.SplitHostPort(mysqlCfg.Addr)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	mysqlPort, _ := strconv.Atoi(mysqlPortStr)

	srcROCfg := *mysqlCfg
	srcROCfg.User = roUser
	srcROCfg.Passwd = roPass
	srcROCfg.DBName = srcSchema
	srcRODSN := srcROCfg.FormatDSN()

	dstRODSN := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", roUser, roPass, mariaHost, mariaPort, dstSchema)
	dstRWDSN := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", rwUser, rwPass, mariaHost, mariaPort, dstSchema)

	// Mocked DeltaScope HTTP server returning pass verdict for real v1.9.0 plan compile verification.
	dsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"verdict":  "pass",
			"coverage": map[string]any{"status": "full"},
			"summary":  map[string]any{"statements": 1, "blockers": 0, "warnings": 0, "notices": 0},
		})
	}))
	defer dsSrv.Close()

	adminID := insertAuthzTestUser(t, db, "v110-w1-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v110-w1-editor@example.com", "editor")

	var stgEnvID, prodEnvID, ownerAID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerAID); err != nil {
		t.Fatalf("find ownerA: %v", err)
	}
	ownerBRes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('v110-other-team', 'v110-other-team@example.com')`)
	if err != nil {
		t.Fatalf("insert ownerB: %v", err)
	}
	ownerBID, _ := ownerBRes.LastInsertId()

	// Scope editor ONLY to ownerAID (cannot see ownerBID).
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, version, created_at, updated_at) VALUES ('v110-team-a', 'V110 Team A', '', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID, _ := teamRes.LastInsertId()
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_members (team_id, user_id, role, source) VALUES (%d, %d, 'member', 'manual')`, teamID, editorID))
	mustExec(t, db, fmt.Sprintf(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (%d, NULL, %d)`, teamID, ownerAID))
	mustExec(t, db, fmt.Sprintf(`UPDATE users SET access_mode = 'scoped' WHERE id = %d`, editorID))
	// Require MFA for production target access so mixed prod/non-prod enforcement is exercised live.
	mustExec(t, db, `UPDATE security_policies SET require_mfa_for_production_access = 1 WHERE id = 1`)

	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		SQLExec: config.SQLExecConfig{
			IsProduction:       false,
			AllowPrivate:       true,
			AllowLoopback:      true,
			DeltaScopeBaseURL:  dsSrv.URL,
			DeltaScopePreset:   "safety",
			DeltaScopeTimeout:  3 * time.Second,
			DeltaScopeAPIToken: "ds-v110-token",
		},
	})
	defer parts.Close()
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	router := api.NewRouter(deps)

	_ = adminID
	adminToken := mustLogin(t, router, "v110-w1-admin@example.com", "secret123")
	editorNoMFAToken := mustLogin(t, router, "v110-w1-editor@example.com", "secret123")

	createDBCI := func(name string, envID, ownerID uint64, host string, port int) model.Resource {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
			"resourceType": "database_instance", "resourceSubtype": "mysql",
			"name": name, "displayName": name,
			"environmentId": envID, "ownerId": ownerID,
			"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
			"profile": map[string]any{"engine": "mysql", "host": host, "port": port},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create CI %s = %d %s", name, rec.Code, rec.Body.String())
		}
		var out model.Resource
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	srcCI := createDBCI("v110-src-mysql80", stgEnvID, ownerAID, mysqlHost, mysqlPort)
	dstCI := createDBCI("v110-dst-mariadb114", prodEnvID, ownerAID, mariaHost, mariaPort)
	otherCI := createDBCI("v110-other-team-mysql", stgEnvID, uint64(ownerBID), mysqlHost, mysqlPort)

	// Wire query target metadata + managed credential secrets.
	bindQuerySecret := func(resID uint64, ref, dsn string) {
		t.Helper()
		if r := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", resID), adminToken, map[string]any{
			"credentialRef": ref, "enabled": true, "environmentPolicy": "all_environments", "confirmAllEnvironments": true,
		}); r.Code != http.StatusOK {
			t.Fatalf("PUT target credential %s = %d %s", ref, r.Code, r.Body.String())
		}
		if r := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref, adminToken, map[string]any{
			"dsn": dsn,
		}); r.Code != http.StatusOK {
			t.Fatalf("PUT secret %s = %d %s", ref, r.Code, r.Body.String())
		}
	}
	bindQuerySecret(srcCI.ID, "V110_SRC_MYSQL_RO", srcRODSN)
	bindQuerySecret(dstCI.ID, "V110_DST_MARIA_RO", dstRODSN)
	bindQuerySecret(otherCI.ID, "V110_OTHER_MYSQL_RO", srcRODSN)

	// Wire RW execution credential on MariaDB dstCI so we can compile a real v1.9.0 plan from Schema Diff output.
	execCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "v110-dst-maria-ddl", "resourceId": dstCI.ID, "engine": "mysql",
		"allowedDatabases": []string{dstSchema}, "allowedModes": []string{model.SQLExecModeMySQLInstant, model.SQLExecModeMySQLInplace},
		"maxDmlRowsPerChange": 100, "dsn": dstRWDSN,
	})
	if execCredRec.Code != http.StatusCreated {
		t.Fatalf("create exec credential = %d %s", execCredRec.Code, execCredRec.Body.String())
	}
	var execCred model.DBExecCredential
	_ = json.Unmarshal(execCredRec.Body.Bytes(), &execCred)

	// 1. Two-sided 404 isolation: other-team endpoint on EITHER side returns 404 schema_target_not_found.
	for _, tc := range []struct {
		name  string
		srcID uint64
		dstID uint64
	}{
		{"out-of-scope source", otherCI.ID, dstCI.ID},
		{"out-of-scope target", srcCI.ID, otherCI.ID},
	} {
		rec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorNoMFAToken, map[string]any{
			"sourceTargetId": tc.srcID, "sourceDatabase": srcSchema,
			"targetTargetId": tc.dstID, "targetDatabase": dstSchema,
		})
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"schema_target_not_found"`) {
			t.Fatalf("%s = %d %s, want 404 schema_target_not_found", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 2. Production MFA gate: staging src -> production dst blocked until editor enrolls TOTP & re-logs in.
	noMFARec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorNoMFAToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
	})
	if noMFARec.Code != http.StatusForbidden || !strings.Contains(noMFARec.Body.String(), `"mfa_enrollment_required"`) {
		t.Fatalf("editor without MFA = %d %s, want 403 mfa_enrollment_required", noMFARec.Code, noMFARec.Body.String())
	}

	editorTOTPSecret := enrollAdminTOTP(t, router, editorNoMFAToken, clk)
	editorToken := mustLoginWithTOTP(t, router, "v110-w1-editor@example.com", "secret123", nextStepTOTPCode(t, editorTOTPSecret, clk))

	// 3. Live MySQL 8.0 -> MariaDB 11.4 Schema Diff.
	diffRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
	})
	if diffRec.Code != http.StatusOK {
		t.Fatalf("live MySQL->MariaDB Schema Diff = %d %s", diffRec.Code, diffRec.Body.String())
	}
	var diffResp model.SchemaDiffResponse
	if err := json.Unmarshal(diffRec.Body.Bytes(), &diffResp); err != nil {
		t.Fatalf("decode SchemaDiffResponse: %v", err)
	}
	if diffResp.Truncated || diffResp.TablesMissingTarget != 1 || diffResp.TablesModified < 1 {
		t.Fatalf("unexpected diff summary: %+v", diffResp)
	}
	if len(diffResp.DiffSHA256) != 64 {
		t.Fatalf("expected 64-hex diffSha256, got %q", diffResp.DiffSHA256)
	}
	var addColOrd, createTblOrd int
	var addColSQL string
	for _, st := range diffResp.Statements {
		switch st.OperationKind {
		case "add_column":
			if addColOrd == 0 && st.CompileEligible {
				addColOrd = st.Ordinal
				addColSQL = st.SQL
			}
		case "create_table":
			createTblOrd = st.Ordinal
			if st.CompileEligible {
				t.Fatalf("expected create_table to be preview-only (CompileEligible=false), got %+v", st)
			}
		}
	}
	if addColOrd == 0 || createTblOrd == 0 || !strings.Contains(addColSQL, "ALTER TABLE `app-items` ADD COLUMN `region_code`") {
		t.Fatalf("unexpected synthesized statements: %+v", diffResp.Statements)
	}

	// 4. Stale expectedDiffSha256 rejected with 409 Conflict.
	staleRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff/create-change", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
		"expectedDiffSha256":       strings.Repeat("0", 64),
		"selectedStatementOrdinal": addColOrd,
	})
	if staleRec.Code != http.StatusConflict || !strings.Contains(staleRec.Body.String(), `"schema_diff_stale"`) {
		t.Fatalf("stale create-change = %d %s, want 409 schema_diff_stale", staleRec.Code, staleRec.Body.String())
	}

	// 5. Preview-only create_table ordinal rejected with 422 schema_diff_statement_not_eligible.
	previewOnlyRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff/create-change", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
		"expectedDiffSha256":       diffResp.DiffSHA256,
		"selectedStatementOrdinal": createTblOrd,
	})
	if previewOnlyRec.Code != http.StatusUnprocessableEntity || !strings.Contains(previewOnlyRec.Body.String(), `"schema_diff_statement_not_eligible"`) {
		t.Fatalf("preview-only create-change = %d %s, want 422 schema_diff_statement_not_eligible", previewOnlyRec.Code, previewOnlyRec.Body.String())
	}

	// 6. Valid add_column ordinal creates managed_sql draft + precheck, and compiles cleanly into v1.9.0 plan!
	createRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff/create-change", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
		"expectedDiffSha256":       diffResp.DiffSHA256,
		"selectedStatementOrdinal": addColOrd,
		"title":                    "Sync region_code to MariaDB prod",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("valid create-change = %d %s, want 201", createRec.Code, createRec.Body.String())
	}
	var created model.SchemaDiffCreateChangeResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode SchemaDiffCreateChangeResponse: %v", err)
	}
	if created.Change.ExecutionKind != model.ChangeExecutionKindManagedSQL ||
		created.Change.ChangeType != "database_ddl" ||
		(created.SuggestedExecutionMode != model.SQLExecModeMySQLInstant && created.SuggestedExecutionMode != model.SQLExecModeMySQLInplace) ||
		created.Precheck.SQLText != addColSQL {
		t.Fatalf("unexpected created draft response: %+v", created)
	}

	planRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", created.Change.ID), editorToken, map[string]any{
		"precheckId": created.Precheck.ID, "execCredentialId": execCred.ID, "databaseName": dstSchema, "executionMode": created.SuggestedExecutionMode,
	})
	if planRec.Code != http.StatusCreated {
		t.Fatalf("compile v1.9.0 plan from Schema Diff precheckId = %d %s", planRec.Code, planRec.Body.String())
	}
	var plan model.ChangeSQLExecutionPlan
	_ = json.Unmarshal(planRec.Body.Bytes(), &plan)
	if plan.ExecutionMode != created.SuggestedExecutionMode || len(plan.RenderedSteps) != 1 {
		t.Fatalf("expected %s plan with 1 rendered step, got %+v", created.SuggestedExecutionMode, plan)
	}

	// 7. Reverse direction (MariaDB 11.4 -> MySQL 8.0) verifies decoded MariaDB defaults:
	//    - SQL NULL renders DEFAULT NULL (never DEFAULT 'NULL')
	//    - Literal 'NULL' renders DEFAULT 'NULL'
	//    - Literal '' renders DEFAULT ''
	//    - Literal 'O''Brien' renders DEFAULT 'O''Brien'
	//    - FULLTEXT index stays preview-only (CompileEligible=false).
	revRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorToken, map[string]any{
		"sourceTargetId": dstCI.ID, "sourceDatabase": dstSchema,
		"targetTargetId": srcCI.ID, "targetDatabase": srcSchema,
	})
	if revRec.Code != http.StatusOK {
		t.Fatalf("reverse MariaDB->MySQL Schema Diff = %d %s", revRec.Code, revRec.Body.String())
	}
	var revDiff model.SchemaDiffResponse
	if err := json.Unmarshal(revRec.Body.Bytes(), &revDiff); err != nil {
		t.Fatalf("decode reverse diff: %v", err)
	}
	var sawRevNull, sawRevLitNull, sawRevEmpty, sawRevQuote, sawRevFT bool
	for _, st := range revDiff.Statements {
		if strings.Contains(st.SQL, "'''") {
			t.Fatalf("MariaDB default double-quoted in synthesized SQL: %s", st.SQL)
		}
		switch {
		case strings.Contains(st.SQL, "ADD COLUMN `legacy_note`"):
			sawRevNull = true
			if !strings.Contains(st.SQL, "DEFAULT NULL") || strings.Contains(st.SQL, "DEFAULT 'NULL'") {
				t.Fatalf("MariaDB SQL NULL misrendered: %s", st.SQL)
			}
		case strings.Contains(st.SQL, "ADD COLUMN `literal_null_str`"):
			sawRevLitNull = true
			if !strings.Contains(st.SQL, "DEFAULT 'NULL'") {
				t.Fatalf("MariaDB literal 'NULL' misrendered: %s", st.SQL)
			}
		case strings.Contains(st.SQL, "ADD COLUMN `empty_str`"):
			sawRevEmpty = true
			if !strings.Contains(st.SQL, "DEFAULT ''") {
				t.Fatalf("MariaDB literal empty string misrendered: %s", st.SQL)
			}
		case strings.Contains(st.SQL, "ADD COLUMN `owner_quote`"):
			sawRevQuote = true
			if !strings.Contains(st.SQL, "DEFAULT 'O''Brien'") {
				t.Fatalf("MariaDB apostrophe literal misrendered: %s", st.SQL)
			}
		case strings.Contains(st.SQL, "ft_legacy_note"):
			sawRevFT = true
			if st.CompileEligible {
				t.Fatalf("FULLTEXT index must remain preview-only in MariaDB->MySQL diff: %+v", st)
			}
		}
	}
	if !sawRevNull || !sawRevLitNull || !sawRevEmpty || !sawRevQuote || !sawRevFT {
		t.Fatalf("missing reverse MariaDB->MySQL assertions: null=%v litNull=%v empty=%v quote=%v ft=%v stmts=%+v",
			sawRevNull, sawRevLitNull, sawRevEmpty, sawRevQuote, sawRevFT, revDiff.Statements)
	}

	// 8. v1.10.1: tableNames[] SQL pushdown + normalized CREATE TABLE snapshots +
	//    per-table combined ALTER draft creation & v1.9.0 plan compilation.
	scopedRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
		"tableNames": []string{"app-items"},
	})
	if scopedRec.Code != http.StatusOK {
		t.Fatalf("tableNames-scoped Schema Diff = %d %s", scopedRec.Code, scopedRec.Body.String())
	}
	var scopedDiff model.SchemaDiffResponse
	if err := json.Unmarshal(scopedRec.Body.Bytes(), &scopedDiff); err != nil {
		t.Fatalf("decode scoped diff: %v", err)
	}
	if len(scopedDiff.TableDiffs) != 1 || scopedDiff.TableDiffs[0].TableName != "app-items" {
		t.Fatalf("expected exactly 1 scoped table diff (app-items), got %+v", scopedDiff.TableDiffs)
	}
	appTD := scopedDiff.TableDiffs[0]
	if !strings.Contains(appTD.SourceCreateSQL, "CREATE TABLE `app-items`") || !strings.Contains(appTD.TargetCreateSQL, "CREATE TABLE `app-items`") {
		t.Fatalf("expected normalized CREATE TABLE snapshots on both sides, got src=%q dst=%q", appTD.SourceCreateSQL, appTD.TargetCreateSQL)
	}
	if appTD.CombinedAlter == nil || !appTD.CombinedAlter.CompileEligible || !strings.Contains(appTD.CombinedAlter.SQL, "ADD COLUMN `region_code`") {
		t.Fatalf("expected compileEligible combinedAlter on app-items, got %+v", appTD.CombinedAlter)
	}
	combCreateRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff/create-change", editorToken, map[string]any{
		"sourceTargetId": srcCI.ID, "sourceDatabase": srcSchema,
		"targetTargetId": dstCI.ID, "targetDatabase": dstSchema,
		"tableNames":            []string{"app-items"},
		"expectedDiffSha256":    scopedDiff.DiffSHA256,
		"selectedCombinedTable": "app-items",
		"title":                 "Combined ALTER sync app-items to MariaDB prod",
	})
	if combCreateRec.Code != http.StatusCreated {
		t.Fatalf("combined create-change = %d %s, want 201", combCreateRec.Code, combCreateRec.Body.String())
	}
	var combCreated model.SchemaDiffCreateChangeResponse
	if err := json.Unmarshal(combCreateRec.Body.Bytes(), &combCreated); err != nil {
		t.Fatalf("decode combined SchemaDiffCreateChangeResponse: %v", err)
	}
	if combCreated.Precheck.SQLText != appTD.CombinedAlter.SQL {
		t.Fatalf("combined precheck SQL = %q, want %q", combCreated.Precheck.SQLText, appTD.CombinedAlter.SQL)
	}
	combPlanRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", combCreated.Change.ID), editorToken, map[string]any{
		"precheckId": combCreated.Precheck.ID, "execCredentialId": execCred.ID, "databaseName": dstSchema, "executionMode": combCreated.SuggestedExecutionMode,
	})
	if combPlanRec.Code != http.StatusCreated {
		t.Fatalf("compile v1.9.0 plan from combined ALTER = %d %s", combPlanRec.Code, combPlanRec.Body.String())
	}
}

func TestV110Wave1_PostgreSQL16_SchemaDiff_And_TighteningDisclosureDiscovery(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w1_pg")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	pgContainer, err := pgc.Run(ctx, "postgres:16-alpine",
		pgc.WithDatabase("pgv110"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_v110_secret"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second)),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() { _ = pgContainer.Terminate(context.Background()) })

	pgHost, err := pgContainer.Host(ctx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	if pgHost == "localhost" {
		pgHost = "127.0.0.1"
	}
	pgMapped, err := pgContainer.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMapped.Port())

	adminConn := connectPG(t, pgHost, pgPort, "pgv110", "pgadmin", "pgadmin_v110_secret")
	execPG(t, adminConn, `CREATE ROLE ch_v110_ro NOSUPERUSER NOCREATEDB NOCREATEROLE LOGIN PASSWORD 'ch_v110_ro_secret'`)
	execPG(t, adminConn, `CREATE SCHEMA app_src`)
	execPG(t, adminConn, `CREATE SCHEMA app_dst`)
	execPG(t, adminConn, `GRANT USAGE ON SCHEMA app_src TO ch_v110_ro`)
	execPG(t, adminConn, `GRANT USAGE ON SCHEMA app_dst TO ch_v110_ro`)

	execPG(t, adminConn, `
		CREATE TABLE app_src.users (
			id BIGINT PRIMARY KEY,
			email VARCHAR(255) NOT NULL,
			api_secret TEXT NOT NULL,
			phone VARCHAR(32),
			national_id VARCHAR(64),
			home_address VARCHAR(255),
			win_path TEXT NOT NULL DEFAULT 'A\B',
			status VARCHAR(32) NOT NULL DEFAULT 'active',
			active BOOLEAN NOT NULL DEFAULT true,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		)
	`)
	execPG(t, adminConn, `CREATE UNIQUE INDEX uq_users_email ON app_src.users (email)`)
	execPG(t, adminConn, `CREATE INDEX idx_users_active_email ON app_src.users (email) WHERE (active = true)`)

	execPG(t, adminConn, `
		CREATE TABLE app_dst.users (
			id BIGINT PRIMARY KEY,
			email VARCHAR(255) NOT NULL,
			phone VARCHAR(32),
			status VARCHAR(32) NOT NULL DEFAULT 'active'
		)
	`)
	execPG(t, adminConn, `GRANT SELECT ON ALL TABLES IN SCHEMA app_src TO ch_v110_ro`)
	execPG(t, adminConn, `GRANT SELECT ON ALL TABLES IN SCHEMA app_dst TO ch_v110_ro`)

	pgRODSN := fmt.Sprintf("postgres://ch_v110_ro:ch_v110_ro_secret@%s:%d/pgv110?sslmode=disable", pgHost, pgPort)

	_ = insertAuthzTestUser(t, db, "v110-pg-admin@example.com", "admin")
	_ = insertAuthzTestUser(t, db, "v110-pg-editor@example.com", "editor")

	var stgEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   []byte("0123456789abcdef0123456789abcdef"),
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, "v110-pg-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v110-pg-editor@example.com", "secret123")

	pgCIRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "postgresql",
		"name": "v110-pg-target", "displayName": "V110 PG Target",
		"environmentId": stgEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "postgresql", "host": pgHost, "port": pgPort},
	})
	if pgCIRec.Code != http.StatusCreated {
		t.Fatalf("create PG CI = %d %s", pgCIRec.Code, pgCIRec.Body.String())
	}
	var pgCI model.Resource
	_ = json.Unmarshal(pgCIRec.Body.Bytes(), &pgCI)
	pgResID := pgCI.ID
	insertPGCredential(t, db, pgResID, "pgv110", "app_src", "V110_PG_RO", true, "all_environments")

	if r := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/V110_PG_RO", adminToken, map[string]any{
		"dsn": pgRODSN,
	}); r.Code != http.StatusOK {
		t.Fatalf("PUT pg secret = %d %s", r.Code, r.Body.String())
	}

	// 1. PG Schema Diff without explicit schemaName on EITHER side (using distinct schemas so generic same-endpoint validation is bypassed) is rejected.
	for _, body := range []map[string]any{
		{"sourceTargetId": pgResID, "sourceDatabase": "pgv110", "targetTargetId": pgResID, "targetDatabase": "pgv110", "targetSchema": "app_dst"},
		{"sourceTargetId": pgResID, "sourceDatabase": "pgv110", "sourceSchema": "app_src", "targetTargetId": pgResID, "targetDatabase": "pgv110"},
	} {
		noSchemaRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorToken, body)
		if noSchemaRec.Code != http.StatusBadRequest && noSchemaRec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("PG Schema Diff missing one schema = %d %s, want 400/422", noSchemaRec.Code, noSchemaRec.Body.String())
		}
	}

	// 2. Live PostgreSQL 16 Schema Diff between app_src and app_dst includes column + composite/partial index DDL.
	pgDiffRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", editorToken, map[string]any{
		"sourceTargetId": pgResID, "sourceDatabase": "pgv110", "sourceSchema": "app_src",
		"targetTargetId": pgResID, "targetDatabase": "pgv110", "targetSchema": "app_dst",
	})
	if pgDiffRec.Code != http.StatusOK {
		t.Fatalf("PG Schema Diff = %d %s", pgDiffRec.Code, pgDiffRec.Body.String())
	}
	var pgDiff model.SchemaDiffResponse
	if err := json.Unmarshal(pgDiffRec.Body.Bytes(), &pgDiff); err != nil {
		t.Fatalf("decode PG diff: %v", err)
	}
	joinedSQL := make([]string, 0, len(pgDiff.Statements))
	for _, st := range pgDiff.Statements {
		joinedSQL = append(joinedSQL, st.SQL)
	}
	allPGSQL := strings.Join(joinedSQL, "\n")
	if !strings.Contains(allPGSQL, `ALTER TABLE "app_dst"."users" ADD COLUMN "api_secret"`) ||
		!strings.Contains(allPGSQL, `ALTER TABLE "app_dst"."users" ADD COLUMN "win_path" text NOT NULL DEFAULT 'A\B'`) ||
		!strings.Contains(allPGSQL, `CREATE UNIQUE INDEX CONCURRENTLY "uq_users_email" ON "app_dst"."users"`) ||
		!strings.Contains(allPGSQL, `idx_users_active_email`) {
		t.Fatalf("expected PG schema-qualified ADD COLUMN + exact backslash default + UNIQUE/partial indexes, got:\n%s", allPGSQL)
	}
	if strings.Contains(allPGSQL, `'A\\B'`) {
		t.Fatalf("PostgreSQL backslash literal was wrongly doubled in:\n%s", allPGSQL)
	}
	for _, st := range pgDiff.Statements {
		if strings.Contains(st.SQL, "idx_users_active_email") && st.CompileEligible {
			t.Fatalf("expected partial PG index to be preview-only, got %+v", st)
		}
	}

	// 3. Tightening-Only Disclosure Discovery against live PostgreSQL catalog.
	// Seed exposed_raw policies (email, api_secret, home_address) + already masked (phone),
	// leaving national_id unconfigured (default fail-closed blocked).
	seedPolicy := func(col string, mode model.ResultDisclosureMode) uint64 {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminToken, map[string]any{
			"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
			"objectName": "users", "columnName": col, "mode": mode,
		})
		if rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
			t.Fatalf("seed policy %s = %d %s", col, rec.Code, rec.Body.String())
		}
		var out model.ResultDisclosurePolicy
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	emailPolID := seedPolicy("email", model.ResultDisclosureRawCopyAllowed)
	secretPolID := seedPolicy("api_secret", model.ResultDisclosureRawCopyAllowed)
	homePolID := seedPolicy("home_address", model.ResultDisclosureRawCopyAllowed)
	_ = seedPolicy("phone", model.ResultDisclosureMaskedNoCopy)

	// Non-admin blocked from discovery & apply.
	if r := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/discover", editorToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("editor discover = %d %s, want 403", r.Code, r.Body.String())
	}

	discRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/discover", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
	})
	if discRec.Code != http.StatusOK {
		t.Fatalf("admin discover = %d %s", discRec.Code, discRec.Body.String())
	}
	var disc model.DisclosureDiscoveryResponse
	if err := json.Unmarshal(discRec.Body.Bytes(), &disc); err != nil {
		t.Fatalf("decode discovery response: %v", err)
	}
	if disc.Summary.ExposedRawCount != 3 || disc.Summary.UnconfiguredBlocked != 1 || disc.Summary.AlreadyMaskedCount != 1 {
		t.Fatalf("unexpected discovery summary: %+v", disc.Summary)
	}
	itemByCol := map[string]model.DisclosureDiscoveryItem{}
	for _, it := range disc.Items {
		itemByCol[it.ColumnName] = it
	}
	if itemByCol["national_id"].PolicyState != model.DisclosureDiscoveryStateUnconfiguredBlocked || !itemByCol["national_id"].Actionable || len(itemByCol["national_id"].AllowedActions) != 1 || itemByCol["national_id"].AllowedActions[0] != model.DisclosureTightenToMasked {
		t.Fatalf("national_id must be actionable unconfigured_blocked with tighten_to_masked: %+v", itemByCol["national_id"])
	}
	if itemByCol["api_secret"].RecommendedAction != model.DisclosureTightenDeleteRow ||
		itemByCol["email"].RecommendedAction != model.DisclosureTightenToMasked {
		t.Fatalf("unexpected recommendations: api_secret=%+v email=%+v", itemByCol["api_secret"], itemByCol["email"])
	}

	// Refuse stale expectedScanSha256 (409) & unconfigured_blocked target (422/400).
	if r := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
		"expectedScanSha256": strings.Repeat("e", 64),
		"items":              []map[string]any{{"policyId": emailPolID, "objectName": "users", "columnName": "email", "action": "tighten_to_masked"}},
	}); r.Code != http.StatusConflict {
		t.Fatalf("stale apply = %d %s, want 409", r.Code, r.Body.String())
	}
	if r := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
		"expectedScanSha256": disc.ScanSHA256,
		"items":              []map[string]any{{"policyId": 999999, "objectName": "users", "columnName": "national_id", "action": "tighten_to_masked"}},
	}); r.Code != http.StatusUnprocessableEntity && r.Code != http.StatusBadRequest {
		t.Fatalf("apply on unconfigured_blocked = %d %s, want 400/422", r.Code, r.Body.String())
	}

	// Refuse whitespace-padded action cleanly with 400 validation_failed (never silently omitted or miscounted).
	if r := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
		"expectedScanSha256": disc.ScanSHA256,
		"items":              []map[string]any{{"policyId": emailPolID, "objectName": "users", "columnName": "email", "action": "tighten_to_masked "}},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("whitespace-padded action = %d %s, want 400", r.Code, r.Body.String())
	}

	// Valid tightening batch: tighten email -> masked_no_copy, delete api_secret -> absent.
	applyRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
		"expectedScanSha256": disc.ScanSHA256,
		"items": []map[string]any{
			{"policyId": emailPolID, "objectName": "users", "columnName": "email", "action": "tighten_to_masked"},
			{"policyId": secretPolID, "objectName": "users", "columnName": "api_secret", "action": "delete_policy"},
		},
	})
	if applyRec.Code != http.StatusOK {
		t.Fatalf("apply suggestions = %d %s", applyRec.Code, applyRec.Body.String())
	}
	var applyResp model.DisclosureDiscoveryApplyResponse
	_ = json.Unmarshal(applyRec.Body.Bytes(), &applyResp)
	if applyResp.UpdatedToMaskedCount != 1 || applyResp.DeletedPolicyCount != 1 || applyResp.TotalTightenedCount != 2 {
		t.Fatalf("unexpected apply response: %+v", applyResp)
	}

	// Verify DB truth: email is masked_no_copy, api_secret & national_id have ZERO rows (never inserted blocked).
	var emailMode string
	if err := db.QueryRow(`SELECT mode FROM query_result_disclosure_policies WHERE id = ?`, emailPolID).Scan(&emailMode); err != nil || emailMode != "masked_no_copy" {
		t.Fatalf("email mode after tighten = %q err=%v, want masked_no_copy", emailMode, err)
	}
	var secretAndNationalCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM query_result_disclosure_policies WHERE target_resource_id = ? AND column_name IN ('api_secret', 'national_id')`, pgResID).Scan(&secretAndNationalCount); err != nil || secretAndNationalCount != 0 {
		t.Fatalf("expected api_secret and national_id to stay absent (0 rows), got %d err=%v", secretAndNationalCount, err)
	}

	// Re-discover and simulate concurrent deletion before apply: must 409 and keep home_address absent!
	disc2Rec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/discover", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
	})
	if disc2Rec.Code != http.StatusOK {
		t.Fatalf("second discover = %d %s", disc2Rec.Code, disc2Rec.Body.String())
	}
	var disc2 model.DisclosureDiscoveryResponse
	_ = json.Unmarshal(disc2Rec.Body.Bytes(), &disc2)

	mustExec(t, db, fmt.Sprintf(`DELETE FROM query_result_disclosure_policies WHERE id = %d`, homePolID))

	raceApplyRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
		"targetResourceId": pgResID, "databaseName": "pgv110", "schemaName": "app_src",
		"expectedScanSha256": disc2.ScanSHA256,
		"items": []map[string]any{
			{"policyId": homePolID, "objectName": "users", "columnName": "home_address", "action": "tighten_to_masked"},
		},
	})
	if raceApplyRec.Code != http.StatusConflict || !strings.Contains(raceApplyRec.Body.String(), `"disclosure_discovery_stale"`) {
		t.Fatalf("concurrent delete apply = %d %s, want 409 disclosure_discovery_stale", raceApplyRec.Code, raceApplyRec.Body.String())
	}
	var homeCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM query_result_disclosure_policies WHERE id = ?`, homePolID).Scan(&homeCount); err != nil || homeCount != 0 {
		t.Fatalf("expected home_address row to stay absent after 409, got count=%d err=%v", homeCount, err)
	}

	// Verify strictly counts-only audit_events were recorded with exact allowlisted keys
	// (no databaseName, schemaName, scanSha256, table/column names, or sample values).
	rows, err := db.Query(`SELECT event_type, CAST(changes AS CHAR) FROM audit_events WHERE target_resource_id = ? AND event_type IN ('query.disclosure.discovery.scanned', 'query.disclosure.discovery.applied')`, pgResID)
	if err != nil {
		t.Fatalf("query discovery audit events: %v", err)
	}
	defer rows.Close()
	allowedByType := map[string]map[string]bool{
		"query.disclosure.discovery.scanned": {
			"scannedTables": true, "scannedColumns": true, "sensitiveColumns": true,
			"exposedRawCount": true, "unconfiguredBlockedCount": true, "alreadyMaskedCount": true, "truncated": true,
		},
		"query.disclosure.discovery.applied": {
			"updatedToMaskedCount": true, "createdMaskedCount": true, "deletedPolicyCount": true, "totalTightenedCount": true,
		},
	}
	seenTypes := map[string]int{}
	for rows.Next() {
		var evType, rawJSON string
		if err := rows.Scan(&evType, &rawJSON); err != nil {
			t.Fatalf("scan audit row: %v", err)
		}
		seenTypes[evType]++
		var changes []model.AuditChange
		if err := json.Unmarshal([]byte(rawJSON), &changes); err != nil {
			t.Fatalf("unmarshal audit changes for %s: %v (%s)", evType, err, rawJSON)
		}
		allowed := allowedByType[evType]
		if len(changes) != len(allowed) {
			t.Fatalf("unexpected field count for %s: %+v", evType, changes)
		}
		for _, ch := range changes {
			if !allowed[ch.Field] {
				t.Fatalf("non-count field %q leaked in %s audit: %s", ch.Field, evType, rawJSON)
			}
		}
	}
	if seenTypes["query.disclosure.discovery.scanned"] < 1 || seenTypes["query.disclosure.discovery.applied"] != 1 {
		t.Fatalf("expected both discovery audit event types, got %+v", seenTypes)
	}
}
