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
		"HSET " + hashKey + " status x", "HGET " + hashKey + " status\nHGET " + hashKey + " region", "HGET " + hashKey,
		"TYPE demo:order:*", "TTL " + key1 + " field", "TYPE " + key1 + "\nTTL " + key1, "PTTL " + key1, "EXPIRE " + key1 + " 600"} {
		run(h, bearer, request(statement), 400, "validation_failed")
	}
	run(h, bearer, request("HGETALL "+hashKey), 403, "query_result_disclosure_blocked")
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
		// Restore generous limits after the browser throttle scenario so
		// subsequent subtests are not left pinned at runsPerMinutePerUser=1.
		manifest["limits"] = map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 600}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("typed collection reads and redacted slowlog", func(t *testing.T) {
		typedUser := insertAuthzTestUser(t, db, "redis-worksheet-typed@example.com", "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, typedUser) })
		typedBearer := mustLogin(t, h, "redis-worksheet-typed@example.com", "secret123")
		prevUsers := manifest["users"]
		manifest["users"] = []uint64{user, typedUser}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			manifest["users"] = prevUsers
			_ = publish()
		})
		const (
			listKey    = "demo:order:list:1"
			listMasked = "demo:order:list:masked"
			listLarge  = "demo:order:list:large"
			hashWide   = "demo:order:hash:wide"
			hashMasked = "demo:order:hash:masked"
			setWide    = "demo:order:set:wide"
			setMasked  = "demo:order:set:masked"
			zsetKey    = "demo:order:zset:1"
			zsetMasked = "demo:order:zset:masked"
		)
		if err := redis.expect(":3", "RPUSH", listKey, "step-1", "step-2", "step-3"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "RPUSH", listMasked, "fixture-list-secret"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "RPUSH", listLarge, strings.Repeat("x", 2048)); err != nil {
			t.Fatal(err)
		}
		hArgs := make([]string, 0, 1+1+55*2)
		hArgs = append(hArgs, "HSET", hashWide)
		for i := 0; i < 55; i++ {
			hArgs = append(hArgs, fmt.Sprintf("f%02d", i), fmt.Sprintf("v%02d", i))
		}
		if err := redis.expect(":55", hArgs...); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "HSET", hashMasked, "email", "fixture-hash-secret"); err != nil {
			t.Fatal(err)
		}
		sArgs := make([]string, 0, 2+55)
		sArgs = append(sArgs, "SADD", setWide)
		for i := 0; i < 55; i++ {
			sArgs = append(sArgs, fmt.Sprintf("m%02d", i))
		}
		if err := redis.expect(":55", sArgs...); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "SADD", setMasked, "fixture-set-secret"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":3", "ZADD", zsetKey, "10.5", "alice", "20", "bob", "42.25", "carol"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "ZADD", zsetMasked, "1", "fixture-zset-secret"); err != nil {
			t.Fatal(err)
		}

		// Fail-closed before approvals are added.
		runMulti := func(command string, wantStatus int, wantCode string) (model.QueryExecuteResponse, string) {
			t.Helper()
			body, err := json.Marshal(model.QueryExecuteRequest{Statement: command})
			if err != nil {
				t.Fatal(err)
			}
			r := doBearerWithBody(t, h, "POST", path+"/execute", typedBearer, string(body))
			if r.Code != wantStatus {
				t.Fatalf("%q status=%d want=%d body=%s", command, r.Code, wantStatus, r.Body.String())
			}
			var out model.QueryExecuteResponse
			if wantStatus == 200 {
				if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ExecutionID == 0 || out.Engine != "redis" || len(out.CellTruncated) != len(out.Rows) {
					t.Fatalf("unexpected multi-row Redis result contract for %q: %s", command, r.Body.String())
				}
			} else if !strings.Contains(r.Body.String(), `"error":"`+wantCode+`"`) || strings.Contains(r.Body.String(), `"rows"`) {
				t.Fatalf("unexpected error contract for %q: %s", command, r.Body.String())
			}
			return out, r.Body.String()
		}

		runMulti("SLOWLOG GET 5", 403, "query_not_allowed")
		runMulti("LRANGE "+listKey+" 0 5", 403, "query_result_disclosure_blocked")
		runMulti("HGETALL "+hashWide, 403, "query_result_disclosure_blocked")
		runMulti("SMEMBERS "+setWide, 403, "query_result_disclosure_blocked")
		runMulti("ZRANGE "+zsetKey+" 0 5", 403, "query_result_disclosure_blocked")

		// Grant ONLY +lrange +hscan +sscan +zrange +slowlog|get (deliberately
		// NOT +hgetall, NOT +smembers, NOT +slowlog|reset) to prove on real
		// Redis that HGETALL uses HSCAN and SMEMBERS uses SSCAN.
		if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "+lrange", "+hscan", "+sscan", "+zrange", "+slowlog|get"); err != nil {
			t.Fatal(err)
		}
		manifest["listKeys"] = map[string]model.ResultDisclosureMode{listKey: raw, listMasked: model.ResultDisclosureMaskedNoCopy, listLarge: raw}
		manifest["hashKeys"] = map[string]model.ResultDisclosureMode{hashWide: raw, hashMasked: model.ResultDisclosureMaskedNoCopy}
		manifest["setKeys"] = map[string]model.ResultDisclosureMode{setWide: raw, setMasked: model.ResultDisclosureMaskedNoCopy}
		manifest["zsetKeys"] = map[string]model.ResultDisclosureMode{zsetKey: raw, zsetMasked: model.ResultDisclosureMaskedNoCopy}
		manifest["allowSlowlog"] = true
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			delete(manifest, "listKeys")
			delete(manifest, "hashKeys")
			delete(manifest, "setKeys")
			delete(manifest, "zsetKeys")
			delete(manifest, "allowSlowlog")
			_ = publish()
		})

		// Objects browser surfaces approved typed keys.
		listed := doBearer(t, h, "GET", fmt.Sprintf("/query-targets?targetId=%d", target.ID), typedBearer)
		var listResp model.QueryTargetListResponse
		if listed.Code != 200 || json.Unmarshal(listed.Body.Bytes(), &listResp) != nil || len(listResp.Items) != 1 {
			t.Fatalf("discovery failed: %d %s", listed.Code, listed.Body.String())
		}
		objectNames := make([]string, 0, len(listResp.Items[0].SchemaPreview))
		for _, node := range listResp.Items[0].SchemaPreview {
			objectNames = append(objectNames, node.Name)
		}
		for _, expected := range []string{listKey, hashWide, setWide, zsetKey} {
			if !slices.Contains(objectNames, expected) {
				t.Fatalf("typed key %q missing from Objects browser: %v", expected, objectNames)
			}
		}

		// LRANGE: raw, masked, oversized, invalid span.
		lr, _ := runMulti("LRANGE "+listKey+" 0 2", 200, "")
		if len(lr.Rows) != 3 || lr.Columns[0].Name != "index" || lr.Columns[1].Name != "value" || lr.Rows[0][0] != "0" || lr.Rows[0][1] != "step-1" || lr.Rows[2][0] != "2" || lr.Rows[2][1] != "step-3" {
			t.Fatalf("unexpected LRANGE result: %+v", lr)
		}
		lrMasked, lrMaskedBody := runMulti("LRANGE "+listMasked+" 0 2", 200, "")
		if len(lrMasked.Rows) != 1 || lrMasked.Rows[0][1] != "[MASKED]" || lrMasked.Columns[1].CopyAllowed || strings.Contains(lrMaskedBody, "fixture-list-secret") {
			t.Fatalf("unexpected masked LRANGE: %+v", lrMasked)
		}
		runMulti("LRANGE "+listLarge+" 0 2", 400, "validation_failed")
		runMulti("LRANGE "+listKey+" 0 50", 400, "validation_failed")
		runMulti("LRANGE "+listKey+" -1 2", 400, "validation_failed")

		// HGETALL via bounded HSCAN: caps 55-field hash at 50 pairs + truncated=true.
		hg, _ := runMulti("HGETALL "+hashWide, 200, "")
		if len(hg.Rows) != 50 || !hg.Truncated || hg.Columns[0].Name != "field" || hg.Columns[1].Name != "value" {
			t.Fatalf("unexpected HGETALL result: rows=%d truncated=%v cols=%+v", len(hg.Rows), hg.Truncated, hg.Columns)
		}
		hgMasked, hgMaskedBody := runMulti("HGETALL "+hashMasked, 200, "")
		if len(hgMasked.Rows) != 1 || hgMasked.Rows[0][0] != "email" || hgMasked.Rows[0][1] != "[MASKED]" || hgMasked.Columns[1].CopyAllowed || strings.Contains(hgMaskedBody, "fixture-hash-secret") {
			t.Fatalf("unexpected masked HGETALL: %+v", hgMasked)
		}

		// SMEMBERS via bounded SSCAN: caps 55-member set at 50 + truncated=true.
		sm, _ := runMulti("SMEMBERS "+setWide, 200, "")
		if len(sm.Rows) != 50 || !sm.Truncated || len(sm.Columns) != 1 || sm.Columns[0].Name != "member" {
			t.Fatalf("unexpected SMEMBERS result: rows=%d truncated=%v cols=%+v", len(sm.Rows), sm.Truncated, sm.Columns)
		}
		smMasked, smMaskedBody := runMulti("SMEMBERS "+setMasked, 200, "")
		if len(smMasked.Rows) != 1 || smMasked.Rows[0][0] != "[MASKED]" || smMasked.Columns[0].CopyAllowed || strings.Contains(smMaskedBody, "fixture-set-secret") {
			t.Fatalf("unexpected masked SMEMBERS: %+v", smMasked)
		}

		// ZRANGE without and with WITHSCORES + masked member.
		zr, _ := runMulti("ZRANGE "+zsetKey+" 0 5", 200, "")
		if len(zr.Rows) != 3 || len(zr.Columns) != 2 || zr.Columns[0].Name != "rank" || zr.Columns[1].Name != "member" || zr.Rows[0][1] != "alice" {
			t.Fatalf("unexpected ZRANGE result: %+v", zr)
		}
		zrs, _ := runMulti("zrange "+zsetKey+" 0 5 withscores", 200, "")
		if len(zrs.Rows) != 3 || len(zrs.Columns) != 3 || zrs.Columns[2].Name != "score" || zrs.Rows[0][2] != "10.5" || zrs.Rows[2][2] != "42.25" {
			t.Fatalf("unexpected ZRANGE WITHSCORES result: %+v", zrs)
		}
		zrsMasked, zrsMaskedBody := runMulti("ZRANGE "+zsetMasked+" 0 5 WITHSCORES", 200, "")
		if len(zrsMasked.Rows) != 1 || zrsMasked.Rows[0][1] != "[MASKED]" || zrsMasked.Columns[1].CopyAllowed || zrsMasked.Rows[0][2] != "1" || strings.Contains(zrsMaskedBody, "fixture-zset-secret") {
			t.Fatalf("unexpected masked ZRANGE: %+v", zrsMasked)
		}

		// SLOWLOG GET: log every command and prove keys/secrets are stripped.
		if err := redis.expect("+OK", "CONFIG", "SET", "slowlog-log-slower-than", "0"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect("+OK", "SET", "demo:private:slowsecret", "fixture-slowlog-secret"); err != nil {
			t.Fatal(err)
		}
		sl, slBody := runMulti("SLOWLOG GET 10", 200, "")
		if len(sl.Rows) == 0 || len(sl.Columns) != 4 || sl.Columns[0].Name != "id" || sl.Columns[1].Name != "timestamp_utc" || sl.Columns[2].Name != "duration_us" || sl.Columns[3].Name != "command_name" {
			t.Fatalf("unexpected SLOWLOG contract: %+v", sl)
		}
		for _, leaked := range []string{"demo:private:slowsecret", "fixture-slowlog-secret", "127.0.0.1"} {
			if strings.Contains(slBody, leaked) {
				t.Fatalf("SLOWLOG response leaked %q: %s", leaked, slBody)
			}
		}
		foundSet := false
		for _, row := range sl.Rows {
			if row[3] == "SET" {
				foundSet = true
				if _, err := time.Parse(time.RFC3339, fmt.Sprint(row[1])); err != nil {
					t.Fatalf("invalid RFC3339 timestamp_utc: %v", row[1])
				}
			}
		}
		if !foundSet {
			t.Fatalf("expected SET command_name in SLOWLOG entries: %+v", sl.Rows)
		}
		runMulti("SLOWLOG GET 26", 400, "validation_failed")
		runMulti("SLOWLOG RESET", 400, "validation_failed")

		// Revoking allowSlowlog closes SLOWLOG immediately.
		manifest["allowSlowlog"] = false
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		runMulti("SLOWLOG GET 5", 403, "query_not_allowed")
	})

	t.Run("v1250_tree_browser_and_noperm", func(t *testing.T) {
		// Use a dedicated user so this subtest has a fresh per-user rate-limit
		// bucket even after the Chromium browser throttle scenario drains `user`.
		treeUser := insertAuthzTestUser(t, db, "redis-worksheet-tree@example.com", "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, treeUser) })
		treeBearer := mustLogin(t, h, "redis-worksheet-tree@example.com", "secret123")
		prevUsers := manifest["users"]
		manifest["users"] = []uint64{user, treeUser}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			manifest["users"] = prevUsers
			_ = publish()
		})

		treeGet := func(tok string, vals url.Values) *httptest.ResponseRecorder {
			vals.Set("mode", "tree")
			return doBearer(t, h, http.MethodGet, path+"/redis/keys?"+vals.Encode(), tok)
		}

		// 1. Empty prefix synthesizes scope-safe virtual root folder (never SCAN *).
		rootRec := treeGet(treeBearer, url.Values{})
		if rootRec.Code != http.StatusOK {
			t.Fatalf("virtual root = %d body=%s", rootRec.Code, rootRec.Body.String())
		}
		var rootRes service.RedisKeyTreeResult
		if err := json.Unmarshal(rootRec.Body.Bytes(), &rootRes); err != nil {
			t.Fatalf("decode virtual root: %v", err)
		}
		if rootRes.Mode != "tree" || rootRes.Prefix != "" || rootRes.Delimiter != ":" || rootRes.Truncated || rootRes.NextCursor != "0" || len(rootRes.Leaves) != 0 {
			t.Fatalf("unexpected virtual root: %+v", rootRes)
		}
		if len(rootRes.Folders) != 1 || rootRes.Folders[0].Prefix != "demo:" || rootRes.Folders[0].Name != "demo" || !rootRes.Folders[0].Virtual || rootRes.Folders[0].KeyCount != nil {
			t.Fatalf("unexpected virtual root folders: %+v", rootRes.Folders)
		}

		// 2. Intermediate prefix drills into next virtual segment ("demo:order:").
		midRec := treeGet(treeBearer, url.Values{"prefix": {"demo:"}})
		if midRec.Code != http.StatusOK {
			t.Fatalf("mid virtual = %d body=%s", midRec.Code, midRec.Body.String())
		}
		var midRes service.RedisKeyTreeResult
		if err := json.Unmarshal(midRec.Body.Bytes(), &midRes); err != nil {
			t.Fatalf("decode mid virtual: %v", err)
		}
		if len(midRes.Folders) != 1 || midRes.Folders[0].Prefix != "demo:order:" || midRes.Folders[0].Name != "order" || !midRes.Folders[0].Virtual {
			t.Fatalf("unexpected mid virtual folders: %+v", midRes.Folders)
		}

		// 3. Unapproved prefix is rejected with 403 query_not_allowed.
		badRec := treeGet(treeBearer, url.Values{"prefix": {"demo:private:"}})
		if badRec.Code != http.StatusForbidden || !strings.Contains(badRec.Body.String(), `"query_not_allowed"`) {
			t.Fatalf("unapproved prefix = %d body=%s, want 403 query_not_allowed", badRec.Code, badRec.Body.String())
		}

		// 4. Approved prefix runs bounded SCAN + grouping + pipelined TYPE/TTL without echoing values.
		realRec := treeGet(treeBearer, url.Values{"prefix": {"demo:order:"}, "maxKeys": {"100"}})
		if realRec.Code != http.StatusOK {
			t.Fatalf("real tree browse = %d body=%s", realRec.Code, realRec.Body.String())
		}
		for _, secretVal := range []string{"never-echo-this-value", "fixture-mask-secret", "fixture-open", "fixture-private"} {
			if strings.Contains(realRec.Body.String(), secretVal) {
				t.Fatalf("redis tree leaked value %q", secretVal)
			}
		}
		var realRes service.RedisKeyTreeResult
		if err := json.Unmarshal(realRec.Body.Bytes(), &realRes); err != nil {
			t.Fatalf("decode real tree: %v", err)
		}
		if len(realRes.Folders) == 0 || len(realRes.Leaves) == 0 {
			t.Fatalf("expected non-empty folders and leaves: %+v", realRes)
		}
		leafByKey := make(map[string]service.RedisKeyTreeLeaf, len(realRes.Leaves))
		for _, l := range realRes.Leaves {
			leafByKey[l.Key] = l
		}
		if l, ok := leafByKey["demo:order:101"]; !ok || l.Type != "hash" || l.TTLSeconds == nil || *l.TTLSeconds != -1 ||
			!slices.Equal(l.AllowedCommands, []string{"GET", "HGET", "TTL", "TYPE"}) || l.DefaultHashField != "binary" {
			t.Fatalf("unexpected demo:order:101 leaf metadata/authority: %+v", l)
		}
		if l, ok := leafByKey["demo:order:expiring"]; !ok || l.Type != "string" || l.TTLSeconds == nil || *l.TTLSeconds <= 0 || *l.TTLSeconds > 600 ||
			!slices.Equal(l.AllowedCommands, []string{"TTL", "TYPE"}) || l.DefaultHashField != "" {
			t.Fatalf("unexpected demo:order:expiring leaf metadata/authority: %+v", l)
		}
		if l, ok := leafByKey["demo:order:empty"]; !ok || l.Type != "string" ||
			!slices.Equal(l.AllowedCommands, []string{"GET"}) || l.DefaultHashField != "" {
			t.Fatalf("unexpected demo:order:empty leaf metadata/authority: %+v", l)
		}

		// 5. Dirty-socket early stop (maxKeys=5 triggers mid-batch pause & composite cursor)
		// still returns clean pipelined TYPE/TTL and traverses all keys losslessly across pages.
		var (
			pagedCursor    = "0"
			pagedLeaves    = map[string]bool{}
			sawComposite   = false
			pagedTruncated = false
		)
		for step := 0; step < 30; step++ {
			smallRec := treeGet(treeBearer, url.Values{"prefix": {"demo:order:"}, "cursor": {pagedCursor}, "maxKeys": {"5"}})
			if smallRec.Code != http.StatusOK {
				t.Fatalf("small maxKeys tree step %d (cursor=%q) = %d body=%s", step, pagedCursor, smallRec.Code, smallRec.Body.String())
			}
			var smallRes service.RedisKeyTreeResult
			if err := json.Unmarshal(smallRec.Body.Bytes(), &smallRes); err != nil {
				t.Fatalf("decode small tree: %v", err)
			}
			for _, l := range smallRes.Leaves {
				pagedLeaves[l.Key] = true
			}
			if step == 0 {
				pagedTruncated = smallRes.Truncated
			}
			if strings.Contains(smallRes.NextCursor, ":") {
				sawComposite = true
			}
			if !smallRes.Truncated {
				if smallRes.NextCursor != "0" {
					t.Fatalf("final page nextCursor = %q, want 0", smallRes.NextCursor)
				}
				break
			}
			pagedCursor = smallRes.NextCursor
		}
		if !pagedTruncated || !sawComposite {
			t.Fatalf("expected first page truncated=true and composite cursor pagination, got truncated=%v sawComposite=%v", pagedTruncated, sawComposite)
		}
		for _, wantLeaf := range realRes.Leaves {
			if !pagedLeaves[wantLeaf.Key] {
				t.Fatalf("composite-cursor pagination dropped leaf key %q (collected=%v)", wantLeaf.Key, pagedLeaves)
			}
		}

		// 6. Revoking TYPE/TTL from reader ACL degrades gracefully to type="unknown", ttlSeconds=null (never 502).
		if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "-type", "-ttl"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = redis.expect("+OK", "ACL", "SETUSER", "reader", "+type", "+ttl") })
		nopermRec := treeGet(treeBearer, url.Values{"prefix": {"demo:order:"}, "maxKeys": {"100"}})
		if nopermRec.Code != http.StatusOK {
			t.Fatalf("noperm tree browse = %d body=%s, want 200 graceful degradation", nopermRec.Code, nopermRec.Body.String())
		}
		var nopermRes service.RedisKeyTreeResult
		if err := json.Unmarshal(nopermRec.Body.Bytes(), &nopermRes); err != nil {
			t.Fatalf("decode noperm tree: %v", err)
		}
		if len(nopermRes.Leaves) == 0 {
			t.Fatalf("expected leaves even under -NOPERM: %+v", nopermRes)
		}
		for _, l := range nopermRes.Leaves {
			if l.Type != "unknown" || l.TTLSeconds != nil {
				t.Fatalf("expected type=unknown, ttlSeconds=nil under -NOPERM, got %+v", l)
			}
		}
		if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "+type", "+ttl"); err != nil {
			t.Fatal(err)
		}

		// 7. Per-leaf read-only command authority matches exact caller approval across
		// string, field-scoped hash (raw vs masked-only, never HGETALL), whole-key hash,
		// list, set, zset, and unapproved keys (omitted in JSON).
		const authPrefix = "demo:order:treeauth:"
		const (
			authStr        = authPrefix + "str"
			authHashField  = authPrefix + "hashfield"
			authHashMasked = authPrefix + "hashmasked"
			authHashWhole  = authPrefix + "hashwhole"
			authList       = authPrefix + "list"
			authSet        = authPrefix + "set"
			authZSet       = authPrefix + "zset"
			authUnapproved = authPrefix + "unapproved"
		)
		if err := redis.expect("+OK", "SET", authStr, "fixture-auth-str"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":4", "HSET", authHashField, "z_raw", "ok", "a_masked", "fixture-secret-masked", "b_raw", "ok", "unapproved_secret_field", "fixture-secret-unapproved"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":2", "HSET", authHashMasked, "z_masked", "s1", "a_masked", "s2"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "HSET", authHashWhole, "k1", "v1"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "RPUSH", authList, "item-1"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "SADD", authSet, "member-1"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect(":1", "ZADD", authZSet, "1", "zmember-1"); err != nil {
			t.Fatal(err)
		}
		if err := redis.expect("+OK", "SET", authUnapproved, "fixture-unapproved-val"); err != nil {
			t.Fatal(err)
		}

		masked := model.ResultDisclosureMaskedNoCopy
		keys[authStr] = raw
		hashFields[authHashField] = map[string]model.ResultDisclosureMode{"a_masked": masked, "z_raw": raw, "b_raw": raw}
		hashFields[authHashMasked] = map[string]model.ResultDisclosureMode{"z_masked": masked, "a_masked": masked}
		prevMeta := manifest["metadataKeys"]
		manifest["metadataKeys"] = append(append([]string(nil), metadataKeys...), authStr, authHashField)
		manifest["hashKeys"] = map[string]model.ResultDisclosureMode{authHashWhole: raw}
		manifest["listKeys"] = map[string]model.ResultDisclosureMode{authList: raw}
		manifest["setKeys"] = map[string]model.ResultDisclosureMode{authSet: raw}
		manifest["zsetKeys"] = map[string]model.ResultDisclosureMode{authZSet: raw}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			delete(keys, authStr)
			delete(hashFields, authHashField)
			delete(hashFields, authHashMasked)
			manifest["metadataKeys"] = prevMeta
			delete(manifest, "hashKeys")
			delete(manifest, "listKeys")
			delete(manifest, "setKeys")
			delete(manifest, "zsetKeys")
			_ = publish()
		})

		authRec := treeGet(treeBearer, url.Values{"prefix": {authPrefix}, "maxKeys": {"50"}})
		if authRec.Code != http.StatusOK {
			t.Fatalf("treeauth browse = %d body=%s", authRec.Code, authRec.Body.String())
		}
		if strings.Contains(authRec.Body.String(), "unapproved_secret_field") || strings.Contains(authRec.Body.String(), "fixture-unapproved-val") {
			t.Fatalf("treeauth response leaked unapproved field or value: %s", authRec.Body.String())
		}
		var authRes service.RedisKeyTreeResult
		if err := json.Unmarshal(authRec.Body.Bytes(), &authRes); err != nil {
			t.Fatalf("decode treeauth: %v", err)
		}
		authByKey := make(map[string]service.RedisKeyTreeLeaf, len(authRes.Leaves))
		for _, l := range authRes.Leaves {
			authByKey[l.Key] = l
		}
		for _, tc := range []struct {
			key      string
			keyType  string
			cmds     []string
			defField string
		}{
			{key: authStr, keyType: "string", cmds: []string{"GET", "TTL", "TYPE"}},
			{key: authHashField, keyType: "hash", cmds: []string{"HGET", "TTL", "TYPE"}, defField: "b_raw"},
			{key: authHashMasked, keyType: "hash", cmds: []string{"HGET"}, defField: "a_masked"},
			{key: authHashWhole, keyType: "hash", cmds: []string{"HGETALL"}},
			{key: authList, keyType: "list", cmds: []string{"LRANGE"}},
			{key: authSet, keyType: "set", cmds: []string{"SMEMBERS"}},
			{key: authZSet, keyType: "zset", cmds: []string{"ZRANGE"}},
			{key: authUnapproved, keyType: "string", cmds: nil, defField: ""},
		} {
			got, ok := authByKey[tc.key]
			if !ok {
				t.Fatalf("missing expected leaf %q in %+v", tc.key, authRes.Leaves)
			}
			if got.Type != tc.keyType {
				t.Fatalf("%s type = %q, want %q", tc.key, got.Type, tc.keyType)
			}
			if tc.cmds == nil {
				if got.AllowedCommands != nil {
					t.Fatalf("%s AllowedCommands = %#v, want nil", tc.key, got.AllowedCommands)
				}
			} else if !slices.Equal(got.AllowedCommands, tc.cmds) {
				t.Fatalf("%s AllowedCommands = %v, want %v", tc.key, got.AllowedCommands, tc.cmds)
			}
			if got.DefaultHashField != tc.defField {
				t.Fatalf("%s DefaultHashField = %q, want %q", tc.key, got.DefaultHashField, tc.defField)
			}
		}
		// Verify unapproved leaf omits optional authority keys in raw JSON wire payload.
		var rawAuthPayload struct {
			Leaves []map[string]any `json:"leaves"`
		}
		if err := json.Unmarshal(authRec.Body.Bytes(), &rawAuthPayload); err != nil {
			t.Fatalf("decode raw treeauth leaves: %v", err)
		}
		for _, rawLeaf := range rawAuthPayload.Leaves {
			if rawLeaf["key"] == authUnapproved {
				if _, hasCmds := rawLeaf["allowedCommands"]; hasCmds {
					t.Fatalf("unapproved leaf JSON must omit allowedCommands: %+v", rawLeaf)
				}
				if _, hasDef := rawLeaf["defaultHashField"]; hasDef {
					t.Fatalf("unapproved leaf JSON must omit defaultHashField: %+v", rawLeaf)
				}
			}
		}
	})

	var privateEvidence int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND (statement_preview LIKE '%demo:%' OR full_statement IS NOT NULL OR error_message LIKE '%fixture-%' OR statement_digest<>'')`, target.ID).Scan(&privateEvidence); err != nil || privateEvidence != 0 {
		t.Fatalf("Redis persisted protected evidence: %d: %v", privateEvidence, err)
	}
	var unlabeled int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview NOT IN ('Redis GET','Redis HGET','Redis TYPE','Redis TTL','Redis LRANGE','Redis HGETALL','Redis SMEMBERS','Redis ZRANGE','Redis SLOWLOG') AND NOT (statement_preview='' AND status='rejected' AND error_code='query_not_allowed')`, target.ID).Scan(&unlabeled); err != nil || unlabeled != 0 {
		t.Fatalf("Redis statement previews left the fixed labels: %d: %v", unlabeled, err)
	}
	for _, label := range []string{"Redis HGET", "Redis TYPE", "Redis TTL", "Redis LRANGE", "Redis HGETALL", "Redis SMEMBERS", "Redis ZRANGE", "Redis SLOWLOG"} {
		var cnt int
		if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview=?`, target.ID, label).Scan(&cnt); err != nil || cnt == 0 {
			t.Fatalf("Redis history rows missing for %s: count=%d err=%v", label, cnt, err)
		}
	}
}
