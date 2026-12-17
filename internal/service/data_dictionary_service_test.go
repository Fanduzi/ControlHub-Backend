package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/fan/controlhub/internal/model"
)

func TestInferEREdges_PhysicalFKPrecedenceAndNamingConventions(t *testing.T) {
	nodes := []model.ERGraphNode{
		{
			Table: "users",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "email", DataType: "varchar(255)"},
			},
		},
		{
			Table: "categories",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "parent_category_id", DataType: "bigint"},
				{Name: "category_id", DataType: "bigint"}, // self-table reference must be skipped!
			},
		},
		{
			Table: "statuses",
			Columns: []model.ERGraphColumn{
				{Name: "status_id", DataType: "int", IsPrimaryKey: true}, // <prefix>_id PK fallback!
			},
		},
		{
			Table: "merchant",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
			},
		},
		{
			Table: "orders",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "user_id", DataType: "bigint"},
				{Name: "category_id", DataType: "bigint"},
				{Name: "status_id", DataType: "int"},
				{Name: "merchant_id", DataType: "bigint"},
				{Name: "order_id", DataType: "bigint"}, // self-table reference -> skipped
				{Name: "orphan_id", DataType: "bigint"},
			},
		},
	}

	// Physical FK connects orders.merchant_id -> merchant.id.
	physical := []PhysicalEREdge{
		{
			SourceTable:  "orders",
			SourceColumn: "merchant_id",
			TargetTable:  "merchant",
			TargetColumn: "id",
		},
	}

	edges := InferEREdges("mysql", "shop_demo", "", nodes, physical)

	// Expect:
	// 1. Physical FK: orders.merchant_id -> merchant.id (must NOT also emit an inferred edge for merchant_id!)
	// 2. Inferred: orders.category_id -> categories.id (-y -> -ies)
	// 3. Inferred: orders.status_id -> statuses.status_id (-es + <prefix>_id PK)
	// 4. Inferred: orders.user_id -> users.id (-s + id PK)
	// Self-table (orders.order_id, categories.category_id) and orphan_id must NOT emit edges.
	if len(edges) != 4 {
		t.Fatalf("edges count = %d, want 4; edges=%+v", len(edges), edges)
	}

	// Physical FK appears first and sets IsForeignKey=true on orders.merchant_id.
	if edges[0].ID != "orders.merchant_id->merchant.id" || edges[0].RelationType != model.ERRelationForeignKey {
		t.Fatalf("edges[0] = %+v, want physical FK orders.merchant_id->merchant.id", edges[0])
	}
	var merchantColFK bool
	for _, n := range nodes {
		if n.Table == "orders" {
			for _, c := range n.Columns {
				if c.Name == "merchant_id" {
					merchantColFK = c.IsForeignKey
				}
			}
		}
	}
	if !merchantColFK {
		t.Fatal("expected orders.merchant_id IsForeignKey=true from physical FK")
	}

	wantInferred := map[string]string{
		"orders.category_id->categories.id":    "INNER JOIN `shop_demo`.`categories` AS b ON a.`category_id` = b.`id`",
		"orders.status_id->statuses.status_id": "INNER JOIN `shop_demo`.`statuses` AS b ON a.`status_id` = b.`status_id`",
		"orders.user_id->users.id":             "INNER JOIN `shop_demo`.`users` AS b ON a.`user_id` = b.`id`",
	}
	for _, e := range edges[1:] {
		if e.RelationType != model.ERRelationInferred {
			t.Fatalf("edge %s relationType = %s, want inferred", e.ID, e.RelationType)
		}
		wantFrag, ok := wantInferred[e.ID]
		if !ok {
			t.Fatalf("unexpected inferred edge %+v", e)
		}
		if !strings.Contains(e.JoinSQLSnippet, wantFrag) || !strings.HasSuffix(e.JoinSQLSnippet, "LIMIT 50;") {
			t.Fatalf("edge %s snippet = %q, want fragment %q and LIMIT 50;", e.ID, e.JoinSQLSnippet, wantFrag)
		}
		delete(wantInferred, e.ID)
	}
	if len(wantInferred) != 0 {
		t.Fatalf("missing expected inferred edges: %v", wantInferred)
	}
}

func TestBuildERJoinSQLSnippet_DialectSafeQuoting(t *testing.T) {
	mysqlUnqualified := BuildERJoinSQLSnippet("mysql", "", "", "odd`orders", "user`id", "users", "id")
	if !strings.Contains(mysqlUnqualified, "FROM `odd``orders` AS a") || !strings.Contains(mysqlUnqualified, "ON a.`user``id` = b.`id`") {
		t.Fatalf("mysql unqualified quoting unsafe: %s", mysqlUnqualified)
	}

	mysqlQualified := BuildERJoinSQLSnippet("mysql", "shop`db", "", "odd`orders", "user`id", "users", "id")
	if !strings.Contains(mysqlQualified, "FROM `shop``db`.`odd``orders` AS a") || !strings.Contains(mysqlQualified, "INNER JOIN `shop``db`.`users` AS b ON a.`user``id` = b.`id`") {
		t.Fatalf("mysql qualified quoting unsafe: %s", mysqlQualified)
	}

	pgPublicSQL := BuildERJoinSQLSnippet("postgresql", "appdb", "public", "orders", "user_id", `weird"users`, "id")
	if !strings.Contains(pgPublicSQL, `FROM "public"."orders" AS a`) || !strings.Contains(pgPublicSQL, `INNER JOIN "public"."weird""users" AS b ON a."user_id" = b."id"`) {
		t.Fatalf("pg public schema quoting unexpected: %s", pgPublicSQL)
	}

	pgCustomSchemaSQL := BuildERJoinSQLSnippet("postgresql", "appdb", `bill"ing`, "orders", "user_id", "users", "id")
	if !strings.Contains(pgCustomSchemaSQL, `FROM "bill""ing"."orders" AS a`) || !strings.Contains(pgCustomSchemaSQL, `INNER JOIN "bill""ing"."users" AS b`) {
		t.Fatalf("pg custom schema quoting unexpected: %s", pgCustomSchemaSQL)
	}
}

