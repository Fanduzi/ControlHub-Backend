package service

import (
	"testing"

	"github.com/fan/controlhub/internal/model"
)

// A personal token must resolve to the approval user that governs it: the human
// itself, or the token owner. A service principal has no owner, so it can never
// borrow an operator approval file.
func TestPersonalApprovalUser(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity model.QueryExecutionIdentity
		want     uint64
		wantErr  bool
	}{
		{"human", model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 7}, 7, false},
		{"personal token", model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 31, PersonalOwnerID: 7}, 7, false},
		{"service principal", model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 31}, 0, true},
		{"empty human", model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser}, 0, true},
		{"unknown kind", model.QueryExecutionIdentity{Kind: "collector", ID: 1, PersonalOwnerID: 7}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := personalApprovalUser(tc.identity)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("personalApprovalUser = (%d, %v), want (%d, %v)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

// Discovery must never precede authorization: an approved owner sees the
// workbook capability, and an unapproved viewer sees nothing.
func TestRedisDiscoveryFollowsApproval(t *testing.T) {
	worksheet := writeRedisApproval(t, func() map[string]any {
		m := baseRedisManifest()
		m["searchPrefixes"] = []string{"demo:order:"}
		return m
	}())
	target := redisApprovalTarget()
	if prefixes := worksheet.ApprovedSearchPrefixes(target, 7); len(prefixes) != 1 || prefixes[0] != "demo:order:" {
		t.Fatalf("approved owner prefixes = %v", prefixes)
	}
	if prefixes := worksheet.ApprovedSearchPrefixes(target, 8); len(prefixes) != 0 {
		t.Fatalf("unapproved viewer received prefixes %v", prefixes)
	}
}

// The personal projection flattens approved names so a client never has to walk
// a recursive tree, and a child always names the parent it belongs to.
func TestFlattenPersonalSchema(t *testing.T) {
	flat := flattenPersonalSchema([]model.QueryTargetSchemaPreviewNode{
		{Kind: "mongo_collection", Name: "orders", Children: []model.QueryTargetSchemaPreviewNode{
			{Kind: "mongo_field", Name: "status"},
			{Kind: "mongo_field", Name: "carrier"},
		}},
	}, "")
	want := []model.PersonalSchemaName{
		{Kind: "mongo_collection", Name: "orders"},
		{Kind: "mongo_field", Name: "status", Parent: "orders"},
		{Kind: "mongo_field", Name: "carrier", Parent: "orders"},
	}
	if len(flat) != len(want) {
		t.Fatalf("flattened = %v", flat)
	}
	for i := range want {
		if flat[i] != want[i] {
			t.Fatalf("flat[%d] = %+v, want %+v", i, flat[i], want[i])
		}
	}
}
