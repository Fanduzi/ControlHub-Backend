package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fan/controlhub/internal/model"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

const (
	auditMongoCollections        = "query.schema.mongo_collections.listed"
	mongoCollectionsTimeout      = 5 * time.Second
	mongoListIndexesBatchSize    = 64
	mongoMaxListedIndexesPerColl = 64
)

// MongoCollectionFieldInfo describes one approved scalar field on a governed collection.
type MongoCollectionFieldInfo struct {
	Name           string `json:"name"`
	DisclosureMode string `json:"disclosureMode"`
	Filterable     bool   `json:"filterable"`
}

// MongoIndexKeyInfo describes one ordered key field in a MongoDB index.
type MongoIndexKeyInfo struct {
	Field      string `json:"field"`
	Direction  string `json:"direction"`
	Filterable bool   `json:"filterable"`
}

// MongoIndexInfo describes one approved MongoDB index whose key fields are all
// either _id or explicitly approved on the collection.
type MongoIndexInfo struct {
	Name       string              `json:"name"`
	Keys       []MongoIndexKeyInfo `json:"keys"`
	Unique     bool                `json:"unique"`
	Sparse     bool                `json:"sparse"`
	Compound   bool                `json:"compound"`
	Partial    bool                `json:"partial"`
	TTLSeconds *int64              `json:"ttlSeconds"`
}

// MongoCollectionInfo describes one approved MongoDB collection, its approved
// fields, filtered indexes, and optional collection storage stats.
type MongoCollectionInfo struct {
	Name                       string                     `json:"name"`
	Fields                     []MongoCollectionFieldInfo `json:"fields"`
	IndexesAvailable           bool                       `json:"indexesAvailable"`
	HiddenUnapprovedIndexCount int                        `json:"hiddenUnapprovedIndexCount"`
	Indexes                    []MongoIndexInfo           `json:"indexes"`
	StatsAvailable             bool                       `json:"statsAvailable"`
	EstimatedDocuments         *int64                     `json:"estimatedDocuments"`
	StorageBytes               *int64                     `json:"storageBytes"`
}

// MongoCollectionsResult is the governed metadata response for
// GET /query-targets/{id}/mongo/collections.
type MongoCollectionsResult struct {
	Database       string                `json:"database"`
	AllowAggregate bool                  `json:"allowAggregate"`
	Collections    []MongoCollectionInfo `json:"collections"`
}

type mongoRawIndexSpec struct {
	Name                    string `bson:"name"`
	Key                     bson.D `bson:"key"`
	Unique                  bool   `bson:"unique"`
	Sparse                  bool   `bson:"sparse"`
	PartialFilterExpression bson.D `bson:"partialFilterExpression"`
	ExpireAfterSeconds      any    `bson:"expireAfterSeconds"`
}

type mongoListIndexesReply struct {
	Cursor struct {
		ID         int64               `bson:"id"`
		FirstBatch []mongoRawIndexSpec `bson:"firstBatch"`
	} `bson:"cursor"`
}

// ListCollections inspects approved collections on a MongoDB worksheet target,
// returning approved fields, redacted ordered index definitions (omitting any
// index referencing an unapproved field), and best-effort storage stats.
func (s *MongoWorksheet) ListCollections(ctx context.Context, identity model.QueryExecutionIdentity, targetID uint64) (MongoCollectionsResult, error) {
	var empty MongoCollectionsResult
	user, err := personalApprovalUser(identity)
	if err != nil {
		return empty, err
	}
	if s == nil || s.execution == nil {
		return empty, ErrQueryNotAllowed
	}
	attempt, cancel := context.WithTimeout(ctx, mongoCollectionsTimeout)
	defer cancel()
	target, err := s.execution.findTarget(attempt, targetID)
	if err != nil {
		return empty, err
	}
	if err := requireMFAForProductionTarget(attempt, target); err != nil {
		return empty, err
	}
	if identity.PersonalOwnerID != 0 {
		return readPersonalMetadata(attempt, s.execution, identity, target, auditMongoCollections, func(ctx context.Context) (MongoCollectionsResult, error) {
			return s.listCollections(ctx, user, target)
		})
	}
	result, err := s.listCollections(attempt, user, target)
	if attempt.Err() != nil {
		err = attempt.Err()
	}
	outcome := "success"
	if err != nil {
		outcome = "failed"
		if errors.Is(err, ErrQueryNotAllowed) || errors.Is(err, ErrQueryValidationFailed) || errors.Is(err, ErrQueryRateLimited) {
			outcome = "rejected"
		}
	}
	evidenceCtx, finish := context.WithTimeout(context.WithoutCancel(ctx), evidencePersistenceWindow)
	defer finish()
	if err := s.execution.executions.InsertAuditEvent(evidenceCtx, identity.ID, targetID, auditMongoCollections, outcome); err != nil {
		return empty, ErrQueryBackendFailure
	}
	if err != nil {
		return empty, err
	}
	return result, nil
}

