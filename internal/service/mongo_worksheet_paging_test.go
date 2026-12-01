package service

import (
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/fan/controlhub/internal/model"
)

func TestMongoSnapshotLossIsControlled(t *testing.T) {
	for _, code := range []int32{246, 286} {
		state := model.QueryExecutionRemoteUnknown
		if err := mongoReplyError(mongo.CommandError{Code: code}, &state); !errors.Is(err, ErrQueryPageOutOfRange) || state != model.QueryExecutionRemoteCompleted {
			t.Fatalf("snapshot outcome %d: %v, %v", code, err, state)
		}
	}
}

func TestMongoSnapshotActorKind(t *testing.T) {
	s := MongoWorksheet{snapshotKey: []byte("synthetic-test-signing-material")}
	target := model.QueryTarget{ResourceID: 12}
	page := &model.QueryExecutePaginationRequest{Page: 1, PageSize: 5}
	req := model.QueryExecuteRequest{Statement: `db.orders.find({}).sort({"_id":1})`, Pagination: page}
	query := mongoFindQuery{sort: bson.D{{Key: "_id", Value: 1}}}
	approval := mongoApproval{Users: []uint64{7}}
	machine := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorMachine, ID: 7, PersonalOwnerID: 7, CredentialID: 31}
	first, err := s.preparePage(machine, target, req, approval, query, 20)
	if err != nil {
		t.Fatal(err)
	}
	snap := mongoSnapshot{Timestamp: bson.Timestamp{T: 123, I: 4}, Expires: time.Now().Add(mongoSnapshotLifetime).Unix()}
	req.MongoSnapshot = s.signSnapshot(snap, first.Binding)
	page.Page = 2
	if _, err := s.preparePage(machine, target, req, approval, query, 20); err != nil {
		t.Fatalf("machine continuation: %v", err)
	}
	rotated := machine
	rotated.CredentialID++
	if _, err := s.preparePage(rotated, target, req, approval, query, 20); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("another credential on the same principal continued the snapshot: %v", err)
	}
	human := model.QueryExecutionIdentity{Kind: model.QueryExecutionActorUser, ID: 7}
	if _, err := s.preparePage(human, target, req, approval, query, 20); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("same-number human continuation: %v", err)
	}
	otherTarget := target
	otherTarget.ResourceID++
	if _, err := s.preparePage(machine, otherTarget, req, approval, query, 20); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("cross-target continuation: %v", err)
	}
	changed := approval
	changed.Users = []uint64{7, 8}
	if _, err := s.preparePage(machine, target, req, changed, query, 20); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("changed approval resumed an old snapshot: %v", err)
	}
	for _, change := range []struct {
		name  string
		apply func(*model.QueryExecutionIdentity, *model.QueryExecuteRequest, *int)
	}{
		{"actor kind", func(id *model.QueryExecutionIdentity, _ *model.QueryExecuteRequest, _ *int) {
			id.Kind = model.QueryExecutionActorUser
		}},
		{"actor ID", func(id *model.QueryExecutionIdentity, _ *model.QueryExecuteRequest, _ *int) { id.ID++ }},
		{"statement", func(_ *model.QueryExecutionIdentity, request *model.QueryExecuteRequest, _ *int) {
			request.Statement += " "
		}},
		{"page size", func(_ *model.QueryExecutionIdentity, request *model.QueryExecuteRequest, _ *int) {
			request.Pagination.PageSize = 10
		}},
		{"row cap", func(_ *model.QueryExecutionIdentity, _ *model.QueryExecuteRequest, cap *int) { *cap = 21 }},
	} {
		t.Run(change.name, func(t *testing.T) {
			actor, request, cap := machine, req, 20
			pageCopy := *page
			request.Pagination = &pageCopy
			change.apply(&actor, &request, &cap)
			if _, err := s.preparePage(actor, target, request, approval, query, cap); !errors.Is(err, ErrQueryValidationFailed) {
				t.Fatalf("changed %s accepted the snapshot: %v", change.name, err)
			}
		})
	}
	page.Page = 5
	if _, err := s.preparePage(machine, target, req, approval, query, 20); !errors.Is(err, ErrQueryPageOutOfRange) {
		t.Fatalf("out-of-window page resumed a snapshot: %v", err)
	}
}

func TestMongoSnapshotBinding(t *testing.T) {
	now := time.Unix(1000, 0)
	service := MongoWorksheet{snapshotKey: []byte("synthetic-test-signing-material")}
	snap := mongoSnapshot{Timestamp: bson.Timestamp{T: 123, I: 4}, Expires: now.Add(mongoSnapshotLifetime).Unix()}
	binding := [32]byte{1}
	token := service.signSnapshot(snap, binding)
	if got, err := service.verifySnapshot(token, binding, now); err != nil || got != snap {
		t.Fatalf("same scope: %+v %v", got, err)
	}
	if _, err := service.verifySnapshot(token, [32]byte{2}, now); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("token usable in another scope: %v", err)
	}
	if _, err := service.verifySnapshot("!"+token, binding, now); !errors.Is(err, ErrQueryValidationFailed) {
		t.Fatalf("malformed token accepted: %v", err)
	}
	if _, err := service.verifySnapshot(token, binding, now.Add(mongoSnapshotLifetime)); !errors.Is(err, ErrQueryPageOutOfRange) {
		t.Fatalf("expired snapshot usable: %v", err)
	}
}
