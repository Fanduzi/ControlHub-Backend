//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/mcpserver"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/internal/service"
)

func TestV110Wave3_MySQL80_AgentGovernedMCP_EndToEnd(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v110_w3_mcp")
	adminDB := setupTestDB(t)

	const (
		stgSchema  = "v110_w3_stg"
		devSchema  = "v110_w3_dev"
		prodSchema = "v110_w3_prod"
		roUser     = "v110_w3_ro"
		roPass     = "v110-w3-ro-secret"
	)
	for _, s := range []string{stgSchema, devSchema, prodSchema} {
		dropDatabase(t, adminDB, s)
		createDatabase(t, adminDB, s)
		schemaName := s
		t.Cleanup(func() { dropDatabase(t, adminDB, schemaName) })
	}

	// Seed staging (orders + hidden_vault), dev (orders with only id), prod (orders).
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL DEFAULT 'open',
			email VARCHAR(128) NULL,
			ssn_secret VARCHAR(64) NULL
		) ENGINE=InnoDB
	`, stgSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.hidden_vault (
			id BIGINT NOT NULL PRIMARY KEY,
			secret_key VARCHAR(128) NOT NULL
		) ENGINE=InnoDB
	`, stgSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY
		) ENGINE=InnoDB
	`, devSchema))
	mustExec(t, adminDB, fmt.Sprintf(`
		CREATE TABLE %s.orders (
			id BIGINT NOT NULL PRIMARY KEY,
			status VARCHAR(32) NOT NULL DEFAULT 'open'
		) ENGINE=InnoDB
	`, prodSchema))

	mustExec(t, adminDB, fmt.Sprintf(`CREATE USER IF NOT EXISTS '%s'@'%%' IDENTIFIED BY '%s'`, roUser, roPass))
	for _, s := range []string{stgSchema, devSchema, prodSchema} {
		mustExec(t, adminDB, fmt.Sprintf(`GRANT SELECT ON %s.* TO '%s'@'%%'`, s, roUser))
	}
	mustExec(t, adminDB, `FLUSH PRIVILEGES`)

	rootCfg, err := mysqldriver.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse mysql dsn: %v", err)
	}
	mysqlHost, mysqlPortStr, err := net.SplitHostPort(rootCfg.Addr)
	if err != nil {
		t.Fatalf("split mysql addr %q: %v", rootCfg.Addr, err)
	}
	mysqlPort, err := strconv.Atoi(mysqlPortStr)
	if err != nil {
		t.Fatalf("parse mysql port: %v", err)
	}

	adminID := insertAuthzTestUser(t, db, "v110-w3-admin@example.com", "admin")
	editorID := insertAuthzTestUser(t, db, "v110-w3-editor@example.com", "editor")
	editor2ID := insertAuthzTestUser(t, db, "v110-w3-editor2@example.com", "editor")
	viewerID := insertAuthzTestUser(t, db, "v110-w3-viewer@example.com", "viewer")
	_, _, _ = adminID, editor2ID, viewerID

	var stgEnvID, devEnvID, prodEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'staging' ORDER BY id ASC LIMIT 1`).Scan(&stgEnvID); err != nil {
		t.Fatalf("find staging env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		devEnvID = stgEnvID
	}
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'production' ORDER BY id ASC LIMIT 1`).Scan(&prodEnvID); err != nil {
		t.Fatalf("find prod env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("find owner: %v", err)
	}

	clk := &v180StepClock{now: time.Now().UTC().Truncate(30 * time.Second).Add(15 * time.Second)}
	keyBytes := []byte("0123456789abcdef0123456789abcdef")
	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret:                 authzIntegrationSecret,
		CredentialEncryptionKeyID: "k1",
		CredentialEncryptionKey:   keyBytes,
		PersonalQueryTokens:       true,
		SQLExec: config.SQLExecConfig{
			IsProduction:  false,
			AllowPrivate:  true,
			AllowLoopback: true,
		},
	})
	defer parts.Close()
	deps.AuthService.WithClock(clk.Now)
	parts.UserMFAService.WithClock(clk)
	deps.QueryExecutionAuth.Clock = clk.Now
	router := api.NewRouter(deps)

	adminToken := mustLogin(t, router, "v110-w3-admin@example.com", "secret123")
	editorToken := mustLogin(t, router, "v110-w3-editor@example.com", "secret123")
	editor2Token := mustLogin(t, router, "v110-w3-editor2@example.com", "secret123")
	viewerToken := mustLogin(t, router, "v110-w3-viewer@example.com", "secret123")

	createDBCI := func(name string, envID uint64) model.Resource {
		t.Helper()
		rec := doWave2JSON(t, router, http.MethodPost, "/resources", adminToken, map[string]any{
			"resourceType": "database_instance", "resourceSubtype": "mysql",
			"name": name, "displayName": name,
			"environmentId": envID, "ownerId": ownerID,
			"lifecycleStatus": "running", "healthStatus": "healthy", "source": "manual",
			"profile": map[string]any{"engine": "mysql", "host": mysqlHost, "port": mysqlPort},
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create CI %s = %d %s", name, rec.Code, rec.Body.String())
		}
		var out model.Resource
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}

	stgCI := createDBCI("v110-w3-stg-mysql", stgEnvID)
	devCI := createDBCI("v110-w3-dev-mysql", devEnvID)
	prodCI := createDBCI("v110-w3-prod-mysql", prodEnvID)

	bindRO := func(resID uint64, ref, schema, policy string) {
		t.Helper()
		body := map[string]any{"credentialRef": ref, "enabled": true, "environmentPolicy": policy}
		if policy == "all_environments" {
			body["confirmAllEnvironments"] = true
		}
		if r := doWave2JSON(t, router, http.MethodPut, fmt.Sprintf("/query-targets/%d/credential", resID), adminToken, body); r.Code != http.StatusOK {
			t.Fatalf("PUT credential %s = %d %s", ref, r.Code, r.Body.String())
		}
		dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true", roUser, roPass, mysqlHost, mysqlPort, schema)
		if r := doWave2JSON(t, router, http.MethodPut, "/admin/query-credential-secrets/"+ref, adminToken, map[string]any{"dsn": dsn}); r.Code != http.StatusOK {
			t.Fatalf("PUT secret %s = %d %s", ref, r.Code, r.Body.String())
		}
	}
	bindRO(stgCI.ID, "V110_W3_STG_RO", stgSchema, "non_prod_only")
	bindRO(devCI.ID, "V110_W3_DEV_RO", devSchema, "non_prod_only")
	bindRO(prodCI.ID, "V110_W3_PROD_RO", prodSchema, "all_environments")

	// Seed disclosure policies: stg orders.id + orders.status = raw_copy_allowed, orders.email = masked_no_copy (ssn_secret absent -> blocked).
	// dev orders.id = raw_copy_allowed.
	for _, pol := range []map[string]any{
		{"targetResourceId": stgCI.ID, "databaseName": stgSchema, "objectName": "orders", "columnName": "id", "mode": "raw_copy_allowed"},
		{"targetResourceId": stgCI.ID, "databaseName": stgSchema, "objectName": "orders", "columnName": "status", "mode": "raw_copy_allowed"},
		{"targetResourceId": stgCI.ID, "databaseName": stgSchema, "objectName": "orders", "columnName": "email", "mode": "masked_no_copy"},
		{"targetResourceId": devCI.ID, "databaseName": devSchema, "objectName": "orders", "columnName": "id", "mode": "raw_copy_allowed"},
	} {
		if r := doWave2JSON(t, router, http.MethodPost, "/query-disclosure-policies", adminToken, pol); r.Code != http.StatusCreated && r.Code != http.StatusOK {
			t.Fatalf("seed disclosure policy = %d %s", r.Code, r.Body.String())
		}
	}

	// 1. Personal token issuance with all 9 scopes succeeds for editor; rejected for viewer and service principal.
	issueRec := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", editorToken, map[string]any{
		"name":         "editor-agent-all9",
		"lifetimeDays": 7,
		"scopes": []string{
			"inventory:read", "relations:read", "governed-select",
			"investigations:read", "investigations:draft", "ops:read",
			"postmortem:draft", "sql_change:draft", "query_access:request",
		},
	})
	if issueRec.Code != http.StatusCreated {
		t.Fatalf("issue 9-scope personal token = %d %s", issueRec.Code, issueRec.Body.String())
	}
	var issued model.MachineCredentialIssue
	_ = json.Unmarshal(issueRec.Body.Bytes(), &issued)
	personalToken := issued.Secret
	personalPrincipalID := issued.Principal.ID

	if r := doWave2JSON(t, router, http.MethodPost, "/me/machine-principals", viewerToken, map[string]any{
		"name": "viewer-nope", "scopes": []string{"sql_change:draft"},
	}); r.Code != http.StatusForbidden {
		t.Fatalf("viewer personal token = %d, want 403", r.Code)
	}
	if r := doWave2JSON(t, router, http.MethodPost, "/admin/machine-principals", adminToken, map[string]any{
		"name": "svc-nope", "scopes": []string{"sql_change:draft"},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("service principal sql_change:draft = %d, want 400", r.Code)
	}

	// 2. GET /mcp/capabilities returns deterministic scopes + hardDeniedActions.
	capRec := doWave2JSON(t, router, http.MethodGet, "/mcp/capabilities", personalToken, nil)
	if capRec.Code != http.StatusOK {
		t.Fatalf("GET /mcp/capabilities = %d %s", capRec.Code, capRec.Body.String())
	}
	var capResp model.MCPCapabilitiesResponse
	_ = json.Unmarshal(capRec.Body.Bytes(), &capResp)
	if capResp.PrincipalID != personalPrincipalID || capResp.PersonalOwnerID != editorID || !capResp.NonProdSQLOnly || len(capResp.HardDeniedActions) < 7 {
		t.Fatalf("unexpected capabilities response: %+v", capResp)
	}

	// 3. POST /changes/sql-draft: non-prod succeeds with actor_machine_principal_id + machine audit; prod blocked 403.
	draftRec := doWave2JSON(t, router, http.MethodPost, "/changes/sql-draft", personalToken, map[string]any{
		"targetResourceId": stgCI.ID, "databaseName": stgSchema, "engine": "mysql",
		"title": "Agent DDL Draft", "changeType": "database_ddl",
		"sql": "ALTER TABLE orders ADD COLUMN region_code VARCHAR(32) NULL",
	})
	if draftRec.Code != http.StatusCreated {
		t.Fatalf("POST /changes/sql-draft non-prod = %d %s", draftRec.Code, draftRec.Body.String())
	}
	var draftResp model.ChangeSQLDraftCreateResponse
	_ = json.Unmarshal(draftRec.Body.Bytes(), &draftResp)
	if draftResp.Change.ActorMachinePrincipalID == nil || *draftResp.Change.ActorMachinePrincipalID != personalPrincipalID {
		t.Fatalf("change actorMachinePrincipalId = %v, want %d", draftResp.Change.ActorMachinePrincipalID, personalPrincipalID)
	}
	if draftResp.Precheck.ActorMachinePrincipalID == nil || *draftResp.Precheck.ActorMachinePrincipalID != personalPrincipalID {
		t.Fatalf("precheck actorMachinePrincipalId = %v, want %d", draftResp.Precheck.ActorMachinePrincipalID, personalPrincipalID)
	}

	// Verify machine-attributed audit event exists with actor_user_id IS NULL.
	var auditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'change.sql_draft.created' AND actor_user_id IS NULL AND actor_machine_principal_id = ?`, personalPrincipalID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("machine audit count = %d err=%v, want 1", auditCount, err)
	}

	// Prod target blocked for personal token.
	if r := doWave2JSON(t, router, http.MethodPost, "/changes/sql-draft", personalToken, map[string]any{
		"targetResourceId": prodCI.ID, "databaseName": prodSchema, "engine": "mysql",
		"title": "Prod Draft", "changeType": "database_ddl",
		"sql": "ALTER TABLE orders ADD COLUMN x INT NULL",
	}); r.Code != http.StatusForbidden {
		t.Fatalf("POST /changes/sql-draft prod = %d %s, want 403", r.Code, r.Body.String())
	}

	// 4. POST /changes/{id}/sql-prechecks: own agent draft succeeds (live inspection); human draft denied (404).
	preRec := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", draftResp.Change.ID), personalToken, map[string]any{
		"engine": "mysql", "targetResourceId": stgCI.ID, "database": stgSchema,
		"sql": "ALTER TABLE orders ADD COLUMN region_code VARCHAR(32) NULL",
	})
	if preRec.Code != http.StatusCreated {
		t.Fatalf("POST /changes/{id}/sql-prechecks own agent draft = %d %s", preRec.Code, preRec.Body.String())
	}
	var preResp model.ChangeSQLPrecheck
	_ = json.Unmarshal(preRec.Body.Bytes(), &preResp)
	if preResp.ActorMachinePrincipalID == nil || *preResp.ActorMachinePrincipalID != personalPrincipalID || preResp.LiveCheckStatus != model.LiveCheckStatusSucceeded {
		t.Fatalf("unexpected precheck response: %+v", preResp)
	}

	// Human-created draft cannot have prechecks attached by personal token (404).
	humanDraftRec := doWave2JSON(t, router, http.MethodPost, "/changes/sql-draft", editorToken, map[string]any{
		"targetResourceId": stgCI.ID, "databaseName": stgSchema, "engine": "mysql",
		"title": "Human Draft", "changeType": "database_ddl",
		"sql": "ALTER TABLE orders ADD COLUMN h INT NULL",
	})
	if humanDraftRec.Code != http.StatusCreated {
		t.Fatalf("human draft = %d %s", humanDraftRec.Code, humanDraftRec.Body.String())
	}
	var humanDraft model.ChangeSQLDraftCreateResponse
	_ = json.Unmarshal(humanDraftRec.Body.Bytes(), &humanDraft)
	if r := doWave2JSON(t, router, http.MethodPost, fmt.Sprintf("/changes/%d/sql-prechecks", humanDraft.Change.ID), personalToken, map[string]any{
		"engine": "mysql", "sql": "ALTER TABLE orders ADD COLUMN h INT NULL",
	}); r.Code != http.StatusNotFound {
		t.Fatalf("personal precheck on human draft = %d %s, want 404", r.Code, r.Body.String())
	}

	// 5. POST /query/schema-diff: non-prod personal diff filters strictly to raw_copy_allowed (zero hidden leakage); prod -> 403; create-change -> 403.
	diffRec := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", personalToken, map[string]any{
		"sourceTargetId": stgCI.ID, "sourceDatabase": stgSchema,
		"targetTargetId": devCI.ID, "targetDatabase": devSchema,
	})
	if diffRec.Code != http.StatusOK {
		t.Fatalf("personal schema-diff = %d %s", diffRec.Code, diffRec.Body.String())
	}
	diffBody := diffRec.Body.String()
	if !strings.Contains(diffBody, `"visibilityFiltered":true`) {
		t.Fatalf("missing visibilityFiltered:true in %s", diffBody)
	}
	for _, secret := range []string{"email", "ssn_secret", "hidden_vault", "secret_key"} {
		if strings.Contains(diffBody, secret) {
			t.Fatalf("hidden metadata %q leaked in personal schema-diff: %s", secret, diffBody)
		}
	}
	if r := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff", personalToken, map[string]any{
		"sourceTargetId": stgCI.ID, "sourceDatabase": stgSchema,
		"targetTargetId": prodCI.ID, "targetDatabase": prodSchema,
	}); r.Code != http.StatusForbidden {
		t.Fatalf("personal schema-diff touching prod = %d, want 403", r.Code)
	}
	if r := doWave2JSON(t, router, http.MethodPost, "/query/schema-diff/create-change", personalToken, map[string]any{}); r.Code != http.StatusForbidden {
		t.Fatalf("personal schema-diff/create-change = %d, want 403", r.Code)
	}

	// 6. GET /query/disclosure-explain: personal gets shareable_only (id, status only; zero email/ssn_secret); admin gets full_admin (4 cols).
	maskPath := fmt.Sprintf("/query/disclosure-explain?targetResourceId=%d&databaseName=%s&tableName=orders", stgCI.ID, stgSchema)
	pMaskRec := doWave2JSON(t, router, http.MethodGet, maskPath, personalToken, nil)
	if pMaskRec.Code != http.StatusOK {
		t.Fatalf("personal disclosure-explain = %d %s", pMaskRec.Code, pMaskRec.Body.String())
	}
	var pMask model.DisclosureExplainResponse
	_ = json.Unmarshal(pMaskRec.Body.Bytes(), &pMask)
	if pMask.VisibilityScope != model.DisclosureExplainVisibilityShareableOnly || len(pMask.Columns) != 2 {
		t.Fatalf("personal disclosure-explain = %+v, want shareable_only with 2 cols", pMask)
	}
	if strings.Contains(pMaskRec.Body.String(), "email") || strings.Contains(pMaskRec.Body.String(), "ssn_secret") {
		t.Fatalf("hidden columns leaked in personal disclosure-explain: %s", pMaskRec.Body.String())
	}

	aMaskRec := doWave2JSON(t, router, http.MethodGet, maskPath, adminToken, nil)
	if aMaskRec.Code != http.StatusOK {
		t.Fatalf("admin disclosure-explain = %d %s", aMaskRec.Code, aMaskRec.Body.String())
	}
	var aMask model.DisclosureExplainResponse
	_ = json.Unmarshal(aMaskRec.Body.Bytes(), &aMask)
	if aMask.VisibilityScope != model.DisclosureExplainVisibilityFullAdmin || len(aMask.Columns) != 4 {
		t.Fatalf("admin disclosure-explain = %+v, want full_admin with 4 cols", aMask)
	}

	// 7. POST/GET /query-access-requests + IM one-click approval hard-blocked for agent-origin rows.
	// Seed another user's request to prove scope=mine isolation.
	if r := doWave2JSON(t, router, http.MethodPost, "/query-access-requests", editor2Token, map[string]any{
		"kind": "target_access", "targetResourceId": stgCI.ID,
		"reason": "other user request", "requestedDurationMinutes": 60,
	}); r.Code != http.StatusCreated {
		t.Fatalf("editor2 query-access-request = %d %s", r.Code, r.Body.String())
	}

	qarRec := doWave2JSON(t, router, http.MethodPost, "/query-access-requests", personalToken, map[string]any{
		"kind": "target_access", "targetResourceId": stgCI.ID,
		"reason": "agent requesting temporary read access", "requestedDurationMinutes": 60,
	})
	if qarRec.Code != http.StatusCreated {
		t.Fatalf("personal query-access-request = %d %s", qarRec.Code, qarRec.Body.String())
	}
	var qar model.QueryAccessRequest
	_ = json.Unmarshal(qarRec.Body.Bytes(), &qar)
	if qar.ActorMachinePrincipalID == nil || *qar.ActorMachinePrincipalID != personalPrincipalID || qar.RequesterUserID != editorID {
		t.Fatalf("unexpected agent query access request: %+v", qar)
	}

	// export_exception blocked for personal token.
	if r := doWave2JSON(t, router, http.MethodPost, "/query-access-requests", personalToken, map[string]any{
		"kind": "export_exception", "targetResourceId": stgCI.ID,
		"reason": "export forbidden", "requestedDurationMinutes": 60,
	}); r.Code != http.StatusForbidden {
		t.Fatalf("personal export_exception = %d, want 403", r.Code)
	}

	// GET /query-access-requests?scope=all returns strictly editor's own row.
	qarListRec := doWave2JSON(t, router, http.MethodGet, "/query-access-requests?scope=all", personalToken, nil)
	if qarListRec.Code != http.StatusOK {
		t.Fatalf("personal list query-access-requests = %d %s", qarListRec.Code, qarListRec.Body.String())
	}
	var qarList model.QueryAccessRequestListResponse
	_ = json.Unmarshal(qarListRec.Body.Bytes(), &qarList)
	if len(qarList.Items) != 1 || qarList.Items[0].ID != qar.ID {
		t.Fatalf("personal list leaked foreign rows: %+v", qarList.Items)
	}

	// Prove IM one-click approval rejects BOTH agent-origin change (even if execution_kind='manual')
	// AND agent-origin query access request.
	mustExec(t, db, fmt.Sprintf(`UPDATE change_requests SET status = 'pending_approval', execution_kind = 'manual' WHERE id = %d`, draftResp.Change.ID))
	imRepo := mysql.NewIMApprovalRepository(db)
	imAdmin := service.AuthenticatedUser{ID: adminID, Role: "admin"}
	imAudit := service.IMApprovalAuditContext{Provider: "wecom"}
	if _, err := imRepo.ProcessIMChangeDecision(context.Background(), imAdmin, draftResp.Change.ID, 0, model.IMCallbackActionApprove, "im approve attempt", imAudit, clk.Now()); !errors.Is(err, service.ErrIMCallbackProductionForbidden) {
		t.Fatalf("IM approve agent-origin change err = %v, want ErrIMCallbackProductionForbidden", err)
	}
	if _, err := imRepo.ProcessIMQueryAccessDecision(context.Background(), imAdmin, qar.ID, 0, model.IMCallbackActionApprove, "im approve attempt", imAudit, clk.Now()); !errors.Is(err, service.ErrIMCallbackProductionForbidden) {
		t.Fatalf("IM approve agent-origin query access err = %v, want ErrIMCallbackProductionForbidden", err)
	}

	// 8. End-to-end controlhub-mcp in-memory client against live httptest.Server!
	ts := httptest.NewServer(router)
	defer ts.Close()
	up, err := mcpserver.NewUpstream(ts.URL, personalToken, true)
	if err != nil {
		t.Fatalf("NewUpstream: %v", err)
	}
	srvPipe, cliPipe := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewFullServer(up).Connect(t.Context(), srvPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp server: %v", err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "w3-integration-client", Version: "1"}, nil).Connect(t.Context(), cliPipe, nil)
	if err != nil {
		t.Fatalf("connect mcp client: %v", err)
	}
	defer func() { _ = cs.Close() }()

	callMCP := func(name string, args map[string]any) string {
		t.Helper()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("MCP %s err: %v", name, err)
		}
		if res.IsError {
			t.Fatalf("MCP %s returned tool error: %+v", name, res.Content)
		}
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String()
	}

	if out := callMCP("get_mcp_capabilities", map[string]any{}); !strings.Contains(out, `"sql_change:draft"`) {
		t.Fatalf("MCP get_mcp_capabilities unexpected: %s", out)
	}
	if out := callMCP("lint_sql_change", map[string]any{"engine": "mysql", "sql": "ALTER TABLE orders ADD COLUMN tag VARCHAR(16) NULL"}); !strings.Contains(out, `"statementCount":1`) {
		t.Fatalf("MCP lint_sql_change unexpected: %s", out)
	}
	mcpDraftOut := callMCP("create_sql_change_draft", map[string]any{
		"targetResourceId": stgCI.ID, "databaseName": stgSchema, "engine": "mysql",
		"title": "MCP Client Draft", "changeType": "database_ddl",
		"sql": "ALTER TABLE orders ADD COLUMN tag VARCHAR(16) NULL",
	})
	var mcpDraft model.ChangeSQLDraftCreateResponse
	if err := json.Unmarshal([]byte(mcpDraftOut), &mcpDraft); err != nil || mcpDraft.Change.ID == 0 {
		t.Fatalf("MCP create_sql_change_draft unexpected: %s err=%v", mcpDraftOut, err)
	}
	if out := callMCP("run_sql_change_precheck", map[string]any{
		"changeId": mcpDraft.Change.ID, "engine": "mysql",
		"targetResourceId": stgCI.ID, "database": stgSchema,
		"sql": "ALTER TABLE orders ADD COLUMN tag VARCHAR(16) NULL",
	}); !strings.Contains(out, `"liveCheckStatus":"succeeded"`) {
		t.Fatalf("MCP run_sql_change_precheck unexpected: %s", out)
	}
	if out := callMCP("diff_database_schema", map[string]any{
		"sourceTargetId": stgCI.ID, "sourceDatabase": stgSchema,
		"targetTargetId": devCI.ID, "targetDatabase": devSchema,
	}); !strings.Contains(out, `"visibilityFiltered":true`) || strings.Contains(out, "ssn_secret") {
		t.Fatalf("MCP diff_database_schema unexpected: %s", out)
	}
	if out := callMCP("explain_column_masking", map[string]any{
		"targetResourceId": stgCI.ID, "databaseName": stgSchema, "tableName": "orders",
	}); !strings.Contains(out, `"shareable_only"`) || strings.Contains(out, "email") {
		t.Fatalf("MCP explain_column_masking unexpected: %s", out)
	}
	if out := callMCP("list_my_query_access_requests", map[string]any{}); !strings.Contains(out, fmt.Sprintf(`"id":%d`, qar.ID)) {
		t.Fatalf("MCP list_my_query_access_requests unexpected: %s", out)
	}
	if out := callMCP("request_query_access", map[string]any{
		"targetResourceId": stgCI.ID, "reason": "mcp e2e jit request", "requestedDurationMinutes": 60,
	}); !strings.Contains(out, `"/query-access-requests"`) {
		t.Fatalf("MCP request_query_access unexpected: %s", out)
	}
}
