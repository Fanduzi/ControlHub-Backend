package sqlexec

import (
	"errors"
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestSingleTXNonPKPredicateSuggestsBatchedMode(t *testing.T) {
	t.Parallel()

	const wantHint = "or switch executionMode to dml_batched for non-primary-key predicates"
	bounds := model.SQLExecPlanBounds{MaxAffectedRows: 100, StatementTimeoutSec: 30}

	_, err := CompileDMLSingleTX(CompileInput{
		Engine:       model.DBExecEngineMySQL,
		DatabaseName: "orders",
		SQL:          "UPDATE order_items SET status = 'archived' WHERE status = 'pending'",
		TableMeta:    sampleMySQLTableMeta(),
		Bounds:       bounds,
	})
	if !errors.Is(err, ErrPlanRejected) || !strings.Contains(err.Error(), wantHint) {
		t.Fatalf("MySQL non-PK err = %v, want ErrPlanRejected containing %q", err, wantHint)
	}

	_, err = CompileDMLSingleTX(CompileInput{
		Engine:       model.DBExecEnginePostgreSQL,
		DatabaseName: "orders",
		SchemaName:   "public",
		SQL:          "UPDATE public.order_items SET status = 'archived' WHERE status = 'pending'",
		TableMeta:    samplePGTableMeta(),
		Bounds:       bounds,
	})
	if !errors.Is(err, ErrPlanRejected) || !strings.Contains(err.Error(), wantHint) {
		t.Fatalf("PG non-PK err = %v, want ErrPlanRejected containing %q", err, wantHint)
	}
}
