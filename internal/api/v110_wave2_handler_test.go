package api

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

type spyGitOpsWebhookAPI struct {
	stubGitOpsSQLBoundaryAPI
	gotKey     string
	gotHeaders service.GitOpsSQLWebhookHeaders
	gotErr     error
}

func (s *spyGitOpsWebhookAPI) ProcessWebhook(_ context.Context, _, key string, headers service.GitOpsSQLWebhookHeaders, _ []byte) (model.GitOpsSQLWebhookReceiptResponse, error) {
	s.gotKey = key
	s.gotHeaders = headers
	if s.gotErr != nil {
		return model.GitOpsSQLWebhookReceiptResponse{}, s.gotErr
	}
	return model.GitOpsSQLWebhookReceiptResponse{
		RevisionID: 1, RevisionKey: "GSR-000001", SQLSHA256: strings.Repeat("a", 64),
		StatusWritebackState: model.GitOpsStatusWritebackSkipped, ConsolePath: "/settings/gitops-sql?revisionId=1",
	}, nil
}

type errSQLRolloutAPI struct {
	stubSQLRolloutBoundaryAPI
	execErr error
}

func (e *errSQLRolloutAPI) ExecuteStage(context.Context, service.AuthenticatedUser, uint64, uint32, model.SQLRolloutStageExecuteRequest) (model.SQLRolloutStageExecuteResponse, error) {
	return model.SQLRolloutStageExecuteResponse{}, e.execErr
}

type errStandaloneSQLExecAPI struct {
	stubSQLExecBoundaryAPI
	admitErr error
}

func (e *errStandaloneSQLExecAPI) AdmitExecution(context.Context, service.AuthenticatedUser, uint64, model.ChangeSQLExecutionAdmitRequest) (model.ChangeSQLExecution, error) {
	return model.ChangeSQLExecution{}, e.admitErr
}

func TestGitOpsWebhookHandlerHardeningAndErrorMapping(t *testing.T) {
	spy := &spyGitOpsWebhookAPI{}
	server := NewTestServer()
	server.deps.GitOpsSQLService = spy
	router := NewRouter(server.deps)

	// 1. Compressed Content-Encoding must be rejected with 415.
	reqGzip := httptest.NewRequest(http.MethodPost, "/api/v1/gitops-sql-webhooks/chgo_k1", strings.NewReader(`{}`))
	reqGzip.Header.Set("Content-Encoding", "gzip")
	recGzip := httptest.NewRecorder()
	router.ServeHTTP(recGzip, reqGzip)
	if recGzip.Code != http.StatusUnsupportedMediaType || !strings.Contains(recGzip.Body.String(), `"error":"unsupported_media_type"`) {
		t.Fatalf("gzip status=%d body=%s, want 415", recGzip.Code, recGzip.Body.String())
	}

	// 2. Body > 256 KiB must be rejected with 413.
	oversize := bytes.Repeat([]byte("a"), model.MaxGitOpsSQLWebhookBodyBytes+64)
	reqBig := httptest.NewRequest(http.MethodPost, "/api/v1/gitops-sql-webhooks/chgo_k1", bytes.NewReader(oversize))
	recBig := httptest.NewRecorder()
	router.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recBig.Body.String(), `"error":"payload_too_large"`) {
		t.Fatalf("oversize status=%d body=%s, want 413", recBig.Code, recBig.Body.String())
	}

	// 3. Headers forwarded accurately + Cache-Control: no-store.
	reqOK := httptest.NewRequest(http.MethodPost, "/api/v1/gitops-sql-webhooks/chgo_k1", strings.NewReader(`{}`))
	reqOK.Header.Set("X-GitOps-Delivery", "del-abc")
	reqOK.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	reqOK.Header.Set("Authorization", "Bearer tok123")
	recOK := httptest.NewRecorder()
	router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK || recOK.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("ok status=%d cc=%q body=%s", recOK.Code, recOK.Header().Get("Cache-Control"), recOK.Body.String())
	}
	if spy.gotKey != "chgo_k1" || spy.gotHeaders.DeliveryID != "del-abc" || spy.gotHeaders.GitHubSignature != "sha256=deadbeef" || spy.gotHeaders.Authorization != "Bearer tok123" {
		t.Fatalf("forwarded headers mismatch: key=%q headers=%+v", spy.gotKey, spy.gotHeaders)
	}

	// 4. Rate limit maps to 429 + Retry-After: 60; delivery conflict maps to 409.
	spy.gotErr = service.ErrGitOpsWebhookRateLimited
	recRL := httptest.NewRecorder()
	router.ServeHTTP(recRL, httptest.NewRequest(http.MethodPost, "/api/v1/gitops-sql-webhooks/chgo_k1", strings.NewReader(`{}`)))
	if recRL.Code != http.StatusTooManyRequests || recRL.Header().Get("Retry-After") != "60" || !strings.Contains(recRL.Body.String(), `"error":"gitops_webhook_rate_limited"`) {
		t.Fatalf("rate limit status=%d retry=%q body=%s", recRL.Code, recRL.Header().Get("Retry-After"), recRL.Body.String())
	}

	spy.gotErr = service.ErrGitOpsWebhookDeliveryConflict
	recConf := httptest.NewRecorder()
	router.ServeHTTP(recConf, httptest.NewRequest(http.MethodPost, "/api/v1/gitops-sql-webhooks/chgo_k1", strings.NewReader(`{}`)))
	if recConf.Code != http.StatusConflict || !strings.Contains(recConf.Body.String(), `"error":"gitops_webhook_delivery_conflict"`) {
		t.Fatalf("conflict status=%d body=%s", recConf.Code, recConf.Body.String())
	}
}

