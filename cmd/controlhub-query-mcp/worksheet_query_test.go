package main

import (
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestToolQueryBindsEachEngine(t *testing.T) {
	generation := fixtureGeneration
	for _, tc := range []struct {
		name    string
		in      queryInput
		target  model.PersonalQueryTarget
		want    func(model.QueryExecuteRequest) bool
		wantErr bool
	}{
		{
			name:    "clickhouse needs the listed generation",
			in:      queryInput{Statement: "SELECT status FROM events", ClickHouseGeneration: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
			target:  model.PersonalQueryTarget{Engine: "clickhouse", ClickHouseGeneration: generation},
			wantErr: true,
		},
		{
			name:   "clickhouse accepts the listed generation",
			in:     queryInput{Statement: "SELECT status FROM events", ClickHouseGeneration: generation},
			target: model.PersonalQueryTarget{Engine: "clickhouse", ClickHouseGeneration: generation},
			want: func(r model.QueryExecuteRequest) bool {
				return r.ClickHouseGeneration == generation && r.ClientExecutionID == ""
			},
		},
		{
			name:    "mongo page two needs the first page snapshot",
			in:      queryInput{Statement: `db.orders.find({})`, Page: 2, PageSize: 2},
			target:  model.PersonalQueryTarget{Engine: "mongodb", MongoPaging: true},
			wantErr: true,
		},
		{
			name:   "mongo page two with snapshot",
			in:     queryInput{Statement: `db.orders.find({})`, Page: 2, PageSize: 10, MongoSnapshot: snapshotFixture()},
			target: model.PersonalQueryTarget{Engine: "mongodb", MongoPaging: true},
			want: func(r model.QueryExecuteRequest) bool {
				return r.Pagination != nil && r.Pagination.Page == 2 && r.Pagination.PageSize == 10 && r.MongoSnapshot != ""
			},
		},
		{
			name:   "redis is a single value",
			in:     queryInput{Statement: "GET order:101", MaxRows: 20},
			target: model.PersonalQueryTarget{Engine: "redis"},
			want:   func(r model.QueryExecuteRequest) bool { return r.MaxRows == 1 },
		},
		{
			name:   "sql keeps an attempt key",
			in:     queryInput{Statement: "SELECT id FROM orders"},
			target: model.PersonalQueryTarget{Engine: "mysql"},
			want:   func(r model.QueryExecuteRequest) bool { return r.ClientExecutionID != "" },
		},
		{
			name:    "page on a SQL target",
			in:      queryInput{Statement: "SELECT id FROM orders", Page: 1, PageSize: 10},
			target:  model.PersonalQueryTarget{Engine: "mysql"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := model.QueryExecuteRequest{Statement: tc.in.Statement, MaxRows: 20}
			err := bindToolQuery(&req, tc.in, tc.target)
			if (err != nil) != tc.wantErr {
				t.Fatalf("bindToolQuery error = %v, wantErr %t", err, tc.wantErr)
			}
			if err == nil && !tc.want(req) {
				t.Fatalf("bound request = %+v", req)
			}
		})
	}
}

func snapshotFixture() string { return "cGF5bG9hZA." + strings.Repeat("A", 43) }
