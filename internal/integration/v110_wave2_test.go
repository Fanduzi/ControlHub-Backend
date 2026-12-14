//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/migrations"
)

func mustExecResult(t *testing.T, db *sql.DB, q string, args ...any) sql.Result {
	t.Helper()
	res, err := db.Exec(q, args...)
	if err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
	return res
}

func TestV110Wave2_Migration00064GuardedDown(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w2_down_guard")
	adminID := insertAuthzTestUser(t, db, "v110-guard-admin@example.com", "admin")

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}

	assertDownBlocked := func(label, wantSubstr string) {
		t.Helper()
		err := goose.DownTo(db, ".", 63)
		if err == nil {
			t.Fatalf("%s: expected guard_v110_down to refuse downgrade to 63", label)
		}
		if !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("%s: unexpected downgrade error: %v (want %q)", label, err, wantSubstr)
		}
	}

	var envID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments ORDER BY id ASC LIMIT 1`).Scan(&envID); err != nil {
		t.Fatalf("select env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("select owner: %v", err)
	}
	teamRes := mustExecResult(t, db, `INSERT INTO teams (slug, name, description, created_at, updated_at) VALUES ('v110-guard-team', 'V110 Guard Team', '', UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))`)
	teamID, _ := teamRes.LastInsertId()

	res, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		Name: "v110-guard-db", ResourceType: "database_instance",
		EnvironmentID: envID, OwnerID: ownerID, LifecycleStatus: "active",
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}
	credRes := mustExecResult(t, db, `
		INSERT INTO db_execution_credentials (
			name, resource_id, engine, bound_host, bound_port,
			allowed_databases_json, allowed_modes_json, max_dml_rows_per_change,
			secret_ref, dsn_ciphertext, key_id, enabled, version, policy_version,
			created_by_user_id, rotated_at, created_at, updated_at
		) VALUES (
			'v110-guard-cred', ?, 'mysql', '10.0.0.5', 3306,
			JSON_ARRAY('appdb'), JSON_ARRAY('mysql_inplace'), 1000,
			'0123456789abcdef0123456789abcdef', 'cv1.k1.ct', 'k1', 1, 1, 1,
			?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, res.ID, adminID)
	credID, _ := credRes.LastInsertId()

	mpRes := mustExecResult(t, db, `
		INSERT INTO machine_principals (name, created_by_user_id, owner_user_id, owner_authorization_version, created_at)
		VALUES ('v110-guard-mp', ?, ?, 1, UTC_TIMESTAMP(6))
	`, adminID, adminID)
	mpID, _ := mpRes.LastInsertId()

	// 1. Seed full chain: pipeline -> stage -> stage_target -> integration -> revision -> delivery -> run -> child change -> run_target
	pipeRes := mustExecResult(t, db, `
		INSERT INTO sql_rollout_pipelines (name, description, owning_team_id, enabled, version, created_by_user_id, created_at, updated_at)
		VALUES ('guard-pipe', '', ?, 1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, teamID, adminID)
	pipeID, _ := pipeRes.LastInsertId()

	stageRes := mustExecResult(t, db, `
		INSERT INTO sql_rollout_pipeline_stages (pipeline_id, stage_ordinal, name, stage_mode, require_stage_approval, created_at)
		VALUES (?, 1, 'dev', 'sequential', 1, UTC_TIMESTAMP(6))
	`, pipeID)
	stageID, _ := stageRes.LastInsertId()

	mustExec(t, db, `
		INSERT INTO sql_rollout_pipeline_stage_targets (
			stage_id, target_ordinal, target_resource_id, database_name, schema_name,
			canonical_db_key, exec_credential_id, execution_mode, created_at
		) VALUES (?, 1, ?, 'appdb', '', 'appdb', ?, 'mysql_inplace', UTC_TIMESTAMP(6))
	`, stageID, res.ID, credID)

	intRes := mustExecResult(t, db, `
		INSERT INTO gitops_sql_integrations (
			name, integration_key, provider, repo_full_name, sql_path_prefix,
			default_pipeline_id, default_team_id, secret_sha256, secret_ciphertext, secret_key_id,
			enabled, version, created_by_user_id, rotated_at, created_at, updated_at
		) VALUES (
			'guard-int', 'chgo_guard_key', 'github_actions', 'acme/orders', 'migrations/',
			?, ?, REPEAT('a', 64), 'cv1.k1.ct', 'k1',
			1, 1, ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, pipeID, teamID, adminID)
	intID, _ := intRes.LastInsertId()

	revRes := mustExecResult(t, db, `
		INSERT INTO gitops_sql_revisions (
			revision_key, integration_id, owning_team_id, status,
			git_repo, git_branch, git_commit_sha, git_file_path,
			sql_dialect, sql_text, sql_sha256, lint_summary_json,
			status_writeback_state, version, created_at, updated_at
		) VALUES (
			'GSR-GUARD-1', ?, ?, 'pending_adoption',
			'acme/orders', 'main', REPEAT('a', 40), 'migrations/001.sql',
			'mysql', 'SELECT 1', REPEAT('b', 64), JSON_OBJECT('statementCount', 1),
			'skipped', 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, intID, teamID)
	revID, _ := revRes.LastInsertId()

	mustExec(t, db, `
		INSERT INTO gitops_sql_deliveries (integration_id, delivery_id, payload_sha256, revision_id, outcome, created_at)
		VALUES (?, 'del-guard-1', REPEAT('c', 64), ?, 'ingested', UTC_TIMESTAMP(6))
	`, intID, revID)

	runRes := mustExecResult(t, db, `
		INSERT INTO sql_rollout_runs (
			run_key, pipeline_id, owning_team_id, title, description,
			change_type, risk_level, sql_text, sql_sha256, source_kind,
			gitops_revision_id, status, current_stage_ordinal, stage_count,
			created_by_user_id, version, created_at, updated_at
		) VALUES (
			'ROL-GUARD-1', ?, ?, 'Guard Run', '',
			'database_ddl', 'low', 'SELECT 1', REPEAT('b', 64), 'gitops_pr',
			?, 'draft', 1, 1, ?, 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, pipeID, teamID, revID, adminID)
	runID, _ := runRes.LastInsertId()

	crRes := mustExecResult(t, db, `
		INSERT INTO change_requests (
			change_key, title, description, change_type, execution_kind, risk_level, status,
			scope_environment_id, spec_sha256, requester_user_id, actor_machine_principal_id,
			version, created_at, updated_at
		) VALUES (
			'CHG-V110-GUARD', 'Guard Change', '', 'database_ddl', 'managed_sql', 'low', 'draft',
			?, UNHEX(REPEAT('d', 64)), ?, ?, 1, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6)
		)
	`, envID, adminID, mpID)
	crID, _ := crRes.LastInsertId()

	mustExec(t, db, `
		INSERT INTO sql_rollout_run_targets (
			rollout_run_id, stage_ordinal, stage_name, stage_mode, target_ordinal,
			target_resource_id, database_name, schema_name, canonical_db_key,
			exec_credential_id, execution_mode, change_request_id, created_at, updated_at
		) VALUES (?, 1, 'dev', 'sequential', 1, ?, 'appdb', '', 'appdb', ?, 'mysql_inplace', ?, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, runID, res.ID, credID, crID)

	mustExec(t, db, `
		INSERT INTO change_sql_prechecks (
			change_request_id, change_spec_sha256, engine, sql_text, sql_sha256, statement_count, risk_level,
			has_critical_findings, findings_json, live_check_status,
			created_by_user_id, actor_machine_principal_id, created_at
		) VALUES (?, REPEAT('d', 64), 'mysql', 'SELECT 1', REPEAT('e', 64), 1, 'low', 0, JSON_ARRAY(), 'not_requested', ?, ?, UTC_TIMESTAMP(6))
	`, crID, adminID, mpID)

	mustExec(t, db, `
		INSERT INTO query_access_requests (
			kind, target_resource_id, requester_user_id, actor_machine_principal_id,
			status, reason, requested_duration_minutes, created_at, updated_at
		) VALUES ('target_access', ?, ?, ?, 'pending', 'guard reason', 60, UTC_TIMESTAMP(6), UTC_TIMESTAMP(6))
	`, res.ID, adminID, mpID)

	// Unwind in exact reverse guard order, proving EVERY guard branch blocks with SQLSTATE 45000!
	assertDownBlocked("sql_rollout_run_targets", "sql_rollout_run_targets")
	mustExec(t, db, `DELETE FROM sql_rollout_run_targets`)

	assertDownBlocked("sql_rollout_runs", "sql_rollout_runs")
	mustExec(t, db, `DELETE FROM sql_rollout_runs`)

	assertDownBlocked("gitops_sql_deliveries", "gitops_sql_deliveries")
	mustExec(t, db, `DELETE FROM gitops_sql_deliveries`)

	assertDownBlocked("gitops_sql_revisions", "gitops_sql_revisions")
	mustExec(t, db, `DELETE FROM gitops_sql_revisions`)

	assertDownBlocked("gitops_sql_integrations", "gitops_sql_integrations")
	mustExec(t, db, `DELETE FROM gitops_sql_integrations`)

	assertDownBlocked("sql_rollout_pipeline_stage_targets", "sql_rollout_pipeline_stage_targets")
	mustExec(t, db, `DELETE FROM sql_rollout_pipeline_stage_targets`)

	assertDownBlocked("sql_rollout_pipeline_stages", "sql_rollout_pipeline_stages")
	mustExec(t, db, `DELETE FROM sql_rollout_pipeline_stages`)

	assertDownBlocked("sql_rollout_pipelines", "sql_rollout_pipelines")
	mustExec(t, db, `DELETE FROM sql_rollout_pipelines`)

	assertDownBlocked("query_access_requests.actor_machine_principal_id", "query_access_requests.actor_machine_principal_id")
	mustExec(t, db, `UPDATE query_access_requests SET actor_machine_principal_id = NULL`)

	assertDownBlocked("change_sql_prechecks.actor_machine_principal_id", "change_sql_prechecks.actor_machine_principal_id")
	mustExec(t, db, `UPDATE change_sql_prechecks SET actor_machine_principal_id = NULL`)

	assertDownBlocked("change_requests.actor_machine_principal_id", "change_requests.actor_machine_principal_id")
	mustExec(t, db, `UPDATE change_requests SET actor_machine_principal_id = NULL`)

	// Clean downgrade 64 -> 63 must now succeed and remove all 8 tables + 3 columns.
	if err := goose.DownTo(db, ".", 63); err != nil {
		t.Fatalf("clean DownTo(63) failed: %v", err)
	}
	for _, tbl := range []string{
		"sql_rollout_run_targets", "sql_rollout_runs", "gitops_sql_deliveries",
		"gitops_sql_revisions", "gitops_sql_integrations",
		"sql_rollout_pipeline_stage_targets", "sql_rollout_pipeline_stages", "sql_rollout_pipelines",
	} {
		if tableExists(t, db, tbl) {
			t.Fatalf("expected table %s dropped after DownTo(63)", tbl)
		}
	}
	for _, tbl := range []string{"change_requests", "change_sql_prechecks", "query_access_requests"} {
		if columnExists(t, db, tbl, "actor_machine_principal_id") {
			t.Fatalf("expected %s.actor_machine_principal_id dropped after DownTo(63)", tbl)
		}
	}

	// Clean re-upgrade 63 -> 64 must restore cleanly.
	if err := goose.UpTo(db, ".", 64); err != nil {
		t.Fatalf("clean UpTo(64) failed: %v", err)
	}
}

func TestV110Wave2_GitOpsWebhookAdoptionAndVault10(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w2_gitops")
	adminEmail := "v110-gitops-admin@example.com"
	editorAEmail := "v110-gitops-editor-a@example.com"
	editorBEmail := "v110-gitops-editor-b@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	editorAID := insertAuthzTestUser(t, db, editorAEmail, "editor")
	editorBID := insertAuthzTestUser(t, db, editorBEmail, "editor")

	var stgEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("find non-prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	// Mock commit status API (verifies auth header + zero raw SQL leak).
	var (
		statusMu       sync.Mutex
		statusAuth     string
		statusPath     string
		statusPayloads []string
	)
	statusSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		statusMu.Lock()
		statusAuth = r.Header.Get("Authorization")
		statusPath = r.URL.Path
		statusPayloads = append(statusPayloads, string(b))
		statusMu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"state":"success"}`))
	}))
	defer statusSrv.Close()

	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	key1 := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   key1,
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
			WorkerEnabled: false,
		},
	})
	defer parts.Close()
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	// Inject a test commit-status client that forwards to our mock TLS server.
	if gs, ok := deps.GitOpsSQLService.(*service.GitOpsSQLService); ok {
		gs.WithStatusClient(testStatusClient{client: statusSrv.Client()})
	}
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")

	// Create Team A & Team B; scope editorA to Team A and editorB to Team B.
	teamARes := doWave2JSON(t, router, http.MethodPost, "/admin/teams", adminToken, map[string]any{
		"slug": "v110-team-a", "name": "Team A",
	})
	if teamARes.Code != http.StatusCreated {
		t.Fatalf("create team A: %d %s", teamARes.Code, teamARes.Body.String())
	}
	var teamA struct{ ID uint64 }
	_ = json.Unmarshal(teamARes.Body.Bytes(), &teamA)

	teamBRes := doWave2JSON(t, router, http.MethodPost, "/admin/teams", adminToken, map[string]any{
		"slug": "v110-team-b", "name": "Team B",
	})
	if teamBRes.Code != http.StatusCreated {
		t.Fatalf("create team B: %d %s", teamBRes.Code, teamBRes.Body.String())
	}
	var teamB struct{ ID uint64 }
	_ = json.Unmarshal(teamBRes.Body.Bytes(), &teamB)

	for _, pair := range []struct {
		teamID uint64
		userID uint64
	}{{teamA.ID, editorAID}, {teamB.ID, editorBID}} {
		if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", pair.teamID, pair.userID), adminToken, map[string]any{"role": "member"}); rec.Code != http.StatusOK {
			t.Fatalf("add team member: %d %s", rec.Code, rec.Body.String())
		}
		if rec := doWave2JSON(t, router, http.MethodPatch, fmt.Sprintf("/admin/users/%d", pair.userID), adminToken, map[string]any{"accessMode": "scoped"}); rec.Code != http.StatusOK {
			t.Fatalf("scope user: %d %s", rec.Code, rec.Body.String())
		}
	}
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamA.ID), adminToken, map[string]any{
		"scopes": []map[string]any{{"environmentId": stgEnvID, "ownerId": ownerID}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("set team A scopes: %d %s", rec.Code, rec.Body.String())
	}

	editorAToken := mustLogin(t, router, editorAEmail, "secret123")
	editorBToken := mustLogin(t, router, editorBEmail, "secret123")

	// Seed a non-prod MySQL CI + exec credential + default pipeline for Team A.
	ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": "v110-gitops-dev-db", "displayName": "GitOps Dev DB",
		"environmentId": stgEnvID, "ownerId": ownerID,
		"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": "10.0.0.10", "port": 3306},
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("create CI: %d %s", ciRec.Code, ciRec.Body.String())
	}
	var devCI model.Resource
	_ = json.Unmarshal(ciRec.Body.Bytes(), &devCI)

	credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
		"name": "v110-gitops-dev-rw", "resourceId": devCI.ID, "engine": "mysql",
		"allowedDatabases": []string{"orders"}, "allowedModes": []string{"mysql_inplace"},
		"dsn": "rw:secret@tcp(10.0.0.10:3306)/orders?tls=true",
	})
	if credRec.Code != http.StatusCreated {
		t.Fatalf("create exec cred: %d %s", credRec.Code, credRec.Body.String())
	}
	var devCred model.DBExecCredential
	_ = json.Unmarshal(credRec.Body.Bytes(), &devCred)

	pipeRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollout-pipelines", editorAToken, map[string]any{
		"name": "Team A Standard DDL", "owningTeamId": teamA.ID,
		"stages": []map[string]any{{
			"stageOrdinal": 1, "name": "dev", "stageMode": "sequential", "requireStageApproval": true,
			"targets": []map[string]any{{
				"targetOrdinal": 1, "targetResourceId": devCI.ID, "databaseName": "orders",
				"execCredentialId": devCred.ID, "executionMode": "mysql_inplace",
			}},
		}},
	})
	if pipeRec.Code != http.StatusCreated {
		t.Fatalf("create pipeline: %d %s", pipeRec.Code, pipeRec.Body.String())
	}
	var pipe model.SQLRolloutPipeline
	_ = json.Unmarshal(pipeRec.Body.Bytes(), &pipe)

	// Create Vault #10 GitOps SQL integration with status token + pinned HTTPS status API URL.
	const statusTok = "ghp_v110_commit_status_secret"
	intRec := doWave2JSON(t, router, http.MethodPost, "/admin/gitops-sql-integrations", adminToken, map[string]any{
		"name": "Orders GitHub SQL", "provider": "github_actions",
		"repoFullName": "acme/orders", "sqlPathPrefix": "migrations/",
		"defaultTeamId": teamA.ID, "defaultPipelineId": pipe.ID,
		"statusToken": statusTok, "allowedStatusApiBaseUrl": statusSrv.URL,
	})
	if intRec.Code != http.StatusCreated {
		t.Fatalf("create gitops integration: %d %s", intRec.Code, intRec.Body.String())
	}
	var issued model.GitOpsSQLIntegrationIssueResponse
	_ = json.Unmarshal(intRec.Body.Bytes(), &issued)
	if issued.WebhookSecret == "" || !issued.Integration.HasStatusToken || strings.Contains(intRec.Body.String(), statusTok) {
		t.Fatalf("unexpected integration issue response (must hide statusToken): %s", intRec.Body.String())
	}

	// Verify /admin/gitops-sql/rewrap + /admin/security/kms-status report 10/10 tables.
	rewrapRec := doWave2JSON(t, router, http.MethodPost, "/admin/gitops-sql/rewrap", adminToken, map[string]any{})
	if rewrapRec.Code != http.StatusOK {
		t.Fatalf("rewrap gitops-sql = %d %s", rewrapRec.Code, rewrapRec.Body.String())
	}
	kmsRec := doBearer(t, router, http.MethodGet, "/admin/security/kms-status", adminToken)
	var kmsSt model.KMSStatusResponse
	_ = json.Unmarshal(kmsRec.Body.Bytes(), &kmsSt)
	if len(kmsSt.Tables) != 10 {
		t.Fatalf("expected 10 Vault tables in kms-status, got %d", len(kmsSt.Tables))
	}

	signBody := func(secret string, b []byte) string {
		m := hmac.New(sha256.New, []byte(secret))
		_, _ = m.Write(b)
		return "sha256=" + hex.EncodeToString(m.Sum(nil))
	}
	sendWebhook := func(secret, deliveryID string, body []byte, contentEncoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, issued.Integration.WebhookPath, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitOps-Delivery", deliveryID)
		req.Header.Set("X-Hub-Signature-256", signBody(secret, body))
		if contentEncoding != "" {
			req.Header.Set("Content-Encoding", contentEncoding)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	const sentinelSQL = "ALTER TABLE orders ADD COLUMN secret_marker_col VARCHAR(64) NULL"
	commitSHA := strings.Repeat("1", 40)
	payloadBytes, _ := json.Marshal(map[string]any{
		"repoFullName": "acme/orders", "branch": "feat/add-col", "commitSha": commitSHA,
		"prNumber": 77, "prUrl": "https://github.com/acme/orders/pull/77",
		"filePath": "migrations/20261214_add_col.sql", "sqlDialect": "mysql", "sql": sentinelSQL,
	})

	// Gzip -> 415; Bad sig -> 401; Path traversal -> 400.
	if rec := sendWebhook(issued.WebhookSecret, "del-gz", payloadBytes, "gzip"); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("gzip webhook = %d, want 415", rec.Code)
	}
	if rec := sendWebhook("wrong-secret", "del-bad", payloadBytes, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad sig webhook = %d, want 401", rec.Code)
	}
	travBytes, _ := json.Marshal(map[string]any{
		"repoFullName": "acme/orders", "branch": "feat/evil", "commitSha": commitSHA,
		"filePath": "migrations/../etc/evil.sql", "sqlDialect": "mysql", "sql": sentinelSQL,
	})
	if rec := sendWebhook(issued.WebhookSecret, "del-trav", travBytes, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal path webhook = %d, want 400", rec.Code)
	}

	// Valid webhook ingests immutable revision + enqueues gitops.sql_pr.ingested outbox + writes sanitized commit status.
	okRec := sendWebhook(issued.WebhookSecret, "del-001", payloadBytes, "")
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid webhook = %d %s", okRec.Code, okRec.Body.String())
	}
	var receipt model.GitOpsSQLWebhookReceiptResponse
	_ = json.Unmarshal(okRec.Body.Bytes(), &receipt)
	if receipt.Duplicate || receipt.RevisionID == 0 || receipt.StatusWritebackState != model.GitOpsStatusWritebackSucceeded {
		t.Fatalf("unexpected webhook receipt: %+v", receipt)
	}

	statusMu.Lock()
	if statusAuth != "Bearer "+statusTok || !strings.Contains(statusPath, commitSHA) || len(statusPayloads) != 1 || strings.Contains(statusPayloads[0], sentinelSQL) {
		t.Fatalf("status writeback invalid or leaked SQL: auth=%q path=%q payloads=%v", statusAuth, statusPath, statusPayloads)
	}
	statusMu.Unlock()

	var outboxCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = 'gitops.sql_pr.ingested'`).Scan(&outboxCnt); err != nil || outboxCnt != 1 {
		t.Fatalf("expected 1 gitops.sql_pr.ingested outbox row, got %d err=%v", outboxCnt, err)
	}

	// Replay same delivery_id with identical payload -> 200 duplicate:true; with modified payload -> 409 conflict!
	dupRec := sendWebhook(issued.WebhookSecret, "del-001", payloadBytes, "")
	if dupRec.Code != http.StatusOK {
		t.Fatalf("duplicate webhook = %d %s", dupRec.Code, dupRec.Body.String())
	}
	var dupResp model.GitOpsSQLWebhookReceiptResponse
	_ = json.Unmarshal(dupRec.Body.Bytes(), &dupResp)
	if !dupResp.Duplicate || dupResp.RevisionID != receipt.RevisionID {
		t.Fatalf("expected idempotent duplicate for revision %d, got %+v", receipt.RevisionID, dupResp)
	}
	altPayload, _ := json.Marshal(map[string]any{
		"repoFullName": "acme/orders", "branch": "feat/add-col", "commitSha": commitSHA,
		"filePath": "migrations/20261214_add_col.sql", "sqlDialect": "mysql", "sql": "ALTER TABLE orders ADD COLUMN other_col INT NULL",
	})
	if confRec := sendWebhook(issued.WebhookSecret, "del-001", altPayload, ""); confRec.Code != http.StatusConflict || !strings.Contains(confRec.Body.String(), `"gitops_webhook_delivery_conflict"`) {
		t.Fatalf("conflicting replay = %d %s, want 409 gitops_webhook_delivery_conflict", confRec.Code, confRec.Body.String())
	}

	// Concurrent identical deliveries (P1 #6): all must receive 200 with the same winning revisionId
	// (exactly 1 duplicate=false, rest duplicate=true) and ZERO false 409 conflicts!
	const concN = 6
	type concResult struct {
		code    int
		receipt model.GitOpsSQLWebhookReceiptResponse
		body    string
	}
	concCh := make(chan concResult, concN)
	var concWG sync.WaitGroup
	for range concN {
		concWG.Add(1)
		go func() {
			defer concWG.Done()
			rec := sendWebhook(issued.WebhookSecret, "del-concurrent-001", payloadBytes, "")
			var r model.GitOpsSQLWebhookReceiptResponse
			_ = json.Unmarshal(rec.Body.Bytes(), &r)
			concCh <- concResult{code: rec.Code, receipt: r, body: rec.Body.String()}
		}()
	}
	concWG.Wait()
	close(concCh)
	var winRevID uint64
	nonDupCount := 0
	for res := range concCh {
		if res.code != http.StatusOK {
			t.Fatalf("concurrent identical webhook returned %d %s, want 200", res.code, res.body)
		}
		if winRevID == 0 {
			winRevID = res.receipt.RevisionID
		} else if res.receipt.RevisionID != winRevID {
			t.Fatalf("concurrent identical webhook revision mismatch: got %d want %d", res.receipt.RevisionID, winRevID)
		}
		if !res.receipt.Duplicate {
			nonDupCount++
		}
	}
	if winRevID == 0 || nonDupCount != 1 {
		t.Fatalf("concurrent identical webhook expected 1 winner (nonDupCount=%d, winRevID=%d)", nonDupCount, winRevID)
	}

	// Rotate signing secret under version CAS: old secret fails 401, new secret succeeds!
	rotRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/admin/gitops-sql-integrations/%d/rotate-secret", issued.Integration.ID), adminToken, map[string]any{
		"expectedVersion": issued.Integration.Version,
	})
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate secret = %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotated model.GitOpsSQLIntegrationIssueResponse
	_ = json.Unmarshal(rotRec.Body.Bytes(), &rotated)
	if rec := sendWebhook(issued.WebhookSecret, "del-old", payloadBytes, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old secret after rotation = %d, want 401", rec.Code)
	}
	if rec := sendWebhook(rotated.WebhookSecret, "del-002", payloadBytes, ""); rec.Code != http.StatusOK {
		t.Fatalf("new rotated secret = %d %s, want 200", rec.Code, rec.Body.String())
	}

	// Team B scoped editor must NOT see Team A's revision (404 isolation!).
	if rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/gitops-sql-revisions/%d", receipt.RevisionID), editorBToken); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-team revision read = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Team A editor explicitly adopts revision -> atomically creates rollout run + 1:1 child draft; second adopt -> 409!
	adoptRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/gitops-sql-revisions/%d/adopt", receipt.RevisionID), editorAToken, map[string]any{
		"changeType": "database_ddl",
	})
	if adoptRec.Code != http.StatusCreated {
		t.Fatalf("adopt revision = %d %s", adoptRec.Code, adoptRec.Body.String())
	}
	var adoptedRun model.SQLRolloutRun
	_ = json.Unmarshal(adoptRec.Body.Bytes(), &adoptedRun)
	if adoptedRun.SourceKind != model.SQLRolloutSourceGitOpsPR || adoptedRun.GitOpsRevisionID == nil || *adoptedRun.GitOpsRevisionID != receipt.RevisionID || len(adoptedRun.Stages) != 1 || len(adoptedRun.Stages[0].Targets) != 1 {
		t.Fatalf("unexpected adopted rollout run: %+v", adoptedRun)
	}
	if adopt2 := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/gitops-sql-revisions/%d/adopt", receipt.RevisionID), editorAToken, map[string]any{
		"changeType": "database_ddl",
	}); adopt2.Code != http.StatusConflict || !strings.Contains(adopt2.Body.String(), `"gitops_revision_invalid_transition"`) {
		t.Fatalf("second adopt = %d %s, want 409 gitops_revision_invalid_transition", adopt2.Code, adopt2.Body.String())
	}

	// Integration with recorded revisions cannot be deleted (409 gitops_integration_in_use).
	if delRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/gitops-sql-integrations/%d", issued.Integration.ID), adminToken); delRec.Code != http.StatusConflict || !strings.Contains(delRec.Body.String(), `"gitops_integration_in_use"`) {
		t.Fatalf("delete in-use integration = %d %s, want 409 gitops_integration_in_use", delRec.Code, delRec.Body.String())
	}
}

type testStatusClient struct {
	client *http.Client
}

func (c testStatusClient) PostCommitStatus(ctx context.Context, in service.GitOpsCommitStatusInput) error {
	body, _ := json.Marshal(map[string]any{
		"state":       in.State,
		"description": in.Description,
		"context":     in.ContextLabel,
	})
	endpoint := strings.TrimRight(in.BaseURL, "/") + "/repos/" + in.RepoFullName + "/statuses/" + in.CommitSHA
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Authorization", "Bearer "+in.StatusToken)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

func TestV110Wave2_ProgressiveRolloutEndToEnd(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w2_rollout")
	adminDB := setupTestDB(t)

	const (
		devSchema        = "ch_v110_rollout_dev"
		devOtherSchema   = "ch_v110_rollout_dev_other"
		prodCanarySchema = "ch_v110_rollout_prod_canary"
		prodMainSchema   = "ch_v110_rollout_prod_main"
		execUser         = "v110_rollout_rw"
		execPass         = "v110-rollout-secret-pass"
	)
	schemas := []string{devSchema, prodCanarySchema, prodMainSchema}
	allSchemas := []string{devSchema, devOtherSchema, prodCanarySchema, prodMainSchema}
	for _, sc := range allSchemas {
		dropDatabase(t, adminDB, sc)
		createDatabase(t, adminDB, sc)
		scCopy := sc
		t.Cleanup(func() { dropDatabase(t, adminDB, scCopy) })
		mustExec(t, adminDB, fmt.Sprintf(`
			CREATE TABLE %s.orders (
				id BIGINT NOT NULL PRIMARY KEY,
				status VARCHAR(32) NOT NULL
			) ENGINE=InnoDB
		`, sc))
		mustExec(t, adminDB, fmt.Sprintf(`
			INSERT INTO %s.orders (id, status) VALUES (1, 'pending'), (2, 'pending'), (3, 'pending')
		`, sc))
	}

	mustExec(t, adminDB, fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser))
	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER '%s'@'%%' IDENTIFIED BY '%s'`, execUser, execPass))
	t.Cleanup(func() { _, _ = adminDB.Exec(fmt.Sprintf(`DROP USER IF EXISTS '%s'@'%%'`, execUser)) })
	for _, sc := range allSchemas {
		mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT, UPDATE, DELETE, ALTER, TRIGGER ON %s.* TO '%s'@'%%'`, sc, execUser))
	}

	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global dsn: %v", err)
	}
	dsnHost, dsnPortStr, err := net.SplitHostPort(dsnCfg.Addr)
	if err != nil {
		t.Fatalf("split dsn addr: %v", err)
	}
	dsnPort, _ := strconv.Atoi(dsnPortStr)
	makeDSN := func(schema string) string {
		c := *dsnCfg
		c.User = execUser
		c.Passwd = execPass
		c.DBName = schema
		c.MultiStatements = false
		return c.FormatDSN()
	}

	adminEmail := "v110-rollout-admin@example.com"
	editorEmail := "v110-rollout-editor@example.com"
	_ = insertAuthzTestUser(t, db, adminEmail, "admin")
	_ = insertAuthzTestUser(t, db, editorEmail, "editor")

	var devEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier <> 'production' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		t.Fatalf("find dev env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   []byte("0123456789abcdef0123456789abcdef"),
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
			WorkerEnabled: true,
		},
	})
	defer parts.Close()
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	adminTOTPSecret := enrollAdminTOTP(t, router, adminToken, clk)
	editorTOTPSecret := enrollAdminTOTP(t, router, editorToken, clk)
	adminToken = mustLoginWithTOTP(t, router, adminEmail, "secret123", nextStepTOTPCode(t, adminTOTPSecret, clk))
	editorToken = mustLoginWithTOTP(t, router, editorEmail, "secret123", nextStepTOTPCode(t, editorTOTPSecret, clk))

	// Create team, 3 database CIs (1 dev, 2 prod), and 3 exec credentials.
	teamRec := doWave2JSON(t, router, http.MethodPost, "/admin/teams", adminToken, map[string]any{
		"slug": "v110-rollout-team", "name": "Rollout Team",
	})
	var team struct{ ID uint64 }
	_ = json.Unmarshal(teamRec.Body.Bytes(), &team)

	createDB := func(name string, envID uint64, schema string, extraAllowed ...string) (model.Resource, model.DBExecCredential) {
		t.Helper()
		ciRec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
			"resourceType": "database_instance", "resourceSubtype": "mysql",
			"name": name, "displayName": name,
			"environmentId": envID, "ownerId": ownerID,
			"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
			"profile": map[string]any{"engine": "mysql", "host": dsnHost, "port": dsnPort},
		})
		if ciRec.Code != http.StatusCreated {
			t.Fatalf("create CI %s: %d %s", name, ciRec.Code, ciRec.Body.String())
		}
		var r model.Resource
		_ = json.Unmarshal(ciRec.Body.Bytes(), &r)

		allowedDBs := append([]string{schema}, extraAllowed...)
		credRec := doWave2JSON(t, router, http.MethodPost, "/admin/db-execution-credentials", adminToken, map[string]any{
			"name": name + "-rw", "resourceId": r.ID, "engine": "mysql",
			"allowedDatabases":    allowedDBs,
			"allowedModes":        []string{"mysql_inplace", "dml_single_tx"},
			"maxDmlRowsPerChange": 100, "dsn": makeDSN(schema),
		})
		if credRec.Code != http.StatusCreated {
			t.Fatalf("create cred %s: %d %s", name, credRec.Code, credRec.Body.String())
		}
		var c model.DBExecCredential
		_ = json.Unmarshal(credRec.Body.Bytes(), &c)
		return r, c
	}

	devCI, devCred := createDB("v110-dev-mysql", devEnvID, devSchema, devOtherSchema)
	prodCanaryCI, prodCanaryCred := createDB("v110-prod-canary-mysql", prodEnvID, prodCanarySchema)
	prodMainCI, prodMainCred := createDB("v110-prod-main-mysql", prodEnvID, prodMainSchema)

	// Duplicate (targetResourceId, canonicalDbKey) in the same stage must be rejected with 409!
	dupPipeRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollout-pipelines", editorToken, map[string]any{
		"name": "Bad Dup Pipeline", "owningTeamId": team.ID,
		"stages": []map[string]any{{
			"stageOrdinal": 1, "name": "dev", "stageMode": "sequential", "requireStageApproval": true,
			"targets": []map[string]any{
				{"targetOrdinal": 1, "targetResourceId": devCI.ID, "databaseName": devSchema, "execCredentialId": devCred.ID, "executionMode": "mysql_inplace"},
				{"targetOrdinal": 2, "targetResourceId": devCI.ID, "databaseName": devSchema, "execCredentialId": devCred.ID, "executionMode": "mysql_inplace"},
			},
		}},
	})
	if dupPipeRec.Code != http.StatusConflict || !strings.Contains(dupPipeRec.Body.String(), `"sql_rollout_pipeline_conflict"`) {
		t.Fatalf("duplicate target slot = %d %s, want 409 sql_rollout_pipeline_conflict", dupPipeRec.Code, dupPipeRec.Body.String())
	}

	// Create valid 2-stage progressive DDL pipeline: Stage 1 dev (sequential), Stage 2 prod (canary_then_rest).
	pipeRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollout-pipelines", editorToken, map[string]any{
		"name": "Orders Progressive DDL", "owningTeamId": team.ID,
		"stages": []map[string]any{
			{
				"stageOrdinal": 1, "name": "dev", "stageMode": "sequential", "requireStageApproval": true,
				"targets": []map[string]any{
					{"targetOrdinal": 1, "targetResourceId": devCI.ID, "databaseName": devSchema, "execCredentialId": devCred.ID, "executionMode": "mysql_inplace"},
				},
			},
			{
				"stageOrdinal": 2, "name": "prod", "stageMode": "canary_then_rest", "requireStageApproval": true,
				"targets": []map[string]any{
					{"targetOrdinal": 1, "targetResourceId": prodCanaryCI.ID, "databaseName": prodCanarySchema, "execCredentialId": prodCanaryCred.ID, "executionMode": "mysql_inplace"},
					{"targetOrdinal": 2, "targetResourceId": prodMainCI.ID, "databaseName": prodMainSchema, "execCredentialId": prodMainCred.ID, "executionMode": "mysql_inplace"},
				},
			},
		},
	})
	if pipeRec.Code != http.StatusCreated {
		t.Fatalf("create 2-stage pipeline: %d %s", pipeRec.Code, pipeRec.Body.String())
	}
	var pipe model.SQLRolloutPipeline
	_ = json.Unmarshal(pipeRec.Body.Bytes(), &pipe)

	// Create manual rollout run adding rollout_note column across all 3 databases!
	runRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollouts", editorToken, map[string]any{
		"pipelineId": pipe.ID, "title": "Add orders.rollout_note", "changeType": "database_ddl",
		"riskLevel": "medium", "sql": "ALTER TABLE orders ADD COLUMN rollout_note VARCHAR(64) NULL",
	})
	if runRec.Code != http.StatusCreated {
		t.Fatalf("create rollout run: %d %s", runRec.Code, runRec.Body.String())
	}
	var run model.SQLRolloutRun
	_ = json.Unmarshal(runRec.Body.Bytes(), &run)
	if len(run.Stages) != 2 || len(run.Stages[0].Targets) != 1 || len(run.Stages[1].Targets) != 2 {
		t.Fatalf("unexpected rollout stages: %+v", run.Stages)
	}

	waitExec := func(changeID uint64, wantStatuses ...string) model.ChangeSQLExecution {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			rec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/changes/%d/execution", changeID), adminToken)
			if rec.Code == http.StatusOK {
				var ex model.ChangeSQLExecution
				_ = json.Unmarshal(rec.Body.Bytes(), &ex)
				for _, want := range wantStatuses {
					if ex.Status == want {
						return ex
					}
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for change %d execution status %v", changeID, wantStatuses)
		return model.ChangeSQLExecution{}
	}

	// P0 #1 Two-Database Plan Recompile Regression:
	// Compile Stage 1 child directly for devOtherSchema (another allowed DB on the SAME instance)
	// with identical SQL -> rollout detail MUST hide the mismatched plan (AllCompiled=false,
	// empty StagePlansDigestSHA256) and stage submit MUST reject with 409 sql_exec_plan_mismatch!
	stage1ChildID := run.Stages[0].Targets[0].ChangeRequestID
	wrongDBPlanRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution-plans", stage1ChildID), editorToken, map[string]any{
		"execCredentialId": devCred.ID,
		"databaseName":     devOtherSchema,
		"executionMode":    "mysql_inplace",
		"sql":              "ALTER TABLE orders ADD COLUMN rollout_note VARCHAR(64) NULL, ALGORITHM=INPLACE, LOCK=NONE",
	})
	if wrongDBPlanRec.Code != http.StatusCreated {
		t.Fatalf("direct compile wrong-DB plan = %d %s", wrongDBPlanRec.Code, wrongDBPlanRec.Body.String())
	}
	mismatchDetailRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollouts/%d", run.ID), editorToken)
	var mismatchRun model.SQLRolloutRun
	_ = json.Unmarshal(mismatchDetailRec.Body.Bytes(), &mismatchRun)
	if mismatchRun.Stages[0].AllCompiled || mismatchRun.Stages[0].StagePlansDigestSHA256 != "" || mismatchRun.Stages[0].Targets[0].LatestPlanID != nil {
		t.Fatalf("mismatched wrong-DB plan must NOT appear compiled on rollout: %+v", mismatchRun.Stages[0])
	}
	if subBad := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/submit", run.ID), editorToken, map[string]any{}); subBad.Code != http.StatusConflict || !strings.Contains(subBad.Body.String(), `"sql_exec_plan_mismatch"`) {
		t.Fatalf("submit stage with wrong-DB plan = %d %s, want 409 sql_exec_plan_mismatch", subBad.Code, subBad.Body.String())
	}

	// Stage 1: compile -> submit -> self-approval blocked -> stale digest blocked -> reviewer approves -> execute!
	s1Compile := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/compile", run.ID), editorToken, map[string]any{})
	if s1Compile.Code != http.StatusOK {
		t.Fatalf("stage 1 compile = %d %s", s1Compile.Code, s1Compile.Body.String())
	}
	_ = json.Unmarshal(s1Compile.Body.Bytes(), &run)
	s1Digest := run.Stages[0].StagePlansDigestSHA256
	if !run.Stages[0].AllCompiled || len(s1Digest) != 64 {
		t.Fatalf("stage 1 expected compiled digest, got %+v", run.Stages[0])
	}

	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/submit", run.ID), editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("stage 1 submit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s1Digest,
	}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"self_approval_forbidden"`) {
		t.Fatalf("stage 1 self-approve = %d %s, want 403 self_approval_forbidden", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), adminToken, map[string]any{
		"expectedStagePlansDigestSha256": strings.Repeat("f", 64),
	}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"sql_rollout_stage_digest_stale"`) {
		t.Fatalf("stage 1 stale digest approve = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", run.ID), adminToken, map[string]any{
		"expectedStagePlansDigestSha256": s1Digest, "comment": "LGTM dev stage",
	}); rec.Code != http.StatusOK {
		t.Fatalf("stage 1 approve = %d %s", rec.Code, rec.Body.String())
	}

	// Execute Stage 1 target #1 (non-prod: no Step-Up TOTP required).
	s1Exec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s1Digest,
	})
	if s1Exec.Code != http.StatusCreated {
		t.Fatalf("stage 1 execute = %d %s", s1Exec.Code, s1Exec.Body.String())
	}
	waitExec(run.Stages[0].Targets[0].ChangeRequestID, model.SQLExecStatusSucceeded)

	// Verify real DDL applied on devSchema!
	var colCnt int
	if err := adminDB.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'orders' AND COLUMN_NAME = 'rollout_note'`, devSchema).Scan(&colCnt); err != nil || colCnt != 1 {
		t.Fatalf("expected rollout_note column on %s.orders, got %d err=%v", devSchema, colCnt, err)
	}

	// Stage 2 (prod canary_then_rest): compile -> submit -> approve.
	s2Compile := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/compile", run.ID), editorToken, map[string]any{})
	if s2Compile.Code != http.StatusOK {
		t.Fatalf("stage 2 compile = %d %s", s2Compile.Code, s2Compile.Body.String())
	}
	_ = json.Unmarshal(s2Compile.Body.Bytes(), &run)
	s2Digest := run.Stages[1].StagePlansDigestSHA256
	if !run.Stages[1].AllCompiled || !run.Stages[1].TouchesProduction {
		t.Fatalf("stage 2 compile state unexpected: %+v", run.Stages[1])
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/submit", run.ID), editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("stage 2 submit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/approve", run.ID), adminToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest, "comment": "LGTM prod stage",
	}); rec.Code != http.StatusOK {
		t.Fatalf("stage 2 approve = %d %s", rec.Code, rec.Body.String())
	}

	// Standalone bypass attempt on Stage 2 Target #2 via POST /changes/{id}/execution MUST be blocked with 409!
	t2 := run.Stages[1].Targets[1]
	bypassRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/execution", t2.ChangeRequestID), editorToken, map[string]any{
		"expectedPlanSha256": t2.LatestPlanSHA256,
		"totpCode":           nextStepTOTPCode(t, editorTOTPSecret, clk),
	})
	if bypassRec.Code != http.StatusConflict || !strings.Contains(bypassRec.Body.String(), `"sql_rollout_stage_gate_blocked"`) {
		t.Fatalf("standalone bypass of rollout target #2 = %d %s, want 409 sql_rollout_stage_gate_blocked", bypassRec.Code, bypassRec.Body.String())
	}

	// Stage 2 Target #1 (canary): missing prod TOTP -> 403 sql_exec_step_up_required!
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest,
	}); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"sql_exec_step_up_required"`) {
		t.Fatalf("prod stage 2 execute without TOTP = %d %s, want 403 sql_exec_step_up_required", rec.Code, rec.Body.String())
	}

	// Stage 2 Target #1 (canary) with fresh TOTP succeeds!
	s2CanaryExec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest,
		"totpCode":                       nextStepTOTPCode(t, editorTOTPSecret, clk),
	})
	if s2CanaryExec.Code != http.StatusCreated {
		t.Fatalf("stage 2 canary execute = %d %s", s2CanaryExec.Code, s2CanaryExec.Body.String())
	}
	waitExec(run.Stages[1].Targets[0].ChangeRequestID, model.SQLExecStatusSucceeded)

	// Stage 2 Target #2 without confirmCanary:true MUST be blocked with 409 sql_rollout_stage_gate_blocked!
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest,
		"totpCode":                       nextStepTOTPCode(t, editorTOTPSecret, clk),
		"confirmCanary":                  false,
	}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"sql_rollout_stage_gate_blocked"`) {
		t.Fatalf("stage 2 target #2 without confirmCanary = %d %s, want 409 sql_rollout_stage_gate_blocked", rec.Code, rec.Body.String())
	}

	// P1 #3 Atomic Canary Confirmation Rollback Regression:
	// Activate a change freeze on prodEnvID, attempt ExecuteStage(confirmCanary:true) ->
	// MUST return 409 change_freeze_active AND roll back canary_confirmed_at + audit atomically!
	var adminUserID uint64
	if err := db.QueryRow(`SELECT id FROM users WHERE email = ?`, adminEmail).Scan(&adminUserID); err != nil {
		t.Fatalf("lookup admin user id: %v", err)
	}
	freezeRes, err := db.Exec(`
		INSERT INTO governance_windows (
			window_kind, name, reason, suppress_alerts, block_changes, allow_emergency_override,
			scope_environment_id, starts_at, ends_at, created_by_user_id, created_at, updated_at
		) VALUES ('change_freeze', 'Rollout Canary Freeze', 'drill', 0, 1, 0, ?, utc_timestamp(6) - interval 1 minute, utc_timestamp(6) + interval 1 hour, ?, utc_timestamp(6), utc_timestamp(6))
	`, prodEnvID, adminUserID)
	if err != nil {
		t.Fatalf("insert change freeze window: %v", err)
	}
	freezeID, _ := freezeRes.LastInsertId()
	frozenExec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest,
		"totpCode":                       nextStepTOTPCode(t, editorTOTPSecret, clk),
		"confirmCanary":                  true,
	})
	if frozenExec.Code != http.StatusConflict || !strings.Contains(frozenExec.Body.String(), `"change_freeze_active"`) {
		t.Fatalf("stage 2 rest execute under freeze = %d %s, want 409 change_freeze_active", frozenExec.Code, frozenExec.Body.String())
	}
	var canaryConfirmedAt sql.NullTime
	if err := db.QueryRow(`SELECT canary_confirmed_at FROM sql_rollout_run_targets WHERE id = ?`, run.Stages[1].Targets[0].ID).Scan(&canaryConfirmedAt); err != nil || canaryConfirmedAt.Valid {
		t.Fatalf("canary_confirmed_at must stay NULL after rejected admission, got valid=%v err=%v", canaryConfirmedAt.Valid, err)
	}
	var canaryAuditCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'sql_rollout.canary.confirmed'`).Scan(&canaryAuditCnt); err != nil || canaryAuditCnt != 0 {
		t.Fatalf("expected 0 canary.confirmed audit rows after freeze rollback, got %d err=%v", canaryAuditCnt, err)
	}
	mustExec(t, db, fmt.Sprintf(`UPDATE governance_windows SET cancelled_at = utc_timestamp(6) WHERE id = %d`, freezeID))

	// Stage 2 Target #2 with confirmCanary:true + fresh TOTP succeeds and completes entire rollout!
	s2RestExec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/2/execute", run.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": s2Digest,
		"totpCode":                       nextStepTOTPCode(t, editorTOTPSecret, clk),
		"confirmCanary":                  true,
	})
	if s2RestExec.Code != http.StatusCreated {
		t.Fatalf("stage 2 rest execute = %d %s", s2RestExec.Code, s2RestExec.Body.String())
	}
	waitExec(run.Stages[1].Targets[1].ChangeRequestID, model.SQLExecStatusSucceeded)

	finalRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollouts/%d", run.ID), editorToken)
	var finalRun model.SQLRolloutRun
	_ = json.Unmarshal(finalRec.Body.Bytes(), &finalRun)
	if finalRun.Status != model.SQLRolloutStatusCompleted {
		t.Fatalf("expected rollout run status=completed after all targets succeeded, got %q", finalRun.Status)
	}
	for _, sc := range schemas {
		var c int
		if err := adminDB.QueryRow(`SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = 'orders' AND COLUMN_NAME = 'rollout_note'`, sc).Scan(&c); err != nil || c != 1 {
			t.Fatalf("expected rollout_note column on %s.orders, got %d err=%v", sc, c, err)
		}
	}

	// --- Fail-Stop Drill: DML exceeding maxAffectedRows=1 fails in Stage 1 -> parent run auto-flips to failed & blocks resume/stage 2 ---
	dmlPipeRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollout-pipelines", editorToken, map[string]any{
		"name": "Orders Progressive DML", "owningTeamId": team.ID,
		"stages": []map[string]any{
			{
				"stageOrdinal": 1, "name": "dev", "stageMode": "sequential", "requireStageApproval": true,
				"targets": []map[string]any{
					{"targetOrdinal": 1, "targetResourceId": devCI.ID, "databaseName": devSchema, "execCredentialId": devCred.ID, "executionMode": "dml_single_tx"},
				},
			},
			{
				"stageOrdinal": 2, "name": "prod", "stageMode": "sequential", "requireStageApproval": true,
				"targets": []map[string]any{
					{"targetOrdinal": 1, "targetResourceId": prodCanaryCI.ID, "databaseName": prodCanarySchema, "execCredentialId": prodCanaryCred.ID, "executionMode": "dml_single_tx"},
				},
			},
		},
	})
	if dmlPipeRec.Code != http.StatusCreated {
		t.Fatalf("create dml pipeline: %d %s", dmlPipeRec.Code, dmlPipeRec.Body.String())
	}
	var dmlPipe model.SQLRolloutPipeline
	_ = json.Unmarshal(dmlPipeRec.Body.Bytes(), &dmlPipe)

	failRunRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollouts", editorToken, map[string]any{
		"pipelineId": dmlPipe.ID, "title": "Exceed DML row cap", "changeType": "database_dml",
		"riskLevel": "medium", "sql": "UPDATE orders SET status = 'archived' WHERE id IN (1, 2, 3)",
	})
	if failRunRec.Code != http.StatusCreated {
		t.Fatalf("create fail-stop rollout: %d %s", failRunRec.Code, failRunRec.Body.String())
	}
	var failRun model.SQLRolloutRun
	_ = json.Unmarshal(failRunRec.Body.Bytes(), &failRun)

	// Compile Stage 1 with maxAffectedRows=1 (table has 3 matching rows -> cap+1 rollback -> execution failed!).
	fComp := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/compile", failRun.ID), editorToken, map[string]any{
		"maxAffectedRows": 1,
	})
	if fComp.Code != http.StatusOK {
		t.Fatalf("fail-stop compile = %d %s", fComp.Code, fComp.Body.String())
	}
	_ = json.Unmarshal(fComp.Body.Bytes(), &failRun)
	fDigest := failRun.Stages[0].StagePlansDigestSHA256
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/submit", failRun.ID), editorToken, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("fail-stop submit = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/approve", failRun.ID), adminToken, map[string]any{
		"expectedStagePlansDigestSha256": fDigest,
	}); rec.Code != http.StatusOK {
		t.Fatalf("fail-stop approve = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/stages/1/execute", failRun.ID), editorToken, map[string]any{
		"expectedStagePlansDigestSha256": fDigest,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("fail-stop execute = %d %s", rec.Code, rec.Body.String())
	}
	waitExec(failRun.Stages[0].Targets[0].ChangeRequestID, model.SQLExecStatusFailed)

	// Verify parent rollout run automatically transitioned to failed (fail-stop!) and cannot be resumed.
	afterFailRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/sql-rollouts/%d", failRun.ID), editorToken)
	var afterFail model.SQLRolloutRun
	_ = json.Unmarshal(afterFailRec.Body.Bytes(), &afterFail)
	if afterFail.Status != model.SQLRolloutStatusFailed {
		t.Fatalf("expected parent rollout run status=failed after child failure, got %q", afterFail.Status)
	}
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/resume", failRun.ID), editorToken, map[string]any{}); rec.Code != http.StatusConflict {
		t.Fatalf("resume failed rollout = %d %s, want 409", rec.Code, rec.Body.String())
	}
	// P1 #5: Failed rollout cannot be cancelled (409 sql_rollout_invalid_state).
	if rec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/cancel", failRun.ID), editorToken, map[string]any{}); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"sql_rollout_invalid_state"`) {
		t.Fatalf("cancel failed rollout = %d %s, want 409 sql_rollout_invalid_state", rec.Code, rec.Body.String())
	}

	// P1 #5: Cancelling a rollout with unstarted child change_requests atomically cancels those children.
	cancelRunRec := doWave2JSON(t, router, http.MethodPost, "/sql-rollouts", editorToken, map[string]any{
		"pipelineId": dmlPipe.ID, "title": "Cancel unstarted children test", "changeType": "database_dml",
		"riskLevel": "medium", "sql": "UPDATE orders SET status = 'cancelled_test' WHERE id = 1",
	})
	if cancelRunRec.Code != http.StatusCreated {
		t.Fatalf("create cancel-test rollout: %d %s", cancelRunRec.Code, cancelRunRec.Body.String())
	}
	var cancelRun model.SQLRolloutRun
	_ = json.Unmarshal(cancelRunRec.Body.Bytes(), &cancelRun)
	cancelResp := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/cancel", cancelRun.ID), editorToken, map[string]any{})
	if cancelResp.Code != http.StatusOK {
		t.Fatalf("cancel rollout = %d %s", cancelResp.Code, cancelResp.Body.String())
	}
	var cancelled model.SQLRolloutRun
	_ = json.Unmarshal(cancelResp.Body.Bytes(), &cancelled)
	if cancelled.Status != model.SQLRolloutStatusCancelled {
		t.Fatalf("cancelled run status = %q, want cancelled", cancelled.Status)
	}
	for _, st := range cancelled.Stages {
		for _, tgt := range st.Targets {
			if tgt.ChangeStatus != model.ChangeStatusCancelled {
				t.Fatalf("expected unstarted child change %d to be cancelled, got %q", tgt.ChangeRequestID, tgt.ChangeStatus)
			}
		}
	}

	// P1 #5: Resuming a paused rollout whose last child already succeeded transitions directly to completed.
	mustExec(t, db, fmt.Sprintf(`UPDATE sql_rollout_runs SET status = 'paused', paused_reason = 'paused while final target ran' WHERE id = %d`, run.ID))
	resumedCompletedRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/sql-rollouts/%d/resume", run.ID), editorToken, map[string]any{})
	if resumedCompletedRec.Code != http.StatusOK {
		t.Fatalf("resume completed-while-paused rollout = %d %s", resumedCompletedRec.Code, resumedCompletedRec.Body.String())
	}
	var resumedCompleted model.SQLRolloutRun
	_ = json.Unmarshal(resumedCompletedRec.Body.Bytes(), &resumedCompleted)
	if resumedCompleted.Status != model.SQLRolloutStatusCompleted {
		t.Fatalf("expected resumed all-succeeded rollout status=completed, got %q", resumedCompleted.Status)
	}
}