func TestRolloutStageGateBlockedErrorMapping(t *testing.T) {
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	server := NewTestServer()
	server.deps.AuthService = newMiddlewareAuthService("test-secret")
	server.deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	server.deps.SQLRolloutService = &errSQLRolloutAPI{execErr: service.ErrSQLRolloutStageGateBlocked}
	server.deps.SQLExecService = &errStandaloneSQLExecAPI{admitErr: service.ErrSQLRolloutStageGateBlocked}
	router := NewRouter(server.deps)
	token := mintToken(t, "test-secret", 7, "editor", now)

	// Invalid stageOrdinal=0 -> 400.
	reqBadStage := httptest.NewRequest(http.MethodPost, "/sql-rollouts/1/stages/0/execute", strings.NewReader(`{"expectedStagePlansDigestSha256":"`+strings.Repeat("a", 64)+`"}`))
	reqBadStage.Header.Set("Authorization", "Bearer "+token)
	reqBadStage.Header.Set("Content-Type", "application/json")
	recBadStage := httptest.NewRecorder()
	router.ServeHTTP(recBadStage, reqBadStage)
	if recBadStage.Code != http.StatusBadRequest {
		t.Fatalf("stageOrdinal=0 status=%d, want 400", recBadStage.Code)
	}

	// Stage gate blocked on rollout execute -> 409 sql_rollout_stage_gate_blocked.
	reqGate := httptest.NewRequest(http.MethodPost, "/sql-rollouts/1/stages/2/execute", strings.NewReader(`{"expectedStagePlansDigestSha256":"`+strings.Repeat("a", 64)+`"}`))
	reqGate.Header.Set("Authorization", "Bearer "+token)
	reqGate.Header.Set("Content-Type", "application/json")
	recGate := httptest.NewRecorder()
	router.ServeHTTP(recGate, reqGate)
	if recGate.Code != http.StatusConflict || !strings.Contains(recGate.Body.String(), `"error":"sql_rollout_stage_gate_blocked"`) {
		t.Fatalf("rollout gate status=%d body=%s", recGate.Code, recGate.Body.String())
	}

	// Standalone /changes/{id}/execution bypass -> also maps to 409 sql_rollout_stage_gate_blocked!
	reqBypass := httptest.NewRequest(http.MethodPost, "/changes/1/execution", strings.NewReader(`{"expectedPlanSha256":"`+strings.Repeat("a", 64)+`"}`))
	reqBypass.Header.Set("Authorization", "Bearer "+token)
	reqBypass.Header.Set("Content-Type", "application/json")
	recBypass := httptest.NewRecorder()
	router.ServeHTTP(recBypass, reqBypass)
	if recBypass.Code != http.StatusConflict || !strings.Contains(recBypass.Body.String(), `"error":"sql_rollout_stage_gate_blocked"`) {
		t.Fatalf("standalone bypass status=%d body=%s", recBypass.Code, recBypass.Body.String())
	}
}
