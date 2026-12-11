//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/credvault"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/opscli"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/webhook"
)

func TestV131WebhookPathRedactionVaultRewrapAndCLIBackfill(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "v131-wh-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v131-wh-editor@example.com", "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM governance_webhooks`)
		deleteAuthzTestUser(t, db, editorID)
		deleteAuthzTestUser(t, db, adminID)
	})

	keyV1 := bytes.Repeat([]byte{0x41}, credvault.KeySizeBytes)
	keyV2 := bytes.Repeat([]byte{0x42}, credvault.KeySizeBytes)

	// Seed 4 historical rows:
	// 1. Pre-00052 legacy plaintext Feishu row (url_ciphertext IS NULL, raw token in url, wh1 signing secret).
	// 2. Legacy v1.1/v1.2 Slack row (wh1 url_ciphertext + wh1 signing secret, but stored url still unredacted!).
	// 3. Already-v1.3.1 cv1.k_v1 encrypted (per-row, per-column AAD) + redacted controlhub row.
	// 4. v1.3.1 JWT_SECRET-only cv1.derived-v1. row (P0-1 regression: MUST decrypt & migrate when CONTROLHUB_CREDENTIAL_ENCRYPTION_KEY is later configured!).
	wh1Cipher, err := webhook.NewSecretCipher(authzIntegrationSecret)
	if err != nil {
		t.Fatalf("NewSecretCipher: %v", err)
	}
	krV1, err := credvault.NewKeyring("k_v1", keyV1, nil)
	if err != nil {
		t.Fatalf("NewKeyring k_v1: %v", err)
	}
	v1Cipher := wh1Cipher.WithKeyring(krV1)

	const rawFeishuURL = "https://open.feishu.cn/open-apis/bot/v2/hook/legacy-feishu-secret-9988"
	const rawSlackURL = "https://hooks.slack.com/services/T12345678/B87654321/legacySlackSecret7766"
	const cleanURL = "https://hooks.example.com/webhooks/controlhub"
	const derivedDiscordURL = "https://canary.discord.com/api/v10/webhooks/1234567890/derivedDiscordSecret4455"

	wh1SigCT, _ := wh1Cipher.EncryptSigningSecret(1, "whsec_legacy_wh1_secret_012345")
	wh1SlackURLCT, _ := wh1Cipher.EncryptURL(2, rawSlackURL)

	res1, err := db.Exec(`
		INSERT INTO governance_webhooks (name, url, url_ciphertext, signing_secret_ciphertext, event_types, payload_format, is_active, created_by_user_id)
		VALUES ('Legacy Plaintext Feishu', ?, NULL, ?, '["user.created"]', 'feishu', 1, ?)
	`, rawFeishuURL, wh1SigCT, adminID)
	if err != nil {
		t.Fatalf("seed legacy feishu webhook: %v", err)
	}
	feishuID, _ := res1.LastInsertId()

	res2, err := db.Exec(`
		INSERT INTO governance_webhooks (name, url, url_ciphertext, signing_secret_ciphertext, event_types, payload_format, is_active, created_by_user_id)
		VALUES ('Legacy Unredacted Slack', ?, ?, ?, '["user.created"]', 'slack', 1, ?)
	`, rawSlackURL, wh1SlackURLCT, wh1SigCT, adminID)
	if err != nil {
		t.Fatalf("seed legacy slack webhook: %v", err)
	}
	slackID, _ := res2.LastInsertId()

	res3, err := db.Exec(`
		INSERT INTO governance_webhooks (name, url, url_ciphertext, signing_secret_ciphertext, event_types, payload_format, is_active, created_by_user_id)
		VALUES ('Current Clean Hook', ?, NULL, '', '["user.created"]', 'controlhub', 1, ?)
	`, cleanURL, adminID)
	if err != nil {
		t.Fatalf("seed current clean webhook: %v", err)
	}
	cleanID, _ := res3.LastInsertId()
	v1CleanURLCT, _ := v1Cipher.EncryptURL(uint64(cleanID), cleanURL)
	v1CleanSigCT, _ := v1Cipher.EncryptSigningSecret(uint64(cleanID), "whsec_current_v1_secret_012345")
	if _, err := db.Exec(`UPDATE governance_webhooks SET url_ciphertext = ?, signing_secret_ciphertext = ? WHERE id = ?`, v1CleanURLCT, v1CleanSigCT, cleanID); err != nil {
		t.Fatalf("seal clean webhook row: %v", err)
	}

	// Row 4: created via a JWT_SECRET-only serverboot instance (produces cv1.derived-v1. with per-row AAD!).
	derivedDeps, derivedParts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	derivedRouter := api.NewRouter(derivedDeps)
	derivedAdminToken := mustLogin(t, derivedRouter, "v131-wh-admin@example.com", "secret123")
	derivedCreateRec := doBearerWithBody(t, derivedRouter, http.MethodPost, "/admin/webhooks", derivedAdminToken, fmt.Sprintf(`{
		"name": "Derived Keyring Discord Hook",
		"url": %q,
		"signingSecret": "whsec_derived_keyring_secret_1234",
		"eventTypes": ["user.created"],
		"payloadFormat": "controlhub"
	}`, derivedDiscordURL))
	derivedParts.Close()
	if derivedCreateRec.Code != http.StatusCreated {
		t.Fatalf("JWT_SECRET-only POST /admin/webhooks = %d body=%s", derivedCreateRec.Code, derivedCreateRec.Body.String())
	}
	var createdDerived model.GovernanceWebhook
	_ = json.Unmarshal(derivedCreateRec.Body.Bytes(), &createdDerived)
	if createdDerived.URL != "https://canary.discord.com/api/v10/webhooks/****/****4455" {
		t.Fatalf("JWT_SECRET-only Discord URL not redacted: %q", createdDerived.URL)
	}
	var derivedInitURLCT string
	_ = db.QueryRow(`SELECT url_ciphertext FROM governance_webhooks WHERE id = ?`, createdDerived.ID).Scan(&derivedInitURLCT)
	if !strings.HasPrefix(derivedInitURLCT, "cv1.derived-v1.") {
		t.Fatalf("expected cv1.derived-v1. ciphertext from JWT_SECRET-only boot, got %q", derivedInitURLCT)
	}

	// P1-1 / P0-1 CLI check: running RunVaultRewrap WITHOUT JWT_SECRET against legacy wh1 rows MUST surface ErrLegacyWebhookSecretRequired.
	if _, err := opscli.RunVaultRewrap(context.Background(), db, krV1); !errors.Is(err, webhook.ErrLegacyWebhookSecretRequired) {
		t.Fatalf("CLI RunVaultRewrap without JWT_SECRET on wh1 rows err = %v, want ErrLegacyWebhookSecretRequired", err)
	}

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k_v1",
		CredentialEncryptionKey:   keyV1,
	})
	defer parts.Close()
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, "v131-wh-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v131-wh-editor@example.com", "secret123")

	// 1. GET /admin/webhooks masks raw Feishu & Slack path secrets even before backfill runs.
	listRec := doBearer(t, router, http.MethodGet, "/admin/webhooks", adminToken)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /admin/webhooks = %d body=%s", listRec.Code, listRec.Body.String())
	}
	for _, secret := range []string{"legacy-feishu-secret", "T12345678", "B87654321", "legacySlackSecret", "derivedDiscordSecret"} {
		if strings.Contains(listRec.Body.String(), secret) {
			t.Fatalf("GET /admin/webhooks leaked %q: %s", secret, listRec.Body.String())
		}
	}

	// 2. Editor gets 403 and invalid JSON body gets 400 on POST /admin/webhooks/rewrap.
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks/rewrap", editorToken, `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("editor POST /admin/webhooks/rewrap = %d, want 403", rec.Code)
	}
	if rec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks/rewrap", adminToken, `{"extra":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field POST /admin/webhooks/rewrap = %d, want 400", rec.Code)
	}

	// 3. Fresh admin POST /admin/webhooks/rewrap seals legacy plaintext Feishu, upgrades wh1 -> cv1.k_v1,
	//    upgrades JWT_SECRET-only cv1.derived-v1. -> cv1.k_v1 (P0-1!), re-redacts Slack, skips Clean.
	rwRec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks/rewrap", adminToken, `{}`)
	if rwRec.Code != http.StatusOK || rwRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST /admin/webhooks/rewrap = %d cc=%q body=%s", rwRec.Code, rwRec.Header().Get("Cache-Control"), rwRec.Body.String())
	}
	var rwRes model.QueryCredentialSecretRewrapResult
	if err := json.Unmarshal(rwRec.Body.Bytes(), &rwRes); err != nil {
		t.Fatalf("decode rewrap response: %v", err)
	}
	if rwRes.PrimaryKeyID != "k_v1" || rwRes.TotalCount != 4 || rwRes.RewrappedCount != 3 || rwRes.SkippedCount != 1 {
		t.Fatalf("POST /admin/webhooks/rewrap = %+v, want primaryKeyId=k_v1 total=4 rewrapped=3 skipped=1", rwRes)
	}

	// Verify DB rows directly: Feishu & Slack display URLs redacted, ciphertexts under cv1.k_v1, plaintext preserved on decrypt!
	var gotFeishuURL, gotFeishuURLCT, gotFeishuSigCT string
	if err := db.QueryRow(`SELECT url, coalesce(url_ciphertext,''), signing_secret_ciphertext FROM governance_webhooks WHERE id = ?`, feishuID).
		Scan(&gotFeishuURL, &gotFeishuURLCT, &gotFeishuSigCT); err != nil {
		t.Fatalf("query feishu row: %v", err)
	}
	if gotFeishuURL != "https://open.feishu.cn/open-apis/bot/v2/hook/****9988" || !strings.HasPrefix(gotFeishuURLCT, "cv1.k_v1.") || !strings.HasPrefix(gotFeishuSigCT, "cv1.k_v1.") {
		t.Fatalf("feishu row not backfilled/sealed under k_v1: url=%q urlCT=%q sigCT=%q", gotFeishuURL, gotFeishuURLCT, gotFeishuSigCT)
	}
	if plain, err := v1Cipher.DecryptURL(uint64(feishuID), gotFeishuURLCT); err != nil || plain != rawFeishuURL {
		t.Fatalf("decrypt backfilled feishu url = (%q, %v)", plain, err)
	}

	// Verify row 4 (derived-v1 -> k_v1) decrypts with primary-only k_v1 (no JWT_SECRET needed after rewrap!).
	krV1Only, _ := credvault.NewKeyring("k_v1", keyV1, nil)
	v1OnlyCipher, _ := webhook.NewKeyringSecretCipher(krV1Only, "")
	var gotDerivedURLCT, gotDerivedSigCT string
	_ = db.QueryRow(`SELECT url_ciphertext, signing_secret_ciphertext FROM governance_webhooks WHERE id = ?`, createdDerived.ID).Scan(&gotDerivedURLCT, &gotDerivedSigCT)
	if !strings.HasPrefix(gotDerivedURLCT, "cv1.k_v1.") || !strings.HasPrefix(gotDerivedSigCT, "cv1.k_v1.") {
		t.Fatalf("derived-v1 row not migrated to k_v1: urlCT=%q sigCT=%q", gotDerivedURLCT, gotDerivedSigCT)
	}
	if plain, err := v1OnlyCipher.DecryptURL(createdDerived.ID, gotDerivedURLCT); err != nil || plain != derivedDiscordURL {
		t.Fatalf("primary-only k_v1 decrypt migrated derived-v1 URL = (%q, %v)", plain, err)
	}

	// P0-2: Per-row and per-column AAD binding rejects cross-row AND cross-column swaps against real DB ciphertexts!
	if _, err := v1OnlyCipher.DecryptURL(uint64(slackID), gotFeishuURLCT); err == nil {
		t.Fatal("P0-2 violation: swapping feishu url_ciphertext onto slack row decrypted!")
	}
	if _, err := v1OnlyCipher.DecryptSigningSecret(uint64(feishuID), gotFeishuURLCT); err == nil {
		t.Fatal("P0-2 violation: swapping url_ciphertext into signing_secret_ciphertext on same row decrypted!")
	}
	if _, err := v1OnlyCipher.DecryptURL(uint64(feishuID), gotFeishuSigCT); err == nil {
		t.Fatal("P0-2 violation: swapping signing_secret_ciphertext into url_ciphertext on same row decrypted!")
	}

	var gotSlackURL, gotSlackURLCT string
	if err := db.QueryRow(`SELECT url, coalesce(url_ciphertext,'') FROM governance_webhooks WHERE id = ?`, slackID).
		Scan(&gotSlackURL, &gotSlackURLCT); err != nil {
		t.Fatalf("query slack row: %v", err)
	}
	if gotSlackURL != "https://hooks.slack.com/services/****/****/****7766" || !strings.HasPrefix(gotSlackURLCT, "cv1.k_v1.") {
		t.Fatalf("slack row not re-redacted/rewrapped: url=%q urlCT=%q", gotSlackURL, gotSlackURLCT)
	}

	// 4. Second POST /admin/webhooks/rewrap is an idempotent no-op.
	rwRec2 := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks/rewrap", adminToken, ``)
	if rwRec2.Code != http.StatusOK {
		t.Fatalf("second POST /admin/webhooks/rewrap = %d body=%s", rwRec2.Code, rwRec2.Body.String())
	}
	var rwRes2 model.QueryCredentialSecretRewrapResult
	_ = json.Unmarshal(rwRec2.Body.Bytes(), &rwRes2)
	if rwRes2.RewrappedCount != 0 || rwRes2.SkippedCount != 4 || rwRes2.TotalCount != 4 {
		t.Fatalf("second rewrap = %+v, want rewrapped=0 skipped=4 total=4", rwRes2)
	}

	// 5. CLI opscli.RunVaultRewrapWithLegacyWebhookSecret rotates k_v1 -> k_v2 AND migrates a fresh derived-v1 row cleanly!
	derivedKR, _ := credvault.NewDerivedKeyring(authzIntegrationSecret, nil)
	derivedOnlyCipher := wh1Cipher.WithKeyring(derivedKR)
	cliDerivedURLCT, _ := derivedOnlyCipher.EncryptURL(uint64(cleanID), cleanURL)
	if _, err := db.Exec(`UPDATE governance_webhooks SET url_ciphertext = ? WHERE id = ?`, cliDerivedURLCT, cleanID); err != nil {
		t.Fatalf("re-seed derived-v1 row for CLI test: %v", err)
	}
	krV2, err := credvault.NewKeyring("k_v2", keyV2, map[string][]byte{"k_v1": keyV1})
	if err != nil {
		t.Fatalf("NewKeyring k_v2: %v", err)
	}
	cliRes, err := opscli.RunVaultRewrapWithLegacyWebhookSecret(context.Background(), db, krV2, authzIntegrationSecret)
	if err != nil {
		t.Fatalf("opscli.RunVaultRewrapWithLegacyWebhookSecret k_v2: %v", err)
	}
	if cliRes.PrimaryKeyID != "k_v2" || cliRes.RewrappedCount < 4 {
		t.Fatalf("CLI rewrap = %+v, want primaryKeyId=k_v2 rewrapped>=4", cliRes)
	}
	krV2Only, _ := credvault.NewKeyring("k_v2", keyV2, nil)
	v2OnlyCipher, _ := webhook.NewKeyringSecretCipher(krV2Only, "")
	for _, id := range []uint64{uint64(feishuID), uint64(slackID), uint64(cleanID), createdDerived.ID} {
		var uCT, sCT string
		_ = db.QueryRow(`SELECT url_ciphertext, signing_secret_ciphertext FROM governance_webhooks WHERE id = ?`, id).Scan(&uCT, &sCT)
		if !strings.HasPrefix(uCT, "cv1.k_v2.") || !strings.HasPrefix(sCT, "cv1.k_v2.") {
			t.Fatalf("row %d not rewrapped onto k_v2: urlCT=%q sigCT=%q", id, uCT, sCT)
		}
		if _, err := v2OnlyCipher.DecryptURL(id, uCT); err != nil {
			t.Fatalf("primary-only k_v2 failed to decrypt row %d url: %v", id, err)
		}
		if _, err := v2OnlyCipher.DecryptSigningSecret(id, sCT); err != nil {
			t.Fatalf("primary-only k_v2 failed to decrypt row %d signing secret: %v", id, err)
		}
	}

	// 6. Verify governance_webhook.vault_rewrapped audit events exist and leak ZERO URLs/tokens/secrets.
	var auditCount, leakCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'governance_webhook.vault_rewrapped'`).Scan(&auditCount); err != nil || auditCount < 3 {
		t.Fatalf("governance_webhook.vault_rewrapped audit count = %d err=%v, want >= 3", auditCount, err)
	}
	if err := db.QueryRow(`
		SELECT COUNT(*) FROM audit_events
		WHERE event_type = 'governance_webhook.vault_rewrapped'
		  AND (CAST(changes AS CHAR) LIKE '%legacy-feishu%' OR CAST(changes AS CHAR) LIKE '%legacySlack%' OR CAST(changes AS CHAR) LIKE '%whsec_%')
	`).Scan(&leakCount); err != nil || leakCount != 0 {
		t.Fatalf("vault_rewrapped audit leaked webhook secret: count=%d err=%v", leakCount, err)
	}

	// 7. Creating a Slack webhook via POST /admin/webhooks never echoes or audits raw path secrets.
	createRec := doBearerWithBody(t, router, http.MethodPost, "/admin/webhooks", adminToken, `{
		"name": "New Slack Ops",
		"url": "https://hooks.slack.com/services/T55555555/B66666666/brandNewSecret9876",
		"signingSecret": "whsec_brand_new_slack_123456",
		"eventTypes": ["user.created"],
		"payloadFormat": "slack"
	}`)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/webhooks slack = %d body=%s", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), "T55555555") || strings.Contains(createRec.Body.String(), "brandNewSecret") ||
		!strings.Contains(createRec.Body.String(), "https://hooks.slack.com/services/****/****/****9876") {
		t.Fatalf("POST /admin/webhooks slack response did not mask path token: %s", createRec.Body.String())
	}
	var createLeak int
	_ = db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'webhook.created' AND (CAST(changes AS CHAR) LIKE '%T55555555%' OR CAST(changes AS CHAR) LIKE '%brandNewSecret%')`).Scan(&createLeak)
	if createLeak != 0 {
		t.Fatalf("webhook.created audit leaked raw Slack path token: count=%d", createLeak)
	}
}

