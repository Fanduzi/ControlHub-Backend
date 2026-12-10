package api

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/service"
)

func mintHandlerTestCAPEM(t *testing.T) []byte {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestHandleWorkbookEnginesAccessControlAndMetadataOnly(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)

	// Redis multi-target directory with 2 valid targets + 1 invalid file.
	redisDir := t.TempDir()
	redisSecretMarker := "SENTINEL-REDIS-SECRET-CA-PEM"
	writeFile := func(path string, content []byte) {
		t.Helper()
		if err := os.WriteFile(path, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	redisA, _ := json.Marshal(map[string]any{
		"targetId": 102, "environment": "Development", "address": "10.0.0.2:6379",
		"user": "secret_redis_user_b", "credentialRef": "REDIS_DEV_RO", "caPem": redisSecretMarker,
		"users": []uint64{7}, "keys": map[string]any{"secret:key:b": "raw_copy_allowed"}, "allowSlowlog": true,
	})
	redisB, _ := json.Marshal(map[string]any{
		"targetId": 101, "environment": "Staging", "address": "10.0.0.1:6379",
		"user": "secret_redis_user_a", "credentialRef": "REDIS_STG_RO", "caPem": redisSecretMarker,
		"users": []uint64{7}, "keys": map[string]any{"secret:key:a": "raw_copy_allowed"},
	})
	writeFile(filepath.Join(redisDir, "secret-filename-b.json"), redisA)
	writeFile(filepath.Join(redisDir, "secret-filename-a.json"), redisB)
	writeFile(filepath.Join(redisDir, "broken-manifest.json"), []byte("{bad"))

	// Mongo single-target file.
	mongoDir := t.TempDir()
	mongoFile := filepath.Join(mongoDir, "secret-mongo-file.json")
	mongoRaw, _ := json.Marshal(map[string]any{
		"targetId": 201, "environment": "Staging", "address": "10.0.1.1:27017",
		"user": "secret_mongo_user", "credentialRef": "MONGO_STG_RO", "caPem": "SENTINEL-MONGO-CA",
		"users": []uint64{7}, "database": "secret_mongo_db", "allowAggregate": true,
		"collections": map[string]any{"secret_orders": map[string]any{"_id": "raw_copy_allowed"}},
	})
	writeFile(mongoFile, mongoRaw)

	// ClickHouse multi-target directory with 1 valid subdir + 1 missing active.json subdir.
	chRoot := t.TempDir()
	chSub := filepath.Join(chRoot, "secret-ch-subdir")
	if err := os.MkdirAll(chSub, 0700); err != nil {
		t.Fatal(err)
	}
	chCA := mintHandlerTestCAPEM(t)
	chRaw, _ := json.Marshal(map[string]any{
		"TargetID": 301, "Environment": "Staging", "Address": "127.0.0.1:9440",
		"Database": "secret_ch_db", "User": "secret_ch_user", "CredentialRef": "CH_STG_RO",
		"Users": []uint64{7},
		"Tables": map[string]any{
			"secret_events": map[string]any{
				"UUID": "cb200000-0000-4000-8000-000000000301", "Columns": []string{"id", "ts"},
				"DailyCountColumns": []string{"ts"}, "Worksheet": true,
			},
		},
	})
	writeFile(filepath.Join(chSub, "lease"), []byte{})
	writeFile(filepath.Join(chSub, "active.json"), chRaw)
	writeFile(filepath.Join(chSub, "ca.pem"), chCA)
	chBroken := filepath.Join(chRoot, "broken-ch-subdir")
	if err := os.MkdirAll(chBroken, 0700); err != nil {
		t.Fatal(err)
	}

	execStub := &service.QueryExecutionService{}
	redisWS := service.NewRedisWorksheet(redisDir, execStub)
	mongoWS := service.NewMongoWorksheet(mongoFile, execStub, "snapshot-secret")
	chPrev := service.NewCHPreview(chRoot, execStub, nil)
	defer chPrev.Close()

	server := NewTestServer()
	deps := server.deps
	deps.AuthService = newMiddlewareAuthService("test-secret")
	deps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
	deps.RedisWorksheet = redisWS
	deps.MongoWorksheet = mongoWS
	deps.CHPreview = chPrev
	router := NewRouter(deps)

	adminToken := mintToken(t, "test-secret", 1, "admin", now)
	staleAdminToken := mintToken(t, "test-secret", 1, "admin", now.Add(-9*time.Hour))
	editorToken := mintToken(t, "test-secret", 7, "editor", now)
	viewerToken := mintToken(t, "test-secret", 43, "viewer", now)

	t.Run("unauthenticated rejected with 401", func(t *testing.T) {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ops/workbook-engines", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d want 401 body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("stale admin rejected with 401", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/ops/workbook-engines", nil)
		req.Header.Set("Authorization", "Bearer "+staleAdminToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status=%d want 401 body=%s", rec.Code, rec.Body.String())
		}
	})

	for _, tc := range []struct {
		name  string
		token string
		code  string
	}{
		{"editor denied", editorToken, "forbidden"},
		{"viewer denied", viewerToken, "forbidden"},
		{"machine credential denied", "chmp_test.secret", "machine_scope_denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/ops/workbook-engines", nil)
			req.Header.Set("Authorization", "Bearer "+tc.token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"error":"`+tc.code+`"`) {
				t.Fatalf("status=%d body=%s want 403 %s", rec.Code, rec.Body.String(), tc.code)
			}
		})
	}

	t.Run("fresh admin gets metadata-only diagnostics with no leakage", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/ops/workbook-engines", nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Fatalf("Cache-Control=%q want no-store", got)
		}

		rawBody := rec.Body.String()
		for _, forbidden := range []string{
			redisDir, mongoDir, chRoot,
			"secret-filename", "secret-mongo-file", "secret-ch-subdir", "broken-manifest", "broken-ch-subdir",
			redisSecretMarker, "SENTINEL-MONGO-CA", "BEGIN CERTIFICATE", string(chCA),
			"secret_redis_user", "secret_mongo_user", "secret_ch_user",
			"10.0.0.1", "10.0.1.1", "127.0.0.1",
			"secret:key:", "secret_orders", "secret_events", "secret_mongo_db", "secret_ch_db",
		} {
			if strings.Contains(rawBody, forbidden) {
				t.Fatalf("diagnostics response leaked %q in body: %s", forbidden, rawBody)
			}
		}

		var resp model.WorkbookEnginesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if len(resp.Engines) != 3 {
			t.Fatalf("len(engines)=%d want 3", len(resp.Engines))
		}
		if resp.Engines[0].Engine != model.WorkbookEngineRedis || resp.Engines[0].Mode != model.WorkbookEngineModeMulti ||
			resp.Engines[0].InvalidFileCount != 1 || len(resp.Engines[0].ConfiguredTargets) != 2 {
			t.Fatalf("unexpected redis diag: %+v", resp.Engines[0])
		}
		if resp.Engines[0].ConfiguredTargets[0].TargetID != 101 || resp.Engines[0].ConfiguredTargets[1].TargetID != 102 {
			t.Fatalf("redis targets not sorted: %+v", resp.Engines[0].ConfiguredTargets)
		}
		if !slices.Equal(resp.Engines[0].ConfiguredTargets[1].Capabilities, []string{"get", "slowlog"}) {
			t.Fatalf("unexpected redis 102 capabilities: %v", resp.Engines[0].ConfiguredTargets[1].Capabilities)
		}
		if resp.Engines[1].Engine != model.WorkbookEngineMongoDB || resp.Engines[1].Mode != model.WorkbookEngineModeSingle ||
			resp.Engines[1].InvalidFileCount != 0 || len(resp.Engines[1].ConfiguredTargets) != 1 ||
			!slices.Equal(resp.Engines[1].ConfiguredTargets[0].Capabilities, []string{"aggregate", "find"}) {
			t.Fatalf("unexpected mongo diag: %+v", resp.Engines[1])
		}
		if resp.Engines[2].Engine != model.WorkbookEngineClickHouse || resp.Engines[2].Mode != model.WorkbookEngineModeMulti ||
			resp.Engines[2].InvalidFileCount != 1 || len(resp.Engines[2].ConfiguredTargets) != 1 ||
			!slices.Equal(resp.Engines[2].ConfiguredTargets[0].Capabilities, []string{"daily_counts", "preview", "worksheet"}) {
			t.Fatalf("unexpected clickhouse diag: %+v", resp.Engines[2])
		}
	})

	t.Run("all engines disabled returns deterministic empty arrays", func(t *testing.T) {
		disabledServer := NewTestServer()
		disabledDeps := disabledServer.deps
		disabledDeps.AuthService = newMiddlewareAuthService("test-secret")
		disabledDeps.QueryExecutionAuth = QueryExecutionAuthConfig{Clock: func() time.Time { return now }}
		disabledRouter := NewRouter(disabledDeps)

		req := httptest.NewRequest(http.MethodGet, "/ops/workbook-engines", nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		rec := httptest.NewRecorder()
		disabledRouter.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d want 200 body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "null") {
			t.Fatalf("disabled response must use empty arrays, never null: %s", rec.Body.String())
		}
		var resp model.WorkbookEnginesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		wantOrder := []model.WorkbookEngineName{model.WorkbookEngineRedis, model.WorkbookEngineMongoDB, model.WorkbookEngineClickHouse}
		for i, want := range wantOrder {
			e := resp.Engines[i]
			if e.Engine != want || e.Mode != model.WorkbookEngineModeDisabled || e.InvalidFileCount != 0 || len(e.ConfiguredTargets) != 0 {
				t.Fatalf("engine[%d] = %+v, want disabled %s", i, e, want)
			}
		}
	})
}
