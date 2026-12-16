package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/pgsql"
	"github.com/fan/controlhub/internal/service"
)

func TestWriteQueryExecutionAndNavigationErrors_V1121(t *testing.T) {
	t.Run("MySQL DisclosureBlockedError emits 403 details map", func(t *testing.T) {
		blocked := service.NewDisclosureBlockedError([]service.DisclosureBlockedColumn{
			{Database: "appdb", Object: "users", Column: "phone", Reason: service.DisclosureBlockedReasonMissingPolicy},
			{Database: "appdb", Object: "users", Column: "email", Reason: service.DisclosureBlockedReasonClauseRequiresRaw},
		})
		wrapped := fmt.Errorf("%w: %w", service.ErrQueryNotAllowed, blocked)

		for _, tc := range []struct {
			name string
			fn   func(http.ResponseWriter, error)
		}{
			{"execute", writeQueryExecutionError},
			{"navigate", writeNavigationError},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				tc.fn(rec, wrapped)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403", rec.Code)
				}
				var env struct {
					Error   string            `json:"error"`
					Message string            `json:"message"`
					Details map[string]string `json:"details"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode error envelope: %v", err)
				}
				if env.Error != "query_result_disclosure_blocked" {
					t.Fatalf("error = %q, want query_result_disclosure_blocked", env.Error)
				}
				if env.Details["users.phone"] != "missing_policy" || env.Details["users.email"] != "clause_requires_raw" {
					t.Fatalf("unexpected details: %v", env.Details)
				}
				if !strings.Contains(env.Message, "users.phone") || !strings.Contains(env.Message, "users.email") {
					t.Fatalf("message %q should concisely name blocked columns", env.Message)
				}
			})
		}
	})

	t.Run("PG DisclosureBlockedError uses schema.table.column detail keys", func(t *testing.T) {
		blocked := service.NewDisclosureBlockedError([]service.DisclosureBlockedColumn{
			{Database: "discdb", Schema: "app", Object: "orders", Column: "id_card_no", Reason: service.DisclosureBlockedReasonMissingPolicy},
		})
		rec := httptest.NewRecorder()
		writeQueryExecutionError(rec, blocked)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		var env struct {
			Error   string            `json:"error"`
			Message string            `json:"message"`
			Details map[string]string `json:"details"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		if env.Details["app.orders.id_card_no"] != "missing_policy" {
			t.Fatalf("PG details = %v, want app.orders.id_card_no=missing_policy", env.Details)
		}
	})

	t.Run("pgsql.ErrEvidenceUnavailable maps to controlled 502 query_backend_error", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeQueryExecutionError(rec, fmt.Errorf("%w: missing proof", pgsql.ErrEvidenceUnavailable))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"error":"query_backend_error"`) {
			t.Fatalf("body = %s, want query_backend_error", rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "pgsql") {
			t.Fatalf("502 message leaked pgsql prefix: %s", rec.Body.String())
		}
	})

	t.Run("PG unknown column RejectError maps to 400 validation_failed", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeQueryExecutionError(rec, &pgsql.RejectError{Code: "validation_failed", Message: `unknown column "nope"`})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("body = %s, want validation_failed", rec.Body.String())
		}
	})
}

type captureScopedDBExecCredAPI struct {
	stubDBExecCredentialBoundaryAPI
	lastResourceID *uint64
	items          []model.DBExecCredentialSummary
}

func (c *captureScopedDBExecCredAPI) ListScopedCredentials(_ context.Context, _ service.AuthenticatedUser, resourceID *uint64) (model.DBExecCredentialSummaryListResponse, error) {
	c.lastResourceID = resourceID
	return model.DBExecCredentialSummaryListResponse{Items: c.items}, nil
}

func TestScopedDBExecCredentialsHandler_RBACValidationAndNonSecretPayload(t *testing.T) {
	stub := &captureScopedDBExecCredAPI{
		items: []model.DBExecCredentialSummary{
			{
				ID:                  11,
				Name:                "orders-rw",
				ResourceID:          22,
				ResourceName:        "orders-mysql",
				Engine:              model.DBExecEngineMySQL,
				AllowedDatabases:    []string{"orders"},
				AllowedModes:        []string{model.SQLExecModeDMLSingleTX, model.SQLExecModeDMLBatched},
				MaxDMLRowsPerChange: 50000,
				Enabled:             true,
			},
		},
	}
	server := NewTestServer()
	server.deps.QueryExecutionAuth.Clock = time.Now
	server.deps.DBExecCredentialService = stub
	router := NewRouter(server.deps)

	// Viewer is rejected with 403.
	viewerTok := signTestBearerToken("test-secret", 43, 1, time.Now())
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/db-execution-credentials", nil)
	req.Header.Set("Authorization", "Bearer "+viewerTok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("viewer GET /db-execution-credentials = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Editor is admitted, receives non-secret summary, and ?resourceId is parsed.
	editorTok := signTestBearerToken("test-secret", 7, 1, time.Now())
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/db-execution-credentials?resourceId=22", nil)
	req.Header.Set("Authorization", "Bearer "+editorTok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("editor GET /db-execution-credentials = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if stub.lastResourceID == nil || *stub.lastResourceID != 22 {
		t.Fatalf("resourceId = %v, want 22", stub.lastResourceID)
	}
	raw := rec.Body.String()
	for _, forbidden := range []string{"boundHost", "boundPort", "dsn", "secretRef", "keyId"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("scoped response must omit %q: %s", forbidden, raw)
		}
	}

	// Invalid resourceId rejected with 400.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/db-execution-credentials?resourceId=abc", nil)
	req.Header.Set("Authorization", "Bearer "+editorTok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid resourceId = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

func TestBulkDisclosurePolicyHandler_GlobalAdminOnlyAndValidation(t *testing.T) {
	server := NewTestServer()
	server.deps.QueryExecutionAuth.Clock = time.Now
	router := NewRouter(server.deps)

	// Editor rejected with 403.
	editorTok := signTestBearerToken("test-secret", 7, 1, time.Now())
	body := `{"targetResourceId":22,"databaseName":"orders","items":[{"objectName":"users","columnName":"email","mode":"masked_no_copy"}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/query-disclosure-policies/bulk", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+editorTok)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("editor PUT /query-disclosure-policies/bulk = %d %s, want 403", rec.Code, rec.Body.String())
	}

	// Empty items rejected with 400.
	adminTok := signTestBearerToken("test-secret", 1, 1, time.Now())
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/query-disclosure-policies/bulk", strings.NewReader(`{"targetResourceId":22,"databaseName":"orders","items":[]}`))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty items PUT /query-disclosure-policies/bulk = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Valid payload succeeds for global admin.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/query-disclosure-policies/bulk", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin PUT /query-disclosure-policies/bulk = %d %s, want 200", rec.Code, rec.Body.String())
	}
}

type captureSlowQueryTopAPI struct {
	stubDBDiagnosticsBoundaryAPI
	lastIncludeSystem bool
}

func (c *captureSlowQueryTopAPI) GetSlowQueriesTop(_ context.Context, _ service.AuthenticatedUser, resourceID uint64, sortBy, schemaFilter string, limit int, includeSystem bool) (model.DBSlowQueryTopResponse, error) {
	c.lastIncludeSystem = includeSystem
	return model.DBSlowQueryTopResponse{
		ResourceID:       resourceID,
		SortBy:           sortBy,
		SchemaFilter:     schemaFilter,
		Limit:            limit,
		CapabilityStatus: model.DBDiagCapAvailable,
		Items:            []model.DBSlowQueryTopItem{},
	}, nil
}

func TestSlowQueriesTopHandler_IncludeSystemParam(t *testing.T) {
	stub := &captureSlowQueryTopAPI{}
	server := NewTestServer()
	server.deps.QueryExecutionAuth.Clock = time.Now
	server.deps.DBDiagnosticsService = stub
	router := NewRouter(server.deps)
	tok := signTestBearerToken("test-secret", 1, 1, time.Now())

	// Default false.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/databases/22/slow-queries/top", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || stub.lastIncludeSystem {
		t.Fatalf("default includeSystem: code=%d includeSystem=%v", rec.Code, stub.lastIncludeSystem)
	}

	// Explicit true.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/databases/22/slow-queries/top?includeSystem=true", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !stub.lastIncludeSystem {
		t.Fatalf("explicit true includeSystem: code=%d includeSystem=%v", rec.Code, stub.lastIncludeSystem)
	}

	// Invalid boolean rejected with 400.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/databases/22/slow-queries/top?includeSystem=notabool", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid includeSystem = %d %s, want 400", rec.Code, rec.Body.String())
	}
}

