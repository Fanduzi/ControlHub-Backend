package mysql

import (
	"encoding/json"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestExecutionPlanMatchesTable_ArchiveAndGhostOrphanCleanup(t *testing.T) {
	// 1. throttled_archive bounds matching base table (MySQL case-insensitive).
	archiveBounds, _ := json.Marshal(model.SQLExecPlanBounds{
		ArchiveOptions: &model.SQLExecArchiveBounds{
			ArchiveAction:      model.ArchiveActionCopyThenDelete,
			ArchiveTargetTable: "orders_archive",
			TableName:          "orders",
			PKColumn:           "id",
		},
	})
	if !executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", nil, archiveBounds, "shop_demo", "ORDERS") {
		t.Fatal("expected throttled_archive bounds to match base table orders")
	}
	if executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", nil, archiveBounds, "other_db", "orders") {
		t.Fatal("expected throttled_archive bounds NOT to match different database")
	}
	if executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", nil, archiveBounds, "shop_demo", "users") {
		t.Fatal("expected throttled_archive bounds NOT to match unrelated table users")
	}

	// 2. ghost_orphan_cleanup bounds matching baseTableName (even though dropped table is _orders_gho).
	ghostBounds, _ := json.Marshal(model.SQLExecPlanBounds{
		GhostOrphanCleanupOptions: &model.SQLExecGhostOrphanCleanupBounds{
			Tables: []model.SQLExecGhostOrphanBoundTable{
				{
					DatabaseName:  "shop_demo",
					TableName:     "_orders_gho",
					BaseTableName: "orders",
					Suffix:        model.GhostOrphanSuffixGHO,
				},
			},
			MinCooldownHours: 24,
		},
	})
	if !executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", nil, ghostBounds, "shop_demo", "orders") {
		t.Fatal("expected ghost_orphan_cleanup bounds to match baseTableName orders")
	}
	if executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", nil, ghostBounds, "shop_demo", "payments") {
		t.Fatal("expected ghost_orphan_cleanup bounds NOT to match unrelated table payments")
	}

	// 3. rendered_steps_json matching baseTableName directly.
	ghostSteps, _ := json.Marshal([]model.SQLExecPlanStep{
		{
			Ordinal:       1,
			Kind:          model.SQLExecModeGhostOrphanCleanup,
			DatabaseName:  "shop_demo",
			TableName:     "_invoices_del",
			BaseTableName: "invoices",
		},
	})
	if !executionPlanMatchesTable(model.DBDiagEngineMySQL, "shop_demo", "", ghostSteps, nil, "shop_demo", "invoices") {
		t.Fatal("expected ghost_orphan_cleanup rendered steps to match baseTableName invoices")
	}
}