func (s *MongoWorksheet) listCollections(ctx context.Context, user uint64, target model.QueryTarget) (MongoCollectionsResult, error) {
	var empty MongoCollectionsResult
	a, err := s.approvalContext(ctx, target, user)
	if err != nil {
		return empty, err
	}
	cred, tlsConfig, err := s.binding(ctx, target, a)
	if err != nil {
		return empty, err
	}
	release, ok := s.limiter.acquire(target.ResourceID, user, a.limits)
	if !ok {
		return empty, ErrQueryRateLimited
	}
	defer release()

	client, closeClient, err := s.acquireClient(ctx, a, cred, tlsConfig)
	if err != nil {
		return empty, err
	}
	defer closeClient()

	db := client.Database(a.Database)
	runOpts := options.RunCmd().SetReadPreference(readpref.SecondaryPreferred())

	collNames := make([]string, 0, len(a.Collections))
	for collName := range a.Collections {
		collNames = append(collNames, collName)
	}
	slices.Sort(collNames)

	collections := make([]MongoCollectionInfo, 0, len(collNames))
	for _, collName := range collNames {
		if err := ctx.Err(); err != nil {
			return empty, err
		}
		approvedFields := a.Collections[collName]
		fieldNames := make([]string, 0, len(approvedFields))
		for fieldName := range approvedFields {
			fieldNames = append(fieldNames, fieldName)
		}
		slices.Sort(fieldNames)
		fields := make([]MongoCollectionFieldInfo, 0, len(fieldNames))
		for _, fieldName := range fieldNames {
			mode := approvedFields[fieldName]
			fields = append(fields, MongoCollectionFieldInfo{
				Name:           fieldName,
				DisclosureMode: string(mode),
				Filterable:     mongoFieldFilterable(fieldName, approvedFields),
			})
		}

		info := MongoCollectionInfo{
			Name:    collName,
			Fields:  fields,
			Indexes: []MongoIndexInfo{},
		}

		// 1. Bounded listIndexes (degrades cleanly on Code 13 Unauthorized).
		listCmd := bson.D{
			{Key: "listIndexes", Value: collName},
			{Key: "cursor", Value: bson.D{{Key: "batchSize", Value: mongoListIndexesBatchSize}}},
			{Key: "maxTimeMS", Value: a.maxTimeMS},
		}
		var idxReply mongoListIndexesReply
		if err := db.RunCommand(deadlineFreeContext{ctx}, listCmd, runOpts).Decode(&idxReply); err != nil {
			var cmdErr mongo.CommandError
			if errors.As(err, &cmdErr) && cmdErr.Code == 13 {
				info.IndexesAvailable = false
				info.Indexes = []MongoIndexInfo{}
			} else if errors.As(err, &cmdErr) && cmdErr.Code == 26 {
				// NamespaceNotFound: approved collection not yet created.
				info.IndexesAvailable = true
				info.Indexes = []MongoIndexInfo{}
			} else {
				var remote model.QueryExecutionRemoteState
				return empty, mongoReplyError(err, &remote)
			}
		} else {
			if idxReply.Cursor.ID != 0 {
				killCmd := bson.D{
					{Key: "killCursors", Value: collName},
					{Key: "cursors", Value: bson.A{idxReply.Cursor.ID}},
				}
				_ = db.RunCommand(deadlineFreeContext{ctx}, killCmd, runOpts).Err()
			}
			info.IndexesAvailable = true
			info.Indexes, info.HiddenUnapprovedIndexCount = filterMongoIndexes(idxReply.Cursor.FirstBatch, approvedFields)
		}

		// 2. Bounded collStats (degrades cleanly on Code 13 Unauthorized).
		statsCmd := bson.D{
			{Key: "collStats", Value: collName},
			{Key: "maxTimeMS", Value: a.maxTimeMS},
		}
		var statsOut bson.M
		if err := db.RunCommand(deadlineFreeContext{ctx}, statsCmd, runOpts).Decode(&statsOut); err != nil {
			var cmdErr mongo.CommandError
			if errors.As(err, &cmdErr) && cmdErr.Code == 13 {
				info.StatsAvailable = false
				info.EstimatedDocuments = nil
				info.StorageBytes = nil
			} else if errors.As(err, &cmdErr) && cmdErr.Code == 26 {
				info.StatsAvailable = true
				zeroDocs := int64(0)
				zeroBytes := int64(0)
				info.EstimatedDocuments = &zeroDocs
				info.StorageBytes = &zeroBytes
			} else {
				var remote model.QueryExecutionRemoteState
				return empty, mongoReplyError(err, &remote)
			}
		} else {
			info.StatsAvailable = true
			if docs, ok := mongoNumericInt64(statsOut["count"]); ok && docs >= 0 {
				d := docs
				info.EstimatedDocuments = &d
			}
			if bytesVal, ok := mongoNumericInt64(statsOut["storageSize"]); ok && bytesVal >= 0 {
				b := bytesVal
				info.StorageBytes = &b
			}
		}

		collections = append(collections, info)
	}

	return MongoCollectionsResult{
		Database:       a.Database,
		AllowAggregate: a.AllowAggregate,
		Collections:    collections,
	}, nil
}

