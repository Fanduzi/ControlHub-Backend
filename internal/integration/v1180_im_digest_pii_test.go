//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/dataclassification"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/outbox"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func TestV1180IMDigestAndPIIDiscoveryMySQL(t *testing.T) {
	// 1. Isolated migration 00071 rollback guard test (pinned strictly with goose.UpTo(guardDB, ".", 71)
	//    so future migrations 00072+ can never interfere).
	t.Run("migration 00071 down guard and clean rollback", func(t *testing.T) {
		const guardSchema = "ch_v1180_migration_71_guard"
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
		if err := goose.UpTo(guardDB, ".", 71); err != nil {
			t.Fatalf("goose.UpTo(71): %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 71)

		assertDigestCheckPresent := func(wantPresent bool) {
			t.Helper()
			for _, chk := range []struct{ tbl, name string }{
				{"ops_scheduled_jobs", "chk_sched_jobs_kind"},
				{"ops_scheduled_job_runs", "chk_sched_runs_kind"},
			} {
				var clause string
				if err := guardDB.QueryRow(`
					SELECT cc.CHECK_CLAUSE
					FROM information_schema.CHECK_CONSTRAINTS cc
					JOIN information_schema.TABLE_CONSTRAINTS tc
					  ON tc.CONSTRAINT_SCHEMA = cc.CONSTRAINT_SCHEMA AND tc.CONSTRAINT_NAME = cc.CONSTRAINT_NAME
					WHERE tc.TABLE_SCHEMA = DATABASE() AND tc.TABLE_NAME = ? AND tc.CONSTRAINT_NAME = ?
				`, chk.tbl, chk.name).Scan(&clause); err != nil {
					t.Fatalf("lookup check %s.%s: %v", chk.tbl, chk.name, err)
				}
				got := strings.Contains(clause, "db_health_digest")
				if got != wantPresent {
					t.Fatalf("%s.%s has db_health_digest=%v (clause=%q), want %v", chk.tbl, chk.name, got, clause, wantPresent)
				}
			}
		}
		assertDigestCheckPresent(true)

		guardAdminID := insertAuthzTestUser(t, guardDB, "v1180-guard-admin@example.com", "admin")
		now := time.Now().UTC().Truncate(time.Millisecond)

		resJob, err := guardDB.Exec(`
			INSERT INTO ops_scheduled_jobs (
				name, description, job_kind, cron_expr, timezone, enabled, is_global,
				config_json, status, next_run_at, claimable_at, created_by_user_id, created_at, updated_at
			) VALUES ('v1180-guard-digest', '', 'db_health_digest', '0 8 * * *', 'UTC', 1, 1,
			          '{"lookbackHours":24,"topLimit":5}', 'idle', ?, ?, ?, ?, ?)
		`, now.Add(time.Hour), now.Add(time.Hour), guardAdminID, now, now)
		if err != nil {
			t.Fatalf("seed db_health_digest job: %v", err)
		}
		jobID, _ := resJob.LastInsertId()

		if _, err := guardDB.Exec(`
			INSERT INTO ops_scheduled_job_runs (
				job_id, job_kind, trigger_source, replica_id, status, started_at, completed_at, duration_ms
			) VALUES (?, 'db_health_digest', 'schedule', 'guard-replica', 'succeeded', ?, ?, 25)
		`, jobID, now, now); err != nil {
			t.Fatalf("seed db_health_digest run: %v", err)
		}

		// DownTo(70) MUST fail while db_health_digest runs exist.
		if err := goose.DownTo(guardDB, ".", 70); err == nil || !strings.Contains(err.Error(), "db_health_digest") {
			t.Fatalf("expected guard_v118_down refusal for runs, got: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 71)

		// Clear runs, leave job -> DownTo(70) MUST still fail while db_health_digest jobs exist.
		if _, err := guardDB.Exec(`DELETE FROM ops_scheduled_job_runs WHERE job_kind = 'db_health_digest'`); err != nil {
			t.Fatalf("delete db_health_digest runs: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 70); err == nil || !strings.Contains(err.Error(), "db_health_digest") {
			t.Fatalf("expected guard_v118_down refusal for jobs, got: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 71)

		// Clear db_health_digest job, keep a legacy active_health_probe job -> clean 71 -> 70 -> 71!
		if _, err := guardDB.Exec(`DELETE FROM ops_scheduled_jobs WHERE job_kind = 'db_health_digest'`); err != nil {
			t.Fatalf("delete db_health_digest jobs: %v", err)
		}
		if _, err := guardDB.Exec(`
			INSERT INTO ops_scheduled_jobs (
				name, description, job_kind, cron_expr, timezone, enabled, is_global,
				config_json, status, next_run_at, claimable_at, created_by_user_id, created_at, updated_at
			) VALUES ('v1180-legacy-probe', '', 'active_health_probe', '*/5 * * * *', 'UTC', 1, 1,
			          '{}', 'idle', ?, ?, ?, ?, ?)
		`, now.Add(time.Hour), now.Add(time.Hour), guardAdminID, now, now); err != nil {
			t.Fatalf("seed legacy active_health_probe job: %v", err)
		}
		if err := goose.DownTo(guardDB, ".", 70); err != nil {
			t.Fatalf("clean goose.DownTo(70): %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 70)
		assertDigestCheckPresent(false)

		if err := goose.UpTo(guardDB, ".", 71); err != nil {
			t.Fatalf("goose.UpTo(71) re-up: %v", err)
		}
		assertUpgradeSchemaVersion(t, guardDB, 71)
		assertDigestCheckPresent(true)
	})

	// Shared isolated DB and live MySQL 8 target database for Pillars 1, 2, and 3.
	db := setupIsolatedV160DB(t, "ch_v1180_e2e")
	const liveDemoDB = "ch_v1180_crm_demo"
	mustExec(t, db, "DROP DATABASE IF EXISTS `"+liveDemoDB+"`")
	mustExec(t, db, "CREATE DATABASE `"+liveDemoDB+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci")
	t.Cleanup(func() { _, _ = db.Exec("DROP DATABASE IF EXISTS `" + liveDemoDB + "`") })

	mustExec(t, db, "CREATE TABLE `"+liveDemoDB+"`.`member_ext` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `email` VARCHAR(128) NOT NULL, `ext_1` VARCHAR(64) NOT NULL, `c_val` VARCHAR(64) NOT NULL, `plain_code` VARCHAR(32) NOT NULL) ENGINE=InnoDB")
	mustExec(t, db, "INSERT INTO `"+liveDemoDB+"`.`member_ext` (`id`, `email`, `ext_1`, `c_val`, `plain_code`) VALUES (1, 'alice@example.com', '13800138000', 'VIP-PII-01', 'CHN-01')")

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
	targetDSNCfg.DBName = liveDemoDB
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_V1180_STG_MYSQL", targetDSNCfg.FormatDSN())
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_V1180_PROD_MYSQL", targetDSNCfg.FormatDSN())

	var stgEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	otherOwnerRes, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('other-owner-v1180', 'other-v1180@example.com')`)
	if err != nil {
		t.Fatalf("insert secondary owner: %v", err)
	}
	otherOwnerID64, _ := otherOwnerRes.LastInsertId()
	otherOwnerID := uint64(otherOwnerID64)

	resRepo := mysql.NewResourceRepository(db)
	createDBTarget := func(name, displayName string, envID, ownID uint64, credRef string) uint64 {
		t.Helper()
		r, cErr := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql",
			Name: name, DisplayName: displayName, EnvironmentID: envID, OwnerID: ownID,
			LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if cErr != nil {
			t.Fatalf("create resource %s: %v", name, cErr)
		}
		if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), r.ID, "mysql", "8.0.40", targetHost, targetPort, "primary"); err != nil {
			t.Fatalf("upsert db profile %s: %v", name, err)
		}
		if credRef != "" {
			mustExec(t, db, `INSERT INTO query_target_credentials (resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy) VALUES (?, '', '', 'mysql', ?, 1, 'all_environments')`, r.ID, credRef)
		}
		return r.ID
	}

	stgTargetID := createDBTarget("v1180-crm-stg", "CRM Staging MySQL", stgEnvID, ownerID, "V1180_STG_MYSQL")
	prodTargetID := createDBTarget("v1180-crm-prod", "CRM Production MySQL", prodEnvID, ownerID, "V1180_PROD_MYSQL")
	outsideTargetID := createDBTarget("v1180-outside-stg", "Outside Team Staging MySQL", stgEnvID, otherOwnerID, "")

	// Expose id & email on stgTargetID (email starts exposed_raw so Pillar 3 tests BOTH exposed_raw tightening + unconfigured_blocked masking).
	discRepo := mysql.NewQueryDisclosureRepository(db)
	for _, pol := range []model.ResultDisclosurePolicyUpsertRequest{
		{TargetResourceID: stgTargetID, DatabaseName: liveDemoDB, SchemaName: "", ObjectName: "member_ext", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: stgTargetID, DatabaseName: liveDemoDB, SchemaName: "", ObjectName: "member_ext", ColumnName: "plain_code", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: stgTargetID, DatabaseName: liveDemoDB, SchemaName: "", ObjectName: "member_ext", ColumnName: "email", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: prodTargetID, DatabaseName: liveDemoDB, SchemaName: "", ObjectName: "member_ext", ColumnName: "id", Mode: model.ResultDisclosureRawCopyAllowed},
		{TargetResourceID: prodTargetID, DatabaseName: liveDemoDB, SchemaName: "", ObjectName: "member_ext", ColumnName: "plain_code", Mode: model.ResultDisclosureRawCopyAllowed},
	} {
		if _, err := discRepo.Insert(context.Background(), pol); err != nil {
			t.Fatalf("insert disclosure policy %s.%s: %v", pol.ObjectName, pol.ColumnName, err)
		}
	}

	// Users & tokens.
	adminID := insertAuthzTestUser(t, db, "v1180-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v1180-editor@example.com", "editor")
	viewerID := insertAuthzTestUser(t, db, "v1180-viewer@example.com", "viewer")
	scopedViewerID := insertAuthzTestUser(t, db, "v1180-scoped-viewer@example.com", "viewer")

	// Scope scopedViewerID strictly to ownerID (cannot see otherOwnerID / outsideTargetID).
	teamRes, err := db.Exec(`INSERT INTO teams (name, slug, description, owner_id, created_at, updated_at) VALUES ('Core CRM Team', 'core-crm-v1180', '', ?, NOW(6), NOW(6))`, ownerID)
	if err != nil {
		t.Fatalf("insert team: %v", err)
	}
	teamID64, _ := teamRes.LastInsertId()
	teamID := uint64(teamID64)
	mustExec(t, db, `INSERT INTO team_scopes (team_id, owner_id) VALUES (?, ?)`, teamID, ownerID)
	mustExec(t, db, `INSERT INTO team_members (team_id, user_id, role, source) VALUES (?, ?, 'member', 'manual')`, teamID, scopedViewerID)
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedViewerID)

	// Wire full router + webhook dispatcher + outbox worker.
	keyBytes := bytes.Repeat([]byte{0x42}, 32)
	kr, err := credvault.NewKeyring("k1", keyBytes, nil)
	if err != nil {
		t.Fatalf("credvault.NewKeyring: %v", err)
	}
	webhookCipher, err := webhook.NewSecretCipher("v1180-webhook-cipher-master-secret-0123456789")
	if err != nil {
		t.Fatalf("webhook.NewSecretCipher: %v", err)
	}

	var (
		capturedMu       sync.Mutex
		capturedWebhooks = map[string][]string{}
	)
	mockWebhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capturedMu.Lock()
		capturedWebhooks[r.URL.Path] = append(capturedWebhooks[r.URL.Path], string(body))
		capturedMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer mockWebhookSrv.Close()

	webhookRepo := mysql.NewWebhookRepository(db)
	dispatcher := webhook.NewDispatcher(webhookRepo, webhookCipher, webhook.DispatcherOptions{
		QueueCapacity: 32,
		WorkerCount:   2,
		AllowPrivate:  true,
		ConsoleOrigin: "https://console.v1180.example",
		HTTPClient:    mockWebhookSrv.Client(),
	})
	defer dispatcher.Close()

	outboxWorker := outbox.NewWorker(mysql.NewOutboxRepository(db), webhookRepo, dispatcher, outbox.WorkerOptions{
		ReplicaID: "v1180-it-replica",
		BatchSize: 20,
	})

	userRepo := mysql.NewUserRepository(db)
	userMFARepo := mysql.NewUserMFARepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret).WithMFATOTP(userMFARepo, kr)
	mfaSvc := service.NewUserMFAService(userMFARepo, userRepo, authSvc, kr, wallClock{})
	qtRepo := mysql.NewQueryTargetRepository(db)
	qeRepo := mysql.NewQueryExecutionRepository(db)
	resolver := service.NewTargetAccessResolver(qtRepo, qeRepo, service.NewEnvCredentialResolver())
	targetPools := service.NewTargetPoolCache(service.TargetPoolCacheConfig{Clock: wallClock{}})
	defer targetPools.Close()

	dataDictRepo := mysql.NewDataDictionaryRepository(db)
	dataDictSvc := service.NewDataDictionaryService(dataDictRepo, resolver, qeRepo).
		WithTargetPoolCache(targetPools).
		WithConnectionLister(qeRepo)
	disclosureDiscoverySvc := service.NewDisclosureDiscoveryService(resolver, discRepo, wallClock{}).
		WithTargetPoolCache(targetPools).
		WithCatalogNotesReader(dataDictRepo)

	dataExportSvc := service.NewDataExportService(
		mysql.NewDataExportRepository(db),
		service.NewDefaultDataExportRunner(
			resolver,
			service.NewQueryDisclosureService(discRepo, discRepo, service.NewMySQLSchemaInspector(), qtRepo),
			discRepo,
			targetPools,
		),
		kr,
		mfaSvc,
		wallClock{},
	)
	qarRepo := mysql.NewQueryAccessRequestRepository(db)
	qarSvc := service.NewQueryAccessRequestService(qarRepo, qarRepo, wallClock{}).
		WithDisclosurePolicyReader(discRepo)
	imApprovalRepo := mysql.NewIMApprovalRepository(db)
	imCallbackSvc := service.NewIMCallbackService(
		mysql.NewIMCallbackRepository(db),
		imApprovalRepo,
		userRepo,
		mysql.NewAlertIngestRateLimitRepository(db),
		kr,
		wallClock{},
	)
	digestRepo := mysql.NewDBHealthDigestRepository(db)
	dbHealthDigestSvc := service.NewDBHealthDigestService(digestRepo, wallClock{})
	schedRepo := mysql.NewScheduledJobRepository(db)
	schedJobSvc := service.NewScheduledJobService(schedRepo, wallClock{})
	schedExecutors := service.NewSchedulerExecutors(service.SchedulerExecutorsOptions{
		ScopeResolver:     schedRepo,
		DBHealthDigestSvc: dbHealthDigestSvc,
		Clock:             wallClock{},
	})
	webhookSvc := service.NewWebhookService(webhookRepo, webhookCipher, dispatcher, true)
	machineSvc := service.NewMachinePrincipalService(mysql.NewMachinePrincipalRepository(db)).WithPersonalQueries()

	router := api.NewRouter(api.Dependencies{
		AuthService:                authSvc,
		MachinePrincipalService:    machineSvc,
		MachineCredentialService:   machineSvc,
		WebhookService:             webhookSvc,
		IMCallbackService:          imCallbackSvc,
		DataExportService:          dataExportSvc,
		QueryAccessRequestService:  qarSvc,
		DBHealthDigestService:      dbHealthDigestSvc,
		ScheduledJobService:        schedJobSvc,
		DataDictionaryService:      dataDictSvc,
		DisclosureDiscoveryService: disclosureDiscoverySvc,
		QueryExecutionAuth:         api.QueryExecutionAuthConfig{Clock: time.Now},
	})

	issuedNow := time.Now().UTC()
	adminToken := mintIntegrationToken(t, adminID, 1, issuedNow)
	editorToken := mintIntegrationToken(t, editorID, 1, issuedNow)
	viewerToken := mintIntegrationToken(t, viewerID, 1, issuedNow)
	scopedViewerToken := mintIntegrationToken(t, scopedViewerID, 1, issuedNow)

	// Register Slack and DingTalk webhooks subscribed to data_export.submitted and db.health_digest.
	for _, wh := range []map[string]any{
		{
			"name": "v1180-slack-hook", "url": mockWebhookSrv.URL + "/slack",
			"signingSecret": "v1180-test-slack-webhook-secret-0123",
			"payloadFormat": "slack", "eventTypes": []string{"data_export.submitted", "db.health_digest"}, "isActive": true,
		},
		{
			"name": "v1180-dingtalk-hook", "url": mockWebhookSrv.URL + "/dingtalk",
			"signingSecret": "v1180-test-dingtalk-webhook-secret-0123",
			"payloadFormat": "dingtalk", "eventTypes": []string{"data_export.submitted", "db.health_digest"}, "isActive": true,
		},
	} {
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/webhooks", adminToken, wh)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create webhook %v = %d %s", wh["name"], rec.Code, rec.Body.String())
		}
	}

	// =========================================================================
	// Pillar 1: IM Interactive Approval Closed Loop (data_export_ticket,
	//           disclosure_reveal, export_exception, live DingTalk Console URLs)
	// =========================================================================
	t.Run("IM interactive approval closed loop for data exports and query access", func(t *testing.T) {
		slackSecret := "v1180-slack-signing-secret"
		feishuKey := "v1180-feishu-encrypt-key"
		feishuVerify := "v1180-feishu-verify-token"

		createIMCfg := func(payload map[string]any) model.IMCallbackConfig {
			t.Helper()
			rec := doWave2JSON(t, router, http.MethodPost, "/admin/im-callbacks", adminToken, payload)
			if rec.Code != http.StatusCreated {
				t.Fatalf("create IM callback config = %d %s", rec.Code, rec.Body.String())
			}
			var out model.IMCallbackConfig
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return out
		}
		slackCfg := createIMCfg(map[string]any{
			"name": "v1180-slack-cb", "provider": "slack", "expectedTenantId": "T_V1180",
			"signingSecret": slackSecret, "isActive": true,
		})
		feishuCfg := createIMCfg(map[string]any{
			"name": "v1180-feishu-cb", "provider": "feishu", "expectedTenantId": "FS_V1180",
			"signingSecret": feishuKey, "verificationToken": feishuVerify, "isActive": true,
		})

		bindUser := func(userID uint64, provider, tenantID, extID string) {
			t.Helper()
			rec := doWave2JSON(t, router, http.MethodPost, "/admin/im-identities", adminToken, map[string]any{
				"userId": userID, "provider": provider, "externalTenantId": tenantID, "externalUserId": extID,
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("bind IM identity (%d,%s,%s) = %d %s", userID, provider, extID, rec.Code, rec.Body.String())
			}
		}
		bindUser(adminID, "slack", "T_V1180", "U_ADMIN")
		bindUser(editorID, "slack", "T_V1180", "U_EDITOR")
		bindUser(adminID, "feishu", "FS_V1180", "ou_admin")

		now := time.Now().UTC()
		tsSec := fmt.Sprintf("%d", now.Unix())

		sendSlack := func(extUser, entityType string, entityID uint64, action, msgTS, reason string) *httptest.ResponseRecorder {
			t.Helper()
			valJSON, _ := json.Marshal(map[string]any{
				"entityType": entityType, "entityId": entityID, "action": action, "reason": reason,
			})
			payloadObj := map[string]any{
				"type":      "block_actions",
				"team":      map[string]any{"id": "T_V1180"},
				"user":      map[string]any{"id": extUser},
				"container": map[string]any{"message_ts": msgTS},
				"actions": []map[string]any{
					{"action_id": "controlhub_" + action, "value": string(valJSON)},
				},
			}
			payloadRaw, _ := json.Marshal(payloadObj)
			form := url.Values{}
			form.Set("payload", string(payloadRaw))
			body := []byte(form.Encode())
			req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+slackCfg.CallbackKey, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("X-Slack-Request-Timestamp", tsSec)
			req.Header.Set("X-Slack-Signature", signSlackWave2(slackSecret, tsSec, body))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		sendFeishu := func(extUser, entityType string, entityID uint64, action, nonce, reason string) *httptest.ResponseRecorder {
			t.Helper()
			body, _ := json.Marshal(map[string]any{
				"token":      feishuVerify,
				"tenant_key": "FS_V1180",
				"open_id":    extUser,
				"action": map[string]any{
					"value": map[string]any{
						"entityType": entityType, "entityId": entityID, "action": action, "reason": reason,
					},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+feishuCfg.CallbackKey, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Lark-Request-Timestamp", tsSec)
			req.Header.Set("X-Lark-Request-Nonce", nonce)
			req.Header.Set("X-Lark-Signature", signFeishuWave2(feishuKey, tsSec, nonce, body))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		// Submit 2 staging data export tickets + 1 production ticket via API.
		createExport := func(tok string, targetID uint64, reason string) uint64 {
			t.Helper()
			rec := doWave2JSON(t, router, http.MethodPost, "/data-exports", tok, map[string]any{
				"targetResourceId": targetID,
				"databaseName":     liveDemoDB,
				"statement":        "SELECT id, plain_code FROM member_ext LIMIT 10",
				"format":           "csv",
				"maxRows":          500,
				"reason":           reason,
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("POST /data-exports (%s) = %d %s", reason, rec.Code, rec.Body.String())
			}
			var ticket model.DataExportTicket
			if err := json.Unmarshal(rec.Body.Bytes(), &ticket); err != nil {
				t.Fatalf("decode export ticket: %v", err)
			}
			return ticket.ID
		}
		stgExport1ID := createExport(editorToken, stgTargetID, "Staging export 1 for IM approval: SELECT ssn FROM vip_users WHERE card='4111-9999'")
		stgExport2ID := createExport(editorToken, stgTargetID, "Staging export 2 for IM rejection")
		prodExportID := createExport(editorToken, prodTargetID, "Production export must stay console MFA only")
		adminSelfExportID := createExport(adminToken, stgTargetID, "Admin self-requested export must forbid self-approval")

		// P1 #3 regression: persisted ops_event_outbox JSON MUST NOT leak raw SQL or free-text justification!
		var persistedExportOutbox string
		if err := db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE event_type = 'data_export.submitted' AND aggregate_id = ? LIMIT 1`, stgExport1ID).Scan(&persistedExportOutbox); err != nil {
			t.Fatalf("read data_export.submitted outbox payload: %v", err)
		}
		for _, secretTok := range []string{"SELECT", "vip_users", "4111-9999", "Staging export 1"} {
			if strings.Contains(persistedExportOutbox, secretTok) {
				t.Fatalf("ops_event_outbox data_export.submitted leaked %q: %s", secretTok, persistedExportOutbox)
			}
		}

		// Verify ops_event_outbox captured data_export.submitted and outboxWorker delivers live Console URLs (zero controlhub://).
		if _, err := outboxWorker.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("outboxWorker.ProcessOnce(data_export.submitted): %v", err)
		}
		capturedMu.Lock()
		slackPayloads := strings.Join(capturedWebhooks["/slack"], "\n")
		dingPayloads := strings.Join(capturedWebhooks["/dingtalk"], "\n")
		capturedMu.Unlock()

		for _, secretTok := range []string{"SELECT", "vip_users", "4111-9999", "Staging export 1"} {
			if strings.Contains(slackPayloads, secretTok) || strings.Contains(dingPayloads, secretTok) {
				t.Fatalf("outbound webhook card leaked raw SQL or justification token %q", secretTok)
			}
		}

		wantExportLink := fmt.Sprintf("https://console.v1180.example/query/exports?ticketId=%d", stgExport1ID)
		if !strings.Contains(slackPayloads, `"action_id":"controlhub_approve"`) || !strings.Contains(slackPayloads, wantExportLink) {
			t.Fatalf("Slack webhook missing interactive export approval card or Console link %q: %s", wantExportLink, slackPayloads)
		}
		if strings.Contains(dingPayloads, "controlhub://") {
			t.Fatalf("DingTalk webhook leaked placeholder controlhub:// URL: %s", dingPayloads)
		}
		if !strings.Contains(dingPayloads, wantExportLink+"#approve") || !strings.Contains(dingPayloads, wantExportLink+"#reject") {
			t.Fatalf("DingTalk webhook missing real Console actionURL %q: %s", wantExportLink, dingPayloads)
		}

		// ADR-7 & RBAC & two-person boundary enforcement on data_export_ticket:
		assertAPIErrorCode(t, sendSlack("U_ADMIN", "data_export_ticket", prodExportID, "approve", "v1180.1", ""), http.StatusForbidden, "im_callback_production_forbidden")
		assertAPIErrorCode(t, sendSlack("U_ADMIN", "data_export_ticket", adminSelfExportID, "approve", "v1180.2", ""), http.StatusForbidden, "self_approval_forbidden")
		assertAPIErrorCode(t, sendSlack("U_EDITOR", "data_export_ticket", stgExport1ID, "approve", "v1180.3", ""), http.StatusForbidden, "forbidden")

		// Admin approves stgExport1ID via Slack -> 200, DB status approved, audit recorded, replay 409!
		okRec := sendSlack("U_ADMIN", "data_export_ticket", stgExport1ID, "approve", "v1180.4", "Approved via Slack")
		if okRec.Code != http.StatusOK {
			t.Fatalf("Slack approve stgExport1 = %d %s", okRec.Code, okRec.Body.String())
		}
		var status string
		if err := db.QueryRow(`SELECT status FROM data_export_requests WHERE id = ?`, stgExport1ID).Scan(&status); err != nil || status != model.DataExportStatusApproved {
			t.Fatalf("stgExport1 status = %q err=%v, want approved", status, err)
		}
		assertAPIErrorCode(t, sendSlack("U_ADMIN", "data_export_ticket", stgExport1ID, "approve", "v1180.4", "Approved via Slack"), http.StatusConflict, "callback_replayed")

		var exportAuditChanges string
		if err := db.QueryRow(`SELECT changes FROM audit_events WHERE event_type = 'data_export.approved' ORDER BY id DESC LIMIT 1`).Scan(&exportAuditChanges); err != nil {
			t.Fatalf("lookup data_export.approved audit: %v", err)
		}
		if !strings.Contains(exportAuditChanges, `"im_callback"`) || !strings.Contains(exportAuditChanges, `"slack"`) {
			t.Fatalf("data_export.approved audit missing im_callback attribution: %s", exportAuditChanges)
		}

		// Admin rejects stgExport2ID via Feishu -> 200, DB status rejected!
		rejRec := sendFeishu("ou_admin", "data_export_ticket", stgExport2ID, "reject", "fs-exp-rej-1", "Too broad")
		if rejRec.Code != http.StatusOK {
			t.Fatalf("Feishu reject stgExport2 = %d %s", rejRec.Code, rejRec.Body.String())
		}
		if err := db.QueryRow(`SELECT status FROM data_export_requests WHERE id = ?`, stgExport2ID).Scan(&status); err != nil || status != model.DataExportStatusRejected {
			t.Fatalf("stgExport2 status = %q err=%v, want rejected", status, err)
		}

		// disclosure_reveal & export_exception IM callback closed loop (non-prod allowed, prod forbidden):
		insertRevealQAR := func(resID uint64, reqKind string) uint64 {
			t.Helper()
			objName, colName, durMins := "", "", 60
			if reqKind == string(model.QueryAccessRequestKindDisclosureReveal) {
				objName, colName, durMins = "member_ext", "email", 30
			}
			r, iErr := db.Exec(`
				INSERT INTO query_access_requests (
					requester_user_id, target_resource_id, database_name, schema_name, object_name, column_name,
					kind, status, reason, requested_duration_minutes, created_at, updated_at
				) VALUES (?, ?, ?, '', ?, ?, ?, 'pending', 'Investigate customer ticket', ?, ?, ?)
			`, editorID, resID, liveDemoDB, objName, colName, reqKind, durMins, now, now)
			if iErr != nil {
				t.Fatalf("insert QAR %s: %v", reqKind, iErr)
			}
			id, _ := r.LastInsertId()
			return uint64(id)
		}
		stgRevealID := insertRevealQAR(stgTargetID, string(model.QueryAccessRequestKindDisclosureReveal))
		prodRevealID := insertRevealQAR(prodTargetID, string(model.QueryAccessRequestKindDisclosureReveal))
		stgExportExcID := insertRevealQAR(stgTargetID, string(model.QueryAccessRequestKindExportException))
		prodExportExcID := insertRevealQAR(prodTargetID, string(model.QueryAccessRequestKindExportException))

		assertAPIErrorCode(t, sendSlack("U_ADMIN", "query_access_request", prodRevealID, "approve", "v1180.10", ""), http.StatusForbidden, "im_callback_production_forbidden")
		assertAPIErrorCode(t, sendSlack("U_ADMIN", "query_access_request", prodExportExcID, "approve", "v1180.11", ""), http.StatusForbidden, "im_callback_production_forbidden")

		if rec := sendSlack("U_ADMIN", "query_access_request", stgRevealID, "approve", "v1180.12", "OK 30m reveal"); rec.Code != http.StatusOK {
			t.Fatalf("Slack approve stg disclosure_reveal = %d %s", rec.Code, rec.Body.String())
		}
		if err := db.QueryRow(`SELECT status FROM query_access_requests WHERE id = ?`, stgRevealID).Scan(&status); err != nil || status != "approved" {
			t.Fatalf("stgRevealID status = %q err=%v, want approved", status, err)
		}
		if rec := sendFeishu("ou_admin", "query_access_request", stgExportExcID, "approve", "fs-exc-ok-1", "OK export exception"); rec.Code != http.StatusOK {
			t.Fatalf("Feishu approve stg export_exception = %d %s", rec.Code, rec.Body.String())
		}
		if err := db.QueryRow(`SELECT status FROM query_access_requests WHERE id = ?`, stgExportExcID).Scan(&status); err != nil || status != "approved" {
			t.Fatalf("stgExportExcID status = %q err=%v, want approved", status, err)
		}

		// P1 #4 regression: two-transaction live MySQL race proving a concurrent
		// inventory reassignment from staging -> production serializes on resources
		// FOR UPDATE and prevents an out-of-policy IM approval commit for BOTH
		// data_export_ticket and query_access_request!
		t.Run("concurrent staging-to-production resource reassignment blocks IM approval", func(t *testing.T) {
			raceTargetID := createDBTarget("v1180-race-stg", "Race Staging MySQL", stgEnvID, ownerID, "V1180_STG_MYSQL")
			for _, col := range []string{"id", "plain_code"} {
				if _, err := discRepo.Insert(context.Background(), model.ResultDisclosurePolicyUpsertRequest{
					TargetResourceID: raceTargetID, DatabaseName: liveDemoDB, SchemaName: "",
					ObjectName: "member_ext", ColumnName: col, Mode: model.ResultDisclosureRawCopyAllowed,
				}); err != nil {
					t.Fatalf("insert disclosure policy %s for race target: %v", col, err)
				}
			}
			expRec := doWave2JSON(t, router, http.MethodPost, "/data-exports", editorToken, map[string]any{
				"targetResourceId": raceTargetID,
				"databaseName":     liveDemoDB,
				"statement":        "SELECT id, plain_code FROM member_ext LIMIT 10",
				"format":           "csv",
				"maxRows":          500,
				"reason":           "Race export ticket",
			})
			if expRec.Code != http.StatusCreated {
				t.Fatalf("POST /data-exports (race) = %d %s", expRec.Code, expRec.Body.String())
			}
			var raceTicket model.DataExportTicket
			if err := json.Unmarshal(expRec.Body.Bytes(), &raceTicket); err != nil {
				t.Fatalf("decode race export ticket: %v", err)
			}
			raceExportID := raceTicket.ID
			raceQARID := insertRevealQAR(raceTargetID, string(model.QueryAccessRequestKindDisclosureReveal))
			adminActor := service.AuthenticatedUser{
				ID:          adminID,
				Role:        "admin",
				AccessMode:  model.AccessModeGlobal,
				AccessScope: model.UnrestrictedAccessScope(),
			}
			auditCtx := service.IMApprovalAuditContext{Provider: "slack", CallbackConfigID: slackCfg.ID, ExternalUserIDHash: "racehash"}

			// Tx1 acquires FOR UPDATE lock on resources and reassigns raceTargetID -> production (uncommitted).
			txReassign, err := db.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if err != nil {
				t.Fatalf("begin txReassign: %v", err)
			}
			defer func() { _ = txReassign.Rollback() }()
			var lockedResID uint64
			if err := txReassign.QueryRow(`SELECT id FROM resources WHERE id = ? FOR UPDATE`, raceTargetID).Scan(&lockedResID); err != nil {
				t.Fatalf("lock raceTargetID FOR UPDATE: %v", err)
			}
			if _, err := txReassign.Exec(`UPDATE resources SET environment_id = ? WHERE id = ?`, prodEnvID, raceTargetID); err != nil {
				t.Fatalf("reassign raceTargetID to prod: %v", err)
			}

			// Tx2a (IM data export approval) and Tx2b (IM query access approval) MUST block until Tx1 commits,
			// then observe tier='production' and fail with ErrIMCallbackProductionForbidden!
			exportErrCh := make(chan error, 1)
			go func() {
				_, dErr := imApprovalRepo.ProcessIMDataExportDecision(context.Background(), adminActor, raceExportID, 0, model.IMCallbackActionApprove, "race", auditCtx, time.Now().UTC())
				exportErrCh <- dErr
			}()
			qarErrCh := make(chan error, 1)
			go func() {
				_, qErr := imApprovalRepo.ProcessIMQueryAccessDecision(context.Background(), adminActor, raceQARID, 0, model.IMCallbackActionApprove, "race", auditCtx, time.Now().UTC())
				qarErrCh <- qErr
			}()

			select {
			case err := <-exportErrCh:
				t.Fatalf("IM data export approval did not serialize on resources FOR UPDATE lock (finished before reassignment commit): err=%v", err)
			case err := <-qarErrCh:
				t.Fatalf("IM query access approval did not serialize on resources FOR UPDATE lock (finished before reassignment commit): err=%v", err)
			case <-time.After(150 * time.Millisecond):
				// Expected: both IM decision transactions are blocked waiting for Tx1's X-lock on resources.
			}

			if err := txReassign.Commit(); err != nil {
				t.Fatalf("commit txReassign: %v", err)
			}

			if dErr := <-exportErrCh; !errors.Is(dErr, service.ErrIMCallbackProductionForbidden) {
				t.Fatalf("concurrent data export IM decision err = %v, want ErrIMCallbackProductionForbidden", dErr)
			}
			if qErr := <-qarErrCh; !errors.Is(qErr, service.ErrIMCallbackProductionForbidden) {
				t.Fatalf("concurrent query access IM decision err = %v, want ErrIMCallbackProductionForbidden", qErr)
			}

			var exportSt, qarSt string
			if err := db.QueryRow(`SELECT status FROM data_export_requests WHERE id = ?`, raceExportID).Scan(&exportSt); err != nil || exportSt != model.DataExportStatusPendingApproval {
				t.Fatalf("raceExportID status = %q err=%v, want pending_approval", exportSt, err)
			}
			if err := db.QueryRow(`SELECT status FROM query_access_requests WHERE id = ?`, raceQARID).Scan(&qarSt); err != nil || qarSt != "pending" {
				t.Fatalf("raceQARID status = %q err=%v, want pending", qarSt, err)
			}
		})
	})

	// =========================================================================
	// Pillar 2: Scheduled Daily DB Health Digest & GET /ops/db-health-digest/preview
	// =========================================================================
	t.Run("DB health digest preview, access boundary, and scheduled outbox delivery", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Microsecond)
		credRes, err := db.Exec(`
			INSERT INTO db_diagnostic_credentials (
				name, engine, credential_kind, secret_ref, dsn_ciphertext, key_id,
				created_by_user_id, rotated_at, created_at, updated_at
			) VALUES ('v1180-diag-ro', 'mysql', 'diagnostic_ro', '0123456789abcdef0123456789abcdef', 'sealed-dummy', 'k1', ?, ?, ?, ?)
		`, adminID, now, now, now)
		if err != nil {
			t.Fatalf("seed db_diagnostic_credentials: %v", err)
		}
		diagCredID64, _ := credRes.LastInsertId()
		diagCredID := uint64(diagCredID64)

		seedDiagTarget := func(resID uint64, status string, lagMs *int64, lockWait *uint64, deadlocks *uint32) {
			t.Helper()
			mustExec(t, db, `
				INSERT INTO db_diagnostic_targets (
					resource_id, target_generation, engine, bound_host, bound_port, diag_credential_id,
					thresholds_json, enabled, created_by_user_id, created_at, updated_at
				) VALUES (?, 1, 'mysql', ?, ?, ?, '{}', 1, ?, ?, ?)
			`, resID, targetHost, targetPort, diagCredID, adminID, now, now)
			mustExec(t, db, `
				INSERT INTO db_diagnostic_snapshots (
					resource_id, target_generation, engine, server_flavor, captured_at, status,
					replication_lag_ms, max_lock_wait_ms, deadlock_delta, summary_json
				) VALUES (?, 1, 'mysql', 'mysql_80', ?, ?, ?, ?, ?, '{}')
			`, resID, now.Add(-5*time.Minute), status, lagMs, lockWait, deadlocks)
		}
		critLag := int64(5400)
		critLock := uint64(3200)
		critDeadlocks := uint32(4)
		warnLag := int64(1200)
		seedDiagTarget(prodTargetID, "critical", &critLag, &critLock, &critDeadlocks)
		seedDiagTarget(stgTargetID, "warning", &warnLag, nil, nil)
		seedDiagTarget(outsideTargetID, "healthy", nil, nil, nil)

		// Seed multi-snapshot slow-query series covering P2 #9 ranking semantics:
		//   digest_v1180_hot: single interval delta=42000 (rank #1)
		//   rank_A: 9000 then 1 => in-window sum 9001 (rank #2)
		//   rank_B: 20 then 20 => in-window sum 40 (rank #3)
		//   rank_C: 80000 baseline-only (delta=NULL) => ranked behind measured intervals (rank #4)
		mustExec(t, db, `
			INSERT INTO db_slow_query_snapshots (
				resource_id, target_generation, engine, captured_at, schema_name, digest, digest_text,
				count_star, total_latency_ms, avg_latency_ms, max_latency_ms, delta_total_latency_ms, full_scan_count
			) VALUES
				(?, 1, 'mysql', ?, 'crm', 'digest_v1180_hot', 'SELECT * FROM member_ext WHERE ext_1 = ?', 450, 128500.50, 285.56, 1420.00, 42000.00, 12),
				(?, 1, 'mysql', ?, 'crm', 'rank_A', 'SELECT * FROM orders WHERE tenant_id = ?', 100, 9000.00, 90.00, 500.00, 9000.00, 2),
				(?, 1, 'mysql', ?, 'crm', 'rank_A', 'SELECT * FROM orders WHERE tenant_id = ?', 101, 9001.00, 89.12, 500.00, 1.00, 2),
				(?, 1, 'mysql', ?, 'crm', 'rank_B', 'SELECT * FROM invoices WHERE status = ?', 10, 20.00, 2.00, 5.00, 20.00, 0),
				(?, 1, 'mysql', ?, 'crm', 'rank_B', 'SELECT * FROM invoices WHERE status = ?', 20, 40.00, 2.00, 5.00, 20.00, 0),
				(?, 1, 'mysql', ?, 'crm', 'rank_C', 'SELECT * FROM archive_logs WHERE id > ?', 800, 80000.00, 100.00, 900.00, NULL, 5)
		`,
			prodTargetID, now.Add(-10*time.Minute),
			prodTargetID, now.Add(-30*time.Minute),
			prodTargetID, now.Add(-20*time.Minute),
			prodTargetID, now.Add(-25*time.Minute),
			prodTargetID, now.Add(-15*time.Minute),
			prodTargetID, now.Add(-5*time.Minute),
		)

		// Seed 1 open DB incident on prodTargetID + 1 pending change.
		mustExec(t, db, `
			INSERT INTO incidents (
				incident_key, title, summary, severity, status, source, resource_id,
				scope_environment_id, scope_owner_id, triggered_at, created_at, updated_at
			) VALUES ('INC-V1180-DB1', 'High replication lag on CRM Prod MySQL', 'lag > 5s', 'p1', 'triggered', 'manual', ?, ?, ?, ?, ?, ?)
		`, prodTargetID, prodEnvID, ownerID, now, now, now)
		mustExec(t, db, `
			INSERT INTO change_requests (
				change_key, title, description, change_type, risk_level, status,
				scope_environment_id, scope_owner_id, spec_sha256, requester_user_id, created_at, updated_at
			) VALUES ('CHG-V1180-01', 'Pending schema index change', 'index', 'deployment', 'medium', 'pending_approval', ?, ?, ?, ?, ?, ?)
		`, stgEnvID, ownerID, bytes.Repeat([]byte{0xbb}, 32), editorID, now, now)

		// Anonymous -> 401.
		anonReq := httptest.NewRequest(http.MethodGet, "/ops/db-health-digest/preview", nil)
		anonRec := httptest.NewRecorder()
		router.ServeHTTP(anonRec, anonReq)
		if anonRec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous preview = %d, want 401", anonRec.Code)
		}

		// Personal machine token chmp_* -> 403 machine_scope_denied!
		pmtRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", adminToken, map[string]any{
			"name": "v1180-personal-mcp", "scopes": []string{"inventory:read"}, "lifetimeDays": 7,
		})
		if pmtRec.Code != http.StatusCreated {
			t.Fatalf("create personal machine token = %d %s", pmtRec.Code, pmtRec.Body.String())
		}
		var pmtResp model.MachineCredentialIssue
		_ = json.Unmarshal(pmtRec.Body.Bytes(), &pmtResp)
		pmtPreviewReq := httptest.NewRequest(http.MethodGet, "/ops/db-health-digest/preview", nil)
		pmtPreviewReq.Header.Set("Authorization", "Bearer "+pmtResp.Secret)
		pmtPreviewRec := httptest.NewRecorder()
		router.ServeHTTP(pmtPreviewRec, pmtPreviewReq)
		assertAPIErrorCode(t, pmtPreviewRec, http.StatusForbidden, "machine_scope_denied")

		// Invalid query parameter -> 400 validation_failed.
		badRec := doWave2JSON(t, router, http.MethodGet, "/ops/db-health-digest/preview?lookbackHours=999", viewerToken, nil)
		assertAPIErrorCode(t, badRec, http.StatusBadRequest, "validation_failed")

		// Unrestricted viewer -> 200 with all 3 targets, top degraded, top slow query, open DB incident, pending approvals.
		previewRec := doWave2JSON(t, router, http.MethodGet, "/ops/db-health-digest/preview?lookbackHours=24", viewerToken, nil)
		if previewRec.Code != http.StatusOK {
			t.Fatalf("viewer preview = %d %s", previewRec.Code, previewRec.Body.String())
		}
		if previewRec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", previewRec.Header().Get("Cache-Control"))
		}
		var summary model.DBHealthDigestSummary
		if err := json.Unmarshal(previewRec.Body.Bytes(), &summary); err != nil {
			t.Fatalf("decode digest preview: %v", err)
		}
		if summary.FleetHealth.TotalTargets != 3 || summary.FleetHealth.CriticalCount != 1 || summary.FleetHealth.WarningCount != 1 || summary.FleetHealth.HealthyCount != 1 {
			t.Fatalf("unexpected unrestricted fleetHealth: %+v", summary.FleetHealth)
		}
		if len(summary.TopDegradedTargets) != 2 || summary.TopDegradedTargets[0].ResourceID != prodTargetID {
			t.Fatalf("unexpected topDegradedTargets: %+v", summary.TopDegradedTargets)
		}
		if len(summary.TopSlowQueries) != 4 {
			t.Fatalf("unexpected topSlowQueries count = %d (%+v), want 4", len(summary.TopSlowQueries), summary.TopSlowQueries)
		}
		wantOrder := []string{"digest_v1180_hot", "rank_A", "rank_B", "rank_C"}
		for i, wantDigest := range wantOrder {
			if summary.TopSlowQueries[i].Digest != wantDigest {
				t.Fatalf("topSlowQueries[%d].Digest = %q, want %q (all=%+v)", i, summary.TopSlowQueries[i].Digest, wantDigest, summary.TopSlowQueries)
			}
		}
		if summary.TopSlowQueries[1].DeltaLatencyMs == nil || *summary.TopSlowQueries[1].DeltaLatencyMs != 9001.0 {
			t.Fatalf("rank_A window delta = %v, want 9001.0", summary.TopSlowQueries[1].DeltaLatencyMs)
		}
		if summary.TopSlowQueries[2].DeltaLatencyMs == nil || *summary.TopSlowQueries[2].DeltaLatencyMs != 40.0 {
			t.Fatalf("rank_B window delta = %v, want 40.0", summary.TopSlowQueries[2].DeltaLatencyMs)
		}
		if summary.TopSlowQueries[3].DeltaLatencyMs != nil {
			t.Fatalf("rank_C baseline-only delta = %v, want nil", *summary.TopSlowQueries[3].DeltaLatencyMs)
		}
		if summary.OpenIncidentsCount < 1 || summary.PendingApprovals.PendingChanges < 1 || summary.PendingApprovals.PendingDataExports < 1 {
			t.Fatalf("unexpected incident/approval counts: openInc=%d pending=%+v", summary.OpenIncidentsCount, summary.PendingApprovals)
		}
		if !strings.Contains(summary.MarkdownPreview, "CRM Production MySQL") || !strings.Contains(summary.MarkdownPreview, "digest_v1180") {
			t.Fatalf("markdownPreview missing critical target or slow digest: %s", summary.MarkdownPreview)
		}

		// P1 #1 regression: Scoped viewer (ownerID only) MUST NOT see outsideTargetID
		// AND MUST have whole-instance slow queries redacted from BOTH JSON and markdownPreview!
		scopedRec := doWave2JSON(t, router, http.MethodGet, "/ops/db-health-digest/preview", scopedViewerToken, nil)
		if scopedRec.Code != http.StatusOK {
			t.Fatalf("scoped viewer preview = %d %s", scopedRec.Code, scopedRec.Body.String())
		}
		var scopedSummary model.DBHealthDigestSummary
		_ = json.Unmarshal(scopedRec.Body.Bytes(), &scopedSummary)
		if scopedSummary.FleetHealth.TotalTargets != 2 || scopedSummary.FleetHealth.HealthyCount != 0 {
			t.Fatalf("scoped viewer leaked outside target: %+v", scopedSummary.FleetHealth)
		}
		if len(scopedSummary.TopSlowQueries) != 0 {
			t.Fatalf("scoped viewer leaked whole-instance topSlowQueries in JSON: %+v", scopedSummary.TopSlowQueries)
		}
		for _, forbidden := range []string{"digest_v1180", "rank_A", "member_ext", "Top Slow Query Fingerprints"} {
			if strings.Contains(scopedSummary.MarkdownPreview, forbidden) {
				t.Fatalf("scoped viewer markdownPreview leaked %q: %s", forbidden, scopedSummary.MarkdownPreview)
			}
		}

		// P1 #5 regression: Create scheduled db_health_digest job, trigger manually, simulate
		// Replica 1 claim + execute + lease expiry (crash before fenced completion) -> Replica 2
		// reclaim + fenced completion -> stale Replica 1 late completion rejected -> STRICTLY 1 outbox row!
		createJobRec := doWave2JSON(t, router, http.MethodPost, "/ops/schedules", adminToken, map[string]any{
			"name":       "Daily DB Health Digest",
			"jobKind":    "db_health_digest",
			"cronExpr":   "0 8 * * *",
			"timezone":   "UTC",
			"isGlobal":   true,
			"enabled":    true,
			"configJson": map[string]any{"lookbackHours": 24, "topLimit": 5},
		})
		if createJobRec.Code != http.StatusCreated {
			t.Fatalf("POST /ops/schedules (db_health_digest) = %d %s", createJobRec.Code, createJobRec.Body.String())
		}
		var createdJob model.ScheduledJob
		_ = json.Unmarshal(createJobRec.Body.Bytes(), &createdJob)

		trigRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/ops/schedules/%d/trigger", createdJob.ID), adminToken, nil)
		if trigRec.Code != http.StatusAccepted && trigRec.Code != http.StatusOK {
			t.Fatalf("POST /ops/schedules/%d/trigger = %d %s", createdJob.ID, trigRec.Code, trigRec.Body.String())
		}

		// Replica 1 claims the manual trigger run and executes in memory (NO outbox row committed yet).
		claimed1, err := schedRepo.ClaimDueJobs(context.Background(), "replica-1", 30*time.Second, 4)
		if err != nil || len(claimed1) != 1 {
			t.Fatalf("Replica 1 ClaimDueJobs = (%d, %v), want 1", len(claimed1), err)
		}
		res1 := schedExecutors.Execute(context.Background(), claimed1[0].Job)
		if !res1.Succeeded || res1.OutboxEvent == nil {
			t.Fatalf("Replica 1 Execute(db_health_digest) = %+v", res1)
		}
		var outboxDigestCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'db.health_digest'`).Scan(&outboxDigestCount); err != nil || outboxDigestCount != 0 {
			t.Fatalf("outbox count BEFORE fenced completion = %d err=%v, want 0 (must not commit before lease fence!)", outboxDigestCount, err)
		}

		// Simulate Replica 1 crash/stall until lease expires, then Replica 2 reclaims and completes with fence.
		mustExec(t, db, `
			UPDATE ops_scheduled_jobs
			SET claimable_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND),
			    lease_expires_at = DATE_SUB(UTC_TIMESTAMP(6), INTERVAL 5 SECOND)
			WHERE id = ?
		`, createdJob.ID)
		claimed2, err := schedRepo.ClaimDueJobs(context.Background(), "replica-2", 30*time.Second, 4)
		if err != nil || len(claimed2) != 1 || claimed2[0].ReclaimedPriorID == nil || *claimed2[0].ReclaimedPriorID != claimed1[0].RunID {
			t.Fatalf("Replica 2 reclaim ClaimDueJobs = (%+v, %v)", claimed2, err)
		}
		res2 := schedExecutors.Execute(context.Background(), claimed2[0].Job)
		if !res2.Succeeded || res2.OutboxEvent == nil {
			t.Fatalf("Replica 2 Execute(db_health_digest) = %+v", res2)
		}
		applied2, err := schedRepo.CompleteJobRunWithFence(context.Background(), service.ScheduledJobCompletionInput{
			JobID:       claimed2[0].Job.ID,
			RunID:       claimed2[0].RunID,
			LeaseToken:  claimed2[0].LeaseToken,
			RunStatus:   model.ScheduledJobRunStatusSucceeded,
			DurationMs:  15,
			SummaryJSON: res2.SummaryJSON,
			OutboxEvent: res2.OutboxEvent,
		})
		if err != nil || !applied2 {
			t.Fatalf("Replica 2 CompleteJobRunWithFence = (%v, %v), want (true, nil)", applied2, err)
		}

		// Stale Replica 1 wakes up late and attempts fenced completion -> MUST be rejected with zero extra outbox rows!
		applied1, err := schedRepo.CompleteJobRunWithFence(context.Background(), service.ScheduledJobCompletionInput{
			JobID:       claimed1[0].Job.ID,
			RunID:       claimed1[0].RunID,
			LeaseToken:  claimed1[0].LeaseToken,
			RunStatus:   model.ScheduledJobRunStatusSucceeded,
			DurationMs:  999,
			SummaryJSON: res1.SummaryJSON,
			OutboxEvent: res1.OutboxEvent,
		})
		if err != nil || applied1 {
			t.Fatalf("stale Replica 1 CompleteJobRunWithFence = (%v, %v), want (false, nil)", applied1, err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'db.health_digest'`).Scan(&outboxDigestCount); err != nil || outboxDigestCount != 1 {
			t.Fatalf("ops_event_outbox db.health_digest count after failover reclaim = %d err=%v, want strictly 1", outboxDigestCount, err)
		}

		if _, err := outboxWorker.ProcessOnce(context.Background()); err != nil {
			t.Fatalf("outboxWorker.ProcessOnce(db.health_digest): %v", err)
		}
		capturedMu.Lock()
		allSlack := strings.Join(capturedWebhooks["/slack"], "\n")
		allDing := strings.Join(capturedWebhooks["/dingtalk"], "\n")
		capturedMu.Unlock()
		if !strings.Contains(allSlack, "db.health_digest") || !strings.Contains(allSlack, "CRM Production MySQL") {
			t.Fatalf("Slack digest delivery missing expected content: %s", allSlack)
		}
		if !strings.Contains(allDing, "CRM Production MySQL") || !strings.Contains(allDing, "https://console.v1180.example") {
			t.Fatalf("DingTalk digest delivery missing expected content: %s", allDing)
		}
	})

	// =========================================================================
	// Pillar 3: Live MySQL 8 PII Auto-Discovery Enriched with schema_catalog_notes
	//           + One-Click Masking for unconfigured_blocked Columns
	// =========================================================================
	t.Run("PII auto-discovery with Data Dictionary notes and one-click unconfigured masking", func(t *testing.T) {
		// Annotate cryptic columns ext_1 and c_val via Data Dictionary API.
		for _, note := range []map[string]any{
			{
				"resourceId": stgTargetID, "database": liveDemoDB, "schema": "",
				"table": "member_ext", "column": "ext_1",
				"businessNote": "用户手机号（实名联系）", "tags": []string{"contact"},
			},
			{
				"resourceId": stgTargetID, "database": liveDemoDB, "schema": "",
				"table": "member_ext", "column": "c_val",
				"businessNote": "会员扩展标识", "tags": []string{"PII"},
			},
		} {
			rec := doWave2JSON(t, router, http.MethodPut, "/schema-catalog/notes", editorToken, note)
			if rec.Code != http.StatusOK {
				t.Fatalf("PUT /schema-catalog/notes = %d %s", rec.Code, rec.Body.String())
			}
		}

		discRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/discover", adminToken, map[string]any{
			"targetResourceId": stgTargetID, "databaseName": liveDemoDB,
		})
		if discRec.Code != http.StatusOK {
			t.Fatalf("POST /admin/query-disclosure-policies/discover = %d %s", discRec.Code, discRec.Body.String())
		}
		var disc model.DisclosureDiscoveryResponse
		if err := json.Unmarshal(discRec.Body.Bytes(), &disc); err != nil {
			t.Fatalf("decode discover response: %v", err)
		}
		if disc.Summary.ExposedRawCount != 1 || disc.Summary.UnconfiguredBlocked != 2 || disc.Summary.BusinessNoteMatched != 2 {
			t.Fatalf("unexpected discovery summary: %+v", disc.Summary)
		}
		byCol := map[string]model.DisclosureDiscoveryItem{}
		for _, it := range disc.Items {
			byCol[it.ColumnName] = it
		}
		if _, found := byCol["plain_code"]; found {
			t.Fatalf("plain_code must not be flagged as sensitive: %+v", byCol["plain_code"])
		}
		ext1 := byCol["ext_1"]
		if ext1.RuleID != dataclassification.RulePIIPhone || ext1.MatchSource != dataclassification.MatchSourceBusinessNote ||
			ext1.PolicyState != model.DisclosureDiscoveryStateUnconfiguredBlocked || !ext1.Actionable ||
			ext1.BusinessNote != "用户手机号（实名联系）" {
			t.Fatalf("unexpected ext_1 discovery item: %+v", ext1)
		}
		cVal := byCol["c_val"]
		if cVal.RuleID != dataclassification.RulePIITagged || cVal.MatchSource != dataclassification.MatchSourceTag ||
			cVal.PolicyState != model.DisclosureDiscoveryStateUnconfiguredBlocked || !cVal.Actionable ||
			len(cVal.Tags) != 1 || cVal.Tags[0] != "PII" {
			t.Fatalf("unexpected c_val discovery item: %+v", cVal)
		}
		emailItem := byCol["email"]
		if emailItem.PolicyState != model.DisclosureDiscoveryStateExposedRaw || emailItem.CurrentPolicyID == nil {
			t.Fatalf("unexpected email discovery item: %+v", emailItem)
		}

		// Stale expectedScanSha256 (wrong digest) MUST fail with 409 disclosure_discovery_stale!
		staleRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
			"targetResourceId":   stgTargetID,
			"databaseName":       liveDemoDB,
			"expectedScanSha256": strings.Repeat("a", 64),
			"items": []map[string]any{
				{"objectName": "member_ext", "columnName": "ext_1", "action": "mask"},
			},
		})
		assertAPIErrorCode(t, staleRec, http.StatusConflict, "disclosure_discovery_stale")

		// P2 #8 regression: Real same-rule dictionary edit (phone note -> generic note + phone tag;
		// ruleId remains pii_phone) MUST invalidate disc.ScanSHA256 and return 409 disclosure_discovery_stale
		// with ZERO policy write!
		editNoteRec := doWave2JSON(t, router, http.MethodPut, "/schema-catalog/notes", editorToken, map[string]any{
			"resourceId": stgTargetID, "database": liveDemoDB, "schema": "",
			"table": "member_ext", "column": "ext_1",
			"businessNote": "客户联系扩展字段", "tags": []string{"phone"},
		})
		if editNoteRec.Code != http.StatusOK {
			t.Fatalf("PUT /schema-catalog/notes (same-rule drift) = %d %s", editNoteRec.Code, editNoteRec.Body.String())
		}
		driftRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
			"targetResourceId":   stgTargetID,
			"databaseName":       liveDemoDB,
			"expectedScanSha256": disc.ScanSHA256,
			"items": []map[string]any{
				{"objectName": "member_ext", "columnName": "ext_1", "action": "mask"},
			},
		})
		assertAPIErrorCode(t, driftRec, http.StatusConflict, "disclosure_discovery_stale")
		var driftedRowCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM query_result_disclosure_policies WHERE target_resource_id = ? AND database_name = ? AND object_name = 'member_ext' AND column_name = 'ext_1'`, stgTargetID, liveDemoDB).Scan(&driftedRowCount); err != nil || driftedRowCount != 0 {
			t.Fatalf("same-rule stale apply must not insert policy row: count=%d err=%v", driftedRowCount, err)
		}

		// Re-scan after dictionary edit to get the current scanSha256, then bulk apply!
		rescanRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/discover", adminToken, map[string]any{
			"targetResourceId": stgTargetID, "databaseName": liveDemoDB,
		})
		if rescanRec.Code != http.StatusOK {
			t.Fatalf("re-scan discover = %d %s", rescanRec.Code, rescanRec.Body.String())
		}
		var freshDisc model.DisclosureDiscoveryResponse
		if err := json.Unmarshal(rescanRec.Body.Bytes(), &freshDisc); err != nil {
			t.Fatalf("decode re-scan discover: %v", err)
		}
		if freshDisc.ScanSHA256 == disc.ScanSHA256 {
			t.Fatal("expected same-rule dictionary edit to change scanSha256")
		}

		// Bulk apply: one-click mask ext_1 & c_val (unconfigured_blocked, policyId omitted/0) + tighten email (exposed_raw)!
		applyRec := doWave2JSON(t, router, http.MethodPost, "/admin/query-disclosure-policies/apply-suggestions", adminToken, map[string]any{
			"targetResourceId":   stgTargetID,
			"databaseName":       liveDemoDB,
			"expectedScanSha256": freshDisc.ScanSHA256,
			"items": []map[string]any{
				{"objectName": "member_ext", "columnName": "ext_1", "action": "mask"},
				{"objectName": "member_ext", "columnName": "c_val", "action": "tighten_to_masked"},
				{"policyId": *emailItem.CurrentPolicyID, "objectName": "member_ext", "columnName": "email", "action": "tighten_to_masked"},
			},
		})
		if applyRec.Code != http.StatusOK {
			t.Fatalf("POST /admin/query-disclosure-policies/apply-suggestions = %d %s", applyRec.Code, applyRec.Body.String())
		}
		var applyResp model.DisclosureDiscoveryApplyResponse
		_ = json.Unmarshal(applyRec.Body.Bytes(), &applyResp)
		if applyResp.CreatedMaskedCount != 2 || applyResp.UpdatedToMaskedCount != 1 || applyResp.TotalTightenedCount != 3 {
			t.Fatalf("unexpected apply response: %+v", applyResp)
		}

		// Verify DB truth: ext_1, c_val, email are all masked_no_copy in query_result_disclosure_policies!
		for _, col := range []string{"ext_1", "c_val", "email"} {
			var mode string
			if err := db.QueryRow(`
				SELECT mode FROM query_result_disclosure_policies
				WHERE target_resource_id = ? AND database_name = ? AND schema_name = '' AND object_name = 'member_ext' AND column_name = ?
			`, stgTargetID, liveDemoDB, col).Scan(&mode); err != nil || mode != string(model.ResultDisclosureMaskedNoCopy) {
				t.Fatalf("column %s policy mode = %q err=%v, want masked_no_copy", col, mode, err)
			}
		}

		// Verify audit row recorded createdMaskedCount.
		var applyAuditChanges string
		if err := db.QueryRow(`SELECT changes FROM audit_events WHERE event_type = 'query.disclosure.discovery.applied' ORDER BY id DESC LIMIT 1`).Scan(&applyAuditChanges); err != nil {
			t.Fatalf("lookup discovery.applied audit: %v", err)
		}
		if !strings.Contains(applyAuditChanges, `"createdMaskedCount"`) {
			t.Fatalf("discovery.applied audit missing createdMaskedCount: %s", applyAuditChanges)
		}

		// P1 #6 regression: >2,000 column notes in schema_catalog_notes MUST NOT be silently truncated!
		t.Run("batched column notes fetch retrieves note 2001+ without silent truncation", func(t *testing.T) {
			const bulkDB = "ch_v1180_bulk_notes"
			txBulk, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatalf("begin bulk notes tx: %v", err)
			}
			stmt, err := txBulk.Prepare(`
				INSERT INTO schema_catalog_notes (
					resource_id, database_name, schema_name, table_name, column_name,
					business_note, tags_json, updated_by_user_id, created_at, updated_at
				) VALUES (?, ?, '', ?, ?, ?, ?, ?, NOW(6), NOW(6))
			`)
			if err != nil {
				_ = txBulk.Rollback()
				t.Fatalf("prepare bulk notes insert: %v", err)
			}
			tables := make([]string, 0, 10)
			for ti := 1; ti <= 10; ti++ {
				tbl := fmt.Sprintf("bulk_tbl_%02d", ti)
				tables = append(tables, tbl)
				for ci := 1; ci <= 201; ci++ {
					col := fmt.Sprintf("c_%03d", ci)
					tagsJSON := `["analytics"]`
					noteText := "regular metric"
					if ti == 10 && ci == 201 {
						tagsJSON = `["PII"]`
						noteText = "late column 2010"
					}
					if _, err := stmt.Exec(stgTargetID, bulkDB, tbl, col, noteText, tagsJSON, editorID); err != nil {
						_ = stmt.Close()
						_ = txBulk.Rollback()
						t.Fatalf("insert bulk note %s.%s: %v", tbl, col, err)
					}
				}
			}
			_ = stmt.Close()
			if err := txBulk.Commit(); err != nil {
				t.Fatalf("commit bulk notes tx: %v", err)
			}

			gotNotes, err := dataDictRepo.ListColumnNotesByScope(context.Background(), stgTargetID, bulkDB, "", tables)
			if err != nil {
				t.Fatalf("ListColumnNotesByScope(>2000 notes): %v", err)
			}
			if len(gotNotes) != 2010 {
				t.Fatalf("ListColumnNotesByScope returned %d notes, want 2010 (no 2000-row truncation!)", len(gotNotes))
			}
			var found2010 bool
			for _, n := range gotNotes {
				if n.Table == "bulk_tbl_10" && n.Column == "c_201" {
					found2010 = true
					m, hit := dataclassification.Classify(dataclassification.ColumnMetadata{
						TableName: n.Table, ColumnName: n.Column, DataType: "varchar(64)",
						BusinessNote: n.BusinessNote, Tags: n.Tags,
					})
					if !hit || m.RuleID != dataclassification.RulePIITagged || m.MatchSource != dataclassification.MatchSourceTag {
						t.Fatalf("note #2010 classification = (%+v, %v), want pii_annotated/tag", m, hit)
					}
				}
			}
			if !found2010 {
				t.Fatal("note #2010 (bulk_tbl_10.c_201) missing from ListColumnNotesByScope output")
			}
		})
	})
}
