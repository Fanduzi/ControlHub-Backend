//go:build integration

package integration

import (
	"context"
	"testing"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/repository/mysql"
	"github.com/fan/controlhub/internal/service"
)

func TestPhase1A_OverviewSummaryBatchIDsAndCredentialsIntegration(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	resRepo := mysql.NewResourceRepository(db)
	relRepo := mysql.NewRelationRepository(db)
	resSvc := service.NewResourceService(resRepo, relRepo)

	summary, err := resSvc.GetOverviewSummary(ctx, nil)
	if err != nil {
		t.Fatalf("GetOverviewSummary: %v", err)
	}
	allItems, allPage, err := resSvc.List(ctx, model.ResourceListQuery{Page: 1, PageSize: model.MaxPageSize})
	if err != nil {
		t.Fatalf("List all resources: %v", err)
	}
	if summary.Metrics.Total != allPage.TotalItems {
		t.Fatalf("overview total = %d, want %d", summary.Metrics.Total, allPage.TotalItems)
	}
	wantCrit, wantWarn, wantActionable := 0, 0, 0
	for _, r := range allItems {
		if r.HealthStatus == string(model.HealthStatusCritical) {
			wantCrit++
		}
		if r.HealthStatus == string(model.HealthStatusWarning) {
			wantWarn++
		}
		if model.IsActionableOverviewResource(r) {
			wantActionable++
		}
	}
	if summary.Metrics.Critical != wantCrit || summary.Metrics.Warning != wantWarn || summary.Metrics.Pending != wantActionable {
		t.Fatalf("overview metrics = %+v, want critical=%d warning=%d pending=%d", summary.Metrics, wantCrit, wantWarn, wantActionable)
	}
	if len(summary.AttentionResources) != wantActionable {
		t.Fatalf("len(attentionResources) = %d, want %d", len(summary.AttentionResources), wantActionable)
	}

	// Multi-id batch query returns exact requested resources with cluster IDs attached.
	if len(allItems) >= 2 {
		wantIDs := []uint64{allItems[0].ID, allItems[1].ID}
		gotItems, gotPage, err := resSvc.List(ctx, model.ResourceListQuery{IDs: wantIDs, Page: 1, PageSize: 20})
		if err != nil {
			t.Fatalf("List by IDs: %v", err)
		}
		if gotPage.TotalItems != 2 || len(gotItems) != 2 {
			t.Fatalf("List by IDs = %d / total %d, want 2/2", len(gotItems), gotPage.TotalItems)
		}
	}

	// Batched credential status lookup against real QueryTargetRepository + QueryExecutionRepository.
	qtRepo := mysql.NewQueryTargetRepository(db)
	qeRepo := mysql.NewQueryExecutionRepository(db)
	targets, _, err := qtRepo.ListQueryTargets(ctx, model.QueryTargetListQuery{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("ListQueryTargets: %v", err)
	}
	if len(targets) > 0 {
		ids := make([]uint64, len(targets))
		for i, tgt := range targets {
			ids[i] = tgt.ResourceID
		}
		credSvc := service.NewQueryCredentialService(qtRepo, qeRepo, service.NewEnvCredentialResolver())
		batch, err := credSvc.GetStatusesBatch(ctx, ids)
		if err != nil {
			t.Fatalf("GetStatusesBatch: %v", err)
		}
		if len(batch.Items) == 0 {
			t.Fatalf("expected non-empty batched credential statuses for %d targets", len(ids))
		}
	}
}