func TestInferEREdges_CaseSensitiveIdentities(t *testing.T) {
	nodes := []model.ERGraphNode{
		{
			Table: "Orders",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "Status", DataType: "text"},
			},
		},
		{
			Table: "orders",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "status", DataType: "text"},
			},
		},
		{
			Table: "OrderItems",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "OrderId", DataType: "bigint"},
				{Name: "orderid", DataType: "bigint"},
			},
		},
		{
			Table: "line_items",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "order_id", DataType: "bigint"}, // ambiguous between "Orders" and "orders" -> must NOT guess
			},
		},
	}

	physical := []PhysicalEREdge{
		{
			ConstraintName:  "fk_items_upper_orders",
			OrdinalPosition: 1,
			SourceTable:     "OrderItems",
			SourceColumn:    "OrderId",
			TargetTable:     "Orders",
			TargetColumn:    "id",
		},
		{
			ConstraintName:  "fk_items_lower_orders",
			OrdinalPosition: 1,
			SourceTable:     "OrderItems",
			SourceColumn:    "orderid",
			TargetTable:     "orders",
			TargetColumn:    "id",
		},
	}

	edges := InferEREdges("postgresql", "sales", "public", nodes, physical)
	if len(edges) != 2 {
		t.Fatalf("expected exactly 2 exact physical edges (and 0 ambiguous inferred), got %d: %+v", len(edges), edges)
	}
	byID := make(map[string]model.ERGraphEdge, len(edges))
	for _, e := range edges {
		byID[e.ID] = e
	}
	upperEdge, okUpper := byID["OrderItems.OrderId->Orders.id"]
	if !okUpper || upperEdge.TargetTable != "Orders" || !strings.Contains(upperEdge.JoinSQLSnippet, `INNER JOIN "public"."Orders" AS b ON a."OrderId" = b."id"`) {
		t.Fatalf("upper physical edge mismatch: %+v", upperEdge)
	}
	lowerEdge, okLower := byID["OrderItems.orderid->orders.id"]
	if !okLower || lowerEdge.TargetTable != "orders" || !strings.Contains(lowerEdge.JoinSQLSnippet, `INNER JOIN "public"."orders" AS b ON a."orderid" = b."id"`) {
		t.Fatalf("lower physical edge mismatch: %+v", lowerEdge)
	}
	for _, c := range nodes[2].Columns {
		if (c.Name == "OrderId" || c.Name == "orderid") && !c.IsForeignKey {
			t.Fatalf("expected OrderItems.%s IsForeignKey=true", c.Name)
		}
	}
}

