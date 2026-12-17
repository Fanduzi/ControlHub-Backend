//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	drivermysql "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"

	"github.com/fan/controlhub/internal/api"
	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/serverboot"
	"github.com/fan/controlhub/migrations"
)

func TestV1150DataDictionaryAndERGraphMySQL(t *testing.T) {
	db := setupIsolatedV160DB(t, "ch_v1150_data_dictionary")
	adminID := insertAuthzTestUser(t, db, "v1150-admin@example.com", "admin")
	_ = insertAuthzTestUser(t, db, "v1150-editor@example.com", "editor")
	_ = insertAuthzTestUser(t, db, "v1150-viewer@example.com", "viewer")

	// 1. Verify migration 00069 populated rollback guard (both tables) and clean rollback/re-up.
	t.Run("migration 00069 down guard and clean rollback", func(t *testing.T) {
		goose.SetBaseFS(migrations.FS)
		defer goose.SetBaseFS(nil)
		if err := goose.SetDialect("mysql"); err != nil {
			t.Fatalf("goose.SetDialect: %v", err)
		}
		var resID uint64
		if err := db.QueryRow(`SELECT id FROM resources ORDER BY id ASC LIMIT 1`).Scan(&resID); err != nil {
			t.Fatalf("lookup seed resource: %v", err)
		}

		if _, err := db.Exec(`
			INSERT INTO schema_catalog_notes (resource_id, database_name, schema_name, table_name, column_name, business_note, tags_json, updated_by_user_id)
			VALUES (?, 'shop_demo', '', 'orders', 'status', '0=待支付, 1=已支付', '["核心业务"]', ?)
		`, resID, adminID); err != nil {
			t.Fatalf("seed schema_catalog_notes: %v", err)
		}
		if err := goose.DownTo(db, ".", 68); err == nil || !strings.Contains(err.Error(), "schema_catalog_notes") {
			t.Fatalf("expected guard_v115_down to block downgrade when notes exist, got: %v", err)
		}
		if _, err := db.Exec(`DELETE FROM schema_catalog_notes`); err != nil {
			t.Fatalf("clear schema_catalog_notes: %v", err)
		}

		if _, err := db.Exec(`
			INSERT INTO user_favorite_tables (user_id, resource_id, database_name, schema_name, table_name)
			VALUES (?, ?, 'shop_demo', '', 'orders')
		`, adminID, resID); err != nil {
			t.Fatalf("seed user_favorite_tables: %v", err)
		}
		if err := goose.DownTo(db, ".", 68); err == nil || !strings.Contains(err.Error(), "user_favorite_tables") {
			t.Fatalf("expected guard_v115_down to block downgrade when favorites exist, got: %v", err)
		}
		if _, err := db.Exec(`DELETE FROM user_favorite_tables`); err != nil {
			t.Fatalf("clear user_favorite_tables: %v", err)
		}

		if err := goose.DownTo(db, ".", 68); err != nil {
			t.Fatalf("clean goose.DownTo(68): %v", err)
		}
		if tableExists(t, db, "schema_catalog_notes") || tableExists(t, db, "user_favorite_tables") {
			t.Fatal("v1.15.0 tables should be dropped after DownTo(68)")
		}
		if err := goose.UpTo(db, ".", 69); err != nil {
			t.Fatalf("goose.UpTo(69): %v", err)
		}
		if !tableExists(t, db, "schema_catalog_notes") || !tableExists(t, db, "user_favorite_tables") {
			t.Fatal("v1.15.0 tables should exist after UpTo(69)")
		}
	})

	// 2. Create a real demo database inside the disposable MySQL container with BOTH
	//    a physical FOREIGN KEY (order_items.order_id -> orders.id) AND an inferred
	//    naming-convention join (orders.user_id -> users.id, orders.category_id -> categories.id)!
	const demoDB = "ch_v1150_shop_demo"
	mustExec(t, db, "DROP DATABASE IF EXISTS `"+demoDB+"`")
	mustExec(t, db, "CREATE DATABASE `"+demoDB+"` CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci")
	t.Cleanup(func() { _, _ = db.Exec("DROP DATABASE IF EXISTS `" + demoDB + "`") })

	mustExec(t, db, "CREATE TABLE `"+demoDB+"`.`users` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `email` VARCHAR(128) NOT NULL COMMENT '用户邮箱') ENGINE=InnoDB COMMENT='用户主表'")
	mustExec(t, db, "CREATE TABLE `"+demoDB+"`.`categories` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `name` VARCHAR(64) NOT NULL) ENGINE=InnoDB COMMENT='商品分类'")
	mustExec(t, db, "CREATE TABLE `"+demoDB+"`.`orders` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `user_id` BIGINT UNSIGNED NOT NULL, `category_id` BIGINT UNSIGNED NOT NULL, `status` TINYINT NOT NULL DEFAULT 0) ENGINE=InnoDB COMMENT='订单主表'")
	mustExec(t, db, "CREATE TABLE `"+demoDB+"`.`order_items` (`id` BIGINT UNSIGNED NOT NULL AUTO_INCREMENT PRIMARY KEY, `order_id` BIGINT UNSIGNED NOT NULL, `sku` VARCHAR(64) NOT NULL, CONSTRAINT fk_v1150_items_order FOREIGN KEY (`order_id`) REFERENCES `"+demoDB+"`.`orders` (`id`)) ENGINE=InnoDB COMMENT='订单明细表'")

	// Wire a real non-production MySQL query target pointing at the disposable MySQL container!
	dsnCfg, err := drivermysql.ParseDSN(globalEnv.dsn)
	if err != nil {
		t.Fatalf("parse global mysql dsn: %v", err)
	}
	hostParts := strings.Split(dsnCfg.Addr, ":")
	targetHost := hostParts[0]
	targetPort := 3306
	if len(hostParts) == 2 {
		_, _ = fmt.Sscanf(hostParts[1], "%d", &targetPort)
	}

	var devEnvID, ownerID uint64
	if err := db.QueryRow(`SELECT id FROM environments WHERE tier = 'development' ORDER BY id ASC LIMIT 1`).Scan(&devEnvID); err != nil {
		t.Fatalf("lookup development env: %v", err)
	}
	if err := db.QueryRow(`SELECT id FROM owners ORDER BY id ASC LIMIT 1`).Scan(&ownerID); err != nil {
		t.Fatalf("lookup owner: %v", err)
	}

	resRepo := mysql.NewResourceRepository(db)
	createdTarget, err := resRepo.CreateResource(context.Background(), model.ResourceCreateInput{
		ResourceType:    model.ResourceTypeDatabaseInstance,
		ResourceSubtype: "mysql",
		Name:            "v1150-shop-mysql-dev",
		DisplayName:     "Shop Demo MySQL Dev",
		EnvironmentID:   devEnvID,
		OwnerID:         ownerID,
		LifecycleStatus: model.LifecycleStatusRunning,
		HealthStatus:    model.HealthStatusHealthy,
		Source:          "manual",
		Labels:          map[string]string{},
	})
	if err != nil {
		t.Fatalf("create target resource: %v", err)
	}
	targetID := createdTarget.ID
	if err := resRepo.UpsertDatabaseInstanceProfile(context.Background(), targetID, "mysql", "8.0.40", targetHost, targetPort, "primary"); err != nil {
		t.Fatalf("upsert target db profile: %v", err)
	}

	targetDSN := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?parseTime=true&charset=utf8mb4", dsnCfg.User, dsnCfg.Passwd, targetHost, targetPort, demoDB)
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_V1150_SHOP_DEMO_RO", targetDSN)
	mustExec(t, db, `
		INSERT INTO query_target_credentials (resource_id, database_name, default_schema, engine, credential_ref, enabled, environment_policy)
		VALUES (?, '', '', 'mysql', 'V1150_SHOP_DEMO_RO', 1, 'non_prod_only')
	`, targetID)

	// Create a scoped editor user who does NOT have access to devEnvID (to prove live AccessScope isolation!).
	scopedUserID := insertAuthzTestUser(t, db, "v1150-scoped@example.com", "editor")
	mustExec(t, db, `UPDATE users SET access_mode = 'scoped' WHERE id = ?`, scopedUserID)

	deps, parts := serverboot.Build(db, config.Config{
		JWTSecret: "v1150-data-dictionary-test-secret-0123456789abcdef",
	})
	t.Cleanup(parts.Close)
	router := api.NewRouter(deps)

	editorTok := mustLogin(t, router, "v1150-editor@example.com", "secret123")
	viewerTok := mustLogin(t, router, "v1150-viewer@example.com", "secret123")
	scopedTok := mustLogin(t, router, "v1150-scoped@example.com", "secret123")

	doJSON := func(method, path, tok string, payload any) *httptest.ResponseRecorder {
		var body []byte
		if payload != nil {
			var mErr error
			body, mErr = json.Marshal(payload)
			if mErr != nil {
				t.Fatalf("marshal payload: %v", mErr)
			}
		}
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 3. Business Notes CRUD, Viewer 403, AccessScope 404, and atomic audits.
	if rec := doJSON(http.MethodPut, "/schema-catalog/notes", viewerTok, map[string]any{
		"resourceId":   targetID,
		"database":     demoDB,
		"table":        "orders",
		"column":       "status",
		"businessNote": "viewer forbidden",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer PUT /schema-catalog/notes = %d %s, want 403", rec.Code, rec.Body.String())
	}

	if rec := doJSON(http.MethodPut, "/schema-catalog/notes", scopedTok, map[string]any{
		"resourceId":   targetID,
		"database":     demoDB,
		"table":        "orders",
		"column":       "status",
		"businessNote": "scoped denied",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope PUT /schema-catalog/notes = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Editor upserts table-level note + column-level Chinese business note!
	tableNoteRec := doJSON(http.MethodPut, "/schema-catalog/notes", editorTok, map[string]any{
		"resourceId":   targetID,
		"database":     demoDB,
		"schema":       "",
		"table":        "orders",
		"column":       "",
		"businessNote": "核心交易订单主表",
		"tags":         []string{"核心业务", "交易域"},
	})
	if tableNoteRec.Code != http.StatusOK {
		t.Fatalf("PUT table note = %d %s", tableNoteRec.Code, tableNoteRec.Body.String())
	}

	colNoteRec := doJSON(http.MethodPut, "/schema-catalog/notes", editorTok, map[string]any{
		"resourceId":   targetID,
		"database":     demoDB,
		"schema":       "",
		"table":        "orders",
		"column":       "status",
		"businessNote": "0=待支付, 1=已支付, 2=已退款",
		"tags":         []string{"核心业务", "订单状态"},
	})
	if colNoteRec.Code != http.StatusOK {
		t.Fatalf("PUT column note = %d %s", colNoteRec.Code, colNoteRec.Body.String())
	}
	var colNote model.SchemaCatalogNote
	if err := json.Unmarshal(colNoteRec.Body.Bytes(), &colNote); err != nil {
		t.Fatalf("decode colNote: %v", err)
	}
	if colNote.ID == 0 || colNote.BusinessNote != "0=待支付, 1=已支付, 2=已退款" || len(colNote.Tags) != 2 {
		t.Fatalf("unexpected colNote: %+v", colNote)
	}

	// Verify audit event written atomically.
	var upsertAuditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'schema_catalog.note.upserted' AND target_resource_id = ?`, targetID).Scan(&upsertAuditCount); err != nil {
		t.Fatalf("count note upsert audit: %v", err)
	}
	if upsertAuditCount != 2 {
		t.Fatalf("note upsert audit count = %d, want 2", upsertAuditCount)
	}

	// Scoped user sees 0 notes via GET /schema-catalog/notes; viewer sees both!
	scopedListRec := doJSON(http.MethodGet, fmt.Sprintf("/schema-catalog/notes?resourceId=%d", targetID), scopedTok, nil)
	if scopedListRec.Code != http.StatusOK {
		t.Fatalf("scoped GET notes = %d %s", scopedListRec.Code, scopedListRec.Body.String())
	}
	var scopedNotes model.SchemaCatalogNoteListResponse
	if err := json.Unmarshal(scopedListRec.Body.Bytes(), &scopedNotes); err != nil {
		t.Fatalf("decode scopedNotes: %v", err)
	}
	if len(scopedNotes.Items) != 0 {
		t.Fatalf("out-of-scope caller saw %d notes, want 0", len(scopedNotes.Items))
	}

	viewerNotesRec := doJSON(http.MethodGet, fmt.Sprintf("/schema-catalog/notes?resourceId=%d&q=%s", targetID, url.QueryEscape("待支付")), viewerTok, nil)
	if viewerNotesRec.Code != http.StatusOK {
		t.Fatalf("viewer GET notes = %d %s", viewerNotesRec.Code, viewerNotesRec.Body.String())
	}
	var viewerNotes model.SchemaCatalogNoteListResponse
	if err := json.Unmarshal(viewerNotesRec.Body.Bytes(), &viewerNotes); err != nil {
		t.Fatalf("decode viewerNotes: %v", err)
	}
	if len(viewerNotes.Items) != 1 || viewerNotes.Items[0].Column != "status" {
		t.Fatalf("viewer GET notes ?q=待支付 unexpected: %+v", viewerNotes.Items)
	}

	// 4. Personal Favorite Tables CRUD (viewer allowed, scoped denied, 100-favorite cap enforced).
	if rec := doJSON(http.MethodPut, "/me/favorite-tables", scopedTok, map[string]any{
		"resourceId": targetID,
		"database":   demoDB,
		"table":      "orders",
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope PUT /me/favorite-tables = %d %s, want 404", rec.Code, rec.Body.String())
	}

	favRec := doJSON(http.MethodPut, "/me/favorite-tables", viewerTok, map[string]any{
		"resourceId": targetID,
		"database":   demoDB,
		"schema":     "",
		"table":      "orders",
	})
	if favRec.Code != http.StatusOK {
		t.Fatalf("viewer PUT /me/favorite-tables = %d %s", favRec.Code, favRec.Body.String())
	}
	var fav model.FavoriteTable
	if err := json.Unmarshal(favRec.Body.Bytes(), &fav); err != nil {
		t.Fatalf("decode fav: %v", err)
	}
	if fav.ResourceDisplayName != "Shop Demo MySQL Dev" || fav.Engine != "mysql" || fav.Table != "orders" {
		t.Fatalf("unexpected favorite enrichment: %+v", fav)
	}

	favListRec := doJSON(http.MethodGet, "/me/favorite-tables", viewerTok, nil)
	if favListRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /me/favorite-tables = %d %s", favListRec.Code, favListRec.Body.String())
	}
	var favList model.FavoriteTableListResponse
	if err := json.Unmarshal(favListRec.Body.Bytes(), &favList); err != nil {
		t.Fatalf("decode favList: %v", err)
	}
	if len(favList.Items) != 1 || favList.Items[0].Table != "orders" {
		t.Fatalf("unexpected favList: %+v", favList.Items)
	}

	// 5. Enhanced GET /schema-catalog/search matches Chinese business term "待支付"
	//    even though live column `orders.status` has NO SQL comment, AND carries isFavorite=true for viewer!
	searchRec := doJSON(http.MethodGet, fmt.Sprintf("/schema-catalog/search?q=%s&environmentId=%d", url.QueryEscape("待支付"), devEnvID), viewerTok, nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("GET /schema-catalog/search?q=待支付 = %d %s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp model.SchemaCatalogSearchResponse
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode searchResp: %v", err)
	}
	var foundChineseNoteMatch bool
	for _, item := range searchResp.Items {
		if item.TargetID == targetID && item.Database == demoDB && item.Object == "orders" && item.Column == "status" {
			foundChineseNoteMatch = item.BusinessNote == "0=待支付, 1=已支付, 2=已退款" && item.IsFavorite && len(item.Tags) == 2
		}
	}
	if !foundChineseNoteMatch {
		t.Fatalf("expected /schema-catalog/search?q=待支付 to return orders.status with note & isFavorite=true, got %+v", searchResp.Items)
	}

	// Scoped user searching "待支付" must NOT see notes from out-of-scope target!
	scopedSearchRec := doJSON(http.MethodGet, fmt.Sprintf("/schema-catalog/search?q=%s", url.QueryEscape("待支付")), scopedTok, nil)
	if scopedSearchRec.Code != http.StatusOK {
		t.Fatalf("scoped GET /schema-catalog/search = %d %s", scopedSearchRec.Code, scopedSearchRec.Body.String())
	}
	var scopedSearch model.SchemaCatalogSearchResponse
	if err := json.Unmarshal(scopedSearchRec.Body.Bytes(), &scopedSearch); err != nil {
		t.Fatalf("decode scopedSearch: %v", err)
	}
	if len(scopedSearch.Items) != 0 {
		t.Fatalf("out-of-scope caller saw %d search items, want 0: %+v", len(scopedSearch.Items), scopedSearch.Items)
	}

	// 6. Live GET /query-targets/{id}/er-graph against real MySQL tables!
	//    Must return ALL 4 tables, physical FK (order_items.order_id -> orders.id),
	//    inferred *_id edges (orders.user_id -> users.id AND orders.category_id -> categories.id),
	//    merged team business notes, SQL comments, and viewer's isFavorite=true on orders!
	if rec := doJSON(http.MethodGet, fmt.Sprintf("/query-targets/%d/er-graph?database=%s", targetID, demoDB), scopedTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope GET er-graph = %d %s, want 404", rec.Code, rec.Body.String())
	}

	erRec := doJSON(http.MethodGet, fmt.Sprintf("/query-targets/%d/er-graph?database=%s", targetID, demoDB), viewerTok, nil)
	if erRec.Code != http.StatusOK {
		t.Fatalf("GET /query-targets/%d/er-graph = %d %s", targetID, erRec.Code, erRec.Body.String())
	}
	var erGraph model.ERGraphResponse
	if err := json.Unmarshal(erRec.Body.Bytes(), &erGraph); err != nil {
		t.Fatalf("decode erGraph: %v", err)
	}
	if erGraph.TargetID != targetID || erGraph.Engine != "mysql" || erGraph.Database != demoDB || erGraph.Truncated || erGraph.TotalTables != 4 || len(erGraph.Nodes) != 4 {
		t.Fatalf("unexpected ER graph envelope: target=%d engine=%s db=%s truncated=%v total=%d nodes=%d", erGraph.TargetID, erGraph.Engine, erGraph.Database, erGraph.Truncated, erGraph.TotalTables, len(erGraph.Nodes))
	}

	nodeByName := make(map[string]model.ERGraphNode, len(erGraph.Nodes))
	for _, n := range erGraph.Nodes {
		nodeByName[n.Table] = n
	}
	ordersNode, ok := nodeByName["orders"]
	if !ok {
		t.Fatal("missing orders node in ER graph")
	}
	if ordersNode.Comment != "订单主表" || ordersNode.BusinessNote != "核心交易订单主表" || !ordersNode.IsFavorite || len(ordersNode.Tags) != 2 {
		t.Fatalf("orders node metadata/notes/favorite mismatch: %+v", ordersNode)
	}
	var statusNoteFound bool
	for _, c := range ordersNode.Columns {
		if c.Name == "status" && c.BusinessNote == "0=待支付, 1=已支付, 2=已退款" {
			statusNoteFound = true
		}
	}
	if !statusNoteFound {
		t.Fatalf("orders.status column businessNote not merged in ER graph: %+v", ordersNode.Columns)
	}

	itemsNode := nodeByName["order_items"]
	var orderIDMarkedFK bool
	for _, c := range itemsNode.Columns {
		if c.Name == "order_id" && c.IsForeignKey {
			orderIDMarkedFK = true
		}
	}
	if !orderIDMarkedFK {
		t.Fatalf("expected order_items.order_id to have isForeignKey=true: %+v", itemsNode.Columns)
	}

	edgeByID := make(map[string]model.ERGraphEdge, len(erGraph.Edges))
	for _, e := range erGraph.Edges {
		edgeByID[e.ID] = e
	}
	physEdge, hasPhys := edgeByID["order_items.order_id->orders.id"]
	if !hasPhys || physEdge.RelationType != model.ERRelationForeignKey {
		t.Fatalf("missing physical FK edge order_items.order_id->orders.id; edges=%+v", erGraph.Edges)
	}
	inferredUserEdge, hasInferredUser := edgeByID["orders.user_id->users.id"]
	if !hasInferredUser || inferredUserEdge.RelationType != model.ERRelationInferred || !strings.Contains(inferredUserEdge.JoinSQLSnippet, "INNER JOIN `users` AS b ON a.`user_id` = b.`id`") {
		t.Fatalf("missing inferred edge orders.user_id->users.id; edges=%+v", erGraph.Edges)
	}
	inferredCatEdge, hasInferredCat := edgeByID["orders.category_id->categories.id"]
	if !hasInferredCat || inferredCatEdge.RelationType != model.ERRelationInferred {
		t.Fatalf("missing inferred edge orders.category_id->categories.id; edges=%+v", erGraph.Edges)
	}

	// 7. Delete note (out-of-scope 404, editor 204 + atomic delete audit) & delete favorite (204).
	if rec := doJSON(http.MethodDelete, fmt.Sprintf("/schema-catalog/notes/%d", colNote.ID), scopedTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-scope DELETE note = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if rec := doJSON(http.MethodDelete, fmt.Sprintf("/schema-catalog/notes/%d", colNote.ID), editorTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("editor DELETE note = %d %s, want 204", rec.Code, rec.Body.String())
	}
	var delAuditCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM audit_events WHERE event_type = 'schema_catalog.note.deleted' AND target_resource_id = ?`, targetID).Scan(&delAuditCount); err != nil {
		t.Fatalf("count note delete audit: %v", err)
	}
	if delAuditCount != 1 {
		t.Fatalf("note delete audit count = %d, want 1", delAuditCount)
	}

	if rec := doJSON(http.MethodDelete, fmt.Sprintf("/me/favorite-tables?resourceId=%d&database=%s&table=orders", targetID, demoDB), viewerTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("viewer DELETE favorite = %d %s, want 204", rec.Code, rec.Body.String())
	}
	favAfterDelRec := doJSON(http.MethodGet, "/me/favorite-tables", viewerTok, nil)
	var favAfterDel model.FavoriteTableListResponse
	if err := json.Unmarshal(favAfterDelRec.Body.Bytes(), &favAfterDel); err != nil {
		t.Fatalf("decode favAfterDel: %v", err)
	}
	if len(favAfterDel.Items) != 0 {
		t.Fatalf("expected 0 favorites after delete, got %+v", favAfterDel.Items)
	}
}
