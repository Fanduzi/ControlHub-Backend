package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type stubWebhookBoundaryAPI struct {
	lastTestEventType string
}

func (*stubWebhookBoundaryAPI) List(context.Context) ([]model.GovernanceWebhook, error) {
	return []model.GovernanceWebhook{}, nil
}

func (*stubWebhookBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error) {
	now := time.Now().UTC()
	pf := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil && *input.PayloadFormat != "" {
		pf = *input.PayloadFormat
	}
	return model.GovernanceWebhook{
		ID:               1,
		Name:             input.Name,
		URL:              input.URL,
		HasSigningSecret: true,
		EventTypes:       input.EventTypes,
		PayloadFormat:    pf,
		IsActive:         true,
		CreatedByUserID:  actor.ID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

func (*stubWebhookBoundaryAPI) Update(_ context.Context, _ service.AuthenticatedUser, id uint64, input model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	now := time.Now().UTC()
	name := "Boundary Hook"
	if input.Name != nil {
		name = *input.Name
	}
	pf := model.WebhookPayloadFormatControlHub
	if input.PayloadFormat != nil && *input.PayloadFormat != "" {
		pf = *input.PayloadFormat
	}
	return model.GovernanceWebhook{
		ID:               id,
		Name:             name,
		URL:              "https://hooks.example.com/controlhub",
		HasSigningSecret: true,
		EventTypes:       []string{model.WebhookEventQueryKilled},
		PayloadFormat:    pf,
		IsActive:         true,
		CreatedByUserID:  1,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

func (*stubWebhookBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*stubWebhookBoundaryAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{
		PrimaryKeyID:   "k2",
		TotalCount:     2,
		RewrappedCount: 1,
		SkippedCount:   1,
	}, nil
}

func (s *stubWebhookBoundaryAPI) TestPing(_ context.Context, _ service.AuthenticatedUser, _ uint64, eventType string) (model.GovernanceWebhookTestResult, error) {
	s.lastTestEventType = eventType
	code := http.StatusOK
	return model.GovernanceWebhookTestResult{
		Delivered:  true,
		HTTPStatus: &code,
		LatencyMs:  12,
		DeliveryID: "whd_boundary",
	}, nil
}

func (*stubWebhookBoundaryAPI) ListDeliveries(context.Context, uint64, int) ([]model.GovernanceWebhookDelivery, error) {
	return []model.GovernanceWebhookDelivery{}, nil
}

func (*stubWebhookBoundaryAPI) ReplayDelivery(_ context.Context, _ service.AuthenticatedUser, webhookID, deliveryID uint64) (model.GovernanceWebhookDelivery, error) {
	now := time.Now().UTC()
	code := http.StatusOK
	replayedFrom := deliveryID
	return model.GovernanceWebhookDelivery{
		ID:             deliveryID + 1,
		WebhookID:      webhookID,
		DeliveryUUID:   "whd_boundary_replay",
		EventType:      model.WebhookEventQueryKilled,
		PayloadFormat:  model.WebhookPayloadFormatControlHub,
		Status:         "succeeded",
		HTTPStatus:     &code,
		Attempts:       1,
		ErrorSummary:   "",
		PayloadJSON:    `{"eventType":"query_execution.killed"}`,
		ReplayedFromID: &replayedFrom,
		CreatedAt:      now,
		CompletedAt:    now,
	}, nil
}

type failingWebhookAPI struct {
	err error
}

func (f *failingWebhookAPI) List(context.Context) ([]model.GovernanceWebhook, error) {
	return nil, f.err
}
func (f *failingWebhookAPI) Create(context.Context, service.AuthenticatedUser, model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error) {
	return model.GovernanceWebhook{}, f.err
}
func (f *failingWebhookAPI) Update(context.Context, service.AuthenticatedUser, uint64, model.GovernanceWebhookUpdateInput) (model.GovernanceWebhook, error) {
	return model.GovernanceWebhook{}, f.err
}
func (f *failingWebhookAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return f.err
}
func (f *failingWebhookAPI) RewrapAll(context.Context, service.AuthenticatedUser) (model.QueryCredentialSecretRewrapResult, error) {
	return model.QueryCredentialSecretRewrapResult{}, f.err
}
func (f *failingWebhookAPI) TestPing(context.Context, service.AuthenticatedUser, uint64, string) (model.GovernanceWebhookTestResult, error) {
	return model.GovernanceWebhookTestResult{}, f.err
}
func (f *failingWebhookAPI) ListDeliveries(context.Context, uint64, int) ([]model.GovernanceWebhookDelivery, error) {
	return nil, f.err
}
func (f *failingWebhookAPI) ReplayDelivery(context.Context, service.AuthenticatedUser, uint64, uint64) (model.GovernanceWebhookDelivery, error) {
	return model.GovernanceWebhookDelivery{}, f.err
}

func TestWebhookHandlers_StrictJSONErrorsAndHeaders(t *testing.T) {
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	adminToken := mintToken(t, "test-secret", 1, "admin", now)

	makeRouter := func(svc webhookAPI) http.Handler {
		server := NewTestServer()
		deps := server.deps
		deps.AuthService = newMiddlewareAuthService("test-secret")
		deps.WebhookService = svc
		deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		return NewRouter(deps)
	}

	// List includes supportedEvents and no-store header.
	stub := &stubWebhookBoundaryAPI{}
	r := makeRouter(stub)
	req := httptest.NewRequest(http.MethodGet, "/admin/webhooks", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/webhooks = %d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	var listResp struct {
		Items                   []model.GovernanceWebhook `json:"items"`
		SupportedEvents         []string                  `json:"supportedEvents"`
		SupportedPayloadFormats []string                  `json:"supportedPayloadFormats"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.SupportedEvents) < 11 || len(listResp.SupportedPayloadFormats) != 5 {
		t.Fatalf("supportedEvents=%v supportedPayloadFormats=%v", listResp.SupportedEvents, listResp.SupportedPayloadFormats)
	}

	// Unknown JSON key rejected with 400 validation_failed.
	badReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks", bytes.NewBufferString(`{"name":"a","unknownKey":1}`))
	badReq.Header.Set("Authorization", "Bearer "+adminToken)
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("unknown field = %d %s", badRec.Code, badRec.Body.String())
	}

	// SSRF error maps to 400 webhook_url_forbidden.
	ssrfRouter := makeRouter(&failingWebhookAPI{err: service.ErrWebhookURLForbidden})
	ssrfReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks", bytes.NewBufferString(`{"name":"x","url":"https://127.0.0.1","signingSecret":"whsec_0123456789abcdef","eventTypes":["user.created"]}`))
	ssrfReq.Header.Set("Authorization", "Bearer "+adminToken)
	ssrfRec := httptest.NewRecorder()
	ssrfRouter.ServeHTTP(ssrfRec, ssrfReq)
	if ssrfRec.Code != http.StatusBadRequest || !strings.Contains(ssrfRec.Body.String(), `"webhook_url_forbidden"`) {
		t.Fatalf("SSRF error = %d %s", ssrfRec.Code, ssrfRec.Body.String())
	}

	// Missing webhook maps to 404 webhook_not_found.
	nfRouter := makeRouter(&failingWebhookAPI{err: service.ErrWebhookNotFound})
	nfReq := httptest.NewRequest(http.MethodDelete, "/admin/webhooks/999", nil)
	nfReq.Header.Set("Authorization", "Bearer "+adminToken)
	nfRec := httptest.NewRecorder()
	nfRouter.ServeHTTP(nfRec, nfReq)
	if nfRec.Code != http.StatusNotFound || !strings.Contains(nfRec.Body.String(), `"webhook_not_found"`) {
		t.Fatalf("not found = %d %s", nfRec.Code, nfRec.Body.String())
	}

	// Deliveries listing validates limit bounds and returns no-store.
	delivReq := httptest.NewRequest(http.MethodGet, "/admin/webhooks/1/deliveries?limit=25", nil)
	delivReq.Header.Set("Authorization", "Bearer "+adminToken)
	delivRec := httptest.NewRecorder()
	r.ServeHTTP(delivRec, delivReq)
	if delivRec.Code != http.StatusOK || delivRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET deliveries = %d cc=%q body=%s", delivRec.Code, delivRec.Header().Get("Cache-Control"), delivRec.Body.String())
	}

	badLimitReq := httptest.NewRequest(http.MethodGet, "/admin/webhooks/1/deliveries?limit=500", nil)
	badLimitReq.Header.Set("Authorization", "Bearer "+adminToken)
	badLimitRec := httptest.NewRecorder()
	r.ServeHTTP(badLimitRec, badLimitReq)
	if badLimitRec.Code != http.StatusBadRequest || !strings.Contains(badLimitRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("bad limit = %d %s", badLimitRec.Code, badLimitRec.Body.String())
	}

	// Replay accepts empty or {} body and rejects unexpected fields.
	replayReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/deliveries/10/replay", bytes.NewBufferString(`{}`))
	replayReq.Header.Set("Authorization", "Bearer "+adminToken)
	replayRec := httptest.NewRecorder()
	r.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusOK || replayRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(replayRec.Body.String(), `"replayedFromId":10`) {
		t.Fatalf("POST replay = %d cc=%q body=%s", replayRec.Code, replayRec.Header().Get("Cache-Control"), replayRec.Body.String())
	}

	badReplayReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/deliveries/10/replay", bytes.NewBufferString(`{"extra":true}`))
	badReplayReq.Header.Set("Authorization", "Bearer "+adminToken)
	badReplayRec := httptest.NewRecorder()
	r.ServeHTTP(badReplayRec, badReplayReq)
	if badReplayRec.Code != http.StatusBadRequest || !strings.Contains(badReplayRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("bad replay body = %d %s", badReplayRec.Code, badReplayRec.Body.String())
	}

	// Missing delivery maps to 404 webhook_delivery_not_found.
	nfDelivRouter := makeRouter(&failingWebhookAPI{err: service.ErrWebhookDeliveryNotFound})
	nfDelivReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/deliveries/999/replay", nil)
	nfDelivReq.Header.Set("Authorization", "Bearer "+adminToken)
	nfDelivRec := httptest.NewRecorder()
	nfDelivRouter.ServeHTTP(nfDelivRec, nfDelivReq)
	if nfDelivRec.Code != http.StatusNotFound || !strings.Contains(nfDelivRec.Body.String(), `"webhook_delivery_not_found"`) {
		t.Fatalf("missing delivery = %d %s", nfDelivRec.Code, nfDelivRec.Body.String())
	}

	// Test webhook accepts empty body (default webhook.test) as well as optional eventType previews,
	// while rejecting unknown keys or null eventType.
	emptyTestReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/test", nil)
	emptyTestReq.Header.Set("Authorization", "Bearer "+adminToken)
	emptyTestRec := httptest.NewRecorder()
	r.ServeHTTP(emptyTestRec, emptyTestReq)
	if emptyTestRec.Code != http.StatusOK || stub.lastTestEventType != "" {
		t.Fatalf("empty POST /admin/webhooks/1/test = %d eventType=%q body=%s", emptyTestRec.Code, stub.lastTestEventType, emptyTestRec.Body.String())
	}

	for _, evType := range []string{model.WebhookEventDataExportSubmitted, model.WebhookEventDBHealthDigest, model.WebhookEventTestPing} {
		evReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/test", bytes.NewBufferString(`{"eventType":"`+evType+`"}`))
		evReq.Header.Set("Authorization", "Bearer "+adminToken)
		evRec := httptest.NewRecorder()
		r.ServeHTTP(evRec, evReq)
		if evRec.Code != http.StatusOK || stub.lastTestEventType != evType {
			t.Fatalf("POST /admin/webhooks/1/test (%s) = %d got=%q body=%s", evType, evRec.Code, stub.lastTestEventType, evRec.Body.String())
		}
	}

	badTestReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/1/test", bytes.NewBufferString(`{"eventType":null}`))
	badTestReq.Header.Set("Authorization", "Bearer "+adminToken)
	badTestRec := httptest.NewRecorder()
	r.ServeHTTP(badTestRec, badTestReq)
	if badTestRec.Code != http.StatusBadRequest || !strings.Contains(badTestRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("null eventType = %d %s", badTestRec.Code, badTestRec.Body.String())
	}

	// Rewrap accepts empty or {} body with Cache-Control: no-store and rejects unknown fields.
	rewrapReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/rewrap", bytes.NewBufferString(`{}`))
	rewrapReq.Header.Set("Authorization", "Bearer "+adminToken)
	rewrapRec := httptest.NewRecorder()
	r.ServeHTTP(rewrapRec, rewrapReq)
	if rewrapRec.Code != http.StatusOK || rewrapRec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rewrapRec.Body.String(), `"primaryKeyId":"k2"`) {
		t.Fatalf("POST /admin/webhooks/rewrap = %d cc=%q body=%s", rewrapRec.Code, rewrapRec.Header().Get("Cache-Control"), rewrapRec.Body.String())
	}

	badRewrapReq := httptest.NewRequest(http.MethodPost, "/admin/webhooks/rewrap", bytes.NewBufferString(`{"unexpected":1}`))
	badRewrapReq.Header.Set("Authorization", "Bearer "+adminToken)
	badRewrapRec := httptest.NewRecorder()
	r.ServeHTTP(badRewrapRec, badRewrapReq)
	if badRewrapRec.Code != http.StatusBadRequest || !strings.Contains(badRewrapRec.Body.String(), `"validation_failed"`) {
		t.Fatalf("bad rewrap body = %d %s", badRewrapRec.Code, badRewrapRec.Body.String())
	}
}