func TestInferEREdges_CompositeFKAndMultipleFKsAndCompositePKRejected(t *testing.T) {
	nodes := []model.ERGraphNode{
		{
			Table: "orders",
			Columns: []model.ERGraphColumn{
				{Name: "tenant_id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
			},
		},
		{
			Table: "order_items",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "tenant_id", DataType: "bigint"},
				{Name: "order_id", DataType: "bigint"},
			},
		},
		{
			Table: "audit_logs",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "order_id", DataType: "bigint"}, // orders has composite PK -> must NOT infer!
			},
		},
		{
			Table: "warehouses",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
			},
		},
		{
			Table: "shipments",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "origin_warehouse_id", DataType: "bigint"},
				{Name: "dest_warehouse_id", DataType: "bigint"},
			},
		},
	}

	// Pass composite FK out of ordinal order (2 then 1) to verify OrdinalPosition ordering.
	physical := []PhysicalEREdge{
		{
			ConstraintName:  "fk_order_items_tenant_order",
			OrdinalPosition: 2,
			SourceTable:     "order_items",
			SourceColumn:    "order_id",
			TargetTable:     "orders",
			TargetColumn:    "id",
		},
		{
			ConstraintName:  "fk_order_items_tenant_order",
			OrdinalPosition: 1,
			SourceTable:     "order_items",
			SourceColumn:    "tenant_id",
			TargetTable:     "orders",
			TargetColumn:    "tenant_id",
		},
		{
			ConstraintName:  "fk_shipments_origin",
			OrdinalPosition: 1,
			SourceTable:     "shipments",
			SourceColumn:    "origin_warehouse_id",
			TargetTable:     "warehouses",
			TargetColumn:    "id",
		},
		{
			ConstraintName:  "fk_shipments_dest",
			OrdinalPosition: 1,
			SourceTable:     "shipments",
			SourceColumn:    "dest_warehouse_id",
			TargetTable:     "warehouses",
			TargetColumn:    "id",
		},
		// Two distinct constraints sharing identical columns must still keep unique deterministic IDs.
		{
			ConstraintName:  "fk_shipments_dest_dup",
			OrdinalPosition: 1,
			SourceTable:     "shipments",
			SourceColumn:    "dest_warehouse_id",
			TargetTable:     "warehouses",
			TargetColumn:    "id",
		},
	}

	edges := InferEREdges("mysql", "shop_demo", "", nodes, physical)
	if len(edges) != 4 {
		t.Fatalf("expected 4 edges (1 composite + 3 shipment FKs, 0 inferred onto composite PK), got %d: %+v", len(edges), edges)
	}

	// Verify composite FK edge.
	comp := edges[0]
	if comp.ID != "order_items.(tenant_id,order_id)->orders.(tenant_id,id)" {
		t.Fatalf("composite edge ID = %q, want order_items.(tenant_id,order_id)->orders.(tenant_id,id)", comp.ID)
	}
	if comp.SourceColumn != "tenant_id, order_id" || comp.TargetColumn != "tenant_id, id" || comp.RelationType != model.ERRelationForeignKey {
		t.Fatalf("composite edge columns/type mismatch: %+v", comp)
	}
	wantJoin := "FROM `shop_demo`.`order_items` AS a\nINNER JOIN `shop_demo`.`orders` AS b ON a.`tenant_id` = b.`tenant_id` AND a.`order_id` = b.`id`\nLIMIT 50;"
	if !strings.Contains(comp.JoinSQLSnippet, wantJoin) {
		t.Fatalf("composite joinSqlSnippet = %q, want %q", comp.JoinSQLSnippet, wantJoin)
	}
	for _, c := range nodes[1].Columns {
		if (c.Name == "tenant_id" || c.Name == "order_id") && !c.IsForeignKey {
			t.Fatalf("expected composite FK source column order_items.%s IsForeignKey=true", c.Name)
		}
	}

	// Verify all edge IDs are unique and audit_logs.order_id did not infer against composite PK orders.
	seenIDs := make(map[string]bool, len(edges))
	for _, e := range edges {
		if seenIDs[e.ID] {
			t.Fatalf("duplicate edge ID %q in %+v", e.ID, edges)
		}
		seenIDs[e.ID] = true
		if e.SourceTable == "audit_logs" {
			t.Fatalf("must not infer single-column join onto composite PK orders: %+v", e)
		}
	}
	if !seenIDs["shipments.origin_warehouse_id->warehouses.id"] ||
		!seenIDs["shipments.dest_warehouse_id->warehouses.id#fk_shipments_dest"] ||
		!seenIDs["shipments.dest_warehouse_id->warehouses.id#fk_shipments_dest_dup"] {
		t.Fatalf("unexpected shipment FK edge IDs: %+v", seenIDs)
	}
}

func TestInferEREdges_SkipInferredWhenSourceColumnBoundByPhysicalFK(t *testing.T) {
	nodes := []model.ERGraphNode{
		{
			Table: "accounts",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
			},
		},
		{
			Table: "users",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
			},
		},
		{
			Table: "orders",
			Columns: []model.ERGraphColumn{
				{Name: "id", DataType: "bigint", IsPrimaryKey: true},
				{Name: "user_id", DataType: "bigint"},
			},
		},
	}
	physical := []PhysicalEREdge{
		{
			ConstraintName:  "fk_orders_account",
			OrdinalPosition: 1,
			SourceTable:     "orders",
			SourceColumn:    "user_id",
			TargetTable:     "accounts",
			TargetColumn:    "id",
		},
	}

	edges := InferEREdges("mysql", "shop_demo", "", nodes, physical)
	if len(edges) != 1 {
		t.Fatalf("expected only 1 physical FK edge (no contradictory inferred edge to users), got %d: %+v", len(edges), edges)
	}
	if edges[0].ID != "orders.user_id->accounts.id" || edges[0].RelationType != model.ERRelationForeignKey {
		t.Fatalf("unexpected edge: %+v", edges[0])
	}
}

type fakeDataDictRepo struct {
	notes        []model.SchemaCatalogNote
	favorites    []model.FavoriteTable
	nextNoteID   uint64
	allowedRes   map[uint64]bool
	maxFavorites int
}

func (f *fakeDataDictRepo) ListNotes(_ context.Context, filter model.SchemaCatalogNoteFilter) ([]model.SchemaCatalogNote, error) {
	out := make([]model.SchemaCatalogNote, 0)
	for _, n := range f.notes {
		if filter.ResourceID > 0 && n.ResourceID != filter.ResourceID {
			continue
		}
		if filter.Database != "" && n.Database != filter.Database {
			continue
		}
		if filter.Schema != "" && n.Schema != filter.Schema {
			continue
		}
		if filter.Table != "" && n.Table != filter.Table {
			continue
		}
		out = append(out, n)
	}
	return out, nil
}

