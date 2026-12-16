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
