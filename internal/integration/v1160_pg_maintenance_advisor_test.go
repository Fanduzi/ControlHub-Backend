//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	pgc "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestV1160_PostgreSQLMaintenanceAdvisor_LivePGAndSecurityGates(t *testing.T) {
	ctx := context.Background()
	startCtx, startCancel := context.WithTimeout(ctx, 3*time.Minute)
	defer startCancel()

	// Spin up real disposable PostgreSQL 16 container.
	container, err := pgc.Run(startCtx, "postgres:16-alpine",
		pgc.WithDatabase("advisorpg"),
		pgc.WithUsername("pgadmin"),
		pgc.WithPassword("pgadmin_secret_123"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(90*time.Second),
		),
	)
	if err != nil {
		t.Fatalf("start postgres:16-alpine: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer stopCancel()
		_ = container.Terminate(stopCtx)
	})

	pgHost, err := container.Host(startCtx)
	if err != nil {
		t.Fatalf("pg host: %v", err)
	}
	pgMapped, err := container.MappedPort(startCtx, "5432/tcp")
	if err != nil {
		t.Fatalf("pg port: %v", err)
	}
	pgPort, _ := strconv.Atoi(pgMapped.Port())

	pgAdminDSN := fmt.Sprintf("postgres://pgadmin:pgadmin_secret_123@%s:%d/advisorpg?sslmode=disable", pgHost, pgPort)
	pgAdminConn, err := pgx.Connect(ctx, pgAdminDSN)
	if err != nil {
		t.Fatalf("connect pg admin: %v", err)
	}
	defer func() { _ = pgAdminConn.Close(ctx) }()

	// Provision strict least-privilege diagnostic_ro role (zero user-table SELECT privileges)
	// plus realistic tables/indexes covering bloat, unused indexes (excluding PK/unique/constraints),
	// and sequential-scan hotspots.
	setupSQL := []string{
		`CREATE ROLE diag_ro LOGIN PASSWORD 'diag_ro_secret_v116' NOSUPERUSER NOCREATEDB NOCREATEROLE NOBYPASSRLS`,
		`GRANT pg_read_all_stats TO diag_ro`,
		`REVOKE CREATE ON SCHEMA public FROM PUBLIC`,

		// 1. Critical bloated table with PK, UNIQUE index, UNIQUE constraint, and one truly unused non-unique index.
		`CREATE TABLE public.bloated_orders (
			id BIGINT PRIMARY KEY,
			order_code TEXT NOT NULL,
			ref_code TEXT NOT NULL,
			status TEXT NOT NULL,
			payload TEXT NOT NULL,
			CONSTRAINT uq_bloated_orders_ref UNIQUE (ref_code)
		) WITH (autovacuum_enabled = false)`,
		`CREATE UNIQUE INDEX idx_bloated_orders_code_uk ON public.bloated_orders (order_code)`,
		`CREATE INDEX idx_bloated_orders_legacy ON public.bloated_orders (status, payload)`,
		`INSERT INTO public.bloated_orders (id, order_code, ref_code, status, payload)
		 SELECT g, 'ORD-' || g, 'REF-' || g, 'pending', repeat('x', 80)
		 FROM generate_series(1, 25000) AS g`,
		`ANALYZE public.bloated_orders`,
		`DELETE FROM public.bloated_orders WHERE id <= 12000`,
		`REVOKE ALL ON public.bloated_orders FROM PUBLIC`,

		// 2. Sequential-scan hotspot table (>= 10,000 live tuples, > 100 seq scans, 0 idx scans, healthy bloat).
		`CREATE TABLE public.seq_hotspot_events (
			id BIGINT PRIMARY KEY,
			kind TEXT NOT NULL,
			payload TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.seq_hotspot_events (id, kind, payload)
		 SELECT g, 'evt', 'body-' || g
		 FROM generate_series(1, 12000) AS g`,
		`ANALYZE public.seq_hotspot_events`,
		`REVOKE ALL ON public.seq_hotspot_events FROM PUBLIC`,

		// 3. Large table never vacuumed or analyzed (warning vacuum_analyze).
		`CREATE TABLE public.never_analyzed_ledger (
			id BIGINT PRIMARY KEY,
			note TEXT NOT NULL
		) WITH (autovacuum_enabled = false)`,
		`INSERT INTO public.never_analyzed_ledger (id, note)
		 SELECT g, 'row'
		 FROM generate_series(1, 11000) AS g`,
		`REVOKE ALL ON public.never_analyzed_ledger FROM PUBLIC`,
	}
	for _, stmt := range setupSQL {
		if _, err := pgAdminConn.Exec(ctx, stmt); err != nil {
			t.Fatalf("pg setup %q: %v", stmt, err)
		}
	}

	// Execute 105 sequential scans on seq_hotspot_events without using primary key index.
	for i := 0; i < 105; i++ {
		var cnt int64
		if err := pgAdminConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.seq_hotspot_events WHERE kind = 'never-matches'`).Scan(&cnt); err != nil {
			t.Fatalf("seq scan #%d: %v", i, err)
		}
	}
	// Force immediate PostgreSQL 16 stats flush so pg_stat_user_tables reflects dead tuples & seq_scan deterministically.
	if _, err := pgAdminConn.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatalf("pg_stat_force_next_flush: %v", err)
	}
	// Execute one tiny catalog read to ensure flush completes.
	var flushCheck int64
	if err := pgAdminConn.QueryRow(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_stat_user_tables`).Scan(&flushCheck); err != nil {
		t.Fatalf("flush check: %v", err)
	}

	// Boot isolated ControlHub metadata DB and router.
	db := setupIsolatedV160DB(t, "ch_v1160_pg_advisor_it")
	adminEmail := "v1160-admin@example.com"
	viewerEmail := "v1160-viewer@example.com"
	scopedInEmail := "v1160-scoped-in@example.com"
	scopedOutEmail := "v1160-scoped-out@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, viewerEmail, "viewer")
	scopedInID := insertAuthzTestUser(t, db, scopedInEmail, "viewer")
	scopedOutID := insertAuthzTestUser(t, db, scopedOutEmail, "viewer")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id IN (?, ?)`, scopedInID, scopedOutID)

	var stagingEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("select staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("select prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}

	// Grant scopedInID access to stagingEnvID via a team scope; scopedOutID gets no scopes.
	teamRes, err := db.Exec(`INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v1160-pg-team', 'PG Team', 'scoped team', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID, _ := teamRes.LastInsertId()
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, scopedInID)
	mustExec(t, db, `INSERT INTO team_scopes (team_id, environment_id, created_at) VALUES (?, ?, UTC_TIMESTAMP(6))`, teamID, stagingEnvID)

	resRepo := mysql.NewResourceRepository(db)
	pgRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-staging", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(pg): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, pgRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(pg): %v", err)
	}

	mysqlRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-mysql-staging", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(mysql): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, mysqlRes.ID, "mysql", "8.0.40", "127.0.0.1", 3306, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(mysql): %v", err)
	}

	// Pick a guaranteed closed local TCP port for unreachable PG verification.
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral: %v", err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	unreachablePGRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-unreachable-pg", ResourceType: "database_instance", EnvironmentID: stagingEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(unreachable): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, unreachablePGRes.ID, "postgresql", "16", "127.0.0.1", closedPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(unreachable): %v", err)
	}

	prodPGRes, err := resRepo.CreateResource(ctx, model.ResourceCreateInput{
		Name: "v1160-orders-pg-prod", ResourceType: "database_instance", EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("CreateResource(prod pg): %v", err)
	}
	if err := resRepo.UpsertDatabaseInstanceProfile(ctx, prodPGRes.ID, "postgresql", "16", pgHost, pgPort, "primary"); err != nil {
		t.Fatalf("UpsertDatabaseInstanceProfile(prod pg): %v", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:           authzIntegrationSecret,
		PersonalQueryTokens: true,
		DBDiagnostics: config.DBDiagnosticsConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()

	clk := &v180StepClock{now: time.Now().UTC()}
	parts.UserMFAService.WithClock(clk)
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")
	scopedInToken := mustLogin(t, router, scopedInEmail, "secret123")
	scopedOutToken := mustLogin(t, router, scopedOutEmail, "secret123")

	// Register diagnostic credentials and targets.
	pgDSN := fmt.Sprintf("postgres://diag_ro:diag_ro_secret_v116@%s:%d/advisorpg?sslmode=disable", pgHost, pgPort)
	pgCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-pg-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro", "dsn": pgDSN,
	})
	if pgCredRec.Code != http.StatusCreated {
		t.Fatalf("create pg cred = %d %s", pgCredRec.Code, pgCredRec.Body.String())
	}
	var pgCred model.DBDiagCredential
	_ = json.Unmarshal(pgCredRec.Body.Bytes(), &pgCred)

	mysqlCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-mysql-ro", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": "diag_ro:pw@tcp(127.0.0.1:3306)/?tls=false",
	})
	if mysqlCredRec.Code != http.StatusCreated {
		t.Fatalf("create mysql cred = %d %s", mysqlCredRec.Code, mysqlCredRec.Body.String())
	}
	var mysqlCred model.DBDiagCredential
	_ = json.Unmarshal(mysqlCredRec.Body.Bytes(), &mysqlCred)

	unreachCredRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-credentials", adminToken, map[string]any{
		"name": "v1160-unreach-pg-ro", "engine": "postgresql", "credentialKind": "diagnostic_ro",
		"dsn": fmt.Sprintf("postgres://diag_ro:super_secret_pw_999@127.0.0.1:%d/advisorpg?sslmode=disable", closedPort),
	})
	if unreachCredRec.Code != http.StatusCreated {
		t.Fatalf("create unreachable pg cred = %d %s", unreachCredRec.Code, unreachCredRec.Body.String())
	}
	var unreachCred model.DBDiagCredential
	_ = json.Unmarshal(unreachCredRec.Body.Bytes(), &unreachCred)

	for _, bind := range []map[string]any{
		{"resourceId": pgRes.ID, "engine": "postgresql", "diagCredentialId": pgCred.ID},
		{"resourceId": mysqlRes.ID, "engine": "mysql", "diagCredentialId": mysqlCred.ID},
		{"resourceId": unreachablePGRes.ID, "engine": "postgresql", "diagCredentialId": unreachCred.ID},
		{"resourceId": prodPGRes.ID, "engine": "postgresql", "diagCredentialId": pgCred.ID},
	} {
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/db-diagnostic-targets", adminToken, bind)
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind target %+v = %d %s", bind, rec.Code, rec.Body.String())
		}
	}

	// 1. Live PostgreSQL advisor call by admin & global viewer against least-privilege diag_ro.
	for _, tc := range []struct {
		name  string
		token string
	}{
		{"admin", adminToken},
		{"global viewer", viewerToken},
	} {
		rec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), tc.token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s advisor = %d %s", tc.name, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s missing Cache-Control: no-store", tc.name)
		}
		var resp model.PGMaintenanceAdvisorResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s unmarshal advisor response: %v", tc.name, err)
		}
		if resp.DatabaseID != pgRes.ID || resp.DatabaseName != "v1160-orders-pg-staging" || resp.Engine != "postgresql" || resp.DetailRedactedByScope {
			t.Fatalf("%s unexpected header: %+v", tc.name, resp)
		}
		if resp.Summary.TablesAnalyzed < 3 || resp.Summary.BloatCriticalCount < 1 || resp.Summary.BloatWarningCount < 1 ||
			resp.Summary.UnusedIndexCount != 1 || resp.Summary.UnusedIndexReclaimableBytes == 0 || resp.Summary.SeqScanHotspotCount < 1 {
			t.Fatalf("%s unexpected summary: %+v (body=%s)", tc.name, resp.Summary, rec.Body.String())
		}

		var sawBloated, sawNeverAnalyzed, sawSeqTable bool
		for _, tbl := range resp.Tables {
			switch tbl.TableName {
			case "bloated_orders":
				sawBloated = true
				if tbl.Severity != model.PGAdvisorSeverityCritical || tbl.RecommendedAction != model.PGAdvisorActionVacuumAnalyze ||
					tbl.SuggestedSQL != `VACUUM (ANALYZE) "public"."bloated_orders";` || tbl.DeadTuples < 10000 || tbl.DeadTupleRatioPct < 20 {
					t.Fatalf("%s unexpected bloated_orders item: %+v", tc.name, tbl)
				}
			case "never_analyzed_ledger":
				sawNeverAnalyzed = true
				if tbl.Severity != model.PGAdvisorSeverityWarning || tbl.RecommendedAction != model.PGAdvisorActionVacuumAnalyze ||
					tbl.SuggestedSQL != `VACUUM (ANALYZE) "public"."never_analyzed_ledger";` || tbl.LastAnalyzeAt != nil || tbl.LastVacuumAt != nil || tbl.LastAutovacuumAt != nil {
					t.Fatalf("%s unexpected never_analyzed_ledger item: %+v", tc.name, tbl)
				}
			case "seq_hotspot_events":
				sawSeqTable = true
				if tbl.Severity != model.PGAdvisorSeverityWarning || tbl.RecommendedAction != model.PGAdvisorActionReviewIndex || tbl.SuggestedSQL != "" {
					t.Fatalf("%s unexpected seq_hotspot_events item: %+v", tc.name, tbl)
				}
			}
		}
		if !sawBloated || !sawNeverAnalyzed || !sawSeqTable {
			t.Fatalf("%s missing expected tables: bloated=%v neverAnalyzed=%v seqTable=%v tables=%+v", tc.name, sawBloated, sawNeverAnalyzed, sawSeqTable, resp.Tables)
		}

		// Verify PK, unique index, and unique constraint index are NEVER included in unusedIndexes.
		if len(resp.UnusedIndexes) != 1 || resp.UnusedIndexes[0].IndexName != "idx_bloated_orders_legacy" ||
			resp.UnusedIndexes[0].IsPrimary || resp.UnusedIndexes[0].IsUnique || resp.UnusedIndexes[0].IdxScan != 0 ||
			resp.UnusedIndexes[0].SuggestedSQL != `DROP INDEX CONCURRENTLY IF EXISTS "public"."idx_bloated_orders_legacy";` {
			t.Fatalf("%s unexpected unusedIndexes (must exclude PK/unique/constraints): %+v", tc.name, resp.UnusedIndexes)
		}

		// Verify seqScanHotspots includes seq_hotspot_events with guidance.
		var sawHotspot bool
		for _, hs := range resp.SeqScanHotspots {
			if hs.TableName == "seq_hotspot_events" {
				sawHotspot = true
				if hs.SeqScan <= 100 || hs.LiveTuples < 10000 || hs.SeqScanPct < 90 || hs.Guidance == "" {
					t.Fatalf("%s unexpected hotspot item: %+v", tc.name, hs)
				}
			}
		}
		if !sawHotspot {
			t.Fatalf("%s missing seq_hotspot_events in seqScanHotspots: %+v", tc.name, resp.SeqScanHotspots)
		}
	}

	// 2. Non-PostgreSQL engine returns 400 validation_failed.
	mysqlRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", mysqlRes.ID), adminToken, nil)
	if mysqlRec.Code != http.StatusBadRequest || !strings.Contains(mysqlRec.Body.String(), `"error":"validation_failed"`) {
		t.Fatalf("mysql advisor = %d %s, want 400 validation_failed", mysqlRec.Code, mysqlRec.Body.String())
	}

	// 3. Unconfigured resource returns 404 db_diag_target_not_found.
	missingRec := doWave2JSON(t, router, http.MethodGet, "/databases/999999/pg-maintenance-advisor", adminToken, nil)
	if missingRec.Code != http.StatusNotFound || !strings.Contains(missingRec.Body.String(), `"error":"db_diag_target_not_found"`) {
		t.Fatalf("missing target advisor = %d %s, want 404 db_diag_target_not_found", missingRec.Code, missingRec.Body.String())
	}

	// 4. Unreachable PG returns 502 db_diag_unreachable without leaking DSN password.
	unreachRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", unreachablePGRes.ID), adminToken, nil)
	if unreachRec.Code != http.StatusBadGateway || !strings.Contains(unreachRec.Body.String(), `"error":"db_diag_unreachable"`) {
		t.Fatalf("unreachable pg advisor = %d %s, want 502 db_diag_unreachable", unreachRec.Code, unreachRec.Body.String())
	}
	if strings.Contains(unreachRec.Body.String(), "super_secret_pw_999") {
		t.Fatal("unreachable error body leaked DSN password")
	}

	// 5. Scoped access isolation & whole-instance detail redaction.
	scopedOutRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), scopedOutToken, nil)
	if scopedOutRec.Code != http.StatusNotFound || !strings.Contains(scopedOutRec.Body.String(), `"error":"db_diag_target_not_found"`) {
		t.Fatalf("out-of-scope advisor = %d %s, want 404 db_diag_target_not_found", scopedOutRec.Code, scopedOutRec.Body.String())
	}
	scopedInRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), scopedInToken, nil)
	if scopedInRec.Code != http.StatusOK {
		t.Fatalf("in-scope advisor = %d %s, want 200", scopedInRec.Code, scopedInRec.Body.String())
	}
	var scopedResp model.PGMaintenanceAdvisorResponse
	if err := json.Unmarshal(scopedInRec.Body.Bytes(), &scopedResp); err != nil {
		t.Fatalf("unmarshal scoped advisor: %v", err)
	}
	if !scopedResp.DetailRedactedByScope || scopedResp.Summary.BloatCriticalCount < 1 || scopedResp.Summary.UnusedIndexCount != 1 ||
		len(scopedResp.Tables) != 0 || len(scopedResp.UnusedIndexes) != 0 || len(scopedResp.SeqScanHotspots) != 0 {
		t.Fatalf("scoped in-scope advisor must redact detail arrays while preserving summary: %+v", scopedResp)
	}

	// 6. Production MFA gate (403 mfa_enrollment_required before enrollment, 200 after enrollment).
	_ = enrollAdminTOTP(t, router, adminToken, clk)
	policyRec := doWave2JSON(t, router, http.MethodPut, "/admin/security-policy", adminToken, map[string]any{
		"requireMfaForProductionAccess": true,
		"requireMfaForAdmins":           false,
	})
	if policyRec.Code != http.StatusOK {
		t.Fatalf("enable prod MFA policy = %d %s", policyRec.Code, policyRec.Body.String())
	}
	// Global viewer without TOTP enrolled is blocked on production PG advisor.
	viewerProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGRes.ID), viewerToken, nil)
	if viewerProdRec.Code != http.StatusForbidden || !strings.Contains(viewerProdRec.Body.String(), `"error":"mfa_enrollment_required"`) {
		t.Fatalf("prod PG advisor without MFA = %d %s, want 403 mfa_enrollment_required", viewerProdRec.Code, viewerProdRec.Body.String())
	}
	// Enrolled admin passes production MFA check.
	adminProdRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", prodPGRes.ID), adminToken, nil)
	if adminProdRec.Code != http.StatusOK {
		t.Fatalf("prod PG advisor with enrolled admin = %d %s, want 200", adminProdRec.Code, adminProdRec.Body.String())
	}

	// 7. Machine credentials (chmp_*) are rejected with 403 machine_scope_denied.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", adminToken, map[string]any{
		"name": "v1160-personal-ops", "scopes": []string{"ops:read"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create personal machine principal = %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpIssue model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpIssue); err != nil || mpIssue.Secret == "" {
		t.Fatalf("decode machine credential issue: %v body=%s", err, mpRec.Body.String())
	}
	mReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/databases/%d/pg-maintenance-advisor", pgRes.ID), nil)
	mReq.Header.Set("Authorization", "Bearer "+mpIssue.Secret)
	mRec := httptest.NewRecorder()
	router.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusForbidden || !strings.Contains(mRec.Body.String(), `"error":"machine_scope_denied"`) {
		t.Fatalf("machine credential on pg advisor = %d %s, want 403 machine_scope_denied", mRec.Code, mRec.Body.String())
	}
}
