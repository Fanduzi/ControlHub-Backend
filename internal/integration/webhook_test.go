//go:build integration

package integration

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/webhook"
	"github.com/fan/controlhub/migrations"
)

func TestGovernanceWebhooks_RealMySQL_LifecycleHMACAndSSRF(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	// 1. Verify migration 00048 down and re-up cleanly on a disposable schema,
	// with table/column comments and viewer role intact.
	migName := uniqueImportDBName("m48_down")
	createDatabase(t, db, migName)
	t.Cleanup(func() { dropDatabase(t, db, migName) })
	migDB := openNamedTestDB(t, migName)
	applyMigrations(t, migDB)

	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.DownTo(migDB, ".", 47); err != nil {
		t.Fatalf("goose down to 00047: %v", err)
	}
	if tableExists(t, migDB, "governance_webhook_deliveries") || columnExists(t, migDB, "governance_webhooks", "payload_format") {
		t.Fatal("migration 00048 down must drop governance_webhook_deliveries and governance_webhooks.payload_format")
	}
	if err := goose.Up(migDB, "."); err != nil {
		t.Fatalf("goose up 00048: %v", err)
	}
	var uncommentedCols int
	if err := migDB.QueryRow(`
		select count(*)
		from information_schema.columns
		where table_schema = DATABASE()
		  and table_name = 'governance_webhook_deliveries'
		  and trim(column_comment) = ''
	`).Scan(&uncommentedCols); err != nil || uncommentedCols != 0 {
		t.Fatalf("governance_webhook_deliveries uncommented columns = %d err=%v, want 0", uncommentedCols, err)
	}

	adminID := insertAuthzTestUser(t, db, "webhook-it-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "webhook-it-editor@example.com", "editor")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from governance_webhook_deliveries where webhook_id in (select id from governance_webhooks where created_by_user_id = ?)`, adminID)
		_, _ = db.Exec(`delete from governance_webhooks where created_by_user_id = ?`, adminID)
		_, _ = db.Exec(`delete from audit_events where actor_user_id in (?, ?) and event_type like 'webhook.%'`, adminID, editorID)
		deleteAuthzTestUser(t, db, adminID)
		deleteAuthzTestUser(t, db, editorID)
	})

	// Local receiver capturing HMAC-signed governance deliveries.
	type capturedDelivery struct {
		Event     string
		Timestamp string
		Signature string
		Delivery  string
		Body      []byte
	}
	var mu sync.Mutex
	var deliveries []capturedDelivery
	eventCh := make(chan capturedDelivery, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capItem := capturedDelivery{
			Event:     r.Header.Get("X-ControlHub-Event"),
			Timestamp: r.Header.Get("X-ControlHub-Timestamp"),
			Signature: r.Header.Get("X-ControlHub-Signature-256"),
			Delivery:  r.Header.Get("X-ControlHub-Delivery-Id"),
			Body:      body,
		}
		mu.Lock()
		deliveries = append(deliveries, capItem)
		mu.Unlock()
		select {
		case eventCh <- capItem:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer receiver.Close()

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	webhookRepo := mysql.NewWebhookRepository(db)
	cipher, err := webhook.NewSecretCipher(authzIntegrationSecret)
	if err != nil {
		t.Fatalf("webhook.NewSecretCipher: %v", err)
	}
	dispatcher := webhook.NewDispatcher(webhookRepo, cipher, webhook.DispatcherOptions{
		AllowPrivate: true,
		Backoffs:     []time.Duration{25 * time.Millisecond},
	})
	defer dispatcher.Close()

	webhookSvc := service.NewWebhookService(webhookRepo, cipher, dispatcher, true)
	strictWebhookSvc := service.NewWebhookService(webhookRepo, cipher, dispatcher, false)
	userAdminSvc := service.NewUserAdminService(userRepo, authSvc).WithWebhookEmitter(dispatcher)

	router := api.NewRouter(api.Dependencies{
		AuthService:        authSvc,
		UserAdminService:   userAdminSvc,
		WebhookService:     webhookSvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{Clock: time.Now},
	})
	strictRouter := api.NewRouter(api.Dependencies{
		AuthService:        authSvc,
		WebhookService:     strictWebhookSvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{Clock: time.Now},
	})

	adminToken := mustLogin(t, router, "webhook-it-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "webhook-it-editor@example.com", "secret123")

	// 2. Editor gets 403.
	edRec := doBearer(t, router, http.MethodGet, "/admin/webhooks", editorToken)
	if edRec.Code != http.StatusForbidden {
		t.Fatalf("editor GET /admin/webhooks = %d, want 403", edRec.Code)
	}

	// 3. Production SSRF mode blocks private/loopback URLs with 400 webhook_url_forbidden.
	ssrfBody := fmt.Sprintf(`{"name":"SSRF Blocked","url":%q,"signingSecret":"whsec_ssrf_secret_123456","eventTypes":["user.created"]}`, receiver.URL)
	ssrfRec := doBearerBody(t, strictRouter, http.MethodPost, "/admin/webhooks", ssrfBody, adminToken)
	if ssrfRec.Code != http.StatusBadRequest || !strings.Contains(ssrfRec.Body.String(), "webhook_url_forbidden") {
		t.Fatalf("strict SSRF create = %d %s, want 400 webhook_url_forbidden", ssrfRec.Code, ssrfRec.Body.String())
	}

	// 4. Create webhook in nonproduction mode; verify secret is encrypted at rest and never exposed in response or audit.
	const signingSecret = "whsec_integration_hmac_secret_987654"
	createBody := fmt.Sprintf(
		`{"name":"Governance Ops Receiver","url":%q,"signingSecret":%q,"eventTypes":["user.created","user.sessions_revoked"]}`,
		receiver.URL, signingSecret,
	)
	createRec := doBearerBody(t, router, http.MethodPost, "/admin/webhooks", createBody, adminToken)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/webhooks = %d %s, want 201", createRec.Code, createRec.Body.String())
	}
	if strings.Contains(createRec.Body.String(), signingSecret) {
		t.Fatal("POST /admin/webhooks response must never expose signingSecret")
	}
	var created model.GovernanceWebhook
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created webhook: %v", err)
	}
	if !created.HasSigningSecret || !created.IsActive {
		t.Fatalf("unexpected created webhook: %+v", created)
	}

	var storedCiphertext string
	if err := db.QueryRow(`select signing_secret_ciphertext from governance_webhooks where id = ?`, created.ID).Scan(&storedCiphertext); err != nil {
		t.Fatalf("query stored ciphertext: %v", err)
	}
	if storedCiphertext == "" || strings.Contains(storedCiphertext, signingSecret) || !strings.HasPrefix(storedCiphertext, "wh1.") {
		t.Fatalf("stored ciphertext must be encrypted wh1 envelope, got %q", storedCiphertext)
	}

	// 5. Synchronous test ping succeeds and verifies HMAC-SHA256 signature.
	pingRec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/test", created.ID), adminToken)
	if pingRec.Code != http.StatusOK {
		t.Fatalf("POST /admin/webhooks/%d/test = %d %s, want 200", created.ID, pingRec.Code, pingRec.Body.String())
	}
	var pingRes model.GovernanceWebhookTestResult
	if err := json.Unmarshal(pingRec.Body.Bytes(), &pingRes); err != nil {
		t.Fatalf("decode ping result: %v", err)
	}
	if !pingRes.Delivered || pingRes.HTTPStatus == nil || *pingRes.HTTPStatus != http.StatusAccepted {
		t.Fatalf("unexpected ping result: %+v", pingRes)
	}
	select {
	case got := <-eventCh:
		wantSig := webhook.SignPayload(signingSecret, got.Timestamp, got.Body)
		if got.Event != model.WebhookEventTestPing || got.Signature != wantSig {
			t.Fatalf("ping delivery mismatch: event=%q sig=%q want=%q", got.Event, got.Signature, wantSig)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for webhook.test delivery")
	}

	// 6. Creating a managed user asynchronously triggers a signed user.created webhook delivery!
	newUserEmail := "webhook-triggered-user@example.com"
	userCreateRec := doBearerBody(t, router, http.MethodPost, "/admin/users",
		fmt.Sprintf(`{"email":%q,"displayName":"Webhook Triggered","role":"editor","password":"strong-password-123"}`, newUserEmail),
		adminToken,
	)
	if userCreateRec.Code != http.StatusCreated {
		t.Fatalf("POST /admin/users = %d %s, want 201", userCreateRec.Code, userCreateRec.Body.String())
	}
	var createdUser model.ManagedUser
	_ = json.Unmarshal(userCreateRec.Body.Bytes(), &createdUser)
	t.Cleanup(func() {
		if createdUser.ID != 0 {
			deleteAuthzTestUser(t, db, createdUser.ID)
		}
	})

	select {
	case got := <-eventCh:
		wantSig := webhook.SignPayload(signingSecret, got.Timestamp, got.Body)
		if got.Event != model.WebhookEventUserCreated || got.Signature != wantSig {
			t.Fatalf("user.created delivery mismatch: event=%q sig=%q want=%q", got.Event, got.Signature, wantSig)
		}
		if strings.Contains(string(got.Body), "strong-password-123") {
			t.Fatal("webhook payload must never leak passwords")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for async user.created webhook delivery")
	}

	// 7. Update & Delete webhook cleanly, and verify audit_events captured created/updated/deleted with zero secret leaks.
	patchRec := doBearerBody(t, router, http.MethodPatch, fmt.Sprintf("/admin/webhooks/%d", created.ID), `{"name":"Renamed Ops Hook","isActive":false}`, adminToken)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH /admin/webhooks/%d = %d %s", created.ID, patchRec.Code, patchRec.Body.String())
	}
	delRec := doBearer(t, router, http.MethodDelete, fmt.Sprintf("/admin/webhooks/%d", created.ID), adminToken)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /admin/webhooks/%d = %d %s", created.ID, delRec.Code, delRec.Body.String())
	}

	var auditCount int
	var secretLeaks int
	if err := db.QueryRow(
		`select count(*) from audit_events where actor_user_id = ? and event_type in ('webhook.created', 'webhook.updated', 'webhook.deleted')`,
		adminID,
	).Scan(&auditCount); err != nil || auditCount < 3 {
		t.Fatalf("expected >=3 webhook audit rows, got count=%d err=%v", auditCount, err)
	}
	if err := db.QueryRow(
		`select count(*) from audit_events where changes like ?`,
		"%"+signingSecret+"%",
	).Scan(&secretLeaks); err != nil || secretLeaks != 0 {
		t.Fatalf("signingSecret leaked into audit_events! count=%d err=%v", secretLeaks, err)
	}

	var remaining sql.NullInt64
	_ = db.QueryRow(`select count(*) from governance_webhooks where id = ?`, created.ID).Scan(&remaining)
	if remaining.Int64 != 0 {
		t.Fatalf("webhook %d still exists after delete", created.ID)
	}
}

