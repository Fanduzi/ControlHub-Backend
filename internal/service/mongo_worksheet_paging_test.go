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
