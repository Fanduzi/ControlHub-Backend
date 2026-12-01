//go:build integration

package integration

import (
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
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestPersonalCrossEngineMCP(t *testing.T) {
	db := setupTestDB(t)
	const ownerEmail = "cross-engine-mcp-owner@example.invalid"
	const otherEmail = "cross-engine-mcp-other@example.invalid"
	owner := insertAuthzTestUser(t, db, ownerEmail, "editor")
	other := insertAuthzTestUser(t, db, otherEmail, "editor")
	admin := insertAuthzTestUser(t, db, "cross-engine-mcp-admin@example.invalid", "admin")
	for _, user := range []uint64{owner, other, admin} {
		t.Cleanup(func() { deleteAuthzTestUser(t, db, user) })
	}
	var dev uint64
	if err := db.QueryRowContext(t.Context(), `SELECT id FROM environments WHERE slug='dev'`).Scan(&dev); err != nil {
		t.Fatal(err)
	}
	redisID, mongoID, redisManifest, mongoManifest := setupOrderTriageStores(t, db, dev, owner)
	chID, chDir := setupCrossEngineClickHouse(t, db, owner)
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true,
		RedisWorksheetPath: redisManifest, MongoWorksheetPath: mongoManifest, CHPreviewDir: chDir,
	})
	parts.QueryExecutionService.WithPersonalQueryBudget(mysql.NewPersonalQueryBudget(personalBudgetPool(t, 1800000093), 8, 50))
	router := api.NewRouter(deps)
	ownerLogin := mustLogin(t, router, ownerEmail, "secret123")
	ownerToken := issueCrossEngineToken(t, router, ownerLogin)
	otherToken := issueCrossEngineToken(t, router, mustLogin(t, router, otherEmail, "secret123"))
	alternateToken := issueCrossEngineToken(t, router, ownerLogin)
	serviceToken, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: admin, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "Fixture service principal", Scopes: []model.MachineScope{model.MachineScopeGovernedSelect},
	})
	if err != nil {
		t.Fatal("fixture service principal creation failed")
	}
	connect := crossEngineMCPClient(t, router)
	client, alternate, denied := connect(ownerToken.Secret), connect(alternateToken.Secret), connect(otherToken.Secret)
	discover := func(c *mcp.ClientSession) map[uint64]model.PersonalQueryTarget {
		t.Helper()
		items := make(map[uint64]model.PersonalQueryTarget)
		for page := 1; page <= 100; page++ {
			var result model.PersonalTargetPage
			args := map[string]any{"page": page}
			if err := json.Unmarshal([]byte(personalMCPCall(t, c, "list_targets", args, "")), &result); err != nil {
				t.Fatal("malformed personal target page")
			}
			for _, item := range result.Items {
				items[item.ResourceID] = item
			}
			if result.NextPage == nil {
				return items
			}
		}
		t.Fatal("fixture target discovery exceeded 100 pages")
		return nil
	}
	items := discover(client)
	unapproved := discover(denied)
	for id, engine := range map[uint64]string{redisID: "redis", mongoID: "mongodb", chID: "clickhouse"} {
		if items[id].Engine != engine || unapproved[id].ResourceID != 0 {
			t.Fatalf("unexpected %s discovery for the approved or unapproved user", engine)
		}
	}
	mongoFields := items[mongoID].SchemaPreview
	if !items[mongoID].MongoPaging || !slices.Contains(mongoFields, model.PersonalSchemaName{Kind: "mongo_field", Name: "error.code", Parent: "shipment_events"}) || slices.ContainsFunc(mongoFields, func(item model.PersonalSchemaName) bool { return strings.Contains(item.Name, "private") }) {
		t.Fatal("MongoDB discovery did not match its approved fields")
	}
	ch := items[chID]
	if ch.ClickHouseGeneration == "" || !slices.Contains(ch.SchemaPreview, model.PersonalSchemaName{Kind: "clickhouse_column", Name: "service", Parent: "http_log"}) {
		t.Fatal("ClickHouse discovery omitted the approved worksheet")
	}
	redis := items[redisID]
	if len(redis.RedisSearchPrefixes) != 1 {
		t.Fatal("Redis discovery omitted the search prefix")
	}
	var matches struct{ Keys []string }
	search := map[string]any{"targetId": redisID, "prefix": redis.RedisSearchPrefixes[0]}
	if err := json.Unmarshal([]byte(personalMCPCall(t, client, "search_redis_keys", search, "")), &matches); err != nil || len(matches.Keys) != 1 {
		t.Fatal("approved prefix did not find the retry key")
	}
	redisRun := map[string]any{"targetId": redisID, "statement": "GET " + matches.Keys[0]}
	retry := mcpEngineRun(t, client, redisRun, "[[retrying]]")
	assertCrossEngineEvidence(t, db, ownerToken, redisID, retry.ExecutionID, 1)

	const find = `db.shipment_events.find({"orderNo":101},{"_id":1,"error.code":1}).sort({"orderNo":1,"_id":1})`
	mongoRun := map[string]any{"targetId": mongoID, "statement": find, "page": 1, "pageSize": 10}
	first := mcpEngineRun(t, client, mongoRun, "[[1 retrying] [2 retrying] [3 retrying] [4 retrying] [5 retrying] [6 retrying] [7 retrying] [8 retrying] [9 retrying] [10 retrying]]")
	if first.MongoSnapshot == "" || first.Pagination == nil || !first.Pagination.HasNextPage {
		t.Fatal("MongoDB first page did not include a continuation")
	}
	assertCrossEngineEvidence(t, db, ownerToken, mongoID, first.ExecutionID, 10)
	mongoRun["page"], mongoRun["mongoSnapshot"] = 2, first.MongoSnapshot
	personalMCPCall(t, alternate, "run_readonly_query", mongoRun, "validation_failed")
	mongoPath := fmt.Sprintf("/query-targets/%d/execute", mongoID)
	humanContinuation, err := json.Marshal(model.QueryExecuteRequest{Statement: find, MaxRows: 20, MongoSnapshot: first.MongoSnapshot, Pagination: &model.QueryExecutePaginationRequest{Page: 2, PageSize: 10}})
	if err != nil {
		t.Fatal(err)
	}
	mustPGError(t, doBearerWithBody(t, router, "POST", mongoPath, ownerLogin, string(humanContinuation)), 400, "validation_failed")
	second := mcpEngineRun(t, client, mongoRun, "[[11 carrier_timeout] [12 retrying]]")
	assertCrossEngineEvidence(t, db, ownerToken, mongoID, second.ExecutionID, 2)

	const count = `SELECT count() AS requests FROM http_log WHERE request_date BETWEEN '2026-11-13' AND '2026-11-19' AND service='api'`
	chRun := map[string]any{"targetId": chID, "statement": count, "clickHouseGeneration": ch.ClickHouseGeneration}
	chAnswer := mcpEngineRun(t, client, chRun, "[[2]]")
	for _, r := range []crossEngineMCPResult{retry, first, second, chAnswer} {
		checkOwnerExecution(t, router, ownerLogin, r.TargetID, r.ExecutionID, r.Engine, len(r.Rows))
	}
	if chAnswer.SQLHandoff == nil || chAnswer.SQLHandoff.Statement != count || retry.SQLHandoff != nil || first.SQLHandoff != nil || second.SQLHandoff != nil {
		t.Fatal("MCP handoff did not follow the engine's language")
	}
	assertCrossEngineEvidence(t, db, ownerToken, chID, chAnswer.ExecutionID, 1)
	for _, args := range []map[string]any{redisRun, mongoRun, chRun} {
		personalMCPCall(t, denied, "run_readonly_query", args, "target unavailable")
	}
	for id, body := range map[uint64]string{redisID: `{"statement":"GET demo:order:retry:101"}`, mongoID: `{"statement":"db.shipment_events.find({})"}`, chID: `{"statement":"SELECT count() FROM http_log"}`} {
		mustPGError(t, doBearerWithBody(t, router, "POST", fmt.Sprintf("/query-targets/%d/execute", id), serviceToken.Secret, body), 403, "query_not_allowed")
	}
	catalogPath := fmt.Sprintf("/query-targets/%d/clickhouse-preview", chID)
	if r := doBearer(t, router, "GET", catalogPath, ownerToken.Secret); r.Code != 200 {
		t.Fatalf("ClickHouse catalog status %d", r.Code)
	}
	mustPGError(t, doBearer(t, router, "GET", catalogPath, serviceToken.Secret), 403, "query_not_allowed")
	mustPGError(t, doBearer(t, router, "GET", fmt.Sprintf("/query-targets/%d/redis/keys?pattern=demo%%3Aorder%%3Aretry%%3A%%2A", redisID), serviceToken.Secret), 403, "query_not_allowed")
	mustPGError(t, doBearerWithBody(t, router, "POST", catalogPath, ownerToken.Secret, `{}`), 403, "machine_scope_denied")
	for event, target := range map[string]uint64{"query.schema.redis_keys.searched": redisID, "query.schema.clickhouse_catalog.read": chID} {
		if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND actor_user_id IS NULL AND target_resource_id=? AND event_type=? AND result='success'`, ownerToken.Principal.ID, target, event) != 1 {
			t.Fatalf("missing %s machine audit", event)
		}
	}
	if r := doBearerWithBody(t, router, "POST", fmt.Sprintf("/me/machine-credentials/%d/revoke", ownerToken.Credential.ID), ownerLogin, ""); r.Code != 204 {
		t.Fatal("revoke fixture token")
	}
	personalMCPCall(t, client, "list_targets", map[string]any{}, "machine_credential_revoked")
	if discover(alternate)[redisID].Engine != "redis" {
		t.Fatal("revocation invalidated the other active token")
	}
	replacementToken := issueCrossEngineToken(t, router, ownerLogin)
	replacement := connect(replacementToken.Secret)
	replacementRun := mcpEngineRun(t, replacement, redisRun, "[[retrying]]")
	assertCrossEngineEvidence(t, db, replacementToken, redisID, replacementRun.ExecutionID, 1)
	personalMCPCall(t, alternate, "search_redis_keys", search, "query_rate_limited")
	// Replace the approval atomically. Discovery sees the update before any Run.
	contents, err := os.ReadFile(redisManifest)
	if err != nil {
		t.Fatal(err)
	}
	var approval map[string]json.RawMessage
	if err := json.Unmarshal(contents, &approval); err != nil {
		t.Fatal(err)
	}
	approval["users"] = json.RawMessage(fmt.Sprintf("[%d]", other))
	updated, err := json.Marshal(approval)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(redisManifest+".next", updated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(redisManifest+".next", redisManifest); err != nil {
		t.Fatal(err)
	}
	personalMCPCall(t, alternate, "run_readonly_query", redisRun, "target unavailable")
	mcpEngineRun(t, denied, redisRun, "[[retrying]]")
	t.Log("One personal MCP client read Redis retry state, MongoDB page two and the ClickHouse service count. Cross-owner, cross-actor, budget and revocation checks passed.")
}

func setupCrossEngineClickHouse(t *testing.T, db *sql.DB, owner uint64) (uint64, string) {
	t.Helper()
	dir, remote := startCHPreviewFixture(t)
	host, portText, err := net.SplitHostPort(remote.Addr)
	if err != nil {
		t.Fatal("invalid fixture address")
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal("invalid fixture port")
	}
	repo := mysql.NewResourceRepository(db)
	target, err := repo.CreateResource(t.Context(), model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "clickhouse", Name: "m5-personal-clickhouse", DisplayName: "Personal ClickHouse Fixture",
		EnvironmentID: envStaging, OwnerID: ownerDBA, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Origin: model.ResourceOriginManual,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertDatabaseInstanceProfile(t.Context(), target.ID, "clickhouse", "fixture", host, port, "primary"); err != nil {
		t.Fatal(err)
	}
	const ref = "M5_CH_MCP"
	seedCredentialRow(t, db, target.ID, "clickhouse", ref, true, string(model.QueryEnvPolicyNonProdOnly))
	credentials := url.URL{Scheme: "clickhouses", Host: remote.Addr, User: url.UserPassword("preview_reader", remote.Password), Path: "/g2"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_"+ref, credentials.String())
	columns := []string{"request_date", "service"}
	for _, column := range columns {
		insertPolicy(t, mysql.NewQueryDisclosureRepository(db), target.ID, "g2", "", "http_log", column, model.ResultDisclosureRawCopyAllowed)
	}
	manifest := map[string]any{
		"TargetID": target.ID, "Environment": "Staging", "Address": remote.Addr, "Database": "g2", "User": "preview_reader", "CredentialRef": ref, "Users": []uint64{owner},
		"Tables": map[string]any{"http_log": map[string]any{"Worksheet": true, "UUID": "cb200000-0000-4000-8000-000000000008", "Columns": columns}},
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "active.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return target.ID, dir
}

func crossEngineMCPClient(t *testing.T, router http.Handler) func(string) *mcp.ClientSession {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "controlhub-query-mcp")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", bin, "./cmd/controlhub-query-mcp")
	build.Dir = filepath.Dir(resolveMigrationsDir())
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stdio command: %v\n%s", err, out)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return func(token string) *mcp.ClientSession { return connectPersonalMCP(t, bin, server.URL, token) }
}

func issueCrossEngineToken(t *testing.T, router http.Handler, login string) model.MachineCredentialIssue {
	t.Helper()
	r := doBearerWithBody(t, router, http.MethodPost, "/me/machine-principals", login, `{"name":"MCP engine acceptance","lifetimeDays":1}`)
	var token model.MachineCredentialIssue
	mustPGBody(t, r, http.StatusCreated, &token)
	if token.Secret == "" || token.Principal.ID == 0 || token.Principal.OwnerUserID == nil {
		t.Fatal("incomplete personal fixture token")
	}
	return token
}

type crossEngineMCPResult struct {
	mcpReviewAnswer
	Pagination    *model.QueryExecutePaginationResponse `json:"pagination"`
	MongoSnapshot string                                `json:"mongoSnapshot"`
}

func mcpEngineRun(t *testing.T, client *mcp.ClientSession, args map[string]any, expected string) crossEngineMCPResult {
	t.Helper()
	var result crossEngineMCPResult
	if err := json.Unmarshal([]byte(personalMCPCall(t, client, "run_readonly_query", args, "")), &result); err != nil {
		t.Fatal("invalid MCP query result")
	}
	if result.ExecutionID == 0 || fmt.Sprint(result.Rows) != expected {
		t.Fatalf("query returned %v, want %s", result.Rows, expected)
	}
	return result
}

func assertCrossEngineEvidence(t *testing.T, db *sql.DB, token model.MachineCredentialIssue, target, execution uint64, rows int) {
	t.Helper()
	if countWhere(t, db, `SELECT COUNT(*) FROM query_executions e JOIN personal_query_reservations r ON r.execution_id=e.id WHERE e.id=? AND e.target_resource_id=? AND e.actor_machine_principal_id=? AND e.actor_user_id IS NULL AND r.owner_user_id=? AND r.settled=TRUE AND r.charged_rows=?`, execution, target, token.Principal.ID, *token.Principal.OwnerUserID, rows) != 1 {
		t.Fatal("machine execution or owner settlement missing")
	}
	if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND actor_user_id IS NULL AND target_resource_id=? AND event_type='query.executed' AND result='success'`, token.Principal.ID, target) == 0 {
		t.Fatal("machine execution audit missing")
	}
}
