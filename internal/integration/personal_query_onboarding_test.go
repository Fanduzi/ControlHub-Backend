//go:build integration

package integration

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
	driver "github.com/go-sql-driver/mysql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const m7AdminEmail = "m7-onboarding-admin@example.invalid"

type m7Target struct {
	ID       uint64 `json:"id"`
	Name     string `json:"name"`
	Engine   string `json:"engine"`
	Database string `json:"database"`
	Schema   string `json:"schema"`
	Ref      string `json:"ref"`
	Order    int    `json:"order"`
}

func TestPersonalQueryOnboardingHTTP(t *testing.T) {
	cases, db := createM7Stores(t)
	adminID := insertAuthzTestUser(t, db, m7AdminEmail, "admin")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, adminID) })
	const editorEmail = "m7-onboarding-editor@example.invalid"
	editorID := insertAuthzTestUser(t, db, editorEmail, "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, editorID) })
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true, PersonalQueryTokens: true})
	router := api.NewRouter(deps)
	admin := mustLogin(t, router, m7AdminEmail, "secret123")
	editor := mustLogin(t, router, editorEmail, "secret123")
	token := issueCrossEngineToken(t, router, editor)
	client := crossEngineMCPClient(t, router)(token.Secret)
	statements := make(map[uint64]string)
	check := func(index int, phase string) string {
		t.Helper()
		if index < 0 || index >= len(cases) {
			t.Fatal("unknown fixture target")
		}
		c := cases[index]
		path := fmt.Sprintf("/query-targets/%d/disclosure-catalog", c.ID)
		args := map[string]any{"targetId": c.ID}
		if c.Engine == "postgresql" {
			path += "?database=" + url.QueryEscape(c.Database)
			args["database"] = c.Database
		}
		readMCP := func(table string) model.PersonalTableSchemaResponse {
			t.Helper()
			if table != "" {
				args["table"] = table
			}
			var out model.PersonalTableSchemaResponse
			if err := json.Unmarshal([]byte(personalMCPCall(t, client, "describe_table", args, "")), &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
		if phase == "initial" {
			mustPGError(t, doBearer(t, router, "GET", path, editor), 403, "forbidden")
			mustPGError(t, doBearer(t, router, "GET", path, token.Secret), 403, "machine_scope_denied")
			var directory model.PersonalTableSchemaResponse
			mustPGBody(t, doBearer(t, router, "GET", path, admin), 200, &directory)
			if directory.Database != c.Database || directory.Schema != c.Schema || len(directory.Tables) != 2 {
				t.Fatal("catalog did not use the actual saved scope")
			}
			detailURL, _ := url.Parse(path)
			q := detailURL.Query()
			q.Set("table", "biz_doc")
			detailURL.RawQuery = q.Encode()
			var detail model.PersonalTableSchemaResponse
			mustPGBody(t, doBearer(t, router, "GET", detailURL.String(), admin), 200, &detail)
			if len(detail.Tables) != 1 || len(detail.Tables[0].Columns) != 4 || detail.Tables[0].Columns[2].Comment != "Shipping state: W means awaiting dispatch" {
				t.Fatal("selectable columns and comments unavailable before approval")
			}
			if got := readMCP(""); len(got.Tables) != 0 {
				t.Fatal("unapproved objects reached personal MCP")
			}
			return ""
		}
		if phase == "approved" {
			var source string
			for _, table := range readMCP("").Tables {
				if table.Comment == "Current order ledger: one latest row per order" {
					source = table.Name
				}
			}
			if source == "" || model.ValidateLegacyScopeIdentifier("table", source) != nil {
				t.Fatal("could not locate current orders from comments")
			}
			tables := readMCP(source).Tables
			if len(tables) != 1 || len(tables[0].Columns) != 3 {
				t.Fatal("wrong approved column set")
			}
			fields := map[string]string{}
			for _, column := range tables[0].Columns {
				if model.ValidateLegacyScopeIdentifier("column", column.Name) != nil {
					t.Fatal("unexpected fixture identifier")
				}
				fields[column.Comment] = column.Name
			}
			order, paid, shipping := fields["Business order number"], fields["Payment state: P means paid"], fields["Shipping state: W means awaiting dispatch"]
			if order == "" || paid == "" || shipping == "" {
				t.Fatal("could not resolve business fields from comments")
			}
			statement := fmt.Sprintf("SELECT %s, %s, %s FROM %s WHERE %s='P' AND %s='W' ORDER BY %s", order, paid, shipping, source, paid, shipping, order)
			statements[c.ID] = statement
			args["statement"] = statement
			delete(args, "table")
			reply, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_readonly_query", Arguments: args})
			if err != nil || reply == nil || len(reply.Content) != 1 {
				t.Fatalf("%s missing MCP result", c.Engine)
			}
			text, ok := reply.Content[0].(*mcp.TextContent)
			if !ok || strings.Contains(text.Text, token.Secret) {
				t.Fatal("unsafe fixture output")
			}
			var answer mcpReviewAnswer
			if reply.IsError || json.Unmarshal([]byte(text.Text), &answer) != nil || fmt.Sprint(answer.Rows) != fmt.Sprintf("[[%d P W]]", c.Order) {
				t.Fatalf("%s did not answer the fixture question: %s", c.Engine, text.Text)
			}
			checkOwnerExecution(t, router, editor, c.ID, answer.ExecutionID, c.Engine, 1)
			if answer.SQLHandoff == nil || answer.SQLHandoff.Statement != statement || answer.ReviewPath == "" {
				t.Fatal("MCP review context missing")
			}
			assertCrossEngineEvidence(t, db, token, c.ID, answer.ExecutionID, 1)
			args["statement"] = "SELECT f04 FROM " + source
			personalMCPCall(t, client, "run_readonly_query", args, "query_result_disclosure_blocked")
			return answer.ReviewPath
		}
		if phase != "revoked" || statements[c.ID] == "" {
			t.Fatal("unknown checkpoint")
		}
		catalog := readMCP("biz_doc")
		if len(catalog.Tables) != 1 || len(catalog.Tables[0].Columns) != 2 {
			t.Fatal("withdrawn field still discoverable")
		}
		args["statement"] = statements[c.ID]
		delete(args, "table")
		personalMCPCall(t, client, "run_readonly_query", args, "query_result_disclosure_blocked")
		return ""
	}
	if front := os.Getenv("CONTROLHUB_DISCLOSURE_ONBOARDING_BROWSER_CHECKOUT"); front != "" {
		runM7Browser(t, router, front, cases, check)
	} else {
		for index, c := range cases {
			path := fmt.Sprintf("/query-targets/%d/credential", c.ID)
			payload := map[string]any{"credentialRef": c.Ref, "enabled": true, "environmentPolicy": "non_prod_only"}
			if c.Schema != "" {
				path += "?database=" + url.QueryEscape(c.Database)
				payload["defaultSchema"] = c.Schema
			}
			body, _ := json.Marshal(payload)
			if response := doBearerWithBody(t, router, "PUT", path, admin, string(body)); response.Code != 200 {
				t.Fatalf("fixture connection save %d: %s", response.Code, response.Body.String())
			}
			base, selector, _ := strings.Cut(path, "?")
			if selector != "" {
				selector = "?" + selector
			}
			var probe model.QueryConnectionTestResult
			mustPGBody(t, doBearer(t, router, "POST", base+"/test"+selector, admin), 200, &probe)
			if probe.Status != "connected" {
				t.Fatal("fixture connection test did not pass")
			}
			check(index, "initial")
			for _, column := range []string{"f01", "f02", "f03"} {
				body, _ := json.Marshal(model.ResultDisclosurePolicyUpsertRequest{TargetResourceID: c.ID, DatabaseName: c.Database, SchemaName: c.Schema, ObjectName: "biz_doc", ColumnName: column, Mode: model.ResultDisclosureRawCopyAllowed})
				if response := doBearerWithBody(t, router, "POST", "/query-disclosure-policies", admin, string(body)); response.Code != 201 {
					t.Fatalf("policy save returned %d", response.Code)
				}
			}
			check(index, "approved")
			q := url.Values{"targetResourceId": {strconv.FormatUint(c.ID, 10)}, "databaseName": {c.Database}, "objectName": {"biz_doc"}, "columnName": {"f03"}}
			if c.Schema != "" {
				q.Set("schemaName", c.Schema)
			}
			if response := doBearer(t, router, "DELETE", "/query-disclosure-policies?"+q.Encode(), admin); response.Code != 204 {
				t.Fatalf("policy withdrawal returned %d", response.Code)
			}
			check(index, "revoked")
		}
	}
	for _, c := range cases {
		if countWhere(t, db, `SELECT COUNT(*) FROM audit_events WHERE target_resource_id=? AND actor_user_id=? AND event_type='query.schema.disclosure_catalog.read' AND result='success'`, c.ID, adminID) < 2 {
			t.Fatal("admin catalog audit missing")
		}
	}
	t.Log("PASS MySQL and PostgreSQL: connected, no initial personal visibility, approved orders reviewed, withdrawal enforced")
}

func runM7Browser(t *testing.T, router http.Handler, front string, targets []m7Target, checkpoint func(int, string) string) {
	t.Helper()
	server := httptest.NewServer(router)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	encoded, _ := json.Marshal(targets)
	cmd := exec.CommandContext(ctx, "node", "scripts/e2e/personal-query-onboarding.mjs", server.URL, string(encoded))
	cmd.Dir, cmd.Stderr = front, os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	lines := bufio.NewScanner(stdout)
	sent := 0
	for lines.Scan() {
		var request struct {
			Target int    `json:"target"`
			Phase  string `json:"phase"`
		}
		if err := json.Unmarshal(lines.Bytes(), &request); err != nil {
			t.Fatal("invalid browser checkpoint")
		}
		stages := []string{"initial", "approved", "revoked"}
		if sent >= len(targets)*len(stages) || request.Target != sent/len(stages) || request.Phase != stages[sent%len(stages)] {
			t.Fatal("unexpected browser checkpoint order")
		}
		review := checkpoint(request.Target, request.Phase)
		if err := json.NewEncoder(stdin).Encode(map[string]string{"review": review}); err != nil {
			t.Fatal(err)
		}
		sent++
		if sent == len(targets)*len(stages) {
			if err := stdin.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("M7 Chromium: %v", err)
	}
	if sent != len(targets)*3 {
		t.Fatal("incomplete browser checkpoints")
	}
}

func createM7Stores(t *testing.T) ([]m7Target, *sql.DB) {
	t.Helper()
	myID, db := newCredentialApiTarget(t, true)
	const mysqlDB = "m7_disclosure_fixture"
	mustExec(t, db, "UPDATE resources SET name='00-m7-onboard-mysql',display_name='M7 MySQL Fixture' WHERE id=?", myID)
	mustExec(t, db, "CREATE DATABASE "+mysqlDB)
	t.Cleanup(func() { mustExec(t, db, "DROP DATABASE "+mysqlDB) })
	mustExec(t, db, "CREATE USER 'm7_fixture_reader'@'%' IDENTIFIED BY 'disposable-m7-fixture-secret'")
	t.Cleanup(func() { mustExec(t, db, "DROP USER 'm7_fixture_reader'@'%'") })
	mustExec(t, db, `CREATE TABLE m7_disclosure_fixture.biz_doc (f01 INT PRIMARY KEY COMMENT 'Business order number',f02 CHAR(1) COMMENT 'Payment state: P means paid',f03 CHAR(1) COMMENT 'Shipping state: W means awaiting dispatch',f04 VARCHAR(16) COMMENT 'Internal note') COMMENT='Current order ledger: one latest row per order'`)
	mustExec(t, db, `CREATE TABLE m7_disclosure_fixture.open_orders(id INT PRIMARY KEY) COMMENT='Archived order snapshots'`)
	mustExec(t, db, `INSERT INTO m7_disclosure_fixture.biz_doc VALUES(701,'P','W','protected'),(702,'P','S','protected'),(703,'U','W','protected')`)
	mustExec(t, db, `GRANT SELECT ON m7_disclosure_fixture.* TO 'm7_fixture_reader'@'%'`)
	cfg, err := driver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatal("invalid disposable fixture DSN")
	}
	cfg.User, cfg.Passwd, cfg.DBName = "m7_fixture_reader", "disposable-m7-fixture-secret", mysqlDB
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M7_MYSQL", cfg.FormatDSN())
	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	pgID := createPGInstance(t, db, "00-m7-onboard-postgresql", envStaging, pg.host, pg.port)
	mustExec(t, db, "UPDATE resources SET display_name='M7 PostgreSQL Fixture' WHERE id=?", pgID)
	conn := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	t.Cleanup(func() { conn.Close(context.Background()) })
	execPG(t, conn, `CREATE SCHEMA m7_orders`)
	execPG(t, conn, `CREATE TABLE m7_orders.biz_doc (f01 INT PRIMARY KEY,f02 CHAR(1),f03 CHAR(1),f04 VARCHAR(16))`)
	execPG(t, conn, `CREATE TABLE m7_orders.column_only (allowed INT, private text)`)
	execPG(t, conn, `CREATE TABLE m7_orders.open_orders (id INT PRIMARY KEY)`)
	execPG(t, conn, `COMMENT ON TABLE m7_orders.biz_doc IS 'Current order ledger: one latest row per order'`)
	execPG(t, conn, `COMMENT ON TABLE m7_orders.open_orders IS 'Archived order snapshots'`)
	execPG(t, conn, `COMMENT ON COLUMN m7_orders.biz_doc.f01 IS 'Business order number'`)
	execPG(t, conn, `COMMENT ON COLUMN m7_orders.biz_doc.f02 IS 'Payment state: P means paid'`)
	execPG(t, conn, `COMMENT ON COLUMN m7_orders.biz_doc.f03 IS 'Shipping state: W means awaiting dispatch'`)
	execPG(t, conn, `COMMENT ON COLUMN m7_orders.biz_doc.f04 IS 'Internal note'`)
	execPG(t, conn, `COMMENT ON TABLE m7_orders.column_only IS 'Not selectable as a relation'`)
	execPG(t, conn, `INSERT INTO m7_orders.biz_doc (f01,f02,f03,f04) VALUES(711,'P','W','protected'),(712,'P','S','protected'),(713,'U','W','protected')`)
	execPG(t, conn, `GRANT USAGE ON SCHEMA m7_orders TO `+pgDiscRole)
	execPG(t, conn, `GRANT SELECT ON m7_orders.biz_doc TO `+pgDiscRole)
	execPG(t, conn, `GRANT SELECT (allowed) ON m7_orders.column_only TO `+pgDiscRole)
	execPG(t, conn, `GRANT SELECT ON m7_orders.open_orders TO `+pgDiscRole)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_M7_POSTGRESQL", pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 3))
	return []m7Target{{myID, "M7 MySQL Fixture", "mysql", mysqlDB, "", "M7_MYSQL", 701}, {pgID, "M7 PostgreSQL Fixture", "postgresql", pg.db, "m7_orders", "M7_POSTGRESQL", 711}}, db
}
