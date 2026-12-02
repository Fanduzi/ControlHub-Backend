//go:build integration

package integration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Connect an actual SDK client over OS pipes to the installed command. The
// child receives only its synthetic token and fixture origin, never the target
// DSN, an operator session, or the test process's other environment variables.
func connectPersonalMCP(t *testing.T, bin, origin, token string) *mcp.ClientSession {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Env = []string{"CONTROLHUB_MCP_URL=" + origin, "CONTROLHUB_PERSONAL_TOKEN=" + token, "CONTROLHUB_E2E_FIXTURE_MODE=1"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	client := mcp.NewClient(&mcp.Implementation{Name: "acceptance-client", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal("client failed to initialize stdio server")
	}
	t.Cleanup(func() {
		session.Close()
		if strings.Contains(stderr.String(), token) {
			t.Error("credential in server diagnostics")
		}
	})
	if session.InitializeResult().ServerInfo.Name != "controlhub-query" {
		t.Fatal("unexpected stdio peer")
	}
	return session
}

func personalMCPCall(t *testing.T, c *mcp.ClientSession, name string, args map[string]any, denial string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	r, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || r == nil || len(r.Content) != 1 {
		t.Fatalf("tool %s did not return an MCP result", name)
	}
	text, ok := r.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatal("unexpected MCP content type")
	}
	if denial != "" {
		if !r.IsError || !strings.Contains(text.Text, denial) || strings.Contains(text.Text, `"rows"`) {
			t.Fatalf("%s did not return the expected safe refusal %q", name, denial)
		}
		return ""
	}
	if r.IsError {
		t.Fatalf("tool %s returned a refusal", name)
	}
	return text.Text
}

func TestPersonalMCPAcceptance(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "controlhub-query-mcp")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-o", bin, "./cmd/controlhub-query-mcp")
	build.Dir = filepath.Dir(resolveMigrationsDir())
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stdio command: %v\n%s", err, out)
	}
	_, mysqlTarget, db := setupQuerySandboxTarget(t)
	td := setupTiDBKeyedFixture(t, startTiDBKeyedRuntime(t), "mcp_orders_fixture")
	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	pgTarget := setupPGClaimTarget(t, db, pg, "mcp-pg-acceptance")
	setupPGClaimEnv(t, pg)
	const ddl = `CREATE TABLE mcp_handoff_orders (id BIGINT PRIMARY KEY, phase VARCHAR(16), private_note VARCHAR(64))`
	const seed = `INSERT INTO mcp_handoff_orders VALUES (101,'open','internal'),(102,'done','internal'),(103,'open','internal')`
	const tableComment = "Synthetic order shipping ledger"
	const idComment = "Order identifier"
	const phaseComment = "Shipping phase: open means awaiting dispatch"
	mysqlDDL := strings.NewReplacer("id BIGINT PRIMARY KEY", "id BIGINT PRIMARY KEY COMMENT '"+idComment+"'", "phase VARCHAR(16)", "phase VARCHAR(16) COMMENT '"+phaseComment+"'").Replace(ddl) + " COMMENT='" + tableComment + "'"
	mustExec(t, db, mysqlDDL)
	t.Cleanup(func() { db.Exec(`DROP TABLE IF EXISTS mcp_handoff_orders`) })
	mustExec(t, db, seed)
	mustTiDBExec(t, td.rt.admin, strings.Replace(mysqlDDL, "mcp_handoff_orders", td.schema+".mcp_handoff_orders", 1))
	mustTiDBExec(t, td.rt.admin, strings.Replace(seed, "mcp_handoff_orders", td.schema+".mcp_handoff_orders", 1))
	setPersonalMCPColumnGrants(t, db, td)
	pgAdmin := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	execPG(t, pgAdmin, strings.Replace(ddl, "mcp_handoff_orders", "app.mcp_handoff_orders", 1))
	execPG(t, pgAdmin, strings.Replace(seed, "mcp_handoff_orders", "app.mcp_handoff_orders", 1))
	execPG(t, pgAdmin, `GRANT SELECT ON app.mcp_handoff_orders TO `+pgDiscRole)
	execPG(t, pgAdmin, `COMMENT ON TABLE app.mcp_handoff_orders IS '`+tableComment+`'`)
	execPG(t, pgAdmin, `COMMENT ON COLUMN app.mcp_handoff_orders.id IS '`+idComment+`'`)
	execPG(t, pgAdmin, `COMMENT ON COLUMN app.mcp_handoff_orders.phase IS '`+phaseComment+`'`)
	execPG(t, pgAdmin, `CREATE DOMAIN app.mcp_required_id AS bigint NOT NULL`)
	execPG(t, pgAdmin, `CREATE TABLE app.mcp_open_orders (id app.mcp_required_id)`)
	execPG(t, pgAdmin, `COMMENT ON TABLE app.mcp_open_orders IS 'Archived snapshots only'`)
	execPG(t, pgAdmin, `GRANT SELECT ON app.mcp_open_orders TO `+pgDiscRole)
	execPG(t, pgAdmin, `COMMENT ON COLUMN app.mcp_handoff_orders.private_note IS 'fixture-protected-comment'`)
	execPG(t, pgAdmin, `CREATE TABLE app.mcp_disjoint_ledger (approved_hidden text, visible_unapproved text)`)
	execPG(t, pgAdmin, `GRANT SELECT (visible_unapproved) ON app.mcp_disjoint_ledger TO `+pgDiscRole)
	pgAdmin.Close(t.Context())
	type targetCase struct {
		id                       uint64
		engine, database, schema string
	}
	cases := []targetCase{{mysqlTarget, "mysql", testDBName(t), ""}, {td.targetID, "tidb", td.schema, ""}, {pgTarget, "postgresql", pg.db, "app"}}
	policies := mysql.NewQueryDisclosureRepository(db)
	for _, target := range cases {
		mustExec(t, db, `UPDATE resources SET display_name=? WHERE id=?`, "MCP acceptance orders "+target.engine, target.id)
		for _, column := range []string{"id", "phase", "private_note"} {
			mode := model.ResultDisclosureRawCopyAllowed
			if column == "private_note" {
				mode = model.ResultDisclosureMaskedNoCopy
			}
			insertPolicy(t, policies, target.id, target.database, target.schema, "mcp_handoff_orders", column, mode)
		}
		insertPolicy(t, policies, target.id, target.database, target.schema, "mcp_disjoint_ledger", "approved_hidden", model.ResultDisclosureRawCopyAllowed)
	}
	insertPolicy(t, policies, pgTarget, pg.db, "app", "mcp_open_orders", "id", model.ResultDisclosureRawCopyAllowed)
	deps, parts := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true, PGHTTPEntries: true})
	parts.QueryExecutionService.WithPersonalQueryBudget(mysql.NewPersonalQueryBudget(personalBudgetPool(t, 1800000010), 15, 100))
	router := api.NewRouter(deps)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	type person struct {
		id     uint64
		login  string
		issue  model.MachineCredentialIssue
		client *mcp.ClientSession
	}
	issue := func(login string) model.MachineCredentialIssue {
		t.Helper()
		r := doBearerWithBody(t, router, "POST", "/me/machine-principals", login, `{"name":"MCP acceptance","lifetimeDays":1}`)
		var v model.MachineCredentialIssue
		if r.Code != 201 || json.Unmarshal(r.Body.Bytes(), &v) != nil || v.Secret == "" {
			t.Fatal("fixture credential issuance failed")
		}
		return v
	}
	makePerson := func(email string) person {
		t.Helper()
		id := insertAuthzTestUser(t, db, email, "editor")
		t.Cleanup(func() { deleteAuthzTestUser(t, db, id) })
		login := mustLogin(t, router, email, "secret123")
		v := issue(login)
		if v.Principal.OwnerUserID == nil || *v.Principal.OwnerUserID != id {
			t.Fatal("wrong credential owner")
		}
		return person{id, login, v, connectPersonalMCP(t, bin, server.URL, v.Secret)}
	}
	start := time.Now()
	alice := makePerson("mcp-alice@example.invalid")
	bob := makePerson("mcp-bob@example.invalid")
	discover := func(p person) {
		t.Helper()
		tools, err := p.client.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal("tool discovery failed")
		}
		var names []string
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		sort.Strings(names)
		if fmt.Sprint(names) != "[describe_table get_pg_lock_evidence list_targets run_readonly_query search_redis_keys]" {
			t.Fatal("unexpected tool set")
		}
		var page model.PersonalTargetPage
		raw := personalMCPCall(t, p.client, "list_targets", map[string]any{"search": "MCP acceptance orders"}, "")
		if json.Unmarshal([]byte(raw), &page) != nil || len(page.Items) != 3 || strings.Contains(raw, p.issue.Secret) {
			t.Fatal("unexpected personal discovery page")
		}
		for _, target := range cases {
			found := false
			for _, item := range page.Items {
				if item.ResourceID == target.id && item.Engine == target.engine {
					found = target.engine != "postgresql" || (len(item.Connections) == 1 && item.Connections[0].Database == pg.db)
				}
			}
			if !found {
				t.Fatalf("missing %s fixture target", target.engine)
			}
		}
	}
	discover(alice)
	discover(bob)
	schemaPath := fmt.Sprintf("/query-targets/%d/personal-table-schema", mysqlTarget)
	mustPGError(t, doBearer(t, router, http.MethodGet, schemaPath, alice.login), 401, "machine_credential_invalid")
	fixtureAdmin := insertAuthzTestUser(t, db, "mcp-admin-schema@example.invalid", "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, fixtureAdmin) })
	serviceToken, err := parts.MachinePrincipals.Create(t.Context(), service.AuthenticatedUser{ID: fixtureAdmin, Role: "admin"}, model.MachinePrincipalCreateRequest{
		Name: "Schema scope denial fixture", Scopes: []model.MachineScope{model.MachineScopeGovernedSelect},
	})
	if err != nil {
		t.Fatal("fixture service credential issuance failed")
	}
	mustPGError(t, doBearer(t, router, http.MethodGet, schemaPath, serviceToken.Secret), 403, "machine_scope_denied")
	mustPGError(t, doBearer(t, router, http.MethodGet, schemaPath+"?table=&table=orders", alice.issue.Secret), 400, "validation_failed")
	questions := make(map[uint64]string, len(cases))
	for _, target := range cases {
		args := map[string]any{"targetId": target.id}
		if target.engine == "postgresql" {
			args["database"] = target.database
		}
		var meta model.PersonalTableSchemaResponse
		read := func() string {
			return personalMCPCall(t, alice.client, "describe_table", args, "")
		}
		if err := json.Unmarshal([]byte(read()), &meta); err != nil {
			t.Fatal(err)
		}
		var source string
		var hasArchive bool
		for _, table := range meta.Tables {
			if len(table.Columns) != 0 || table.Name == "mcp_disjoint_ledger" {
				t.Fatalf("%s returned out-of-scope directory metadata", target.engine)
			}
			switch table.Comment {
			case tableComment:
				source = table.Name
			case "Archived snapshots only":
				hasArchive = true
			}
		}
		if source == "" || (target.engine == "postgresql" && !hasArchive) || meta.TargetID != target.id || meta.Database != target.database || meta.Schema != target.schema {
			t.Fatalf("%s could not identify the current ledger from table comments", target.engine)
		}
		args["table"] = source
		raw := read()
		if err := json.Unmarshal([]byte(raw), &meta); err != nil {
			t.Fatal(err)
		}
		wantType := "varchar(16)"
		if target.engine == "postgresql" {
			wantType = "character varying(16)"
		}
		if len(meta.Tables) != 1 || meta.Tables[0].Name != source || len(meta.Tables[0].Columns) != 2 || meta.Truncated || strings.Contains(raw, "private_note") || strings.Contains(raw, "fixture-protected-comment") {
			t.Fatalf("%s invalid approved schema projection", target.engine)
		}
		id, phase := meta.Tables[0].Columns[0], meta.Tables[0].Columns[1]
		if id.Comment != idComment || id.Nullable || phase.Comment != phaseComment || phase.DataType != wantType || !phase.Nullable {
			t.Fatalf("%s incorrect business fields or native types", target.engine)
		}
		// These fixture identifiers are known to be simple SQL names. Discover
		// them from the returned schema before constructing the business query.
		for _, identifier := range []string{source, id.Name, phase.Name} {
			if err := model.ValidateLegacyScopeIdentifier("fixture", identifier); err != nil {
				t.Fatal("unexpected fixture identifier")
			}
		}
		questions[target.id] = fmt.Sprintf("SELECT %s FROM %s WHERE %s='open' ORDER BY %s", id.Name, source, phase.Name, id.Name)
		if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND actor_user_id IS NULL AND target_resource_id=? AND event_type='query.schema.personal.read' AND result='success'`, alice.issue.Principal.ID, target.id) != 2 {
			t.Fatal("schema evidence is not attributed to the personal machine")
		}
		if countWhere(t, db, `SELECT COUNT(*) FROM query_executions WHERE actor_machine_principal_id=? AND target_resource_id=?`, alice.issue.Principal.ID, target.id) != 0 {
			t.Fatal("catalog read created a query execution")
		}
	}
	domainRaw := personalMCPCall(t, bob.client, "describe_table", map[string]any{"targetId": pgTarget, "database": pg.db, "table": "mcp_open_orders"}, "")
	var archive model.PersonalTableSchemaResponse
	if json.Unmarshal([]byte(domainRaw), &archive) != nil || len(archive.Tables) != 1 || len(archive.Tables[0].Columns) != 1 || archive.Tables[0].Columns[0].Nullable {
		t.Fatal("archived ledger lost the PostgreSQL domain's NOT NULL constraint")
	}
	personalMCPCall(t, alice.client, "describe_table", map[string]any{"targetId": mysqlTarget, "table": "no_approved_metadata"}, "query_object_not_found")
	personalMCPCall(t, alice.client, "describe_table", map[string]any{"targetId": pgTarget, "database": pg.db, "table": "mcp_disjoint_ledger"}, "query_object_not_found")
	query := func(p person, target targetCase, stmt, deny string) uint64 {
		t.Helper()
		args := map[string]any{"targetId": target.id, "statement": stmt, "maxRows": 3}
		if target.engine == "postgresql" {
			args["database"] = target.database
		}
		raw := personalMCPCall(t, p.client, "run_readonly_query", args, deny)
		if deny != "" {
			return 0
		}
		var result mcpReviewAnswer
		if json.Unmarshal([]byte(raw), &result) != nil || result.ExecutionID == 0 || fmt.Sprint(result.Rows) != "[[101] [103]]" || strings.Contains(raw, p.issue.Secret) {
			t.Fatalf("%s returned the wrong business answer", target.engine)
		}
		if result.SQLHandoff == nil || result.SQLHandoff.Statement != stmt || (target.engine == "postgresql" && (result.SQLHandoff.Database != target.database || result.SQLHandoff.Schema != target.schema)) {
			t.Fatalf("%s SQL handoff does not match the submitted request", target.engine)
		}
		checkOwnerExecution(t, router, p.login, target.id, result.ExecutionID, target.engine, len(result.Rows))
		var actor, owner uint64
		var human sql.NullInt64
		if err := db.QueryRow(`SELECT e.actor_user_id,e.actor_machine_principal_id,p.owner_user_id FROM query_executions e JOIN machine_principals p ON p.id=e.actor_machine_principal_id WHERE e.id=? AND e.target_resource_id=?`, result.ExecutionID, target.id).Scan(&human, &actor, &owner); err != nil || human.Valid || actor != p.issue.Principal.ID || owner != p.id {
			t.Fatal("execution attribution mismatch")
		}
		if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE actor_machine_principal_id=? AND actor_user_id IS NULL AND target_resource_id=? AND event_type='query.executed' AND result='success'`, actor, target.id) < 1 {
			t.Fatal("missing machine audit evidence")
		}
		return result.ExecutionID
	}
	question := questions[mysqlTarget]
	const restricted = `SELECT private_note FROM mcp_handoff_orders ORDER BY id`
	for i, target := range cases {
		query(alice, target, questions[target.id], "")
		if i == 0 {
			t.Logf("business answer from discovered table and field comments, elapsed since onboarding %s", time.Since(start).Round(time.Millisecond))
		}
		query(alice, target, restricted, "query_result_disclosure_blocked")
		t.Logf("%s: open orders 101 and 103; protected projection refused", target.engine)
	}
	query(alice, cases[0], `UPDATE mcp_handoff_orders SET phase='done'`, "validation_failed")
	another := issue(alice.login)
	anotherClient := connectPersonalMCP(t, bin, server.URL, another.Secret)
	personalMCPCall(t, anotherClient, "describe_table", map[string]any{"targetId": mysqlTarget}, "query_rate_limited")
	personalMCPCall(t, anotherClient, "run_readonly_query", map[string]any{"targetId": mysqlTarget, "statement": question, "maxRows": 3}, "query_rate_limited")
	query(bob, cases[0], question, "")
	rr := doBearerWithBody(t, router, http.MethodPost, fmt.Sprintf("/query-targets/%d/execute", mysqlTarget), alice.login, `{"statement":"SELECT id FROM mcp_handoff_orders ORDER BY id","maxRows":3}`)
	if rr.Code != 200 || countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND actor_machine_principal_id IS NULL AND event_type='query.executed' AND result='success'`, mysqlTarget, alice.id) != 1 {
		t.Fatal("human audit missing or misattributed")
	}
	// Unavailable target: known fixture resource is now in production. No tool execution is submitted.
	mustExec(t, db, `UPDATE resources SET environment_id=(SELECT id FROM environments WHERE slug='prod') WHERE id=?`, td.targetID)
	query(bob, cases[1], question, "target unavailable")
	personalMCPCall(t, bob.client, "describe_table", map[string]any{"targetId": td.targetID}, "query_not_allowed")
	if doBearerWithBody(t, router, "POST", fmt.Sprintf("/me/machine-credentials/%d/revoke", alice.issue.Credential.ID), alice.login, "").Code != 204 {
		t.Fatal("owner revocation failed")
	}
	personalMCPCall(t, alice.client, "list_targets", map[string]any{}, "machine_credential_revoked")
	personalMCPCall(t, alice.client, "describe_table", map[string]any{"targetId": mysqlTarget}, "machine_credential_revoked")
	query(bob, cases[0], question, "")
	users := mysql.NewUserRepository(db)
	if err := users.SetActive(bob.id, false); err != nil {
		t.Fatal(err)
	}
	personalMCPCall(t, bob.client, "list_targets", map[string]any{}, "machine_credential_revoked")
	if err := users.SetActive(bob.id, true); err != nil {
		t.Fatal(err)
	}
	personalMCPCall(t, bob.client, "list_targets", map[string]any{}, "machine_credential_revoked")
}
