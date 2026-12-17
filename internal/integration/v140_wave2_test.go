//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/migrations"
)

func setupV140Wave2TestServer(t *testing.T, prefix string, keyID string, keyBytes []byte, legacyKeys map[string][]byte) (*sql.DB, http.Handler, serverboot.Parts, string, uint64) {
	t.Helper()
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName(prefix)
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const adminEmail = "v140-w2-admin@example.com"
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")

	cfg := config.Config{
		JWTSecret:                      authzIntegrationSecret,
		CredentialEncryptionKeyID:      keyID,
		CredentialEncryptionKey:        keyBytes,
		CredentialEncryptionLegacyKeys: legacyKeys,
		PersonalQueryTokens:            true,
		DeploymentInvestigation:        true,
		WebhookAllowPrivateURLs:        true,
	}
	deps, parts := serverboot.Build(db, cfg)
	t.Cleanup(parts.Close)

	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, adminEmail, "secret123")
	return db, router, parts, adminToken, adminID
}

func doWave2JSON(t *testing.T, router http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode %s %s body: %v", method, path, err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func signSlackWave2(secret, ts string, raw []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte("v0:" + ts + ":" + string(raw)))
	return "v0=" + hex.EncodeToString(mac.Sum(nil))
}

func signFeishuWave2(key, ts, nonce string, raw []byte) string {
	h := sha256.New()
	_, _ = h.Write([]byte(ts + nonce + key + string(raw)))
	return hex.EncodeToString(h.Sum(nil))
}

func signDingTalkWave2(secret, tsMs string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(tsMs + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func encryptWeComWave2(t *testing.T, aesKeyBytes []byte, plaintext []byte, corpID string) (encodingAESKey, encryptB64 string) {
	t.Helper()
	encodingAESKey = strings.TrimRight(base64.StdEncoding.EncodeToString(aesKeyBytes), "=")
	var buf bytes.Buffer
	buf.Write(bytes.Repeat([]byte{0x42}, 16))
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plaintext)))
	buf.Write(lenBuf[:])
	buf.Write(plaintext)
	buf.WriteString(corpID)
	padLen := 32 - (buf.Len() % 32)
	if padLen == 0 {
		padLen = 32
	}
	buf.Write(bytes.Repeat([]byte{byte(padLen)}, padLen))

	block, err := aes.NewCipher(aesKeyBytes)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	ct := make([]byte, buf.Len())
	cipher.NewCBCEncrypter(block, aesKeyBytes[:aes.BlockSize]).CryptBlocks(ct, buf.Bytes())
	return encodingAESKey, base64.StdEncoding.EncodeToString(ct)
}

