//go:build integration

package integration

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/gofrs/flock"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func startCHPreviewFixtureInDir(t *testing.T, dir string) chPreviewFixtureAddress {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fixture := exec.Command("python3", "testdata/clickhouse/fixture.py", dir)
	fixture.Stderr = os.Stderr
	stdin, err := fixture.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := fixture.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		if err := fixture.Wait(); err != nil {
			t.Error(err)
		}
	})
	var remote chPreviewFixtureAddress
	if err := json.NewDecoder(stdout).Decode(&remote); err != nil {
		t.Fatal(err)
	}
	return remote
}

func TestRedisMultiTargetHTTP(t *testing.T) {
	db := setupTestDB(t)
	ctx := t.Context()

	addrA, adminSecretA, readSecretA, caA, tlsA := startRedisFixture(t)
	addrB, adminSecretB, readSecretB, caB, tlsB := startRedisFixture(t)

	seedCtx, cancelSeed := context.WithTimeout(ctx, 20*time.Second)
	defer cancelSeed()
	connA, err := dialRedisFixture(seedCtx, addrA, "fixture", adminSecretA, tlsA)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connA.Close() })
	if err := connA.expect("+OK", "SET", "demo:order:alpha", "redis-target-alpha"); err != nil {
		t.Fatal(err)
	}
	connB, err := dialRedisFixture(seedCtx, addrB, "fixture", adminSecretB, tlsB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connB.Close() })
	if err := connB.expect("+OK", "SET", "demo:order:beta", "redis-target-beta"); err != nil {
		t.Fatal(err)
	}

	resources := mysql.NewResourceRepository(db)
	createTarget := func(name, address string) uint64 {
		t.Helper()
		host, portText, _ := net.SplitHostPort(address)
		port, _ := strconv.Atoi(portText)
		res, err := resources.CreateResource(ctx, model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis",
			Name: name, DisplayName: name,
			EnvironmentID: envStaging, OwnerID: ownerDBA,
			LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := resources.UpsertDatabaseInstanceProfile(ctx, res.ID, "redis", "8.10.3", host, port, "primary"); err != nil {
			t.Fatal(err)
		}
		return res.ID
	}
	targetA := createTarget("redis-multi-alpha", addrA)
	targetB := createTarget("redis-multi-beta", addrB)

	editor := insertAuthzTestUser(t, db, "redis-multi-editor@example.com", "editor")
	admin := insertAuthzTestUser(t, db, "redis-multi-admin@example.com", "admin")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, editor)
		deleteAuthzTestUser(t, db, admin)
	})

	cfgDir := t.TempDir()
	if err := os.Chmod(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeManifest := func(filename string, m map[string]any) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, filename), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest("alpha.json", map[string]any{
		"targetId": targetA, "environment": "Staging", "address": addrA,
		"user": "reader", "credentialRef": "REDIS_MULTI_ALPHA", "caPem": caA,
		"users": []uint64{editor},
		"keys":  map[string]any{"demo:order:alpha": "raw_copy_allowed"},
		// Tight per-user bucket on Target A to prove rate-limiter isolation from Target B.
		"limits": map[string]any{"maxConcurrentRuns": 4, "maxConcurrentRunsPerUser": 2, "runsPerSecond": 10, "runsPerMinutePerUser": 1},
	})
	writeManifest("beta.json", map[string]any{
		"targetId": targetB, "environment": "Staging", "address": addrB,
		"user": "reader", "credentialRef": "REDIS_MULTI_BETA", "caPem": caB,
		"users":        []uint64{editor},
		"keys":         map[string]any{"demo:order:beta": "raw_copy_allowed"},
		"allowSlowlog": true,
		"limits":       map[string]any{"maxConcurrentRuns": 4, "maxConcurrentRunsPerUser": 2, "runsPerSecond": 10, "runsPerMinutePerUser": 20},
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "invalid.json"), []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}

	dsnA := url.URL{Scheme: "rediss", Host: addrA, User: url.UserPassword("reader", readSecretA), Path: "/0"}
	dsnB := url.URL{Scheme: "rediss", Host: addrB, User: url.UserPassword("reader", readSecretB), Path: "/0"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_MULTI_ALPHA", dsnA.String())
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_MULTI_BETA", dsnB.String())
	t.Setenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG", cfgDir)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, RedisWorksheetPath: cfg.RedisWorksheetPath})
	t.Cleanup(parts.Close)
	h := api.NewRouter(deps)

	editorToken := mustLogin(t, h, "redis-multi-editor@example.com", "secret123")
	adminToken := mustLogin(t, h, "redis-multi-admin@example.com", "secret123")

	for _, pair := range []struct {
		id  uint64
		ref string
	}{{targetA, "REDIS_MULTI_ALPHA"}, {targetB, "REDIS_MULTI_BETA"}} {
		rec := doBearerWithBody(t, h, "PUT", fmt.Sprintf("/query-targets/%d/credential", pair.id), adminToken,
			fmt.Sprintf(`{"credentialRef":%q,"enabled":true,"environmentPolicy":"non_prod_only"}`, pair.ref))
		if rec.Code != 200 {
			t.Fatalf("credential setup target=%d status=%d body=%s", pair.id, rec.Code, rec.Body.String())
		}
	}

	// Execute against Target A -> returns alpha value.
	var resA model.QueryExecuteResponse
	mustPGBody(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetA), editorToken,
		`{"statement":"GET demo:order:alpha"}`), 200, &resA)
	if len(resA.Rows) != 1 || resA.Rows[0][0] != "redis-target-alpha" {
		t.Fatalf("unexpected target A rows: %+v", resA.Rows)
	}

	// Target A's 1/min bucket is now exhausted -> 429 on Target A.
	mustPGError(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetA), editorToken,
		`{"statement":"GET demo:order:alpha"}`), 429, "query_rate_limited")

	// Target B remains completely unaffected and returns beta value.
	var resB model.QueryExecuteResponse
	mustPGBody(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetB), editorToken,
		`{"statement":"GET demo:order:beta"}`), 200, &resB)
	if len(resB.Rows) != 1 || resB.Rows[0][0] != "redis-target-beta" {
		t.Fatalf("unexpected target B rows: %+v", resB.Rows)
	}

	// Cross-target disclosure isolation: Target B rejects Target A's key.
	mustPGError(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetB), editorToken,
		`{"statement":"GET demo:order:alpha"}`), 403, "query_result_disclosure_blocked")

	// Diagnostics endpoint: editor gets 403, admin gets metadata-only multi-target report.
	mustPGError(t, doBearer(t, h, "GET", "/ops/workbook-engines", editorToken), 403, "forbidden")
	diagRec := doBearer(t, h, "GET", "/ops/workbook-engines", adminToken)
	if diagRec.Code != 200 || diagRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diagnostics status=%d cache-control=%q body=%s", diagRec.Code, diagRec.Header().Get("Cache-Control"), diagRec.Body.String())
	}
	rawDiag := diagRec.Body.String()
	for _, secret := range []string{cfgDir, "alpha.json", "beta.json", "invalid.json", readSecretA, readSecretB, "BEGIN CERTIFICATE", addrA, addrB} {
		if strings.Contains(rawDiag, secret) {
			t.Fatalf("diagnostics leaked %q: %s", secret, rawDiag)
		}
	}
	var diag model.WorkbookEnginesResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	redisDiag := diag.Engines[0]
	if redisDiag.Engine != model.WorkbookEngineRedis || redisDiag.Mode != model.WorkbookEngineModeMulti ||
		redisDiag.InvalidFileCount != 1 || len(redisDiag.ConfiguredTargets) != 2 {
		t.Fatalf("unexpected redis diagnostics: %+v", redisDiag)
	}
	if redisDiag.ConfiguredTargets[0].TargetID != targetA || redisDiag.ConfiguredTargets[1].TargetID != targetB {
		t.Fatalf("unexpected redis target ordering: %+v", redisDiag.ConfiguredTargets)
	}
	if !slices.Equal(redisDiag.ConfiguredTargets[1].Capabilities, []string{"get", "slowlog"}) {
		t.Fatalf("unexpected target B capabilities: %v", redisDiag.ConfiguredTargets[1].Capabilities)
	}
}

