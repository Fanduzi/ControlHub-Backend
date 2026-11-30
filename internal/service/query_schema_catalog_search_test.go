package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

type catalogPageRepo struct {
	query model.QueryTargetListQuery
}

func (r *catalogPageRepo) ListQueryTargets(_ context.Context, query model.QueryTargetListQuery) ([]model.QueryTarget, int, error) {
	r.query = query
	items := make([]model.QueryTarget, query.PageSize)
	for i := range items {
		items[i] = mysqlTarget("Staging")
		items[i].ResourceID = uint64(i + 1)
		// No connection lister means no PostgreSQL metadata can be dialed.
		items[i].ConnectionContext.Engine = "postgresql"
	}
	return items, catalogTargetLimit + 1, nil
}

func TestSchemaCatalogSearchCapsAndAudits(t *testing.T) {
	repo := &catalogPageRepo{}
	audit := &fakeExecRepo{}
	svc := &QuerySchemaService{audit: audit}
	result, err := svc.SearchCatalog(context.Background(), 44, NewQueryTargetService(repo), 12, "order_id")
	if err != nil {
		t.Fatal(err)
	}
	if repo.query.PageSize != catalogTargetLimit || !repo.query.NonProductionCatalog || repo.query.EnvironmentID != 12 {
		t.Fatalf("unbounded or incorrectly scoped enumeration: %+v", repo.query)
	}
	if !result.Truncated || result.TargetsChecked != catalogTargetLimit || len(result.Items) != 0 || len(result.Skipped) != catalogTargetLimit {
		t.Fatalf("response must describe incomplete coverage and skipped targets: %+v", result)
	}
	for i, skip := range result.Skipped {
		if skip.TargetID != uint64(i+1) || skip.Reason != "credential_unavailable" {
			t.Fatalf("unexpected skipped scope: %+v", skip)
		}
	}
	if len(audit.auditEvents) != catalogTargetLimit {
		t.Fatalf("audit count=%d want %d", len(audit.auditEvents), catalogTargetLimit)
	}
	if _, err := svc.SearchCatalog(context.Background(), 44, NewQueryTargetService(repo), 0, " \x00 "); !errors.Is(err, ErrSchemaValidationFailed) {
		t.Fatalf("invalid identifier fragment accepted: %v", err)
	}
}