func signWeComSHA1Wave2(token, ts, nonce, encrypt string) string {
	parts := []string{token, ts, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func signGitHubWave2(secret string, raw []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(raw)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func signControlHubCIWave2(secret, ts string, raw []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(ts + "." + string(raw)))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestV140Wave2Migration00058RoundTrip(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m58_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 57); err != nil {
		t.Fatalf("goose UpTo(57): %v", err)
	}
	if err := goose.UpTo(db, ".", 58); err != nil {
		t.Fatalf("goose UpTo(58): %v", err)
	}
	for _, tbl := range []string{"user_im_identities", "im_callback_configs", "im_callback_nonces", "ci_integrations"} {
		if !tableExists(t, db, tbl) {
			t.Fatalf("expected table %s after UpTo(58)", tbl)
		}
	}

	adminID := insertAuthzTestUser(t, db, "m58-admin@example.com", "admin")
	var prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}
	svc, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "m58-svc", DisplayName: "M58 Svc",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create resource: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)

	// 1. Guarded Down refuses while user_im_identities holds rows.
	if _, err := db.Exec(`
		INSERT INTO user_im_identities (user_id, provider, external_tenant_id, external_user_id, display_handle, verified_by_user_id, created_at, updated_at)
		VALUES (?, 'slack', 'T_M58', 'U_M58', '@m58', ?, ?, ?)
	`, adminID, adminID, now, now); err != nil {
		t.Fatalf("insert user_im_identities: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil || !strings.Contains(err.Error(), "user_im_identities") {
		t.Fatalf("expected guarded Down refusal on user_im_identities, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM user_im_identities`); err != nil {
		t.Fatalf("clear user_im_identities: %v", err)
	}

	// 2. Guarded Down refuses while im_callback_configs / im_callback_nonces hold rows.
	cbRes, err := db.Exec(`
		INSERT INTO im_callback_configs (callback_key, name, provider, expected_tenant_id, signing_secret_ciphertext, signing_secret_key_id, is_active, version, created_by_user_id, created_at, updated_at)
		VALUES ('m58_cb_key_00000001', 'M58 Slack', 'slack', 'T_M58', 'enc:v1:stub', 'derived-v1', 1, 1, ?, ?, ?)
	`, adminID, now, now)
	if err != nil {
		t.Fatalf("insert im_callback_configs: %v", err)
	}
	cbID, _ := cbRes.LastInsertId()
	nonceSum := sha256.Sum256([]byte("m58-nonce"))
	if _, err := db.Exec(`
		INSERT INTO im_callback_nonces (callback_config_id, nonce_sha256, expires_at, created_at)
		VALUES (?, ?, ?, ?)
	`, cbID, nonceSum[:], now.Add(15*time.Minute), now); err != nil {
		t.Fatalf("insert im_callback_nonces: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil {
		t.Fatal("expected guarded Down refusal on im_callback_configs/im_callback_nonces")
	}
	if _, err := db.Exec(`DELETE FROM im_callback_nonces`); err != nil {
		t.Fatalf("clear im_callback_nonces: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil || !strings.Contains(err.Error(), "im_callback_configs") {
		t.Fatalf("expected guarded Down refusal on im_callback_configs, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM im_callback_configs`); err != nil {
		t.Fatalf("clear im_callback_configs: %v", err)
	}

	// 3. Guarded Down refuses while ci_integrations / CI-actor service_deployments / >255 source_url exist.
	ciHash := sha256.Sum256([]byte("chci_m58_secret"))
	ciRes, err := db.Exec(`
		INSERT INTO ci_integrations (integration_key, name, provider, secret_sha256, secret_ciphertext, secret_key_id, is_active, version, created_by_user_id, created_at, updated_at)
		VALUES ('m58_ci_key_00000001', 'M58 GH', 'github_actions', ?, 'enc:v1:stub', 'derived-v1', 1, 1, ?, ?, ?)
	`, ciHash[:], adminID, now, now)
	if err != nil {
		t.Fatalf("insert ci_integrations: %v", err)
	}
	ciID, _ := ciRes.LastInsertId()

	// Verify 3-way exclusive-or CHECK rejects 0 actors and 2 actors.
	if _, err := db.Exec(`
		INSERT INTO service_deployments (event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, actor_machine_principal_id, actor_ci_integration_id, recorded_at)
		VALUES ('m58-no-actor', ?, ?, ?, 'https://github.com/org/repo/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', NULL, NULL, NULL, ?)
	`, svc.ID, prodEnvID, now, now); err == nil {
		t.Fatal("expected 3-way actor CHECK to reject 0 actors")
	}
	if _, err := db.Exec(`
		INSERT INTO service_deployments (event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, actor_machine_principal_id, actor_ci_integration_id, recorded_at)
		VALUES ('m58-two-actors', ?, ?, ?, 'https://github.com/org/repo/commit/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', ?, NULL, ?, ?)
	`, svc.ID, prodEnvID, now, adminID, ciID, now); err == nil {
		t.Fatal("expected 3-way actor CHECK to reject 2 actors")
	}

	longURL := "https://gitlab.example.com/platform/orders/-/pipelines/" + strings.Repeat("9", 260)
	if _, err := db.Exec(`
		INSERT INTO service_deployments (event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, actor_machine_principal_id, actor_ci_integration_id, recorded_at)
		VALUES ('m58-ci-deploy', ?, ?, ?, ?, NULL, NULL, ?, ?)
	`, svc.ID, prodEnvID, now, longURL, ciID, now); err != nil {
		t.Fatalf("insert CI service_deployment with >255 source_url: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil {
		t.Fatal("expected guarded Down refusal while CI deployment & >255 source_url exist")
	}
	if _, err := db.Exec(`DELETE FROM service_deployments WHERE event_id = 'm58-ci-deploy'`); err != nil {
		t.Fatalf("clear ci deployment: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil || !strings.Contains(err.Error(), "ci_integrations") {
		t.Fatalf("expected guarded Down refusal on ci_integrations, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM ci_integrations`); err != nil {
		t.Fatalf("clear ci_integrations: %v", err)
	}

	// Verify >255 source_url alone (with user actor) still blocks Down!
	if _, err := db.Exec(`
		INSERT INTO service_deployments (event_id, service_resource_id, environment_id, deployed_at, source_url, actor_user_id, actor_machine_principal_id, actor_ci_integration_id, recorded_at)
		VALUES ('m58-long-url', ?, ?, ?, ?, ?, NULL, NULL, ?)
	`, svc.ID, prodEnvID, now, longURL, adminID, now); err != nil {
		t.Fatalf("insert >255 source_url user deployment: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil || !strings.Contains(err.Error(), "255") {
		t.Fatalf("expected guarded Down refusal on >255 source_url, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM service_deployments WHERE event_id = 'm58-long-url'`); err != nil {
		t.Fatalf("clear long-url deployment: %v", err)
	}

	// 4. Guarded Down refuses while discovery_runs with source='cloud' exist.
	if _, err := db.Exec(`
		INSERT INTO discovery_runs (batch_scan_id, source, environment_id, collector_scan_result, status, discovered_count, created_count, updated_count, omitted_count, skipped_count, started_at, completed_at, created_at)
		VALUES ('cloud:aws:us-east-1:m58', 'cloud', ?, 'complete', 'completed', 1, 1, 0, 0, 0, ?, ?, ?)
	`, prodEnvID, now, now, now); err != nil {
		t.Fatalf("insert cloud discovery_run: %v", err)
	}
	if err := goose.DownTo(db, ".", 57); err == nil || !strings.Contains(err.Error(), "cloud") {
		t.Fatalf("expected guarded Down refusal on cloud discovery_runs, got %v", err)
	}
	if _, err := db.Exec(`DELETE FROM discovery_runs WHERE batch_scan_id = 'cloud:aws:us-east-1:m58'`); err != nil {
		t.Fatalf("clear cloud discovery_run: %v", err)
	}

	// 5. With Wave 2 data cleared, DownTo(57) -> UpTo(58) must succeed cleanly!
	if err := goose.DownTo(db, ".", 57); err != nil {
		t.Fatalf("goose DownTo(57) after clearing Wave 2 rows: %v", err)
	}
	for _, tbl := range []string{"user_im_identities", "im_callback_configs", "im_callback_nonces", "ci_integrations"} {
		if tableExists(t, db, tbl) {
			t.Fatalf("expected table %s dropped after DownTo(57)", tbl)
		}
	}
	if err := goose.UpTo(db, ".", 58); err != nil {
		t.Fatalf("goose re-UpTo(58): %v", err)
	}
	for _, tbl := range []string{"user_im_identities", "im_callback_configs", "im_callback_nonces", "ci_integrations"} {
		if !tableExists(t, db, tbl) {
			t.Fatalf("expected table %s recreated after re-UpTo(58)", tbl)
		}
	}
}

func TestV140Wave2IMCallbacksZeroTrustAndBoundary(t *testing.T) {
	db, router, _, adminToken, adminID := setupV140Wave2TestServer(t, "w2_im", "", nil, nil)

	// Provision operators: requester (editor), approver (editor), viewer, disabledEditor, scopedOutsideEditor, noMFAAdmin.
	reqEmail := "im-requester@example.com"
	appEmail := "im-approver@example.com"
	viewerEmail := "im-viewer@example.com"
	disabledEmail := "im-disabled@example.com"
	outsideEmail := "im-outside@example.com"
	reqID := insertAuthzTestUser(t, db, reqEmail, "editor")
	appID := insertAuthzTestUser(t, db, appEmail, "editor")
	viewerID := insertAuthzTestUser(t, db, viewerEmail, "viewer")
	disabledID := insertAuthzTestUser(t, db, disabledEmail, "editor")
	outsideID := insertAuthzTestUser(t, db, outsideEmail, "editor")
	reqToken := mustLogin(t, router, reqEmail, "secret123")

	var prodEnvID, stgEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	// Put outsideID into a team scoped ONLY to production so staging changes are outside their scope.
	teamRec := doWave2JSON(t, router, http.MethodPost, "/admin/teams", adminToken, map[string]any{
		"slug": "im-prod-only", "name": "IM Prod Only",
	})
	if teamRec.Code != http.StatusCreated {
		t.Fatalf("create team: %d %s", teamRec.Code, teamRec.Body.String())
	}
	var teamResp struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(teamRec.Body.Bytes(), &teamResp)
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/members/%d", teamResp.ID, outsideID), adminToken, map[string]any{"role": "member"}); rec.Code != http.StatusOK {
		t.Fatalf("add team member: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/admin/teams/%d/scopes", teamResp.ID), adminToken, map[string]any{
		"scopes": []map[string]any{{"environmentId": prodEnvID, "ownerId": ownerID}},
	}); rec.Code != http.StatusOK {
		t.Fatalf("set team scopes: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, outsideID); err != nil {
		t.Fatalf("set outside user scoped: %v", err)
	}
	if _, err := db.Exec(`UPDATE users SET is_active = 0 WHERE id = ?`, disabledID); err != nil {
		t.Fatalf("disable user: %v", err)
	}

	// Editor must be forbidden from /admin/im-callbacks.
	if rec := doWave2JSON(t, router, http.MethodGet, "/admin/im-callbacks", reqToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("editor GET /admin/im-callbacks = %d, want 403", rec.Code)
	}

	// Create 4 provider callback configs (Slack, Feishu, WeCom AES, DingTalk).
	slackSecret := "slack-w2-signing-secret-1234"
	slackRec := doWave2JSON(t, router, http.MethodPost, "/admin/im-callbacks", adminToken, map[string]any{
		"name": "Slack Staging Approvals", "provider": "slack", "expectedTenantId": "T_W2_SLACK", "signingSecret": slackSecret,
	})
	if slackRec.Code != http.StatusCreated {
		t.Fatalf("create slack callback: %d %s", slackRec.Code, slackRec.Body.String())
	}
	if cc := slackRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if strings.Contains(slackRec.Body.String(), slackSecret) {
		t.Fatal("POST /admin/im-callbacks leaked signingSecret")
	}
	var slackCfg model.IMCallbackConfig
	_ = json.Unmarshal(slackRec.Body.Bytes(), &slackCfg)

	feishuKey := "feishu-w2-encrypt-key-5678"
	feishuTok := "feishu-w2-verify-tok-5678"
	feishuRec := doWave2JSON(t, router, http.MethodPost, "/admin/im-callbacks", adminToken, map[string]any{
		"name": "Feishu Staging Approvals", "provider": "feishu", "expectedTenantId": "T_W2_FEISHU", "signingSecret": feishuKey, "verificationToken": feishuTok,
	})
	if feishuRec.Code != http.StatusCreated {
		t.Fatalf("create feishu callback: %d %s", feishuRec.Code, feishuRec.Body.String())
	}
	var feishuCfg model.IMCallbackConfig
	_ = json.Unmarshal(feishuRec.Body.Bytes(), &feishuCfg)

	wecomAESBytes := bytes.Repeat([]byte{0x13, 0x24, 0x35, 0x46}, 8)
	wecomEncodingAESKey := strings.TrimRight(base64.StdEncoding.EncodeToString(wecomAESBytes), "=")
	wecomToken := "wecom-w2-token-1234"
	wecomRec := doWave2JSON(t, router, http.MethodPost, "/admin/im-callbacks", adminToken, map[string]any{
		"name": "WeCom Staging Approvals", "provider": "wecom", "expectedTenantId": "WW_W2_CORP", "signingSecret": wecomToken, "verificationToken": wecomEncodingAESKey,
	})
	if wecomRec.Code != http.StatusCreated {
		t.Fatalf("create wecom callback: %d %s", wecomRec.Code, wecomRec.Body.String())
	}
	var wecomCfg model.IMCallbackConfig
	_ = json.Unmarshal(wecomRec.Body.Bytes(), &wecomCfg)

	dingSecret := "ding-w2-secret-9999"
	dingRec := doWave2JSON(t, router, http.MethodPost, "/admin/im-callbacks", adminToken, map[string]any{
		"name": "DingTalk Staging Approvals", "provider": "dingtalk", "expectedTenantId": "DING_W2_CORP", "signingSecret": dingSecret,
	})
	if dingRec.Code != http.StatusCreated {
		t.Fatalf("create dingtalk callback: %d %s", dingRec.Code, dingRec.Body.String())
	}
	var dingCfg model.IMCallbackConfig
	_ = json.Unmarshal(dingRec.Body.Bytes(), &dingCfg)

	// Bind IM identities for operators across providers.
	bindIdentity := func(userID uint64, provider, tenantID, extUserID string) {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/im-identities", adminToken, map[string]any{
			"userId": userID, "provider": provider, "externalTenantId": tenantID, "externalUserId": extUserID, "displayHandle": "@" + extUserID,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("bind identity (%d,%s,%s): %d %s", userID, provider, extUserID, rec.Code, rec.Body.String())
		}
	}
	bindIdentity(appID, "slack", "T_W2_SLACK", "U_APPROVER")
	bindIdentity(reqID, "slack", "T_W2_SLACK", "U_REQUESTER")
	bindIdentity(viewerID, "slack", "T_W2_SLACK", "U_VIEWER")
	bindIdentity(disabledID, "slack", "T_W2_SLACK", "U_DISABLED")
	bindIdentity(outsideID, "slack", "T_W2_SLACK", "U_OUTSIDE")
	bindIdentity(adminID, "slack", "T_W2_SLACK", "U_ADMIN")
	bindIdentity(appID, "feishu", "T_W2_FEISHU", "ou_approver")
	bindIdentity(adminID, "wecom", "WW_W2_CORP", "wecom_approver")
	bindIdentity(appID, "dingtalk", "DING_W2_CORP", "ding_approver")

	// Hardened intake checks: gzip 415, oversized >256 KiB 413, uniform 401 on unknown key / bad sig / stale ts / wrong tenant.
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+slackCfg.CallbackKey, strings.NewReader("payload=x"))
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("gzip IM callback = %d, want 415", rec.Code)
		}

		bigReq := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+slackCfg.CallbackKey, bytes.NewReader(bytes.Repeat([]byte("a"), model.MaxIMCallbackBodyBytes+64)))
		bigRec := httptest.NewRecorder()
		router.ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized IM callback = %d, want 413", bigRec.Code)
		}

		badKeyRec := doWave2JSON(t, router, http.MethodPost, "/api/v1/im-callbacks/unknown_key_1234567890", "", map[string]any{"x": 1})
		assertAPIErrorCode(t, badKeyRec, http.StatusUnauthorized, "unauthorized")

		badSigRec := doWave2JSON(t, router, http.MethodPost, "/api/v1/im-callbacks/"+slackCfg.CallbackKey, "", map[string]any{"x": 1})
		assertAPIErrorCode(t, badSigRec, http.StatusUnauthorized, "unauthorized")
		if badKeyRec.Body.String() != badSigRec.Body.String() {
			t.Fatalf("non-uniform 401 body: unknown=%s badSig=%s", badKeyRec.Body.String(), badSigRec.Body.String())
		}
	}

	now := time.Now().UTC()
	tsSec := strconv.FormatInt(now.Unix(), 10)
	tsMs := strconv.FormatInt(now.UnixMilli(), 10)

	// Helper to send signed Slack interactive action.
	sendSlack := func(tenantID, extUserID, entityType string, entityID uint64, action, actionTS, reason string) *httptest.ResponseRecorder {
		t.Helper()
		valObj := map[string]any{"entityType": entityType, "entityId": entityID, "action": action}
		if reason != "" {
			valObj["reason"] = reason
		}
		valRaw, _ := json.Marshal(valObj)
		payloadObj := map[string]any{
			"type": "block_actions", "trigger_id": "trig-" + actionTS,
			"team": map[string]any{"id": tenantID},
			"user": map[string]any{"id": extUserID},
			"actions": []map[string]any{{
				"action_id": "controlhub_" + action, "action_ts": actionTS, "value": string(valRaw),
			}},
		}
		payloadRaw, _ := json.Marshal(payloadObj)
		rawBody := []byte(url.Values{"payload": {string(payloadRaw)}}.Encode())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+slackCfg.CallbackKey, bytes.NewReader(rawBody))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Slack-Request-Timestamp", tsSec)
		req.Header.Set("X-Slack-Signature", signSlackWave2(slackSecret, tsSec, rawBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// Feishu url_verification: unsigned -> 401, signed -> 200 status=verified + challenge.
	{
		chalBody := []byte(fmt.Sprintf(`{"type":"url_verification","challenge":"ch_w2_ok","token":"%s"}`, feishuTok))
		reqUnsigned := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+feishuCfg.CallbackKey, bytes.NewReader(chalBody))
		recUnsigned := httptest.NewRecorder()
		router.ServeHTTP(recUnsigned, reqUnsigned)
		assertAPIErrorCode(t, recUnsigned, http.StatusUnauthorized, "unauthorized")

		reqSigned := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+feishuCfg.CallbackKey, bytes.NewReader(chalBody))
		reqSigned.Header.Set("X-Lark-Request-Timestamp", tsSec)
		reqSigned.Header.Set("X-Lark-Request-Nonce", "feishu-chal-nonce")
		reqSigned.Header.Set("X-Lark-Signature", signFeishuWave2(feishuKey, tsSec, "feishu-chal-nonce", chalBody))
		recSigned := httptest.NewRecorder()
		router.ServeHTTP(recSigned, reqSigned)
		if recSigned.Code != http.StatusOK {
			t.Fatalf("signed feishu url_verification = %d %s", recSigned.Code, recSigned.Body.String())
		}
		var chalRes model.IMCallbackActionResult
		_ = json.Unmarshal(recSigned.Body.Bytes(), &chalRes)
		if chalRes.Status != "verified" || chalRes.Challenge != "ch_w2_ok" {
			t.Fatalf("unexpected feishu challenge response: %+v", chalRes)
		}
	}

	// Create 4 change requests: staging low, staging low #2 (for DingTalk reject), staging high, production low, global low.
	createSubmittedChange := func(title string, envID *uint64, risk string) uint64 {
		t.Helper()
		payload := map[string]any{
			"title": title, "description": "wave2 test change", "changeType": "deployment", "riskLevel": risk,
		}
		if envID != nil {
			payload["scopeEnvironmentId"] = *envID
			payload["scopeOwnerId"] = ownerID
		}
		cRec := doWave2JSON(t, router, http.MethodPost, "/changes", reqToken, payload)
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create change %s: %d %s", title, cRec.Code, cRec.Body.String())
		}
		var ch model.ChangeRequest
		_ = json.Unmarshal(cRec.Body.Bytes(), &ch)
		// P0-1 regression: PATCH on a draft MUST emit 0 change.submitted outbox rows!
		pRec := doWave2JSON(t, router, http.MethodPatch, fmt.Sprintf("/changes/%d", ch.ID), reqToken, map[string]any{
			"description": "wave2 draft edit before submit",
		})
		if pRec.Code != http.StatusOK {
			t.Fatalf("patch draft change %s: %d %s", title, pRec.Code, pRec.Body.String())
		}
		var draftSubmittedCount int
		if err := db.QueryRow(`SELECT COUNT(*) FROM ops_event_outbox WHERE event_type = ? AND aggregate_id = ?`, model.WebhookEventChangeSubmitted, ch.ID).Scan(&draftSubmittedCount); err != nil || draftSubmittedCount != 0 {
			t.Fatalf("P0-1: draft PATCH emitted %d change.submitted outbox rows (err=%v), want 0", draftSubmittedCount, err)
		}
		sRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch.ID), reqToken, nil)
		if sRec.Code != http.StatusOK {
			t.Fatalf("submit change %s: %d %s", title, sRec.Code, sRec.Body.String())
		}
		return ch.ID
	}
	stgLowChgID := createSubmittedChange("Staging Low Change", &stgEnvID, "low")
	stgLowChg2ID := createSubmittedChange("Staging Low Change 2", &stgEnvID, "medium")
	stgHighChgID := createSubmittedChange("Staging High Change", &stgEnvID, "high")
	prodLowChgID := createSubmittedChange("Prod Low Change", &prodEnvID, "low")
	globalLowChgID := createSubmittedChange("Global Low Change", nil, "low")

	// Verify change.submitted outbox rows carry truthful imApprovalEligible ([W2-P0-4]).
	checkOutboxEligible := func(eventType string, entityID uint64, wantEligible bool) {
		t.Helper()
		var raw string
		if err := db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE event_type = ? AND aggregate_id = ? ORDER BY id DESC LIMIT 1`, eventType, entityID).Scan(&raw); err != nil {
			t.Fatalf("lookup outbox (%s,%d): %v", eventType, entityID, err)
		}
		var env struct {
			Summary struct {
				IMApprovalEligible bool `json:"imApprovalEligible"`
			} `json:"summary"`
		}
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("unmarshal outbox payload: %v", err)
		}
		if env.Summary.IMApprovalEligible != wantEligible {
			t.Fatalf("outbox (%s,%d) imApprovalEligible = %v, want %v; raw=%s", eventType, entityID, env.Summary.IMApprovalEligible, wantEligible, raw)
		}
	}
	checkOutboxEligible(model.WebhookEventChangeSubmitted, stgLowChgID, true)
	checkOutboxEligible(model.WebhookEventChangeSubmitted, stgHighChgID, false)
	checkOutboxEligible(model.WebhookEventChangeSubmitted, prodLowChgID, false)
	checkOutboxEligible(model.WebhookEventChangeSubmitted, globalLowChgID, false)

	// ADR-7 Hard Rejections: prod change, global change, staging high-risk change -> 403 im_callback_production_forbidden.
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "change_request", prodLowChgID, "approve", "100.1", ""), http.StatusForbidden, "im_callback_production_forbidden")
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "change_request", globalLowChgID, "approve", "100.2", ""), http.StatusForbidden, "im_callback_production_forbidden")
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "change_request", stgHighChgID, "approve", "100.3", ""), http.StatusForbidden, "im_callback_production_forbidden")

	// Live user / actor checks on eligible staging low-risk change:
	// Wrong tenant -> 401
	assertAPIErrorCode(t, sendSlack("T_WRONG_TENANT", "U_APPROVER", "change_request", stgLowChgID, "approve", "101.0", ""), http.StatusUnauthorized, "unauthorized")
	// Unbound external user -> 403 im_identity_not_bound
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_NOBODY", "change_request", stgLowChgID, "approve", "101.1", ""), http.StatusForbidden, "im_identity_not_bound")
	// Self-approval -> 403 self_approval_forbidden
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_REQUESTER", "change_request", stgLowChgID, "approve", "101.2", ""), http.StatusForbidden, "self_approval_forbidden")
	// Viewer -> 403 im_actor_forbidden
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_VIEWER", "change_request", stgLowChgID, "approve", "101.3", ""), http.StatusForbidden, "im_actor_forbidden")
	// Disabled user -> 403 im_actor_forbidden
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_DISABLED", "change_request", stgLowChgID, "approve", "101.4", ""), http.StatusForbidden, "im_actor_forbidden")
	// Scoped outside-team editor -> 404 change_not_found
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_OUTSIDE", "change_request", stgLowChgID, "approve", "101.5", ""), http.StatusNotFound, "change_not_found")
	// Admin missing MFA when require_mfa_for_admins=1 -> 403 mfa_enrollment_required
	if _, err := db.Exec(`UPDATE security_policies SET require_mfa_for_admins = 1`); err != nil {
		t.Fatalf("enable require_mfa_for_admins: %v", err)
	}
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_ADMIN", "change_request", stgLowChgID, "approve", "101.6", ""), http.StatusForbidden, "mfa_enrollment_required")
	if _, err := db.Exec(`UPDATE security_policies SET require_mfa_for_admins = 0`); err != nil {
		t.Fatalf("restore require_mfa_for_admins: %v", err)
	}

	// Happy path 1: Slack approves staging low-risk change_request + replay yields 409 callback_replayed!
	okRec := sendSlack("T_W2_SLACK", "U_APPROVER", "change_request", stgLowChgID, "approve", "102.1", "")
	if okRec.Code != http.StatusOK {
		t.Fatalf("Slack approve staging low change = %d %s", okRec.Code, okRec.Body.String())
	}
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "change_request", stgLowChgID, "approve", "102.1", ""), http.StatusConflict, "callback_replayed")

	// Verify DB state + audit channel="im_callback" + nonce pruning!
	var chgStatus string
	if err := db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, stgLowChgID).Scan(&chgStatus); err != nil || chgStatus != "approved" {
		t.Fatalf("staging change status = %q err=%v, want approved", chgStatus, err)
	}
	var auditChanges string
	if err := db.QueryRow(`SELECT changes FROM audit_events WHERE event_type = 'change.approved' ORDER BY id DESC LIMIT 1`).Scan(&auditChanges); err != nil {
		t.Fatalf("lookup change.approved audit: %v", err)
	}
	if !strings.Contains(auditChanges, `"im_callback"`) || !strings.Contains(auditChanges, `"slack"`) {
		t.Fatalf("expected channel=im_callback and provider=slack in audit changes: %s", auditChanges)
	}
	// Backdate one nonce and verify PruneExpiredIMCallbackNonces cleans it up!
	if _, err := db.Exec(`UPDATE im_callback_nonces SET expires_at = ? WHERE callback_config_id = ?`, now.Add(-time.Minute), slackCfg.ID); err != nil {
		t.Fatalf("backdate nonces: %v", err)
	}
	if err := mysql.NewIMCallbackRepository(db).PruneExpiredIMCallbackNonces(context.Background(), now); err != nil {
		t.Fatalf("PruneExpiredIMCallbackNonces: %v", err)
	}
	var remainingNonces int
	if err := db.QueryRow(`SELECT COUNT(*) FROM im_callback_nonces WHERE callback_config_id = ?`, slackCfg.ID).Scan(&remainingNonces); err != nil || remainingNonces != 0 {
		t.Fatalf("remaining nonces after prune = %d err=%v, want 0", remainingNonces, err)
	}

	// Happy path 2: DingTalk rejects staging medium-risk change_request (strictly requiring signed body)!
	{
		dingBody := []byte(fmt.Sprintf(`{"corpId":"DING_W2_CORP","userId":"ding_approver","outTrackId":"ding-track-1","value":{"entityType":"change_request","entityId":%d,"action":"reject","reason":"needs staging soak"}}`, stgLowChg2ID))
		// P1-1 regression: DingTalk timestamp/sign in URL query string ONLY (no headers) MUST be rejected with 401!
		qURL := fmt.Sprintf("/api/v1/im-callbacks/%s?timestamp=%s&sign=%s", dingCfg.CallbackKey, url.QueryEscape(tsMs), url.QueryEscape(signDingTalkWave2(dingSecret, tsMs)))
		qReq := httptest.NewRequest(http.MethodPost, qURL, bytes.NewReader(dingBody))
		qReq.Header.Set("Content-Type", "application/json")
		qRec := httptest.NewRecorder()
		router.ServeHTTP(qRec, qReq)
		assertAPIErrorCode(t, qRec, http.StatusUnauthorized, "unauthorized")

		// v1.18 P1-2 regression: DingTalk timestamp+sign WITHOUT X-ControlHub-Body-Signature MUST be rejected with 401!
		tsOnlyReq := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+dingCfg.CallbackKey, bytes.NewReader(dingBody))
		tsOnlyReq.Header.Set("Content-Type", "application/json")
		tsOnlyReq.Header.Set("timestamp", tsMs)
		tsOnlyReq.Header.Set("sign", signDingTalkWave2(dingSecret, tsMs))
		tsOnlyRec := httptest.NewRecorder()
		router.ServeHTTP(tsOnlyRec, tsOnlyReq)
		assertAPIErrorCode(t, tsOnlyRec, http.StatusUnauthorized, "unauthorized")

		bodyMac := hmac.New(sha256.New, []byte(dingSecret))
		_, _ = bodyMac.Write([]byte(tsMs))
		_, _ = bodyMac.Write([]byte("."))
		_, _ = bodyMac.Write(dingBody)
		bodySig := "sha256=" + hex.EncodeToString(bodyMac.Sum(nil))

		req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+dingCfg.CallbackKey, bytes.NewReader(dingBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("timestamp", tsMs)
		req.Header.Set("sign", signDingTalkWave2(dingSecret, tsMs))
		req.Header.Set("X-ControlHub-Body-Signature", bodySig)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("DingTalk reject staging change = %d %s", rec.Code, rec.Body.String())
		}
		if err := db.QueryRow(`SELECT status FROM change_requests WHERE id = ?`, stgLowChg2ID).Scan(&chgStatus); err != nil || chgStatus != "rejected" {
			t.Fatalf("dingtalk rejected change status = %q err=%v", chgStatus, err)
		}
	}

	// Runbook executions: staging+staging target (eligible) vs staging exec bound to global target (FORBIDDEN!) vs prod exec (FORBIDDEN!).
	createRunbookTarget := func(name string, envID *uint64) uint64 {
		t.Helper()
		payload := map[string]any{
			"name": name, "targetType": "webhook",
			"config": map[string]any{"webhook": map[string]any{"url": "https://hooks.example.com/rb"}},
		}
		if envID != nil {
			payload["scopeEnvironmentId"] = *envID
		}
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/runbook-targets", adminToken, payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create runbook target %s: %d %s", name, rec.Code, rec.Body.String())
		}
		var out struct {
			ID uint64 `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out.ID
	}
	stgTargetID := createRunbookTarget("IM Stg Target", &stgEnvID)
	globalTargetID := createRunbookTarget("IM Global Target", nil)
	prodTargetID := createRunbookTarget("IM Prod Target", &prodEnvID)

	createRunbookExec := func(slug string, targetID uint64, execEnvID uint64) uint64 {
		t.Helper()
		rbRec := doWave2JSON(t, router, http.MethodPost, "/runbooks", adminToken, map[string]any{
			"slug": slug, "name": slug, "actionKind": "webhook_call", "targetId": targetID,
			"scopeEnvironmentId": execEnvID, "scopeOwnerId": ownerID, "requiresApproval": true,
			"sopMarkdown": "# SOP",
		})
		if rbRec.Code != http.StatusCreated {
			t.Fatalf("create runbook %s: %d %s", slug, rbRec.Code, rbRec.Body.String())
		}
		var detail model.RunbookDetail
		_ = json.Unmarshal(rbRec.Body.Bytes(), &detail)
		if pRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/publish", detail.Runbook.ID), adminToken, map[string]any{}); pRec.Code != http.StatusOK {
			t.Fatalf("publish runbook %s: %d %s", slug, pRec.Code, pRec.Body.String())
		}
		exRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/runbooks/%d/executions", detail.Runbook.ID), reqToken, map[string]any{})
		if exRec.Code != http.StatusCreated {
			t.Fatalf("create runbook execution %s: %d %s", slug, exRec.Code, exRec.Body.String())
		}
		var ex struct {
			ID uint64 `json:"id"`
		}
		_ = json.Unmarshal(exRec.Body.Bytes(), &ex)
		return ex.ID
	}
	stgRbExecID := createRunbookExec("im-stg-rb", stgTargetID, stgEnvID)
	globalTargetRbExecID := createRunbookExec("im-global-target-rb", globalTargetID, stgEnvID)
	prodRbExecID := createRunbookExec("im-prod-rb", prodTargetID, prodEnvID)

	checkOutboxEligible(model.WebhookEventRunbookApprovalRequested, stgRbExecID, true)
	checkOutboxEligible(model.WebhookEventRunbookApprovalRequested, globalTargetRbExecID, false)
	checkOutboxEligible(model.WebhookEventRunbookApprovalRequested, prodRbExecID, false)

	// Staging execution bound to global target (NULL target env) & prod execution MUST be rejected with 403 im_callback_production_forbidden!
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "runbook_execution", globalTargetRbExecID, "approve", "103.1", ""), http.StatusForbidden, "im_callback_production_forbidden")
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "runbook_execution", prodRbExecID, "approve", "103.2", ""), http.StatusForbidden, "im_callback_production_forbidden")

	// Happy path 3: Feishu rejects staging runbook_execution (P0-2: must carry verification token & be signed with Encrypt Key, never verification token)!
	{
		feishuBody := []byte(fmt.Sprintf(`{"header":{"event_id":"ev_w2_rb_1","tenant_key":"T_W2_FEISHU","token":%q},"event":{"operator":{"open_id":"ou_approver"},"action":{"value":{"entityType":"runbook_execution","entityId":%d,"action":"reject","reason":"hold off"}}}}`, feishuTok, stgRbExecID))
		// Forged signature using plaintext verification token MUST be rejected with 401!
		forgedReq := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+feishuCfg.CallbackKey, bytes.NewReader(feishuBody))
		forgedReq.Header.Set("X-Lark-Request-Timestamp", tsSec)
		forgedReq.Header.Set("X-Lark-Request-Nonce", "feishu-rb-nonce")
		forgedReq.Header.Set("X-Lark-Signature", signFeishuWave2(feishuTok, tsSec, "feishu-rb-nonce", feishuBody))
		forgedRec := httptest.NewRecorder()
		router.ServeHTTP(forgedRec, forgedReq)
		assertAPIErrorCode(t, forgedRec, http.StatusUnauthorized, "unauthorized")

		req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+feishuCfg.CallbackKey, bytes.NewReader(feishuBody))
		req.Header.Set("X-Lark-Request-Timestamp", tsSec)
		req.Header.Set("X-Lark-Request-Nonce", "feishu-rb-nonce")
		req.Header.Set("X-Lark-Signature", signFeishuWave2(feishuKey, tsSec, "feishu-rb-nonce", feishuBody))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Feishu reject staging runbook exec = %d %s", rec.Code, rec.Body.String())
		}
		var rbStatus string
		if err := db.QueryRow(`SELECT status FROM runbook_executions WHERE id = ?`, stgRbExecID).Scan(&rbStatus); err != nil || rbStatus != "rejected" {
			t.Fatalf("runbook exec status = %q err=%v, want rejected", rbStatus, err)
		}
	}

	// Query access requests: staging target_access & export_exception (eligible) vs prod target_access & prod export_exception (FORBIDDEN!).
	resRepo := mysql.NewResourceRepository(db)
	stgDB, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "im-stg-db", DisplayName: "IM Stg DB",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create stg db: %v", err)
	}
	prodDB, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "im-prod-db", DisplayName: "IM Prod DB",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create prod db: %v", err)
	}
	insertQAR := func(resID uint64, reqKind string) uint64 {
		t.Helper()
		r, iErr := db.Exec(`
			INSERT INTO query_access_requests (requester_user_id, target_resource_id, kind, status, reason, requested_duration_minutes, created_at, updated_at)
			VALUES (?, ?, ?, 'pending', 'need diagnostics', 60, ?, ?)
		`, reqID, resID, reqKind, now, now)
		if iErr != nil {
			t.Fatalf("insert query_access_request: %v", iErr)
		}
		id, _ := r.LastInsertId()
		return uint64(id)
	}
	stgQARID := insertQAR(stgDB.ID, "target_access")
	prodExportQARID := insertQAR(prodDB.ID, "export_exception")
	prodQARID := insertQAR(prodDB.ID, "target_access")

	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_ADMIN", "query_access_request", prodQARID, "approve", "104.1", ""), http.StatusForbidden, "im_callback_production_forbidden")
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_ADMIN", "query_access_request", prodExportQARID, "approve", "104.2", ""), http.StatusForbidden, "im_callback_production_forbidden")
	// Non-admin editor MUST NOT approve query_access_request via IM callback!
	assertAPIErrorCode(t, sendSlack("T_W2_SLACK", "U_APPROVER", "query_access_request", stgQARID, "approve", "104.3", ""), http.StatusForbidden, "forbidden")

	// Happy path 4: WeCom encrypted AES-256-CBC + SHA1 callback approves staging target_access query_access_request!
	{
		innerXML := []byte(fmt.Sprintf(`<xml><ToUserName><![CDATA[WW_W2_CORP]]></ToUserName><FromUserName><![CDATA[wecom_approver]]></FromUserName><EventKey><![CDATA[ch:query_access_request:%d:approve]]></EventKey><TaskId><![CDATA[wecom-qar-1]]></TaskId></xml>`, stgQARID))
		_, encB64 := encryptWeComWave2(t, wecomAESBytes, innerXML, "WW_W2_CORP")
		outerXML := []byte(fmt.Sprintf(`<xml><Encrypt><![CDATA[%s]]></Encrypt></xml>`, encB64))
		wecomNonce := "wecom-n-1"
		sig := signWeComSHA1Wave2(wecomToken, tsSec, wecomNonce, encB64)
		targetURL := fmt.Sprintf("/api/v1/im-callbacks/%s?msg_signature=%s&timestamp=%s&nonce=%s", wecomCfg.CallbackKey, sig, tsSec, wecomNonce)
		req := httptest.NewRequest(http.MethodPost, targetURL, bytes.NewReader(outerXML))
		req.Header.Set("Content-Type", "application/xml")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("WeCom approve staging QAR = %d %s", rec.Code, rec.Body.String())
		}
		var qarStatus string
		if err := db.QueryRow(`SELECT status FROM query_access_requests WHERE id = ?`, stgQARID).Scan(&qarStatus); err != nil || qarStatus != "approved" {
			t.Fatalf("QAR status = %q err=%v, want approved", qarStatus, err)
		}
	}
}