func TestMongoMultiTargetHTTP(t *testing.T) {
	db := setupTestDB(t)
	ctx := t.Context()

	addrA, rootPwA, caA, tlsA := startMongoWorksheetFixture(t)
	addrB, rootPwB, caB, tlsB := startMongoWorksheetFixture(t)

	seedMongo := func(address, rootPw string, tlsCfg *tls.Config, orderNo int64, note string) string {
		t.Helper()
		readerPw := mongoRandomSecret(t, 12)
		root := mongoFixtureClient(t, address, "root", rootPw, "admin", tlsCfg)
		demo := root.Database("demo")
		orders := demo.Collection("orders")
		if _, err := orders.Indexes().CreateOne(ctx, mongo.IndexModel{
			Keys:    bson.D{{Key: "orderNo", Value: 1}},
			Options: options.Index().SetName("orderNo_1").SetUnique(true),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := orders.InsertOne(ctx, bson.D{
			{Key: "orderNo", Value: orderNo},
			{Key: "status", Value: "open"},
			{Key: "note", Value: note},
		}); err != nil {
			t.Fatal(err)
		}
		var roleOut bson.M
		if err := demo.RunCommand(ctx, bson.D{
			{Key: "createRole", Value: "worksheetReader"},
			{Key: "privileges", Value: bson.A{bson.D{
				{Key: "resource", Value: bson.D{{Key: "db", Value: "demo"}, {Key: "collection", Value: "orders"}}},
				{Key: "actions", Value: bson.A{"find"}},
			}}},
			{Key: "roles", Value: bson.A{}},
		}).Decode(&roleOut); err != nil {
			t.Fatal(err)
		}
		if err := demo.RunCommand(ctx, bson.D{
			{Key: "createUser", Value: "reader"},
			{Key: "pwd", Value: readerPw},
			{Key: "roles", Value: bson.A{bson.D{{Key: "role", Value: "worksheetReader"}, {Key: "db", Value: "demo"}}}},
		}).Decode(&roleOut); err != nil {
			t.Fatal(err)
		}
		return readerPw
	}

	readPwA := seedMongo(addrA, rootPwA, tlsA, 101, "mongo-target-alpha")
	readPwB := seedMongo(addrB, rootPwB, tlsB, 202, "mongo-target-beta")

	resources := mysql.NewResourceRepository(db)
	createTarget := func(name, address string) uint64 {
		t.Helper()
		host, portText, _ := net.SplitHostPort(address)
		port, _ := strconv.Atoi(portText)
		res, err := resources.CreateResource(ctx, model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mongodb",
			Name: name, DisplayName: name,
			EnvironmentID: envStaging, OwnerID: ownerDBA,
			LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := resources.UpsertDatabaseInstanceProfile(ctx, res.ID, "mongodb", "8.0.38", host, port, "primary"); err != nil {
			t.Fatal(err)
		}
		return res.ID
	}
	targetA := createTarget("mongo-multi-alpha", addrA)
	targetB := createTarget("mongo-multi-beta", addrB)

	editor := insertAuthzTestUser(t, db, "mongo-multi-editor@example.com", "editor")
	admin := insertAuthzTestUser(t, db, "mongo-multi-admin@example.com", "admin")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, editor)
		deleteAuthzTestUser(t, db, admin)
	})

	cfgDir := t.TempDir()
	if err := os.Chmod(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	writeManifest := func(filename string, m map[string]any) {
		t.Helper()
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, filename), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	collections := map[string]any{"orders": map[string]any{"_id": "raw_copy_allowed", "orderNo": "raw_copy_allowed", "status": "raw_copy_allowed", "note": "raw_copy_allowed"}}
	writeManifest("alpha.json", map[string]any{
		"targetId": targetA, "environment": "Staging", "address": addrA,
		"user": "reader", "credentialRef": "MONGO_MULTI_ALPHA", "caPem": caA,
		"users": []uint64{editor}, "database": "demo", "allowAggregate": false,
		"collections": collections,
	})
	writeManifest("beta.json", map[string]any{
		"targetId": targetB, "environment": "Staging", "address": addrB,
		"user": "reader", "credentialRef": "MONGO_MULTI_BETA", "caPem": caB,
		"users": []uint64{editor}, "database": "demo", "allowAggregate": true,
		"collections": collections,
	})
	if err := os.WriteFile(filepath.Join(cfgDir, "bad.json"), []byte("{bad"), 0600); err != nil {
		t.Fatal(err)
	}

	dsnA := url.URL{Scheme: "mongodb", Host: addrA, User: url.UserPassword("reader", readPwA), Path: "/demo"}
	dsnB := url.URL{Scheme: "mongodb", Host: addrB, User: url.UserPassword("reader", readPwB), Path: "/demo"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_MONGO_MULTI_ALPHA", dsnA.String())
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_MONGO_MULTI_BETA", dsnB.String())
	t.Setenv("CONTROLHUB_MONGO_WORKSHEET_CONFIG", cfgDir)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, MongoWorksheetPath: cfg.MongoWorksheetPath})
	t.Cleanup(parts.Close)
	h := api.NewRouter(deps)

	editorToken := mustLogin(t, h, "mongo-multi-editor@example.com", "secret123")
	adminToken := mustLogin(t, h, "mongo-multi-admin@example.com", "secret123")

	for _, pair := range []struct {
		id  uint64
		ref string
	}{{targetA, "MONGO_MULTI_ALPHA"}, {targetB, "MONGO_MULTI_BETA"}} {
		rec := doBearerWithBody(t, h, "PUT", fmt.Sprintf("/query-targets/%d/credential", pair.id), adminToken,
			fmt.Sprintf(`{"credentialRef":%q,"enabled":true,"environmentPolicy":"non_prod_only"}`, pair.ref))
		if rec.Code != 200 {
			t.Fatalf("credential setup target=%d status=%d body=%s", pair.id, rec.Code, rec.Body.String())
		}
	}

	var resA model.QueryExecuteResponse
	mustPGBody(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetA), editorToken,
		`{"statement":"db.orders.find({\"orderNo\":101},{\"note\":1,\"_id\":0})"}`), 200, &resA)
	if len(resA.Rows) != 1 || resA.Rows[0][0] != "mongo-target-alpha" {
		t.Fatalf("unexpected mongo target A rows: %+v", resA.Rows)
	}

	var resB model.QueryExecuteResponse
	mustPGBody(t, doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetB), editorToken,
		`{"statement":"db.orders.find({\"orderNo\":202},{\"note\":1,\"_id\":0})"}`), 200, &resB)
	if len(resB.Rows) != 1 || resB.Rows[0][0] != "mongo-target-beta" {
		t.Fatalf("unexpected mongo target B rows: %+v", resB.Rows)
	}

	diagRec := doBearer(t, h, "GET", "/ops/workbook-engines", adminToken)
	if diagRec.Code != 200 || diagRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	rawDiag := diagRec.Body.String()
	for _, secret := range []string{cfgDir, "alpha.json", "beta.json", "bad.json", readPwA, readPwB, "BEGIN CERTIFICATE", addrA, addrB} {
		if strings.Contains(rawDiag, secret) {
			t.Fatalf("diagnostics leaked %q: %s", secret, rawDiag)
		}
	}
	var diag model.WorkbookEnginesResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	mongoDiag := diag.Engines[1]
	if mongoDiag.Engine != model.WorkbookEngineMongoDB || mongoDiag.Mode != model.WorkbookEngineModeMulti ||
		mongoDiag.InvalidFileCount != 1 || len(mongoDiag.ConfiguredTargets) != 2 {
		t.Fatalf("unexpected mongo diagnostics: %+v", mongoDiag)
	}
	if !slices.Equal(mongoDiag.ConfiguredTargets[0].Capabilities, []string{"find"}) ||
		!slices.Equal(mongoDiag.ConfiguredTargets[1].Capabilities, []string{"aggregate", "find"}) {
		t.Fatalf("unexpected mongo capabilities: %+v", mongoDiag.ConfiguredTargets)
	}
}

