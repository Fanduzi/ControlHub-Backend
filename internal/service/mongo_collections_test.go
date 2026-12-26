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

	// Verify _id_ remains visible, is not compound, and is NOT filterable because
	// _id is not explicitly approved as raw_copy_allowed.
	if indexes[0].Name != "_id_" || indexes[0].Compound || len(indexes[0].Keys) != 1 || indexes[0].Keys[0].Filterable || indexes[0].Keys[0].Direction != "1" {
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

func TestFilterMongoIndexes_FilterableMatchesParseMongoFind(t *testing.T) {
	a := mongoTestApproval()
	fields := a.Collections["orders"]
	delete(fields, "_id")
	fields["error.code"] = model.ResultDisclosureRawCopyAllowed

	for _, f := range []string{"_id", "error.code", "status", "customer"} {
		spec := mongoRawIndexSpec{Name: "idx_" + f, Key: bson.D{{Key: f, Value: int32(1)}}}
		idx, hidden := filterMongoIndexes([]mongoRawIndexSpec{spec}, fields)
		if hidden != 0 || len(idx) != 1 {
			t.Fatalf("field %q: got len=%d hidden=%d, want 1/0", f, len(idx), hidden)
		}
		_, parseErr := parseMongoFind(`db.orders.find({"`+f+`":"example"})`, a)
		wantFilterable := parseErr == nil
		if idx[0].Keys[0].Filterable != wantFilterable {
			t.Fatalf("field %q: index filterable=%v, parseMongoFind err=%v", f, idx[0].Keys[0].Filterable, parseErr)
		}
		if gotField := mongoFieldFilterable(f, fields); gotField != wantFilterable {
			t.Fatalf("field %q: mongoFieldFilterable=%v, parseMongoFind err=%v", f, gotField, parseErr)
		}
	}

	// Explicitly approving _id as raw_copy_allowed makes it filterable (matching parseMongoFind);
	// approving _id as masked_no_copy keeps it visible but non-filterable.
	fields["_id"] = model.ResultDisclosureRawCopyAllowed
	idxRawID, _ := filterMongoIndexes([]mongoRawIndexSpec{{Name: "_id_", Key: bson.D{{Key: "_id", Value: int32(1)}}}}, fields)
	if _, err := parseMongoFind(`db.orders.find({"_id":"example"})`, a); err != nil {
		t.Fatalf("expected raw _id filter to parse: %v", err)
	}
	if !idxRawID[0].Keys[0].Filterable {
		t.Fatal("expected _id_ index to be filterable when _id is raw_copy_allowed")
	}

	fields["_id"] = model.ResultDisclosureMaskedNoCopy
	idxMaskedID, _ := filterMongoIndexes([]mongoRawIndexSpec{{Name: "_id_", Key: bson.D{{Key: "_id", Value: int32(1)}}}}, fields)
	if _, err := parseMongoFind(`db.orders.find({"_id":"example"})`, a); err == nil {
		t.Fatal("expected masked _id filter to be rejected by parseMongoFind")
	}
	if idxMaskedID[0].Keys[0].Filterable {
		t.Fatal("expected _id_ index NOT to be filterable when _id is masked_no_copy")
	}
}

func TestFilterMongoIndexes_PartialFilterExpressionHygiene(t *testing.T) {
	fields := map[string]model.ResultDisclosureMode{
		"status": model.ResultDisclosureRawCopyAllowed,
		"amount": model.ResultDisclosureRawCopyAllowed,
	}

	// 1. Partial filter referencing unapproved "region" MUST be omitted & counted.
	specs := []mongoRawIndexSpec{
		{
			Name:                    "status_by_region",
			Key:                     bson.D{{Key: "status", Value: int32(1)}},
			PartialFilterExpression: bson.D{{Key: "region", Value: "east"}},
		},
		// 2. Nested $and referencing unapproved "secretTier" MUST be omitted & counted.
		{
			Name: "status_and_secret",
			Key:  bson.D{{Key: "status", Value: int32(1)}},
			PartialFilterExpression: bson.D{{
				Key: "$and",
				Value: bson.A{
					bson.D{{Key: "status", Value: "paid"}},
					bson.D{{Key: "secretTier", Value: bson.D{{Key: "$in", Value: bson.A{"vip"}}}}},
				},
			}},
		},
		// 3. Unsupported $expr operator fails closed -> omitted & counted.
		{
			Name: "status_expr",
			Key:  bson.D{{Key: "status", Value: int32(1)}},
			PartialFilterExpression: bson.D{{
				Key:   "$expr",
				Value: bson.D{{Key: "$gt", Value: bson.A{"$secret", int32(0)}}},
			}},
		},
		// 4. Unsupported BSON shape (bson.M) fails closed -> omitted & counted.
		{
			Name: "status_bad_shape",
			Key:  bson.D{{Key: "status", Value: int32(1)}},
			PartialFilterExpression: bson.D{{
				Key:   "status",
				Value: bson.M{"$eq": "paid"},
			}},
		},
		// 5. Nested $and referencing ONLY approved fields with safe comparison operators -> preserved!
		{
			Name: "status_paid_high_amount",
			Key:  bson.D{{Key: "status", Value: int32(1)}},
			PartialFilterExpression: bson.D{{
				Key: "$and",
				Value: bson.A{
					bson.D{{Key: "status", Value: "paid"}},
					bson.D{{Key: "amount", Value: bson.D{{Key: "$gt", Value: int32(100)}}}},
				},
			}},
		},
	}

	got, hidden := filterMongoIndexes(specs, fields)
	if hidden != 4 {
		t.Fatalf("hiddenUnapprovedIndexCount = %d, want 4", hidden)
	}
	if len(got) != 1 || got[0].Name != "status_paid_high_amount" || !got[0].Partial {
		t.Fatalf("unexpected visible partial indexes: %+v", got)
	}
}
