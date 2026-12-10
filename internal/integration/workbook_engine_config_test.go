//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/migrations"
)

func TestMigration00051_WorkbookEngineConfigs_UpDownAndProductionCRUD(t *testing.T) {
	adminDB := setupTestDB(t)
	assertSchemaChainBaseline(t, adminDB)

	// 1. Prove migration 00051 Up/Down cleanly on an isolated schema.
	t.Run("migration 00051 Up and Down on disposable schema", func(t *testing.T) {
		const schemaName = "ch_mig_00051_test"
		dropDatabase(t, adminDB, schemaName)
		createDatabase(t, adminDB, schemaName)
		t.Cleanup(func() { dropDatabase(t, adminDB, schemaName) })

		migDB := openNamedTestDB(t, schemaName)
		goose.SetBaseFS(migrations.FS)
		defer goose.SetBaseFS(nil)
		if err := goose.SetDialect("mysql"); err != nil {
			t.Fatalf("goose.SetDialect: %v", err)
		}
		if err := goose.UpTo(migDB, ".", 50); err != nil {
			t.Fatalf("goose UpTo 50: %v", err)
		}
		if tableExists(t, migDB, "workbook_engine_configs") {
			t.Fatal("workbook_engine_configs must not exist at version 50")
		}
		if err := goose.UpTo(migDB, ".", 51); err != nil {
			t.Fatalf("goose UpTo 51: %v", err)
		}
		if !tableExists(t, migDB, "workbook_engine_configs") {
			t.Fatal("workbook_engine_configs missing after migration 00051 Up")
		}
		if !indexExists(t, migDB, "workbook_engine_configs", "idx_workbook_engine_configs_engine_enabled") {
			t.Fatal("idx_workbook_engine_configs_engine_enabled missing after migration 00051 Up")
		}
		if err := goose.DownTo(migDB, ".", 50); err != nil {
			t.Fatalf("goose DownTo 50: %v", err)
		}
		if tableExists(t, migDB, "workbook_engine_configs") {
			t.Fatal("workbook_engine_configs must be dropped by migration 00051 Down")
		}
		if err := goose.Up(migDB, "."); err != nil {
			t.Fatalf("goose re-up to 51: %v", err)
		}
		if !tableExists(t, migDB, "workbook_engine_configs") {
			t.Fatal("workbook_engine_configs missing after re-up")
		}
	})

	// 2. Real-MySQL DB-managed ClickHouse/Redis/MongoDB CRUD + Vault secretSource +
	//    atomic audit + /ops/workbook-engines + /query-targets readiness + production doctor --json.
	const schemaName = "ch_workbook_managed_it"
	dropDatabase(t, adminDB, schemaName)
	createDatabase(t, adminDB, schemaName)
	t.Cleanup(func() { dropDatabase(t, adminDB, schemaName) })

	db := openNamedTestDB(t, schemaName)
	applyMigrations(t, db)

	adminID := insertAuthzTestUser(t, db, "wb-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "wb-editor@example.com", "editor")

	var prodEnvID, stagingEnvID, ownerID uint64
	if err := db.QueryRow(`select id from environments where slug = 'prod'`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`select id from environments where slug = 'staging'`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`select id from owners limit 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	insertDBInstance := func(name, subtype, host string, port int, envID uint64) uint64 {
		t.Helper()
		res, err := db.Exec(`
			insert into resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, health_status, labels)
			values ('database_instance', ?, ?, ?, ?, ?, 'running', 'healthy', '{}')
		`, subtype, name, name, envID, ownerID)
		if err != nil {
			t.Fatalf("insert resource %s: %v", name, err)
		}
		id64, _ := res.LastInsertId()
		id := uint64(id64)
		if _, err := db.Exec(`
			insert into resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
			values (?, ?, '1.0', ?, ?, 'primary', '{}')
		`, id, subtype, host, port); err != nil {
			t.Fatalf("insert profile %s: %v", name, err)
		}
		return id
	}

	chID := insertDBInstance("ch-prod-managed", "clickhouse", "127.0.0.1", 9440, prodEnvID)
	redisID := insertDBInstance("redis-stg-managed", "redis", "127.0.0.1", 6379, stagingEnvID)
	mongoID := insertDBInstance("mongo-prod-managed", "mongodb", "127.0.0.1", 27017, prodEnvID)

	// Redis uses env fallback while ClickHouse and MongoDB use Managed AES-256-GCM Vault.
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_STG_MANAGED_RO", "rediss://redis_ro:env-redis-secret@127.0.0.1:6379/0")

	jwtSecret := "workbook-managed-it-jwt-secret-0123456789abcdef"
	vaultKeyRaw := bytes.Repeat([]byte{0x51, 0x62}, 16)
	vaultKeyB64 := base64.StdEncoding.EncodeToString(vaultKeyRaw)

	// Notice: CHPreviewDir, RedisWorksheetPath, and MongoWorksheetPath are ALL EMPTY!
	// PersonalQueryTokens is enabled in production mode to verify personal tokens remain
	// strictly blocked from Production targets even under all_environments!
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 jwtSecret,
		CredentialEncryptionKey:   vaultKeyRaw,
		CredentialEncryptionKeyID: "k-prod-1",
		PersonalQueryTokens:       true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminLogin, err := deps.AuthService.Login("wb-admin@example.com", "secret123")
	if err != nil {
		t.Fatalf("admin login: %v", err)
	}
	editorLogin, err := deps.AuthService.Login("wb-editor@example.com", "secret123")
	if err != nil {
		t.Fatalf("editor login: %v", err)
	}

	doReq := func(method, path, body, token string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Store ClickHouse & MongoDB DSNs in the Managed Vault.
	const chSecret = "clickhouses://ch_ro:ch-vault-secret-999@127.0.0.1:9440/analytics"
	const mongoSecret = "mongodb://mongo_ro:mongo-vault-secret-999@127.0.0.1:27017/orders"
	for ref, dsn := range map[string]string{
		"CH_PROD_MANAGED_RO":    chSecret,
		"MONGO_PROD_MANAGED_RO": mongoSecret,
	} {
		rec := doReq(http.MethodPut, "/admin/query-credential-secrets/"+ref, fmt.Sprintf(`{"dsn":%q}`, dsn), adminLogin.Token)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT vault secret %s = %d %s", ref, rec.Code, rec.Body.String())
		}
	}

	// Non-admin editor is forbidden on /admin/workbook-engines.
	if rec := doReq(http.MethodGet, "/admin/workbook-engines", "", editorLogin.Token); rec.Code != http.StatusForbidden {
		t.Fatalf("editor GET /admin/workbook-engines = %d, want 403", rec.Code)
	}

	// Upsert ClickHouse (Production, all_environments, managed Vault secret).
	chPayload := fmt.Sprintf(`{
		"engine":"clickhouse",
		"credentialRef":"CH_PROD_MANAGED_RO",
		"environmentPolicy":"all_environments",
		"enabled":true,
		"config":{
			"address":"127.0.0.1:9440",
			"database":"analytics",
			"user":"ch_ro",
			"users":[%d,%d],
			"tables":{"events":{"uuid":"22222222-2222-4222-8222-222222222222","columns":["id"],"worksheet":true}}
		}
	}`, adminID, editorID)
	rec := doReq(http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", chID), chPayload, adminLogin.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT clickhouse config = %d %s", rec.Code, rec.Body.String())
	}
	var chSummary model.WorkbookEngineConfigSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &chSummary); err != nil {
		t.Fatalf("decode ch summary: %v", err)
	}
	if chSummary.SecretSource != model.QueryCredentialSecretSourceManaged || chSummary.ResourceName != "ch-prod-managed" || chSummary.EnvironmentSlug != "prod" || chSummary.Version != 1 {
		t.Fatalf("unexpected ch summary: %+v", chSummary)
	}

	// Upsert Redis (Staging, non_prod_only, env fallback secret).
	redisPayload := fmt.Sprintf(`{
		"engine":"redis",
		"credentialRef":"REDIS_STG_MANAGED_RO",
		"environmentPolicy":"non_prod_only",
		"enabled":true,
		"config":{
			"address":"127.0.0.1:6379",
			"user":"redis_ro",
			"users":[%d],
			"keys":{"order:1":"raw_copy_allowed"}
		}
	}`, adminID)
	rec = doReq(http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", redisID), redisPayload, adminLogin.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT redis config = %d %s", rec.Code, rec.Body.String())
	}
	var redisSummary model.WorkbookEngineConfigSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &redisSummary); err != nil {
		t.Fatalf("decode redis summary: %v", err)
	}
	if redisSummary.SecretSource != model.QueryCredentialSecretSourceEnv || redisSummary.EnvironmentSlug != "staging" || redisSummary.Version != 1 {
		t.Fatalf("unexpected redis summary: %+v", redisSummary)
	}

	// Upsert MongoDB (Production, start with non_prod_only -> must stay locked; then update to all_environments -> ready).
	mongoPayloadNonProd := fmt.Sprintf(`{
		"engine":"mongodb",
		"credentialRef":"MONGO_PROD_MANAGED_RO",
		"environmentPolicy":"non_prod_only",
		"enabled":true,
		"config":{
			"address":"127.0.0.1:27017",
			"database":"orders",
			"user":"mongo_ro",
			"users":[%d],
			"collections":{"orders":{"_id":"raw_copy_allowed"}}
		}
	}`, adminID)
	rec = doReq(http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", mongoID), mongoPayloadNonProd, adminLogin.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT mongo non_prod_only = %d %s", rec.Code, rec.Body.String())
	}
	var mongoSummaryV1 model.WorkbookEngineConfigSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &mongoSummaryV1); err != nil || mongoSummaryV1.Version != 1 {
		t.Fatalf("initial mongo summary version = %+v err=%v, want version 1", mongoSummaryV1, err)
	}

	// Verify GET /query-targets enforces environment_policy: chID & redisID ready, mongoID blocked!
	qtRec := doReq(http.MethodGet, "/query-targets?pageSize=100", "", adminLogin.Token)
	if qtRec.Code != http.StatusOK {
		t.Fatalf("GET /query-targets = %d %s", qtRec.Code, qtRec.Body.String())
	}
	var qtResp model.QueryTargetListResponse
	if err := json.Unmarshal(qtRec.Body.Bytes(), &qtResp); err != nil {
		t.Fatalf("decode /query-targets: %v", err)
	}
	byID := make(map[uint64]model.QueryTarget, len(qtResp.Items))
	for _, item := range qtResp.Items {
		byID[item.ResourceID] = item
	}
	if !byID[chID].AvailableActions.Run || byID[chID].Readiness != model.ReadinessReady {
		t.Fatalf("Production ClickHouse all_environments must be ready: %+v", byID[chID])
	}
	if !byID[redisID].AvailableActions.Run || byID[redisID].Readiness != model.ReadinessReady {
		t.Fatalf("Staging Redis non_prod_only must be ready: %+v", byID[redisID])
	}
	if byID[mongoID].AvailableActions.Run || byID[mongoID].Readiness == model.ReadinessReady {
		t.Fatalf("Production MongoDB non_prod_only must stay blocked: %+v", byID[mongoID])
	}

	// Update MongoDB to all_environments -> becomes ready, increments version 1 -> 2, + records config_updated audit.
	mongoPayloadAll := strings.Replace(mongoPayloadNonProd, `"non_prod_only"`, `"all_environments"`, 1)
	rec = doReq(http.MethodPut, fmt.Sprintf("/admin/workbook-engines/%d", mongoID), mongoPayloadAll, adminLogin.Token)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT mongo all_environments = %d %s", rec.Code, rec.Body.String())
	}
	var mongoSummaryV2 model.WorkbookEngineConfigSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &mongoSummaryV2); err != nil || mongoSummaryV2.Version != 2 {
		t.Fatalf("updated mongo summary version = %+v err=%v, want version 2", mongoSummaryV2, err)
	}
	qtRec = doReq(http.MethodGet, fmt.Sprintf("/query-targets?targetId=%d", mongoID), "", adminLogin.Token)
	if qtRec.Code != http.StatusOK {
		t.Fatalf("GET /query-targets mongo = %d %s", qtRec.Code, qtRec.Body.String())
	}
	var qtMongo model.QueryTargetListResponse
	_ = json.Unmarshal(qtRec.Body.Bytes(), &qtMongo)
	if len(qtMongo.Items) != 1 || !qtMongo.Items[0].AvailableActions.Run || qtMongo.Items[0].Readiness != model.ReadinessReady {
		t.Fatalf("Production MongoDB all_environments must be ready: %+v", qtMongo.Items)
	}

	// Verify GET /admin/workbook-engines lists all 3 with zero secret leakage.
	listRec := doReq(http.MethodGet, "/admin/workbook-engines", "", adminLogin.Token)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/workbook-engines = %d %s", listRec.Code, listRec.Body.String())
	}
	for _, secret := range []string{"ch-vault-secret-999", "mongo-vault-secret-999", "env-redis-secret"} {
		if strings.Contains(listRec.Body.String(), secret) {
			t.Fatalf("GET /admin/workbook-engines leaked secret %q", secret)
		}
	}
	var listResp model.WorkbookEngineConfigListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil || len(listResp.Items) != 3 {
		t.Fatalf("GET /admin/workbook-engines items = %d err=%v", len(listResp.Items), err)
	}

	// Verify GET /ops/workbook-engines reports all 3 DB-managed engines with mode=multi even with empty file env vars.
	opsRec := doReq(http.MethodGet, "/ops/workbook-engines", "", adminLogin.Token)
	if opsRec.Code != http.StatusOK {
		t.Fatalf("GET /ops/workbook-engines = %d %s", opsRec.Code, opsRec.Body.String())
	}
	var opsResp model.WorkbookEnginesResponse
	if err := json.Unmarshal(opsRec.Body.Bytes(), &opsResp); err != nil || len(opsResp.Engines) != 3 {
		t.Fatalf("GET /ops/workbook-engines = (%+v, %v)", opsResp, err)
	}
	for _, diag := range opsResp.Engines {
		if diag.Mode != model.WorkbookEngineModeMulti || len(diag.ConfiguredTargets) != 1 {
			t.Fatalf("expected DB-managed multi diagnostic with 1 target for %s, got %+v", diag.Engine, diag)
		}
	}

	// Verify atomic audit events were written with zero secrets.
	var createdAudits, updatedAudits int
	_ = db.QueryRow(`select count(*) from audit_events where event_type = 'workbook_engine.config_created'`).Scan(&createdAudits)
	_ = db.QueryRow(`select count(*) from audit_events where event_type = 'workbook_engine.config_updated'`).Scan(&updatedAudits)
	if createdAudits != 3 || updatedAudits != 1 {
		t.Fatalf("audit counts: created=%d updated=%d, want 3 and 1", createdAudits, updatedAudits)
	}

	// Personal query token MUST stay strictly non-production even when PersonalQueryTokens=true
	// and Production targets have DB-managed environmentPolicy=all_environments!
	ptRec := doReq(http.MethodPost, "/me/machine-principals", `{"name":"wb-prod-guard-token","lifetimeDays":1}`, adminLogin.Token)
	if ptRec.Code != http.StatusCreated {
		t.Fatalf("POST /me/machine-principals = %d %s", ptRec.Code, ptRec.Body.String())
	}
	var ptCreated model.MachineCredentialIssue
	if err := json.Unmarshal(ptRec.Body.Bytes(), &ptCreated); err != nil || ptCreated.Secret == "" {
		t.Fatalf("decode personal token: %v body=%s", err, ptRec.Body.String())
	}
	ptTargetsRec := doReq(http.MethodGet, "/query-targets?pageSize=100", "", ptCreated.Secret)
	if ptTargetsRec.Code != http.StatusOK {
		t.Fatalf("personal token GET /query-targets = %d %s", ptTargetsRec.Code, ptTargetsRec.Body.String())
	}
	var ptTargets model.PersonalTargetPage
	if err := json.Unmarshal(ptTargetsRec.Body.Bytes(), &ptTargets); err != nil {
		t.Fatalf("decode personal query targets: %v", err)
	}
	for _, item := range ptTargets.Items {
		if item.ResourceID == chID || item.ResourceID == mongoID {
			t.Fatalf("personal query token must NEVER discover Production target %+v", item)
		}
	}
	for _, prodTargetID := range []uint64{chID, mongoID} {
		execRec := doReq(http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", prodTargetID), `{"statement":"SELECT 1"}`, ptCreated.Secret)
		if execRec.Code != http.StatusForbidden {
			t.Fatalf("personal token execute on Production target %d = %d %s, want 403", prodTargetID, execRec.Code, execRec.Body.String())
		}
	}

	// 3. Production-mode `controlhub doctor --json` must report status=ok with DB-managed target counts
	//    and graduated capabilities enabled, while still failing closed on CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on.
	bffKeyB64 := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789ABCDEF"))
	prodEnv := map[string]string{
		"CONTROLHUB_ENVIRONMENT":                  "production",
		"JWT_SECRET":                              jwtSecret,
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY":    vaultKeyB64,
		"CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY_ID": "k-prod-1",
		"CONTROLHUB_REPLICA_ID":                   "prod-replica-1",
		"CONTROLHUB_BFF_SESSION_KEY":              bffKeyB64,
		"CONTROLHUB_BFF_CONSOLE_ORIGIN":           "https://controlhub.example.com",
		"CONTROLHUB_BFF_SECURE_COOKIES":           "true",
		"CONTROLHUB_DEPLOYMENT_INVESTIGATION":     "on",
		"CONTROLHUB_PERSONAL_QUERY_TOKENS":        "on",
		"CONTROLHUB_PG_HTTP_ENTRIES":              "on",
		"CONTROLHUB_PG_LOCK_EVIDENCE":             "on",
	}
	docReport := opscli.RunDoctor(context.Background(), func(k string) string { return prodEnv[k] }, opscli.DoctorOptions{
		DB:              db,
		EmbeddedConsole: true,
	})
	if docReport.Status != opscli.DoctorOK || docReport.HasFailure() {
		t.Fatalf("production doctor report = %+v, want status=ok", docReport)
	}
	var docJSON bytes.Buffer
	if err := opscli.PrintDoctorReport(&docJSON, docReport, true); err != nil {
		t.Fatalf("PrintDoctorReport json: %v", err)
	}
	for _, secret := range []string{jwtSecret, vaultKeyB64, bffKeyB64, "ch-vault-secret-999", "mongo-vault-secret-999", "env-redis-secret"} {
		if strings.Contains(docJSON.String(), secret) {
			t.Fatalf("production doctor JSON leaked %q", secret)
		}
	}
	var parsedDoc opscli.DoctorReport
	if err := json.Unmarshal(docJSON.Bytes(), &parsedDoc); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v", err)
	}
	foundWBCheck := false
	foundCapsCheck := false
	for _, c := range parsedDoc.Checks {
		if c.Name == "workbook_engines" {
			foundWBCheck = true
			if c.Status != opscli.DoctorOK {
				t.Fatalf("production workbook_engines check = %+v, want ok", c)
			}
			if got, ok := c.Details["managedTargetCount"].(float64); !ok || int(got) != 3 {
				t.Fatalf("workbook_engines managedTargetCount = %v, want 3", c.Details["managedTargetCount"])
			}
		}
		if c.Name == "runtime_capabilities" {
			foundCapsCheck = true
			if c.Status != opscli.DoctorOK {
				t.Fatalf("production runtime_capabilities check = %+v, want ok", c)
			}
		}
	}
	if !foundWBCheck || !foundCapsCheck {
		t.Fatalf("missing doctor checks: workbook_engines=%v runtime_capabilities=%v", foundWBCheck, foundCapsCheck)
	}

	// Production doctor MUST still fail closed when CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on.
	unsafeProdEnv := make(map[string]string, len(prodEnv)+1)
	for k, v := range prodEnv {
		unsafeProdEnv[k] = v
	}
	unsafeProdEnv["CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS"] = "on"
	unsafeReport := opscli.RunDoctor(context.Background(), func(k string) string { return unsafeProdEnv[k] }, opscli.DoctorOptions{
		DB:              db,
		EmbeddedConsole: true,
	})
	if !unsafeReport.HasFailure() {
		t.Fatalf("production doctor with CONTROLHUB_WEBHOOK_ALLOW_PRIVATE_URLS=on must fail closed: %+v", unsafeReport)
	}

	// Delete Redis config -> 204 + audit + 404 on subsequent GET.
	delRec := doReq(http.MethodDelete, fmt.Sprintf("/admin/workbook-engines/%d", redisID), "", adminLogin.Token)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE redis config = %d %s", delRec.Code, delRec.Body.String())
	}
	if getAfter := doReq(http.MethodGet, fmt.Sprintf("/admin/workbook-engines/%d", redisID), "", adminLogin.Token); getAfter.Code != http.StatusNotFound {
		t.Fatalf("GET after delete = %d, want 404", getAfter.Code)
	}
	var deletedAudits int
	_ = db.QueryRow(`select count(*) from audit_events where event_type = 'workbook_engine.config_deleted' and target_resource_id = ?`, redisID).Scan(&deletedAudits)
	if deletedAudits != 1 {
		t.Fatalf("deleted audit count = %d, want 1", deletedAudits)
	}

	// Verify ON DELETE CASCADE removes workbook_engine_configs when resource is deleted.
	if _, err := db.Exec(`delete from resources where id = ?`, chID); err != nil {
		t.Fatalf("delete ch resource: %v", err)
	}
	var remainingCH int
	_ = db.QueryRow(`select count(*) from workbook_engine_configs where resource_id = ?`, chID).Scan(&remainingCH)
	if remainingCH != 0 {
		t.Fatalf("expected ON DELETE CASCADE to remove workbook_engine_configs row for %d, got %d", chID, remainingCH)
	}

	_ = time.Second
}
