package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
	"github.com/fan/controlhub/internal/testsupport/memoryuser"
)

type captureWave2AuthAuditEmitter struct {
	events []string
}

func (c *captureWave2AuthAuditEmitter) EmitAuthAudit(eventType, result string, _ *uint64, _ *uint64) error {
	c.events = append(c.events, eventType+":"+result)
	return nil
}

func TestRouter_OpsQueryEvidenceMetricsOmittedWhenServiceNil(t *testing.T) {
	t.Parallel()

	s := NewTestServer()
	s.deps.QueryExecutionService = nil
	router := NewRouter(s.deps)

	adminToken := signTestBearerToken("test-secret", 1, 1, time.Now())
	req := httptest.NewRequest(http.MethodGet, "/ops/query-evidence-metrics", nil)
	req.Header.Set("Authorization", "Bearer "+adminToken)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when QueryExecutionService is nil", rec.Code)
	}
}

func TestRouter_DisclosurePoliciesEmitAuthzDeniedAuditViaMiddleware(t *testing.T) {
	t.Parallel()

	emitter := &captureWave2AuthAuditEmitter{}
	store := memoryuser.New(model.UserCredential{
		ID:                   2,
		Email:                "viewer@example.com",
		RoleName:             "viewer",
		IsActive:             true,
		AuthorizationVersion: 1,
	})
	s := NewTestServer()
	s.deps.AuthService = service.NewAuthService(store, "test-secret")
	s.deps.AuthAuditEmitter = emitter
	s.deps.QueryDisclosureService = &fakeQueryDisclosure{}
	s.deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: time.Now}
	router := NewRouter(s.deps)

	viewerToken := signTestBearerToken("test-secret", 2, 1, time.Now())
	req := httptest.NewRequest(http.MethodGet, "/query-disclosure-policies?targetResourceId=1", nil)
	req.Header.Set("Authorization", "Bearer "+viewerToken)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer GET /query-disclosure-policies status = %d, want 403", rec.Code)
	}
	found := false
	for _, ev := range emitter.events {
		if strings.Contains(ev, "denied") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected authz denied audit event from middleware, got %v", emitter.events)
	}
}

func TestArchiveResource_SetsArchivedByFromActor(t *testing.T) {
	t.Parallel()

	s := NewTestServer()
	req := httptest.NewRequest(http.MethodPost, "/resources/1/archive", strings.NewReader(`{"reason":"retired"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("archive status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var resp model.Resource
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.ArchivedBy == nil || *resp.ArchivedBy != 1 {
		t.Fatalf("archivedBy = %v, want 1", resp.ArchivedBy)
	}
}
