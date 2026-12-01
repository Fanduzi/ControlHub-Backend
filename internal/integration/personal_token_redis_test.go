//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
)

// A personally owned token reaches an approved Redis worksheet as its owner:
// discovery lists only approved names, the read is attributed to the token, and
// a token whose owner is not approved sees neither the target nor its keys.
func TestPersonalTokenRedisOwnerApproval(t *testing.T) {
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
	if err := redis.expect("+OK", "ACL", "SETUSER", "reader", "+scan"); err != nil {
		t.Fatal(err)
	}
	const key, value = "demo:order:note:301", "fixture-open"
	if err := redis.expect("+OK", "SET", key, value); err != nil {
		t.Fatal(err)
	}

	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	resources := mysql.NewResourceRepository(db)
	target, err := resources.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "redis", Name: "m5-personal-redis", DisplayName: "Personal Redis Fixture",
		EnvironmentID: envStaging, OwnerID: ownerDBA, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resources.UpsertDatabaseInstanceProfile(ctx, target.ID, "redis", "8.10.3", host, port, "primary"); err != nil {
		t.Fatal(err)
	}

	approved := insertAuthzTestUser(t, db, "m5-redis-owner@example.invalid", "editor")
	other := insertAuthzTestUser(t, db, "m5-redis-other@example.invalid", "editor")
	t.Cleanup(func() {
		deleteAuthzTestUser(t, db, approved)
		deleteAuthzTestUser(t, db, other)
	})

	manifestPath := filepath.Join(t.TempDir(), "active.json")
	manifest := map[string]any{
		"targetId": target.ID, "address": address, "environment": "Staging", "user": "reader",
		"credentialRef": "REDIS_WORKSHEET_FIXTURE", "caPem": ca, "users": []uint64{approved},
		"searchPrefixes": []string{"demo:order:"},
		"keys":           map[string]any{key: "raw_copy_allowed"},
		"limits":         map[string]any{"maxConcurrentRuns": 8, "maxConcurrentRunsPerUser": 2, "runsPerSecond": 20, "runsPerMinutePerUser": 2},
	}
	contents, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, contents, 0600); err != nil {
		t.Fatal(err)
	}
	seedCredentialRow(t, db, target.ID, "redis", "REDIS_WORKSHEET_FIXTURE", true, string(model.QueryEnvPolicyNonProdOnly))
	dsn := url.URL{Scheme: "rediss", Host: address, User: url.UserPassword("reader", readSecret), Path: "/0"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_REDIS_WORKSHEET_FIXTURE", dsn.String())
	t.Setenv("CONTROLHUB_REDIS_WORKSHEET_CONFIG", manifestPath)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")

	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, RedisWorksheetPath: manifestPath, PersonalQueryTokens: true})
	parts.QueryExecutionService.WithPersonalQueryBudget(mysql.NewPersonalQueryBudget(personalBudgetPool(t, 1800000021), 3, 100))
	router := api.NewRouter(deps)

	issue := func(email string) model.MachineCredentialIssue {
		t.Helper()
		login := mustLogin(t, router, email, "secret123")
		r := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", login, `{"name":"M5 Redis owner token","lifetimeDays":1}`)
		var token model.MachineCredentialIssue
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &token) != nil || token.Secret == "" {
			t.Fatal("personal token issuance failed")
		}
		return token
	}
	ownerToken := issue("m5-redis-owner@example.invalid")
	alternateToken := issue("m5-redis-owner@example.invalid")
	otherToken := issue("m5-redis-other@example.invalid")

	discover := func(token string) (model.PersonalQueryTarget, bool) {
		t.Helper()
		r := doBearer(t, router, http.MethodGet, fmt.Sprintf("/query-targets?targetId=%d", target.ID), token)
		var page model.PersonalTargetPage
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &page) != nil {
			t.Fatalf("personal discovery returned %d", r.Code)
		}
		for _, item := range page.Items {
			if item.ResourceID == target.ID {
				return item, true
			}
		}
		return model.PersonalQueryTarget{}, false
	}
	// The owner's approval grants exactly one key and one literal prefix.
	seen, ok := discover(ownerToken.Secret)
	if !ok || seen.Engine != "redis" || len(seen.RedisSearchPrefixes) != 1 || seen.RedisSearchPrefixes[0] != "demo:order:" {
		t.Fatalf("approved owner did not discover the approved Redis capability: %+v", seen)
	}
	if len(seen.SchemaPreview) != 1 || seen.SchemaPreview[0].Name != key {
		t.Fatalf("discovery leaked or dropped approved names: %+v", seen.SchemaPreview)
	}
	if _, ok := discover(otherToken.Secret); ok {
		t.Fatal("an unapproved token discovered the Redis target")
	}

	searchPath := fmt.Sprintf("/query-targets/%d/redis/keys?pattern=demo%%3Aorder%%3A*", target.ID)
	if r := doBearer(t, router, http.MethodGet, searchPath, ownerToken.Secret); r.Code != 200 {
		t.Fatalf("approved owner key search = %d; body=%s", r.Code, r.Body.String())
	}
	if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND actor_user_id IS NULL AND target_resource_id=? AND event_type='query.schema.redis_keys.searched' AND result='success'`, ownerToken.Principal.ID, target.ID) != 1 {
		t.Fatal("key search did not write a machine audit")
	}
	if countWhere(t, db, `SELECT COUNT(*) FROM personal_query_reservations WHERE owner_user_id=? AND settled=TRUE AND charged_rows=0`, approved) != 1 {
		t.Fatal("key search did not settle an owner call at zero rows")
	}
	if r := doBearer(t, router, http.MethodGet, searchPath, otherToken.Secret); r.Code != http.StatusForbidden {
		t.Fatalf("unapproved key search = %d, want 403", r.Code)
	}

	executePath := fmt.Sprintf("/query-targets/%d/execute", target.ID)
	body := `{"statement":"GET ` + key + `","maxRows":1}`
	own := doBearerWithBody(t, router, http.MethodPost, executePath, ownerToken.Secret, body)
	if own.Code != 200 {
		var status, code, msg string
		_ = db.QueryRow(`SELECT status, error_code, error_message FROM query_executions WHERE target_resource_id=? ORDER BY id DESC LIMIT 1`, target.ID).Scan(&status, &code, &msg)
		t.Fatalf("approved owner Run = %d; body=%s; evidence=%s/%s/%s", own.Code, own.Body.String(), status, code, msg)
	}
	var result model.QueryExecuteResponse
	if err := json.Unmarshal(own.Body.Bytes(), &result); err != nil || result.ExecutionID == 0 || fmt.Sprint(result.Rows) != "[["+value+"]]" {
		t.Fatalf("approved owner Run returned the wrong value: %s", own.Body.String())
	}
	if denied := doBearerWithBody(t, router, http.MethodPost, executePath, otherToken.Secret, body); denied.Code != http.StatusForbidden {
		t.Fatalf("unapproved Run = %d, want 403", denied.Code)
	}

	var machineID, userID sql.NullInt64
	if err := db.QueryRow(`SELECT actor_machine_principal_id, actor_user_id FROM query_executions WHERE id=?`, result.ExecutionID).Scan(&machineID, &userID); err != nil {
		t.Fatal(err)
	}
	if !machineID.Valid || machineID.Int64 != int64(ownerToken.Principal.ID) || userID.Valid {
		t.Fatalf("evidence attribution = machine %v / user %v, want the token with no user column", machineID, userID)
	}
	mustPGError(t, doBearer(t, router, http.MethodGet, searchPath, alternateToken.Secret), 429, "query_rate_limited")
	if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND event_type='query.schema.redis_keys.searched' AND result='failed'`, alternateToken.Principal.ID) != 1 {
		t.Fatal("a second credential did not share the same per-user Redis limit")
	}
	mustPGError(t, doBearer(t, router, http.MethodGet, searchPath, ownerToken.Secret), 429, "query_rate_limited")
}