func TestClickHouseMultiTargetHTTP(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	rootDir := t.TempDir()
	if err := os.Chmod(rootDir, 0700); err != nil {
		t.Fatal(err)
	}
	subA := filepath.Join(rootDir, "ch-alpha")
	subB := filepath.Join(rootDir, "ch-beta")
	remoteA := startCHPreviewFixtureInDir(t, subA)
	remoteB := startCHPreviewFixtureInDir(t, subB)

	repo := mysql.NewResourceRepository(db)
	policies := mysql.NewQueryDisclosureRepository(db)
	createTarget := func(name, address string) uint64 {
		t.Helper()
		host, portText, _ := net.SplitHostPort(address)
		port, _ := strconv.Atoi(portText)
		res, err := repo.CreateResource(ctx, model.ResourceCreateInput{
			ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "clickhouse",
			Name: name, DisplayName: name,
			EnvironmentID: envStaging, OwnerID: ownerDBA,
			LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy,
			Source: "manual", Labels: map[string]string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.UpsertDatabaseInstanceProfile(ctx, res.ID, "clickhouse", "26.8.34.13", host, port, "primary"); err != nil {
			t.Fatal(err)
		}
		for _, col := range []string{"request_id", "observed_at"} {
			if _, err := policies.Insert(ctx, model.ResultDisclosurePolicyUpsertRequest{
				TargetResourceID: res.ID, DatabaseName: "g2", ObjectName: "events", ColumnName: col,
				Mode: model.ResultDisclosureRawCopyAllowed,
			}); err != nil {
				t.Fatal(err)
			}
		}
		return res.ID
	}
	targetA := createTarget("ch-multi-alpha", remoteA.Addr)
	targetB := createTarget("ch-multi-beta", remoteB.Addr)

	editor := insertAuthzTestUser(t, db, "ch-multi-editor@example.com", "editor")
	admin := insertAuthzTestUser(t, db, "ch-multi-admin@example.com", "admin")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, editor)
		deleteAuthzTestUser(t, db, admin)
	})

	writeCHActive := func(subdir string, targetID uint64, addr, ref string, daily bool) {
		t.Helper()
		tbl := map[string]any{
			"Worksheet": true,
			"UUID":      "cb200000-0000-4000-8000-000000000007",
			"Columns":   []string{"request_id", "observed_at"},
		}
		if daily {
			tbl["DailyCountColumns"] = []string{"observed_at"}
		}
		manifest := map[string]any{
			"TargetID": targetID, "Environment": "Staging", "Address": addr,
			"Database": "g2", "User": "preview_reader", "CredentialRef": ref,
			"Users": []uint64{editor}, "Tables": map[string]any{"events": tbl},
		}
		b, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subdir, "active.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCHActive(subA, targetA, remoteA.Addr, "CH_MULTI_ALPHA", false)
	writeCHActive(subB, targetB, remoteB.Addr, "CH_MULTI_BETA", true)

	// Add an invalid subdir to confirm invalidFileCount increments while valid targets continue working.
	if err := os.MkdirAll(filepath.Join(rootDir, "ch-broken"), 0700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_CH_MULTI_ALPHA", "clickhouses://preview_reader:"+remoteA.Password+"@"+remoteA.Addr+"/g2")
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_CH_MULTI_BETA", "clickhouses://preview_reader:"+remoteB.Password+"@"+remoteB.Addr+"/g2")
	t.Setenv("CONTROLHUB_CH_PREVIEW_DIR", rootDir)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")

	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, CHPreviewDir: cfg.CHPreviewDir})
	t.Cleanup(parts.Close)
	h := api.NewRouter(deps)

	editorToken := mustLogin(t, h, "ch-multi-editor@example.com", "secret123")
	adminToken := mustLogin(t, h, "ch-multi-admin@example.com", "secret123")

	for _, pair := range []struct {
		id  uint64
		ref string
	}{{targetA, "CH_MULTI_ALPHA"}, {targetB, "CH_MULTI_BETA"}} {
		rec := doBearerWithBody(t, h, "PUT", fmt.Sprintf("/query-targets/%d/credential", pair.id), adminToken,
			fmt.Sprintf(`{"credentialRef":%q,"enabled":true,"environmentPolicy":"non_prod_only"}`, pair.ref))
		if rec.Code != 200 {
			t.Fatalf("credential setup target=%d status=%d body=%s", pair.id, rec.Code, rec.Body.String())
		}
	}

	getCatalog := func(targetID uint64) string {
		t.Helper()
		r := doBearer(t, h, "GET", fmt.Sprintf("/query-targets/%d/clickhouse-preview", targetID), editorToken)
		if r.Code != 200 {
			t.Fatalf("catalog target=%d status=%d body=%s", targetID, r.Code, r.Body.String())
		}
		var out struct{ Generation string }
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || len(out.Generation) != 64 {
			t.Fatalf("invalid catalog response for target=%d: %s", targetID, r.Body.String())
		}
		return out.Generation
	}
	genA := getCatalog(targetA)
	genB := getCatalog(targetB)
	if genA == genB {
		t.Fatal("distinct ClickHouse targets with independent CAs produced identical generation hashes")
	}

	execCH := func(targetID uint64, generation, sqlStmt string) model.QueryExecuteResponse {
		t.Helper()
		body, _ := json.Marshal(model.QueryExecuteRequest{Statement: sqlStmt, ClickHouseGeneration: generation})
		r := doBearerWithBody(t, h, "POST", fmt.Sprintf("/query-targets/%d/execute", targetID), editorToken, string(body))
		if r.Code != http.StatusOK {
			t.Fatalf("execute target=%d status=%d body=%s", targetID, r.Code, r.Body.String())
		}
		var out model.QueryExecuteResponse
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	outA := execCH(targetA, genA, "SELECT request_id FROM events WHERE request_id = 42 LIMIT 1")
	if len(outA.Rows) != 1 || outA.Rows[0][0] != "42" {
		t.Fatalf("unexpected CH target A rows: %+v", outA.Rows)
	}
	outB := execCH(targetB, genB, "SELECT request_id FROM events WHERE request_id = 43 LIMIT 1")
	if len(outB.Rows) != 1 || outB.Rows[0][0] != "43" {
		t.Fatalf("unexpected CH target B rows: %+v", outB.Rows)
	}

	// Maintenance isolation: locking subA/lease exclusively blocks Target A while Target B continues serving.
	maintA := flock.New(filepath.Join(subA, "lease"))
	if err := maintA.Lock(); err != nil {
		t.Fatal(err)
	}
	if r := doBearer(t, h, "GET", fmt.Sprintf("/query-targets/%d/clickhouse-preview", targetA), editorToken); r.Code != 403 {
		t.Fatalf("target A should return 403 under maintenance lock, got %d: %s", r.Code, r.Body.String())
	}
	outB2 := execCH(targetB, genB, "SELECT request_id FROM events WHERE request_id = 43 LIMIT 1")
	if len(outB2.Rows) != 1 || outB2.Rows[0][0] != "43" {
		t.Fatalf("target B failed while target A was in maintenance: %+v", outB2.Rows)
	}
	if err := maintA.Unlock(); err != nil {
		t.Fatal(err)
	}

	// Diagnostics endpoint verifies mode=multi, 2 targets, invalidFileCount=1, and zero ca.pem/path leakage.
	caBytesA, _ := os.ReadFile(filepath.Join(subA, "ca.pem"))
	diagRec := doBearer(t, h, "GET", "/ops/workbook-engines", adminToken)
	if diagRec.Code != 200 || diagRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	rawDiag := diagRec.Body.String()
	for _, secret := range []string{rootDir, "ch-alpha", "ch-beta", "ch-broken", "BEGIN CERTIFICATE", string(caBytesA), remoteA.Password, remoteB.Password, remoteA.Addr, remoteB.Addr} {
		if secret != "" && strings.Contains(rawDiag, secret) {
			t.Fatalf("diagnostics leaked %q: %s", secret, rawDiag)
		}
	}
	var diag model.WorkbookEnginesResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diag); err != nil {
		t.Fatal(err)
	}
	chDiag := diag.Engines[2]
	if chDiag.Engine != model.WorkbookEngineClickHouse || chDiag.Mode != model.WorkbookEngineModeMulti ||
		chDiag.InvalidFileCount != 1 || len(chDiag.ConfiguredTargets) != 2 {
		t.Fatalf("unexpected clickhouse diagnostics: %+v", chDiag)
	}
	if !slices.Equal(chDiag.ConfiguredTargets[0].Capabilities, []string{"preview", "worksheet"}) ||
		!slices.Equal(chDiag.ConfiguredTargets[1].Capabilities, []string{"daily_counts", "preview", "worksheet"}) {
		t.Fatalf("unexpected clickhouse capabilities: %+v", chDiag.ConfiguredTargets)
	}
}