// mongoFieldFilterable aligns collection/index filterable flags strictly with
// parseMongoFilter in mongo_worksheet_query.go: a field is filterable ONLY when
// it matches the flat single-segment filter identifier grammar (no dotted paths
// or operators) AND is explicitly approved with raw_copy_allowed disclosure.
func mongoFieldFilterable(field string, approvedFields map[string]model.ResultDisclosureMode) bool {
	if !mongoFieldNameValid(field) {
		return false
	}
	mode, ok := approvedFields[field]
	return ok && mode == model.ResultDisclosureRawCopyAllowed
}

// filterMongoIndexes preserves exact ordered bson.D key order, aligns each
// key's filterable flag strictly with parseMongoFind (including _id), and omits
// any index whose key fields OR partialFilterExpression reference an unapproved
// field (or an unverified BSON shape), incrementing hiddenUnapprovedIndexCount
// so unapproved field names and custom index names referencing them never leak.
func filterMongoIndexes(rawSpecs []mongoRawIndexSpec, approvedFields map[string]model.ResultDisclosureMode) ([]MongoIndexInfo, int) {
	limit := len(rawSpecs)
	if limit > mongoMaxListedIndexesPerColl {
		limit = mongoMaxListedIndexesPerColl
	}
	out := make([]MongoIndexInfo, 0, limit)
	hidden := 0
	for i := 0; i < limit; i++ {
		spec := rawSpecs[i]
		if len(spec.Key) == 0 {
			hidden++
			continue
		}
		if len(spec.PartialFilterExpression) > 0 && !mongoPartialFilterExpressionApproved(spec.PartialFilterExpression, approvedFields) {
			hidden++
			continue
		}
		approved := true
		keys := make([]MongoIndexKeyInfo, 0, len(spec.Key))
		for _, elem := range spec.Key {
			field := elem.Key
			if field == "_id" {
				keys = append(keys, MongoIndexKeyInfo{
					Field:      "_id",
					Direction:  mongoIndexDirectionString(elem.Value),
					Filterable: mongoFieldFilterable("_id", approvedFields),
				})
				continue
			}
			if _, ok := approvedFields[field]; !ok {
				approved = false
				break
			}
			keys = append(keys, MongoIndexKeyInfo{
				Field:      field,
				Direction:  mongoIndexDirectionString(elem.Value),
				Filterable: mongoFieldFilterable(field, approvedFields),
			})
		}
		if !approved {
			hidden++
			continue
		}
		var ttlPtr *int64
		if spec.ExpireAfterSeconds != nil {
			if ttl, ok := mongoNumericInt64(spec.ExpireAfterSeconds); ok && ttl >= 0 {
				tVal := ttl
				ttlPtr = &tVal
			}
		}
		out = append(out, MongoIndexInfo{
			Name:       spec.Name,
			Keys:       keys,
			Unique:     spec.Unique,
			Sparse:     spec.Sparse,
			Compound:   len(keys) > 1,
			Partial:    len(spec.PartialFilterExpression) > 0,
			TTLSeconds: ttlPtr,
		})
	}
	return out, hidden
}

