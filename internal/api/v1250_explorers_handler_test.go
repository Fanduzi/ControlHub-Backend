package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/service"
)

func TestV1250ExplorersHandlerValidationAndFailClosed(t *testing.T) {
	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	router := NewRouter(deps)
	token := mintToken(t, "test-secret", 7, "editor", time.Date(2026, 12, 26, 8, 0, 0, 0, time.UTC))

	// When services are nil, FreshTargetApproval routes return 403 query_not_allowed.
	for _, path := range []string{
		"/query-targets/22/redis/keys?mode=tree&prefix=demo%3A",
		"/query-targets/22/mongo/collections",
		"/query-targets/22/clickhouse/schema",
		"/query-targets/22/clickhouse/partitions?table=events",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"query_not_allowed"`) {
			t.Fatalf("GET %s (nil svc) = %d %s, want 403 query_not_allowed", path, rec.Code, rec.Body.String())
		}
	}

	// Wire non-nil disabled services to exercise query-param validation in handlers.
	deps.RedisWorksheet = service.NewRedisWorksheet("", nil)
	deps.MongoWorksheet = service.NewMongoWorksheet("", nil, "")
	deps.CHPreview = service.NewCHPreview("", nil, nil)
	router2 := NewRouter(deps)

	badQueries := []string{
		"/query-targets/22/redis/keys?mode=invalid&pattern=a%2A",
		"/query-targets/22/redis/keys?mode=flat&prefix=demo%3A&pattern=demo%3A%2A",
		"/query-targets/22/redis/keys?mode=tree&prefix=demo%3A&pattern=demo%3A%2A",
		"/query-targets/22/redis/keys?mode=tree&delimiter=/",
		"/query-targets/22/redis/keys?mode=tree&cursor=01",
		"/query-targets/22/redis/keys?mode=tree&maxKeys=101",
		"/query-targets/22/redis/keys?mode=tree&unknown=1",
		"/query-targets/22/mongo/collections?unexpected=1",
		"/query-targets/22/clickhouse/schema?unexpected=1",
		"/query-targets/22/clickhouse/partitions",
		"/query-targets/22/clickhouse/partitions?table=events&limit=0",
		"/query-targets/22/clickhouse/partitions?table=events&limit=101",
		"/query-targets/22/clickhouse/partitions?table=events&extra=1",
	}
	for _, path := range badQueries {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router2.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"error":"validation_failed"`) {
			t.Fatalf("GET %s = %d %s, want 400 validation_failed", path, rec.Code, rec.Body.String())
		}
	}
}
