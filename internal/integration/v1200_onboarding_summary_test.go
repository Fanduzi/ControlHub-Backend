//go:build integration

package integration

import (
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func TestV1200OnboardingSummary(t *testing.T) {
	adminDB := setupTestDB(t)
	assertSchemaChainBaseline(t, adminDB)

	const schemaName = "ch_v1200_onboarding_it"
	dropDatabase(t, adminDB, schemaName)
	createDatabase(t, adminDB, schemaName)
	t.Cleanup(func() { dropDatabase(t, adminDB, schemaName) })

	db := openNamedTestDB(t, schemaName)
	applyMigrations(t, db)

	// Clear seeded demo resources from migration 0004 so counts are 100% exact and deterministic.
	for _, stmt := range []string{
		`DELETE FROM resource_relations`,
		`DELETE FROM resource_health_observations`,
		`DELETE FROM resource_external_identifiers`,
		`DELETE FROM resource_aliases`,
		`DELETE FROM resource_profiles_host`,
		`DELETE FROM resource_profiles_database_instance`,
		`DELETE FROM resource_profiles_database_cluster`,
		`DELETE FROM resource_profiles_service`,
		`DELETE FROM resource_profiles_domain_name`,
		`DELETE FROM resource_profiles_virtual_ip`,
		`DELETE FROM resource_profiles_database_proxy`,
		`DELETE FROM resource_profiles_control_plane_component`,
		`DELETE FROM resources`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("clean baseline %q: %v", stmt, err)
		}
	}

	adminID := insertAuthzTestUser(t, db, "onboard-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "onboard-editor@example.com", "editor")
	viewerID := insertAuthzTestUser(t, db, "onboard-viewer@example.com", "viewer")
	disabledOwnerID := insertAuthzTestUser(t, db, "onboard-disabled@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET is_active = 0 WHERE id = ?`, disabledOwnerID); err != nil {
		t.Fatalf("disable owner user: %v", err)
	}
	revokedSessionOwnerID := insertAuthzTestUser(t, db, "onboard-revoked-session@example.com", "editor")
	if _, err := db.Exec(`UPDATE users SET authorization_version = 2 WHERE id = ?`, revokedSessionOwnerID); err != nil {
		t.Fatalf("bump revoked owner authorization_version: %v", err)
	}

	var stagingEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE slug = 'staging'`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	jwtSecret := authzIntegrationSecret
	vaultKey := []byte("0123456789abcdef0123456789abcdef")
	cfg := config.Config{
		JWTSecret:                 jwtSecret,
		CredentialEncryptionKey:   vaultKey,
		CredentialEncryptionKeyID: "it-k1",
		BuildVersion:              "v1.20.0",
		EnvironmentMode:           model.EnvironmentModeNonProduction,
		PGHTTPEntries:             true,
		MetricsEnabled:            true,
		DeploymentInvestigation:   true,
		PersonalQueryTokens:       true,
		CatalogCollectorID:        99,
		OIDCConfigured:            true,
		Scheduler: config.SchedulerConfig{
			Enabled:       true,
			PollInterval:  10 * time.Second,
			LeaseDuration: 90 * time.Second,
			Concurrency:   2,
		},
	}

	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	adminToken := mintIntegrationToken(t, adminID, 1, time.Now().UTC())
	editorToken := mintIntegrationToken(t, editorID, 1, time.Now().UTC())
	viewerToken := mintIntegrationToken(t, viewerID, 1, time.Now().UTC())
	staleAdminToken := mintIntegrationToken(t, adminID, 1, time.Now().UTC().Add(-9*time.Hour))

	// Issue a real machine credential to prove GET /admin/onboarding/summary rejects machine tokens with 403 machine_scope_denied.
	machineCred, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: adminID, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name:   "onboard-collector",
		Scopes: []model.MachineScope{model.MachineScopeInventoryRead},
	})
	if err != nil {
		t.Fatalf("create machine principal: %v", err)
	}

	getSummary := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Access control matrix: 401 anonymous, 401 stale admin, 403 editor/viewer, 403 machine_scope_denied
	//    (including lowercase bearer scheme), ALL carrying Cache-Control: no-store.
	for name, tok := range map[string]string{
		"anonymous":   "",
		"stale admin": staleAdminToken,
	} {
		rec := getSummary(tok)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s status = %d, want 401", name, rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s Cache-Control = %q, want no-store", name, rec.Header().Get("Cache-Control"))
		}
	}
	for name, tok := range map[string]string{
		"editor": editorToken,
		"viewer": viewerToken,
	} {
		rec := getSummary(tok)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s status = %d, want 403", name, rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s Cache-Control = %q, want no-store", name, rec.Header().Get("Cache-Control"))
		}
	}
	for name, authHeader := range map[string]string{
		"Bearer machine": "Bearer " + machineCred.Secret,
		"bearer machine": "bearer " + machineCred.Secret,
	} {
		mReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
		mReq.Header.Set("Authorization", authHeader)
		mRec := httptest.NewRecorder()
		router.ServeHTTP(mRec, mReq)
		if mRec.Code != http.StatusForbidden || !strings.Contains(mRec.Body.String(), `"machine_scope_denied"`) {
			t.Fatalf("%s = %d body=%s, want 403 machine_scope_denied", name, mRec.Code, mRec.Body.String())
		}
		if mRec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s Cache-Control = %q, want no-store", name, mRec.Header().Get("Cache-Control"))
		}
	}

	// 2. Empty workspace baseline: zero assets, 1 active machine principal (from setup above), all flags truthful.
	emptyRec := getSummary(adminToken)
	if emptyRec.Code != http.StatusOK || emptyRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("empty baseline = %d cc=%q body=%s", emptyRec.Code, emptyRec.Header().Get("Cache-Control"), emptyRec.Body.String())
	}
	var emptyResp model.OnboardingSummaryResponse
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode empty summary: %v", err)
	}
	if emptyResp.ServerVersion != "v1.20.0" || emptyResp.EnvironmentMode != model.EnvironmentModeNonProduction {
		t.Fatalf("unexpected header: %+v", emptyResp)
	}
	if !emptyResp.RuntimeFlags.PGHTTPEntries || !emptyResp.RuntimeFlags.MetricsEnabled ||
		!emptyResp.RuntimeFlags.DeploymentInvestigation || !emptyResp.RuntimeFlags.BuiltinScheduler ||
		!emptyResp.RuntimeFlags.PersonalQueryTokens || !emptyResp.RuntimeFlags.CatalogCollectorConfigured ||
		!emptyResp.RuntimeFlags.OIDCConfigured {
		t.Fatalf("unexpected runtimeFlags: %+v", emptyResp.RuntimeFlags)
	}
	if emptyResp.Assets.TotalActiveResources != 0 || emptyResp.Assets.ActiveDatabaseInstances != 0 ||
		emptyResp.Assets.ReadySQLQueryTargets != 0 || emptyResp.Assets.ManagedWorkbookEngines != 0 ||
		emptyResp.Assets.EnabledDiagnosticTargets != 0 {
		t.Fatalf("expected all zero assets on empty DB, got %+v", emptyResp.Assets)
	}
	if emptyResp.Integrations.ActiveMachinePrincipals != 1 || emptyResp.Integrations.ActiveSchedules != 0 {
		t.Fatalf("unexpected empty baseline integrations: %+v", emptyResp.Integrations)
	}

	// 3. Seed realistic active + archived resources across every origin bucket and integration table.
	insertRes := func(resType, subtype, name, origin string, archived bool) uint64 {
		var archivedAt any
		if archived {
			archivedAt = time.Now().UTC()
		}
		res, err := db.Exec(`
			INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, health_status, labels, origin, archived_at)
			VALUES (?, ?, ?, ?, ?, ?, 'running', NULL, '{}', ?, ?)
		`, resType, subtype, name, name, stagingEnvID, ownerID, origin, archivedAt)
		if err != nil {
			t.Fatalf("insert resource %s: %v", name, err)
		}
		id, _ := res.LastInsertId()
		return uint64(id)
	}

	// Active resources (total = 9, database_instance = 5):
	dbMySQL := insertRes("database_instance", "mysql", "onboard-mysql-01", "manual", false)
	dbMySQLUnprovisioned := insertRes("database_instance", "mysql", "onboard-mysql-unprovisioned", "manual", false)
	dbPG := insertRes("database_instance", "postgresql", "onboard-pg-01", "manual", false)
	dbRedis := insertRes("database_instance", "redis", "onboard-redis-01", "discovered", false)
	dbMongo := insertRes("database_instance", "mongodb", "onboard-mongo-01", "discovered", false)
	svcK8s := insertRes("service", "api", "onboard-k8s-api", "discovered", false)
	hostNode := insertRes("host", "vm", "onboard-host-01", "discovered", false)
	svcGit := insertRes("service", "api", "onboard-git-svc", "discovered", false)
	svcImported := insertRes("service", "worker", "onboard-imported-worker", "imported", false)
	_ = svcImported

	// Archived resource (MUST be excluded from every asset & target count):
	dbArchived := insertRes("database_instance", "mysql", "onboard-mysql-archived", "manual", true)

	// Database instance connection profiles required for workbench readiness binding verification.
	for _, prof := range []struct {
		resID  uint64
		engine string
		host   string
		port   int
	}{
		{dbMySQL, "mysql", "mysql-01.internal", 3306},
		{dbMySQLUnprovisioned, "mysql", "mysql-unprov.internal", 3306},
		{dbPG, "postgresql", "pg-01.internal", 5432},
		{dbRedis, "redis", "redis-01.internal", 6379},
		{dbMongo, "mongodb", "mongo-01.internal", 27017},
		{dbArchived, "mysql", "mysql-archived.internal", 3306},
	} {
		if _, err := db.Exec(`
			INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec)
			VALUES (?, ?, '8.0', ?, ?, 'primary', '{}')
		`, prof.resID, prof.engine, prof.host, prof.port); err != nil {
			t.Fatalf("insert db profile %+v: %v", prof, err)
		}
	}

	// Provision secrets across BOTH Managed Vault and env fallback so readiness proves real secret resolution.
	putVaultSecret := func(ref, dsn string) {
		req := httptest.NewRequest(http.MethodPut, "/admin/query-credential-secrets/"+ref, strings.NewReader(`{"dsn":"`+dsn+`"}`))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("put vault secret %s = %d body=%s", ref, rec.Code, rec.Body.String())
		}
	}
	putVaultSecret("ONBOARD_MYSQL_RO", "ch_ro:pw@tcp(mysql-01.internal:3306)/shop")
	putVaultSecret("ONBOARD_PG_A_RO", "postgres://ch_ro:pw@pg-01.internal:5432/app_a?sslmode=disable")
	putVaultSecret("ONBOARD_ARCHIVED_RO", "ch_ro:pw@tcp(mysql-archived.internal:3306)/shop")
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_ONBOARD_PG_B_RO", "postgres://ch_ro:pw@pg-01.internal:5432/app_b?sslmode=disable")
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_ONBOARD_REDIS_FILE_RO", "rediss://ch_ro:pw@redis-01.internal:6379/0")

	// External identifiers defining k8s / cloud / host / git origins:
	extRows := [][3]any{
		{dbRedis, "aws-elasticache", "acct/us-east-1/redis-01"},
		{dbMongo, "aliyun-rds", "acct/cn-hz/mongo-01"},
		{svcK8s, "k8s-deployment", "prod/default/api"},
		{hostNode, "host-name", "onboard-host-01.internal"},
		{svcGit, "controlhub-git", "github.com/org/repo/onboard"},
	}
	for _, row := range extRows {
		if _, err := db.Exec(`INSERT INTO resource_external_identifiers (resource_id, external_system, external_value) VALUES (?, ?, ?)`, row[0], row[1], row[2]); err != nil {
			t.Fatalf("insert external identifier %v: %v", row, err)
		}
	}

	// SQL query target credentials:
	// - dbMySQL enabled + Vault secret bound (counts 1)
	// - dbMySQLUnprovisioned enabled metadata ONLY, no secret (MUST NOT count!)
	// - dbPG enabled with TWO ready databases (app_a via Vault, app_b via env -> counts 1 distinct resource!)
	// - dbArchived enabled + Vault secret (excluded because resource archived!)
	// - dbRedis enabled file-backed Redis row + env secret (MUST NOT count — non-SQL engine!)
	for _, q := range []struct {
		resID         uint64
		dbName        string
		defaultSchema string
		engine        string
		ref           string
		enabled       int
	}{
		{dbMySQL, "", "", "mysql", "ONBOARD_MYSQL_RO", 1},
		{dbMySQLUnprovisioned, "", "", "mysql", "ONBOARD_MYSQL_UNPROV_RO", 1},
		{dbPG, "app_a", "public", "postgresql", "ONBOARD_PG_A_RO", 1},
		{dbPG, "app_b", "public", "postgresql", "ONBOARD_PG_B_RO", 1},
		{dbArchived, "", "", "mysql", "ONBOARD_ARCHIVED_RO", 1},
		{dbRedis, "", "", "redis", "ONBOARD_REDIS_FILE_RO", 1},
	} {
		if _, err := db.Exec(`
			INSERT INTO query_target_credentials (resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy)
			VALUES (?, ?, ?, ?, ?, ?, 'non_prod_only')
		`, q.resID, q.dbName, q.defaultSchema, q.engine, q.ref, q.enabled); err != nil {
			t.Fatalf("insert query_target_credentials %v: %v", q, err)
		}
	}

	// Managed workbook engines: 1 enabled active (dbRedis), 1 disabled active (dbMongo), 1 enabled archived (dbArchived).
	for _, wb := range []struct {
		resID   uint64
		engine  string
		ref     string
		enabled int
	}{
		{dbRedis, "redis", "ONBOARD_REDIS_RO", 1},
		{dbMongo, "mongodb", "ONBOARD_MONGO_RO", 0},
		{dbArchived, "clickhouse", "ONBOARD_CH_ARCHIVED", 1},
	} {
		if _, err := db.Exec(`
			INSERT INTO workbook_engine_configs (resource_id, engine, credential_ref, environment_policy, enabled, version, config_json, updated_by_user_id)
			VALUES (?, ?, ?, 'non_prod_only', ?, 1, '{}', ?)
		`, wb.resID, wb.engine, wb.ref, wb.enabled, adminID); err != nil {
			t.Fatalf("insert workbook_engine_configs %v: %v", wb, err)
		}
	}

	// DB diagnostic credential & targets: 1 enabled active (dbMySQL), 1 disabled active (dbPG), 1 enabled archived (dbArchived).
	diagCredRes, err := db.Exec(`
		INSERT INTO db_diagnostic_credentials (name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id, created_by_user_id)
		VALUES ('onboard-diag-ro', 'mysql', 'diagnostic_ro', '0123456789abcdef0123456789abcdef', 'cv1.k1.cipher', 'k1', ?)
	`, adminID)
	if err != nil {
		t.Fatalf("insert db_diagnostic_credentials: %v", err)
	}
	diagCredID, _ := diagCredRes.LastInsertId()
	for _, dt := range []struct {
		resID   uint64
		engine  string
		host    string
		port    int
		enabled int
	}{
		{dbMySQL, "mysql", "secret-db-host.internal", 3306, 1},
		{dbPG, "postgresql", "secret-pg-host.internal", 5432, 0},
		{dbArchived, "mysql", "archived-host.internal", 3306, 1},
	} {
		if _, err := db.Exec(`
			INSERT INTO db_diagnostic_targets (resource_id, engine, bound_host, bound_port, diag_credential_id, thresholds_json, enabled, created_by_user_id)
			VALUES (?, ?, ?, ?, ?, '{}', ?, ?)
		`, dt.resID, dt.engine, dt.host, dt.port, diagCredID, dt.enabled, adminID); err != nil {
			t.Fatalf("insert db_diagnostic_targets %v: %v", dt, err)
		}
	}

	// Alert integrations: 2 active, 1 inactive.
	secHash := sha256.Sum256([]byte("chai_secret"))
	for i, active := range []int{1, 1, 0} {
		key := strings.Repeat(string(rune('a'+i)), 43)
		if _, err := db.Exec(`
			INSERT INTO alert_integrations (integration_key, name, provider, secret_sha256, is_active, created_by_user_id)
			VALUES (?, ?, 'alertmanager', ?, ?, ?)
		`, key, "alert-"+string(rune('a'+i)), secHash[:], active, adminID); err != nil {
			t.Fatalf("insert alert_integrations: %v", err)
		}
	}

	// IM callback configs: 1 active, 1 inactive.
	for i, active := range []int{1, 0} {
		if _, err := db.Exec(`
			INSERT INTO im_callback_configs (callback_key, name, provider, expected_tenant_id, signing_secret_ciphertext, signing_secret_key_id, is_active, created_by_user_id)
			VALUES (?, ?, 'feishu', 'tenant-01', 'cv1.k1.secret', 'k1', ?, ?)
		`, "imkey_"+strings.Repeat(string(rune('a'+i)), 20), "im-"+string(rune('a'+i)), active, adminID); err != nil {
			t.Fatalf("insert im_callback_configs: %v", err)
		}
	}

	// Outbound governance webhooks: 2 active, 1 inactive.
	for i, active := range []int{1, 1, 0} {
		if _, err := db.Exec(`
			INSERT INTO governance_webhooks (name, url, signing_secret_ciphertext, event_types, is_active, created_by_user_id)
			VALUES (?, 'https://hooks.internal.example/redacted', 'cv1.k1.secret', '["incident.triggered"]', ?, ?)
		`, "wh-"+string(rune('a'+i)), active, adminID); err != nil {
			t.Fatalf("insert governance_webhooks: %v", err)
		}
	}

	// Pull-mode DDL runners: 1 active, 1 draining, 1 revoked.
	for i, status := range []string{"active", "draining", "revoked"} {
		tokHash := strings.Repeat(string(rune('1'+i)), 64)
		if _, err := db.Exec(`
			INSERT INTO db_ddl_runners (name, runner_key, token_hash, allowed_resource_ids_json, allowed_modes_json, status, created_by_user_id)
			VALUES (?, ?, ?, '[]', '["mysql_ghost"]', ?, ?)
		`, "runner-"+status, "rk_"+status, tokHash, status, adminID); err != nil {
			t.Fatalf("insert db_ddl_runners %s: %v", status, err)
		}
	}

	// Machine principals:
	// - machinePrincipal (already created above, service principal owner_user_id IS NULL -> counts 1)
	// - 1 active personal principal (editorID, owner_authorization_version=1 matching users.authorization_version=1 -> counts 1)
	// - 1 revoked-only principal (excluded)
	// - 1 expired-only principal (excluded)
	// - 1 personal principal owned by disabled user (excluded)
	// - 1 personal principal with stale owner_authorization_version=1 vs owner's current version=2 (excluded!)
	// - 1 personal principal with NULL owner_authorization_version (excluded!)
	now := time.Now().UTC()
	insertMP := func(name string, owner any, ownerAuthzVersion any, revokedAt, expiresAt any, lookup string) {
		res, err := db.Exec(`
			INSERT INTO machine_principals (name, created_by_user_id, owner_user_id, owner_authorization_version, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, name, adminID, owner, ownerAuthzVersion, now.Add(-48*time.Hour))
		if err != nil {
			t.Fatalf("insert machine_principals %s: %v", name, err)
		}
		mpID, _ := res.LastInsertId()
		h := sha256.Sum256([]byte(lookup))
		if _, err := db.Exec(`
			INSERT INTO machine_principal_credentials (machine_principal_id, lookup_id, secret_hash, scopes, expires_at, revoked_at, created_by_user_id, created_at)
			VALUES (?, ?, ?, '["inventory:read"]', ?, ?, ?, ?)
		`, mpID, lookup, h[:], expiresAt, revokedAt, adminID, now.Add(-48*time.Hour)); err != nil {
			t.Fatalf("insert machine_principal_credentials %s: %v", name, err)
		}
	}
	insertMP("mp-personal-active", editorID, 1, nil, now.Add(24*time.Hour), "lookup0000000001")
	insertMP("mp-revoked", nil, nil, now.Add(-1*time.Hour), now.Add(24*time.Hour), "lookup0000000002")
	insertMP("mp-expired", nil, nil, nil, now.Add(-1*time.Hour), "lookup0000000003")
	insertMP("mp-disabled-owner", disabledOwnerID, 1, nil, now.Add(24*time.Hour), "lookup0000000004")
	insertMP("mp-stale-owner-version", revokedSessionOwnerID, 1, nil, now.Add(24*time.Hour), "lookup0000000005")
	insertMP("mp-null-owner-version", editorID, nil, nil, now.Add(24*time.Hour), "lookup0000000006")

	// Scheduled jobs (ops_scheduled_jobs): 2 enabled, 1 disabled.
	for i, enabled := range []int{1, 1, 0} {
		nextRun := now.Add(1 * time.Hour)
		if _, err := db.Exec(`
			INSERT INTO ops_scheduled_jobs (name, job_kind, cron_expr, timezone, enabled, is_global, config_json, next_run_at, claimable_at, created_by_user_id)
			VALUES (?, 'expiry_radar_sweep', '0 8 * * *', 'UTC', ?, 1, '{}', ?, ?, ?)
		`, "job-"+string(rune('a'+i)), enabled, nextRun, nextRun, adminID); err != nil {
			t.Fatalf("insert ops_scheduled_jobs: %v", err)
		}
	}

	// 4. Verify populated summary counts and strict non-secret response guarantees.
	rec := getSummary(adminToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("populated GET = %d body=%s, want 200", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
	rawBody := rec.Body.String()
	for _, secretOrHost := range []string{"secret-db-host.internal", "hooks.internal.example", "cv1.", "chai_", "ONBOARD_MYSQL_RO", jwtSecret} {
		if strings.Contains(rawBody, secretOrHost) {
			t.Fatalf("onboarding summary response leaked sensitive string %q: %s", secretOrHost, rawBody)
		}
	}

	var got model.OnboardingSummaryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal populated summary: %v", err)
	}

	wantAssets := model.OnboardingAssetSummary{
		TotalActiveResources: 9,
		ByOrigin: model.OnboardingAssetOriginCounts{
			Manual: 3, // dbMySQL, dbMySQLUnprovisioned, dbPG
			K8s:    1, // svcK8s
			Cloud:  2, // dbRedis (aws-*), dbMongo (aliyun-*)
			Host:   1, // hostNode
			Git:    1, // svcGit
			Other:  1, // svcImported
		},
		ActiveDatabaseInstances:  5, // dbMySQL, dbMySQLUnprovisioned, dbPG, dbRedis, dbMongo (excludes dbArchived)
		ReadySQLQueryTargets:     2, // dbMySQL + dbPG (deduped across 2 PG DBs; excludes unprovisioned, redis, archived)
		ManagedWorkbookEngines:   1, // dbRedis (excludes disabled dbMongo & archived dbArchived)
		EnabledDiagnosticTargets: 1, // dbMySQL (excludes disabled dbPG & archived dbArchived)
	}
	if got.Assets != wantAssets {
		t.Fatalf("Assets = %+v, want %+v", got.Assets, wantAssets)
	}
	if got.Assets.ByOrigin.Manual+got.Assets.ByOrigin.K8s+got.Assets.ByOrigin.Cloud+
		got.Assets.ByOrigin.Host+got.Assets.ByOrigin.Git+got.Assets.ByOrigin.Other != got.Assets.TotalActiveResources {
		t.Fatalf("ByOrigin sum does not equal TotalActiveResources: %+v", got.Assets)
	}

	wantIntegrations := model.OnboardingIntegrationSummary{
		ActiveAlertIntegrations: 2,
		ActiveIMCallbacks:       1,
		ActiveWebhooks:          2,
		ActiveDDLRunners:        1,
		ActiveMachinePrincipals: 2, // machinePrincipal + mp-personal-active (excludes stale/NULL owner_authorization_version, disabled owner, revoked, expired)
		ActiveSchedules:         2,
	}
	if got.Integrations != wantIntegrations {
		t.Fatalf("Integrations = %+v, want %+v", got.Integrations, wantIntegrations)
	}

	// 5. Verify PGHTTPEntries=false excludes PostgreSQL targets from readySqlQueryTargets.
	cfgNoPG := cfg
	cfgNoPG.PGHTTPEntries = false
	depsNoPG, partsNoPG := serverboot.Build(db, cfgNoPG)
	t.Cleanup(partsNoPG.Close)
	routerNoPG := api.NewRouter(depsNoPG)
	noPGReq := httptest.NewRequest(http.MethodGet, "/admin/onboarding/summary", nil)
	noPGReq.Header.Set("Authorization", "Bearer "+adminToken)
	noPGRec := httptest.NewRecorder()
	routerNoPG.ServeHTTP(noPGRec, noPGReq)
	if noPGRec.Code != http.StatusOK {
		t.Fatalf("PG off GET = %d body=%s, want 200", noPGRec.Code, noPGRec.Body.String())
	}
	var gotNoPG model.OnboardingSummaryResponse
	if err := json.Unmarshal(noPGRec.Body.Bytes(), &gotNoPG); err != nil {
		t.Fatalf("unmarshal PG off summary: %v", err)
	}
	if gotNoPG.RuntimeFlags.PGHTTPEntries {
		t.Fatalf("expected pgHttpEntries=false, got true")
	}
	if gotNoPG.Assets.ReadySQLQueryTargets != 1 {
		t.Fatalf("ReadySQLQueryTargets with PGHTTPEntries=false = %d, want 1 (mysql only)", gotNoPG.Assets.ReadySQLQueryTargets)
	}
}
