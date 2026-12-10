package service

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/fan/controlhub/internal/model"
)

const mongoSnapshotLifetime = time.Minute

type mongoSnapshot struct {
	Timestamp bson.Timestamp `json:"t"`
	Expires   int64          `json:"e"`
}

type mongoResultPage struct {
	Request  *model.QueryExecutePaginationRequest
	Snapshot mongoSnapshot
	Binding  [sha256.Size]byte
	Response *model.QueryExecutePaginationResponse
	Token    string
	Offset   int
}

func (s *MongoWorksheet) preparePage(identity model.QueryExecutionIdentity, target model.QueryTarget, req model.QueryExecuteRequest, a mongoApproval, query mongoFindQuery, rowCap int) (mongoResultPage, error) {
	if req.Pagination == nil {
		if req.MongoSnapshot != "" {
			return mongoResultPage{}, ErrQueryValidationFailed
		}
		return mongoResultPage{}, nil
	}
	page := *req.Pagination
	if len(s.snapshotKey) == 0 || len(query.sort) == 0 || query.sort[len(query.sort)-1].Key != "_id" {
		return mongoResultPage{}, ErrQueryValidationFailed
	}
	offset := (page.Page - 1) * page.PageSize
	if offset >= rowCap {
		return mongoResultPage{}, ErrQueryPageOutOfRange
	}
	// Include the current approval, managed version/policy, requested statement,
	// and actor in the authenticated binding. Any edit or version bump invalidates
	// in-flight snapshots across all replicas.
	scope, err := json.Marshal(struct {
		ActorKind                       model.QueryExecutionActorKind
		ActorID, TargetID, CredentialID uint64
		Statement                       string
		RowCap, PageSize                int
		Approval                        mongoApproval
		Managed                         bool
		ManagedVersion                  uint64
		EnvironmentPolicy               model.QueryEnvironmentPolicy
	}{identity.Kind, identity.ID, target.ResourceID, identity.CredentialID, req.Statement, rowCap, page.PageSize, a, a.managed, a.managedVersion, a.environmentPolicy})
	if err != nil {
		return mongoResultPage{}, ErrQueryBackendFailure
	}
	out := mongoResultPage{Request: &page, Offset: offset, Binding: sha256.Sum256(scope)}
	if req.MongoSnapshot == "" {
		if page.Page != 1 {
			return mongoResultPage{}, ErrQueryValidationFailed
		}
		return out, nil
	}
	out.Snapshot, err = s.verifySnapshot(req.MongoSnapshot, out.Binding, time.Now())
	return out, err
}

func (s *MongoWorksheet) snapshotSignature(payload []byte, binding [sha256.Size]byte) []byte {
	mac := hmac.New(sha256.New, s.snapshotKey)
	mac.Write([]byte("controlhub/mongodb/snapshot/v1\x00"))
	mac.Write(binding[:])
	mac.Write(payload)
	return mac.Sum(nil)
}

func (s *MongoWorksheet) signSnapshot(snap mongoSnapshot, binding [sha256.Size]byte) string {
	payload, _ := json.Marshal(snap) // fixed scalar fields
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(s.snapshotSignature(payload, binding))
}

func (s *MongoWorksheet) verifySnapshot(token string, binding [sha256.Size]byte, now time.Time) (mongoSnapshot, error) {
	var snap mongoSnapshot
	part, signature, ok := strings.Cut(token, ".")
	if !ok {
		return snap, ErrQueryValidationFailed
	}
	payload, err := base64.RawURLEncoding.DecodeString(part)
	provided, sigErr := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || sigErr != nil || !hmac.Equal(s.snapshotSignature(payload, binding), provided) || json.Unmarshal(payload, &snap) != nil || snap.Timestamp.T == 0 {
		return mongoSnapshot{}, ErrQueryValidationFailed
	}
	if now.Unix() >= snap.Expires {
		return mongoSnapshot{}, ErrQueryPageOutOfRange
	}
	return snap, nil
}
