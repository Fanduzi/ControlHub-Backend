//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// TestCrossEngineOrderTriageHTTP connects the same editor and order number to
// all three workbench stages. The SQL catalog and data share real credentials.
func TestCrossEngineOrderTriageHTTP(t *testing.T) {
	front := os.Getenv("CONTROLHUB_M3_BROWSER_CHECKOUT")
	if front == "" {
		t.Skip("set CONTROLHUB_M3_BROWSER_CHECKOUT to the paired Chromium checkout")
	}
	ctx := t.Context()
	db := setupTestDB(t)
	var envID uint64
	if err := db.QueryRowContext(ctx, "SELECT id FROM environments WHERE slug='dev'").Scan(&envID); err != nil {
		t.Fatal(err)
	}
	editor := insertAuthzTestUser(t, db, "order-triage-editor@example.com", "editor")
	other := insertAuthzTestUser(t, db, "order-triage-other@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, editor); deleteAuthzTestUser(t, db, other) })

	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	pgID := createPGInstance(t, db, "00-m3-order-sql", envID, pg.host, pg.port)
	pgAdmin := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	execPG(t, pgAdmin, "CREATE TABLE app.triage_orders(order_id BIGINT PRIMARY KEY, payment text, shipment text)")
	execPG(t, pgAdmin, "INSERT INTO app.triage_orders VALUES (101,'paid','failed'),(102,'paid','sent')")
	execPG(t, pgAdmin, "GRANT SELECT ON app.triage_orders TO "+pgDiscRole)
	insertPGCredential(t, db, pgID, pg.db, "app", "M3_ORDER_SQL", true, string(model.QueryEnvPolicyNonProdOnly))
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M3_ORDER_SQL", pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 3))
	for _, field := range []string{"order_id", "payment", "shipment"} {
		insertPolicy(t, mysql.NewQueryDisclosureRepository(db), pgID, pg.db, "app", "triage_orders", field, model.ResultDisclosureRawCopyAllowed)
	}
	_, mysqlID, _ := setupSchemaSandboxTarget(t)
	mustExec(t, db, "UPDATE resources SET environment_id=?, name='00-m3-order-archive',display_name='Fixture Order Archive' WHERE id=?", envID, mysqlID)
	mustExec(t, db, "CREATE TABLE IF NOT EXISTS query_e2e.triage_archive (order_id BIGINT PRIMARY KEY)")
	mustExec(t, db, "INSERT IGNORE INTO query_e2e.triage_archive VALUES (102)")

	redisID, mongoID, redisManifest, mongoManifest := setupOrderTriageStores(t, db, envID, editor)

	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true, RedisWorksheetPath: redisManifest, MongoWorksheetPath: mongoManifest})
	handler := api.NewRouter(deps)
	controlSecret := mongoRandomSecret(t, 24)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /order-triage-fixture/disable-sql", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Fixture-Control") != controlSecret {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if _, err := db.ExecContext(r.Context(), "UPDATE query_target_credentials SET enabled=0 WHERE resource_id=?", pgID); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", handler)
	server := httptest.NewServer(mux)
	defer server.Close()
	browserCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(browserCtx, "node", "scripts/e2e/cross-engine-order-triage.mjs", server.URL, strconv.FormatUint(envID, 10), strconv.FormatUint(pgID, 10), strconv.FormatUint(redisID, 10), strconv.FormatUint(mongoID, 10), pg.db)
	cmd.Dir = front
	cmd.Env = append(os.Environ(), "CONTROLHUB_ORDER_TRIAGE_FIXTURE_CONTROL="+controlSecret)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("order triage Chromium: %v", err)
	}

	for _, want := range []struct {
		id       uint64
		executes int
	}{{pgID, 1}, {redisID, 1}, {mongoID, 2}} {
		var executionIDs, auditIDs string
		if err := db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(id ORDER BY id) FROM query_executions WHERE target_resource_id=? AND actor_user_id=? AND status='success'`, want.id, editor).Scan(&executionIDs); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRowContext(ctx, `SELECT GROUP_CONCAT(id ORDER BY id) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.executed' AND result='success'`, want.id, editor).Scan(&auditIDs); err != nil {
			t.Fatal(err)
		}
		if len(strings.Split(executionIDs, ",")) != want.executes || len(strings.Split(auditIDs, ",")) != want.executes {
			t.Fatalf("target=%d has unexpected execution/audit evidence counts", want.id)
		}
		t.Logf("target=%d actor=%d execution_ids=%s audit_ids=%s", want.id, editor, executionIDs, auditIDs)
	}
	if got := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.schema.redis_keys.searched' AND result='success'", redisID, editor); got != 1 {
		t.Fatalf("Redis discovery audit=%d", got)
	}
	if got := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.schema.catalog.searched' AND result='success'", pgID, editor); got != 1 {
		t.Fatalf("SQL catalog search audit=%d", got)
	}

	// SQL query eligibility is shared for open targets under the accepted role
	// decision. A disabled connection is how this fixture denies its metadata.
	otherToken := mustLogin(t, handler, "order-triage-other@example.com", "secret123")
	var denied model.SchemaCatalogSearchResponse
	mustPGBody(t, doBearer(t, handler, http.MethodGet, fmt.Sprintf("/query-schema-search?q=order_id&environmentId=%d", envID), otherToken), 200, &denied)
	for _, result := range denied.Items {
		if result.TargetID == pgID {
			t.Fatal("disabled connection leaked metadata")
		}
	}
	mustPGError(t, doBearer(t, handler, http.MethodGet, fmt.Sprintf("/query-targets/%d/redis/keys?pattern=demo%%3Aorder%%3Aretry%%3A%%2A", redisID), otherToken), 403, "query_not_allowed")
	mustPGError(t, doBearerWithBody(t, handler, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", mongoID), otherToken, `{"statement":"db.shipment_events.find({\"orderNo\":101})"}`), 403, "query_not_allowed")
	t.Log("PASS order 101 triage: SQL → Redis → MongoDB, associated audits and controlled access refusals")
}

func setupOrderTriageStores(t *testing.T, db *sql.DB, envID, editor uint64) (redisID, mongoID uint64, redisManifest, mongoManifest string) {
	t.Helper()
	ctx := t.Context()
	resources := mysql.NewResourceRepository(db)
	createTarget := func(engine, name, address string) uint64 {
		t.Helper()
		target, err := resources.CreateResource(ctx, model.ResourceCreateInput{ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: engine, Name: strings.ToLower(t.Name()) + "-" + engine, DisplayName: name, EnvironmentID: envID, OwnerID: ownerDBA, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Origin: model.ResourceOriginManual, Labels: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		host, portString, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatal(err)
		}
		port, err := strconv.Atoi(portString)
		if err != nil {
			t.Fatal(err)
		}
		if err := resources.UpsertDatabaseInstanceProfile(ctx, target.ID, engine, "fixture", host, port, "primary"); err != nil {
			t.Fatal(err)
		}
		return target.ID
	}
	manifest := func(kind string, id uint64, address, ref, ca string, options map[string]any) string {
		t.Helper()
		payload := map[string]any{"targetId": id, "environment": "Development", "address": address, "user": "reader", "credentialRef": ref, "caPem": ca, "users": []uint64{editor}}
		for k, v := range options {
			payload[k] = v
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), kind+".json")
		if err := os.WriteFile(path, encoded, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	redisAddr, redisAdminSecret, redisReaderSecret, redisCA, redisTLS := startRedisFixture(t)
	seedCtx, stopSeed := context.WithTimeout(ctx, 10*time.Second)
	defer stopSeed()
	redis, err := dialRedisFixture(seedCtx, redisAddr, "fixture", redisAdminSecret, redisTLS)
	if err != nil {
		t.Fatal(err)
	}
	defer redis.Close()
	for _, args := range [][]string{{"ACL", "SETUSER", "reader", "+scan"}, {"SET", "demo:order:retry:101", "retrying"}, {"SET", "demo:private:101", "protected"}} {
		if err := redis.expect("+OK", args...); err != nil {
			t.Fatal(err)
		}
	}
	redisID = createTarget("redis", "Fixture Order Retry", redisAddr)
	seedCredentialRow(t, db, redisID, "redis", "M3_ORDER_REDIS", true, string(model.QueryEnvPolicyNonProdOnly))
	redisDSN := url.URL{Scheme: "rediss", Host: redisAddr, User: url.UserPassword("reader", redisReaderSecret), Path: "/0"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M3_ORDER_REDIS", redisDSN.String())
	redisManifest = manifest("redis", redisID, redisAddr, "M3_ORDER_REDIS", redisCA, map[string]any{"keys": map[string]string{"demo:order:retry:101": "raw_copy_allowed"}, "searchPrefixes": []string{"demo:order:retry:"}})

	mongoAddr, mongoRootSecret, mongoCA, mongoTLS := startMongoWorksheetFixture(t)
	mongoClient := mongoFixtureClient(t, mongoAddr, "root", mongoRootSecret, "admin", mongoTLS)
	eventsDB := mongoClient.Database("order_triage")
	events := eventsDB.Collection("shipment_events")
	mongoSecret := mongoRandomSecret(t, 12)
	role := bson.D{{Key: "role", Value: "shipmentReader"}, {Key: "db", Value: "order_triage"}}
	privilege := bson.D{{Key: "resource", Value: bson.D{{Key: "db", Value: "order_triage"}, {Key: "collection", Value: "shipment_events"}}}, {Key: "actions", Value: bson.A{"find"}}}
	if err := eventsDB.RunCommand(ctx, bson.D{{Key: "createRole", Value: "shipmentReader"}, {Key: "privileges", Value: bson.A{privilege}}, {Key: "roles", Value: bson.A{}}}).Err(); err != nil {
		t.Fatal(err)
	}
	if err := eventsDB.RunCommand(ctx, bson.D{{Key: "createUser", Value: "reader"}, {Key: "pwd", Value: mongoSecret}, {Key: "roles", Value: bson.A{role}}}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := events.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "orderNo", Value: 1}, {Key: "_id", Value: 1}}}); err != nil {
		t.Fatal(err)
	}
	var docs []any
	for i := 1; i <= 12; i++ {
		code := "retrying"
		if i == 11 {
			code = "carrier_timeout"
		}
		docs = append(docs, bson.M{"_id": i, "orderNo": 101, "error": bson.M{"code": code, "private": "protected"}})
	}
	if _, err := events.InsertMany(ctx, docs); err != nil {
		t.Fatal(err)
	}
	mongoID = createTarget("mongodb", "Fixture Shipment Events", mongoAddr)
	seedCredentialRow(t, db, mongoID, "mongodb", "M3_ORDER_MONGO", true, string(model.QueryEnvPolicyNonProdOnly))
	mongoDSN := url.URL{Scheme: "mongodb", Host: mongoAddr, User: url.UserPassword("reader", mongoSecret), Path: "/order_triage"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M3_ORDER_MONGO", mongoDSN.String())
	mongoManifest = manifest("mongo", mongoID, mongoAddr, "M3_ORDER_MONGO", mongoCA, map[string]any{"database": "order_triage", "collections": map[string]map[string]string{"shipment_events": {"_id": "raw_copy_allowed", "orderNo": "raw_copy_allowed", "error.code": "raw_copy_allowed"}}})

	return redisID, mongoID, redisManifest, mongoManifest
}
