//go:build integration

package integration

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/totp"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func writeTLSServerCAPEM(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: srv.Certificate().Raw,
	})
	caPath := filepath.Join(t.TempDir(), "mock-kms-ca.pem")
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatalf("write mock KMS CA PEM: %v", err)
	}
	return caPath
}

func startMockVaultTransitTLSServer(t *testing.T, expectedToken, keyName string) (*httptest.Server, string) {
	t.Helper()
	kek := bytes.Repeat([]byte{0x5a, 0xa5}, 16)
	block, err := aes.NewCipher(kek)
	if err != nil {
		t.Fatalf("aes.NewCipher mock KEK: %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM mock KEK: %v", err)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Token") != expectedToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/transit/keys/"+keyName:
			_, _ = w.Write([]byte(fmt.Sprintf(`{"data":{"name":%q,"latest_version":1,"type":"aes256-gcm96"}}`, keyName)))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transit/datakey/plaintext/"+keyName:
			dek := make([]byte, 32)
			if _, err := rand.Read(dek); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			nonce := make([]byte, aead.NonceSize())
			if _, err := rand.Read(nonce); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			sealed := aead.Seal(nonce, nonce, dek, []byte(keyName))
			ct := "vault:v1:" + base64.StdEncoding.EncodeToString(sealed)
			resp := map[string]any{
				"data": map[string]any{
					"plaintext":  base64.StdEncoding.EncodeToString(dek),
					"ciphertext": ct,
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/transit/decrypt/"+keyName:
			var req struct {
				Ciphertext string `json:"ciphertext"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rawB64 := strings.TrimPrefix(req.Ciphertext, "vault:v1:")
			sealed, err := base64.StdEncoding.DecodeString(rawB64)
			if err != nil || len(sealed) <= aead.NonceSize() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			dek, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(keyName))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			resp := map[string]any{
				"data": map[string]any{
					"plaintext": base64.StdEncoding.EncodeToString(dek),
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, writeTLSServerCAPEM(t, srv)
}

func startMockHTTPKMSTLSServer(t *testing.T, expectedToken, keyID string) (*httptest.Server, string) {
	t.Helper()
	kek := bytes.Repeat([]byte{0x77, 0x33}, 16)
	block, err := aes.NewCipher(kek)
	if err != nil {
		t.Fatalf("aes.NewCipher mock HTTP KEK: %v", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("cipher.NewGCM mock HTTP KEK: %v", err)
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+expectedToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/health":
			_, _ = w.Write([]byte(fmt.Sprintf(`{"status":"ok","keyId":%q,"keyVersion":"1"}`, keyID)))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/wrap":
			var req struct {
				KeyID        string `json:"keyId"`
				PlaintextDEK string `json:"plaintextDek"`
				AAD          string `json:"aad"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pt, err := base64.StdEncoding.DecodeString(req.PlaintextDEK)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			nonce := make([]byte, aead.NonceSize())
			_, _ = rand.Read(nonce)
			sealed := aead.Seal(nonce, nonce, pt, []byte(req.AAD))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keyId":      keyID,
				"wrappedDek": base64.StdEncoding.EncodeToString(sealed),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/unwrap":
			var req struct {
				KeyID      string `json:"keyId"`
				WrappedDEK string `json:"wrappedDek"`
				AAD        string `json:"aad"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sealed, err := base64.StdEncoding.DecodeString(req.WrappedDEK)
			if err != nil || len(sealed) <= aead.NonceSize() {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pt, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(req.AAD))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"plaintextDek": base64.StdEncoding.EncodeToString(pt),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, writeTLSServerCAPEM(t, srv)
}

func assertTableIndexExists(t *testing.T, db *sql.DB, tableName, indexName string) {
	t.Helper()
	var cnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`, tableName, indexName).Scan(&cnt); err != nil {
		t.Fatalf("check index %s.%s: %v", tableName, indexName, err)
	}
	if cnt == 0 {
		t.Fatalf("expected index %s on table %s", indexName, tableName)
	}
}

func TestV150Wave1_Migration00059_UpDownUp_And_GuardedRollback(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("m59_guard")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.UpTo(db, ".", 58); err != nil {
		t.Fatalf("goose UpTo(58): %v", err)
	}
	if err := goose.UpTo(db, ".", 59); err != nil {
		t.Fatalf("goose UpTo(59): %v", err)
	}

	if !tableExists(t, db, "compliance_evidence_exports") {
		t.Fatal("expected table compliance_evidence_exports after UpTo(59)")
	}
	assertTableIndexExists(t, db, "query_executions", "idx_query_executions_created")
	assertTableIndexExists(t, db, "query_access_requests", "idx_qar_created")

	// Insert one ledger row and prove guarded Down refuses rollback with SQLSTATE 45000.
	adminID := insertAuthzTestUser(t, db, "m59-admin@example.com", "admin")
	now := time.Now().UTC().Truncate(time.Microsecond)
	shaHex := strings.Repeat("a", 64)
	if _, err := db.Exec(`
		INSERT INTO compliance_evidence_exports
			(export_key, exported_by_user_id, window_from, window_to, artifacts_json, max_rows_per_artifact, total_rows, truncated, archive_bytes, manifest_sha256, archive_sha256, created_at)
		VALUES
			('exp-m59-guard-1', ?, ?, ?, JSON_ARRAY('posture_summary'), 5000, 10, 0, 2048, ?, ?, ?)
	`, adminID, now.Add(-24*time.Hour), now, shaHex, shaHex, now); err != nil {
		t.Fatalf("insert compliance_evidence_exports row: %v", err)
	}

	downErr := goose.DownTo(db, ".", 58)
	if downErr == nil {
		t.Fatal("expected guarded DownTo(58) to refuse rollback while compliance_evidence_exports rows exist")
	}
	if !strings.Contains(downErr.Error(), "compliance_evidence_exports") {
		t.Fatalf("expected guarded Down error mentioning compliance_evidence_exports, got: %v", downErr)
	}

	// Empty the table; DownTo(58) must now succeed and drop both indexes and the table cleanly.
	if _, err := db.Exec(`DELETE FROM compliance_evidence_exports`); err != nil {
		t.Fatalf("delete compliance_evidence_exports: %v", err)
	}
	if err := goose.DownTo(db, ".", 58); err != nil {
		t.Fatalf("expected DownTo(58) to succeed after clearing ledger: %v", err)
	}
	if tableExists(t, db, "compliance_evidence_exports") {
		t.Fatal("compliance_evidence_exports must be dropped after DownTo(58)")
	}
	var qeIdxCount, qarIdxCount int
	_ = db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'query_executions' AND index_name = 'idx_query_executions_created'`).Scan(&qeIdxCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = 'query_access_requests' AND index_name = 'idx_qar_created'`).Scan(&qarIdxCount)
	if qeIdxCount != 0 || qarIdxCount != 0 {
		t.Fatalf("time-leading indexes must be dropped on DownTo(58), got qe=%d qar=%d", qeIdxCount, qarIdxCount)
	}

	// Re-apply 00059 cleanly.
	if err := goose.UpTo(db, ".", 59); err != nil {
		t.Fatalf("re-apply UpTo(59): %v", err)
	}
	if !tableExists(t, db, "compliance_evidence_exports") {
		t.Fatal("compliance_evidence_exports must exist after re-applying 00059")
	}
	assertTableIndexExists(t, db, "query_executions", "idx_query_executions_created")
	assertTableIndexExists(t, db, "query_access_requests", "idx_qar_created")
}

func TestV150Wave1_All7Tables_EnvToMockKMS_And_Rollback_EndToEnd(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("v150_kms7")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const (
		adminEmail  = "v150-kms-admin@example.com"
		editorEmail = "v150-kms-mfa-editor@example.com"
	)
	insertAuthzTestUser(t, db, adminEmail, "admin")
	editorID := insertAuthzTestUser(t, db, editorEmail, "editor")

	var stgEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("lookup staging env: %v", err)
	}

	keyV1 := bytes.Repeat([]byte{0x19}, credvault.KeySizeBytes)
	keyV2 := bytes.Repeat([]byte{0x2b}, credvault.KeySizeBytes)

	// Step A: Boot server with env primary key k1 (cv1.k1.) and seed ALL 7 Vault-sealed tables.
	clk := &mfaTestClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	cfgV1 := config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyV1,
		WebhookAllowPrivateURLs:   true,
	}
	depsV1, partsV1 := serverboot.Build(db, cfgV1)
	defer partsV1.Close()
	depsV1.AuthService.WithClock(clk.Now)
	partsV1.UserMFAService.WithClock(clk)
	routerV1 := api.NewRouter(depsV1)

	adminTokenV1 := mustLogin(t, routerV1, adminEmail, "secret123")
	editorTokenV1 := mustLogin(t, routerV1, editorEmail, "secret123")

	// 1. query_credential_secrets
	const credRef = "V150_ORDERS_RO"
	const credDSN = "ro_user:v150-dsn-secret@tcp(127.0.0.1:3306)/orders"
	if rec := doWave2JSON(t, routerV1, http.MethodPut, "/admin/query-credential-secrets/"+credRef, adminTokenV1, map[string]any{"dsn": credDSN}); rec.Code != http.StatusOK {
		t.Fatalf("1/7 seed query_credential_secrets: %d %s", rec.Code, rec.Body.String())
	}

	// 2. governance_webhooks (both url_ciphertext and signing_secret_ciphertext)
	whSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer whSink.Close()
	const whSigningSecret = "whsec_v150_kms_signing_secret_012345"
	whRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/webhooks", adminTokenV1, map[string]any{
		"name": "V150 KMS Hook", "url": whSink.URL, "signingSecret": whSigningSecret,
		"eventTypes": []string{"incident.triggered"}, "payloadFormat": "controlhub",
	})
	if whRec.Code != http.StatusCreated {
		t.Fatalf("2/7 seed governance_webhooks: %d %s", whRec.Code, whRec.Body.String())
	}
	var whCreated model.GovernanceWebhook
	_ = json.Unmarshal(whRec.Body.Bytes(), &whCreated)

	// 3. user_mfa_totp (enroll + verify with real TOTP)
	enrRec := doBearerBody(t, routerV1, http.MethodPost, "/me/mfa/totp/enroll", "", editorTokenV1)
	if enrRec.Code != http.StatusOK {
		t.Fatalf("3/7 enroll user_mfa_totp: %d %s", enrRec.Code, enrRec.Body.String())
	}
	var mfaEnr model.UserMFATOTPEnrollResponse
	if err := json.Unmarshal(enrRec.Body.Bytes(), &mfaEnr); err != nil || mfaEnr.Secret == "" {
		t.Fatalf("decode MFA enroll: %v body=%s", err, enrRec.Body.String())
	}
	code0, err := totp.GenerateCode(mfaEnr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T0): %v", err)
	}
	if verRec := doBearerBody(t, routerV1, http.MethodPost, "/me/mfa/totp/verify", fmt.Sprintf(`{"code":%q}`, code0), editorTokenV1); verRec.Code != http.StatusOK {
		t.Fatalf("3/7 verify user_mfa_totp: %d %s", verRec.Code, verRec.Body.String())
	}

	// 4. alert_integrations (HMAC enabled -> secret_ciphertext)
	alertRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/alert-integrations", adminTokenV1, map[string]any{
		"name": "V150 HMAC Alert", "provider": "alertmanager", "hmacEnabled": true,
	})
	if alertRec.Code != http.StatusCreated {
		t.Fatalf("4/7 seed alert_integrations: %d %s", alertRec.Code, alertRec.Body.String())
	}
	var alertCreated model.AlertIntegrationWithSecret
	_ = json.Unmarshal(alertRec.Body.Bytes(), &alertCreated)

	// 5. runbook_targets
	const rbSecret = "v150-runbook-bearer-token-9876"
	rbRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/runbook-targets", adminTokenV1, model.RunbookTargetCreateRequest{
		Name: "V150 Staging Webhook Target", TargetType: model.RunbookTargetTypeWebhook, ScopeEnvironmentID: &stgEnvID, AuthSecret: rbSecret,
		Config: model.RunbookTargetConfig{Webhook: &model.WebhookTargetConfig{URL: whSink.URL, Method: "POST", AuthMode: model.RunbookWebhookAuthBearer, TimeoutSeconds: 5}},
	})
	if rbRec.Code != http.StatusCreated {
		t.Fatalf("5/7 seed runbook_targets: %d %s", rbRec.Code, rbRec.Body.String())
	}
	var rbCreated model.RunbookTarget
	_ = json.Unmarshal(rbRec.Body.Bytes(), &rbCreated)

	// 6. im_callback_configs (both signing_secret_ciphertext and verification_token_ciphertext)
	const imSignSecret = "v150-im-feishu-sign-secret-1234"
	const imVerToken = "v150-im-feishu-ver-token-5678"
	imRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/im-callbacks", adminTokenV1, map[string]any{
		"name": "V150 Feishu Callback", "provider": "feishu", "expectedTenantId": "T_V150",
		"signingSecret": imSignSecret, "verificationToken": imVerToken,
	})
	if imRec.Code != http.StatusCreated {
		t.Fatalf("6/7 seed im_callback_configs: %d %s", imRec.Code, imRec.Body.String())
	}
	var imCreated model.IMCallbackConfig
	_ = json.Unmarshal(imRec.Body.Bytes(), &imCreated)

	// 7. ci_integrations
	ciRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/ci-integrations", adminTokenV1, map[string]any{
		"name": "V150 GH CI", "provider": "github_actions",
	})
	if ciRec.Code != http.StatusCreated {
		t.Fatalf("7/8 seed ci_integrations: %d %s", ciRec.Code, ciRec.Body.String())
	}
	var ciCreated model.CIIntegrationWithSecret
	_ = json.Unmarshal(ciRec.Body.Bytes(), &ciCreated)

	// 8. db_diagnostic_credentials (v1.8.0 secret table #8)
	const dbDiagDSN = "diag_ro:v180-vault-secret@tcp(93.184.216.34:3306)/?tls=true"
	dbDiagRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/db-diagnostic-credentials", adminTokenV1, map[string]any{
		"name": "V150 DB Diag RO", "engine": "mysql", "credentialKind": "diagnostic_ro", "dsn": dbDiagDSN,
	})
	if dbDiagRec.Code != http.StatusCreated {
		t.Fatalf("8/9 seed db_diagnostic_credentials: %d %s", dbDiagRec.Code, dbDiagRec.Body.String())
	}
	var dbDiagCreated model.DBDiagCredential
	_ = json.Unmarshal(dbDiagRec.Body.Bytes(), &dbDiagCreated)

	// 9. db_execution_credentials (v1.9.0 secret table #9)
	execCIRes := doWave2JSON(t, routerV1, http.MethodPost, "/resources", adminTokenV1, map[string]any{
		"resourceType": "database_instance", "resourceSubtype": "mysql",
		"name": "v190-vault-exec-db", "displayName": "V190 Vault Exec DB",
		"environmentId": stgEnvID, "ownerId": 1, "lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
		"profile": map[string]any{"engine": "mysql", "host": "93.184.216.34", "port": 3306},
	})
	if execCIRes.Code != http.StatusCreated {
		t.Fatalf("9/9 seed db_execution_credentials CI: %d %s", execCIRes.Code, execCIRes.Body.String())
	}
	var execCI model.Resource
	_ = json.Unmarshal(execCIRes.Body.Bytes(), &execCI)
	const dbExecDSN = "exec_rw:v190-vault-secret@tcp(93.184.216.34:3306)/appdb?tls=true"
	dbExecRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/db-execution-credentials", adminTokenV1, map[string]any{
		"name": "V190 DB Exec RW", "resourceId": execCI.ID, "engine": "mysql",
		"allowedDatabases": []string{"appdb"}, "allowedModes": []string{"dml_single_tx"}, "dsn": dbExecDSN,
	})
	if dbExecRec.Code != http.StatusCreated {
		t.Fatalf("9/9 seed db_execution_credentials: %d %s", dbExecRec.Code, dbExecRec.Body.String())
	}
	var dbExecCreated model.DBExecCredential
	_ = json.Unmarshal(dbExecRec.Body.Bytes(), &dbExecCreated)

	// 10. gitops_sql_integrations (v1.10.0 secret table #10: webhook secret + status token)
	gitopsTeamRes := doWave2JSON(t, routerV1, http.MethodPost, "/admin/teams", adminTokenV1, map[string]any{
		"slug": "v110-vault-team", "name": "V110 Vault Team", "description": "Vault #10 test team",
	})
	if gitopsTeamRes.Code != http.StatusCreated {
		t.Fatalf("10/10 seed gitops team: %d %s", gitopsTeamRes.Code, gitopsTeamRes.Body.String())
	}
	var gitopsTeam struct {
		ID uint64 `json:"id"`
	}
	_ = json.Unmarshal(gitopsTeamRes.Body.Bytes(), &gitopsTeam)
	const gitopsStatusToken = "ghp_v110_vault_status_token_secret"
	gitopsRec := doWave2JSON(t, routerV1, http.MethodPost, "/admin/gitops-sql-integrations", adminTokenV1, map[string]any{
		"name": "V110 Vault GitOps SQL", "provider": "github_actions",
		"repoFullName": "acme/orders-sql", "sqlPathPrefix": "migrations/",
		"defaultTeamId": gitopsTeam.ID, "statusToken": gitopsStatusToken,
	})
	if gitopsRec.Code != http.StatusCreated {
		t.Fatalf("10/10 seed gitops_sql_integrations: %d %s", gitopsRec.Code, gitopsRec.Body.String())
	}
	var gitopsCreated model.GitOpsSQLIntegrationIssueResponse
	_ = json.Unmarshal(gitopsRec.Body.Bytes(), &gitopsCreated)

	// Verify baseline KMS status & self-test under env (cv1.k1).
	stV1Rec := doBearer(t, routerV1, http.MethodGet, "/admin/security/kms-status", adminTokenV1)
	if stV1Rec.Code != http.StatusOK || stV1Rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/security/kms-status under env = %d cc=%q body=%s", stV1Rec.Code, stV1Rec.Header().Get("Cache-Control"), stV1Rec.Body.String())
	}
	var stV1 model.KMSStatusResponse
	if err := json.Unmarshal(stV1Rec.Body.Bytes(), &stV1); err != nil {
		t.Fatalf("decode kms-status v1: %v", err)
	}
	if stV1.Provider != "env" || stV1.ActiveEnvelopeVersion != "cv1" || stV1.PrimaryKeyID != "k1" || stV1.TotalSecrets != 10 || stV1.TotalLegacySecrets != 0 || len(stV1.Tables) != 10 {
		t.Fatalf("unexpected env kms-status: %+v", stV1)
	}

	testV1Rec := doBearerBody(t, routerV1, http.MethodPost, "/admin/security/kms-test", "", adminTokenV1)
	if testV1Rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/security/kms-test under env = %d body=%s", testV1Rec.Code, testV1Rec.Body.String())
	}
	var testV1 model.KMSSelfTestResponse
	_ = json.Unmarshal(testV1Rec.Body.Bytes(), &testV1)
	if !testV1.Passed || testV1.Provider != "env" {
		t.Fatalf("unexpected env kms-test: %+v", testV1)
	}
	var selfTestAuditCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'security.kms.self_test' AND result = 'succeeded'`).Scan(&selfTestAuditCnt); err != nil || selfTestAuditCnt < 1 {
		t.Fatalf("expected security.kms.self_test audit event, got cnt=%d err=%v", selfTestAuditCnt, err)
	}

	// Step B: Switch to mock Vault Transit HTTPS server (ev1.<logicalKeyId>.) while retaining local k1 for cv1 decrypt.
	const vaultToken = "s.v150-mock-vault-token-secret"
	const vaultKeyName = "ch-v150-key"
	const logicalKeyID = "vault_prod_v1"
	vaultSrv, vaultCAPath := startMockVaultTransitTLSServer(t, vaultToken, vaultKeyName)

	kmsCfgVault := config.KMSConfig{
		Provider:       credvault.ProviderNameVaultTransit,
		LogicalKeyID:   logicalKeyID,
		UnwrapCacheTTL: 30 * time.Second,
		AllowLoopback:  true,
		CAFile:         vaultCAPath,
		VaultAddr:      vaultSrv.URL,
		VaultToken:     vaultToken,
		VaultMount:     "transit",
		VaultKey:       vaultKeyName,
	}
	depsVault, partsVault := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyV1,
		KMS:                       kmsCfgVault,
		WebhookAllowPrivateURLs:   true,
	})
	defer partsVault.Close()
	depsVault.AuthService.WithClock(clk.Now)
	partsVault.UserMFAService.WithClock(clk)
	routerVault := api.NewRouter(depsVault)
	adminTokenVault := mustLogin(t, routerVault, adminEmail, "secret123")

	// Before rewrap: kms-status must report all 7 secrets as legacy (cv1.k1. vs ev1.vault_prod_v1.).
	stPreRec := doBearer(t, routerVault, http.MethodGet, "/admin/security/kms-status", adminTokenVault)
	if stPreRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/security/kms-status pre-rewrap = %d body=%s", stPreRec.Code, stPreRec.Body.String())
	}
	var stPre model.KMSStatusResponse
	_ = json.Unmarshal(stPreRec.Body.Bytes(), &stPre)
	if stPre.Provider != "vault_transit" || stPre.ActiveEnvelopeVersion != "ev1" || stPre.PrimaryKeyID != logicalKeyID || !stPre.Healthy || stPre.TotalSecrets != 10 || stPre.TotalLegacySecrets != 10 {
		t.Fatalf("expected 10 legacy secrets before Vault rewrap, got %+v", stPre)
	}
	if strings.Contains(stPreRec.Body.String(), vaultToken) {
		t.Fatal("GET /admin/security/kms-status leaked Vault token!")
	}

	// Self-test against live TLS Vault Transit.
	testVaultRec := doBearerBody(t, routerVault, http.MethodPost, "/admin/security/kms-test", "", adminTokenVault)
	if testVaultRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/security/kms-test under vault_transit = %d body=%s", testVaultRec.Code, testVaultRec.Body.String())
	}
	var testVault model.KMSSelfTestResponse
	_ = json.Unmarshal(testVaultRec.Body.Bytes(), &testVault)
	if !testVault.Passed || testVault.Provider != "vault_transit" || testVault.KeyID != logicalKeyID {
		t.Fatalf("unexpected vault_transit kms-test: %+v", testVault)
	}

	// Execute unified 7-table lock-free CAS rewrap via HTTP API!
	rewrapRec := doBearerBody(t, routerVault, http.MethodPost, "/admin/security/vault/rewrap", "", adminTokenVault)
	if rewrapRec.Code != http.StatusOK || rewrapRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /admin/security/vault/rewrap = %d cc=%q body=%s", rewrapRec.Code, rewrapRec.Header().Get("Cache-Control"), rewrapRec.Body.String())
	}
	var rewrapRes model.UnifiedVaultRewrapResult
	if err := json.Unmarshal(rewrapRec.Body.Bytes(), &rewrapRes); err != nil {
		t.Fatalf("decode unified rewrap result: %v", err)
	}
	if rewrapRes.Provider != "vault_transit" || rewrapRes.ActiveEnvelopeVersion != "ev1" || rewrapRes.PrimaryKeyID != logicalKeyID || rewrapRes.RewrappedCount != 10 || rewrapRes.SkippedCount != 0 || len(rewrapRes.Tables) != 10 {
		t.Fatalf("expected all 10 tables rewrapped (1 each), got %+v", rewrapRes)
	}
	for _, tbl := range rewrapRes.Tables {
		if tbl.RewrappedCount != 1 {
			t.Fatalf("table %s expected rewrappedCount=1, got %+v", tbl.Table, tbl)
		}
	}

	// Verify in MySQL that EVERY ciphertext across ALL 7 tables now starts with ev1.<logicalKeyID>.
	wantEV1Prefix := "ev1." + logicalKeyID + "."
	assertCiphertextPrefix := func(label, query string, args ...any) string {
		t.Helper()
		var ct string
		if err := db.QueryRow(query, args...).Scan(&ct); err != nil {
			t.Fatalf("query %s ciphertext: %v", label, err)
		}
		if !strings.HasPrefix(ct, wantEV1Prefix) {
			t.Fatalf("%s ciphertext = %q, want prefix %q", label, ct, wantEV1Prefix)
		}
		return ct
	}
	qcsCT := assertCiphertextPrefix("query_credential_secrets", `SELECT dsn_ciphertext FROM query_credential_secrets WHERE credential_ref = ?`, credRef)
	whSignCT := assertCiphertextPrefix("governance_webhooks.signing_secret", `SELECT signing_secret_ciphertext FROM governance_webhooks WHERE id = ?`, whCreated.ID)
	whURLCT := assertCiphertextPrefix("governance_webhooks.url", `SELECT url_ciphertext FROM governance_webhooks WHERE id = ?`, whCreated.ID)
	assertCiphertextPrefix("user_mfa_totp", `SELECT secret_ciphertext FROM user_mfa_totp WHERE user_id = ?`, editorID)
	assertCiphertextPrefix("alert_integrations", `SELECT secret_ciphertext FROM alert_integrations WHERE id = ?`, alertCreated.Integration.ID)
	rbCT := assertCiphertextPrefix("runbook_targets", `SELECT secret_ciphertext FROM runbook_targets WHERE id = ?`, rbCreated.ID)
	var rbSecretRef string
	if err := db.QueryRow(`SELECT secret_ref FROM runbook_targets WHERE id = ?`, rbCreated.ID).Scan(&rbSecretRef); err != nil {
		t.Fatalf("query runbook_targets secret_ref: %v", err)
	}
	assertCiphertextPrefix("im_callback_configs.signing_secret", `SELECT signing_secret_ciphertext FROM im_callback_configs WHERE id = ?`, imCreated.ID)
	assertCiphertextPrefix("im_callback_configs.verification_token", `SELECT verification_token_ciphertext FROM im_callback_configs WHERE id = ?`, imCreated.ID)
	ciCT := assertCiphertextPrefix("ci_integrations", `SELECT secret_ciphertext FROM ci_integrations WHERE id = ?`, ciCreated.Integration.ID)
	dbDiagCT := assertCiphertextPrefix("db_diagnostic_credentials", `SELECT dsn_ciphertext FROM db_diagnostic_credentials WHERE id = ?`, dbDiagCreated.ID)
	var dbDiagSecretRef string
	if err := db.QueryRow(`SELECT secret_ref FROM db_diagnostic_credentials WHERE id = ?`, dbDiagCreated.ID).Scan(&dbDiagSecretRef); err != nil {
		t.Fatalf("query db_diagnostic_credentials secret_ref: %v", err)
	}
	dbExecCT := assertCiphertextPrefix("db_execution_credentials", `SELECT dsn_ciphertext FROM db_execution_credentials WHERE id = ?`, dbExecCreated.ID)
	var dbExecSecretRef string
	var dbExecPolicyVerAfterVault uint64
	if err := db.QueryRow(`SELECT secret_ref, policy_version FROM db_execution_credentials WHERE id = ?`, dbExecCreated.ID).Scan(&dbExecSecretRef, &dbExecPolicyVerAfterVault); err != nil {
		t.Fatalf("query db_execution_credentials secret_ref/policy_version: %v", err)
	}
	if dbExecPolicyVerAfterVault != dbExecCreated.PolicyVersion {
		t.Fatalf("Vault rewrap must preserve db_execution_credentials.policy_version=%d, got %d", dbExecCreated.PolicyVersion, dbExecPolicyVerAfterVault)
	}
	gitopsSecCT := assertCiphertextPrefix("gitops_sql_integrations.secret", `SELECT secret_ciphertext FROM gitops_sql_integrations WHERE id = ?`, gitopsCreated.Integration.ID)
	gitopsTokCT := assertCiphertextPrefix("gitops_sql_integrations.status_token", `SELECT status_token_ciphertext FROM gitops_sql_integrations WHERE id = ?`, gitopsCreated.Integration.ID)

	// Re-check kms-status: totalLegacySecrets MUST be 0!
	stPostRec := doBearer(t, routerVault, http.MethodGet, "/admin/security/kms-status", adminTokenVault)
	var stPost model.KMSStatusResponse
	_ = json.Unmarshal(stPostRec.Body.Bytes(), &stPost)
	if stPost.TotalSecrets != 10 || stPost.TotalLegacySecrets != 0 {
		t.Fatalf("expected 0 legacy secrets after Vault rewrap, got %+v", stPost)
	}

	// Boot a Vault-ONLY server (local k1 completely removed!) and prove LIVE decryption works across all 7 tables!
	depsVaultOnly, partsVaultOnly := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		KMS:                     kmsCfgVault,
		WebhookAllowPrivateURLs: true,
	})
	defer partsVaultOnly.Close()
	clk.now = clk.now.Add(30 * time.Second) // advance 1 TOTP step
	depsVaultOnly.AuthService.WithClock(clk.Now)
	partsVaultOnly.UserMFAService.WithClock(clk)
	routerVaultOnly := api.NewRouter(depsVaultOnly)

	// Live MFA login under ev1 (Vault-only)!
	code1, err := totp.GenerateCode(mfaEnr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T1): %v", err)
	}
	mfaLoginReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","totpCode":%q}`, editorEmail, code1)))
	mfaLoginReq.Header.Set("Content-Type", "application/json")
	mfaLoginRec := httptest.NewRecorder()
	routerVaultOnly.ServeHTTP(mfaLoginRec, mfaLoginReq)
	if mfaLoginRec.Code != http.StatusOK {
		t.Fatalf("live MFA login after Vault ev1 rewrap = %d body=%s", mfaLoginRec.Code, mfaLoginRec.Body.String())
	}

	// Live HMAC alert webhook under ev1 (Vault-only)!
	alertBody := []byte(`{"alerts":[{"status":"firing","labels":{"alertname":"V150VaultAlert","severity":"warning"},"annotations":{"summary":"ok"}}]}`)
	tsHeader, sigHeader := signAlertBody(alertCreated.Secret, time.Now().UTC().Unix(), alertBody)
	alertIngestRec := doAlertWebhookPost(t, routerVaultOnly, "/api/v1/alert-webhooks/"+alertCreated.Integration.IntegrationKey, alertCreated.Secret, tsHeader, sigHeader, "", "127.0.0.1:1234", alertBody)
	if alertIngestRec.Code != http.StatusOK && alertIngestRec.Code != http.StatusAccepted {
		t.Fatalf("live HMAC alert intake after Vault ev1 rewrap = %d body=%s", alertIngestRec.Code, alertIngestRec.Body.String())
	}

	// Live Feishu IM callback challenge under ev1 (Vault-only)!
	feishuTS := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	feishuBody := []byte(fmt.Sprintf(`{"type":"url_verification","challenge":"v150_ev1_ok","token":%q}`, imVerToken))
	feishuReq := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+imCreated.CallbackKey, bytes.NewReader(feishuBody))
	feishuReq.Header.Set("X-Lark-Request-Timestamp", feishuTS)
	feishuReq.Header.Set("X-Lark-Request-Nonce", "v150-ev1-nonce")
	feishuReq.Header.Set("X-Lark-Signature", signFeishuWave2(imSignSecret, feishuTS, "v150-ev1-nonce", feishuBody))
	feishuRec := httptest.NewRecorder()
	routerVaultOnly.ServeHTTP(feishuRec, feishuReq)
	if feishuRec.Code != http.StatusOK || !strings.Contains(feishuRec.Body.String(), `"v150_ev1_ok"`) {
		t.Fatalf("live Feishu IM callback after Vault ev1 rewrap = %d body=%s", feishuRec.Code, feishuRec.Body.String())
	}

	// Verify exact plaintext decryption for the remaining 4 tables via the Vault-only keyring.
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(credRef, qcsCT); err != nil || got != credDSN {
		t.Fatalf("decrypt query_credential_secrets under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(webhook.WebhookSecretAAD(whCreated.ID), whSignCT); err != nil || got != whSigningSecret {
		t.Fatalf("decrypt governance_webhooks.signing_secret under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(webhook.WebhookURLAAD(whCreated.ID), whURLCT); err != nil || got != whSink.URL {
		t.Fatalf("decrypt governance_webhooks.url under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt("runbook-target-auth:"+rbSecretRef, rbCT); err != nil || got != rbSecret {
		t.Fatalf("decrypt runbook_targets under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(service.CIIntegrationSecretAAD(ciCreated.Integration.IntegrationKey), ciCT); err != nil || got != ciCreated.Secret {
		t.Fatalf("decrypt ci_integrations under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(service.DBDiagCredentialAAD(dbDiagCreated.CredentialKind, dbDiagSecretRef), dbDiagCT); err != nil || got != dbDiagDSN {
		t.Fatalf("decrypt db_diagnostic_credentials under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(service.DBExecCredentialAAD(dbExecSecretRef), dbExecCT); err != nil || got != dbExecDSN {
		t.Fatalf("decrypt db_execution_credentials under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(service.GitOpsSQLSecretAAD(gitopsCreated.Integration.IntegrationKey), gitopsSecCT); err != nil || got != gitopsCreated.WebhookSecret {
		t.Fatalf("decrypt gitops_sql_integrations secret under ev1: got=%q err=%v", got, err)
	}
	if got, err := partsVaultOnly.VaultKeyring.Decrypt(service.GitOpsSQLStatusTokenAAD(gitopsCreated.Integration.IntegrationKey), gitopsTokCT); err != nil || got != gitopsStatusToken {
		t.Fatalf("decrypt gitops_sql_integrations status_token under ev1: got=%q err=%v", got, err)
	}

	// Step C: Rollback ev1 -> env (cv1.k2) via CLI opscli.RunVaultRewrapWithLegacyWebhookSecret using LegacyProvider=vault_transit!
	rollbackCfg := config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k2",
		CredentialEncryptionKey:   keyV2,
		KMS: config.KMSConfig{
			Provider:       credvault.ProviderNameEnv,
			LegacyProvider: credvault.ProviderNameVaultTransit,
			LegacyKeyID:    logicalKeyID,
			UnwrapCacheTTL: 10 * time.Second,
			AllowLoopback:  true,
			CAFile:         vaultCAPath,
			VaultAddr:      vaultSrv.URL,
			VaultToken:     vaultToken,
			VaultMount:     "transit",
			VaultKey:       vaultKeyName,
		},
	}
	rollbackKR, err := rollbackCfg.KMS.BuildKeyring(keyV2, "k2", nil, authzIntegrationSecret)
	if err != nil {
		t.Fatalf("BuildKeyring rollback: %v", err)
	}
	defer rollbackKR.Close()

	cliRollbackRes, err := opscli.RunVaultRewrapWithLegacyWebhookSecret(context.Background(), db, rollbackKR, "")
	if err != nil {
		t.Fatalf("CLI rollback ev1 -> env(cv1.k2): %v", err)
	}
	if cliRollbackRes.PrimaryKeyID != "k2" || cliRollbackRes.RewrappedCount != 10 {
		t.Fatalf("expected CLI rollback to rewrap all 10 tables to k2, got %+v", cliRollbackRes)
	}
	var dbExecPolicyVerAfterRollback uint64
	if err := db.QueryRow(`SELECT policy_version FROM db_execution_credentials WHERE id = ?`, dbExecCreated.ID).Scan(&dbExecPolicyVerAfterRollback); err != nil {
		t.Fatalf("query db_execution_credentials policy_version after rollback: %v", err)
	}
	if dbExecPolicyVerAfterRollback != dbExecCreated.PolicyVersion {
		t.Fatalf("Vault->env rollback rewrap must preserve db_execution_credentials.policy_version=%d, got %d", dbExecCreated.PolicyVersion, dbExecPolicyVerAfterRollback)
	}

	// Shut down the mock Vault server completely!
	vaultSrv.Close()

	// Boot a PURE env (k2 only, zero external KMS, zero k1) server and prove live MFA + HMAC + Feishu ALL still work!
	depsRollbackEnv, partsRollbackEnv := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k2",
		CredentialEncryptionKey:   keyV2,
		WebhookAllowPrivateURLs:   true,
	})
	defer partsRollbackEnv.Close()
	clk.now = clk.now.Add(30 * time.Second)
	depsRollbackEnv.AuthService.WithClock(clk.Now)
	partsRollbackEnv.UserMFAService.WithClock(clk)
	routerRollbackEnv := api.NewRouter(depsRollbackEnv)
	adminTokenRollback := mustLogin(t, routerRollbackEnv, adminEmail, "secret123")

	stRollbackRec := doBearer(t, routerRollbackEnv, http.MethodGet, "/admin/security/kms-status", adminTokenRollback)
	var stRollback model.KMSStatusResponse
	_ = json.Unmarshal(stRollbackRec.Body.Bytes(), &stRollback)
	if stRollback.Provider != "env" || stRollback.PrimaryKeyID != "k2" || stRollback.TotalSecrets != 10 || stRollback.TotalLegacySecrets != 0 {
		t.Fatalf("expected 0 legacy secrets under pure env k2 after rollback, got %+v", stRollback)
	}

	// Live MFA login with Vault dead!
	code2, err := totp.GenerateCode(mfaEnr.Secret, clk.Now())
	if err != nil {
		t.Fatalf("GenerateCode(T2): %v", err)
	}
	mfaRollbackReq := httptest.NewRequest(http.MethodPost, "/auth/login", strings.NewReader(fmt.Sprintf(`{"email":%q,"password":"secret123","totpCode":%q}`, editorEmail, code2)))
	mfaRollbackReq.Header.Set("Content-Type", "application/json")
	mfaRollbackRec := httptest.NewRecorder()
	routerRollbackEnv.ServeHTTP(mfaRollbackRec, mfaRollbackReq)
	if mfaRollbackRec.Code != http.StatusOK {
		t.Fatalf("live MFA login after rollback to env(k2) with Vault stopped = %d body=%s", mfaRollbackRec.Code, mfaRollbackRec.Body.String())
	}

	// Live HMAC alert webhook with Vault dead!
	tsHeader2, sigHeader2 := signAlertBody(alertCreated.Secret, time.Now().UTC().Unix(), alertBody)
	alertRollbackRec := doAlertWebhookPost(t, routerRollbackEnv, "/api/v1/alert-webhooks/"+alertCreated.Integration.IntegrationKey, alertCreated.Secret, tsHeader2, sigHeader2, "", "127.0.0.1:1234", alertBody)
	if alertRollbackRec.Code != http.StatusOK && alertRollbackRec.Code != http.StatusAccepted {
		t.Fatalf("live HMAC alert intake after rollback to env(k2) = %d body=%s", alertRollbackRec.Code, alertRollbackRec.Body.String())
	}

	// Live Feishu IM callback with Vault dead!
	feishuTS2 := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	feishuBody2 := []byte(fmt.Sprintf(`{"type":"url_verification","challenge":"v150_rollback_ok","token":%q}`, imVerToken))
	feishuReq2 := httptest.NewRequest(http.MethodPost, "/api/v1/im-callbacks/"+imCreated.CallbackKey, bytes.NewReader(feishuBody2))
	feishuReq2.Header.Set("X-Lark-Request-Timestamp", feishuTS2)
	feishuReq2.Header.Set("X-Lark-Request-Nonce", "v150-rb-nonce")
	feishuReq2.Header.Set("X-Lark-Signature", signFeishuWave2(imSignSecret, feishuTS2, "v150-rb-nonce", feishuBody2))
	feishuRec2 := httptest.NewRecorder()
	routerRollbackEnv.ServeHTTP(feishuRec2, feishuReq2)
	if feishuRec2.Code != http.StatusOK || !strings.Contains(feishuRec2.Body.String(), `"v150_rollback_ok"`) {
		t.Fatalf("live Feishu IM callback after rollback to env(k2) = %d body=%s", feishuRec2.Code, feishuRec2.Body.String())
	}
}

func TestV150Wave1_Doctor10Checks_KMSPassAndFail(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("v150_doc10")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const kmsToken = "super-secret-http-kms-bearer-999"
	const kmsKeyID = "corp-kms-v1"
	kmsSrv, kmsCAPath := startMockHTTPKMSTLSServer(t, kmsToken, kmsKeyID)

	envMap := map[string]string{
		"JWT_SECRET":                         "this-is-a-strong-v150-doctor-jwt-secret-0123456789",
		"CONTROLHUB_SECURITY_POLICY_VERSION": "2026-06",
		"CONTROLHUB_KMS_PROVIDER":            "http_kms",
		"CONTROLHUB_KMS_KEY_ID":              kmsKeyID,
		"CONTROLHUB_KMS_HTTP_ENDPOINT":       kmsSrv.URL,
		"CONTROLHUB_KMS_HTTP_KEY_ID":         kmsKeyID,
		"CONTROLHUB_KMS_HTTP_TOKEN":          kmsToken,
		"CONTROLHUB_KMS_ALLOW_LOOPBACK":      "on",
		"CONTROLHUB_KMS_CA_FILE":             kmsCAPath,
	}
	getenv := func(k string) string { return envMap[k] }

	// 1. Healthy HTTP KMS -> 11 checks, kms_provider == ok, zero secret leaks.
	reportOK := opscli.RunDoctor(context.Background(), getenv, opscli.DoctorOptions{DB: db})
	if len(reportOK.Checks) != 11 {
		t.Fatalf("expected 11 doctor checks, got %d: %+v", len(reportOK.Checks), reportOK.Checks)
	}
	if reportOK.HasFailure() {
		t.Fatalf("expected doctor healthy with live mock HTTP KMS, got %+v", reportOK)
	}
	rawOK, err := json.Marshal(reportOK)
	if err != nil {
		t.Fatalf("marshal doctor report: %v", err)
	}
	if strings.Contains(string(rawOK), kmsToken) {
		t.Fatal("doctor JSON output leaked KMS bearer token!")
	}
	var kmsCheckOK, vaultCheckOK *opscli.DoctorCheck
	for i := range reportOK.Checks {
		switch reportOK.Checks[i].Name {
		case "kms_provider":
			kmsCheckOK = &reportOK.Checks[i]
		case "credential_vault":
			vaultCheckOK = &reportOK.Checks[i]
		}
	}
	if kmsCheckOK == nil || kmsCheckOK.Status != opscli.DoctorOK {
		t.Fatalf("expected kms_provider=ok, got %+v", kmsCheckOK)
	}
	if vaultCheckOK == nil || vaultCheckOK.Status == opscli.DoctorFail {
		t.Fatalf("expected credential_vault non-failing, got %+v", vaultCheckOK)
	}

	// 2. Stop mock HTTP KMS -> doctor MUST fail kms_provider without leaking token.
	kmsSrv.Close()
	reportFail := opscli.RunDoctor(context.Background(), getenv, opscli.DoctorOptions{DB: db})
	if len(reportFail.Checks) != 11 || !reportFail.HasFailure() {
		t.Fatalf("expected doctor failure when KMS endpoint is down, got %+v", reportFail)
	}
	rawFail, _ := json.Marshal(reportFail)
	if strings.Contains(string(rawFail), kmsToken) {
		t.Fatal("failed doctor JSON output leaked KMS bearer token!")
	}
	var kmsCheckFail *opscli.DoctorCheck
	for i := range reportFail.Checks {
		if reportFail.Checks[i].Name == "kms_provider" {
			kmsCheckFail = &reportFail.Checks[i]
		}
	}
	if kmsCheckFail == nil || kmsCheckFail.Status != opscli.DoctorFail {
		t.Fatalf("expected kms_provider=fail when KMS is down, got %+v", kmsCheckFail)
	}
}

func TestV150Wave1_CompliancePosture_EvidencePack_Determinism_Redaction_And_413(t *testing.T) {
	adminDB := setupTestDB(t)
	dbName := uniqueImportDBName("v150_comp")
	createDatabase(t, adminDB, dbName)
	t.Cleanup(func() { dropDatabase(t, adminDB, dbName) })
	db := openNamedTestDB(t, dbName)
	applyMigrations(t, db)

	const (
		adminEmail       = "v150-comp-admin@example.com"
		scopedAdminEmail = "v150-comp-scoped-admin@example.com"
		editorEmail      = "v150-comp-editor@example.com"
		viewerEmail      = "v150-comp-viewer@example.com"
	)
	adminID := insertAuthzTestUser(t, db, adminEmail, "admin")
	scopedAdminID := insertAuthzTestUser(t, db, scopedAdminEmail, "admin")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedAdminID)
	editorID := insertAuthzTestUser(t, db, editorEmail, "editor")
	insertAuthzTestUser(t, db, viewerEmail, "viewer")

	keyV1 := bytes.Repeat([]byte{0x44}, credvault.KeySizeBytes)
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyV1,
		WebhookAllowPrivateURLs:   true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, adminEmail, "secret123")
	scopedAdminToken := mustLogin(t, router, scopedAdminEmail, "secret123")
	editorToken := mustLogin(t, router, editorEmail, "secret123")
	viewerToken := mustLogin(t, router, viewerEmail, "secret123")

	// Provision a machine principal token with audit:read scope to verify 403 machine_scope_denied.
	mpRec := doWave2JSON(t, router, http.MethodPost, "/admin/machine-principals", adminToken, map[string]any{
		"name": "v150-comp-mp", "scopes": []string{"audit:read"},
	})
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create machine principal: %d %s", mpRec.Code, mpRec.Body.String())
	}
	var mpOut model.MachineCredentialIssue
	_ = json.Unmarshal(mpRec.Body.Bytes(), &mpOut)

	// 1. Verify RBAC boundary across ALL 6 new Wave 1 admin routes.
	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/security/kms-status", ""},
		{http.MethodPost, "/admin/security/kms-test", ""},
		{http.MethodPost, "/admin/security/vault/rewrap", ""},
		{http.MethodGet, "/admin/compliance/posture", ""},
		{http.MethodGet, "/admin/compliance/evidence-packs", ""},
		{http.MethodPost, "/admin/compliance/evidence-packs", `{}`},
	}
	for _, rt := range routes {
		// Anonymous -> 401
		anonRec := doBearerBody(t, router, rt.method, rt.path, rt.body, "")
		if anonRec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s %s = %d, want 401", rt.method, rt.path, anonRec.Code)
		}
		// Viewer -> 403 forbidden
		vRec := doBearerBody(t, router, rt.method, rt.path, rt.body, viewerToken)
		assertAPIErrorCode(t, vRec, http.StatusForbidden, "forbidden")
		// Editor -> 403 forbidden
		eRec := doBearerBody(t, router, rt.method, rt.path, rt.body, editorToken)
		assertAPIErrorCode(t, eRec, http.StatusForbidden, "forbidden")
		// Scoped admin -> 403 forbidden
		saRec := doBearerBody(t, router, rt.method, rt.path, rt.body, scopedAdminToken)
		assertAPIErrorCode(t, saRec, http.StatusForbidden, "forbidden")
		// Machine principal (even with audit:read!) -> 403 machine_scope_denied
		mpCheckRec := doBearerBody(t, router, rt.method, rt.path, rt.body, mpOut.Secret)
		assertAPIErrorCode(t, mpCheckRec, http.StatusForbidden, "machine_scope_denied")
	}

	// 2. Verify honest zero-denominator insufficient_data posture on fresh DB (zero fake scores!).
	postureEmptyRec := doBearer(t, router, http.MethodGet, "/admin/compliance/posture?window=30d", adminToken)
	if postureEmptyRec.Code != http.StatusOK || postureEmptyRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/compliance/posture = %d cc=%q body=%s", postureEmptyRec.Code, postureEmptyRec.Header().Get("Cache-Control"), postureEmptyRec.Body.String())
	}
	if strings.Contains(postureEmptyRec.Body.String(), `"score"`) || strings.Contains(postureEmptyRec.Body.String(), `"percentage"`) {
		t.Fatalf("compliance posture MUST NOT fabricate scores or percentages: %s", postureEmptyRec.Body.String())
	}
	var postureEmpty model.CompliancePostureResponse
	if err := json.Unmarshal(postureEmptyRec.Body.Bytes(), &postureEmpty); err != nil {
		t.Fatalf("decode posture response: %v", err)
	}
	if len(postureEmpty.Controls) != 10 || postureEmpty.Summary.Total != 10 || postureEmpty.Summary.InsufficientData == 0 {
		t.Fatalf("expected 10 controls with >=1 insufficient_data on empty governance tables, got %+v", postureEmpty.Summary)
	}

	// 3. Seed realistic governance records + sensitive redaction sentinels & CSV formula injection sentinel!
	var prodEnvID, ownerID uint64
	_ = db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID)
	_ = db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID)

	svcRes, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeService, ResourceSubtype: "api", Name: "v150-comp-svc", DisplayName: "V150 Comp Service",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create resource for compliance test: %v", err)
	}
	dbRes, err := mysql.NewResourceRepository(db).CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mysql", Name: "v150-comp-db", DisplayName: "V150 Comp DB",
		EnvironmentID: prodEnvID, OwnerID: ownerID, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
		Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatalf("create db resource: %v", err)
	}

	// Update editor display name to test CSV formula neutralization (=CMD|...).
	mustExec(t, db, `UPDATE users SET display_name = '=CMD|'' /C calc''!A0' WHERE id = ?`, editorID)

	// Seed Vault-sealed credential & webhook with sentinel secrets.
	const (
		sentinelDSNPassword = "DSN_PASSWORD_SENTINEL_XYZ"
		sentinelWebhookTok  = "RAW_WEBHOOK_TOKEN_SENTINEL_XYZ"
		sentinelSQLFull     = "SELECT SECRET_SQL_BODY_SENTINEL_XYZ FROM payroll"
		sentinelSQLPreview  = "SELECT SECRET_PREVIEW_SENTINEL_XYZ"
		sentinelPostmortem  = "PRIVATE_POSTMORTEM_SENTINEL_XYZ"
		sentinelRootCause   = "PRIVATE_ROOT_CAUSE_SENTINEL_XYZ"
	)
	if rec := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/V150_COMP_RO", adminToken, map[string]any{
		"dsn": "ro:" + sentinelDSNPassword + "@tcp(127.0.0.1:3306)/payroll",
	}); rec.Code != http.StatusOK {
		t.Fatalf("seed query credential secret: %d %s", rec.Code, rec.Body.String())
	}
	whSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer whSink.Close()
	if rec := doWave2JSON(t, router, http.MethodPost, "/admin/webhooks", adminToken, map[string]any{
		"name": "V150 Redaction Hook", "url": whSink.URL + "/hooks/" + sentinelWebhookTok,
		"signingSecret": "whsec_v150_redaction_secret_012345678",
		"eventTypes":    []string{"incident.triggered"}, "payloadFormat": "controlhub",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("seed webhook: %d %s", rec.Code, rec.Body.String())
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	// Seed query_executions with sensitive full_statement & statement_preview.
	mustExec(t, db, `
		INSERT INTO query_executions
			(target_resource_id, actor_user_id, engine, statement_digest, statement_preview, full_statement, status, row_count, duration_ms, created_at)
		VALUES
			(?, ?, 'mysql', ?, ?, ?, 'succeeded', 1, 12, ?)
	`, dbRes.ID, editorID, strings.Repeat("b", 64), sentinelSQLPreview, sentinelSQLFull, now.Add(-1*time.Hour))

	// Seed query_access_requests with formula injection reason.
	mustExec(t, db, `
		INSERT INTO query_access_requests
			(kind, target_resource_id, requester_user_id, reviewer_user_id, status, reason, requested_duration_minutes, approved_duration_minutes, approved_at, expires_at, created_at, updated_at)
		VALUES
			('target_access', ?, ?, ?, 'approved', '=HYPERLINK("http://evil.invalid","click")', 240, 240, ?, ?, ?, ?)
	`, dbRes.ID, editorID, adminID, now.Add(-1*time.Hour), now.Add(3*time.Hour), now.Add(-2*time.Hour), now.Add(-1*time.Hour))

	// Seed incident + private incident_postmortem_drafts with sentinel text.
	incRes, err := db.Exec(`
		INSERT INTO incidents (incident_key, title, severity, status, resource_id, scope_environment_id, scope_owner_id, triggered_at, resolved_at, created_at, updated_at)
		VALUES ('INC-V150-COMP-1', 'Compliance Test Incident', 'p1', 'resolved', ?, ?, ?, ?, ?, ?, ?)
	`, svcRes.ID, prodEnvID, ownerID, now.Add(-3*time.Hour), now.Add(-2*time.Hour), now.Add(-3*time.Hour), now.Add(-2*time.Hour))
	if err != nil {
		t.Fatalf("insert incident: %v", err)
	}
	incID, _ := incRes.LastInsertId()
	mustExec(t, db, `
		INSERT INTO incident_postmortem_drafts (incident_id, owner_user_id, summary, root_cause, action_items, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'private action', ?, ?)
	`, incID, adminID, sentinelPostmortem, sentinelRootCause, now.Add(-1*time.Hour), now.Add(-1*time.Hour))

	// 4. Export compliance evidence pack ZIP and verify SHA-256 integrity, determinism, CSV neutralization, and strict negative redaction!
	exportBody := map[string]any{
		"from":               now.Add(-24 * time.Hour).Format(time.RFC3339),
		"to":                 now.Add(1 * time.Minute).Format(time.RFC3339),
		"maxRowsPerArtifact": 5000,
	}
	expRec1 := doWave2JSON(t, router, http.MethodPost, "/admin/compliance/evidence-packs", adminToken, exportBody)
	if expRec1.Code != http.StatusOK {
		t.Fatalf("POST /admin/compliance/evidence-packs = %d body=%s", expRec1.Code, expRec1.Body.String())
	}
	if ct := expRec1.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type = %q, want application/zip", ct)
	}
	if cc := expRec1.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if nosniff := expRec1.Header().Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}

	zipBytes := expRec1.Body.Bytes()
	archiveSum := sha256.Sum256(zipBytes)
	archiveHex := hex.EncodeToString(archiveSum[:])
	hdrExportKey := expRec1.Header().Get("X-ControlHub-Evidence-Export-Key")
	hdrArchiveSHA := expRec1.Header().Get("X-ControlHub-Evidence-Archive-SHA256")
	hdrManifestSHA := expRec1.Header().Get("X-ControlHub-Evidence-Manifest-SHA256")
	if hdrExportKey == "" || hdrArchiveSHA != archiveHex {
		t.Fatalf("header mismatch: key=%q hdrArchiveSHA=%q computed=%q", hdrExportKey, hdrArchiveSHA, archiveHex)
	}

	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("zip.NewReader: %v", err)
	}
	fileContents := make(map[string][]byte, len(zr.File))
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", f.Name, err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", f.Name, err)
		}
		fileContents[f.Name] = b
	}

	manifestRaw, ok := fileContents["manifest.json"]
	if !ok {
		t.Fatal("manifest.json missing from evidence pack ZIP")
	}
	manifestSum := sha256.Sum256(manifestRaw)
	if hex.EncodeToString(manifestSum[:]) != hdrManifestSHA {
		t.Fatalf("manifest SHA-256 mismatch: header=%q computed=%q", hdrManifestSHA, hex.EncodeToString(manifestSum[:]))
	}
	var manifest model.ComplianceEvidenceManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("unmarshal manifest.json: %v", err)
	}
	if manifest.ExportKey != hdrExportKey || len(manifest.Files) != 11 {
		t.Fatalf("unexpected manifest: exportKey=%q files=%d", manifest.ExportKey, len(manifest.Files))
	}

	// Verify every file's SHA-256, byte count, and manifest rootHash!
	var rootLines strings.Builder
	for _, mf := range manifest.Files {
		raw, exists := fileContents[mf.Path]
		if !exists {
			t.Fatalf("manifest file %q missing from ZIP", mf.Path)
		}
		sum := sha256.Sum256(raw)
		gotHex := hex.EncodeToString(sum[:])
		if gotHex != mf.SHA256 || int64(len(raw)) != mf.Bytes {
			t.Fatalf("manifest integrity mismatch for %s: sha=%q/%q bytes=%d/%d", mf.Path, gotHex, mf.SHA256, len(raw), mf.Bytes)
		}
		rootLines.WriteString(mf.Path)
		rootLines.WriteByte(':')
		rootLines.WriteString(mf.SHA256)
		rootLines.WriteByte('\n')
	}
	recomputedRoot := sha256.Sum256([]byte(rootLines.String()))
	if hex.EncodeToString(recomputedRoot[:]) != manifest.RootHash {
		t.Fatalf("manifest rootHash mismatch: got %q want %q", manifest.RootHash, hex.EncodeToString(recomputedRoot[:]))
	}

	// Second export over identical time range must produce identical per-file SHA-256 hashes & rootHash!
	expRec2 := doWave2JSON(t, router, http.MethodPost, "/admin/compliance/evidence-packs", adminToken, exportBody)
	if expRec2.Code != http.StatusOK {
		t.Fatalf("second POST /admin/compliance/evidence-packs = %d body=%s", expRec2.Code, expRec2.Body.String())
	}
	zr2, err := zip.NewReader(bytes.NewReader(expRec2.Body.Bytes()), int64(expRec2.Body.Len()))
	if err != nil {
		t.Fatalf("zip.NewReader #2: %v", err)
	}
	var manifest2 model.ComplianceEvidenceManifest
	for _, f := range zr2.File {
		if f.Name == "manifest.json" {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			_ = rc.Close()
			_ = json.Unmarshal(b, &manifest2)
		}
	}
	// Verify every immutable CSV file (excluding posture_summary.json which carries generatedAt
	// and audit_events.csv which legitimately gains the compliance.evidence_pack_exported row from export #1)
	// has identical SHA-256 across both exports!
	hashes1 := make(map[string]string, len(manifest.Files))
	rows1 := make(map[string]int, len(manifest.Files))
	for _, mf := range manifest.Files {
		hashes1[mf.Path] = mf.SHA256
		rows1[mf.Path] = mf.RowCount
	}
	for _, mf := range manifest2.Files {
		if mf.Path == "artifacts/02_audit_events.csv" {
			if mf.RowCount != rows1[mf.Path]+1 {
				t.Fatalf("expected artifacts/02_audit_events.csv in export #2 to grow by exactly 1 (export #1 audit), got %d vs %d", mf.RowCount, rows1[mf.Path])
			}
			continue
		}
		if strings.HasSuffix(mf.Path, ".csv") {
			if hashes1[mf.Path] != mf.SHA256 {
				t.Fatalf("deterministic CSV hash mismatch for %s: %q vs %q", mf.Path, hashes1[mf.Path], mf.SHA256)
			}
		}
	}

	// Verify CSV formula neutralization in artifacts/03_users_and_rbac.csv and artifacts/04_query_access_requests.csv!
	usersCSV := string(fileContents["artifacts/03_users_and_rbac.csv"])
	if !strings.Contains(usersCSV, "'=CMD|") {
		t.Fatalf("expected formula-neutralized '=CMD| in artifacts/03_users_and_rbac.csv, got:\n%s", usersCSV)
	}
	qarCSV := string(fileContents["artifacts/04_query_access_requests.csv"])
	if !strings.Contains(qarCSV, "'=HYPERLINK(") {
		t.Fatalf("expected formula-neutralized '=HYPERLINK( in artifacts/04_query_access_requests.csv, got:\n%s", qarCSV)
	}

	// Strict automated negative redaction grep across BOTH raw ZIP bytes AND every unzipped file!
	forbiddenPatterns := []string{
		sentinelDSNPassword,
		sentinelWebhookTok,
		sentinelSQLFull,
		sentinelSQLPreview,
		sentinelPostmortem,
		sentinelRootCause,
		"$argon2id$",
		"cv1.",
		"ev1.",
		"wh1.",
	}
	for _, pat := range forbiddenPatterns {
		if bytes.Contains(zipBytes, []byte(pat)) {
			t.Fatalf("REDACTION VIOLATION: raw ZIP bytes contain forbidden pattern %q", pat)
		}
		for name, content := range fileContents {
			if bytes.Contains(content, []byte(pat)) {
				t.Fatalf("REDACTION VIOLATION: evidence pack entry %q contains forbidden pattern %q", name, pat)
			}
		}
	}

	// 5. Verify fail-closed export ledger (GET /admin/compliance/evidence-packs) and compliance.evidence_pack_exported audit event!
	listRec := doBearer(t, router, http.MethodGet, "/admin/compliance/evidence-packs?page=1&pageSize=10", adminToken)
	if listRec.Code != http.StatusOK || listRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/compliance/evidence-packs = %d cc=%q body=%s", listRec.Code, listRec.Header().Get("Cache-Control"), listRec.Body.String())
	}
	var listResp model.ComplianceEvidenceExportListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode evidence-packs list: %v", err)
	}
	if len(listResp.Items) != 2 {
		t.Fatalf("expected 2 recorded evidence exports, got %d", len(listResp.Items))
	}
	var foundLedger bool
	for _, it := range listResp.Items {
		if it.ExportKey == hdrExportKey && it.ArchiveSHA256 == archiveHex && it.ManifestSHA256 == hdrManifestSHA && it.ArchiveBytes == uint64(len(zipBytes)) {
			foundLedger = true
		}
	}
	if !foundLedger {
		t.Fatalf("export key %q with matching SHA-256 not found in ledger items: %+v", hdrExportKey, listResp.Items)
	}
	var exportAuditCnt int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'compliance.evidence_pack_exported' AND result = 'succeeded'`).Scan(&exportAuditCnt); err != nil || exportAuditCnt != 2 {
		t.Fatalf("expected 2 compliance.evidence_pack_exported audit events, got cnt=%d err=%v", exportAuditCnt, err)
	}

	// 6. Verify 413 compliance_export_too_large and fail-closed ledger (no row written on 413)!
	deps.ComplianceService.(*service.ComplianceService).WithMaxArchiveBytes(128)
	tooBigRec := doWave2JSON(t, router, http.MethodPost, "/admin/compliance/evidence-packs", adminToken, exportBody)
	assertAPIErrorCode(t, tooBigRec, http.StatusRequestEntityTooLarge, "compliance_export_too_large")

	var ledgerCntAfter413 int
	if err := db.QueryRow(`SELECT COUNT(*) FROM compliance_evidence_exports`).Scan(&ledgerCntAfter413); err != nil || ledgerCntAfter413 != 2 {
		t.Fatalf("413 oversized export must NOT persist ledger row, got count=%d err=%v", ledgerCntAfter413, err)
	}

	// Bonus: prove BuildComplianceEvidencePackZIP produces bit-for-bit identical ZIP bytes when invoked twice on identical inputs.
	fixedTime := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	fixedEntries := []service.ComplianceArtifactPayload{
		{Path: "a.csv", Content: []byte("col\nval\n"), RowCount: 1, TotalMatched: 1},
		{Path: "b.json", Content: []byte(`{"ok":true}` + "\n"), RowCount: 1, TotalMatched: 1},
	}
	z1, _, _, _, err := service.BuildComplianceEvidencePackZIP("exp-det-1", fixedTime, fixedTime.Add(-time.Hour), fixedTime, adminID, "env", fixedEntries, model.MaxComplianceExportArchiveBytes)
	if err != nil {
		t.Fatalf("BuildComplianceEvidencePackZIP #1: %v", err)
	}
	z2, _, _, _, err := service.BuildComplianceEvidencePackZIP("exp-det-1", fixedTime, fixedTime.Add(-time.Hour), fixedTime, adminID, "env", fixedEntries, model.MaxComplianceExportArchiveBytes)
	if err != nil {
		t.Fatalf("BuildComplianceEvidencePackZIP #2: %v", err)
	}
	if !bytes.Equal(z1, z2) {
		t.Fatal("BuildComplianceEvidencePackZIP produced non-deterministic ZIP bytes")
	}
}
