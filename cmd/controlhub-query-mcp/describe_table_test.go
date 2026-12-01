package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestDescribeTableUsesExactMachineRead(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/query-targets/7/personal-table-schema" || r.URL.Query().Get("table") != "order history" || r.URL.Query().Get("database") != "orders" {
			t.Error("metadata request did not preserve the selected identity")
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer chmp_test_fixture" {
			t.Error("metadata request skipped the personal token")
		}
		_ = json.NewEncoder(w).Encode(model.PersonalTableSchemaResponse{
			TargetID: 7, Engine: "postgresql", Database: "orders", Schema: "main",
			Tables: []model.PersonalSchemaTable{{Name: "order history", Columns: []model.PersonalSchemaColumn{{Name: "id", DataType: "bigint", Comment: "Order identifier"}}}},
		})
	}))
	defer remote.Close()
	up, err := newUpstream(remote.URL, "chmp_test_fixture", true)
	if err != nil {
		t.Fatal(err)
	}
	query := model.PersonalTableSchemaQuery{Database: "orders", Table: "order history"}
	_, out, err := up.describeTable(t.Context(), nil, describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query})
	if err != nil || !matchesTableSchema(describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query}, out) || out.Tables[0].Columns[0].Comment != "Order identifier" {
		t.Fatalf("wrong describe result: %+v, %v", out, err)
	}
	out.Database = "another"
	if matchesTableSchema(describeTableInput{TargetID: 7, PersonalTableSchemaQuery: query}, out) {
		t.Fatal("different database response accepted")
	}
}
