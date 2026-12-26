package service

import (
	"testing"

	"github.com/fan/controlhub/internal/model"
	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestFilterMongoIndexes_PreservesOrderAndRedactsUnapprovedFields(t *testing.T) {
	approved := map[string]model.ResultDisclosureMode{
		"status":        model.ResultDisclosureRawCopyAllowed,
		"region":        model.ResultDisclosureRawCopyAllowed,
		"customerEmail": model.ResultDisclosureMaskedNoCopy,
		"createdAt":     model.ResultDisclosureRawCopyAllowed,
	}

	raw := []mongoRawIndexSpec{
		{
			Name: "_id_",
			Key:  bson.D{{Key: "_id", Value: int32(1)}},
		},
		{
			Name: "status_1_region_-1",
			Key: bson.D{
				{Key: "status", Value: int32(1)},
				{Key: "region", Value: float64(-1)},
			},
			Unique: true,
		},
		{
			Name:   "customerEmail_1",
			Key:    bson.D{{Key: "customerEmail", Value: int32(1)}},
			Sparse: true,
		},
		{
			// References unapproved field "secretToken" -> MUST be omitted & counted.
			Name: "status_1_secretToken_1",
			Key: bson.D{
				{Key: "status", Value: int32(1)},
				{Key: "secretToken", Value: int32(1)},
			},
		},
		{
			Name:                    "createdAt_ttl_partial",
			Key:                     bson.D{{Key: "createdAt", Value: int64(1)}},
			PartialFilterExpression: bson.D{{Key: "status", Value: "paid"}},
			ExpireAfterSeconds:      float64(3600),
		},
	}

	indexes, hidden := filterMongoIndexes(raw, approved)
	if hidden != 1 {
		t.Fatalf("hiddenUnapprovedIndexCount = %d, want 1", hidden)
	}
	if len(indexes) != 4 {
		t.Fatalf("len(indexes) = %d, want 4: %+v", len(indexes), indexes)
	}

	// Verify _id_ is filterable and not compound.
	if indexes[0].Name != "_id_" || indexes[0].Compound || len(indexes[0].Keys) != 1 || !indexes[0].Keys[0].Filterable || indexes[0].Keys[0].Direction != "1" {
		t.Fatalf("unexpected _id_ index: %+v", indexes[0])
	}
	// Verify compound index preserves exact ordered bson.D key order (status -> region).
	if indexes[1].Name != "status_1_region_-1" || !indexes[1].Compound || !indexes[1].Unique ||
		len(indexes[1].Keys) != 2 ||
		indexes[1].Keys[0].Field != "status" || indexes[1].Keys[0].Direction != "1" || !indexes[1].Keys[0].Filterable ||
		indexes[1].Keys[1].Field != "region" || indexes[1].Keys[1].Direction != "-1" || !indexes[1].Keys[1].Filterable {
		t.Fatalf("unexpected compound index: %+v", indexes[1])
	}
	// Verify masked_no_copy field is NOT filterable.
	if indexes[2].Name != "customerEmail_1" || !indexes[2].Sparse || indexes[2].Keys[0].Filterable {
		t.Fatalf("masked field index must not be filterable: %+v", indexes[2])
	}
	// Verify partial & TTL extraction.
	if indexes[3].Name != "createdAt_ttl_partial" || !indexes[3].Partial || indexes[3].TTLSeconds == nil || *indexes[3].TTLSeconds != 3600 {
		t.Fatalf("unexpected partial TTL index: %+v", indexes[3])
	}
}

func TestFilterMongoIndexes_CapsAt64(t *testing.T) {
	approved := map[string]model.ResultDisclosureMode{"status": model.ResultDisclosureRawCopyAllowed}
	raw := make([]mongoRawIndexSpec, 75)
	for i := range raw {
		raw[i] = mongoRawIndexSpec{
			Name: "idx",
			Key:  bson.D{{Key: "status", Value: int32(1)}},
		}
	}
	indexes, hidden := filterMongoIndexes(raw, approved)
	if len(indexes) != mongoMaxListedIndexesPerColl || hidden != 0 {
		t.Fatalf("got len=%d hidden=%d, want 64/0", len(indexes), hidden)
	}
}
