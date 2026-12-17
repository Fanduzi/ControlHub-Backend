//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

type controllableV1170Clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *controllableV1170Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *controllableV1170Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestV1170DisclosureRevealMySQL(t *testing.T) {
	// 1. Isolated migration 00070 rollback guard test (pinned strictly with goose.UpTo(guardDB, ".", 70)
	//    so future migrations 00071+ can never interfere).
	t.Run("migration 00070 down guard and clean rollback", func(t *testing.T) {
		const guardSchema = "ch_v1170_migration_70_guard"
		admin := setupTestDB(t)
		dropDatabase(t, admin, guardSchema)
		createDatabase(t, admin, guardSchema)
		t.Cleanup(func() { dropDatabase(t, admin, guardSchema) })

		guardDB := openNamedTestDB(t, guardSchema)
		goose.SetBaseFS(migrations.FS)
		defer goose.SetBaseFS(nil)
		if err := goose.SetDialect("mysql"); err != nil {
			t.Fatalf("goose.SetDialect: %v", err)
		}
		if err := goose.UpTo(guardDB, ".", 70); err != nil {
			t.Fatalf("goose.UpTo(70): %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 70)

		for _, col := range []string{"schema_name", "object_name", "column_name"} {
			var coll string
			if err := guardDB.QueryRow(`
				SELECT COLLATION_NAME
				FROM information_schema.COLUMNS
				WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'query_access_requests' AND COLUMN_NAME = ?
			`, col).Scan(&coll); err != nil {
				t.Fatalf("lookup collation for query_access_requests.%s: %v", col, err)
			}
			if coll != "utf8mb4_0900_bin" {
				t.Fatalf("query_access_requests.%s collation = %q, want utf8mb4_0900_bin", col, coll)
			}
		}
		if !indexExists(t, guardDB, "query_access_requests", "idx_qar_reveal_active") {
			t.Fatal("query_access_requests.idx_qar_reveal_active missing after UpTo(70)")
		}
		var chkCount int
		if err := guardDB.QueryRow(`
			SELECT COUNT(*)
			FROM information_schema.TABLE_CONSTRAINTS
			WHERE TABLE_SCHEMA = DATABASE()
			  AND TABLE_NAME = 'query_access_requests'
			  AND CONSTRAINT_TYPE = 'CHECK'
			  AND CONSTRAINT_NAME IN ('chk_qar_kind', 'chk_qar_requested_duration', 'chk_qar_approved_duration', 'chk_qar_scope_by_kind')
		`).Scan(&chkCount); err != nil {
			t.Fatalf("lookup CHECK constraints: %v", err)
		}
		if chkCount != 4 {
			t.Fatalf("query_access_requests CHECK constraint count = %d, want 4", chkCount)
		}

		guardAdminID := insertAuthzTestUser(t, guardDB, "v1170-guard-admin@example.com", "admin")
		guardReviewerID := insertAuthzTestUser(t, guardDB, "v1170-guard-reviewer@example.com", "admin")
		var resID uint64
		if err := guardDB.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&resID); err != nil {
			t.Fatalf("lookup seed resource: %v", err)
		}
		now := time.Now().UTC().Truncate(time.Millisecond)

		// Per-kind CHECK constraints MUST reject invalid reveal and legacy rows at the MySQL layer
		// (including mixed-version rolling upgrades where an older replica tries to approve with 1440m).
		for _, tc := range []struct {
			name string
			stmt string
			args []any
		}{
			{
				name: "disclosure_reveal empty database_name rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, schema_name, object_name, column_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('disclosure_reveal', ?, '', '', 'customers', 'email', ?, 'bad', 15, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
			{
				name: "disclosure_reveal empty object_name rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, schema_name, object_name, column_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('disclosure_reveal', ?, 'demo', '', '', 'email', ?, 'bad', 15, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
			{
				name: "disclosure_reveal empty column_name rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, schema_name, object_name, column_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('disclosure_reveal', ?, 'demo', '', 'customers', '', ?, 'bad', 15, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
			{
				name: "disclosure_reveal 1440m requested duration rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, schema_name, object_name, column_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('disclosure_reveal', ?, 'demo', '', 'customers', 'email', ?, 'bad', 1440, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
			{
				name: "legacy target_access 15m requested duration rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('target_access', ?, 'demo', ?, 'bad', 15, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
			{
				name: "legacy target_access non-empty object_name rejected",
				stmt: `INSERT INTO query_access_requests (kind, target_resource_id, database_name, object_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at) VALUES ('target_access', ?, 'demo', 'customers', ?, 'bad', 60, 'pending', ?, ?)`,
				args: []any{resID, guardAdminID, now, now},
			},
		} {
			if _, err := guardDB.Exec(tc.stmt, tc.args...); err == nil {
				t.Fatalf("CHECK constraint %s unexpectedly succeeded", tc.name)
			}
		}

		revealRes, err := guardDB.Exec(`
			INSERT INTO query_access_requests (
				kind, target_resource_id, database_name, schema_name, object_name, column_name,
				requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at
			) VALUES ('disclosure_reveal', ?, 'demo', '', 'customers', 'email', ?, 'guard test', 30, 'pending', ?, ?)
		`, resID, guardAdminID, now, now)
		if err != nil {
			t.Fatalf("seed disclosure_reveal row: %v", err)
		}
		revealID, _ := revealRes.LastInsertId()
		// Older replica attempting to approve a 30m disclosure_reveal with 1440m or 60m (> requested) MUST be rejected by MySQL CHECK!
		if _, err := guardDB.Exec(`UPDATE query_access_requests SET status = 'approved', reviewer_user_id = ?, approved_duration_minutes = 1440, approved_at = ?, expires_at = ? WHERE id = ?`, guardReviewerID, now, now.Add(24*time.Hour), revealID); err == nil {
			t.Fatal("CHECK constraint must reject approving disclosure_reveal with 1440m")
		}
		if _, err := guardDB.Exec(`UPDATE query_access_requests SET status = 'approved', reviewer_user_id = ?, approved_duration_minutes = 60, approved_at = ?, expires_at = ? WHERE id = ?`, guardReviewerID, now, now.Add(time.Hour), revealID); err == nil {
			t.Fatal("CHECK constraint must reject approving disclosure_reveal with approved_duration_minutes > requested_duration_minutes")
		}
		// Valid approval within requested ceiling (15 <= 30) succeeds.
		if _, err := guardDB.Exec(`UPDATE query_access_requests SET status = 'approved', reviewer_user_id = ?, approved_duration_minutes = 15, approved_at = ?, expires_at = ? WHERE id = ?`, guardReviewerID, now, now.Add(15*time.Minute), revealID); err != nil {
			t.Fatalf("valid disclosure_reveal approval within ceiling rejected: %v", err)
		}

		if err := goose.DownTo(guardDB, ".", 69); err == nil || !strings.Contains(err.Error(), "disclosure_reveal") {
			t.Fatalf("expected guard_v117_down refusal for disclosure_reveal row, got: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 70)
		if _, err := guardDB.Exec(`DELETE FROM query_access_requests WHERE kind = 'disclosure_reveal'`); err != nil {
			t.Fatalf("delete disclosure_reveal row: %v", err)
		}

		// A legacy target_access row (240m, empty column scope) enforces approval <= requested and allows clean downgrade 70 -> 69.
		legacyRes, err := guardDB.Exec(`
			INSERT INTO query_access_requests (
				kind, target_resource_id, database_name, requester_user_id, reason, requested_duration_minutes, status, created_at, updated_at
			) VALUES ('target_access', ?, 'demo', ?, 'legacy valid row', 240, 'pending', ?, ?)
		`, resID, guardAdminID, now, now)
		if err != nil {
			t.Fatalf("seed legacy target_access row: %v", err)
		}
		legacyID, _ := legacyRes.LastInsertId()
		if _, err := guardDB.Exec(`UPDATE query_access_requests SET status = 'approved', reviewer_user_id = ?, approved_duration_minutes = 1440, approved_at = ?, expires_at = ? WHERE id = ?`, guardReviewerID, now, now.Add(24*time.Hour), legacyID); err == nil {
			t.Fatal("CHECK constraint must reject approving legacy target_access above requested_duration_minutes")
		}
		if _, err := guardDB.Exec(`UPDATE query_access_requests SET status = 'approved', reviewer_user_id = ?, approved_duration_minutes = 60, approved_at = ?, expires_at = ? WHERE id = ?`, guardReviewerID, now, now.Add(time.Hour), legacyID); err != nil {
			t.Fatalf("valid legacy target_access approval rejected: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 69); err != nil {
			t.Fatalf("clean goose.DownTo(69) with legacy target_access row: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 69)
		if columnExists(t, guardDB, "query_access_requests", "column_name") || indexExists(t, guardDB, "query_access_requests", "idx_qar_reveal_active") {
			t.Fatal("v1.17.0 column/index must be dropped after DownTo(69)")
		}
		if err := goose.UpTo(guardDB, ".", 70); err != nil {
			t.Fatalf("goose.UpTo(70) re-up: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 70)
		if !columnExists(t, guardDB, "query_access_requests", "column_name") || !indexExists(t, guardDB, "query_access_requests", "idx_qar_reveal_active") {
			t.Fatal("v1.17.0 column/index must exist after re-UpTo(70)")
		}
	})

	// 2. Live MySQL 8 end-to-end reveal lifecycle (masked -> submit -> approve -> plaintext + audit ->
	//    other user still masked -> revoke -> re-masked -> second grant expires -> re-masked ->
	//    unconfigured column stays blocked & rejected).
	db := setupIsolatedV160DB(t, "ch_v1170_reveal_e2e")
	const demoDB = "ch_v1170_customers_demo"
	mustExec(t, db, "DROP DATABASE IF EXISTS `"+demoDB+"`")
	mustExec(t, db, "CREATE DATABASE `"+demoDB+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci")
	t.Cleanup(func() { _, _ = db.Exec("DROP DATABASE IF EXISTS `" + demoDB + "`") })

	mustExec(t, db, "CREATE TABLE `"+demoDB+"`.`customers` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `email` VARCHAR(128) NOT NULL, `ssn` VARCHAR(32) NOT NULL, `secret_note` VARCHAR(128) NOT NULL) ENGINE=InnoDB")
	mustExec(t, db, "INSERT INTO `"+demoDB+"`.`customers` (`id`, `email`, `ssn`, `secret_note`) VALUES (1, 'alice@example.com', '123-45-6789', 'top-secret')")

	dsnCfg, err := drivermysql.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse mysql dsn: %v", err)
	}
	hostParts := strings.Split(dsnCfg.Addr, ":")
	targetHost := hostParts[0]
	targetPort := 3306
	if len(hostParts) == 2 {
		_, _ = fmt.Sscanf(hostParts[1], "%d", &targetPort)
	}
	targetDSNCfg := *dsnCfg
	targetDSNCfg.DBName = demoDB
	targetDSN := targetDSNCfg.FormatDSN()
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_V1170_REVEAL_MYSQL", targetDSN)

	var devEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		t.Fatalf("lookup dev env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(db)
	createdTarget, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: "mysql",
		Name:            "v1170-reveal-mysql",
		DisplayName:     "V1170 Reveal MySQL",
		EnvironmentID:   devEnvID,
		OwnerID:         ownerID,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create target resource: %v", err)
	}
	targetID := createdTarget.ID
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), targetID, "mysql", "8.0.40", targetHost, targetPort, "primary"); err != nil {
		t.Fatalf("upsert mysql db profile: %v", err)
	}
	mustExec(t, db, `INSERT INTO query_target_credentials (resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy) VALUES (?, '', '', 'mysql', 'V1170_REVEAL_MYSQL', 1, 'all_environments')`, targetID)

	// Configure disclosure policies: id=raw, email=masked, ssn=masked, secret_note=ABSENT (blocked).
	discRepo := mysql.NewQueryDisclosureRepository(db)
	for _, pol := range []model.ResultDisclosurePolicyUpsertRequest{
		{TargetResourceID: targetID, DatabaseName: demoDB, SchemaName: "", ObjectName: "customers", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: targetID, DatabaseName: demoDB, SchemaName: "", ObjectName: "customers", ColumnName: "email", Mode: model.ResultDisclosureMaskedNoCopy},
		{TargetResourceID: targetID, DatabaseName: demoDB, SchemaName: "", ObjectName: "customers", ColumnName: "ssn", Mode: model.ResultDisclosureMaskedNoCopy},
	} {
		if _, err := discRepo.Insert(context.Background(), pol); err != nil {
			t.Fatalf("insert disclosure policy %s.%s: %v", pol.ObjectName, pol.ColumnName, err)
		}
	}

	clock := &controllableV1170Clock{now: time.Now().UTC().Truncate(time.Millisecond)}
	authSvc := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret)
	qtRepo := mysql.NewQueryTargetRepository(db)
	qeRepo := mysql.NewQueryExecutionRepository(db)
	qarRepo := mysql.NewQueryAccessRequestRepository(db)
	qarSvc := service.NewQueryAccessRequestService(qarRepo, qarRepo, clock).WithDisclosurePolicyReader(discRepo)
	inspector := service.NewMySQLSchemaInspector()
	discSvc := service.NewQueryDisclosureService(discRepo, discRepo, inspector, qtRepo).WithRevealGrants(qarRepo, clock)
	qeSvc := service.NewQueryExecutionService(
		qtRepo,
		qeRepo,
		service.NewEnvCredentialResolver(),
		service.NewMySQLQueryExecutor(service.QueryExecutorCaps{}),
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		clock,
		inspector,
		discSvc,
	).WithDisclosureRevealGrants(qarRepo)

	machineRepo := mysql.NewMachinePrincipalRepository(db)
	machineSvc := service.NewMachinePrincipalService(machineRepo).WithPersonalQueries()
	personalBudget := mysql.NewPersonalQueryBudget(db, 30, 1000)
	qeSvc.WithPersonalQueryBudget(personalBudget)

	router := api.NewRouter(api.Dependencies{
		AuthService:               authSvc,
		MachineCredentialService:  machineSvc,
		PersonalQueryBudget:       personalBudget,
		QueryTargetService:        service.NewQueryTargetService(qtRepo),
		QueryAccessRequestService: qarSvc,
		QueryExecutionService:     qeSvc,
		QueryExecutionAuth:        api.QueryExecutionAuthConfig{Clock: clock.Now},
	})

	adminID := insertAuthzTestUser(t, db, "v1170-admin@example.com", "admin")
	editorAID := insertAuthzTestUser(t, db, "v1170-editor-a@example.com", "editor")
	_ = insertAuthzTestUser(t, db, "v1170-editor-b@example.com", "editor")
	_ = adminID

	adminToken := mustLogin(t, router, "v1170-admin@example.com", "secret123")
	editorAToken := mustLogin(t, router, "v1170-editor-a@example.com", "secret123")
	editorBToken := mustLogin(t, router, "v1170-editor-b@example.com", "secret123")

	// Mint a personal machine token for editorA with query_access:request + governed-select.
	issuedPersonal, err := machineSvc.CreateOwn(context.Background(), service.AuthenticatedUser{
		ID:    editorAID,
		Email: "v1170-editor-a@example.com",
		Role:  "editor",
	}, model.PersonalMachinePrincipalCreateRequest{
		Name:   "v1170-editor-a-agent",
		Scopes: []model.MachineScope{model.MachineScopeQueryAccessRequest, model.MachineScopeGovernedSelect},
	})
	if err != nil {
		t.Fatalf("create personal token: %v", err)
	}
	personalToken := issuedPersonal.Secret

	execSQL := func(token, stmt string) (int, model.QueryExecuteResponse, string) {
		t.Helper()
		payload := fmt.Sprintf(`{"statement":%q,"capabilities":["cellTruncated"]}`, stmt)
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID), token, payload)
		var out model.QueryExecuteResponse
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode execute response: %v body=%s", err, rec.Body.String())
			}
		}
		return rec.Code, out, rec.Body.String()
	}

	// Step A: Before reveal, email and ssn are masked AND carry single-column provenance.
	code, resp, raw := execSQL(editorAToken, "SELECT id, email, ssn FROM customers")
	if code != http.StatusOK {
		t.Fatalf("initial execute = %d %s", code, raw)
	}
	if len(resp.Columns) != 3 || len(resp.Rows) != 1 {
		t.Fatalf("initial shape cols=%d rows=%d", len(resp.Columns), len(resp.Rows))
	}
	if resp.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || resp.Columns[1].CopyAllowed ||
		resp.Columns[1].SourceDatabase != demoDB || resp.Columns[1].SourceTable != "customers" || resp.Columns[1].SourceColumn != "email" || resp.Columns[1].RevealGrantID != 0 {
		t.Fatalf("initial email col unexpected: %+v", resp.Columns[1])
	}
	if resp.Rows[0][1] != "[MASKED]" || resp.Rows[0][2] != "[MASKED]" {
		t.Fatalf("initial rows should be masked: %+v", resp.Rows[0])
	}

	// Step B: Fail-closed request validation (unconfigured column, raw column, 1440m, personal machine token).
	for _, tc := range []struct {
		name     string
		token    string
		body     string
		wantCode int
	}{
		{
			name:     "unconfigured blocked column rejected",
			token:    editorAToken,
			body:     fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"secret_note","reason":"nope","requestedDurationMinutes":15}`, targetID, demoDB),
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "already raw column rejected",
			token:    editorAToken,
			body:     fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"id","reason":"nope","requestedDurationMinutes":15}`, targetID, demoDB),
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "1440m rejected",
			token:    editorAToken,
			body:     fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"email","reason":"too long","requestedDurationMinutes":1440}`, targetID, demoDB),
			wantCode: http.StatusBadRequest,
		},
		{
			name:     "personal machine token denied",
			token:    personalToken,
			body:     fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"email","reason":"machine","requestedDurationMinutes":15}`, targetID, demoDB),
			wantCode: http.StatusForbidden,
		},
	} {
		rec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", tc.token, tc.body)
		if rec.Code != tc.wantCode {
			t.Fatalf("%s: status = %d body=%s, want %d", tc.name, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}

	// Step C: Submit valid disclosure_reveal for customers.email (30m), verify duplicate pending 409, approve for 15m.
	submitBody := fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"email","reason":"Investigate delivery bounce #91","requestedDurationMinutes":30}`, targetID, demoDB)
	rec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, submitBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("submit reveal = %d %s", rec.Code, rec.Body.String())
	}
	var revealReq model.QueryAccessRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &revealReq); err != nil {
		t.Fatalf("decode reveal request: %v", err)
	}
	if revealReq.Kind != model.QueryAccessRequestKindDisclosureReveal || revealReq.ObjectName != "customers" || revealReq.ColumnName != "email" {
		t.Fatalf("unexpected created reveal request: %+v", revealReq)
	}

	// Duplicate active pending request -> 409 resource_conflict.
	dupRec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, submitBody)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate pending reveal = %d %s, want 409", dupRec.Code, dupRec.Body.String())
	}

	// Approve exceeding requested duration (60 > 30) -> 400 validation_failed.
	badApprove := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", revealReq.ID), adminToken, `{"approvedDurationMinutes":60}`)
	if badApprove.Code != http.StatusBadRequest {
		t.Fatalf("approve > requested = %d %s, want 400", badApprove.Code, badApprove.Body.String())
	}

	// Approve for 15m -> 200 OK.
	approveRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", revealReq.ID), adminToken, `{"approvedDurationMinutes":15,"decisionNote":"Approved 15m"}`)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("approve reveal = %d %s", approveRec.Code, approveRec.Body.String())
	}

	// Verify Expiry Radar surfaces the approved disclosure_reveal grant with grantKind = "disclosure_reveal".
	radarPage, err := mysql.NewExpiryRadarRepository(db).ListVisibleExpiryPage(
		context.Background(),
		service.AuthenticatedUser{ID: editorAID, Role: "editor"},
		model.ExpiryRadarListQuery{ItemKind: model.ExpiryItemKindQueryAccessGrant, HorizonDays: 30, Page: 1, PageSize: 20},
		clock.Now(),
	)
	if err != nil {
		t.Fatalf("ListVisibleExpiryPage for disclosure_reveal: %v", err)
	}
	foundRevealInRadar := false
	for _, item := range radarPage.Items {
		if item.ItemID == revealReq.ID && item.QueryGrant != nil && item.QueryGrant.GrantKind == string(model.QueryAccessRequestKindDisclosureReveal) {
			foundRevealInRadar = true
			break
		}
	}
	if !foundRevealInRadar {
		t.Fatalf("expected active disclosure_reveal grant #%d in expiry radar, got %+v", revealReq.ID, radarPage.Items)
	}

	// Verify personal token GET /query-access-requests stays strictly restricted to target_access
	// (never leaks disclosure_reveal rows and rejects explicit disallowed kinds with 403 machine_scope_denied).
	taSeed := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, fmt.Sprintf(`{"kind":"target_access","targetResourceId":%d,"databaseName":%q,"reason":"personal list check","requestedDurationMinutes":60}`, targetID, demoDB))
	if taSeed.Code != http.StatusCreated {
		t.Fatalf("seed target_access = %d %s", taSeed.Code, taSeed.Body.String())
	}
	for _, disallowedKind := range []string{"disclosure_reveal", "export_exception"} {
		badList := doBearer(t, router, http.MethodGet, "/query-access-requests?kind="+disallowedKind, personalToken)
		if badList.Code != http.StatusForbidden || !strings.Contains(badList.Body.String(), `"machine_scope_denied"`) {
			t.Fatalf("personal GET kind=%s = %d %s, want 403 machine_scope_denied", disallowedKind, badList.Code, badList.Body.String())
		}
	}
	personalListRec := doBearer(t, router, http.MethodGet, "/query-access-requests", personalToken)
	if personalListRec.Code != http.StatusOK {
		t.Fatalf("personal GET unfiltered = %d %s", personalListRec.Code, personalListRec.Body.String())
	}
	var personalList model.QueryAccessRequestListResponse
	if err := json.Unmarshal(personalListRec.Body.Bytes(), &personalList); err != nil {
		t.Fatal(err)
	}
	if len(personalList.Items) == 0 {
		t.Fatal("personal GET unfiltered returned 0 items, expected seeded target_access")
	}
	for _, item := range personalList.Items {
		if item.Kind != model.QueryAccessRequestKindTargetAccess {
			t.Fatalf("personal GET leaked non-target_access item: %+v", item)
		}
	}

	// Verify concurrent duplicate disclosure_reveal submissions serialize cleanly into 1x 201 + (N-1)x 409 (zero 500 deadlocks).
	t.Run("concurrent duplicate disclosure_reveal returns 201 and 409 without deadlock", func(t *testing.T) {
		const workers = 4
		ssnBody := fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"customers","columnName":"ssn","reason":"Concurrent race test","requestedDurationMinutes":15}`, targetID, demoDB)
		startCh := make(chan struct{})
		type outcome struct {
			code int
			body string
		}
		results := make(chan outcome, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startCh
				r := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, ssnBody)
				results <- outcome{code: r.Code, body: r.Body.String()}
			}()
		}
		close(startCh)
		wg.Wait()
		close(results)

		var createdCount, conflictCount int
		for out := range results {
			switch out.code {
			case http.StatusCreated:
				createdCount++
			case http.StatusConflict:
				if !strings.Contains(out.body, `"resource_conflict"`) {
					t.Fatalf("409 body missing resource_conflict: %s", out.body)
				}
				conflictCount++
			default:
				t.Fatalf("unexpected concurrent status %d body=%s (want only 201 or 409)", out.code, out.body)
			}
		}
		if createdCount != 1 || conflictCount != workers-1 {
			t.Fatalf("concurrent duplicate outcomes: created=%d conflict=%d, want 1 and %d", createdCount, conflictCount, workers-1)
		}

		var pendingRows int
		if err := db.QueryRow(`
			SELECT COUNT(*)
			FROM query_access_requests
			WHERE requester_user_id = ? AND target_resource_id = ? AND kind = 'disclosure_reveal'
			  AND status = 'pending' AND database_name = ? AND object_name = 'customers' AND column_name = 'ssn'
		`, editorAID, targetID, demoDB).Scan(&pendingRows); err != nil {
			t.Fatalf("count pending ssn reveals: %v", err)
		}
		if pendingRows != 1 {
			t.Fatalf("pending ssn reveal rows = %d, want 1", pendingRows)
		}
		var auditRows int
		if err := db.QueryRow(`
			SELECT COUNT(*)
			FROM audit_events
			WHERE actor_user_id = ? AND target_resource_id = ? AND event_type = 'query_access_request.submitted'
			  AND changes LIKE '%"ssn"%'
		`, editorAID, targetID).Scan(&auditRows); err != nil {
			t.Fatalf("count ssn reveal audit rows: %v", err)
		}
		if auditRows != 1 {
			t.Fatalf("ssn reveal submission audit rows = %d, want 1", auditRows)
		}
	})

	// Step D: editorA sees plaintext email + revealGrantId + audit event changes; ssn stays masked;
	//         editorB stays masked; unconfigured secret_note stays 403 blocked.
	code, resp, raw = execSQL(editorAToken, "SELECT id, email, ssn FROM customers")
	if code != http.StatusOK {
		t.Fatalf("revealed execute = %d %s", code, raw)
	}
	if resp.Columns[1].DisplayMode != model.ResultDisclosureRawCopyAllowed || !resp.Columns[1].CopyAllowed ||
		resp.Columns[1].RevealGrantID != revealReq.ID || resp.Columns[1].RevealGrantExpiresAt == nil {
		t.Fatalf("revealed email col metadata unexpected: %+v", resp.Columns[1])
	}
	if resp.Rows[0][1] != "alice@example.com" {
		t.Fatalf("expected plaintext email alice@example.com, got %v", resp.Rows[0][1])
	}
	if resp.Columns[2].DisplayMode != model.ResultDisclosureMaskedNoCopy || resp.Rows[0][2] != "[MASKED]" {
		t.Fatalf("ungranted ssn must remain masked: col=%+v val=%v", resp.Columns[2], resp.Rows[0][2])
	}

	// Verify audit_events recorded revealGrantIds on the query.executed audit row.
	var changesJSON sql.NullString
	if err := db.QueryRow(`
		SELECT changes FROM audit_events
		WHERE actor_user_id = ? AND target_resource_id = ? AND event_type = 'query.executed' AND result = 'success'
		ORDER BY id DESC LIMIT 1
	`, editorAID, targetID).Scan(&changesJSON); err != nil {
		t.Fatalf("lookup query.executed audit changes: %v", err)
	}
	if !changesJSON.Valid || !strings.Contains(changesJSON.String, `"revealGrantIds"`) || !strings.Contains(changesJSON.String, fmt.Sprintf("[%d]", revealReq.ID)) {
		t.Fatalf("query.executed audit changes missing revealGrantIds [%d]: %q", revealReq.ID, changesJSON.String)
	}

	// Other user (editorB) MUST still see [MASKED]!
	code, respB, rawB := execSQL(editorBToken, "SELECT id, email FROM customers")
	if code != http.StatusOK {
		t.Fatalf("editorB execute = %d %s", code, rawB)
	}
	if respB.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || respB.Columns[1].RevealGrantID != 0 || respB.Rows[0][1] != "[MASKED]" {
		t.Fatalf("editorB must not see editorA plaintext reveal: col=%+v val=%v", respB.Columns[1], respB.Rows[0][1])
	}

	// Unconfigured column stays strictly blocked even while editorA holds an active reveal grant!
	blockedCode, _, blockedBody := execSQL(editorAToken, "SELECT secret_note FROM customers")
	if blockedCode != http.StatusForbidden {
		t.Fatalf("unconfigured column status = %d body=%s, want 403", blockedCode, blockedBody)
	}

	// Step E: Admin revokes grant -> immediate re-mask on next query!
	revokeRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/revoke", revealReq.ID), adminToken, `{"decisionNote":"Done"}`)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("revoke reveal = %d %s", revokeRec.Code, revokeRec.Body.String())
	}
	code, respAfterRevoke, rawAfterRevoke := execSQL(editorAToken, "SELECT id, email FROM customers")
	if code != http.StatusOK {
		t.Fatalf("post-revoke execute = %d %s", code, rawAfterRevoke)
	}
	if respAfterRevoke.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || respAfterRevoke.Columns[1].RevealGrantID != 0 || respAfterRevoke.Rows[0][1] != "[MASKED]" {
		t.Fatalf("post-revoke must immediately re-mask: col=%+v val=%v", respAfterRevoke.Columns[1], respAfterRevoke.Rows[0][1])
	}

	// Step F: Second grant approved for 15m -> plaintext at +14m -> expires at +15m -> immediate re-mask!
	rec2 := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, submitBody)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("second submit = %d %s", rec2.Code, rec2.Body.String())
	}
	var revealReq2 model.QueryAccessRequest
	if err := json.Unmarshal(rec2.Body.Bytes(), &revealReq2); err != nil {
		t.Fatal(err)
	}
	if r := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", revealReq2.ID), adminToken, `{"approvedDurationMinutes":15}`); r.Code != http.StatusOK {
		t.Fatalf("second approve = %d %s", r.Code, r.Body.String())
	}

	// Advance 14 minutes: still active -> plaintext!
	clock.Advance(14 * time.Minute)
	code, respMid, rawMid := execSQL(editorAToken, "SELECT id, email FROM customers")
	if code != http.StatusOK || respMid.Rows[0][1] != "alice@example.com" || respMid.Columns[1].RevealGrantID != revealReq2.ID {
		t.Fatalf("at +14m expected active plaintext reveal: code=%d raw=%s", code, rawMid)
	}

	// Advance 1 more minute (now == expires_at): immediately re-masked!
	clock.Advance(1 * time.Minute)
	code, respExpired, rawExpired := execSQL(editorAToken, "SELECT id, email FROM customers")
	if code != http.StatusOK {
		t.Fatalf("post-expiry execute = %d %s", code, rawExpired)
	}
	if respExpired.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || respExpired.Columns[1].RevealGrantID != 0 || respExpired.Rows[0][1] != "[MASKED]" {
		t.Fatalf("at exact expiry (now == expires_at) must immediately re-mask: col=%+v val=%v", respExpired.Columns[1], respExpired.Rows[0][1])
	}
}

