package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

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

func TestSchemaCatalogSearchReusesCacheAndStillAudits(t *testing.T) {
	target := mysqlTarget("Staging")
	target.EnvironmentSlug = "staging"
	repo := fakeTargetRepo{targets: []model.QueryTarget{target}}
	credential := enabledCred(model.QueryEnvPolicyNonProdOnly)
	audit := &fakeExecRepo{credentials: map[uint64]model.QueryCredentialMetadata{target.ResourceID: credential}}
	clock := &fakeClock{t: time.Now()}
	cache := NewQuerySchemaCache(256, clock)
	term := strings.Repeat("订", 128)
	key := cacheKey("catalog-search", target.ResourceID, credential.CredentialRef, "", "", "", term, 1, catalogRowLimit+1, false)
	cache.Set(key, []model.SchemaCatalogMatch{{Database: "orders", Object: "handoff_orders", Kind: "table", Column: term}})
	resolver := &fakeResolver{dsn: testResolverDSN}
	svc := NewQuerySchemaService(NewTargetAccessResolver(repo, audit, resolver), nil, cache, audit, clock)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	// No live catalog has the synthetic cached match. Credentials are still
	// resolved and the caller owns the audit even when the database is skipped.
	result, err := svc.SearchCatalog(ctx, 44, NewQueryTargetService(repo), 0, term)
	if err != nil || len(result.Items) != 1 || result.Items[0].Column != term {
		t.Fatalf("expected cached result for a valid Unicode term: %+v, %v", result, err)
	}
	if len(audit.auditEvents) != 1 || audit.auditEvents[0].actor != 44 || audit.auditEvents[0].result != "success" {
		t.Fatalf("cache hit was not audited as the current actor: %+v", audit.auditEvents)
	}
	if _, err := svc.SearchCatalog(ctx, 44, NewQueryTargetService(repo), 0, term+"单"); !errors.Is(err, ErrSchemaValidationFailed) {
		t.Fatalf("overlong Unicode term accepted: %v", err)
	}
}
