package model

import (
	"strings"
	"testing"
)

func TestDBHealthScoringWeights_ValidatePerWeightRangeAndSum(t *testing.T) {
	// Explicit 0 weights summing to 100 are valid.
	validZero := DBHealthScoringWeights{SchemaDesign: 100, IndexHygiene: 0, StorageBloat: 0, CapacityRunway: 0, RuntimeStability: 0}
	if err := validZero.Validate(); err != nil {
		t.Fatalf("explicit zero weights summing to 100 must succeed: %v", err)
	}

	// Individual weight > 100 rejected even if negative counterweights make sum=100.
	over100 := DBHealthScoringWeights{SchemaDesign: 120, IndexHygiene: -20, StorageBloat: 0, CapacityRunway: 0, RuntimeStability: 0}
	if err := over100.Validate(); err == nil {
		t.Fatal("weight > 100 must fail validation")
	}
	over100Pos := DBHealthScoringWeights{SchemaDesign: 101, IndexHygiene: 0, StorageBloat: 0, CapacityRunway: 0, RuntimeStability: 0}
	if err := over100Pos.Validate(); err == nil || !strings.Contains(err.Error(), "between 0 and 100") {
		t.Fatalf("expected 0..100 range error, got %v", err)
	}
}

func TestDBTableLifecycleQuery_UnicodeRuneCountValidation(t *testing.T) {
	// 43 CJK chars = 129 UTF-8 bytes, 43 runes -> MUST be accepted (<= 128 chars).
	cjk43 := strings.Repeat("表", 43)
	q, err := (DBTableLifecycleQuery{Database: cjk43, Table: cjk43, Days: 7}).ValidateAndNormalize()
	if err != nil {
		t.Fatalf("43-char CJK identifier (129 bytes, 43 runes) must be valid, got err=%v", err)
	}
	if q.Table != cjk43 || q.Database != cjk43 {
		t.Fatalf("expected exact CJK identifiers preserved, got db=%q tbl=%q", q.Database, q.Table)
	}

	// 128 CJK runes -> valid; 129 CJK runes -> rejected.
	cjk128 := strings.Repeat("表", 128)
	if _, err := (DBTableLifecycleQuery{Table: cjk128}).ValidateAndNormalize(); err != nil {
		t.Fatalf("128-rune CJK table name must be valid, got err=%v", err)
	}
	cjk129 := strings.Repeat("表", 129)
	if _, err := (DBTableLifecycleQuery{Table: cjk129}).ValidateAndNormalize(); err == nil {
		t.Fatal("129-rune CJK table name must be rejected")
	}
}
