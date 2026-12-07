package serverboot

import (
	"testing"

	"github.com/fan/controlhub/internal/config"
)

func TestBuild_DefaultClosedProductionGates(t *testing.T) {
	deps, parts := Build(nil, config.Config{
		JWTSecret: "test-signing-secret-must-be-at-least-32-bytes",
	})

	if deps.ResourceService == nil || deps.AuthService == nil || deps.QueryExecutionService == nil || deps.QueryDisclosureService == nil || deps.QueryAccessRequestService == nil {
		t.Fatal("expected core production services to be wired")
	}
	if parts.QueryExecutionService == nil || parts.QueryTargetService == nil || parts.MachinePrincipals == nil {
		t.Fatal("expected Parts concrete services to be populated")
	}
	if deps.DeploymentService != nil {
		t.Fatal("expected DeploymentService nil when DeploymentInvestigation is false")
	}
	if deps.GitServiceCatalogService != nil {
		t.Fatal("expected GitServiceCatalogService nil when CatalogCollectorID is 0")
	}
	if deps.CHPreview != nil || deps.RedisWorksheet != nil || deps.MongoWorksheet != nil {
		t.Fatal("expected optional workbook engines nil when config paths are empty")
	}
}

func TestBuild_NonProductionOptionalGatesEnabled(t *testing.T) {
	deps, _ := Build(nil, config.Config{
		JWTSecret:               "test-signing-secret-must-be-at-least-32-bytes",
		PGHTTPEntries:           true,
		PGLockEvidence:          true,
		DeploymentInvestigation: true,
		PersonalQueryTokens:     true,
		CatalogCollectorID:      42,
	})

	if deps.DeploymentService == nil {
		t.Fatal("expected DeploymentService wired when DeploymentInvestigation is true")
	}
	if deps.GitServiceCatalogService == nil {
		t.Fatal("expected GitServiceCatalogService wired when CatalogCollectorID is set")
	}
}