func TestV1170DisclosureRevealPostgreSQL(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1170_reveal_pg_e2e")
	fix := newPGDiscFixture(t)

	var devEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		t.Fatalf("lookup dev env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	resRepo := mysql.NewResourceRepository(db)
	createdTarget, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: "postgresql",
		Name:            "v1170-reveal-pg16",
		DisplayName:     "V1170 Reveal PG16",
		EnvironmentID:   devEnvID,
		OwnerID:         ownerID,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create PG target resource: %v", err)
	}
	targetID := createdTarget.ID
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), targetID, "postgresql", "16", fix.host, fix.port, "primary"); err != nil {
		t.Fatalf("upsert PG db profile: %v", err)
	}
	mustExec(t, db, `INSERT INTO query_target_credentials (resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy) VALUES (?, ?, 'app', 'postgresql', 'V1170_REVEAL_PG16', 1, 'all_environments')`, targetID, fix.db)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_V1170_REVEAL_PG16", pgKeywordDSN(fix.host, fix.port, fix.db, pgDiscRole, pgStmtPassword, 5))

	discRepo := mysql.NewQueryDisclosureRepository(db)
	for _, pol := range []model.ResultDisclosurePolicyUpsertRequest{
		{TargetResourceID: targetID, DatabaseName: fix.db, SchemaName: "app", ObjectName: "orders", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: targetID, DatabaseName: fix.db, SchemaName: "app", ObjectName: "orders", ColumnName: "qty", Mode: model.ResultDisclosureMaskedNoCopy},
		{TargetResourceID: targetID, DatabaseName: fix.db, SchemaName: "app", ObjectName: "orders", ColumnName: "note", Mode: model.ResultDisclosureMaskedNoCopy},
	} {
		if _, err := discRepo.Insert(context.Background(), pol); err != nil {
			t.Fatalf("insert PG policy %s.%s: %v", pol.ObjectName, pol.ColumnName, err)
		}
	}

	clock := &controllableV1170Clock{now: time.Now().UTC().Truncate(time.Millisecond)}
	authSvc := service.NewAuthService(mysql.NewUserRepository(db), authzIntegrationSecret)
	qtRepo := mysql.NewQueryTargetRepository(db)
	qeRepo := mysql.NewQueryExecutionRepository(db)
	qarRepo := mysql.NewQueryAccessRequestRepository(db)
	qarSvc := service.NewQueryAccessRequestService(qarRepo, qarRepo, clock).WithDisclosurePolicyReader(discRepo)
	inspector := service.NewMySQLSchemaInspector()
	discSvc := service.NewQueryDisclosureService(discRepo, discRepo, inspector, qtRepo).WithRevealGrants(qarRepo, clock)
	qeSvc := service.NewQueryExecutionService(
		qtRepo,
		qeRepo,
		service.NewEnvCredentialResolver(),
		service.NewMySQLQueryExecutor(service.QueryExecutorCaps{}),
		service.NewQueryGuard(service.QueryGuardConfig{DefaultMaxRows: 100, HardMaxRows: 500}),
		clock,
		inspector,
		discSvc,
	).WithPGClaimOrchestration(discRepo).
		WithDisclosureRevealGrants(qarRepo).
		WithPGHTTPEntries()

	router := api.NewRouter(api.Dependencies{
		AuthService:               authSvc,
		QueryTargetService:        service.NewQueryTargetService(qtRepo),
		QueryAccessRequestService: qarSvc,
		QueryExecutionService:     qeSvc,
		QueryExecutionAuth:        api.QueryExecutionAuthConfig{Clock: clock.Now},
	})

	_ = insertAuthzTestUser(t, db, "v1170-pg-admin@example.com", "admin")
	editorAID := insertAuthzTestUser(t, db, "v1170-pg-editor-a@example.com", "editor")
	_ = insertAuthzTestUser(t, db, "v1170-pg-editor-b@example.com", "editor")

	adminToken := mustLogin(t, router, "v1170-pg-admin@example.com", "secret123")
	editorAToken := mustLogin(t, router, "v1170-pg-editor-a@example.com", "secret123")
	editorBToken := mustLogin(t, router, "v1170-pg-editor-b@example.com", "secret123")

	execPG := func(token, key, stmt string) (int, model.QueryExecuteResponse, string) {
		t.Helper()
		payload := fmt.Sprintf(`{"database":%q,"schema":"app","statement":%q,"clientExecutionId":%q,"capabilities":["cellTruncated"]}`, fix.db, stmt, key)
		rec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID), token, payload)
		var out model.QueryExecuteResponse
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode PG execute response: %v body=%s", err, rec.Body.String())
			}
		}
		return rec.Code, out, rec.Body.String()
	}

	// 1. Before reveal: qty & note are masked and carry sourceSchema="app", sourceTable="orders", sourceColumn="...".
	code, resp, raw := execPG(editorAToken, "v1170-pg-1", "SELECT id, qty, note FROM orders ORDER BY id")
	if code != http.StatusOK {
		t.Fatalf("PG initial execute = %d %s", code, raw)
	}
	if len(resp.Columns) != 3 || resp.Columns[2].DisplayMode != model.ResultDisclosureMaskedNoCopy ||
		resp.Columns[2].SourceDatabase != fix.db || resp.Columns[2].SourceSchema != "app" || resp.Columns[2].SourceTable != "orders" || resp.Columns[2].SourceColumn != "note" {
		t.Fatalf("PG initial note col unexpected: %+v", resp.Columns)
	}
	if resp.Rows[0][2] != "[MASKED]" {
		t.Fatalf("PG initial note row = %v, want [MASKED]", resp.Rows[0][2])
	}

	// 2. Submit disclosure_reveal omitting schemaName -> normalizes to connection default_schema "app"; approve 15m.
	submitBody := fmt.Sprintf(`{"kind":"disclosure_reveal","targetResourceId":%d,"databaseName":%q,"objectName":"orders","columnName":"note","reason":"Inspect order note","requestedDurationMinutes":15}`, targetID, fix.db)
	rec := doBearerWithBody(t, router, http.MethodPost, "/query-access-requests", editorAToken, submitBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("PG submit reveal = %d %s", rec.Code, rec.Body.String())
	}
	var revealReq model.QueryAccessRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &revealReq); err != nil {
		t.Fatal(err)
	}
	if revealReq.SchemaName != "app" {
		t.Fatalf("PG reveal normalized schemaName = %q, want app", revealReq.SchemaName)
	}
	if r := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/approve", revealReq.ID), adminToken, `{}`); r.Code != http.StatusOK {
		t.Fatalf("PG approve reveal = %d %s", r.Code, r.Body.String())
	}

	// 3. editorA sees plaintext note + revealGrantId + audit_events revealGrantIds; qty stays masked; editorB stays masked.
	code, resp2, raw2 := execPG(editorAToken, "v1170-pg-2", "SELECT id, qty, note FROM orders ORDER BY id")
	if code != http.StatusOK {
		t.Fatalf("PG revealed execute = %d %s", code, raw2)
	}
	if resp2.Columns[2].DisplayMode != model.ResultDisclosureRawCopyAllowed || !resp2.Columns[2].CopyAllowed ||
		resp2.Columns[2].RevealGrantID != revealReq.ID || resp2.Columns[2].RevealGrantExpiresAt == nil ||
		resp2.Rows[0][2] != "n1" {
		t.Fatalf("PG revealed note unexpected: col=%+v val=%v", resp2.Columns[2], resp2.Rows[0][2])
	}
	if resp2.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || resp2.Rows[0][1] != "[MASKED]" {
		t.Fatalf("PG ungranted qty must remain masked: col=%+v val=%v", resp2.Columns[1], resp2.Rows[0][1])
	}

	var changesJSON sql.NullString
	if err := db.QueryRow(`
		SELECT changes FROM audit_events
		WHERE actor_user_id = ? AND target_resource_id = ? AND event_type = 'query.executed' AND result = 'success'
		ORDER BY id DESC LIMIT 1
	`, editorAID, targetID).Scan(&changesJSON); err != nil {
		t.Fatalf("lookup PG query.executed audit changes: %v", err)
	}
	if !changesJSON.Valid || !strings.Contains(changesJSON.String, `"revealGrantIds"`) || !strings.Contains(changesJSON.String, fmt.Sprintf("[%d]", revealReq.ID)) {
		t.Fatalf("PG query.executed audit changes missing revealGrantIds [%d]: %q", revealReq.ID, changesJSON.String)
	}

	code, respB, rawB := execPG(editorBToken, "v1170-pg-3", "SELECT id, note FROM orders ORDER BY id")
	if code != http.StatusOK || respB.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || respB.Rows[0][1] != "[MASKED]" {
		t.Fatalf("PG editorB must stay masked: code=%d raw=%s", code, rawB)
	}

	// 4. Revoke -> immediate re-mask!
	if r := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-access-requests/%d/revoke", revealReq.ID), adminToken, `{}`); r.Code != http.StatusOK {
		t.Fatalf("PG revoke = %d %s", r.Code, r.Body.String())
	}
	code, respRevoked, rawRevoked := execPG(editorAToken, "v1170-pg-4", "SELECT id, note FROM orders ORDER BY id")
	if code != http.StatusOK || respRevoked.Columns[1].DisplayMode != model.ResultDisclosureMaskedNoCopy || respRevoked.Columns[1].RevealGrantID != 0 || respRevoked.Rows[0][1] != "[MASKED]" {
		t.Fatalf("PG post-revoke must immediately re-mask: code=%d raw=%s", code, rawRevoked)
	}
}
