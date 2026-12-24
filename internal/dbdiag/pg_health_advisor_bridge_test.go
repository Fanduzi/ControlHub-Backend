package dbdiag

import (
	"strings"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestRenderPGCanonicalCreateTable_PreservesDefaultsAndGeneratedExpressions(t *testing.T) {
	baseCols := []pgCanonicalColumnDef{
		{AttNum: 1, Name: "id", FormattedType: "bigint", NotNull: true, Identity: "a"},
		{AttNum: 2, Name: "priority", FormattedType: "integer", NotNull: true, DefaultExpr: "1"},
		{AttNum: 3, Name: "total_cents", FormattedType: "bigint", NotNull: true, DefaultExpr: "(qty * unit_price)", Generated: "s"},
	}
	cons := []pgCanonicalConstraintDef{
		{Name: "orders_pkey", Type: "p", Definition: "PRIMARY KEY (id)"},
		{Name: "chk_priority", Type: "c", Definition: "CHECK ((priority > 0))"},
	}
	idxs := []string{
		`CREATE INDEX idx_orders_priority ON public.orders USING btree (priority)`,
	}

	ddlV1, err := renderPGCanonicalCreateTable("public", "orders", "Orders table", baseCols, cons, idxs)
	if err != nil {
		t.Fatalf("render v1: %v", err)
	}
	colsV2 := append([]pgCanonicalColumnDef(nil), baseCols...)
	colsV2[1].DefaultExpr = "2"
	ddlV2, err := renderPGCanonicalCreateTable("public", "orders", "Orders table", colsV2, cons, idxs)
	if err != nil {
		t.Fatalf("render v2: %v", err)
	}

	c1, h1, err := NormalizeCanonicalDDL(model.DBDiagEnginePostgreSQL, ddlV1)
	if err != nil {
		t.Fatalf("normalize v1: %v", err)
	}
	c2, h2, err := NormalizeCanonicalDDL(model.DBDiagEnginePostgreSQL, ddlV2)
	if err != nil {
		t.Fatalf("normalize v2: %v", err)
	}
	if h1 == h2 || c1 == c2 {
		t.Fatalf("PG DEFAULT 1 -> DEFAULT 2 MUST produce distinct canonical hashes:\nc1=%s\nc2=%s", c1, c2)
	}
	if !strings.Contains(c1, `"priority" integer DEFAULT 1 NOT NULL`) || !strings.Contains(c2, `"priority" integer DEFAULT 2 NOT NULL`) {
		t.Fatalf("exact DEFAULT expressions missing:\nc1=%s\nc2=%s", c1, c2)
	}
	if !strings.Contains(c1, `GENERATED ALWAYS AS ((qty * unit_price)) STORED`) {
		t.Fatalf("generated stored expression missing:\n%s", c1)
	}
	if !strings.Contains(c1, `CONSTRAINT "orders_pkey" PRIMARY KEY (id)`) || !strings.Contains(c1, `CONSTRAINT "chk_priority" CHECK ((priority > 0))`) {
		t.Fatalf("table constraints missing:\n%s", c1)
	}
	if !strings.Contains(c1, `CREATE INDEX idx_orders_priority ON public.orders USING btree (priority);`) {
		t.Fatalf("secondary index missing:\n%s", c1)
	}

	diffLines, added, removed := ComputeLineUnifiedDiff(c1, c2, 1)
	if added != 1 || removed != 1 || len(diffLines) == 0 {
		t.Fatalf("expected +1/-1 unified diff for DEFAULT 1 -> DEFAULT 2, got +%d/-%d lines=%+v", added, removed, diffLines)
	}

	// Generated expression change must also produce distinct hashes.
	colsV3 := append([]pgCanonicalColumnDef(nil), baseCols...)
	colsV3[2].DefaultExpr = "((qty * unit_price) + 100)"
	ddlV3, err := renderPGCanonicalCreateTable("public", "orders", "Orders table", colsV3, cons, idxs)
	if err != nil {
		t.Fatalf("render v3: %v", err)
	}
	_, h3, err := NormalizeCanonicalDDL(model.DBDiagEnginePostgreSQL, ddlV3)
	if err != nil {
		t.Fatalf("normalize v3: %v", err)
	}
	if h3 == h1 {
		t.Fatalf("distinct GENERATED ALWAYS AS (...) STORED expressions must produce distinct hashes")
	}
}