func TestV140Wave2CIWebhooksReceiptsAndChangeGuardrails(t *testing.T) {
	db, router, _, adminToken, _ := setupV140Wave2TestServer(t, "w2_ci", "", nil, nil)

	reqEmail := "ci-requester@example.com"
	appEmail := "ci-approver@example.com"
	_ = insertAuthzTestUser(t, db, reqEmail, "editor")
	_ = insertAuthzTestUser(t, db, appEmail, "editor")
	reqToken := mustLogin(t, router, reqEmail, "secret123")
	appToken := mustLogin(t, router, appEmail, "secret123")

	var prodEnvID, stgEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("lookup prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	stgSvc, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "orders-api", DisplayName: "Orders API Staging",
		EnvironmentID: stgEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create staging service: %v", err)
	}
	prodSvc, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "orders-api", DisplayName: "Orders API Prod",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create prod service: %v", err)
	}

	// Create 4 CI integrations (github_actions staging, gitlab_ci staging, argocd prod with auto-incident, generic staging).
	createCI := func(payload map[string]any) model.CIIntegrationWithSecret {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/admin/ci-integrations", adminToken, payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create CI integration: %d %s", rec.Code, rec.Body.String())
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		var out model.CIIntegrationWithSecret
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode CI integration: %v", err)
		}
		if !strings.HasPrefix(out.Secret, model.CIIntegrationSecretPrefix) {
			t.Fatalf("expected chci_ secret, got %q", out.Secret)
		}
		// GET must NEVER echo secret!
		getRec := doWave2JSON(t, router, http.MethodGet, fmt.Sprintf("/admin/ci-integrations/%d", out.Integration.ID), adminToken, nil)
		if getRec.Code != http.StatusOK || strings.Contains(getRec.Body.String(), out.Secret) {
			t.Fatalf("GET /admin/ci-integrations/%d status=%d or leaked secret", out.Integration.ID, getRec.Code)
		}
		return out
	}
	ghCI := createCI(map[string]any{
		"name": "GH Staging", "provider": "github_actions",
		"allowedEnvironmentId": stgEnvID, "defaultEnvironmentId": stgEnvID,
		"allowedSourceUrlPrefix": "https://github.com/Fanduzi/",
	})
	glCI := createCI(map[string]any{
		"name": "GitLab Staging", "provider": "gitlab_ci",
		"allowedEnvironmentId": stgEnvID, "defaultEnvironmentId": stgEnvID,
	})
	argoProdCI := createCI(map[string]any{
		"name": "ArgoCD Prod", "provider": "argocd",
		"allowedEnvironmentId": prodEnvID, "defaultEnvironmentId": prodEnvID,
		"autoCreateIncidentOnFailure": true,
	})
	genCI := createCI(map[string]any{
		"name": "Generic Staging", "provider": "generic",
		"allowedEnvironmentId": stgEnvID, "defaultEnvironmentId": stgEnvID,
	})

	// Hardened intake checks: gzip 415, oversized >256 KiB 413, uniform 401 on bad auth / Bearer on github_actions / chmp_.
	{
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+ghCI.Integration.IntegrationKey, strings.NewReader(`{}`))
		req.Header.Set("Content-Encoding", "gzip")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("gzip CI webhook = %d, want 415", rec.Code)
		}

		bigReq := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+ghCI.Integration.IntegrationKey, bytes.NewReader(bytes.Repeat([]byte(" "), model.MaxCIWebhookBodyBytes+64)))
		bigRec := httptest.NewRecorder()
		router.ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("oversized CI webhook = %d, want 413", bigRec.Code)
		}

		// github_actions MUST reject bare Bearer token!
		bearerReq := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+ghCI.Integration.IntegrationKey, strings.NewReader(`{}`))
		bearerReq.Header.Set("Authorization", "Bearer "+ghCI.Secret)
		bearerRec := httptest.NewRecorder()
		router.ServeHTTP(bearerRec, bearerReq)
		assertAPIErrorCode(t, bearerRec, http.StatusUnauthorized, "unauthorized")

		// ArgoCD MUST reject chmp_ machine token!
		chmpReq := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+argoProdCI.Integration.IntegrationKey, strings.NewReader(`{}`))
		chmpReq.Header.Set("Authorization", "Bearer chmp_wrong_prefix")
		chmpRec := httptest.NewRecorder()
		router.ServeHTTP(chmpRec, chmpReq)
		assertAPIErrorCode(t, chmpRec, http.StatusUnauthorized, "unauthorized")
	}

	now := time.Now().UTC().Truncate(time.Second)
	tsSec := strconv.FormatInt(now.Unix(), 10)

	// 1. GitHub Actions signed webhook: correlation boundary + allowedSourceUrlPrefix + idempotent replay + conflict + >255 URL!
	sendGH := func(body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+ghCI.Integration.IntegrationKey, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", signGitHubWave2(ghCI.Secret, body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	// Wrong environment (prodSvc on staging-only CI integration) -> 422 ci_correlation_failed!
	wrongEnvBody, _ := json.Marshal(map[string]any{
		"eventId": "gh-wrong-env-1", "serviceId": prodSvc.ID, "status": "completed",
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://github.com/Fanduzi/orders-api/actions/runs/1",
	})
	assertAPIErrorCode(t, sendGH(wrongEnvBody), http.StatusUnprocessableEntity, "ci_correlation_failed")

	// Disallowed sourceUrl prefix -> 400 validation_failed!
	badPrefixBody, _ := json.Marshal(map[string]any{
		"eventId": "gh-bad-prefix-1", "serviceId": stgSvc.ID, "status": "completed",
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://evil.example.com/orders-api/runs/1",
	})
	assertAPIErrorCode(t, sendGH(badPrefixBody), http.StatusBadRequest, "validation_failed")

	// Valid GitHub webhook with >255 char HTTPS sourceUrl -> 200 recorded, replay -> 200 deploymentReplayed=true, conflict -> 409!
	longGHURL := "https://github.com/Fanduzi/orders-api/actions/runs/" + strings.Repeat("1", 260)
	okGHBody, _ := json.Marshal(map[string]any{
		"eventId": "gh-stg-rel-1", "serviceId": stgSvc.ID, "status": "completed",
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": longGHURL,
	})
	rec1 := sendGH(okGHBody)
	if rec1.Code != http.StatusOK {
		t.Fatalf("valid GitHub CI webhook = %d %s", rec1.Code, rec1.Body.String())
	}
	var res1 model.CIWebhookReceiptResult
	_ = json.Unmarshal(rec1.Body.Bytes(), &res1)
	if !res1.DeploymentRecorded || res1.DeploymentReplayed || res1.ServiceID != stgSvc.ID {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	recReplay := sendGH(okGHBody)
	if recReplay.Code != http.StatusOK {
		t.Fatalf("replay GitHub CI webhook = %d %s", recReplay.Code, recReplay.Body.String())
	}
	var resReplay model.CIWebhookReceiptResult
	_ = json.Unmarshal(recReplay.Body.Bytes(), &resReplay)
	if resReplay.DeploymentRecorded || !resReplay.DeploymentReplayed {
		t.Fatalf("expected deploymentReplayed=true, got %+v", resReplay)
	}
	conflictBody, _ := json.Marshal(map[string]any{
		"eventId": "gh-stg-rel-1", "serviceId": stgSvc.ID, "status": "completed",
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://github.com/Fanduzi/orders-api/actions/runs/999",
	})
	assertAPIErrorCode(t, sendGH(conflictBody), http.StatusConflict, "conflict")

	// Deleting in-use CI integration MUST fail with 409 ci_integration_in_use!
	delInUseRec := doWave2JSON(t, router, http.MethodDelete, fmt.Sprintf("/admin/ci-integrations/%d", ghCI.Integration.ID), adminToken, nil)
	assertAPIErrorCode(t, delInUseRec, http.StatusConflict, "ci_integration_in_use")

	// 2. ADR-8 Change Transition Guardrails via GitLab CI & Generic HMAC!
	createChangeForSvc := func(title string, svcID, envID uint64, submit, approve bool) model.ChangeRequest {
		t.Helper()
		cRec := doWave2JSON(t, router, http.MethodPost, "/changes", reqToken, map[string]any{
			"title": title, "description": "ci guardrail test", "changeType": "deployment", "riskLevel": "low",
			"resourceId": svcID, "scopeEnvironmentId": envID, "scopeOwnerId": ownerID,
		})
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create change: %d %s", cRec.Code, cRec.Body.String())
		}
		var ch model.ChangeRequest
		_ = json.Unmarshal(cRec.Body.Bytes(), &ch)
		if submit {
			sRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/submit", ch.ID), reqToken, nil)
			if sRec.Code != http.StatusOK {
				t.Fatalf("submit change: %d %s", sRec.Code, sRec.Body.String())
			}
		}
		if approve {
			tok := appToken
			if envID == prodEnvID {
				tok = adminToken
			}
			aRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/approve", ch.ID), tok, map[string]any{})
			if aRec.Code != http.StatusOK {
				t.Fatalf("approve change: %d %s", aRec.Code, aRec.Body.String())
			}
			_ = json.Unmarshal(aRec.Body.Bytes(), &ch)
		}
		return ch
	}

	sendGitLab := func(body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+glCI.Integration.IntegrationKey, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Gitlab-Token", glCI.Secret)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 2a. Pending-approval change MUST NOT self-approve -> 409 change_invalid_transition!
	pendingChg := createChangeForSvc("Pending CI Change", stgSvc.ID, stgEnvID, true, false)
	bPending, _ := json.Marshal(map[string]any{
		"eventId": "gl-pending-1", "serviceId": stgSvc.ID, "status": "completed", "changeKey": pendingChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://gitlab.example.com/platform/orders/-/pipelines/101",
	})
	assertAPIErrorCode(t, sendGitLab(bPending), http.StatusConflict, "change_invalid_transition")

	// 2b. Scope mismatch (prod change linked from staging deploy) -> 409 change_scope_mismatch!
	prodChg := createChangeForSvc("Prod Approved Change", prodSvc.ID, prodEnvID, true, true)
	bScope, _ := json.Marshal(map[string]any{
		"eventId": "gl-scope-1", "serviceId": stgSvc.ID, "status": "completed", "changeKey": prodChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://gitlab.example.com/platform/orders/-/pipelines/102",
	})
	assertAPIErrorCode(t, sendGitLab(bScope), http.StatusConflict, "change_scope_mismatch")

	// 2c. Expired approval (and P2-2: NULL approval_expires_at) -> 409 change_approval_expired!
	expiredChg := createChangeForSvc("Expired Approval Change", stgSvc.ID, stgEnvID, true, true)
	if _, err := db.Exec(`UPDATE change_requests SET approval_expires_at = ? WHERE id = ?`, now.Add(-time.Hour), expiredChg.ID); err != nil {
		t.Fatalf("backdate approval_expires_at: %v", err)
	}
	bExp, _ := json.Marshal(map[string]any{
		"eventId": "gl-exp-1", "serviceId": stgSvc.ID, "status": "completed", "changeKey": expiredChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://gitlab.example.com/platform/orders/-/pipelines/103",
	})
	assertAPIErrorCode(t, sendGitLab(bExp), http.StatusConflict, "change_approval_expired")
	if _, err := db.Exec(`UPDATE change_requests SET approval_expires_at = NULL WHERE id = ?`, expiredChg.ID); err != nil {
		t.Fatalf("clear approval_expires_at: %v", err)
	}
	assertAPIErrorCode(t, sendGitLab(bExp), http.StatusConflict, "change_approval_expired")

	// 2d. Spec tamper (corrupt spec_sha256) -> 409 change_spec_changed!
	tamperedChg := createChangeForSvc("Tampered Spec Change", stgSvc.ID, stgEnvID, true, true)
	if _, err := db.Exec(`UPDATE change_requests SET spec_sha256 = UNHEX(REPEAT('0', 64)) WHERE id = ?`, tamperedChg.ID); err != nil {
		t.Fatalf("tamper spec_sha256: %v", err)
	}
	bTamper, _ := json.Marshal(map[string]any{
		"eventId": "gl-tamper-1", "serviceId": stgSvc.ID, "status": "completed", "changeKey": tamperedChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://gitlab.example.com/platform/orders/-/pipelines/104",
	})
	assertAPIErrorCode(t, sendGitLab(bTamper), http.StatusConflict, "change_spec_changed")

	// 2e. Active change_freeze -> 409 change_freeze_active (NEVER overrides freeze!).
	frozenChg := createChangeForSvc("Frozen CI Change", stgSvc.ID, stgEnvID, true, true)
	freezeRec := doWave2JSON(t, router, http.MethodPost, "/governance-windows", adminToken, map[string]any{
		"windowKind": "change_freeze", "name": "CI Test Freeze",
		"scopeEnvironmentId": stgEnvID,
		"startsAt":           now.Add(-10 * time.Minute).Format(time.RFC3339),
		"endsAt":             now.Add(2 * time.Hour).Format(time.RFC3339),
	})
	if freezeRec.Code != http.StatusCreated {
		t.Fatalf("create change_freeze: %d %s", freezeRec.Code, freezeRec.Body.String())
	}
	var freezeWin struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(freezeRec.Body.Bytes(), &freezeWin)
	bFrozen, _ := json.Marshal(map[string]any{
		"eventId": "gl-frozen-1", "serviceId": stgSvc.ID, "status": "started", "changeKey": frozenChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://gitlab.example.com/platform/orders/-/pipelines/105",
	})
	assertAPIErrorCode(t, sendGitLab(bFrozen), http.StatusConflict, "change_freeze_active")

	// Cancel the freeze, then verify Generic HMAC advances approved -> executing -> completed!
	if cRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/governance-windows/%d/cancel", freezeWin.ID), adminToken, map[string]any{"reason": "done"}); cRec.Code != http.StatusOK {
		t.Fatalf("cancel freeze: %d %s", cRec.Code, cRec.Body.String())
	}
	sendGeneric := func(body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+genCI.Integration.IntegrationKey, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-ControlHub-Timestamp", tsSec)
		req.Header.Set("X-ControlHub-Signature-256", signControlHubCIWave2(genCI.Secret, tsSec, body))
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	bStart, _ := json.Marshal(map[string]any{
		"eventId": "gen-start-1", "serviceId": stgSvc.ID, "status": "started", "changeKey": frozenChg.ChangeKey,
		"deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://ci.example.com/builds/start-1",
	})
	startRec := sendGeneric(bStart)
	if startRec.Code != http.StatusOK {
		t.Fatalf("generic CI start change = %d %s", startRec.Code, startRec.Body.String())
	}
	var startRes model.CIWebhookReceiptResult
	_ = json.Unmarshal(startRec.Body.Bytes(), &startRes)
	if !startRes.ChangeTransitioned || startRes.ChangeStatus != model.ChangeStatusExecuting {
		t.Fatalf("expected change executing, got %+v", startRes)
	}
	bDone, _ := json.Marshal(map[string]any{
		"eventId": "gen-done-1", "serviceId": stgSvc.ID, "status": "completed", "changeKey": frozenChg.ChangeKey,
		"deployedAt": now.Add(time.Second).Format(time.RFC3339), "sourceUrl": "https://ci.example.com/builds/done-1",
	})
	doneRec := sendGeneric(bDone)
	if doneRec.Code != http.StatusOK {
		t.Fatalf("generic CI complete change = %d %s", doneRec.Code, doneRec.Body.String())
	}
	var doneRes model.CIWebhookReceiptResult
	_ = json.Unmarshal(doneRec.Body.Bytes(), &doneRes)
	if !doneRes.ChangeTransitioned || doneRes.ChangeStatus != model.ChangeStatusCompleted {
		t.Fatalf("expected change completed, got %+v", doneRes)
	}

	// 3. Auto-Incident on failed production deploy via ArgoCD Bearer chci_: deduplicated & sanitized!
	sendArgo := func(body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/ci-webhooks/"+argoProdCI.Integration.IntegrationKey, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+argoProdCI.Secret)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	rawCILogMarker := "SECRET_RAW_CI_STACKTRACE_NEVER_OUTBOX"
	bFail1, _ := json.Marshal(map[string]any{
		"eventId": "argo-fail-1", "serviceName": "orders-api", "environment": "production", "status": "failed",
		"summary": rawCILogMarker, "deployedAt": now.Format(time.RFC3339), "sourceUrl": "https://argocd.example.com/applications/orders-api-prod",
	})
	fRec1 := sendArgo(bFail1)
	if fRec1.Code != http.StatusOK {
		t.Fatalf("ArgoCD failed prod deploy #1 = %d %s", fRec1.Code, fRec1.Body.String())
	}
	var fRes1 model.CIWebhookReceiptResult
	_ = json.Unmarshal(fRec1.Body.Bytes(), &fRes1)
	if !fRes1.IncidentCreated || fRes1.IncidentKey == "" {
		t.Fatalf("expected IncidentCreated=true, got %+v", fRes1)
	}
	// Verify outbox payload for incident.triggered contains ZERO raw CI log text!
	var incOutboxRaw string
	if err := db.QueryRow(`SELECT payload_json FROM ops_event_outbox WHERE event_type = 'incident.triggered' ORDER BY id DESC LIMIT 1`).Scan(&incOutboxRaw); err != nil {
		t.Fatalf("lookup incident.triggered outbox: %v", err)
	}
	if strings.Contains(incOutboxRaw, rawCILogMarker) {
		t.Fatalf("raw CI summary leaked into incident.triggered outbox: %s", incOutboxRaw)
	}

	// Second failed prod deploy for same service MUST deduplicate into the SAME open incident!
	bFail2, _ := json.Marshal(map[string]any{
		"eventId": "argo-fail-2", "serviceName": "orders-api", "environment": "production", "status": "failed",
		"deployedAt": now.Add(2 * time.Second).Format(time.RFC3339), "sourceUrl": "https://argocd.example.com/applications/orders-api-prod",
	})
	fRec2 := sendArgo(bFail2)
	if fRec2.Code != http.StatusOK {
		t.Fatalf("ArgoCD failed prod deploy #2 = %d %s", fRec2.Code, fRec2.Body.String())
	}
	var fRes2 model.CIWebhookReceiptResult
	_ = json.Unmarshal(fRec2.Body.Bytes(), &fRes2)
	if fRes2.IncidentCreated || fRes2.IncidentKey != fRes1.IncidentKey {
		t.Fatalf("expected deduplicated incident %q (created=false), got %+v", fRes1.IncidentKey, fRes2)
	}

	// P1-2 regression: Resolve the incident, then replay exact argo-fail-1 -> MUST NOT create a new incident or add timeline notes!
	if _, err := db.Exec(`UPDATE incidents SET status = 'resolved', resolved_at = NOW(6) WHERE incident_key = ?`, fRes1.IncidentKey); err != nil {
		t.Fatalf("resolve auto-incident: %v", err)
	}
	var incCountBefore, tlCountBefore int
	_ = db.QueryRow(`SELECT COUNT(*) FROM incidents`).Scan(&incCountBefore)
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events`).Scan(&tlCountBefore)
	fRecReplay := sendArgo(bFail1)
	if fRecReplay.Code != http.StatusOK {
		t.Fatalf("ArgoCD replay failed prod deploy = %d %s", fRecReplay.Code, fRecReplay.Body.String())
	}
	var fResReplay model.CIWebhookReceiptResult
	_ = json.Unmarshal(fRecReplay.Body.Bytes(), &fResReplay)
	if !fResReplay.DeploymentReplayed || fResReplay.DeploymentRecorded || fResReplay.IncidentCreated || fResReplay.IncidentKey != "" {
		t.Fatalf("P1-2: replay must skip incident creation/timeline, got %+v", fResReplay)
	}
	var incCountAfter, tlCountAfter int
	_ = db.QueryRow(`SELECT COUNT(*) FROM incidents`).Scan(&incCountAfter)
	_ = db.QueryRow(`SELECT COUNT(*) FROM incident_timeline_events`).Scan(&tlCountAfter)
	if incCountAfter != incCountBefore || tlCountAfter != tlCountBefore {
		t.Fatalf("P1-2: replay modified incidents (%d->%d) or timeline (%d->%d)", incCountBefore, incCountAfter, tlCountBefore, tlCountAfter)
	}
}

func TestV140Wave2VaultRewrapAPIAndCLI(t *testing.T) {
	keyV1 := bytes.Repeat([]byte{0x11}, credvault.KeySizeBytes)
	keyV2 := bytes.Repeat([]byte{0x22}, credvault.KeySizeBytes)
	keyV3 := bytes.Repeat([]byte{0x33}, credvault.KeySizeBytes)

	db, routerV1, _, adminTokenV1, _ := setupV140Wave2TestServer(t, "w2_rewrap", "k_v1", keyV1, nil)

	// Seed 1 IM callback (with BOTH signingSecret & verificationToken) and 1 CI integration under k_v1.
	slackSecret := "rewrap-slack-secret-1234"
	verToken := "rewrap-ver-token-5678"
	imRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/im-callbacks", adminTokenV1, map[string]any{
		"name": "Rewrap Feishu", "provider": "feishu", "expectedTenantId": "T_REWRAP", "signingSecret": slackSecret, "verificationToken": verToken,
	})
	if imRec.Code != http.StatusCreated {
		t.Fatalf("create IM callback under k_v1: %d %s", imRec.Code, imRec.Body.String())
	}
	var imCfg model.IMCallbackConfig
	_ = json.Unmarshal(imRec.Body.Bytes(), &imCfg)

	ciRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/ci-integrations", adminTokenV1, map[string]any{
		"name": "Rewrap GH", "provider": "github_actions",
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("create CI integration under k_v1: %d %s", ciRec.Code, ciRec.Body.String())
	}
	var ciOut model.CIIntegrationWithSecret
	_ = json.Unmarshal(ciRec.Body.Bytes(), &ciOut)

	// Boot v2 router (primary=k_v2, legacy=k_v1) and run HTTP rewrap endpoints!
	depsV2, partsV2 := serverboot.Build(db, config.Config{
		JWTSecret:                      authzIntegrationSecret,
		CredentialEncryptionKeyID:      "k_v2",
		CredentialEncryptionKey:        keyV2,
		CredentialEncryptionLegacyKeys: map[string][]byte{"k_v1": keyV1},
		WebhookAllowPrivateURLs:        true,
	})
	t.Cleanup(partsV2.Close)
	routerV2 := api.NewRouter(depsV2)
	adminTokenV2 := mustLogin(t, routerV2, "v140-w2-admin@example.com", "secret123")

	imRewrapRec := doWave2JSON(t, routerV2, http.MethodPost, "/admin/im-callbacks/rewrap", adminTokenV2, nil)
	if imRewrapRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/im-callbacks/rewrap = %d %s", imRewrapRec.Code, imRewrapRec.Body.String())
	}
	var imRewrapRes model.QueryCredentialSecretRewrapResult
	_ = json.Unmarshal(imRewrapRec.Body.Bytes(), &imRewrapRes)
	if imRewrapRes.PrimaryKeyID != "k_v2" || imRewrapRes.RewrappedCount != 1 {
		t.Fatalf("im rewrap result = %+v, want primary=k_v2 rewrapped=1", imRewrapRes)
	}

	ciRewrapRec := doWave2JSON(t, routerV2, http.MethodPost, "/admin/ci-integrations/rewrap", adminTokenV2, nil)
	if ciRewrapRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/ci-integrations/rewrap = %d %s", ciRewrapRec.Code, ciRewrapRec.Body.String())
	}
	var ciRewrapRes model.QueryCredentialSecretRewrapResult
	_ = json.Unmarshal(ciRewrapRec.Body.Bytes(), &ciRewrapRes)
	if ciRewrapRes.PrimaryKeyID != "k_v2" || ciRewrapRes.RewrappedCount != 1 {
		t.Fatalf("ci rewrap result = %+v, want primary=k_v2 rewrapped=1", ciRewrapRes)
	}

	var sigKID, verKID, ciKID string
	if err := db.QueryRow(`SELECT signing_secret_key_id, verification_token_key_id FROM im_callback_configs WHERE id = ?`, imCfg.ID).Scan(&sigKID, &verKID); err != nil {
		t.Fatalf("check im key IDs: %v", err)
	}
	if err := db.QueryRow(`SELECT secret_key_id FROM ci_integrations WHERE id = ?`, ciOut.Integration.ID).Scan(&ciKID); err != nil {
		t.Fatalf("check ci key ID: %v", err)
	}
	if sigKID != "k_v2" || verKID != "k_v2" || ciKID != "k_v2" {
		t.Fatalf("after API rewrap key IDs = (%q,%q,%q), want all k_v2", sigKID, verKID, ciKID)
	}

	// Now rotate k_v2 -> k_v3 via CLI opscli.RunVaultRewrap!
	ringV3, err := credvault.NewKeyring("k_v3", keyV3, map[string][]byte{"k_v2": keyV2})
	if err != nil {
		t.Fatalf("NewKeyring v3: %v", err)
	}
	cliRes, err := opscli.RunVaultRewrap(context.Background(), db, ringV3)
	if err != nil {
		t.Fatalf("opscli.RunVaultRewrap v3: %v", err)
	}
	if cliRes.PrimaryKeyID != "k_v3" || cliRes.RewrappedCount < 2 {
		t.Fatalf("CLI rewrap result = %+v, want primary=k_v3 rewrapped>=2", cliRes)
	}
	if err := db.QueryRow(`SELECT signing_secret_key_id, verification_token_key_id FROM im_callback_configs WHERE id = ?`, imCfg.ID).Scan(&sigKID, &verKID); err != nil {
		t.Fatalf("check im key IDs after CLI rewrap: %v", err)
	}
	if err := db.QueryRow(`SELECT secret_key_id FROM ci_integrations WHERE id = ?`, ciOut.Integration.ID).Scan(&ciKID); err != nil {
		t.Fatalf("check ci key ID after CLI rewrap: %v", err)
	}
	if sigKID != "k_v3" || verKID != "k_v3" || ciKID != "k_v3" {
		t.Fatalf("after CLI rewrap key IDs = (%q,%q,%q), want all k_v3", sigKID, verKID, ciKID)
	}

	// Boot v3-ONLY router (k_v1 and k_v2 dropped!) and prove live Feishu challenge still decrypts & verifies!
	depsV3, partsV3 := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k_v3",
		CredentialEncryptionKey:   keyV3,
		WebhookAllowPrivateURLs:   true,
	})
	t.Cleanup(partsV3.Close)
	routerV3 := api.NewRouter(depsV3)

	tsSec := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	chalBody := []byte(fmt.Sprintf(`{"type":"url_verification","challenge":"after_v3_rewrap","token":"%s"}`, verToken))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+imCfg.CallbackKey, bytes.NewReader(chalBody))
	req.Header.Set("X-Lark-Request-Timestamp", tsSec)
	req.Header.Set("X-Lark-Request-Nonce", "rewrap-nonce")
	req.Header.Set("X-Lark-Signature", signFeishuWave2(slackSecret, tsSec, "rewrap-nonce", chalBody))
	rec := httptest.NewRecorder()
	routerV3.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"after_v3_rewrap"`) {
		t.Fatalf("v3-only Feishu callback after CLI rewrap = %d %s", rec.Code, rec.Body.String())
	}
}

func TestV140Wave2CloudDiscoverySourceClassification(t *testing.T) {
	db, router, _, adminToken, _ := setupV140Wave2TestServer(t, "w2_cloud", "", nil, nil)

	var stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	// Provision machine principal credential with inventory:ingest scope.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/admin/machine-principals", adminToken, map[string]any{
		"name": "w2-cloud-collector", "scopes": []string{"inventory:ingest"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create machine principal: %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpResp model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpResp); err != nil || mpResp.Secret == "" {
		t.Fatalf("decode machine credential token: %v body=%s", err, mpRec.Body.String())
	}

	// Start real ControlHub test HTTP server + mock AWS TLS server.
	chSrv := httptest.NewServer(router)
	defer chSrv.Close()

	awsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		switch r.Form.Get("Action") {
		case "DescribeInstances":
			_, _ = w.Write([]byte(`<DescribeInstancesResponse><reservationSet><item><instancesSet><item>
				<instanceId>i-w2cloud01</instanceId><privateIpAddress>10.99.1.5</privateIpAddress>
				<privateDnsName>ip-10-99-1-5.ec2.internal</privateDnsName><platformDetails>Linux/UNIX</platformDetails>
				<instanceState><name>running</name></instanceState>
				<tagSet><item><key>Name</key><value>cloud-orders-01</value></item></tagSet>
			</item></instancesSet></item></reservationSet></DescribeInstancesResponse>`))
		case "DescribeDBInstances":
			_, _ = w.Write([]byte(`<DescribeDBInstancesResponse><DescribeDBInstancesResult><DBInstances><DBInstance>
				<DBInstanceIdentifier>cloud-orders-pg</DBInstanceIdentifier><Engine>postgres</Engine><EngineVersion>16.4</EngineVersion>
				<DBInstanceStatus>available</DBInstanceStatus><Endpoint><Address>cloud-orders.rds.amazonaws.com</Address><Port>5432</Port></Endpoint>
			</DBInstance></DBInstances></DescribeDBInstancesResult></DescribeDBInstancesResponse>`))
		case "DescribeCacheClusters":
			_, _ = w.Write([]byte(`<DescribeCacheClustersResponse><DescribeCacheClustersResult><CacheClusters><CacheCluster>
				<CacheClusterId>cloud-orders-redis</CacheClusterId><Engine>redis</Engine><EngineVersion>7.1</EngineVersion>
				<CacheClusterStatus>available</CacheClusterStatus><ConfigurationEndpoint><Address>cloud-orders.cache.amazonaws.com</Address><Port>6379</Port></ConfigurationEndpoint>
			</CacheCluster></CacheClusters></DescribeCacheClustersResult></DescribeCacheClustersResponse>`))
		case "DescribeLoadBalancers":
			_, _ = w.Write([]byte(`<DescribeLoadBalancersResponse><DescribeLoadBalancersResult><LoadBalancers><member>
				<LoadBalancerArn>arn:aws:elasticloadbalancing:us-east-1:111:loadbalancer/app/cloud-orders-alb/1</LoadBalancerArn>
				<LoadBalancerName>cloud-orders-alb</LoadBalancerName><DNSName>cloud-orders-alb.us-east-1.elb.amazonaws.com</DNSName>
				<State><Code>active</Code></State>
			</member></LoadBalancers></DescribeLoadBalancersResult></DescribeLoadBalancersResponse>`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer awsSrv.Close()

	cfg := opscli.CollectCloudConfig{
		Provider:         opscli.CloudProviderAWS,
		Region:           "us-east-1",
		Environment:      strconv.FormatUint(stgEnvID, 10),
		ServerURL:        chSrv.URL,
		Token:            mpResp.Secret,
		AutoConfirm:      true,
		ControlHubClient: chSrv.Client(),
	}.WithCloudTestHooks(awsSrv.Client(), map[string]string{
		"ec2":                  awsSrv.URL,
		"rds":                  awsSrv.URL,
		"elasticache":          awsSrv.URL,
		"elasticloadbalancing": awsSrv.URL,
	}, func(k string) string {
		if k == "AWS_ACCESS_KEY_ID" {
			return "AKIA_W2_TEST"
		}
		if k == "AWS_SECRET_ACCESS_KEY" {
			return "SECRET_W2_TEST"
		}
		return ""
	})

	summary, err := opscli.RunCollectCloud(context.Background(), cfg, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("opscli.RunCollectCloud end-to-end: %v", err)
	}
	if !summary.Confirmed || summary.CreatedCount != 4 || summary.ScanResult != model.CollectorScanResultComplete {
		t.Fatalf("unexpected cloud collect summary: %+v", summary)
	}

	// Verify GET /ops/discovery-runs?source=cloud returns source="cloud"!
	runsRec := doWave2JSON(t, router, http.MethodGet, "/ops/discovery-runs?source=cloud", adminToken, nil)
	if runsRec.Code != http.StatusOK {
		t.Fatalf("GET /ops/discovery-runs?source=cloud = %d %s", runsRec.Code, runsRec.Body.String())
	}
	var runsResp model.DiscoveryRunListResponse
	if err := json.Unmarshal(runsRec.Body.Bytes(), &runsResp); err != nil {
		t.Fatalf("decode discovery runs: %v", err)
	}
	if len(runsResp.Items) != 1 || runsResp.Items[0].Source != model.DiscoveryRunSourceCloud || runsResp.Items[0].CreatedCount != 4 {
		t.Fatalf("expected 1 cloud discovery run with createdCount=4, got %+v", runsResp.Items)
	}
}
