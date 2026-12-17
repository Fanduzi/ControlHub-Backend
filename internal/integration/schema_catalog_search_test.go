//go:build integration

package integration

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/serverboot"
)

func TestSchemaCatalogSearchHTTP(t *testing.T) {
	_, mysqlID, db := setupSchemaSandboxTarget(t)
	mustExec(t, db, "CREATE TABLE IF NOT EXISTS query_e2e.catalog_orders (order_id BIGINT PRIMARY KEY, private_value VARCHAR(64))")
	mustExec(t, db, "INSERT IGNORE INTO query_e2e.catalog_orders VALUES (763686, 'synthetic-not-catalog-metadata')")
	mustExec(t, db, "DROP TABLE IF EXISTS query_e2e.comment_overlap_orders")
	mustExec(t, db, "CREATE TABLE query_e2e.comment_overlap_orders (id BIGINT PRIMARY KEY, status VARCHAR(32) COMMENT '0=pending, 1=paid') COMMENT='Order status history'")
	t.Cleanup(func() { _, _ = db.Exec("DROP TABLE IF EXISTS query_e2e.comment_overlap_orders") })
	userID := insertAuthzTestUser(t, db, "catalog-editor@example.com", "editor")
	t.Cleanup(func() { deleteAuthzTestUser(t, db, userID) })
	pg := newPGDiscFixtureOn(t, "postgres:16-alpine")
	// The shared integration database accumulates other suites' staging
	// targets. Search the disposable development scope for this scenario.
	var environmentID uint64
	if err := db.QueryRow("SELECT id FROM environments WHERE slug = 'dev'").Scan(&environmentID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, "UPDATE resources SET environment_id = ?, name = '00-catalog-mysql' WHERE id = ?", environmentID, mysqlID)
	pgID := createPGInstance(t, db, "00-catalog-pg", environmentID, pg.host, pg.port)
	insertPGCredential(t, db, pgID, pg.db, "app", "CATALOG_PG", true, string(model.QueryEnvPolicyNonProdOnly))
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_CATALOG_PG", pgKeywordDSN(pg.host, pg.port, pg.db, pgDiscRole, pgStmtPassword, 5))
	admin := connectPG(t, pg.host, pg.port, pg.db, pgMetaAdminUser, pgMetaAdminPassword)
	execPG(t, admin, "CREATE TABLE app.catalog_orders (order_id BIGINT PRIMARY KEY, private_value TEXT)")
	execPG(t, admin, "GRANT SELECT (order_id) ON app.catalog_orders TO "+pgDiscRole)
	execPG(t, admin, "CREATE TABLE app.comment_overlap_orders (id BIGINT PRIMARY KEY, status TEXT)")
	execPG(t, admin, "COMMENT ON TABLE app.comment_overlap_orders IS 'Order status history'")
	execPG(t, admin, "COMMENT ON COLUMN app.comment_overlap_orders.status IS '0=pending, 1=paid'")
	execPG(t, admin, "GRANT SELECT (status) ON app.comment_overlap_orders TO "+pgDiscRole)

	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, PGHTTPEntries: true})
	router := api.NewRouter(deps)
	const path = "/query-schema-search?q=order_id"
	mustPGError(t, doBearer(t, router, http.MethodGet, path, ""), 401, "unauthorized")
	token := mustLogin(t, router, "catalog-editor@example.com", "secret123")
	search := func(path string) model.SchemaCatalogSearchResponse {
		t.Helper()
		var result model.SchemaCatalogSearchResponse
		path += fmt.Sprintf("&environmentId=%d", environmentID)
		mustPGBody(t, doBearer(t, router, http.MethodGet, path, token), 200, &result)
		return result
	}
	assertLocations := func(result model.SchemaCatalogSearchResponse, wantMySQL, wantPG bool) {
		t.Helper()
		var foundMySQL, foundPG bool
		for _, item := range result.Items {
			if item.Column != "order_id" || item.Object != "catalog_orders" {
				continue
			}
			foundMySQL = foundMySQL || item.TargetID == mysqlID && item.Database == "query_e2e" && item.Schema == ""
			foundPG = foundPG || item.TargetID == pgID && item.Database == pg.db && item.Schema == "app"
		}
		if foundMySQL != wantMySQL || foundPG != wantPG {
			t.Fatalf("unexpected results for MySQL/PG: %v/%v, skips=%+v", foundMySQL, foundPG, result.Skipped)
		}
	}
	assertLocations(search(path), true, true)
	for _, item := range search("/query-schema-search?q=private_value").Items {
		if item.TargetID == pgID {
			t.Fatalf("PG column without SELECT appeared in search: %+v", item)
		}
	}
	if items := search("/query-schema-search?q=synthetic-not-catalog-metadata").Items; len(items) != 0 {
		t.Fatal("catalog search matched row content")
	}
	// An identical request stays cacheable but still emits attributed evidence.
	assertLocations(search(path), true, true)
	if count := countWhere(t, db, "SELECT COUNT(*) FROM audit_events WHERE actor_user_id = ? AND target_resource_id = ? AND event_type = 'query.schema.catalog.searched' AND result = 'success'", userID, pgID); count != 4 {
		t.Fatalf("expected one event per target and request, including cache hits, got %d", count)
	}
	// Regression (P1 #3): a matching table comment ("Order status history") must
	// NEVER erase the matching column hit (`orders.status`) on either MySQL or PG.
	for _, endpoint := range []string{"/query-schema-search?q=status", "/schema-catalog/search?q=status"} {
		statusResp := search(endpoint)
		var mysqlTableHit, mysqlColHit, pgTableHit, pgColHit bool
		for _, item := range statusResp.Items {
			if item.Object != "comment_overlap_orders" {
				continue
			}
			switch {
			case item.TargetID == mysqlID && item.Database == "query_e2e" && item.Column == "" && item.Comment == "Order status history":
				mysqlTableHit = true
			case item.TargetID == mysqlID && item.Database == "query_e2e" && item.Column == "status" && item.Comment == "0=pending, 1=paid":
				mysqlColHit = true
			case item.TargetID == pgID && item.Database == pg.db && item.Schema == "app" && item.Column == "" && item.Comment == "Order status history":
				pgTableHit = true
			case item.TargetID == pgID && item.Database == pg.db && item.Schema == "app" && item.Column == "status" && item.Comment == "0=pending, 1=paid":
				pgColHit = true
			}
		}
		if !mysqlTableHit || !mysqlColHit || !pgTableHit || !pgColHit {
			t.Fatalf("%s lost table or column hit (mysqlTbl=%v mysqlCol=%v pgTbl=%v pgCol=%v): items=%+v", endpoint, mysqlTableHit, mysqlColHit, pgTableHit, pgColHit, statusResp.Items)
		}
	}
	mustExec(t, db, "UPDATE query_target_credentials SET enabled = 0 WHERE resource_id = ?", pgID)
	result := search(path)
	assertLocations(result, true, false)
	for _, skip := range result.Skipped {
		if skip.TargetID == pgID && skip.Reason == "credential_unavailable" {
			return
		}
	}
	t.Fatal("disabled cached connection was not reported as skipped")
}
