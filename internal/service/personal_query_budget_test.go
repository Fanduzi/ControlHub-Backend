package service

import (
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestPersonalResultDeliveryBoundary(t *testing.T) {
	page := func() model.QueryExecuteResponse {
		return model.QueryExecuteResponse{ExecutionID: 17, Status: model.QueryExecutionSuccess, Columns: []model.QueryResultColumn{{Name: "v", DisplayMode: model.ResultDisclosureRawCopyAllowed, CopyAllowed: true}}, Rows: [][]any{{"value"}}, RowCount: 1, CellTruncated: [][]bool{{false}}}
	}
	if !personalResultMayLeave(page(), 1) {
		t.Fatal("complete disclosed result must pass")
	}
	for name, mutate := range map[string]func(*model.QueryExecuteResponse){
		"missing execution": func(r *model.QueryExecuteResponse) { r.ExecutionID = 0 },
		"masked":            func(r *model.QueryExecuteResponse) { r.Columns[0].DisplayMode = model.ResultDisclosureMaskedNoCopy }, "no copy": func(r *model.QueryExecuteResponse) { r.Columns[0].CopyAllowed = false }, "truncated": func(r *model.QueryExecuteResponse) { r.CellTruncated[0][0] = true }, "missing flag": func(r *model.QueryExecuteResponse) { r.CellTruncated[0] = nil }, "mismatched count": func(r *model.QueryExecuteResponse) { r.RowCount = 0 }, "incomplete row": func(r *model.QueryExecuteResponse) { r.Rows[0] = nil }, "missing columns": func(r *model.QueryExecuteResponse) { r.Columns = nil }, "unsuccessful": func(r *model.QueryExecuteResponse) { r.Status = model.QueryExecutionFailed },
	} {
		t.Run(name, func(t *testing.T) {
			r := page()
			mutate(&r)
			if personalResultMayLeave(r, 1) {
				t.Fatal("non-deliverable result was accepted")
			}
		})
	}
	empty := page()
	empty.Rows = [][]any{}
	empty.RowCount = 0
	empty.CellTruncated = nil
	if !personalResultMayLeave(empty, 1) {
		t.Fatal("valid zero-row result refused")
	}
	if personalResultMayLeave(page(), 0) {
		t.Fatal("row budget ignored")
	}
}

func TestPersonalTargetUsesKnownEnvironmentAndEngine(t *testing.T) {
	for _, tc := range []struct {
		slug, name, engine string
		pg, want           bool
	}{{"dev", "Development", "mysql", false, true}, {"staging", "Staging", "tidb", false, true}, {"staging", "Staging", "postgresql", true, true}, {"staging", "Staging", "postgresql", false, false}, {"prod", "Staging", "mysql", true, false}, {"dev", "Production", "mysql", true, false}, {"staging", "Staging", "redis", true, true}, {"dev", "Development", "mongodb", false, true}, {"staging", "Staging", "clickhouse", false, true}, {"prod", "Staging", "redis", true, false}, {"", "Staging", "mysql", true, false}} {
		target := model.QueryTarget{EnvironmentSlug: tc.slug, ConnectionContext: model.QueryTargetConnectionContext{Environment: tc.name, Engine: tc.engine}}
		if eligiblePersonalTarget(target, tc.pg) != tc.want {
			t.Errorf("unexpected eligibility for %s/%s/%s pg=%t", tc.slug, tc.name, tc.engine, tc.pg)
		}
	}
}