func TestV131ScopedClusterIDAndSharedInvestigationDependencyIsolation(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "v131-scope-admin@example.com", "admin")
	scopedAID := insertAuthzTestUser(t, db, "v131-scope-usera@example.com", "editor")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, scopedAID)
		deleteAuthzTestUser(t, db, adminID)
	})

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:               authzIntegrationSecret,
		DeploymentInvestigation: true,
	})
	defer parts.Close()
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "v131-scope-admin@example.com", "secret123")

	// Resolve staging environment + 2 distinct owners.
	var stagingEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("select staging env: %v", err)
	}
	resOwnerA, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('V131 Owner A', 'v131-owner-a@example.com')`)
	if err != nil {
		t.Fatalf("insert owner A: %v", err)
	}
	ownerAID64, _ := resOwnerA.LastInsertId()
	ownerAID := uint64(ownerAID64)

	resOwnerB, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('V131 Owner B', 'v131-owner-b@example.com')`)
	if err != nil {
		t.Fatalf("insert owner B: %v", err)
	}
	ownerBID64, _ := resOwnerB.LastInsertId()
	ownerBID := uint64(ownerBID64)

	// Create Team A scoped strictly to (stagingEnvID, ownerAID) and assign scopedAID.
	resTeamA, err := db.Exec(`INSERT INTO teams (slug, name, description, owner_id) VALUES ('v131-team-a', 'V131 Team A', 'scope test', ?)`, ownerAID)
	if err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	teamAID, _ := resTeamA.LastInsertId()
	_, err = db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, ?)`, teamAID, stagingEnvID, ownerAID)
	if err != nil {
		t.Fatalf("insert team_scopes: %v", err)
	}
	_, err = db.Exec(`INSERT INTO team_members (team_id, user_id, role, source) VALUES (?, ?, 'member', 'manual')`, teamAID, scopedAID)
	if err != nil {
		t.Fatalf("insert team_members: %v", err)
	}
	_, err = db.Exec(`UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedAID)
	if err != nil {
		t.Fatalf("set scoped access_mode: %v", err)
	}
	scopedAToken := mustLogin(t, router, "v131-scope-usera@example.com", "secret123")

	insertRes := func(rtype, subtype, name, displayName string, ownerID uint64) uint64 {
		res, err := db.Exec(`
			INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, origin, labels)
			VALUES (?, ?, ?, ?, ?, ?, 'active', 'manual', '{}')
		`, rtype, subtype, name, displayName, stagingEnvID, ownerID)
		if err != nil {
			t.Fatalf("insert resource %s: %v", name, err)
		}
		id, _ := res.LastInsertId()
		return uint64(id)
	}

	// Team B parent cluster + Team A member DB instance (member_of -> Team B cluster!).
	clusterBID := insertRes("database_cluster", "mysql_cluster", "v131-secret-cluster-b", "V131 Secret Cluster B", ownerBID)
	dbAID := insertRes("database_instance", "mysql_instance", "v131-member-db-a", "V131 Member DB A", ownerAID)
	dbBID := insertRes("database_instance", "mysql_instance", "v131-secret-db-b", "V131 Secret DB B", ownerBID)
	svcAID := insertRes("service", "backend_service", "v131-orders-svc-a", "V131 Orders Svc A", ownerAID)

	_, err = db.Exec(`INSERT INTO resource_profiles_database_instance (resource_id, engine, version, host, port, role, spec) VALUES (?, 'mysql', '8.0', '10.1.0.10', 3306, 'primary', '{}')`, dbAID)
	if err != nil {
		t.Fatalf("insert dbA profile: %v", err)
	}
	_, err = db.Exec(`INSERT INTO resource_relations (from_resource_id, to_resource_id, relation_type) VALUES (?, ?, 'member_of'), (?, ?, 'depends_on'), (?, ?, 'depends_on')`,
		dbAID, clusterBID, svcAID, dbAID, svcAID, dbBID)
	if err != nil {
		t.Fatalf("insert relations: %v", err)
	}

	// Clean up test rows before deleteAuthzTestUser runs (t.Cleanup is LIFO).
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM service_investigation_runs WHERE service_id = ?`, svcAID)
		_, _ = db.Exec(`DELETE FROM service_deployments WHERE event_id = 'v131-rel-1'`)
		_, _ = db.Exec(`DELETE FROM resource_relations WHERE from_resource_id IN (?, ?)`, dbAID, svcAID)
		_, _ = db.Exec(`DELETE FROM resource_profiles_database_instance WHERE resource_id = ?`, dbAID)
		_, _ = db.Exec(`DELETE FROM resources WHERE id IN (?, ?, ?, ?)`, clusterBID, dbAID, dbBID, svcAID)
		_, _ = db.Exec(`DELETE FROM team_members WHERE team_id = ?`, teamAID)
		_, _ = db.Exec(`DELETE FROM team_scopes WHERE team_id = ?`, teamAID)
		_, _ = db.Exec(`DELETE FROM teams WHERE id = ?`, teamAID)
		_, _ = db.Exec(`DELETE FROM owners WHERE id IN (?, ?)`, ownerAID, ownerBID)
	})

	// 1. Unrestricted admin sees clusterId == clusterBID on GET /resources/{dbA} and GET /resources.
	adminGet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d", dbAID), adminToken)
	if adminGet.Code != http.StatusOK {
		t.Fatalf("admin GET /resources/%d = %d body=%s", dbAID, adminGet.Code, adminGet.Body.String())
	}
	var adminWrap struct {
		Resource model.Resource `json:"resource"`
	}
	if err := json.Unmarshal(adminGet.Body.Bytes(), &adminWrap); err != nil {
		t.Fatalf("decode admin GET /resources/%d: %v", dbAID, err)
	}
	if adminWrap.Resource.ID != dbAID || adminWrap.Resource.ClusterId == nil || *adminWrap.Resource.ClusterId != clusterBID {
		t.Fatalf("admin GET /resources/%d = (id=%d, clusterId=%v), want (id=%d, clusterId=%d)",
			dbAID, adminWrap.Resource.ID, adminWrap.Resource.ClusterId, dbAID, clusterBID)
	}

	// 2. Scoped User A sees dbA on GET /resources/{dbA} and GET /resources, but out-of-scope clusterId MUST be nil!
	scopedGet := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d", dbAID), scopedAToken)
	if scopedGet.Code != http.StatusOK {
		t.Fatalf("scoped GET /resources/%d = %d body=%s", dbAID, scopedGet.Code, scopedGet.Body.String())
	}
	var scopedWrap struct {
		Resource model.Resource `json:"resource"`
	}
	if err := json.Unmarshal(scopedGet.Body.Bytes(), &scopedWrap); err != nil {
		t.Fatalf("decode scoped GET /resources/%d: %v", dbAID, err)
	}
	if scopedWrap.Resource.ID != dbAID || scopedWrap.Resource.ClusterId != nil {
		t.Fatalf("scoped GET /resources/%d = (id=%d, clusterId=%v), want (id=%d, clusterId=nil)",
			dbAID, scopedWrap.Resource.ID, scopedWrap.Resource.ClusterId, dbAID)
	}

	scopedList := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources?id=%d", dbAID), scopedAToken)
	if scopedList.Code != http.StatusOK {
		t.Fatalf("scoped GET /resources = %d body=%s", scopedList.Code, scopedList.Body.String())
	}
	var listResp struct {
		Items []model.Resource `json:"items"`
	}
	_ = json.Unmarshal(scopedList.Body.Bytes(), &listResp)
	if len(listResp.Items) != 1 || listResp.Items[0].ClusterId != nil {
		t.Fatalf("scoped GET /resources leaked out-of-scope clusterId: %+v", listResp.Items)
	}

	// 3. Scoped User A on GET /query-targets must not see out-of-scope clusterId/clusterName OR match ?q=Secret Cluster B!
	qtRec := doBearer(t, router, http.MethodGet, "/query-targets?q=V131+Secret+Cluster+B", scopedAToken)
	if qtRec.Code != http.StatusOK || strings.Contains(qtRec.Body.String(), "v131-member-db-a") {
		t.Fatalf("scoped GET /query-targets?q=out-of-scope-cluster leaked match: status=%d body=%s", qtRec.Code, qtRec.Body.String())
	}
	qtAllRec := doBearer(t, router, http.MethodGet, "/query-targets?q=v131-member-db-a", scopedAToken)
	if qtAllRec.Code != http.StatusOK || strings.Contains(qtAllRec.Body.String(), "V131 Secret Cluster B") {
		t.Fatalf("scoped GET /query-targets leaked out-of-scope clusterName: status=%d body=%s", qtAllRec.Code, qtAllRec.Body.String())
	}

	// 4. Admin records a deployment for svcA and saves a SHARED investigation capturing BOTH dbA and out-of-scope dbB.
	deployTime := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	recDep := doBearerWithBody(t, router, http.MethodPost, "/admin/service-deployments", adminToken, fmt.Sprintf(`{
		"eventId": "v131-rel-1",
		"serviceId": %d,
		"environmentId": %d,
		"deployedAt": %q,
		"sourceUrl": "https://github.com/Fanduzi/ControlHub-Backend/commit/0123456789abcdef0123456789abcdef01234567"
	}`, svcAID, stagingEnvID, deployTime.Format(time.RFC3339)))
	if recDep.Code != http.StatusOK {
		t.Fatalf("POST /admin/service-deployments = %d body=%s", recDep.Code, recDep.Body.String())
	}

	revRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/resources/%d/service-investigation?deployment=v131-rel-1", svcAID), adminToken)
	if revRec.Code != http.StatusOK {
		t.Fatalf("admin GET service-investigation = %d body=%s", revRec.Code, revRec.Body.String())
	}
	var review model.ServiceInvestigation
	_ = json.Unmarshal(revRec.Body.Bytes(), &review)
	if len(review.Dependencies) != 2 {
		t.Fatalf("admin review dependencies = %+v, want 2 (dbA + dbB)", review.Dependencies)
	}

	savePayload, _ := json.Marshal(model.SaveInvestigationRequest{
		Deployment:   "v131-rel-1",
		Conclusion:   "shared investigation referencing cross-team dependency",
		Visibility:   model.InvestigationVisibilityShared,
		Evidence:     &review,
		CaptureToken: review.CaptureToken,
	})
	saveRec := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/resources/%d/investigations", svcAID), adminToken, string(savePayload))
	if saveRec.Code != http.StatusOK {
		t.Fatalf("POST /resources/%d/investigations = %d body=%s", svcAID, saveRec.Code, saveRec.Body.String())
	}
	var savedRun model.SavedInvestigationRun
	_ = json.Unmarshal(saveRec.Body.Bytes(), &savedRun)

	// 5. Scoped User A reading GET /investigations/{runId} and GET /investigations sees ONLY dbA — dbB is completely stripped!
	scopedInvDetail := doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", savedRun.ID), scopedAToken)
	if scopedInvDetail.Code != http.StatusOK {
		t.Fatalf("scoped GET /investigations/%d = %d body=%s", savedRun.ID, scopedInvDetail.Code, scopedInvDetail.Body.String())
	}
	if strings.Contains(scopedInvDetail.Body.String(), "V131 Secret DB B") {
		t.Fatalf("scoped GET /investigations/%d leaked out-of-scope dependency: %s", savedRun.ID, scopedInvDetail.Body.String())
	}
	var gotScopedRun model.SavedInvestigationRun
	_ = json.Unmarshal(scopedInvDetail.Body.Bytes(), &gotScopedRun)
	if len(gotScopedRun.Evidence.Dependencies) != 1 || gotScopedRun.Evidence.Dependencies[0].ResourceID != dbAID {
		t.Fatalf("scoped GET /investigations/%d dependencies = %+v, want only dbA (%d)", savedRun.ID, gotScopedRun.Evidence.Dependencies, dbAID)
	}

	scopedInvList := doBearer(t, router, http.MethodGet, "/investigations?scope=shared", scopedAToken)
	if scopedInvList.Code != http.StatusOK || strings.Contains(scopedInvList.Body.String(), "V131 Secret DB B") {
		t.Fatalf("scoped GET /investigations leaked out-of-scope dependency: status=%d body=%s", scopedInvList.Code, scopedInvList.Body.String())
	}

	// Admin still sees both dependencies.
	adminInvDetail := doBearer(t, router, http.MethodGet, fmt.Sprintf("/investigations/%d", savedRun.ID), adminToken)
	var gotAdminRun model.SavedInvestigationRun
	_ = json.Unmarshal(adminInvDetail.Body.Bytes(), &gotAdminRun)
	if len(gotAdminRun.Evidence.Dependencies) != 2 {
		t.Fatalf("admin GET /investigations/%d dependencies = %d, want 2", savedRun.ID, len(gotAdminRun.Evidence.Dependencies))
	}
}

func TestV131SREMetricsPrecisionAndExplicitTeamScopeNarrowing(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "v131-sre-admin@example.com", "admin")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, adminID)
	})

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret,
	})
	defer parts.Close()
	router := api.NewRouter(deps)
	adminToken := mustLogin(t, router, "v131-sre-admin@example.com", "secret123")

	var prodEnvID, stagingEnvID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("select prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stagingEnvID); err != nil {
		t.Fatalf("select staging env: %v", err)
	}

	resOwner, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('V131 Shared Owner', 'v131-shared-owner@example.com')`)
	if err != nil {
		t.Fatalf("insert owner: %v", err)
	}
	ownerID64, _ := resOwner.LastInsertId()
	ownerID := uint64(ownerID64)

	resOwner2, err := db.Exec(`INSERT INTO owners (name, email) VALUES ('V131 Fallback Owner', 'v131-fallback-owner@example.com')`)
	if err != nil {
		t.Fatalf("insert owner 2: %v", err)
	}
	owner2ID64, _ := resOwner2.LastInsertId()
	owner2ID := uint64(owner2ID64)

	// Insert 1 production CI and 1 staging CI under ownerID, plus 2 CIs (prod + staging) under owner2ID.
	_, err = db.Exec(`
		INSERT INTO resources (resource_type, resource_subtype, name, display_name, environment_id, owner_id, lifecycle_status, origin, labels)
		VALUES
		('service', 'backend_service', 'v131-sre-prod-svc', 'V131 Prod Svc', ?, ?, 'active', 'manual', '{}'),
		('service', 'backend_service', 'v131-sre-stg-svc', 'V131 Staging Svc', ?, ?, 'active', 'manual', '{}'),
		('service', 'backend_service', 'v131-fb-prod-svc', 'V131 FB Prod Svc', ?, ?, 'active', 'manual', '{}'),
		('service', 'backend_service', 'v131-fb-stg-svc', 'V131 FB Staging Svc', ?, ?, 'active', 'manual', '{}')
	`, prodEnvID, ownerID, stagingEnvID, ownerID, prodEnvID, owner2ID, stagingEnvID, owner2ID)
	if err != nil {
		t.Fatalf("insert resources: %v", err)
	}

	// Team 1 has owner_id = ownerID AND explicit staging-only team_scopes rule!
	resTeamStg, err := db.Exec(`INSERT INTO teams (slug, name, description, owner_id) VALUES ('v131-staging-only', 'V131 Staging Only', 'explicit scope', ?)`, ownerID)
	if err != nil {
		t.Fatalf("insert staging-only team: %v", err)
	}
	teamStgID, _ := resTeamStg.LastInsertId()
	if _, err := db.Exec(`INSERT INTO team_scopes (team_id, environment_id, owner_id) VALUES (?, ?, ?)`, teamStgID, stagingEnvID, ownerID); err != nil {
		t.Fatalf("insert staging-only team_scope: %v", err)
	}

	// Team 2 has owner_id = owner2ID and ZERO team_scopes rows -> falls back to owner_id!
	resTeamFB, err := db.Exec(`INSERT INTO teams (slug, name, description, owner_id) VALUES ('v131-owner-fallback', 'V131 Owner Fallback', 'fallback', ?)`, owner2ID)
	if err != nil {
		t.Fatalf("insert fallback team: %v", err)
	}
	teamFBID, _ := resTeamFB.LastInsertId()

	// Clean up test rows before deleteAuthzTestUser runs (t.Cleanup is LIFO).
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM incident_timeline_events WHERE incident_id IN (SELECT id FROM incidents WHERE title = 'V131 Immediate Sub-Second Incident')`)
		_, _ = db.Exec(`DELETE FROM incidents WHERE title = 'V131 Immediate Sub-Second Incident'`)
		_, _ = db.Exec(`DELETE FROM ops_event_outbox WHERE event_type LIKE 'incident.%'`)
		_, _ = db.Exec(`DELETE FROM team_scopes WHERE team_id IN (?, ?)`, teamStgID, teamFBID)
		_, _ = db.Exec(`DELETE FROM teams WHERE id IN (?, ?)`, teamStgID, teamFBID)
		_, _ = db.Exec(`DELETE FROM resources WHERE owner_id IN (?, ?)`, ownerID, owner2ID)
		_, _ = db.Exec(`DELETE FROM owners WHERE id IN (?, ?)`, ownerID, owner2ID)
	})

	// 1. Explicit team_scopes narrows to staging ONLY (1 CI, NOT widened to production CI of the same owner!).
	stgRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/metrics/sre?window=7d&teamId=%d", teamStgID), adminToken)
	if stgRec.Code != http.StatusOK {
		t.Fatalf("GET /ops/metrics/sre staging team = %d body=%s", stgRec.Code, stgRec.Body.String())
	}
	var stgMetrics model.SREMetricsResponse
	_ = json.Unmarshal(stgRec.Body.Bytes(), &stgMetrics)
	if stgMetrics.Fleet.ActiveResourcesTotal != 1 {
		t.Fatalf("explicit staging-only team activeResourcesTotal = %d, want 1 (must not widen via team.owner_id to production)", stgMetrics.Fleet.ActiveResourcesTotal)
	}

	// 2. Team with 0 team_scopes rows falls back to team.owner_id (sees both prod + staging CIs = 2).
	fbRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/metrics/sre?window=7d&teamId=%d", teamFBID), adminToken)
	if fbRec.Code != http.StatusOK {
		t.Fatalf("GET /ops/metrics/sre fallback team = %d body=%s", fbRec.Code, fbRec.Body.String())
	}
	var fbMetrics model.SREMetricsResponse
	_ = json.Unmarshal(fbRec.Body.Bytes(), &fbMetrics)
	if fbMetrics.Fleet.ActiveResourcesTotal != 2 {
		t.Fatalf("owner-fallback team activeResourcesTotal = %d, want 2", fbMetrics.Fleet.ActiveResourcesTotal)
	}

	// 3. Sub-second precision: an incident created right now is visible immediately in GET /ops/metrics/sre (no 1-second blind spot).
	incCreate := doBearerWithBody(t, router, http.MethodPost, "/incidents", adminToken, fmt.Sprintf(`{
		"title": "V131 Immediate Sub-Second Incident",
		"severity": "P2",
		"owningTeamId": %d,
		"environmentId": %d
	}`, teamStgID, stagingEnvID))
	if incCreate.Code != http.StatusCreated {
		t.Fatalf("POST /incidents = %d body=%s", incCreate.Code, incCreate.Body.String())
	}
	immediateRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/ops/metrics/sre?window=7d&teamId=%d", teamStgID), adminToken)
	if immediateRec.Code != http.StatusOK {
		t.Fatalf("immediate GET /ops/metrics/sre = %d body=%s", immediateRec.Code, immediateRec.Body.String())
	}
	var immediateMetrics model.SREMetricsResponse
	_ = json.Unmarshal(immediateRec.Body.Bytes(), &immediateMetrics)
	if immediateMetrics.Incidents.Total != 1 {
		t.Fatalf("immediate incident not visible in sub-second SRE metrics window: total=%d to=%s", immediateMetrics.Incidents.Total, immediateMetrics.To.Format(time.RFC3339Nano))
	}
}
