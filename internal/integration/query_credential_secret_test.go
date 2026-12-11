//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func TestQueryCredentialSecret_RealMySQL_ManagedLifecycleRotationAndFallback(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// 1. Verify migration 00047 rolls down and re-ups cleanly on a disposable
	// schema, with table and column comments intact.
	migName := uniqueImportDBName("m47_down")
	createDatabase(t, db, migName)
	t.Cleanup(func() { dropDatabase(t, db, migName) })
	migDB := openNamedTestDB(t, migName)
	applyMigrations(t, migDB)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(migDB, ".", 46); err != nil {
		t.Fatalf("goose down to 46: %v", err)
	}
	if tableExists(t, migDB, "query_credential_secrets") {
		t.Fatal("query_credential_secrets must be dropped after migration 00047 down")
	}
	if err := goose.Up(migDB, "."); err != nil {
		t.Fatalf("goose up: %v", err)
	}
	if !tableExists(t, migDB, "query_credential_secrets") {
		t.Fatal("query_credential_secrets missing after migration 00047 up")
	}
	var uncommentedCols int
	if err := migDB.QueryRow(`
		select count(*)
		from information_schema.columns
		where table_schema = DATABASE()
		  and table_name = 'query_credential_secrets'
		  and trim(column_comment) = ''
	`).Scan(&uncommentedCols); err != nil || uncommentedCols != 0 {
		t.Fatalf("query_credential_secrets uncommented columns = %d err=%v, want 0", uncommentedCols, err)
	}

	// Provision a staging MySQL query target bound to our disposable Testcontainers MySQL host:port.
	targetID, _ := newCredentialApiTarget(t, true)
	const ref = "MANAGED_IT_MYSQL_RO"
	// Ensure env var is UNSET so execution relies strictly on the managed vault secret.
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+ref, "")

	adminID := insertAuthzTestUser(t, db, "credsecret-it-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "credsecret-it-editor@example.com", "editor")

	// Local webhook receiver to capture credential.rotated events.
	type capturedEvent struct {
		Event     string
		Timestamp string
		Signature string
		Body      []byte
	}
	eventCh := make(chan capturedEvent, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		eventCh <- capturedEvent{
			Event:     r.Header.Get("X-ControlHub-Event"),
			Timestamp: r.Header.Get("X-ControlHub-Timestamp"),
			Signature: r.Header.Get("X-ControlHub-Signature-256"),
			Body:      body,
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()

	// Boot through the real production serverboot.Build graph!
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		WebhookAllowPrivateURLs: true,
	})
	defer parts.Close()

	t.Cleanup(func() {
		_, _ = db.Exec(`delete from query_credential_secrets where credential_ref = ?`, ref)
		_, _ = db.Exec(`delete from query_target_credentials where resource_id = ?`, targetID)
		_, _ = db.Exec(`delete from governance_webhooks where created_by_user_id = ?`, adminID)
		_, _ = db.Exec(`delete from audit_events where actor_user_id in (?, ?) and (event_type like 'query.credential.%' or event_type like 'webhook.%')`, adminID, editorID)
		_, _ = db.Exec(`delete from machine_principal_credentials where created_by_user_id = ?`, adminID)
		_, _ = db.Exec(`delete from machine_principals where created_by_user_id = ?`, adminID)
		deleteAuthzTestUser(t, db, adminID)
		deleteAuthzTestUser(t, db, editorID)
	})

	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "credsecret-it-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "credsecret-it-editor@example.com", "secret123")

	// Register a governance webhook subscribed to credential.rotated.
	const whSecret = "whsec_credsecret_it_hmac_0123456789"
	whCreateRec := doBearerBody(t, router, http.MethodPost, "/admin/webhooks",
		fmt.Sprintf(`{"name":"Cred Rotation Hook","url":%q,"signingSecret":%q,"eventTypes":["credential.rotated"]}`, receiver.URL, whSecret),
		adminToken,
	)
	if whCreateRec.Code != http.StatusCreated {
		t.Fatalf("create credential.rotated webhook = %d %s, want 201", whCreateRec.Code, whCreateRec.Body.String())
	}

	// Issue a real machine credential to prove 403 machine_scope_denied on /admin/query-credential-secrets*.
	mpRec := doBearerBody(t, router, http.MethodPost, "/admin/machine-principals",
		`{"name":"credsecret-it-machine","scopes":["inventory:read","governed-select"]}`,
		adminToken,
	)
	if mpRec.Code != http.StatusCreated {
		t.Fatalf("create machine principal = %d %s, want 201", mpRec.Code, mpRec.Body.String())
	}
	var mpIssue model.MachineCredentialIssue
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpIssue); err != nil {
		t.Fatalf("decode machine issue: %v", err)
	}

	// 2. Non-admin operator and machine credentials are refused with 403.
	for _, tc := range []struct {
		name, method, path, body, token, wantCode string
	}{
		{"editor list", http.MethodGet, "/admin/query-credential-secrets", "", editorToken, "forbidden"},
		{"editor upsert", http.MethodPut, "/admin/query-credential-secrets/" + ref, `{"dsn":"ro:pw@tcp(127.0.0.1:3306)/app"}`, editorToken, "forbidden"},
		{"editor delete", http.MethodDelete, "/admin/query-credential-secrets/" + ref, "", editorToken, "forbidden"},
		{"machine list", http.MethodGet, "/admin/query-credential-secrets", "", mpIssue.Secret, "machine_scope_denied"},
		{"machine upsert", http.MethodPut, "/admin/query-credential-secrets/" + ref, `{"dsn":"ro:pw@tcp(127.0.0.1:3306)/app"}`, mpIssue.Secret, "machine_scope_denied"},
		{"machine delete", http.MethodDelete, "/admin/query-credential-secrets/" + ref, "", mpIssue.Secret, "machine_scope_denied"},
	} {
		rec := doBearerBody(t, router, tc.method, tc.path, tc.body, tc.token)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"`+tc.wantCode+`"`) {
			t.Fatalf("%s = %d %s, want 403 %s", tc.name, rec.Code, rec.Body.String(), tc.wantCode)
		}
	}

	// Configure query target metadata referencing ref (no DSN on metadata endpoint!).
	metaRec := doBearerBody(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", targetID),
		fmt.Sprintf(`{"credentialRef":%q,"enabled":true,"environmentPolicy":"non_prod_only"}`, ref),
		adminToken,
	)
	if metaRec.Code != http.StatusOK {
		t.Fatalf("PUT target credential metadata = %d %s", metaRec.Code, metaRec.Body.String())
	}
	var beforeSecretStatus model.QueryCredentialStatusResponse
	if err := json.Unmarshal(metaRec.Body.Bytes(), &beforeSecretStatus); err != nil {
		t.Fatalf("decode metadata status: %v", err)
	}
	if beforeSecretStatus.RuntimeStatus != model.QueryCredentialRuntimeSecretMissing || beforeSecretStatus.SecretSource != model.QueryCredentialSecretSourceUnconfigured {
		t.Fatalf("before managed secret: %+v, want secret_missing + unconfigured", beforeSecretStatus)
	}

	// 3. Create managed secret with NO env var set -> encrypted at rest, secretSource="managed", real SELECT executes!
	dsnCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	validDSN := globalEnv.dsn
	validPass := dsnCfg.Passwd

	putRec := doBearerBody(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref,
		fmt.Sprintf(`{"dsn":%q}`, validDSN),
		adminToken,
	)
	if putRec.Code != http.StatusOK || putRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("PUT managed secret create = %d cc=%q body=%s", putRec.Code, putRec.Header().Get("Cache-Control"), putRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "PUT create response", putRec.Body.String(), validDSN, validPass)
	var createdSummary model.QueryCredentialSecretSummary
	if err := json.Unmarshal(putRec.Body.Bytes(), &createdSummary); err != nil {
		t.Fatalf("decode create summary: %v", err)
	}
	if createdSummary.CredentialRef != ref || createdSummary.KeyID != "derived-v1" || createdSummary.HasEnvFallback {
		t.Fatalf("unexpected create summary: %+v", createdSummary)
	}

	// Verify DB row stores cv1 encrypted envelope, never plaintext DSN.
	var storedCiphertext string
	if err := db.QueryRow(`select dsn_ciphertext from query_credential_secrets where credential_ref = ?`, ref).Scan(&storedCiphertext); err != nil {
		t.Fatalf("query stored ciphertext: %v", err)
	}
	if !strings.HasPrefix(storedCiphertext, "cv1.derived-v1.") {
		t.Fatalf("ciphertext = %q, want cv1.derived-v1.* prefix", storedCiphertext)
	}
	assertNoPlaintextSecretLeak(t, "stored ciphertext", storedCiphertext, validDSN, validPass)

	// Verify credential.rotated (action=created) webhook delivery!
	select {
	case ev := <-eventCh:
		wantSig := webhook.SignPayload(whSecret, ev.Timestamp, ev.Body)
		if ev.Event != model.GovernanceWebhookEventCredentialRotated || ev.Signature != wantSig {
			t.Fatalf("create webhook mismatch: event=%q sig=%q want=%q", ev.Event, ev.Signature, wantSig)
		}
		if !strings.Contains(string(ev.Body), `"action":"created"`) || !strings.Contains(string(ev.Body), `"`+ref+`"`) {
			t.Fatalf("unexpected create webhook body: %s", string(ev.Body))
		}
		assertNoPlaintextSecretLeak(t, "create webhook body", string(ev.Body), validDSN, validPass)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for credential.rotated (created) webhook")
	}

	// GET /query-targets/{id}/credential and batch GET report secretSource="managed" + secret_resolved.
	statusRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/%d/credential", targetID), editorToken)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET credential status = %d %s", statusRec.Code, statusRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "GET credential status", statusRec.Body.String(), validDSN, validPass)
	var statusResp model.QueryCredentialStatusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusResp); err != nil {
		t.Fatalf("decode statusResp: %v", err)
	}
	if statusResp.RuntimeStatus != model.QueryCredentialRuntimeSecretResolved || !statusResp.ExecutionEligible || statusResp.SecretSource != model.QueryCredentialSecretSourceManaged {
		t.Fatalf("status after create = %+v, want secret_resolved + eligible + managed", statusResp)
	}

	batchRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/credentials?targetId=%d", targetID), editorToken)
	if batchRec.Code != http.StatusOK {
		t.Fatalf("GET batch credentials = %d %s", batchRec.Code, batchRec.Body.String())
	}
	var batchResp model.QueryCredentialBatchStatusResponse
	if err := json.Unmarshal(batchRec.Body.Bytes(), &batchResp); err != nil {
		t.Fatalf("decode batchResp: %v", err)
	}
	if len(batchResp.Items) != 1 || batchResp.Items[0].SecretSource != model.QueryCredentialSecretSourceManaged {
		t.Fatalf("batchResp = %+v, want 1 item with secretSource=managed", batchResp)
	}

	// Real SQL execution succeeds via managed encrypted secret (and populates TargetPoolCache)!
	execRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID),
		`{"statement":"SELECT 1 AS ok"}`,
		editorToken,
	)
	if execRec.Code != http.StatusOK {
		t.Fatalf("POST execute with managed secret = %d %s, want 200", execRec.Code, execRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "execute response", execRec.Body.String(), validDSN, validPass)

	// Hold a probe MySQL pool in TargetPoolCache so we directly verify rotation evicts cached pools!
	cachedBeforeRotate, relBeforeRotate, err := parts.TargetPools.AcquireMySQL(validDSN)
	if err != nil {
		t.Fatalf("AcquireMySQL before rotate: %v", err)
	}
	relBeforeRotate()

	// 4. Rotate secret to a bad password on same host:port -> immediately evicts pool, fails execute, audits & emits webhook!
	badCfg := *dsnCfg
	badCfg.Passwd = "wrong-rotated-password-xyz"
	badDSN := badCfg.FormatDSN()

	rotRec := doBearerBody(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref,
		fmt.Sprintf(`{"dsn":%q}`, badDSN),
		adminToken,
	)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("PUT rotate secret = %d %s, want 200", rotRec.Code, rotRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "PUT rotate response", rotRec.Body.String(), badDSN, "wrong-rotated-password-xyz")

	// Prove TargetPoolCache evicted & reopened a new pool instance for validDSN (old pool was evicted immediately!).
	cachedAfterRotate, relAfterRotate, err := parts.TargetPools.AcquireMySQL(validDSN)
	if err != nil {
		t.Fatalf("AcquireMySQL after rotate: %v", err)
	}
	relAfterRotate()
	if cachedAfterRotate == cachedBeforeRotate {
		t.Fatal("TargetPoolCache must evict existing pools immediately upon secret rotation")
	}

	// Execute now uses the rotated bad password immediately without restarting the server -> backend error (502)!
	badExecRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID),
		`{"statement":"SELECT 1 AS ok"}`,
		editorToken,
	)
	if badExecRec.Code == http.StatusOK {
		t.Fatalf("execute after rotating to bad password unexpectedly succeeded: %s", badExecRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "failed execute response", badExecRec.Body.String(), badDSN, "wrong-rotated-password-xyz")

	// Verify credential.rotated (action=rotated) webhook delivery!
	select {
	case ev := <-eventCh:
		wantSig := webhook.SignPayload(whSecret, ev.Timestamp, ev.Body)
		if ev.Event != model.GovernanceWebhookEventCredentialRotated || ev.Signature != wantSig {
			t.Fatalf("rotate webhook mismatch: event=%q sig=%q want=%q", ev.Event, ev.Signature, wantSig)
		}
		if !strings.Contains(string(ev.Body), `"action":"rotated"`) {
			t.Fatalf("unexpected rotate webhook body: %s", string(ev.Body))
		}
		assertNoPlaintextSecretLeak(t, "rotate webhook body", string(ev.Body), badDSN, "wrong-rotated-password-xyz")
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for credential.rotated (rotated) webhook")
	}

	// Rotate back to valid DSN -> immediately recovers execution with zero restart!
	recoverRec := doBearerBody(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref,
		fmt.Sprintf(`{"dsn":%q}`, validDSN),
		adminToken,
	)
	if recoverRec.Code != http.StatusOK {
		t.Fatalf("PUT rotate back to valid DSN = %d %s", recoverRec.Code, recoverRec.Body.String())
	}
	select {
	case <-eventCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second credential.rotated webhook")
	}
	okExecRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID),
		`{"statement":"SELECT 1 AS ok"}`,
		editorToken,
	)
	if okExecRec.Code != http.StatusOK {
		t.Fatalf("execute after rotating back to valid DSN = %d %s, want 200", okExecRec.Code, okExecRec.Body.String())
	}

	// GET /admin/query-credential-secrets lists ref with metadata only.
	listRec := doBearer(t, router, http.MethodGet, "/admin/query-credential-secrets", adminToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/query-credential-secrets = %d %s", listRec.Code, listRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "GET list response", listRec.Body.String(), validDSN, validPass)
	var listResp model.QueryCredentialSecretListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode listResp: %v", err)
	}
	foundListed := false
	for _, item := range listResp.Items {
		if item.CredentialRef == ref {
			foundListed = true
			if item.HasEnvFallback || item.UpdatedByUserID != adminID {
				t.Fatalf("unexpected listed item: %+v", item)
			}
		}
	}
	if !foundListed {
		t.Fatalf("ref %q not found in list: %+v", ref, listResp.Items)
	}

	// 5. Delete managed secret -> execution closes when env is unset, 404 on repeat delete,
	// and seamlessly falls back to env when env var is set!
	delRec := doBearer(t, router, http.MethodDelete, "/admin/query-credential-secrets/"+ref, adminToken)
	if delRec.Code != http.StatusNoContent || delRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("DELETE secret = %d cc=%q body=%s", delRec.Code, delRec.Header().Get("Cache-Control"), delRec.Body.String())
	}

	delAgainRec := doBearer(t, router, http.MethodDelete, "/admin/query-credential-secrets/"+ref, adminToken)
	if delAgainRec.Code != http.StatusNotFound || !strings.Contains(delAgainRec.Body.String(), `"query_credential_secret_not_found"`) {
		t.Fatalf("repeat DELETE = %d %s, want 404 query_credential_secret_not_found", delAgainRec.Code, delAgainRec.Body.String())
	}

	afterDelStatusRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/%d/credential", targetID), editorToken)
	var afterDelStatus model.QueryCredentialStatusResponse
	_ = json.Unmarshal(afterDelStatusRec.Body.Bytes(), &afterDelStatus)
	if afterDelStatus.RuntimeStatus != model.QueryCredentialRuntimeSecretMissing || afterDelStatus.SecretSource != model.QueryCredentialSecretSourceUnconfigured {
		t.Fatalf("status after delete (no env) = %+v, want secret_missing + unconfigured", afterDelStatus)
	}
	closedExecRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID),
		`{"statement":"SELECT 1 AS ok"}`,
		editorToken,
	)
	if closedExecRec.Code != http.StatusForbidden {
		t.Fatalf("execute after delete with no env = %d %s, want 403", closedExecRec.Code, closedExecRec.Body.String())
	}

	// Set env fallback -> status reports secretSource="env" and execute succeeds seamlessly!
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+ref, validDSN)
	envStatusRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets/%d/credential", targetID), editorToken)
	var envStatus model.QueryCredentialStatusResponse
	_ = json.Unmarshal(envStatusRec.Body.Bytes(), &envStatus)
	if envStatus.RuntimeStatus != model.QueryCredentialRuntimeSecretResolved || envStatus.SecretSource != model.QueryCredentialSecretSourceEnv {
		t.Fatalf("status with env fallback = %+v, want secret_resolved + env", envStatus)
	}
	envExecRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", targetID),
		`{"statement":"SELECT 1 AS ok"}`,
		editorToken,
	)
	if envExecRec.Code != http.StatusOK {
		t.Fatalf("execute with env fallback = %d %s, want 200", envExecRec.Code, envExecRec.Body.String())
	}

	// 6. Verify all three atomic audit events exist and ZERO plaintext DSN/password leaked into audit_events!
	for _, evType := range []string{
		"query.credential.secret_created",
		"query.credential.secret_rotated",
		"query.credential.secret_deleted",
	} {
		var count int
		if err := db.QueryRow(`select count(*) from audit_events where actor_user_id = ? and event_type = ?`, adminID, evType).Scan(&count); err != nil || count < 1 {
			t.Fatalf("expected >=1 %s audit event, got count=%d err=%v", evType, count, err)
		}
	}
	for _, needle := range []string{validDSN, "wrong-rotated-password-xyz"} {
		var leaks int
		if err := db.QueryRow(`select count(*) from audit_events where changes like ?`, "%"+needle+"%").Scan(&leaks); err != nil || leaks != 0 {
			t.Fatalf("secret %q leaked into audit_events! count=%d err=%v", needle, leaks, err)
		}
	}
	if validPass != "" {
		var passLeaks int
		if err := db.QueryRow(`select count(*) from audit_events where actor_user_id = ? and event_type like 'query.credential.secret_%' and changes like ?`, adminID, "%"+validPass+"%").Scan(&passLeaks); err != nil || passLeaks != 0 {
			t.Fatalf("password leaked into credential secret audit_events! count=%d err=%v", passLeaks, err)
		}
	}
	// Verify repo GetSecretByRef returns ErrQueryCredentialSecretNotFound after delete.
	if _, err := mysql.NewQueryCredentialSecretRepository(db).GetSecretByRef(context.Background(), ref); err != service.ErrQueryCredentialSecretNotFound {
		t.Fatalf("GetSecretByRef after delete err = %v, want ErrQueryCredentialSecretNotFound", err)
	}
}

func TestQueryCredentialSecret_RealMySQL_VaultRewrapAPIAndCLI(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "rewrap-it-admin@example.com", "admin")
	const refLegacy = "REWRAP_LEGACY_MYSQL_RO"
	const refCurrent = "REWRAP_CURRENT_MYSQL_RO"
	const refCLI = "REWRAP_CLI_MYSQL_RO"
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from query_credential_secrets where credential_ref in (?, ?, ?)`, refLegacy, refCurrent, refCLI)
		_, _ = db.Exec(`delete from audit_events where event_type = 'query.credential.vault_rewrapped' or actor_user_id = ?`, adminID)
		deleteAuthzTestUser(t, db, adminID)
	})

	keyV1 := bytes.Repeat([]byte{0x31}, credvault.KeySizeBytes)
	keyV2 := bytes.Repeat([]byte{0x32}, credvault.KeySizeBytes)
	keyV3 := bytes.Repeat([]byte{0x33}, credvault.KeySizeBytes)

	ringV1, err := credvault.NewKeyring("k_v1", keyV1, nil)
	if err != nil {
		t.Fatalf("ringV1: %v", err)
	}
	ringV2, err := credvault.NewKeyring("k_v2", keyV2, map[string][]byte{"k_v1": keyV1})
	if err != nil {
		t.Fatalf("ringV2: %v", err)
	}
	ringV3, err := credvault.NewKeyring("k_v3", keyV3, map[string][]byte{"k_v2": keyV2})
	if err != nil {
		t.Fatalf("ringV3: %v", err)
	}

	const dsnLegacy = "ro:rewrap-legacy-secret-111@tcp(10.0.0.10:3306)/orders"
	const dsnCurrent = "ro:rewrap-current-secret-222@tcp(10.0.0.11:3306)/billing"
	repo := mysql.NewQueryCredentialSecretRepository(db)

	ctV1, kidV1, err := ringV1.Encrypt(refLegacy, dsnLegacy)
	if err != nil {
		t.Fatalf("encrypt legacy: %v", err)
	}
	if _, _, err := repo.UpsertSecretWithAudit(context.Background(), refLegacy, kidV1, ctV1, adminID); err != nil {
		t.Fatalf("seed legacy secret: %v", err)
	}
	ctV2, kidV2, err := ringV2.Encrypt(refCurrent, dsnCurrent)
	if err != nil {
		t.Fatalf("encrypt current: %v", err)
	}
	if _, _, err := repo.UpsertSecretWithAudit(context.Background(), refCurrent, kidV2, ctV2, adminID); err != nil {
		t.Fatalf("seed current secret: %v", err)
	}

	// Boot API with keyV2 as primary and keyV1 as legacy.
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                      authzIntegrationSecret,
		CredentialEncryptionKeyID:      "k_v2",
		CredentialEncryptionKey:        keyV2,
		CredentialEncryptionLegacyKeys: map[string][]byte{"k_v1": keyV1},
	})
	defer parts.Close()
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "rewrap-it-admin@example.com", "secret123")

	rwRec := doBearerBody(t, router, http.MethodPost, "/admin/query-credential-secrets/rewrap", `{}`, adminToken)
	if rwRec.Code != http.StatusOK || rwRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /admin/query-credential-secrets/rewrap = %d cc=%q body=%s", rwRec.Code, rwRec.Header().Get("Cache-Control"), rwRec.Body.String())
	}
	assertNoPlaintextSecretLeak(t, "rewrap API response", rwRec.Body.String(), dsnLegacy, "rewrap-legacy-secret-111")
	var apiRes model.QueryCredentialSecretRewrapResult
	if err := json.Unmarshal(rwRec.Body.Bytes(), &apiRes); err != nil {
		t.Fatalf("decode rewrap response: %v", err)
	}
	if apiRes.PrimaryKeyID != "k_v2" || apiRes.RewrappedCount < 1 || apiRes.SkippedCount < 1 {
		t.Fatalf("unexpected API rewrap counts: %+v", apiRes)
	}

	// Verify legacy row is now encrypted under k_v2 and decrypts with primary-only k_v2 ring!
	recAfterAPI, err := repo.GetSecretByRef(context.Background(), refLegacy)
	if err != nil {
		t.Fatalf("GetSecretByRef after API rewrap: %v", err)
	}
	if recAfterAPI.KeyID != "k_v2" || !strings.HasPrefix(recAfterAPI.DSNCiphertext, "cv1.k_v2.") {
		t.Fatalf("legacy secret not rewrapped to k_v2: %+v", recAfterAPI)
	}
	primaryOnlyV2, _ := credvault.NewKeyring("k_v2", keyV2, nil)
	if plain, err := primaryOnlyV2.Decrypt(refLegacy, recAfterAPI.DSNCiphertext); err != nil || plain != dsnLegacy {
		t.Fatalf("decrypt with primary-only k_v2 = (%q, %v)", plain, err)
	}

	// Now test CLI opscli.RunVaultRewrap rotating k_v2 -> k_v3!
	cliRes, err := opscli.RunVaultRewrap(context.Background(), db, ringV3)
	if err != nil {
		t.Fatalf("opscli.RunVaultRewrap: %v", err)
	}
	if cliRes.PrimaryKeyID != "k_v3" || cliRes.RewrappedCount < 2 {
		t.Fatalf("unexpected CLI rewrap result: %+v", cliRes)
	}
	var report bytes.Buffer
	opscli.PrintVaultRewrapReport(&report, cliRes)
	assertNoPlaintextSecretLeak(t, "CLI rewrap report", report.String(), dsnLegacy, "rewrap-legacy-secret-111")
	if !strings.Contains(report.String(), "primaryKeyId: k_v3") {
		t.Fatalf("CLI rewrap report missing primaryKeyId: %s", report.String())
	}

	// Verify audit events exist (both API and CLI) with zero DSN leakage.
	var rewrapAudits int
	if err := db.QueryRow(`select count(*) from audit_events where event_type = 'query.credential.vault_rewrapped'`).Scan(&rewrapAudits); err != nil || rewrapAudits < 2 {
		t.Fatalf("rewrap audit count = %d err=%v, want >= 2", rewrapAudits, err)
	}
	var leakCount int
	if err := db.QueryRow(`select count(*) from audit_events where event_type = 'query.credential.vault_rewrapped' and (cast(changes as char) like '%rewrap-legacy-secret-111%' or cast(changes as char) like '%rewrap-current-secret-222%')`).Scan(&leakCount); err != nil || leakCount != 0 {
		t.Fatalf("vault_rewrapped audit leaked DSN: count=%d err=%v", leakCount, err)
	}
}

func assertNoPlaintextSecretLeak(t *testing.T, label, payload, dsn, password string) {
	t.Helper()
	if strings.Contains(payload, dsn) {
		t.Fatalf("%s leaked full DSN: %s", label, payload)
	}
	if password != "" && strings.Contains(payload, password) {
		t.Fatalf("%s leaked password %q: %s", label, password, payload)
	}
	if strings.Contains(payload, "tcp(") {
		t.Fatalf("%s leaked tcp( DSN fragment: %s", label, payload)
	}
}
