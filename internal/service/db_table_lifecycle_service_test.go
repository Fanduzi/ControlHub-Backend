package service

import (
	"context"
	"testing"
	"time"

	"github.com/fan/controlhub/internal/model"
)

type stubBlastRadiusAnalyzer struct {
	resp *model.BlastRadiusResponse
}

func (s stubBlastRadiusAnalyzer) Analyze(_ context.Context, _ uint64, _ int) (*model.BlastRadiusResponse, error) {
	return s.resp, nil
}

type stubTableLifecycleRepo struct {
	sizes     []model.DBTableSizeSnapshotRow
	schemas   []model.DBTableSchemaSnapshotRow
	govEvents []model.DBTableLifecycleEvent
	teamNames map[uint64]string
}

func (r *stubTableLifecycleRepo) ListTableSizeSnapshots(context.Context, uint64, uint64, string, string, time.Time, int) ([]model.DBTableSizeSnapshotRow, error) {
	return r.sizes, nil
}
func (r *stubTableLifecycleRepo) ListTableSchemaSnapshots(context.Context, uint64, uint64, string, string) ([]model.DBTableSchemaSnapshotRow, error) {
	return r.schemas, nil
}
func (r *stubTableLifecycleRepo) ListScopedTableGovernanceEvents(context.Context, uint64, string, string, time.Time, int) ([]model.DBTableLifecycleEvent, error) {
	return r.govEvents, nil
}
func (r *stubTableLifecycleRepo) GetTeamNamesByOwnerIDs(context.Context, []uint64) (map[uint64]string, error) {
	return r.teamNames, nil
}

func TestBuildTableSchemaVersionsAndEvents_AdjacentDiffsAndChronology(t *testing.T) {
	t1 := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	v1DDL := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  `status` varchar(32) NOT NULL,\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB"
	v2DDL := "CREATE TABLE `orders` (\n  `id` bigint unsigned NOT NULL AUTO_INCREMENT,\n  `status` varchar(32) NOT NULL,\n  `discount_cents` bigint NOT NULL DEFAULT '0',\n  PRIMARY KEY (`id`)\n) ENGINE=InnoDB"

	versions, events := buildTableSchemaVersionsAndEvents([]model.DBTableSchemaSnapshotRow{
		{ID: 11, VersionNumber: 1, CapturedAt: t1, CanonicalDDLSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CanonicalDDL: v1DDL},
		{ID: 12, VersionNumber: 2, CapturedAt: t2, CanonicalDDLSHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", CanonicalDDL: v2DDL},
	}, t1.Add(-time.Hour))

	if len(versions) != 2 {
		t.Fatalf("expected 2 schema versions, got %d", len(versions))
	}
	// Newest version first.
	if versions[0].VersionNumber != 2 || versions[0].PreviousVersionNumber == nil || *versions[0].PreviousVersionNumber != 1 {
		t.Fatalf("expected v2 with previousVersionNumber=1 first, got %+v", versions[0])
	}
	if versions[0].AddedLines != 1 || versions[0].RemovedLines != 0 {
		t.Fatalf("expected +1/-0 diff lines on v2, got +%d/-%d", versions[0].AddedLines, versions[0].RemovedLines)
	}
	if len(events) != 2 {
		t.Fatalf("expected 2 schema_change events, got %d", len(events))
	}
}

func TestLoadLifecycleUpstreamServices_RedactsOutOfScopeServicesAsStubs(t *testing.T) {
	svc := &DBDiagnosticsService{
		lifecycleRepo: &stubTableLifecycleRepo{
			teamNames: map[uint64]string{9: "Core Commerce"},
		},
		blastRadius: stubBlastRadiusAnalyzer{
			resp: &model.BlastRadiusResponse{
				RootResourceID: 102,
				ScopeTruncated: true,
				Nodes: []model.BlastRadiusNode{
					{ID: 102, ResourceType: model.ResourceTypeDatabaseInstance, Hop: 0},
					{ID: 205, ResourceType: model.ResourceTypeService, Name: "checkout-api", DisplayName: "Checkout API", EnvironmentSlug: "staging", OwnerID: 9, Hop: 1, Restricted: false},
					{ID: 309, ResourceType: model.ResourceTypeService, Hop: 2, Restricted: true},
					{ID: 400, ResourceType: model.ResourceTypeHost, Name: "db-host", Hop: 1, Restricted: false},
				},
			},
		},
	}

	services, truncated := svc.loadLifecycleUpstreamServices(context.Background(), 102)
	if !truncated {
		t.Fatal("expected upstreamServicesTruncated=true when ScopeTruncated=true")
	}
	if len(services) != 2 {
		t.Fatalf("expected 2 upstream services (1 visible + 1 restricted stub, excluding root & host), got %+v", services)
	}
	if services[0].ResourceID != 205 || services[0].Restricted || services[0].DisplayName == nil || *services[0].DisplayName != "Checkout API" || services[0].OwningTeamName == nil || *services[0].OwningTeamName != "Core Commerce" {
		t.Fatalf("unexpected visible upstream service: %+v", services[0])
	}
	if services[1].ResourceID != 309 || !services[1].Restricted || services[1].DisplayName != nil || services[1].ResourceType != nil || services[1].EnvironmentSlug != nil || services[1].OwningTeamName != nil {
		t.Fatalf("restricted upstream service must redact all non-ID metadata fields to nil: %+v", services[1])
	}
}
