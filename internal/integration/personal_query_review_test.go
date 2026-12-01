//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
)

const aiHistoryPath = "/me/ai-query-executions"

type mcpReviewAnswer struct {
	ExecutionID uint64 `json:"executionId"`
	TargetID    uint64 `json:"targetId"`
	Engine      string `json:"engine"`
	ReviewPath  string `json:"reviewPath"`
	SQLHandoff  *struct {
		Filename  string `json:"filename"`
		Statement string `json:"statement"`
		Database  string `json:"database,omitempty"`
		Schema    string `json:"schema,omitempty"`
	} `json:"sqlHandoff"`
	Rows [][]any `json:"rows"`
}

func ownAIHistory(t *testing.T, handler http.Handler, login, query string) model.PersonalExecutionPage {
	t.Helper()
	r := doBearer(t, handler, http.MethodGet, aiHistoryPath+query, login)
	var page model.PersonalExecutionPage
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if r.Code != 200 || r.Header().Get("Cache-Control") != "no-store" || dec.Decode(&page) != nil || page.Items == nil {
		t.Fatalf("invalid personal history response, HTTP %d", r.Code)
	}
	return page
}

func checkOwnerExecution(t *testing.T, handler http.Handler, owner string, target, execution uint64, engine string, rows int) {
	t.Helper()
	page := ownAIHistory(t, handler, owner, "?executionId="+strconv.FormatUint(execution, 10))
	if len(page.Items) != 1 || page.NextBeforeID != 0 {
		t.Fatalf("expected a single %s personal execution", engine)
	}
	r := page.Items[0]
	if r.ExecutionID != execution || r.TargetID != target || r.Engine != engine || r.Status != model.QueryExecutionSuccess || r.RowCount != rows || r.CreatedAt.IsZero() || r.Principal == "" || r.TargetName == "" {
		t.Fatalf("unexpected %s execution metadata: %+v", engine, r)
	}
}

