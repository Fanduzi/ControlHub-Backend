package service

import (
	"errors"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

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
