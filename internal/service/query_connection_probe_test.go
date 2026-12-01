package service

import (
	"context"
	"errors"
	"testing"

	"github.com/fan/controlhub/internal/model"
)

func TestQueryConnectionProbeSkipsProductionAndFailsClosedWithoutAudit(t *testing.T) {
	target := mysqlTarget("Production")
	target.EnvironmentSlug = "prod"
	actor := AuthenticatedUser{ID: 7, Role: "admin"}
	store := newFakeCredentialStore()
	meta := enabledCred(model.QueryEnvPolicyAllEnvironments)
	store.metadata[credentialStoreKey{target.ResourceID, ""}] = meta
	resolver := &fakeResolver{dsn: testResolverDSN}
	svc := NewQueryCredentialService(fakeTargetRepo{targets: []model.QueryTarget{target}}, store, resolver)
	result, err := svc.TestConnection(context.Background(), actor, target.ResourceID, "")
	if err != nil || result.Status != "policy_blocked" || resolver.called {
		t.Fatalf("unexpected production probe outcome: %v, %v; resolver called %v", result, err, resolver.called)
	}
	if len(store.audits) != 1 || store.audits[0] != (credentialAuditCall{actor.ID, target.ResourceID, "query.credential.tested", "failed"}) {
		t.Fatalf("missing attributed audit: %+v", store.audits)
	}
	store.auditErr = errors.New("fixture audit error")
	result, err = svc.TestConnection(context.Background(), actor, target.ResourceID, "")
	if !errors.Is(err, ErrQueryBackendFailure) || result.Status != "" {
		t.Fatalf("outcome released despite audit failure: %+v, %v", result, err)
	}
}
