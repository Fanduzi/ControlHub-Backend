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

type stubWebhookBoundaryAPI struct{}

func (*stubWebhookBoundaryAPI) List(context.Context) ([]model.GovernanceWebhook, error) {
	return []model.GovernanceWebhook{}, nil
}

func (*stubWebhookBoundaryAPI) Create(_ context.Context, actor service.AuthenticatedUser, input model.GovernanceWebhookCreateInput) (model.GovernanceWebhook, error) {
	now := time.Now().UTC()
	return model.GovernanceWebhook{
		ID:               1,
		Name:             input.Name,
		URL:              input.URL,
		HasSigningSecret: true,
		EventTypes:       input.EventTypes,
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
	return model.GovernanceWebhook{
		ID:               id,
		Name:             name,
		URL:              "https://hooks.example.com/controlhub",
		HasSigningSecret: true,
		EventTypes:       []string{model.WebhookEventQueryKilled},
		IsActive:         true,
		CreatedByUserID:  1,
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

func (*stubWebhookBoundaryAPI) Delete(context.Context, service.AuthenticatedUser, uint64) error {
	return nil
}

func (*stubWebhookBoundaryAPI) TestPing(context.Context, service.AuthenticatedUser, uint64) (model.GovernanceWebhookTestResult, error) {
	code := http.StatusOK
	return model.GovernanceWebhookTestResult{
		Delivered:  true,
		HTTPStatus: &code,
		LatencyMs:  12,
		DeliveryID: "whd_boundary",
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
func (f *failingWebhookAPI) TestPing(context.Context, service.AuthenticatedUser, uint64) (model.GovernanceWebhookTestResult, error) {
	return model.GovernanceWebhookTestResult{}, f.err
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
	r := makeRouter(&stubWebhookBoundaryAPI{})
	req := httptest.NewRequest(http.MethodGet, "/admin/webhooks", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET /admin/webhooks = %d cc=%q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	var listResp struct {
		Items           []model.GovernanceWebhook `json:"items"`
		SupportedEvents []string                  `json:"supportedEvents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.SupportedEvents) < 8 {
		t.Fatalf("supportedEvents = %v", listResp.SupportedEvents)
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
}