func TestPersonalQueryReviewHTTP(t *testing.T) {
	_, target, db := setupQuerySandboxTarget(t)
	const aliceEmail, bobEmail = "m6-alice@example.invalid", "m6-bob@example.invalid"
	alice := insertAuthzTestUser(t, db, aliceEmail, "editor")
	bob := insertAuthzTestUser(t, db, bobEmail, "editor")
	admin := insertAuthzTestUser(t, db, "m6-admin@example.invalid", "admin")
	for _, id := range []uint64{alice, bob, admin} {
		t.Cleanup(func() { deleteAuthzTestUser(t, db, id) })
	}
	mustExec(t, db, "UPDATE resources SET display_name='M6 Dispatch Ledger' WHERE id=?", target)
	mustExec(t, db, `CREATE TABLE m6_biz_doc(f01 INT PRIMARY KEY COMMENT '业务订单号', f02 CHAR(1) COMMENT '付款状态 P 为已付款', f03 CHAR(1) COMMENT '发货状态 W 为待发货', f04 VARCHAR(8) COMMENT '配送地区') COMMENT='当前订单履约台账，每个订单只保留最新状态'`)
	t.Cleanup(func() { mustExec(t, db, `DROP TABLE m6_biz_doc`) })
	mustExec(t, db, `CREATE TABLE m6_open_orders(id INT PRIMARY KEY) COMMENT='已归档订单快照'`)
	t.Cleanup(func() { mustExec(t, db, `DROP TABLE m6_open_orders`) })
	mustExec(t, db, `INSERT INTO m6_biz_doc VALUES (601,'P','W','east'),(602,'P','S','east'),(603,'P','W','west'),(604,'U','W','east')`)
	seedDisclosurePolicies(t, db, target, testDBName(t), "m6_biz_doc", "f01", "f02", "f03", "f04")
	seedDisclosurePolicies(t, db, target, testDBName(t), "m6_open_orders", "id")
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PersonalQueryTokens: true})
	h := api.NewRouter(deps)
	aliceLogin, bobLogin := mustLogin(t, h, aliceEmail, "secret123"), mustLogin(t, h, bobEmail, "secret123")
	adminLogin := mustLogin(t, h, "m6-admin@example.invalid", "secret123")
	token := issueCrossEngineToken(t, h, aliceLogin)
	client := crossEngineMCPClient(t, h)(token.Secret)
	var targets model.PersonalTargetPage
	if err := json.Unmarshal([]byte(personalMCPCall(t, client, "list_targets", map[string]any{"search": "M6 Dispatch Ledger"}, "")), &targets); err != nil || len(targets.Items) != 1 || targets.Items[0].ResourceID != target {
		t.Fatal("could not discover the fixture connection")
	}
	readSchema := func(args map[string]any) []model.PersonalSchemaTable {
		t.Helper()
		var metadata model.PersonalTableSchemaResponse
		if err := json.Unmarshal([]byte(personalMCPCall(t, client, "describe_table", args, "")), &metadata); err != nil {
			t.Fatal(err)
		}
		return metadata.Tables
	}
	var ledger string
	var archive bool
	for _, table := range readSchema(map[string]any{"targetId": target}) {
		if strings.Contains(table.Comment, "当前订单履约台账") {
			ledger = table.Name
		}
		archive = archive || strings.Contains(table.Comment, "已归档")
	}
	if ledger == "" || !archive || model.ValidateLegacyScopeIdentifier("table", ledger) != nil {
		t.Fatal("table comments must distinguish the current ledger from the archive")
	}
	detail := readSchema(map[string]any{"targetId": target, "table": ledger})
	if len(detail) != 1 {
		t.Fatal("missing table description")
	}
	fields := map[string]string{}
	for _, col := range detail[0].Columns {
		if model.ValidateLegacyScopeIdentifier("column", col.Name) != nil {
			t.Fatal("invalid fixture column")
		}
		fields[col.Comment] = col.Name
	}
	order, paid, shipping, region := fields["业务订单号"], fields["付款状态 P 为已付款"], fields["发货状态 W 为待发货"], fields["配送地区"]
	if order == "" || paid == "" || shipping == "" || region == "" {
		t.Fatal("business fields unavailable")
	}
	statement := fmt.Sprintf("SELECT %s FROM %s\nWHERE %s = 'P' AND %s = 'W'\nORDER BY %s", order, ledger, paid, shipping, order)
	var answer mcpReviewAnswer
	raw := personalMCPCall(t, client, "run_readonly_query", map[string]any{"targetId": target, "statement": statement}, "")
	if json.Unmarshal([]byte(raw), &answer) != nil || answer.SQLHandoff == nil || answer.SQLHandoff.Statement != statement || answer.SQLHandoff.Filename != fmt.Sprintf("query-%d.sql", answer.ExecutionID) || answer.TargetID != target || answer.Engine != "mysql" || fmt.Sprint(answer.Rows) != "[[601] [603]]" {
		t.Fatal("MCP did not return the original submitted SQL and expected orders")
	}
	if answer.ReviewPath != fmt.Sprintf("/query?targetId=%d&aiExecutionId=%d", target, answer.ExecutionID) {
		t.Fatal("review link contains incorrect context")
	}
	checkOwnerExecution(t, h, aliceLogin, target, answer.ExecutionID, "mysql", 2)
	lookup := fmt.Sprintf("?executionId=%d", answer.ExecutionID)
	for _, login := range []string{bobLogin, adminLogin} {
		if len(ownAIHistory(t, h, login, lookup).Items) != 0 {
			t.Fatal("foreign execution visible")
		}
	}
	if countWhere(t, db, `SELECT COUNT(*) FROM query_executions WHERE id=? AND actor_machine_principal_id=? AND actor_user_id IS NULL AND full_statement IS NULL`, answer.ExecutionID, token.Principal.ID) != 1 {
		t.Fatal("AI SQL retention or execution attribution changed")
	}
	mustPGError(t, doBearer(t, h, "GET", aiHistoryPath+lookup, token.Secret), 403, "machine_scope_denied")
	for _, param := range []string{"?executionId=0", "?executionId=1&beforeId=2", "?owner=1", "?beforeId=1&beforeId=2", "?executionId=18446744073709551616"} {
		mustPGError(t, doBearer(t, h, "GET", aiHistoryPath+param, aliceLogin), 400, "validation_failed")
	}
	if r := doBearerWithBody(t, h, "POST", fmt.Sprintf("/me/machine-credentials/%d/revoke", token.Credential.ID), aliceLogin, ""); r.Code != 204 {
		t.Fatal("revoke failed")
	}
	personalMCPCall(t, client, "run_readonly_query", map[string]any{"targetId": target, "statement": statement}, "machine_credential_revoked")
	checkOwnerExecution(t, h, aliceLogin, target, answer.ExecutionID, "mysql", 2)
	// These terminal records predate the review and have no quota reservation.
	other := issueCrossEngineToken(t, h, aliceLogin)
	for range model.PersonalExecutionPageSize {
		mustExec(t, db, `INSERT INTO query_executions(target_resource_id,actor_machine_principal_id,engine,statement_digest,statement_preview,status) VALUES (?,?, 'mysql','','','rejected')`, target, other.Principal.ID)
	}
	first := ownAIHistory(t, h, aliceLogin, "")
	if len(first.Items) != model.PersonalExecutionPageSize || first.NextBeforeID == 0 || first.NextBeforeID != first.Items[len(first.Items)-1].ExecutionID {
		t.Fatal("review pagination incomplete")
	}
	last := ownAIHistory(t, h, aliceLogin, fmt.Sprintf("?beforeId=%d", first.NextBeforeID))
	if len(last.Items) != 1 || last.Items[0].ExecutionID != answer.ExecutionID || last.NextBeforeID != 0 {
		t.Fatal("missing older revoked-principal execution")
	}

	if front := os.Getenv("CONTROLHUB_AI_REVIEW_BROWSER_CHECKOUT"); front != "" {
		server := httptest.NewServer(h)
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, "node", "scripts/e2e/personal-query-review.mjs", server.URL)
		payload, err := json.Marshal(struct {
			Answer mcpReviewAnswer `json:"answer"`
			Region string          `json:"region"`
		}{answer, region})
		if err != nil {
			t.Fatal(err)
		}
		cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = front, bytes.NewReader(payload), os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("workbench review: %v", err)
		}
		if countWhere(t, db, `SELECT COUNT(*) FROM query_executions WHERE target_resource_id=? AND actor_user_id=? AND actor_machine_principal_id IS NULL AND status='success' AND row_count=1`, target, alice) != 1 {
			t.Fatal("human rerun did not produce separate evidence")
		}
	}
}