func (f *fakeDataDictRepo) SearchScopedNotes(_ context.Context, _ uint64, targetIDs []uint64, query string, limit int) ([]model.SchemaCatalogNote, error) {
	q := strings.ToLower(strings.TrimSpace(query))
	allow := make(map[uint64]bool, len(targetIDs))
	for _, id := range targetIDs {
		allow[id] = true
	}
	out := make([]model.SchemaCatalogNote, 0)
	for _, n := range f.notes {
		if len(targetIDs) > 0 && !allow[n.ResourceID] {
			continue
		}
		matched := strings.Contains(strings.ToLower(n.BusinessNote), q) ||
			strings.Contains(strings.ToLower(n.Table), q) ||
			strings.Contains(strings.ToLower(n.Column), q)
		for _, tag := range n.Tags {
			if strings.Contains(strings.ToLower(tag), q) {
				matched = true
			}
		}
		if matched {
			out = append(out, n)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (f *fakeDataDictRepo) ListNotesForTargets(_ context.Context, targetIDs []uint64) ([]model.SchemaCatalogNote, error) {
	set := make(map[uint64]bool, len(targetIDs))
	for _, id := range targetIDs {
		set[id] = true
	}
	out := make([]model.SchemaCatalogNote, 0)
	for _, n := range f.notes {
		if set[n.ResourceID] {
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *fakeDataDictRepo) ListFavoriteTableKeysForUser(_ context.Context, _ uint64) (map[model.TableIdentityKey]bool, error) {
	out := make(map[model.TableIdentityKey]bool, len(f.favorites))
	for _, fav := range f.favorites {
		out[model.TableIdentityKey{
			ResourceID: fav.ResourceID,
			Database:   fav.Database,
			Schema:     fav.Schema,
			Table:      fav.Table,
		}] = true
	}
	return out, nil
}

func (f *fakeDataDictRepo) UpsertNoteWithAudit(_ context.Context, actorUserID uint64, req model.SchemaCatalogNoteUpsertRequest) (model.SchemaCatalogNote, error) {
	if f.allowedRes != nil && !f.allowedRes[req.ResourceID] {
		return model.SchemaCatalogNote{}, ErrDataDictionaryResourceNotFound
	}
	now := time.Now().UTC()
	for i := range f.notes {
		n := &f.notes[i]
		if n.ResourceID == req.ResourceID && n.Database == req.Database && n.Schema == req.Schema && n.Table == req.Table && n.Column == req.Column {
			n.BusinessNote = req.BusinessNote
			n.Tags = append([]string{}, req.Tags...)
			n.UpdatedByUserID = &actorUserID
			n.UpdatedAt = now
			return *n, nil
		}
	}
	f.nextNoteID++
	note := model.SchemaCatalogNote{
		ID:                  f.nextNoteID,
		ResourceID:          req.ResourceID,
		ResourceDisplayName: "Orders MySQL",
		Engine:              "mysql",
		Environment:         "Staging",
		Database:            req.Database,
		Schema:              req.Schema,
		Table:               req.Table,
		Column:              req.Column,
		BusinessNote:        req.BusinessNote,
		Tags:                append([]string{}, req.Tags...),
		UpdatedByUserID:     &actorUserID,
		CreatedAt:           now,
		UpdatedAt:           now,
	}
	f.notes = append(f.notes, note)
	return note, nil
}

func (f *fakeDataDictRepo) DeleteNoteWithAudit(_ context.Context, _ uint64, noteID uint64) error {
	for i, n := range f.notes {
		if n.ID == noteID {
			if f.allowedRes != nil && !f.allowedRes[n.ResourceID] {
				return ErrDataDictionaryNoteNotFound
			}
			f.notes = append(f.notes[:i], f.notes[i+1:]...)
			return nil
		}
	}
	return ErrDataDictionaryNoteNotFound
}

func (f *fakeDataDictRepo) ListFavorites(_ context.Context, _ uint64, _ int) ([]model.FavoriteTable, error) {
	return append([]model.FavoriteTable{}, f.favorites...), nil
}

func (f *fakeDataDictRepo) UpsertFavorite(_ context.Context, _ uint64, req model.FavoriteTableUpsertRequest, maxPerUser int) (model.FavoriteTable, error) {
	if f.allowedRes != nil && !f.allowedRes[req.ResourceID] {
		return model.FavoriteTable{}, ErrDataDictionaryResourceNotFound
	}
	for _, existing := range f.favorites {
		if existing.ResourceID == req.ResourceID && existing.Database == req.Database && existing.Schema == req.Schema && existing.Table == req.Table {
			return existing, nil
		}
	}
	capLimit := maxPerUser
	if f.maxFavorites > 0 {
		capLimit = f.maxFavorites
	}
	if len(f.favorites) >= capLimit {
		return model.FavoriteTable{}, ErrFavoriteTableLimitExceeded
	}
	fav := model.FavoriteTable{
		ResourceID:          req.ResourceID,
		ResourceDisplayName: "Orders MySQL",
		Engine:              "mysql",
		Environment:         "Staging",
		Database:            req.Database,
		Schema:              req.Schema,
		Table:               req.Table,
		CreatedAt:           time.Now().UTC(),
	}
	f.favorites = append(f.favorites, fav)
	return fav, nil
}

func (f *fakeDataDictRepo) DeleteFavorite(_ context.Context, _ uint64, key model.FavoriteTableDeleteKey) error {
	for i, fav := range f.favorites {
		if fav.ResourceID == key.ResourceID && fav.Database == key.Database && fav.Schema == key.Schema && fav.Table == key.Table {
			f.favorites = append(f.favorites[:i], f.favorites[i+1:]...)
			return nil
		}
	}
	return nil
}

type fakeERInspector struct {
	snap RawERGraphSnapshot
	err  error
}

func (f fakeERInspector) InspectMySQL(_ context.Context, _, _ string, _ int) (RawERGraphSnapshot, error) {
	return f.snap, f.err
}

func (f fakeERInspector) InspectPG(_ context.Context, _ *pgx.ConnConfig, _, _, _ string, _ int) (RawERGraphSnapshot, error) {
	return f.snap, f.err
}

func TestDataDictionaryService_NotesRoleAndValidationAndFavoritesCap(t *testing.T) {
	repo := &fakeDataDictRepo{allowedRes: map[uint64]bool{12: true}}
	svc := NewDataDictionaryService(repo, nil, nil)

	viewer := AuthenticatedUser{ID: 43, Role: "viewer"}
	editor := AuthenticatedUser{ID: 7, Role: "editor"}

	// Viewer cannot upsert or delete business notes.
	if _, err := svc.UpsertNote(context.Background(), viewer, model.SchemaCatalogNoteUpsertRequest{
		ResourceID:   12,
		Database:     "shop_demo",
		Table:        "orders",
		Column:       "status",
		BusinessNote: "0=待支付, 1=已支付",
		Tags:         []string{"核心业务"},
	}); !errors.Is(err, ErrDataDictionaryForbidden) {
		t.Fatalf("viewer UpsertNote err = %v, want ErrDataDictionaryForbidden", err)
	}
	if err := svc.DeleteNote(context.Background(), viewer, 1); !errors.Is(err, ErrDataDictionaryForbidden) {
		t.Fatalf("viewer DeleteNote err = %v, want ErrDataDictionaryForbidden", err)
	}

	// Editor rejects >1000 rune note or >8 tags.
	if _, err := svc.UpsertNote(context.Background(), editor, model.SchemaCatalogNoteUpsertRequest{
		ResourceID:   12,
		Database:     "shop_demo",
		Table:        "orders",
		BusinessNote: strings.Repeat("注", 1001),
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("overlong note err = %v, want ErrValidationFailed", err)
	}
	if _, err := svc.UpsertNote(context.Background(), editor, model.SchemaCatalogNoteUpsertRequest{
		ResourceID:   12,
		Database:     "shop_demo",
		Table:        "orders",
		BusinessNote: "valid note",
		Tags:         []string{"1", "2", "3", "4", "5", "6", "7", "8", "9"},
	}); !errors.Is(err, ErrValidationFailed) {
		t.Fatalf("too many tags err = %v, want ErrValidationFailed", err)
	}

	// Editor upserts & updates idempotently.
	created, err := svc.UpsertNote(context.Background(), editor, model.SchemaCatalogNoteUpsertRequest{
		ResourceID:   12,
		Database:     "shop_demo",
		Table:        "orders",
		Column:       "status",
		BusinessNote: "  0=待支付, 1=已支付  ",
		Tags:         []string{" 核心业务 ", "订单状态", "核心业务"},
	})
	if err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	if created.BusinessNote != "0=待支付, 1=已支付" || len(created.Tags) != 2 {
		t.Fatalf("normalized note unexpected: %+v", created)
	}

	// Viewer CAN star favorite tables up to 100; 101st fails with ErrFavoriteTableLimitExceeded; re-starring existing succeeds!
	for i := 0; i < 100; i++ {
		if _, err := svc.UpsertFavorite(context.Background(), viewer, model.FavoriteTableUpsertRequest{
			ResourceID: 12,
			Database:   "shop_demo",
			Table:      "tbl_" + string(rune('a'+i/26)) + string(rune('a'+i%26)),
		}); err != nil {
			t.Fatalf("favorite #%d failed: %v", i+1, err)
		}
	}
	// Idempotent re-star at cap succeeds.
	if _, err := svc.UpsertFavorite(context.Background(), viewer, model.FavoriteTableUpsertRequest{
		ResourceID: 12,
		Database:   "shop_demo",
		Table:      "tbl_aa",
	}); err != nil {
		t.Fatalf("idempotent re-star at cap failed: %v", err)
	}
	// 101st distinct table fails.
	if _, err := svc.UpsertFavorite(context.Background(), viewer, model.FavoriteTableUpsertRequest{
		ResourceID: 12,
		Database:   "shop_demo",
		Table:      "tbl_overflow",
	}); !errors.Is(err, ErrFavoriteTableLimitExceeded) {
		t.Fatalf("101st favorite err = %v, want ErrFavoriteTableLimitExceeded", err)
	}
}

func TestDataDictionaryService_GetERGraphMergesNotesFavoritesAndScope(t *testing.T) {
	target := mysqlTarget("Staging")
	target.ResourceID = 12
	target.EnvironmentID = 2
	target.OwnerID = 5
	targetRepo := fakeTargetRepo{targets: []model.QueryTarget{target}}
	cred := enabledCred(model.QueryEnvPolicyNonProdOnly)
	execRepo := &fakeExecRepo{credentials: map[uint64]model.QueryCredentialMetadata{12: cred}}
	resolver := &fakeResolver{dsn: testResolverDSN}
	access := NewTargetAccessResolver(targetRepo, execRepo, resolver)

	dictRepo := &fakeDataDictRepo{
		allowedRes: map[uint64]bool{12: true},
		notes: []model.SchemaCatalogNote{
			{ID: 1, ResourceID: 12, Database: "shop_demo", Table: "orders", Column: "", BusinessNote: "核心交易主表", Tags: []string{"核心业务"}},
			{ID: 2, ResourceID: 12, Database: "shop_demo", Table: "orders", Column: "status", BusinessNote: "0=待支付, 1=已支付", Tags: []string{"订单状态"}},
		},
		favorites: []model.FavoriteTable{
			{ResourceID: 12, Database: "shop_demo", Table: "orders"},
		},
	}

	svc := NewDataDictionaryService(dictRepo, access, execRepo)
	svc.erInspector = fakeERInspector{
		snap: RawERGraphSnapshot{
			Database:    "shop_demo",
			Schema:      "",
			TotalTables: 2,
			Nodes: []model.ERGraphNode{
				{
					Table:   "orders",
					Comment: "订单主表",
					Columns: []model.ERGraphColumn{
						{Name: "id", DataType: "bigint", IsPrimaryKey: true},
						{Name: "user_id", DataType: "bigint"},
						{Name: "status", DataType: "tinyint"},
					},
				},
				{
					Table: "users",
					Columns: []model.ERGraphColumn{
						{Name: "id", DataType: "bigint", IsPrimaryKey: true},
					},
				},
			},
		},
	}

	// Out-of-scope AccessScope returns ErrSchemaTargetNotFound (404 isolation).
	otherEnvID := uint64(999)
	deniedCtx := model.WithAccessScope(context.Background(), model.ScopedAccessScope([]model.AccessScopeRule{{EnvironmentID: &otherEnvID}}))
	if _, err := svc.GetERGraph(deniedCtx, AuthenticatedUser{ID: 7, Role: "editor"}, 12, "shop_demo", "", 36); !errors.Is(err, ErrSchemaTargetNotFound) {
		t.Fatalf("out-of-scope GetERGraph err = %v, want ErrSchemaTargetNotFound", err)
	}

	// In-scope caller receives merged notes, isFavorite, and inferred orders.user_id -> users.id edge!
	resp, err := svc.GetERGraph(context.Background(), AuthenticatedUser{ID: 7, Role: "editor"}, 12, "shop_demo", "", 36)
	if err != nil {
		t.Fatalf("GetERGraph: %v", err)
	}
	if resp.TargetID != 12 || resp.Engine != "mysql" || len(resp.Nodes) != 2 || len(resp.Edges) != 1 {
		t.Fatalf("unexpected ER graph: %+v", resp)
	}
	if resp.Nodes[0].BusinessNote != "核心交易主表" || !resp.Nodes[0].IsFavorite || len(resp.Nodes[0].Tags) != 1 {
		t.Fatalf("orders node enrichment missing: %+v", resp.Nodes[0])
	}
	if resp.Nodes[0].Columns[2].BusinessNote != "0=待支付, 1=已支付" {
		t.Fatalf("orders.status column note missing: %+v", resp.Nodes[0].Columns[2])
	}
	if resp.Edges[0].ID != "orders.user_id->users.id" || resp.Edges[0].RelationType != model.ERRelationInferred {
		t.Fatalf("unexpected edge: %+v", resp.Edges[0])
	}
	if len(execRepo.auditEvents) != 1 || execRepo.auditEvents[0].etype != auditSchemaERGraphRead || execRepo.auditEvents[0].result != "success" {
		t.Fatalf("expected query.schema.er_graph.read audit, got %+v", execRepo.auditEvents)
	}
}

func TestSearchCatalog_EnrichesAndMergesChineseBusinessNotes(t *testing.T) {
	target := mysqlTarget("Staging")
	target.ResourceID = 12
	target.EnvironmentSlug = "staging"
	repo := fakeTargetRepo{targets: []model.QueryTarget{target}}
	credential := enabledCred(model.QueryEnvPolicyNonProdOnly)
	audit := &fakeExecRepo{credentials: map[uint64]model.QueryCredentialMetadata{12: credential}}
	clock := &fakeClock{t: time.Now()}
	cache := NewQuerySchemaCache(256, clock)
	// Seed cache with an empty live search result for "待支付" (live DB has no comments).
	key := cacheKey("catalog-search", 12, credential.CredentialRef, "", "", "", "待支付", 1, catalogRowLimit+1, false)
	cache.Set(key, []model.SchemaCatalogMatch{{Database: "shop_demo", Object: "orders", Kind: "table", Column: "status"}})

	dictRepo := &fakeDataDictRepo{
		notes: []model.SchemaCatalogNote{
			{
				ID:                  1,
				ResourceID:          12,
				ResourceDisplayName: target.DisplayName,
				Engine:              "mysql",
				Environment:         "Staging",
				Database:            "shop_demo",
				Table:               "orders",
				Column:              "status",
				BusinessNote:        "0=待支付, 1=已支付, 2=已退款",
				Tags:                []string{"核心业务", "订单状态"},
			},
			{
				ID:                  2,
				ResourceID:          12,
				ResourceDisplayName: target.DisplayName,
				Engine:              "mysql",
				Environment:         "Staging",
				Database:            "shop_demo",
				Table:               "payments",
				Column:              "pay_state",
				BusinessNote:        "待支付超时自动关闭",
				Tags:                []string{"支付"},
			},
		},
		favorites: []model.FavoriteTable{
			{ResourceID: 12, Database: "shop_demo", Table: "orders"},
		},
	}

	svc := NewQuerySchemaService(
		NewTargetAccessResolver(repo, audit, &fakeResolver{dsn: testResolverDSN}),
		nil,
		cache,
		audit,
		clock,
	).WithDataDictionaryReader(dictRepo)

	resp, err := svc.SearchCatalog(context.Background(), 44, NewQueryTargetService(repo), 0, "待支付")
	if err != nil {
		t.Fatalf("SearchCatalog: %v", err)
	}
	if len(resp.Items) != 2 {
		t.Fatalf("expected 2 merged items (1 live enriched + 1 note-only), got %d: %+v", len(resp.Items), resp.Items)
	}
	if resp.Items[0].Object != "orders" || resp.Items[0].BusinessNote != "0=待支付, 1=已支付, 2=已退款" || !resp.Items[0].IsFavorite || len(resp.Items[0].Tags) != 2 {
		t.Fatalf("live item not enriched with note + favorite: %+v", resp.Items[0])
	}
	if resp.Items[1].Object != "payments" || resp.Items[1].Column != "pay_state" || resp.Items[1].BusinessNote != "待支付超时自动关闭" || resp.Items[1].IsFavorite {
		t.Fatalf("note-only match not merged cleanly: %+v", resp.Items[1])
	}
}

type unfilteredFakeDataDictRepo struct {
	*fakeDataDictRepo
}

// Intentionally ignores targetIDs to prove SearchCatalog enforces target eligibility in Go too.
func (f unfilteredFakeDataDictRepo) SearchScopedNotes(ctx context.Context, envID uint64, _ []uint64, query string, limit int) ([]model.SchemaCatalogNote, error) {
	return f.fakeDataDictRepo.SearchScopedNotes(ctx, envID, nil, query, limit)
}

type fakePGConnectionLister struct {
	creds map[uint64][]model.QueryCredentialMetadata
}

func (f fakePGConnectionLister) ListCredentials(_ context.Context, resourceID uint64) ([]model.QueryCredentialMetadata, error) {
	return f.creds[resourceID], nil
}

func TestSearchCatalog_TargetEligibilityAndPGPerDatabaseReadiness(t *testing.T) {
	clock := &fakeClock{t: time.Now()}

	// 1. Empty eligible target list must return empty results cleanly and never leak notes.
	t.Run("empty eligible target list returns empty", func(t *testing.T) {
		emptyTargets := fakeTargetRepo{targets: nil}
		audit := &fakeExecRepo{}
		dictRepo := &fakeDataDictRepo{
			notes: []model.SchemaCatalogNote{
				{
					ID:           1,
					ResourceID:   99,
					Engine:       "redis",
					Environment:  "Production",
					Database:     "0",
					Table:        "session_keys",
					BusinessNote: "session cache token",
				},
			},
		}
		svc := NewQuerySchemaService(
			NewTargetAccessResolver(emptyTargets, audit, &fakeResolver{dsn: testResolverDSN}),
			nil,
			NewQuerySchemaCache(64, clock),
			audit,
			clock,
		).WithDataDictionaryReader(unfilteredFakeDataDictRepo{dictRepo})

		resp, err := svc.SearchCatalog(context.Background(), 44, NewQueryTargetService(emptyTargets), 0, "session")
		if err != nil {
			t.Fatalf("SearchCatalog: %v", err)
		}
		if len(resp.Items) != 0 || resp.TargetsChecked != 0 {
			t.Fatalf("empty eligible targets must return 0 items and 0 targetsChecked, got %+v", resp)
		}
	})

	// 2. Non-SQL (Redis) and Production target notes are excluded; PG readiness is tracked per (targetId, database).
	t.Run("excludes non-SQL notes and tracks PG readiness per database", func(t *testing.T) {
		pgTarget := mysqlTarget("Staging")
		pgTarget.ResourceID = 20
		pgTarget.DisplayName = "Billing PG Staging"
		pgTarget.EnvironmentTier = "staging"
		pgTarget.EnvironmentSlug = "staging"
		pgTarget.ConnectionContext.Engine = "postgresql"
		pgTarget.ConnectionContext.Host = "pg.internal"
		pgTarget.ConnectionContext.Port = 5432

		redisTarget := mysqlTarget("Staging")
		redisTarget.ResourceID = 99
		redisTarget.DisplayName = "Cache Redis Staging"
		redisTarget.EnvironmentTier = "staging"
		redisTarget.EnvironmentSlug = "staging"
		redisTarget.ConnectionContext.Engine = "redis"

		prodMySQL := mysqlTarget("Production")
		prodMySQL.ResourceID = 100
		prodMySQL.DisplayName = "Prod MySQL"
		prodMySQL.EnvironmentTier = "production"
		prodMySQL.EnvironmentSlug = "prod"
		prodMySQL.ConnectionContext.Engine = "mysql"

		targetRepo := fakeTargetRepo{targets: []model.QueryTarget{pgTarget, redisTarget, prodMySQL}}
		salesCred := model.QueryCredentialMetadata{
			ResourceID:        20,
			DatabaseName:      "sales",
			DefaultSchema:     "public",
			Engine:            "postgresql",
			CredentialRef:     "PG_SALES_RO",
			Enabled:           true,
			EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		}
		archiveCred := model.QueryCredentialMetadata{
			ResourceID:        20,
			DatabaseName:      "archive",
			DefaultSchema:     "public",
			Engine:            "postgresql",
			CredentialRef:     "PG_ARCHIVE_RO",
			Enabled:           false,
			EnvironmentPolicy: model.QueryEnvPolicyNonProdOnly,
		}
		execRepo := &fakeExecRepo{
			credentials: map[uint64]model.QueryCredentialMetadata{
				20: salesCred,
			},
		}
		cache := NewQuerySchemaCache(64, clock)
		// Seed live probe cache for enabled PG database `sales` (0 live hits so note-only hits prove readiness).
		salesKey := cacheKey("catalog-search", 20, salesCred.CredentialRef, "sales", "", "", "invoice", 1, catalogRowLimit+1, false)
		cache.Set(salesKey, []model.SchemaCatalogMatch{})

		dictRepo := &fakeDataDictRepo{
			notes: []model.SchemaCatalogNote{
				{
					ID:                  1,
					ResourceID:          20,
					ResourceDisplayName: "Billing PG Staging",
					Engine:              "postgresql",
					Environment:         "Staging",
					Database:            "sales",
					Schema:              "public",
					Table:               "invoices",
					Column:              "state",
					BusinessNote:        "Active invoice lifecycle state",
					Tags:                []string{"billing"},
				},
				{
					ID:                  2,
					ResourceID:          20,
					ResourceDisplayName: "Billing PG Staging",
					Engine:              "postgresql",
					Environment:         "Staging",
					Database:            "archive",
					Schema:              "public",
					Table:               "old_invoices",
					Column:              "state",
					BusinessNote:        "Archived invoice snapshot state",
					Tags:                []string{"archive"},
				},
				{
					ID:                  3,
					ResourceID:          99,
					ResourceDisplayName: "Cache Redis Staging",
					Engine:              "redis",
					Environment:         "Staging",
					Database:            "0",
					Table:               "invoice_cache",
					BusinessNote:        "Redis invoice cache keyspace",
				},
				{
					ID:                  4,
					ResourceID:          100,
					ResourceDisplayName: "Prod MySQL",
					Engine:              "mysql",
					Environment:         "Production",
					Database:            "prod_billing",
					Table:               "invoices",
					BusinessNote:        "Production invoice ledger",
				},
			},
		}

		connLister := fakePGConnectionLister{
			creds: map[uint64][]model.QueryCredentialMetadata{
				20: {salesCred, archiveCred},
			},
		}
		resolver := &fakeResolver{dsn: "postgres://reader:secret@pg.internal:5432/sales?sslmode=disable"}
		svc := NewQuerySchemaService(
			NewTargetAccessResolver(targetRepo, execRepo, resolver),
			nil,
			cache,
			execRepo,
			clock,
		).WithDataDictionaryReader(unfilteredFakeDataDictRepo{dictRepo})

		targetSvc := NewQueryTargetService(targetRepo).WithConnectionLister(connLister)
		resp, err := svc.SearchCatalog(context.Background(), 44, targetSvc, 0, "invoice")
		if err != nil {
			t.Fatalf("SearchCatalog: %v", err)
		}
		if resp.TargetsChecked != 1 {
			t.Fatalf("TargetsChecked = %d, want 1 (only eligible PG target)", resp.TargetsChecked)
		}
		if len(resp.Skipped) != 1 || resp.Skipped[0].TargetID != 20 || resp.Skipped[0].Database != "archive" || resp.Skipped[0].Reason != "credential_unavailable" {
			t.Fatalf("expected disabled archive DB to be skipped, got %+v", resp.Skipped)
		}
		if len(resp.Items) != 2 {
			t.Fatalf("expected exactly 2 PG note items (no Redis or Prod leak), got %d: %+v", len(resp.Items), resp.Items)
		}
		readinessByDB := make(map[string]string, len(resp.Items))
		for _, item := range resp.Items {
			if item.TargetID != 20 || item.Engine != "postgresql" {
				t.Fatalf("leaked or wrong-engine catalog item: %+v", item)
			}
			readinessByDB[item.Database] = item.Readiness
		}
		if readinessByDB["sales"] != string(model.ReadinessReady) {
			t.Fatalf("probed sales DB note readiness = %q, want ready", readinessByDB["sales"])
		}
		if readinessByDB["archive"] != "metadata_only" {
			t.Fatalf("disabled archive DB note readiness = %q, want metadata_only", readinessByDB["archive"])
		}
	})
}
