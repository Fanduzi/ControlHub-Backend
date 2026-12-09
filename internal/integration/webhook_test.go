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

	// 1. Verify migration down and re-up cleanly on real MySQL.
	goose.SetBaseFS(migrations.FS)
	defer goose.SetBaseFS(nil)
	if err := goose.SetDialect("mysql"); err != nil {
		t.Fatalf("goose.SetDialect: %v", err)
	}
	if err := goose.Down(db, "."); err != nil {
		t.Fatalf("goose down 00046: %v", err)
	}
	if err := goose.Up(db, "."); err != nil {
		t.Fatalf("goose up 00046: %v", err)
	}

	adminID := insertAuthzTestUser(t, db, "webhook-it-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "webhook-it-editor@example.com", "editor")
	t.Cleanup(func() {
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

func doBearerBody(t *testing.T, router http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}