type stubAuditEmailRepo struct {
	events []model.AuditEvent
}

func (s *stubAuditEmailRepo) ListAuditEvents(_ context.Context, _ model.AuditListQuery) ([]model.AuditEvent, int, error) {
	return s.events, len(s.events), nil
}

func (s *stubAuditEmailRepo) ListByResourceID(_ uint64) ([]model.AuditEvent, error) {
	return s.events, nil
}

func (s *stubAuditEmailRepo) ListByResourceIDContext(_ context.Context, _ uint64) ([]model.AuditEvent, error) {
	return s.events, nil
}

func TestAuditEventsActorEmailProjectedOnlyForAdminHuman(t *testing.T) {
	humanID := uint64(1)
	humanEmail := "alice.admin@example.com"
	targetID := uint64(22)
	auditRepo := &stubAuditEmailRepo{
		events: []model.AuditEvent{
			{
				ID:               101,
				ActorUserID:      &humanID,
				ActorEmail:       &humanEmail,
				Actor:            &model.QueryExecutionActor{Kind: "user", DisplayName: "Alice Admin"},
				TargetResourceID: &targetID,
				EventType:        "resource.updated",
				Result:           "succeeded",
				CreatedAt:        time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC),
			},
			{
				ID:               102,
				ActorUserID:      nil,
				ActorEmail:       nil,
				Actor:            nil,
				TargetResourceID: &targetID,
				EventType:        "data_export.ready",
				Result:           "succeeded",
				CreatedAt:        time.Date(2026, 12, 16, 10, 1, 0, 0, time.UTC),
			},
		},
	}

	server := NewTestServer()
	server.deps.QueryExecutionAuth.Clock = time.Now
	server.deps.AuditService = service.NewAuditService(auditRepo)
	server.deps.MachineCredentialService = &scopeMatrixMachineService{granted: model.MachineScopeAuditRead}
	router := NewRouter(server.deps)
	adminTok := signTestBearerToken("test-secret", 1, 1, time.Now())

	for _, path := range []string{"/audit-events", "/resources/22/audit-events"} {
		t.Run("admin_human/"+path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer "+adminTok)
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("admin %s = %d %s", path, rec.Code, rec.Body.String())
			}
			var body struct {
				Items []model.AuditEvent `json:"items"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode admin %s: %v", path, err)
			}
			if len(body.Items) != 2 {
				t.Fatalf("len(items) = %d, want 2", len(body.Items))
			}
			if body.Items[0].ActorEmail == nil || *body.Items[0].ActorEmail != humanEmail {
				t.Fatalf("admin %s human event actorEmail = %v, want %q", path, body.Items[0].ActorEmail, humanEmail)
			}
			if body.Items[1].ActorUserID != nil || body.Items[1].ActorEmail != nil {
				t.Fatalf("admin %s worker event should have nil actorUserId/actorEmail: %+v", path, body.Items[1])
			}
		})

		t.Run("machine_audit_read/"+path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Authorization", "Bearer chmp_audit-reader.secret")
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("machine %s = %d %s", path, rec.Code, rec.Body.String())
			}
			raw := rec.Body.String()
			if strings.Contains(raw, humanEmail) || strings.Contains(raw, `"actorEmail"`) {
				t.Fatalf("machine %s leaked actorEmail: %s", path, raw)
			}
			var body struct {
				Items []model.AuditEvent `json:"items"`
			}
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatalf("decode machine %s: %v", path, err)
			}
			if len(body.Items) != 2 {
				t.Fatalf("len(items) = %d, want 2", len(body.Items))
			}
			if body.Items[0].Actor == nil || body.Items[0].Actor.DisplayName != "Alice Admin" {
				t.Fatalf("machine %s lost named actor displayName: %+v", path, body.Items[0].Actor)
			}
			if body.Items[0].ActorEmail != nil || body.Items[1].ActorEmail != nil {
				t.Fatalf("machine %s must strip actorEmail: %+v", path, body.Items)
			}
		})
	}
}

func TestWriteDisclosureBlockedError_UntypedRefusalNeverEchoesSQLAndPreservesQuotedPGKeys(t *testing.T) {
	t.Run("untyped disclosure error emits fixed sentinel message without echoing SQL", func(t *testing.T) {
		rawErr := fmt.Errorf("%w: unsupported projection: SELECT a.id FROM a, b WHERE a.label = 'SECRET_MARKER_XYZ'", service.ErrQueryDisclosureBlocked)
		for _, tc := range []struct {
			name string
			fn   func(http.ResponseWriter, error)
		}{
			{"execute", writeQueryExecutionError},
			{"navigate", writeNavigationError},
			{"data_export", writeDataExportError},
		} {
			rec := httptest.NewRecorder()
			tc.fn(rec, rawErr)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s status = %d, want 403", tc.name, rec.Code)
			}
			raw := rec.Body.String()
			if strings.Contains(raw, "SELECT a.id") || strings.Contains(raw, "SECRET_MARKER_XYZ") {
				t.Fatalf("%s echoed raw SQL or marker literal: %s", tc.name, raw)
			}
			var body struct {
				Error   string            `json:"error"`
				Message string            `json:"message"`
				Details map[string]string `json:"details"`
			}
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatalf("%s decode: %v", tc.name, err)
			}
			if body.Error != "query_result_disclosure_blocked" || body.Message != service.ErrQueryDisclosureBlocked.Error() {
				t.Fatalf("%s unexpected envelope: %+v", tc.name, body)
			}
		}
	})

	t.Run("distinct trailing-space and dotted PG identifiers serialized cleanly", func(t *testing.T) {
		blocked := service.NewDisclosureBlockedError([]service.DisclosureBlockedColumn{
			{Database: "db_a", Schema: "app", Object: "orders", Column: "note", Reason: service.DisclosureBlockedReasonMissingPolicy},
			{Database: "db_a", Schema: "app", Object: "orders", Column: "note ", Reason: service.DisclosureBlockedReasonMissingPolicy},
			{Database: "db_a", Schema: "app", Object: "a.b", Column: "c", Reason: service.DisclosureBlockedReasonMissingPolicy},
			{Database: "db_a", Schema: "app", Object: "a", Column: "b.c", Reason: service.DisclosureBlockedReasonInvalidPolicy},
		})
		rec := httptest.NewRecorder()
		writeQueryExecutionError(rec, blocked)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
		var body struct {
			Error   string            `json:"error"`
			Message string            `json:"message"`
			Details map[string]string `json:"details"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(body.Details) != 4 {
			t.Fatalf("expected 4 distinct details keys, got %v", body.Details)
		}
		if body.Details["app.orders.note"] != service.DisclosureBlockedReasonMissingPolicy ||
			body.Details[`app.orders."note "`] != service.DisclosureBlockedReasonMissingPolicy ||
			body.Details[`app."a.b".c`] != service.DisclosureBlockedReasonMissingPolicy ||
			body.Details[`app.a."b.c"`] != service.DisclosureBlockedReasonInvalidPolicy {
			t.Fatalf("unexpected details map: %+v", body.Details)
		}
	})
}
