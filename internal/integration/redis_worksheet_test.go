//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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
	"github.com/fan/controlhub/internal/service"
)

func TestRedisWorksheetHTTP(t *testing.T) {
	db := setupTestDB(t)
	ctx := t.Context()
	address, adminSecret, readSecret, ca, tlsConfig := startRedisFixture(t)
	seedCtx, cancelSeed := context.WithTimeout(ctx, 20*time.Second)
	defer cancelSeed()
	redis, err := dialRedisFixture(seedCtx, address, "fixture", adminSecret, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = redis.Close() })
	const hashKey = "demo:order:101"
	const key1, key2 = "demo:order:note:101", "demo:order:note:102"
	for key, value := range map[string]string{key1: "fixture-open", key2: "fixture-shipped", "demo:order:empty": "", "demo:order:masked": "fixture-mask-secret", "demo:order:large": strings.Repeat("x", 4096), "demo:order:binary": "\xff", "demo:private:101": "fixture-private"} {
		if err := redis.expect("+OK", "SET", key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := redis.expect(":7", "HSET", hashKey,
		"status", "open", "region", "cn-east", "empty", "", "masked", "fixture-mask-secret",
		"large", strings.Repeat("x", 4096), "binary", "\xff", "secret", "fixture-private"); err != nil {
		t.Fatal(err)
	}
	if err := redis.expect("+OK", "SET", "demo:order:expiring", "never-echo-this-value", "EX", "600"); err != nil {
		t.Fatal(err)
	}
	reader, err := dialRedisFixture(seedCtx, address, "reader", readSecret, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"GETRANGE", "demo:private:101", "0", "3"}, {"SET", key1, "changed"}, {"HSET", hashKey, "status", "x"}, {"HGETALL", hashKey}, {"HGET", "demo:private:101", "status"}, {"TYPE", "demo:private:101"}, {"TTL", "demo:private:101"}, {"EXPIRE", key1, "600"}, {"SELECT", "1"}, {"SCAN", "0"}} {
		if reply, err := reader.command(args...); err != nil || !strings.HasPrefix(reply, "-NOPERM ") {
			t.Fatal("Redis reader ACL did not refuse", args[0], err)
		}
	}
	reader.Close()
	if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "+scan"); err != nil {
		t.Fatal(err)
	}
	if err := redis.expect("+OK", "SET", "demo:order:discovered:101", "fixture-discovery-only"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 64; i++ {
		if err := redis.expect("+OK", "SET", fmt.Sprintf("demo:order:scan-limit:%03d", i), "fixture"); err != nil {
			t.Fatal(err)
		}
	}

	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	resources := mysql.NewResourceRepository(db)
	target, err := resources.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis", Name: "redis-worksheet-fixture", DisplayName: "Redis Worksheet Fixture",
		EnvironmentID: envStaging, OwnerID: ownerDBA, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resources.UpsertDatabaseInstanceProfile(ctx, target.ID, "redis", "8.10.3", host, port, "primary"); err != nil {
		t.Fatal(err)
	}
	const email = "redis-worksheet-editor@example.com"
	user := insertAuthzTestUser(t, db, email, "editor")
	other := insertAuthzTestUser(t, db, "redis-worksheet-other@example.com", "editor")
	admin := insertAuthzTestUser(t, db, "redis-worksheet-admin@example.com", "admin")
	t.Cleanup(func() {
		for _, id := range []uint64{user, other, admin} {
			deleteAuthzTestUser(t, db, id)
		}
	})

	raw := model.ResultDisclosureRawCopyAllowed
	// keys and hashFields never authorize each other: demo:order:101 is approved
	// for GET only so the statement can reach Redis and hit WRONGTYPE.
	keys := map[string]model.ResultDisclosureMode{hashKey: raw, key1: raw, key2: raw, "demo:order:empty": raw, "demo:order:missing": raw, "demo:order:large": raw, "demo:order:binary": raw, "demo:order:masked": model.ResultDisclosureMaskedNoCopy}
	hashFields := map[string]map[string]model.ResultDisclosureMode{
		hashKey: {"status": raw, "region": raw, "empty": raw, "missing": raw, "large": raw, "binary": raw, "masked": model.ResultDisclosureMaskedNoCopy},
		key1:    {"status": raw},
	}
	// TYPE and TTL disclose key existence and expiry themselves, so they carry
	// their own explicit allowlist; keys and hashFields never imply metadata.
	metadataKeys := []string{hashKey, key1, "demo:order:missing", "demo:order:expiring"}
	manifestPath := filepath.Join(t.TempDir(), "active.json")
	// Generous Run limits keep this test about disclosure and evidence; the
	// limiting behavior itself is covered by TestRedisWorksheetLimitsHTTP.
	manifest := map[string]any{"targetId": target.ID, "address": address, "environment": "Staging", "user": "reader", "credentialRef": "REDIS_WORKSHEET_FIXTURE", "caPem": ca, "users": []uint64{user}, "searchPrefixes": []string{"demo:order:"}, "keys": keys, "hashFields": hashFields, "metadataKeys": metadataKeys,
		"limits": map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 600}}
	publish := func() error {
		contents, err := json.Marshal(manifest)
		if err != nil {
			return err
		}
		next := manifestPath + ".next"
		if err := os.WriteFile(next, contents, 0600); err != nil {
			return err
		}
		return os.Rename(next, manifestPath)
	}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	dsn := url.URL{Scheme: "rediss", Host: address, User: url.UserPassword("reader", readSecret), Path: "/0"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_WORKSHEET_FIXTURE", dsn.String())
	t.Setenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG", manifestPath)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	// Wire just the tested feature against the disposable database.
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, RedisWorksheetPath: cfg.RedisWorksheetPath})
	h := api.NewRouter(deps)
	bearer := mustLogin(t, h, email, "secret123")
	otherBearer := mustLogin(t, h, "redis-worksheet-other@example.com", "secret123")
	adminBearer := mustLogin(t, h, "redis-worksheet-admin@example.com", "secret123")
	path := fmt.Sprintf("/query-targets/%d", target.ID)
	const cred = `{"credentialRef":"REDIS_WORKSHEET_FIXTURE","enabled":true,"environmentPolicy":"non_prod_only"}`
	put := func(body string, status int) {
		t.Helper()
		r := doBearerWithBody(t, h, "PUT", path+"/credential", adminBearer, body)
		if r.Code != status {
			t.Fatalf("credential setup %d, want %d: %s", r.Code, status, r.Body)
		}
	}
	put(strings.Replace(cred, "non_prod_only", "all_environments", 1), 400)
	put(cred, 200)
	t.Run("bounded key search has separate authority and audit", func(t *testing.T) {
		search := func(tok, pattern string) *httptest.ResponseRecorder {
			return doBearer(t, h, "GET", path+"/redis/keys?"+url.Values{"pattern": {pattern}}.Encode(), tok)
		}
		before := countWhere(t, db, "SELECT COUNT(*) FROM query_executions WHERE target_resource_id=?", target.ID)
		var result service.RedisKeySearchResult
		mustPGBody(t, search(bearer, "demo:order:note:*"), 200, &result)
		if result.Truncated || !slices.Equal(result.Keys, []string{key1, key2}) {
			t.Fatalf("unexpected matches %+v", result)
		}
		mustPGBody(t, search(bearer, "demo:order:scan-limit:*"), 200, &result)
		if !result.Truncated || len(result.Keys) != 50 {
			t.Fatalf("missing explicit result bound %+v", result)
		}
		mustPGError(t, search(bearer, "demo:private:*"), 403, "query_not_allowed")
		mustPGError(t, search(otherBearer, "demo:order:*"), 403, "query_not_allowed")
		mustPGError(t, search(bearer, "demo:order:[0-9]*"), 400, "validation_failed")
		if got := countWhere(t, db, "SELECT COUNT(*) FROM query_executions WHERE target_resource_id=?", target.ID); got != before {
			t.Fatalf("schema search wrote an execution: %d -> %d", before, got)
		}
		if got := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.schema.redis_keys.searched' AND result='success'", target.ID, user); got != 2 {
			t.Fatalf("expected two attributed discovery events, got %d", got)
		}
		if got := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND event_type='query.schema.redis_keys.searched' AND result='rejected'", target.ID); got != 3 {
			t.Fatalf("expected three audited search refusals, got %d", got)
		}
		t.Run("revocation and audit failure withhold names", func(t *testing.T) {
			prefixes := manifest["searchPrefixes"]
			delete(manifest, "searchPrefixes")
			if err := publish(); err != nil {
				t.Fatal(err)
			}
			mustPGError(t, search(bearer, "demo:order:note:*"), 403, "query_not_allowed")
			manifest["searchPrefixes"] = prefixes
			if err := publish(); err != nil {
				t.Fatal(err)
			}
			mustExec(t, db, fmt.Sprintf(`CREATE TRIGGER redis_search_audit_failure BEFORE INSERT ON audit_events FOR EACH ROW BEGIN IF NEW.target_resource_id = %d AND NEW.event_type = 'query.schema.redis_keys.searched' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'fixture search audit failure'; END IF; END`, target.ID))
			t.Cleanup(func() { mustExec(t, db, "DROP TRIGGER IF EXISTS redis_search_audit_failure") })
			reply := search(bearer, "demo:order:note:*")
			mustPGError(t, reply, 502, "query_backend_error")
			if strings.Contains(reply.Body.String(), "demo:order:") {
				t.Fatal("audit failure leaked key names")
			}
		})
		t.Run("discovery and Run share admission", func(t *testing.T) {
			limits := manifest["limits"]
			t.Cleanup(func() {
				manifest["limits"] = limits
				if err := publish(); err != nil {
					t.Error(err)
				}
			})
			manifest["limits"] = map[string]any{"runsPerMinutePerUser": 1}
			if err := publish(); err != nil {
				t.Fatal(err)
			}
			limited, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, RedisWorksheetPath: cfg.RedisWorksheetPath})
			router := api.NewRouter(limited)
			mustPGError(t, doBearer(t, router, "GET", path+"/redis/keys?pattern=demo%3Aprivate%3A%2A", bearer), 403, "query_not_allowed")
			mustPGBody(t, doBearer(t, router, "GET", path+"/redis/keys?pattern=demo%3Aorder%3Anote%3A%2A", bearer), 200, nil)
			mustPGError(t, doBearerWithBody(t, router, "POST", path+"/execute", bearer, `{"statement":"GET demo:order:note:101"}`), 429, "query_rate_limited")
		})
		mustPGError(t, doBearerWithBody(t, h, "POST", path+"/execute", bearer, `{"statement":"GET demo:order:discovered:101"}`), 403, "query_result_disclosure_blocked")
	})
	assertTarget := func(handler http.Handler, token string, run bool) {
		t.Helper()
		r := doBearer(t, handler, "GET", fmt.Sprintf("/query-targets?targetId=%d", target.ID), token)
		var list model.QueryTargetListResponse
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &list) != nil || len(list.Items) != 1 {
			t.Fatalf("Redis target discovery failed: %d %s", r.Code, r.Body)
		}
		item := list.Items[0]
		a := item.AvailableActions
		if a.Run != run || a.Export || a.Explain || a.SaveSheet || item.Capability.EditorMode != "redis" {
			t.Fatalf("unexpected Redis target actions: %+v", a)
		}
		if !run {
			if len(item.SchemaPreview) != 0 {
				t.Fatal("Redis object list did not honor approval")
			}
			return
		}
		wantKeys := len(keys)
		for key := range hashFields {
			if _, dup := keys[key]; !dup {
				wantKeys++
			}
		}
		for _, key := range metadataKeys {
			_, dup := keys[key]
			if _, ok := hashFields[key]; ok {
				dup = true
			}
			if !dup {
				wantKeys++
			}
		}
		if len(item.SchemaPreview) != wantKeys || item.SchemaPreview[0].Name != hashKey || item.SchemaPreview[0].Kind != "redis_key" {
			t.Fatal("Redis object list did not honor approval")
		}
		wantChildren := map[string][]string{hashKey: {"binary", "empty", "large", "masked", "missing", "region", "status"}, key1: {"status"}}
		for _, node := range item.SchemaPreview {
			want, approved := wantChildren[node.Name]
			var got []string
			for _, child := range node.Children {
				if child.Kind != "redis_hash_field" {
					t.Fatalf("unexpected Redis object child kind: %+v", child)
				}
				got = append(got, child.Name)
			}
			if !slices.Equal(got, want) || (!approved && len(got) != 0) {
				t.Fatalf("Redis hash field list for %s: %v", node.Name, got)
			}
		}
	}
	assertTarget(h, bearer, true)
	assertTarget(h, otherBearer, false)
	off, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret})
	closed := api.NewRouter(off)
	assertTarget(closed, bearer, false)
	run := func(handler http.Handler, token string, request model.QueryExecuteRequest, status int, code string) model.QueryExecuteResponse {
		t.Helper()
		body, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		r := doBearerWithBody(t, handler, "POST", path+"/execute", token, string(body))
		if r.Code != status {
			t.Fatalf("Redis Run %d, want %d: %s", r.Code, status, r.Body)
		}
		var out model.QueryExecuteResponse
		if status == 200 {
			if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ExecutionID == 0 || out.Engine != "redis" || len(out.Rows) != 1 || len(out.Rows[0]) != 1 || len(out.Columns) != 1 || out.Pagination != nil ||
				len(out.CellTruncated) != 1 || len(out.CellTruncated[0]) != 1 || out.CellTruncated[0][0] {
				t.Fatalf("unexpected Redis result contract: %s", r.Body)
			}
		} else if !strings.Contains(r.Body.String(), `"error":"`+code+`"`) || strings.Contains(r.Body.String(), `"rows"`) || strings.Contains(r.Body.String(), "demo:") || strings.Contains(r.Body.String(), "fixture-") {
			t.Fatalf("unexpected Redis error contract: %s", r.Body)
		}
		return out
	}
	request := func(command string) model.QueryExecuteRequest { return model.QueryExecuteRequest{Statement: command} }
	run(closed, bearer, request("GET "+key1), 403, "query_not_allowed")
	run(h, otherBearer, request("GET "+key1), 403, "query_not_allowed")
	for _, tc := range []struct {
		key   string
		value any
	}{{key1, "fixture-open"}, {key2, "fixture-shipped"}, {"demo:order:empty", ""}, {"demo:order:missing", nil}, {"demo:order:masked", "[MASKED]"}} {
		result := run(h, bearer, request("get\t"+tc.key+"\n"), 200, "")
		if result.Rows[0][0] != tc.value || (result.Columns[0].CopyAllowed != (tc.value != "[MASKED]")) {
			t.Fatal("unexpected Redis value or disclosure")
		}
	}
	for _, tc := range []struct {
		field string
		value any
	}{{"status", "open"}, {"region", "cn-east"}, {"empty", ""}, {"missing", nil}, {"masked", "[MASKED]"}} {
		result := run(h, bearer, request("hget\t"+hashKey+"\t"+tc.field+"\n"), 200, "")
		if result.Rows[0][0] != tc.value || (result.Columns[0].CopyAllowed != (tc.value != "[MASKED]")) {
			t.Fatal("unexpected Redis hash field value or disclosure")
		}
	}
	for _, tc := range []struct {
		statement, column, databaseType, value string
	}{
		{"type\t" + hashKey, "type", "string", "hash"},
		{"TYPE " + key1, "type", "string", "string"},
		{"TYPE demo:order:missing", "type", "string", "none"},
		{"TTL " + key1, "ttl_seconds", "integer", "-1"},
		{"TTL demo:order:missing", "ttl_seconds", "integer", "-2"},
	} {
		result := run(h, bearer, request(tc.statement+"\n"), 200, "")
		column := result.Columns[0]
		if result.Rows[0][0] != tc.value || column.Name != tc.column || column.DatabaseType != tc.databaseType || !column.CopyAllowed || column.Nullable {
			t.Fatalf("unexpected Redis metadata result for %q: %+v -> %v", tc.statement, column, result.Rows[0][0])
		}
	}
	expiring := run(h, bearer, request("TTL demo:order:expiring"), 200, "")
	seconds, ok := expiring.Rows[0][0].(string)
	parsed, parseErr := strconv.ParseInt(seconds, 10, 64)
	if !ok || parseErr != nil || parsed < 0 || parsed > 600 {
		t.Fatalf("unexpected Redis TTL value for expiring key: %v", expiring.Rows[0][0])
	}
	for _, statement := range []string{"GET demo:order:large", "GET demo:order:binary", "GET " + hashKey, "SET " + key1 + " changed", "GET " + key1 + "\nGET " + key2,
		"HGET " + hashKey + " large", "HGET " + hashKey + " binary", "HGET " + key1 + " status",
		"HSET " + hashKey + " status x", "HGETALL " + hashKey, "HGET " + hashKey + " status\nHGET " + hashKey + " region", "HGET " + hashKey,
		"TYPE demo:order:*", "TTL " + key1 + " field", "TYPE " + key1 + "\nTTL " + key1, "PTTL " + key1, "EXPIRE " + key1 + " 600"} {
		run(h, bearer, request(statement), 400, "validation_failed")
	}
	run(h, bearer, request("GET demo:private:101"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("HGET "+hashKey+" secret"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("HGET demo:private:101 status"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("TYPE "+key2), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("TTL demo:order:masked"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("TYPE demo:private:101"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("TTL demo:private:101"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("GET demo:order:expiring"), 403, "query_result_disclosure_blocked")
	run(h, bearer, request("HGET demo:order:expiring status"), 403, "query_result_disclosure_blocked")
	run(h, bearer, model.QueryExecuteRequest{Statement: "GET " + key1, Database: "1"}, 400, "validation_failed")
	run(h, bearer, model.QueryExecuteRequest{Statement: "GET " + key1, Pagination: &model.QueryExecutePaginationRequest{Page: 1, PageSize: 5}}, 400, "validation_failed")

	bad := dsn
	bad.Path = "/1"
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_WORKSHEET_FIXTURE", bad.String())
	assertTarget(h, bearer, false)
	run(h, bearer, request("GET "+key1), 403, "query_not_allowed")
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_WORKSHEET_FIXTURE", dsn.String())
	put(strings.Replace(cred, `"enabled":true`, `"enabled":false`, 1), 200)
	assertTarget(h, bearer, false)
	run(h, bearer, request("GET "+key1), 403, "query_not_allowed")
	put(cred, 200)
	if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "resetkeys", "%R~demo:other:*"); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("GET "+key1), 403, "query_not_allowed")
	run(h, bearer, request("HGET "+hashKey+" status"), 403, "query_not_allowed")
	run(h, bearer, request("TYPE "+key1), 403, "query_not_allowed")
	run(h, bearer, request("TTL "+key1), 403, "query_not_allowed")
	if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "resetkeys", "%R~demo:order:*"); err != nil {
		t.Fatal(err)
	}

	if err := redis.expect("+OK", "CLIENT", "PAUSE", "3000", "ALL"); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("GET "+key1), 408, "query_timeout")
	if err := redis.expect("+OK", "CLIENT", "UNPAUSE"); err != nil {
		t.Fatal(err)
	}

	setKey := func(allow bool) error {
		if allow {
			keys[key1] = raw
		} else {
			delete(keys, key1)
		}
		return publish()
	}
	if err := setKey(false); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("GET "+key1), 403, "query_result_disclosure_blocked")
	if err := setKey(true); err != nil {
		t.Fatal(err)
	}
	delete(hashFields[hashKey], "status")
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("HGET "+hashKey+" status"), 403, "query_result_disclosure_blocked")
	hashFields[hashKey]["status"] = raw
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	manifest["users"] = []uint64{}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("HGET "+hashKey+" status"), 403, "query_not_allowed")
	manifest["users"] = []uint64{user}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	result := run(h, bearer, request("HGET "+hashKey+" status"), 200, "")
	if result.Rows[0][0] != "open" {
		t.Fatal("restored hash field approval did not run")
	}

	delete(manifest, "metadataKeys")
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("TTL "+key1), 403, "query_result_disclosure_blocked")
	if result = run(h, bearer, request("GET "+key1), 200, ""); result.Rows[0][0] != "fixture-open" {
		t.Fatal("metadata revoke changed value approvals")
	}
	manifest["metadataKeys"] = metadataKeys
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if result = run(h, bearer, request("TTL "+key1), 200, ""); result.Rows[0][0] != "-1" {
		t.Fatal("restored metadata approval did not run")
	}

	dropTrigger := func() error {
		_, err := db.Exec(`DROP TRIGGER IF EXISTS redis_worksheet_audit_failure`)
		return err
	}
	breakAudit := func() error {
		_, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER redis_worksheet_audit_failure BEFORE INSERT ON audit_events FOR EACH ROW BEGIN IF NEW.target_resource_id = %d AND NEW.event_type = 'query.executed' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'fixture audit failure'; END IF; END`, target.ID))
		return err
	}
	t.Cleanup(func() {
		if err := dropTrigger(); err != nil {
			t.Error(err)
		}
	})
	countPair := func() int {
		t.Helper()
		var hCount, aCount int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM query_executions WHERE target_resource_id=?),(SELECT count(*) FROM audit_events WHERE target_resource_id=? AND event_type='query.executed')`, target.ID, target.ID).Scan(&hCount, &aCount); err != nil || hCount != aCount {
			t.Fatalf("Redis evidence mismatch: history=%d audit=%d err=%v", hCount, aCount, err)
		}
		return hCount
	}
	before := countPair()
	if err := breakAudit(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, request("GET "+key1), 502, "query_backend_error")
	run(h, bearer, request("HGET "+hashKey+" status"), 502, "query_backend_error")
	run(h, bearer, request("TTL "+key1), 502, "query_backend_error")
	if countPair() != before {
		t.Fatal("audit refusal left partial Redis evidence")
	}
	if err := dropTrigger(); err != nil {
		t.Fatal(err)
	}

	if front := os.Getenv("CONTROLHUB_REDIS_BROWSER_CHECKOUT"); front != "" && !t.Failed() {
		controlSecret := fmt.Sprintf("%x", randomRedisFixtureSecret(t))
		mux := http.NewServeMux()
		mux.HandleFunc("POST /redis-fixture/{action}", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Fixture-Control") != controlSecret {
				http.NotFound(w, r)
				return
			}
			var err error
			switch r.PathValue("action") {
			case "revoke":
				delete(hashFields[hashKey], "status")
				err = setKey(false)
			case "restore":
				hashFields[hashKey]["status"] = raw
				err = setKey(true)
			case "break-audit":
				err = breakAudit()
			case "restore-audit":
				err = dropTrigger()
			case "throttle":
				manifest["limits"] = map[string]any{"runsPerMinutePerUser": 1}
				err = publish()
			default:
				http.NotFound(w, r)
				return
			}
			if err != nil {
				http.Error(w, "fixture control failed", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mux.Handle("/", h)
		server := newBrowserTestServer(t, front, mux)
		defer server.Close()
		browserCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(browserCtx, "node", "scripts/e2e/redis-worksheet.mjs", server.URL, strconv.FormatUint(target.ID, 10), email, "type-ttl", "key-search")
		cmd.Dir = front
		cmd.Env = append(os.Environ(), "CONTROLHUB_REDIS_FIXTURE_SECRET="+controlSecret)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("Redis Chromium worksheet: %v", err)
		}
		if countPair() != before+22 {
			t.Fatal("browser Run outcomes did not match Redis evidence")
		}
	}
	var privateEvidence int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND (statement_preview LIKE '%demo:%' OR full_statement IS NOT NULL OR error_message LIKE '%fixture-%' OR statement_digest<>'')`, target.ID).Scan(&privateEvidence); err != nil || privateEvidence != 0 {
		t.Fatalf("Redis persisted protected evidence: %d: %v", privateEvidence, err)
	}
	var unlabeled int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview NOT IN ('Redis GET','Redis HGET','Redis TYPE','Redis TTL') AND NOT (statement_preview='' AND status='rejected' AND error_code='query_not_allowed')`, target.ID).Scan(&unlabeled); err != nil || unlabeled != 0 {
		t.Fatalf("Redis statement previews left the fixed labels: %d: %v", unlabeled, err)
	}
	var hgetRuns int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview='Redis HGET'`, target.ID).Scan(&hgetRuns); err != nil || hgetRuns == 0 {
		t.Fatalf("Redis HGET history rows missing: %d: %v", hgetRuns, err)
	}
	var typeRuns, ttlRuns int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview='Redis TYPE'),(SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview='Redis TTL')`, target.ID, target.ID).Scan(&typeRuns, &ttlRuns); err != nil || typeRuns == 0 || ttlRuns == 0 {
		t.Fatalf("Redis TYPE/TTL history rows missing: type=%d ttl=%d err=%v", typeRuns, ttlRuns, err)
	}
}