func TestGovernanceWebhooks_RealMySQL_FormatsDeliveryHistoryAndReplay(t *testing.T) {
	db := setupTestDB(t)
	assertSchemaChainBaseline(t, db)

	adminID := insertAuthzTestUser(t, db, "webhook-replay-admin@example.com", "admin")
	t.Cleanup(func() {
		_, _ = db.Exec(`delete from governance_webhook_deliveries where webhook_id in (select id from governance_webhooks where created_by_user_id = ?)`, adminID)
		_, _ = db.Exec(`delete from governance_webhooks where created_by_user_id = ?`, adminID)
		_, _ = db.Exec(`delete from audit_events where actor_user_id = ? and event_type like 'webhook.%'`, adminID)
		deleteAuthzTestUser(t, db, adminID)
	})

	type captured struct {
		Event       string
		Timestamp   string
		Signature   string
		DeliveryID  string
		DeliveryHdr string
		Body        []byte
	}
	eventCh := make(chan captured, 16)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		eventCh <- captured{
			Event:       r.Header.Get("X-ControlHub-Event"),
			Timestamp:   r.Header.Get("X-ControlHub-Timestamp"),
			Signature:   r.Header.Get("X-ControlHub-Signature-256"),
			DeliveryID:  r.Header.Get("X-ControlHub-Delivery-Id"),
			DeliveryHdr: r.Header.Get("X-ControlHub-Delivery"),
			Body:        body,
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer receiver.Close()

	userRepo := mysql.NewUserRepository(db)
	authSvc := service.NewAuthService(userRepo, authzIntegrationSecret)
	webhookRepo := mysql.NewWebhookRepository(db)
	cipher, err := webhook.NewSecretCipher(authzIntegrationSecret)
	if err != nil {
		t.Fatalf("webhook.NewSecretCipher: %v", err)
	}
	dispatcher := webhook.NewDispatcher(webhookRepo, cipher, webhook.DispatcherOptions{
		AllowPrivate: true,
		Backoffs:     []time.Duration{20 * time.Millisecond},
	})
	defer dispatcher.Close()

	webhookSvc := service.NewWebhookService(webhookRepo, cipher, dispatcher, true)
	router := api.NewRouter(api.Dependencies{
		AuthService:        authSvc,
		WebhookService:     webhookSvc,
		QueryExecutionAuth: api.QueryExecutionAuthConfig{Clock: time.Now},
	})
	adminToken := mustLogin(t, router, "webhook-replay-admin@example.com", "secret123")

	// 1. Verify GET /admin/webhooks lists supportedPayloadFormats.
	listRec := doBearer(t, router, http.MethodGet, "/admin/webhooks", adminToken)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"supportedPayloadFormats":["controlhub","slack","feishu","dingtalk","wecom"]`) {
		t.Fatalf("GET /admin/webhooks = %d %s", listRec.Code, listRec.Body.String())
	}

	// 2. Test Slack, Feishu, and DingTalk formatted test pings + persisted deliveries.
	const signingSecret = "whsec_formats_replay_secret_12345"
	var slackHookID uint64
	var feishuHookID uint64
	for _, tc := range []struct {
		format string
		check  func(t *testing.T, body []byte)
	}{
		{
			format: model.WebhookPayloadFormatSlack,
			check: func(t *testing.T, body []byte) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil || m["text"] == nil || m["blocks"] == nil {
					t.Fatalf("invalid slack body: %s", string(body))
				}
			},
		},
		{
			format: model.WebhookPayloadFormatFeishu,
			check: func(t *testing.T, body []byte) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil || m["msg_type"] != "interactive" || m["card"] == nil {
					t.Fatalf("invalid feishu body: %s", string(body))
				}
			},
		},
		{
			format: model.WebhookPayloadFormatDingTalk,
			check: func(t *testing.T, body []byte) {
				var m map[string]any
				if err := json.Unmarshal(body, &m); err != nil || m["msgtype"] != "markdown" || m["markdown"] == nil {
					t.Fatalf("invalid dingtalk body: %s", string(body))
				}
			},
		},
	} {
		createBody := fmt.Sprintf(
			`{"name":"Hook %s","url":%q,"signingSecret":%q,"eventTypes":["user.created"],"payloadFormat":%q}`,
			tc.format, receiver.URL, signingSecret, tc.format,
		)
		cRec := doBearerBody(t, router, http.MethodPost, "/admin/webhooks", createBody, adminToken)
		if cRec.Code != http.StatusCreated {
			t.Fatalf("create %s webhook = %d %s", tc.format, cRec.Code, cRec.Body.String())
		}
		var hook model.GovernanceWebhook
		if err := json.Unmarshal(cRec.Body.Bytes(), &hook); err != nil {
			t.Fatalf("decode %s webhook: %v", tc.format, err)
		}
		if hook.PayloadFormat != tc.format {
			t.Fatalf("payloadFormat = %q, want %q", hook.PayloadFormat, tc.format)
		}
		if tc.format == model.WebhookPayloadFormatSlack {
			slackHookID = hook.ID
		}
		if tc.format == model.WebhookPayloadFormatFeishu {
			feishuHookID = hook.ID
		}

		pRec := doBearer(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/test", hook.ID), adminToken)
		if pRec.Code != http.StatusOK {
			t.Fatalf("test %s webhook = %d %s", tc.format, pRec.Code, pRec.Body.String())
		}
		select {
		case got := <-eventCh:
			tc.check(t, got.Body)
			if wantSig := webhook.SignPayload(signingSecret, got.Timestamp, got.Body); got.Signature != wantSig {
				t.Fatalf("%s signature = %q, want %q", tc.format, got.Signature, wantSig)
			}
			if got.DeliveryID == "" || got.DeliveryHdr != got.DeliveryID {
				t.Fatalf("%s delivery headers mismatch: id=%q hdr=%q", tc.format, got.DeliveryID, got.DeliveryHdr)
			}
			if strings.Contains(string(got.Body), signingSecret) {
				t.Fatalf("%s payload leaked signing secret", tc.format)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s test ping", tc.format)
		}
	}

	// 3. List persisted deliveries for the Slack webhook and verify zero secret leaks.
	dListRec := doBearer(t, router, http.MethodGet, fmt.Sprintf("/admin/webhooks/%d/deliveries?limit=10", slackHookID), adminToken)
	if dListRec.Code != http.StatusOK || dListRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET deliveries = %d cc=%q body=%s", dListRec.Code, dListRec.Header().Get("Cache-Control"), dListRec.Body.String())
	}
	if strings.Contains(dListRec.Body.String(), signingSecret) {
		t.Fatal("deliveries response leaked signing secret")
	}
	var delivResp model.GovernanceWebhookDeliveryListResponse
	if err := json.Unmarshal(dListRec.Body.Bytes(), &delivResp); err != nil {
		t.Fatalf("decode deliveries: %v", err)
	}
	if len(delivResp.Items) != 1 || delivResp.Items[0].PayloadFormat != model.WebhookPayloadFormatSlack || delivResp.Items[0].Status != "succeeded" {
		t.Fatalf("unexpected deliveries: %+v", delivResp.Items)
	}
	orig := delivResp.Items[0]

	// 4. Cross-webhook replay attempt returns 404 webhook_delivery_not_found.
	crossRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/deliveries/%d/replay", feishuHookID, orig.ID), `{}`, adminToken)
	if crossRec.Code != http.StatusNotFound || !strings.Contains(crossRec.Body.String(), `"webhook_delivery_not_found"`) {
		t.Fatalf("cross-webhook replay = %d %s, want 404 webhook_delivery_not_found", crossRec.Code, crossRec.Body.String())
	}

	// 5. Replay original Slack delivery -> fresh delivery UUID, fresh valid HMAC, replayedFromId set, audit recorded.
	replayRec := doBearerBody(t, router, http.MethodPost, fmt.Sprintf("/admin/webhooks/%d/deliveries/%d/replay", slackHookID, orig.ID), `{}`, adminToken)
	if replayRec.Code != http.StatusOK || replayRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST replay = %d cc=%q body=%s", replayRec.Code, replayRec.Header().Get("Cache-Control"), replayRec.Body.String())
	}
	var replayed model.GovernanceWebhookDelivery
	if err := json.Unmarshal(replayRec.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("decode replayed delivery: %v", err)
	}
	if replayed.ID == orig.ID || replayed.DeliveryUUID == orig.DeliveryUUID ||
		replayed.ReplayedFromID == nil || *replayed.ReplayedFromID != orig.ID ||
		replayed.Status != "succeeded" || replayed.PayloadJSON != orig.PayloadJSON {
		t.Fatalf("unexpected replayed delivery: %+v (orig=%+v)", replayed, orig)
	}

	select {
	case got := <-eventCh:
		if got.DeliveryID != replayed.DeliveryUUID {
			t.Fatalf("replay header deliveryId = %q, want %q", got.DeliveryID, replayed.DeliveryUUID)
		}
		if wantSig := webhook.SignPayload(signingSecret, got.Timestamp, got.Body); got.Signature != wantSig {
			t.Fatalf("replay HMAC mismatch: got=%q want=%q", got.Signature, wantSig)
		}
		if string(got.Body) != orig.PayloadJSON {
			t.Fatalf("replayed body mismatch: got=%s want=%s", string(got.Body), orig.PayloadJSON)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replayed delivery HTTP request")
	}

	var replayAuditCount int
	if err := db.QueryRow(
		`select count(*) from audit_events where actor_user_id = ? and event_type = 'webhook.delivery_replayed'`,
		adminID,
	).Scan(&replayAuditCount); err != nil || replayAuditCount != 1 {
		t.Fatalf("expected 1 webhook.delivery_replayed audit event, got %d err=%v", replayAuditCount, err)
	}
}

func doBearerBody(t *testing.T, router http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}
