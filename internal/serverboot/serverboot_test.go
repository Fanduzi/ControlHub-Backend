package serverboot

import (
	"testing"

	"github.com/fan/controlhub/internal/config"
	"github.com/fan/controlhub/internal/pgsql"
)

func TestBuild_DefaultClosedProductionGates(t *testing.T) {
	deps, parts := Build(nil, config.Config{
		JWTSecret: "test-signing-secret-must-be-at-least-32-bytes",
	})
	defer parts.Close()

	if deps.ResourceService == nil || deps.AuthService == nil || deps.QueryExecutionService == nil || deps.QueryDisclosureService == nil || deps.QueryAccessRequestService == nil {
		t.Fatal("expected core production services to be wired")
	}
	if deps.PresenceService == nil || deps.AIProxyService == nil {
		t.Fatal("expected v1.13.0 PresenceService and AIProxyService to be wired")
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
	if deps.WorkbookEngineConfigService == nil {
		t.Fatal("expected WorkbookEngineConfigService wired for DB-managed workbook configs")
	}
	if deps.OnboardingSummaryService == nil {
		t.Fatal("expected OnboardingSummaryService wired for admin onboarding hub")
	}
	if deps.CHPreview == nil || deps.RedisWorksheet == nil || deps.MongoWorksheet == nil {
		t.Fatal("expected workbook engines wired with DB-managed store even when file paths are empty")
	}
	if deps.CHPreview.Diagnostics().Mode != "disabled" || deps.RedisWorksheet.Diagnostics().Mode != "disabled" || deps.MongoWorksheet.Diagnostics().Mode != "disabled" {
		t.Fatal("expected workbook engines to report disabled mode when neither file paths nor DB configs are present")
	}
	if pgsql.IsInitialized() {
		t.Fatal("default-closed Build must not eagerly compile the PostgreSQL WASM parser when PGHTTPEntries is false")
	}
}

func TestBuild_NonProductionOptionalGatesEnabled(t *testing.T) {
	deps, parts := Build(nil, config.Config{
		JWTSecret:               "test-signing-secret-must-be-at-least-32-bytes",
		PGHTTPEntries:           true,
		PGLockEvidence:          true,
		DeploymentInvestigation: true,
		PersonalQueryTokens:     true,
		CatalogCollectorID:      42,
	})
	defer parts.Close()

	if deps.DeploymentService == nil {
		t.Fatal("expected DeploymentService wired when DeploymentInvestigation is true")
	}
	if deps.GitServiceCatalogService == nil {
		t.Fatal("expected GitServiceCatalogService wired when CatalogCollectorID is set")
	}
	if !pgsql.IsInitialized() {
		t.Fatal("expected Build to prewarm PostgreSQL WASM parser when PGHTTPEntries is true")
	}
}
