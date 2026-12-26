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
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestMongoWorksheetHTTP(t *testing.T) {
	db := setupTestDB(t)
	ctx := t.Context()
	address, rootPassword, caPEM, tlsConfig := startMongoWorksheetFixture(t)
	readerPassword := mongoRandomSecret(t, 12)

	root := mongoFixtureClient(t, address, "root", rootPassword, "admin", tlsConfig)
	admin := root.Database("admin")
	demo := root.Database("demo")
	orders := demo.Collection("orders")
	events := demo.Collection("shipment_events")
	findPrivilege := func(collection string) bson.D {
		return bson.D{
			{Key: "resource", Value: bson.D{{Key: "db", Value: "demo"}, {Key: "collection", Value: collection}}},
			{Key: "actions", Value: bson.A{"find"}},
		}
	}

	// Custom role: find on demo.orders only, mirroring the product docs.
	var roleOut bson.M
	if err := demo.RunCommand(ctx, bson.D{
		{Key: "createRole", Value: "worksheetReader"},
		{Key: "privileges", Value: bson.A{findPrivilege("orders"), findPrivilege("shipment_events")}},
		{Key: "roles", Value: bson.A{}},
	}).Decode(&roleOut); err != nil {
		t.Fatalf("create worksheetReader role: %v", err)
	}
	if err := demo.RunCommand(ctx, bson.D{
		{Key: "createUser", Value: "reader"},
		{Key: "pwd", Value: readerPassword},
		{Key: "roles", Value: bson.A{bson.D{{Key: "role", Value: "worksheetReader"}, {Key: "db", Value: "demo"}}}},
	}).Decode(&roleOut); err != nil {
		t.Fatalf("create reader: %v", err)
	}
	reader := mongoFixtureClient(t, address, "reader", readerPassword, "demo", tlsConfig)
	// The find-only role must not write, cross collections, or aggregate-write.
	for _, command := range []bson.D{
		{{Key: "insert", Value: "orders"}, {Key: "documents", Value: bson.A{bson.D{{Key: "x", Value: 1}}}}},
		{{Key: "find", Value: "secrets"}, {Key: "filter", Value: bson.D{}}},
		{{Key: "aggregate", Value: "orders"}, {Key: "pipeline", Value: bson.A{bson.D{{Key: "$out", Value: "o2"}}}}, {Key: "cursor", Value: bson.D{}}},
	} {
		if err := reader.Database("demo").RunCommand(ctx, command).Err(); mongoErrCode(err) != 13 {
			t.Fatalf("reader role allowed %v: %v", command[0].Value, err)
		}
	}

	// Seed: 300k ordinary docs, one 2 MiB-note doc, one known _id doc, and an
	// unapproved collection.
	seedStart := time.Now()
	for _, idx := range []mongo.IndexModel{
		{Keys: bson.D{{Key: "orderNo", Value: 1}}, Options: options.Index().SetName("orderNo_1").SetUnique(true)},
		{Keys: bson.D{{Key: "status", Value: 1}}, Options: options.Index().SetName("status_1")},
		{Keys: bson.D{{Key: "status", Value: 1}, {Key: "amount", Value: -1}}, Options: options.Index().SetName("status_1_amount_-1")},
	} {
		if _, err := orders.Indexes().CreateOne(ctx, idx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := events.Indexes().CreateOne(ctx, mongo.IndexModel{Keys: bson.D{{Key: "orderNo", Value: 1}, {Key: "_id", Value: 1}}}); err != nil {
		t.Fatal(err)
	}
	// Index referencing unapproved field "error.protected" and a partial index
	// whose partialFilterExpression references unapproved "secretRegion" to
	// verify v1.25.0 collection browser omits both via hiddenUnapprovedIndexCount
	// without leaking either field or index name.
	if _, err := events.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "orderNo", Value: 1}, {Key: "error.protected", Value: 1}},
		Options: options.Index().SetName("orderNo_1_protected_1"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := events.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "orderNo", Value: 1}},
		Options: options.Index().
			SetName("orderNo_1_partial_secretRegion").
			SetPartialFilterExpression(bson.D{{Key: "secretRegion", Value: "east"}}),
	}); err != nil {
		t.Fatal(err)
	}
	var shipmentDocs []any
	for i := 1; i <= 7; i++ {
		code := "retrying"
		if i == 6 {
			code = "carrier_timeout"
		}
		shipmentDocs = append(shipmentDocs, bson.D{{Key: "_id", Value: i}, {Key: "orderNo", Value: 101}, {Key: "error", Value: bson.D{
			{Key: "code", Value: code}, {Key: "protected", Value: "fixture-private"},
			{Key: "stamp", Value: bson.Timestamp{T: 22, I: 3}},
			{Key: "raw", Value: bson.Binary{Data: []byte{0x01, 0x02}}},
			{Key: "large", Value: strings.Repeat("x", 1500)},
		}}})
	}
	if _, err := events.InsertMany(ctx, shipmentDocs); err != nil {
		t.Fatal(err)
	}
	statuses := []string{"open", "shipped", "cancelled"}
	const total, batch = 300_000, 20_000
	docs := make([]any, 0, batch)
	for i := 0; i < total; i++ {
		docs = append(docs, bson.D{
			{Key: "orderNo", Value: int64(i)},
			{Key: "status", Value: statuses[i%3]},
			{Key: "region", Value: "cn-east"},
			{Key: "note", Value: fmt.Sprintf("order-%d", i)},
			{Key: "customer", Value: bson.D{{Key: "name", Value: fmt.Sprintf("cust-%d", i)}}},
			{Key: "amount", Value: int64(i % 997)},
			{Key: "cost", Value: int64(i)},
		})
		if len(docs) == batch {
			if _, err := orders.InsertMany(ctx, docs); err != nil {
				t.Fatal(err)
			}
			docs = docs[:0]
		}
	}
	knownID, err := bson.ObjectIDFromHex("64b5f0aabbccddee00112233")
	if err != nil {
		t.Fatal(err)
	}
	for _, special := range []bson.D{
		{{Key: "orderNo", Value: int64(2_000_000)}, {Key: "status", Value: "open"}, {Key: "region", Value: "cn-north"}, {Key: "note", Value: strings.Repeat("x", 2<<20)}, {Key: "customer", Value: bson.D{{Key: "name", Value: "big-note"}}}},
		{{Key: "_id", Value: knownID}, {Key: "orderNo", Value: int64(2_000_001)}, {Key: "status", Value: "open"}, {Key: "region", Value: "cn-north"}, {Key: "note", Value: "by-id"}, {Key: "customer", Value: bson.D{{Key: "name", Value: "id-doc"}}}},
	} {
		if _, err := orders.InsertOne(ctx, special); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := demo.Collection("secrets").InsertOne(ctx, bson.D{{Key: "k", Value: "classified"}}); err != nil {
		t.Fatal(err)
	}
	t.Logf("seeded %d documents in %s", total, time.Since(seedStart).Round(time.Millisecond))

	host, portText, _ := net.SplitHostPort(address)
	port, _ := strconv.Atoi(portText)
	resources := mysql.NewResourceRepository(db)
	target, err := resources.CreateResource(ctx, model.ResourceCreateInput{
		ResourceType: model.ResourceTypeDatabaseInstance, ResourceSubtype: "mongodb", Name: "mongo-worksheet-fixture", DisplayName: "MongoDB Worksheet Fixture",
		EnvironmentID: envStaging, OwnerID: ownerDBA, LifecycleStatus: model.LifecycleStatusRunning, HealthStatus: model.HealthStatusHealthy, Source: "manual", Labels: map[string]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := resources.UpsertDatabaseInstanceProfile(ctx, target.ID, "mongodb", "8.0.38", host, port, "primary"); err != nil {
		t.Fatal(err)
	}
	const email = "mongo-worksheet-editor@example.com"
	user := insertAuthzTestUser(t, db, email, "editor")
	other := insertAuthzTestUser(t, db, "mongo-worksheet-other@example.com", "editor")
	administrator := insertAuthzTestUser(t, db, "mongo-worksheet-admin@example.com", "admin")
	t.Cleanup(func() {
		for _, id := range []uint64{user, other, administrator} {
			deleteAuthzTestUser(t, db, id)
		}
	})

	raw := model.ResultDisclosureRawCopyAllowed
	collections := map[string]map[string]model.ResultDisclosureMode{
		"shipment_events": {"_id": raw, "orderNo": raw, "error.code": raw, "error.stamp": raw, "error.raw": raw, "error.large": raw},
		"orders":          {"_id": raw, "orderNo": raw, "status": raw, "region": raw, "note": raw, "amount": raw, "customer": model.ResultDisclosureMaskedNoCopy},
	}
	manifestPath := filepath.Join(t.TempDir(), "active.json")
	manifest := map[string]any{
		"targetId": target.ID, "environment": "Staging", "address": address, "user": "reader",
		"credentialRef": "MONGO_WORKSHEET_FIXTURE", "caPem": caPEM, "users": []uint64{user},
		"database": "demo", "collections": collections,
		"limits": map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 600},
	}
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
	dsn := url.URL{Scheme: "mongodb", Host: address, User: url.UserPassword("reader", readerPassword), Path: "/demo"}
	t.Setenv("CONTROLHUB_QUERY_CREDENTIAL_MONGO_WORKSHEET_FIXTURE", dsn.String())
	t.Setenv("CONTROLHUB_MONGO_WORKSHEET_CONFIG", manifestPath)
	t.Setenv("CONTROLHUB_ENVIRONMENT", "nonproduction")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	deps, _ := serverboot.Build(db, config.Config{JWTSecret: authzIntegrationSecret, MongoWorksheetPath: cfg.MongoWorksheetPath})
	h := api.NewRouter(deps)
	bearer := mustLogin(t, h, email, "secret123")
	otherBearer := mustLogin(t, h, "mongo-worksheet-other@example.com", "secret123")
	adminBearer := mustLogin(t, h, "mongo-worksheet-admin@example.com", "secret123")
	path := fmt.Sprintf("/query-targets/%d", target.ID)
	const cred = `{"credentialRef":"MONGO_WORKSHEET_FIXTURE","enabled":true,"environmentPolicy":"non_prod_only"}`
	put := func(body string, status int) {
		t.Helper()
		r := doBearerWithBody(t, h, "PUT", path+"/credential", adminBearer, body)
		if r.Code != status {
			t.Fatalf("credential setup %d, want %d: %s", r.Code, status, r.Body)
		}
	}
	put(strings.Replace(cred, "non_prod_only", "all_environments", 1), 400)
	put(cred, 200)
	t.Run("second page keeps the original snapshot", func(t *testing.T) {
		const statement = `db.shipment_events.find({"orderNo":101},{"_id":1,"error.code":1}).sort({"orderNo":1,"_id":1})`
		post := func(tok, query, snapshot string, page, size int) *httptest.ResponseRecorder {
			t.Helper()
			body, err := json.Marshal(model.QueryExecuteRequest{Statement: query, Pagination: &model.QueryExecutePaginationRequest{Page: page, PageSize: size}, MongoSnapshot: snapshot})
			if err != nil {
				t.Fatal(err)
			}
			return doBearerWithBody(t, h, "POST", path+"/execute", tok, string(body))
		}
		var first, second model.QueryExecuteResponse
		mustPGBody(t, post(bearer, statement, "", 1, 5), 200, &first)
		if first.MongoSnapshot == "" || len(first.Rows) != 5 || first.Pagination == nil || !first.Pagination.HasNextPage {
			t.Fatalf("incomplete first page %+v", first)
		}
		if _, err := events.DeleteOne(ctx, bson.D{{Key: "_id", Value: 1}}); err != nil {
			t.Fatal(err)
		}
		if _, err := events.UpdateOne(ctx, bson.D{{Key: "_id", Value: 6}}, bson.D{{Key: "$set", Value: bson.D{{Key: "error.code", Value: "updated_concurrently"}}}}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx := context.WithoutCancel(ctx)
			_, _ = events.InsertOne(ctx, shipmentDocs[0])
			_, _ = events.UpdateOne(ctx, bson.D{{Key: "_id", Value: 6}}, bson.D{{Key: "$set", Value: bson.D{{Key: "error.code", Value: "carrier_timeout"}}}})
		})
		response := post(bearer, statement, first.MongoSnapshot, 2, 5)
		mustPGBody(t, response, 200, &second)
		if len(second.Rows) != 2 || second.Rows[0][0] != float64(6) || second.Rows[0][1] != "carrier_timeout" || second.Rows[1][0] != float64(7) || second.Pagination.HasNextPage || !second.Pagination.HasPreviousPage || strings.Contains(response.Body.String(), "fixture-private") {
			t.Fatalf("second page did not retain original rows and disclosure: %+v", second)
		}
		var leaf model.QueryExecuteResponse
		const leafQuery = `{"statement":"db.shipment_events.find({\"_id\":6},{\"error.stamp\":1,\"error.raw\":1,\"error.large\":1})"}`
		mustPGBody(t, doBearerWithBody(t, h, "POST", path+"/execute", bearer, leafQuery), 200, &leaf)
		if len(leaf.Rows) != 1 || leaf.Rows[0][0] != `{"$timestamp":{"t":22,"i":3}}` || leaf.Rows[0][1] != `{"$binary":{"base64":"AQI=","subType":"00"}}` || leaf.Rows[0][2] != nil || !leaf.CellTruncated[0][2] {
			t.Fatalf("approved nested scalar or byte cap failed: %+v", leaf)
		}
		mustPGError(t, post(otherBearer, statement, first.MongoSnapshot, 2, 5), 403, "query_not_allowed")
		mustPGError(t, post(bearer, statement, "", 2, 5), 400, "validation_failed")
		mustPGError(t, post(bearer, statement, first.MongoSnapshot, 2, 10), 400, "validation_failed")
		mustPGError(t, post(bearer, strings.Replace(statement, "error.code", "error.protected", 1), "", 1, 5), 403, "query_result_disclosure_blocked")
	})

	assertTarget := func(handler http.Handler, token string, run bool) {
		t.Helper()
		r := doBearer(t, handler, "GET", fmt.Sprintf("/query-targets?targetId=%d", target.ID), token)
		var list model.QueryTargetListResponse
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &list) != nil || len(list.Items) != 1 {
			t.Fatalf("MongoDB target discovery failed: %d %s", r.Code, r.Body)
		}
		item := list.Items[0]
		a := item.AvailableActions
		if a.Run != run || a.Export || a.Explain || a.SaveSheet || item.Capability.EditorMode != "mongo" {
			t.Fatalf("unexpected MongoDB target actions: %+v mode=%s", a, item.Capability.EditorMode)
		}
		if !run {
			if len(item.SchemaPreview) != 0 {
				t.Fatal("MongoDB object list did not honor approval")
			}
			return
		}
		if len(item.SchemaPreview) != 2 || item.SchemaPreview[0].Kind != "mongo_collection" || item.SchemaPreview[0].Name != "orders" {
			t.Fatalf("unexpected MongoDB object list: %+v", item.SchemaPreview)
		}
		var fields []string
		for _, child := range item.SchemaPreview[0].Children {
			if child.Kind != "mongo_field" {
				t.Fatalf("unexpected MongoDB child kind: %+v", child)
			}
			fields = append(fields, child.Name)
		}
		want := []string{"_id", "amount", "customer", "note", "orderNo", "region", "status"}
		if fmt.Sprint(fields) != fmt.Sprint(want) {
			t.Fatalf("MongoDB field list: %v", fields)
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
			t.Fatalf("MongoDB Run %d, want %d: %s", r.Code, status, r.Body)
		}
		var out model.QueryExecuteResponse
		if status == 200 {
			if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.ExecutionID == 0 || out.Engine != "mongodb" || out.Pagination != nil {
				t.Fatalf("unexpected MongoDB result contract: %s", r.Body)
			}
			if len(out.CellTruncated) != len(out.Rows) {
				t.Fatalf("cellTruncated shape mismatch: %s", r.Body)
			}
		} else if !strings.Contains(r.Body.String(), `"error":"`+code+`"`) || strings.Contains(r.Body.String(), `"rows"`) ||
			strings.Contains(r.Body.String(), "orders") || strings.Contains(r.Body.String(), "cn-east") {
			t.Fatalf("unexpected MongoDB error contract: %s", r.Body)
		}
		return out
	}
	statement := func(s string) model.QueryExecuteRequest { return model.QueryExecuteRequest{Statement: s} }

	run(closed, bearer, statement(`db.orders.find({"status":"open"})`), 403, "query_not_allowed")
	run(h, otherBearer, statement(`db.orders.find({"status":"open"})`), 403, "query_not_allowed")

	columnIndex := func(out model.QueryExecuteResponse, name string) int {
		t.Helper()
		for i, c := range out.Columns {
			if c.Name == name {
				return i
			}
		}
		t.Fatalf("column %s missing in %v", name, out.Columns)
		return -1
	}
	open := run(h, bearer, statement(`db.orders.find({"status": "open"})`), 200, "")
	if len(open.Rows) == 0 || len(open.Rows) > 50 {
		t.Fatalf("open find rows: %d", len(open.Rows))
	}
	statusCol := columnIndex(open, "status")
	for _, row := range open.Rows {
		if row[statusCol] != "open" {
			t.Fatalf("open find returned %v", row[statusCol])
		}
	}
	shipped := run(h, bearer, statement(`db.orders.find({"status": "shipped"})`), 200, "")
	orderNoCol := columnIndex(open, "orderNo")
	if open.Rows[0][orderNoCol] == shipped.Rows[0][columnIndex(shipped, "orderNo")] {
		t.Fatal("open and shipped finds returned the same first row")
	}
	if len(open.Columns) != 7 || open.Columns[0].Name != "_id" {
		t.Fatalf("default columns: %v", open.Columns)
	}
	projected := run(h, bearer, statement(`db.orders.find({"status": "open"}, {"orderNo": 1, "status": 1})`), 200, "")
	if len(projected.Columns) != 2 || projected.Columns[0].Name != "orderNo" || projected.Columns[1].Name != "status" {
		t.Fatalf("projection columns: %v", projected.Columns)
	}
	ranged := run(h, bearer, statement(`db.orders.find({"orderNo": {"$gte": 100, "$lt": 105}})`), 200, "")
	if len(ranged.Rows) != 5 {
		t.Fatalf("range find rows: %d", len(ranged.Rows))
	}

	// Index-provided sort: the gate accepts plans whose IXSCAN supplies the
	// order, in either direction.
	desc := run(h, bearer, statement(`db.orders.find({"orderNo": {"$gte": 100, "$lt": 110}}).sort({"orderNo": -1})`), 200, "")
	if len(desc.Rows) != 10 {
		t.Fatalf("descending sort rows: %d", len(desc.Rows))
	}
	descNo := columnIndex(desc, "orderNo")
	for i, row := range desc.Rows {
		if v, ok := row[descNo].(float64); !ok || int64(v) != int64(109-i) {
			t.Fatalf("descending sort row %d: %v", i, row)
		}
	}
	asc := run(h, bearer, statement(`db.orders.find({"orderNo": {"$gte": 100, "$lt": 110}}).sort({"orderNo": 1})`), 200, "")
	ascNo := columnIndex(asc, "orderNo")
	for i, row := range asc.Rows {
		if v, ok := row[ascNo].(float64); !ok || int64(v) != int64(100+i) {
			t.Fatalf("ascending sort row %d: %v", i, row)
		}
	}
	// Compound index supplies the amount order inside a status equality.
	byAmount := run(h, bearer, statement(`db.orders.find({"status": "open"}).sort({"amount": -1})`), 200, "")
	amountCol := columnIndex(byAmount, "amount")
	var last float64
	for i, row := range byAmount.Rows {
		v, ok := row[amountCol].(float64)
		if !ok || (i > 0 && v > last) {
			t.Fatalf("amount sort row %d: %v", i, row)
		}
		last = v
	}
	in := run(h, bearer, statement(`db.orders.find({"status": {"$in": ["open", "shipped"]}})`), 200, "")
	inStatus := columnIndex(in, "status")
	for _, row := range in.Rows {
		if row[inStatus] != "open" && row[inStatus] != "shipped" {
			t.Fatalf("$in find returned %v", row[inStatus])
		}
	}
	byID := run(h, bearer, statement(`db.orders.find({"_id": {"$oid": "64b5f0aabbccddee00112233"}})`), 200, "")
	if len(byID.Rows) != 1 || byID.Rows[0][columnIndex(byID, "_id")] != "64b5f0aabbccddee00112233" {
		t.Fatalf("_id find: %+v", byID.Rows)
	}
	if open.LimitApplied != 50 {
		t.Fatalf("default limitApplied: %d", open.LimitApplied)
	}
	limited := run(h, bearer, model.QueryExecuteRequest{Statement: `db.orders.find({"status": "open"})`, MaxRows: 5}, 200, "")
	if len(limited.Rows) != 5 || !limited.Truncated || limited.LimitApplied != 5 {
		t.Fatalf("limited find: rows=%d truncated=%v limitApplied=%d", len(limited.Rows), limited.Truncated, limited.LimitApplied)
	}
	capped := run(h, bearer, model.QueryExecuteRequest{Statement: `db.orders.find({"status": "open"})`, MaxRows: 500}, 200, "")
	if capped.LimitApplied != 100 {
		t.Fatalf("clamped limitApplied: %d", capped.LimitApplied)
	}
	big := run(h, bearer, statement(`db.orders.find({"orderNo": 2000000})`), 200, "")
	if len(big.Rows) != 1 {
		t.Fatalf("2MiB doc rows: %d", len(big.Rows))
	}
	noteCol := columnIndex(big, "note")
	row, marks := big.Rows[0], big.CellTruncated[0]
	if !marks[noteCol] || row[noteCol] != nil || row[columnIndex(big, "orderNo")] == nil {
		t.Fatalf("2MiB note cell not bounded: %v", row)
	}
	customerCol := columnIndex(big, "customer")
	if row[customerCol] != "[MASKED]" || big.Columns[customerCol].CopyAllowed {
		t.Fatalf("masked customer cell: %v copy=%v", row[customerCol], big.Columns[customerCol].CopyAllowed)
	}

	// Index gate: approved fields that cannot plan through an index are refused
	// before the find runs.
	for _, s := range []string{
		`db.orders.find({"region": "cn-east"})`,
		`db.orders.find({})`,
		// .sort on an unindexed key needs a blocking SORT stage: refused.
		`db.orders.find({"status": "open"}).sort({"region": 1})`,
		`db.orders.find({}).sort({"region": -1})`,
	} {
		run(h, bearer, statement(s), 400, "query_index_required")
	}
	for _, s := range []string{
		`db.orders.find({"$or": [{"status": "open"}, {"region": "x"}]})`,
		`db.orders.find({"$where": "sleep(100)||true"})`,
		`db.orders.find({"status": {"$function": "f()"}})`,
		`db.orders.find({"$expr": {"$eq": ["$a", 1]}})`,
		`db.orders.find({"status": {"$regex": "^o"}})`,
		`db.orders.find({"status": "open"}).limit(1)`,
		`db.orders.find({"status": "open"}, {"orderNo": 0})`,
		`db.orders.find({"status": "open"}).sort({"orderNo": "asc"})`,
		`db.orders.find({"status": "open"}).sort({"orderNo": 1.0})`,
	} {
		run(h, bearer, statement(s), 400, "validation_failed")
	}
	// aggregate is strictly fail-closed when allowAggregate is omitted/false.
	run(h, bearer, statement(`db.orders.aggregate([{"$match": {"status": "open"}}])`), 403, "query_not_allowed")
	for _, s := range []string{
		`db.secrets.find({})`,
		`db.orders.find({"cost": 5})`,
		`db.orders.find({"status": "open"}, {"cost": 1})`,
		// customer is approved masked_no_copy: filtering on it would confirm
		// guessed values by equality, so the filter is disclosure-blocked.
		`db.orders.find({"customer": "x"})`,
		`db.orders.find({"customer": {"$in": ["x"]}})`,
		// Unapproved or masked sort keys leak order, same as filters.
		`db.orders.find({"status": "open"}).sort({"cost": 1})`,
		`db.orders.find({"status": "open"}).sort({"customer": 1})`,
	} {
		run(h, bearer, statement(s), 403, "query_result_disclosure_blocked")
	}
	run(h, bearer, model.QueryExecuteRequest{Statement: `db.orders.find({"status": "open"})`, Database: "other"}, 400, "validation_failed")
	run(h, bearer, model.QueryExecuteRequest{Statement: `db.orders.find({"status": "open"})`, Pagination: &model.QueryExecutePaginationRequest{Page: 1, PageSize: 5}}, 400, "validation_failed")

	// Approval maxTimeMS bounds the server-side scan: an index-backed plan that
	// still must fetch ~100k documents expires server-side.
	manifest["maxTimeMS"] = 50
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, statement(`db.orders.find({"status": "open", "region": "nope"})`), 408, "query_timeout")
	deadline := time.Now().Add(time.Second)
	for {
		if len(mongoOpsOn(t, ctx, admin, "demo.orders")) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("MongoDB operation still running after query_timeout")
		}
		time.Sleep(50 * time.Millisecond)
	}
	delete(manifest, "maxTimeMS")
	if err := publish(); err != nil {
		t.Fatal(err)
	}

	// Revocations at each layer refuse the next Run.
	if err := demo.RunCommand(ctx, bson.D{
		{Key: "revokeRolesFromUser", Value: "reader"},
		{Key: "roles", Value: bson.A{bson.D{{Key: "role", Value: "worksheetReader"}, {Key: "db", Value: "demo"}}}},
	}).Err(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 403, "query_not_allowed")
	if err := demo.RunCommand(ctx, bson.D{
		{Key: "grantRolesToUser", Value: "reader"},
		{Key: "roles", Value: bson.A{bson.D{{Key: "role", Value: "worksheetReader"}, {Key: "db", Value: "demo"}}}},
	}).Err(); err != nil {
		t.Fatal(err)
	}
	delete(collections["orders"], "status")
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 403, "query_result_disclosure_blocked")
	collections["orders"]["status"] = raw
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	manifest["users"] = []uint64{}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	assertTarget(h, bearer, false)
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 403, "query_not_allowed")
	manifest["users"] = []uint64{user}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	if restored := run(h, bearer, statement(`db.orders.find({"status": "open"})`), 200, ""); len(restored.Rows) == 0 {
		t.Fatal("restored approval did not run")
	}

	t.Run("bounded read-only aggregate allowlist", func(t *testing.T) {
		manifest["allowAggregate"] = true
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			delete(manifest, "allowAggregate")
			_ = publish()
		})

		// Indexed $match + $group (all accumulators) + post-group $sort + $limit.
		grouped := run(h, bearer, statement(`db.orders.aggregate([{"$match":{"orderNo":{"$gte":0,"$lt":30}}},{"$group":{"_id":"$status","n":{"$sum":1},"total":{"$sum":"$amount"},"avgAmt":{"$avg":"$amount"},"minAmt":{"$min":"$amount"},"maxAmt":{"$max":"$amount"},"cnt":{"$count":{}}}},{"$sort":{"_id":1}},{"$limit":5}])`), 200, "")
		if len(grouped.Rows) != 3 || grouped.Truncated || grouped.LimitApplied != 5 {
			t.Fatalf("unexpected grouped aggregate: rows=%d truncated=%v limit=%d", len(grouped.Rows), grouped.Truncated, grouped.LimitApplied)
		}
		if grouped.Rows[0][columnIndex(grouped, "_id")] != "cancelled" || grouped.Rows[0][columnIndex(grouped, "n")] != float64(10) || grouped.Rows[0][columnIndex(grouped, "cnt")] != float64(10) {
			t.Fatalf("unexpected grouped row 0: %+v", grouped.Rows[0])
		}

		// $group with _id: null and $project dropping _id.
		totals := run(h, bearer, statement(`db.orders.aggregate([{"$match":{"orderNo":{"$gte":1,"$lt":6}}},{"$group":{"_id":null,"total":{"$sum":1},"sumAmt":{"$sum":"$amount"}}},{"$project":{"_id":0,"total":1,"sumAmt":1}}])`), 200, "")
		if len(totals.Rows) != 1 || len(totals.Columns) != 2 || totals.Columns[0].Name != "total" || totals.Rows[0][0] != float64(5) || totals.Rows[0][1] != float64(15) {
			t.Fatalf("unexpected null-id aggregate: %+v", totals)
		}

		// Non-grouped aggregate preserves 1 KiB server-side byte cap and disclosure masking.
		bigAgg := run(h, bearer, statement(`db.orders.aggregate([{"$match":{"orderNo":2000000}},{"$project":{"orderNo":1,"note":1,"customer":1,"_id":0}},{"$limit":5}])`), 200, "")
		if len(bigAgg.Rows) != 1 || !bigAgg.CellTruncated[0][1] || bigAgg.Rows[0][1] != nil || bigAgg.Rows[0][2] != "[MASKED]" || bigAgg.Columns[2].CopyAllowed {
			t.Fatalf("aggregate masking/byte-cap failed: %+v", bigAgg)
		}

		// Indexed pre-group $sort + $limit.
		sortedAgg := run(h, bearer, statement(`db.orders.aggregate([{"$match":{"orderNo":{"$gte":100,"$lt":110}}},{"$sort":{"orderNo":-1}},{"$project":{"orderNo":1,"_id":0}},{"$limit":3}])`), 200, "")
		if len(sortedAgg.Rows) != 3 || sortedAgg.Truncated || sortedAgg.Rows[0][0] != float64(109) || sortedAgg.Rows[2][0] != float64(107) {
			t.Fatalf("unexpected sorted aggregate: %+v", sortedAgg)
		}

		// Index gate refuses COLLSCAN and unindexed pre-group SORT.
		run(h, bearer, statement(`db.orders.aggregate([{"$match":{"region":"cn-east"}},{"$group":{"_id":"$status","n":{"$sum":1}}}])`), 400, "query_index_required")
		run(h, bearer, statement(`db.orders.aggregate([{"$match":{"status":"open"}},{"$sort":{"region":1}},{"$limit":5}])`), 400, "query_index_required")

		// Forbidden stages, masked grouping, and snapshot pagination fail closed.
		for _, bad := range []string{
			`db.orders.aggregate([{"$match":{"status":"open"}},{"$out":"evil"}])`,
			`db.orders.aggregate([{"$match":{"status":"open"}},{"$merge":{"into":"evil"}}])`,
			`db.orders.aggregate([{"$match":{"status":"open"}},{"$lookup":{"from":"secrets","localField":"status","foreignField":"k","as":"s"}}])`,
			`db.orders.aggregate([{"$match":{"status":"open"}},{"$facet":{"a":[]}}])`,
		} {
			run(h, bearer, statement(bad), 400, "validation_failed")
		}
		run(h, bearer, statement(`db.orders.aggregate([{"$match":{"status":"open"}},{"$group":{"_id":"$customer","n":{"$sum":1}}}])`), 403, "query_result_disclosure_blocked")
		run(h, bearer, model.QueryExecuteRequest{Statement: `db.orders.aggregate([{"$match":{"status":"open"}}])`, Pagination: &model.QueryExecutePaginationRequest{Page: 1, PageSize: 5}}, 400, "validation_failed")

		// Revoking allowAggregate closes aggregate immediately.
		manifest["allowAggregate"] = false
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		run(h, bearer, statement(`db.orders.aggregate([{"$match":{"orderNo":100}}])`), 403, "query_not_allowed")
	})

	t.Run("v1250_collections_browser_and_degradation", func(t *testing.T) {
		collPath := fmt.Sprintf("/query-targets/%d/mongo/collections", target.ID)

		// 1. find-only role degrades cleanly on Mongo Code 13 (indexesAvailable=false, statsAvailable=false).
		degradedRec := doBearer(t, h, http.MethodGet, collPath, bearer)
		if degradedRec.Code != http.StatusOK {
			t.Fatalf("GET mongo/collections (find-only) = %d body=%s", degradedRec.Code, degradedRec.Body.String())
		}
		if strings.Contains(degradedRec.Body.String(), `"secrets"`) {
			t.Fatal("mongo/collections leaked unapproved collection secrets")
		}
		var degraded service.MongoCollectionsResult
		if err := json.Unmarshal(degradedRec.Body.Bytes(), &degraded); err != nil {
			t.Fatalf("decode degraded mongo/collections: %v", err)
		}
		if degraded.Database != "demo" || len(degraded.Collections) != 2 {
			t.Fatalf("unexpected degraded response: %+v", degraded)
		}
		for _, c := range degraded.Collections {
			if c.IndexesAvailable || len(c.Indexes) != 0 || c.StatsAvailable || c.EstimatedDocuments != nil || c.StorageBytes != nil {
				t.Fatalf("expected Code 13 graceful degradation for %s: %+v", c.Name, c)
			}
		}

		// 2. Grant listIndexes+collStats on the approved collections and verify
		// ordered compound index metadata, storage stats, and redaction of
		// orderNo_1_protected_1 (which references unapproved field error.protected).
		richPriv := func(coll string) bson.D {
			return bson.D{
				{Key: "resource", Value: bson.D{{Key: "db", Value: "demo"}, {Key: "collection", Value: coll}}},
				{Key: "actions", Value: bson.A{"find", "listIndexes", "collStats"}},
			}
		}
		if err := demo.RunCommand(ctx, bson.D{
			{Key: "updateRole", Value: "worksheetReader"},
			{Key: "privileges", Value: bson.A{richPriv("orders"), richPriv("shipment_events")}},
			{Key: "roles", Value: bson.A{}},
		}).Err(); err != nil {
			t.Fatalf("upgrade worksheetReader role: %v", err)
		}
		t.Cleanup(func() {
			_ = demo.RunCommand(context.Background(), bson.D{
				{Key: "updateRole", Value: "worksheetReader"},
				{Key: "privileges", Value: bson.A{findPrivilege("orders"), findPrivilege("shipment_events")}},
				{Key: "roles", Value: bson.A{}},
			}).Err()
		})

		var auditBefore int
		if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE target_resource_id=? AND event_type='query.schema.mongo_collections.listed' AND result='success'`, target.ID).Scan(&auditBefore); err != nil {
			t.Fatal(err)
		}
		richRec := doBearer(t, h, http.MethodGet, collPath, bearer)
		if richRec.Code != http.StatusOK {
			t.Fatalf("GET mongo/collections (full) = %d body=%s", richRec.Code, richRec.Body.String())
		}
		if strings.Contains(richRec.Body.String(), `"error.protected"`) ||
			strings.Contains(richRec.Body.String(), "orderNo_1_protected_1") ||
			strings.Contains(richRec.Body.String(), "orderNo_1_partial_secretRegion") ||
			strings.Contains(richRec.Body.String(), "secretRegion") ||
			strings.Contains(richRec.Body.String(), `"secrets"`) {
			t.Fatalf("mongo/collections leaked unapproved field or collection: %s", richRec.Body.String())
		}
		var auditAfter int
		if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE target_resource_id=? AND event_type='query.schema.mongo_collections.listed' AND result='success'`, target.ID).Scan(&auditAfter); err != nil {
			t.Fatal(err)
		}
		if auditAfter != auditBefore+1 {
			t.Fatalf("expected mongo_collections audit increment, before=%d after=%d", auditBefore, auditAfter)
		}

		var rich service.MongoCollectionsResult
		if err := json.Unmarshal(richRec.Body.Bytes(), &rich); err != nil {
			t.Fatalf("decode rich mongo/collections: %v", err)
		}
		var ordersInfo, eventsInfo *service.MongoCollectionInfo
		for i := range rich.Collections {
			switch rich.Collections[i].Name {
			case "orders":
				ordersInfo = &rich.Collections[i]
			case "shipment_events":
				eventsInfo = &rich.Collections[i]
			}
		}
		if ordersInfo == nil || eventsInfo == nil {
			t.Fatalf("missing orders or shipment_events collection in %+v", rich.Collections)
		}
		if !ordersInfo.IndexesAvailable || !ordersInfo.StatsAvailable ||
			ordersInfo.EstimatedDocuments == nil || *ordersInfo.EstimatedDocuments < 300000 ||
			ordersInfo.StorageBytes == nil || *ordersInfo.StorageBytes <= 0 {
			t.Fatalf("unexpected orders stats/availability: %+v", ordersInfo)
		}
		if !eventsInfo.IndexesAvailable || eventsInfo.HiddenUnapprovedIndexCount != 2 {
			t.Fatalf("expected shipment_events hiddenUnapprovedIndexCount == 2 (key + partial), got %+v", eventsInfo)
		}
		for _, f := range eventsInfo.Fields {
			if f.Name == "error.code" && f.Filterable {
				t.Fatalf("dotted field error.code must not advertise filterable=true: %+v", f)
			}
		}
		var sawCompound, sawUnique bool
		for _, idx := range ordersInfo.Indexes {
			if idx.Name == "orderNo_1" && idx.Unique && len(idx.Keys) == 1 && idx.Keys[0].Field == "orderNo" && idx.Keys[0].Filterable {
				sawUnique = true
			}
			if idx.Name == "status_1_amount_-1" && idx.Compound && len(idx.Keys) == 2 &&
				idx.Keys[0].Field == "status" && idx.Keys[0].Direction == "1" &&
				idx.Keys[1].Field == "amount" && idx.Keys[1].Direction == "-1" {
				sawCompound = true
			}
		}
		if !sawUnique || !sawCompound {
			t.Fatalf("missing expected approved indexes (unique=%v compound=%v): %+v", sawUnique, sawCompound, ordersInfo.Indexes)
		}

		// 3. Unapproved user gets 403 query_not_allowed.
		deniedRec := doBearer(t, h, http.MethodGet, collPath, otherBearer)
		if deniedRec.Code != http.StatusForbidden || !strings.Contains(deniedRec.Body.String(), `"query_not_allowed"`) {
			t.Fatalf("other user mongo/collections = %d %s, want 403 query_not_allowed", deniedRec.Code, deniedRec.Body.String())
		}
	})

	dropTrigger := func() error {
		_, err := db.Exec(`DROP TRIGGER IF EXISTS mongo_worksheet_audit_failure`)
		return err
	}
	breakAudit := func() error {
		_, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER mongo_worksheet_audit_failure BEFORE INSERT ON audit_events FOR EACH ROW BEGIN IF NEW.target_resource_id = %d AND NEW.event_type = 'query.executed' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'fixture audit failure'; END IF; END`, target.ID))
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
			t.Fatalf("MongoDB evidence mismatch: history=%d audit=%d err=%v", hCount, aCount, err)
		}
		return hCount
	}
	before := countPair()
	if err := breakAudit(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 502, "query_backend_error")
	if countPair() != before {
		t.Fatal("audit refusal left partial MongoDB evidence")
	}
	if err := dropTrigger(); err != nil {
		t.Fatal(err)
	}

	// Per-(target,user) minute bucket: capacity 2, so the third Run is refused
	// before MongoDB is contacted.
	manifest["limits"] = map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 2}
	if err := publish(); err != nil {
		t.Fatal(err)
	}
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 200, "")
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 200, "")
	run(h, bearer, statement(`db.orders.find({"status": "open"})`), 429, "query_rate_limited")
	var rejected429 int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND status='rejected' AND error_code='query_rate_limited'`, target.ID).Scan(&rejected429); err != nil || rejected429 != 1 {
		t.Fatalf("rate-limited evidence rows: %d: %v", rejected429, err)
	}

	// Paired Chromium journey (frontend checkout): the script drives the real
	// worksheet while these control endpoints mutate approval, audit, and
	// limits between steps.
	if front := os.Getenv("CONTROLHUB_MONGO_BROWSER_CHECKOUT"); front != "" && !t.Failed() {
		// The minute bucket above is exhausted; reset generous limits so the
		// journey's early Runs are admitted (throttle re-clamps it at the end).
		manifest["limits"] = map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 600}
		if err := publish(); err != nil {
			t.Fatal(err)
		}
		beforeBrowser := countPair()
		controlSecret := mongoRandomSecret(t, 16)
		mux := http.NewServeMux()
		mux.HandleFunc("POST /mongo-fixture/{action}", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Fixture-Control") != controlSecret {
				http.NotFound(w, r)
				return
			}
			var err error
			switch r.PathValue("action") {
			case "revoke":
				delete(collections["orders"], "status")
				err = publish()
			case "restore":
				collections["orders"]["status"] = raw
				err = publish()
			case "break-audit":
				err = breakAudit()
			case "restore-audit":
				err = dropTrigger()
			case "throttle":
				manifest["limits"] = map[string]any{"maxConcurrentRuns": 16, "maxConcurrentRunsPerUser": 4, "runsPerSecond": 50, "runsPerMinutePerUser": 1}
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
		cmd := exec.CommandContext(browserCtx, "node", "scripts/e2e/mongo-worksheet.mjs", server.URL, strconv.FormatUint(target.ID, 10), email, "snapshot-pages")
		cmd.Dir = front
		cmd.Env = append(os.Environ(), "CONTROLHUB_MONGO_FIXTURE_SECRET="+controlSecret)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("MongoDB Chromium worksheet: %v", err)
		}
		// In addition to the existing workflow, the browser runs page one,
		// changes page size and checks Next then Previous on its new snapshot.
		if got := countPair() - beforeBrowser; got != 17 {
			t.Fatalf("browser Run outcomes did not match MongoDB evidence: got %d, want 17", got)
		}
	}

	var privateEvidence int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND (statement_preview LIKE '%orders%' OR statement_preview LIKE '%status%' OR full_statement IS NOT NULL OR error_message LIKE '%cn-east%' OR statement_digest<>'')`, target.ID).Scan(&privateEvidence); err != nil || privateEvidence != 0 {
		t.Fatalf("MongoDB persisted protected evidence: %d: %v", privateEvidence, err)
	}
	var unlabeled int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview NOT IN ('MongoDB find','MongoDB aggregate') AND NOT (statement_preview='' AND status='rejected' AND error_code='query_not_allowed')`, target.ID).Scan(&unlabeled); err != nil || unlabeled != 0 {
		t.Fatalf("MongoDB statement previews left the fixed label: %d: %v", unlabeled, err)
	}
	var aggRuns int
	if err := db.QueryRow(`SELECT count(*) FROM query_executions WHERE target_resource_id=? AND statement_preview='MongoDB aggregate'`, target.ID).Scan(&aggRuns); err != nil || aggRuns == 0 {
		t.Fatalf("MongoDB aggregate history rows missing: %d: %v", aggRuns, err)
	}
}