const mongoPartialFilterMaxDepth = 16

func mongoPartialFilterExpressionApproved(expr bson.D, approvedFields map[string]model.ResultDisclosureMode) bool {
	if len(expr) == 0 {
		return true
	}
	return mongoPartialFilterDocApproved(expr, approvedFields, 0)
}

func mongoPartialFilterDocApproved(doc bson.D, approvedFields map[string]model.ResultDisclosureMode, depth int) bool {
	if depth > mongoPartialFilterMaxDepth || len(doc) == 0 {
		return false
	}
	for _, elem := range doc {
		if elem.Key == "" {
			return false
		}
		if strings.HasPrefix(elem.Key, "$") {
			switch elem.Key {
			case "$and", "$or", "$nor":
				arr, ok := elem.Value.(bson.A)
				if !ok || len(arr) == 0 {
					return false
				}
				for _, item := range arr {
					subDoc, ok := item.(bson.D)
					if !ok || !mongoPartialFilterDocApproved(subDoc, approvedFields, depth+1) {
						return false
					}
				}
			default:
				// Unsupported or dynamic document-level operator ($expr, $where,
				// $jsonSchema, etc.) fails closed.
				return false
			}
			continue
		}
		if _, ok := approvedFields[elem.Key]; !ok {
			return false
		}
		if !mongoPartialFilterFieldValueSafe(elem.Value, depth+1) {
			return false
		}
	}
	return true
}

func mongoPartialFilterFieldValueSafe(v any, depth int) bool {
	if depth > mongoPartialFilterMaxDepth {
		return false
	}
	if mongoPartialFilterScalarSafe(v) {
		return true
	}
	opDoc, ok := v.(bson.D)
	if !ok || len(opDoc) == 0 {
		return false
	}
	for _, op := range opDoc {
		switch op.Key {
		case "$eq", "$ne", "$gt", "$gte", "$lt", "$lte", "$exists", "$type":
			if !mongoPartialFilterScalarSafe(op.Value) {
				return false
			}
		case "$in", "$nin":
			arr, ok := op.Value.(bson.A)
			if !ok {
				return false
			}
			for _, item := range arr {
				if !mongoPartialFilterScalarSafe(item) {
					return false
				}
			}
		case "$not":
			if _, isRegex := op.Value.(bson.Regex); isRegex {
				continue
			}
			if !mongoPartialFilterFieldValueSafe(op.Value, depth+1) {
				return false
			}
		default:
			// Reject nested sub-document equality or unsupported operators ($elemMatch, etc.).
			return false
		}
	}
	return true
}

func mongoPartialFilterScalarSafe(v any) bool {
	switch v.(type) {
	case nil, bool,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64,
		string,
		bson.ObjectID, bson.DateTime, bson.Decimal128, bson.Timestamp, bson.Binary, bson.Regex:
		return true
	default:
		return false
	}
}

func mongoIndexDirectionString(v any) string {
	switch x := v.(type) {
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case int:
		return strconv.Itoa(x)
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && math.Trunc(x) == x && x >= math.MinInt64 && x <= math.MaxInt64 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	default:
		return fmt.Sprint(v)
	}
}

func mongoNumericInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case int:
		return int64(x), true
	case uint32:
		return int64(x), true
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), true
		}
		return 0, false
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && x >= math.MinInt64 && x <= float64(math.MaxInt64) {
			return int64(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}
