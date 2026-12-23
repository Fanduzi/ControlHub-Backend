package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1200OnboardingSummaryContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.20.2" {
		t.Fatalf("info.version = %v, want 1.20.2", doc.Info)
	}

	// Zero new controlled error codes (215 total).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// Route GET /admin/onboarding/summary exists and requires bearerAuth only (operator session).
	pathItem := doc.Paths.Value("/admin/onboarding/summary")
	if pathItem == nil || pathItem.Get == nil {
		t.Fatal("missing GET /admin/onboarding/summary path")
	}
	op := pathItem.Get
	if op.OperationID != "getOnboardingSummary" {
		t.Fatalf("operationId = %q, want getOnboardingSummary", op.OperationID)
	}
	if op.Security == nil || len(*op.Security) != 1 {
		t.Fatalf("security = %#v, want single bearerAuth requirement", op.Security)
	}
	if _, ok := (*op.Security)[0]["bearerAuth"]; !ok || len((*op.Security)[0]) != 1 {
		t.Fatalf("security[0] = %#v, want bearerAuth only", (*op.Security)[0])
	}

	resp200 := op.Responses.Value("200")
	if resp200 == nil || resp200.Value == nil {
		t.Fatal("missing 200 response on GET /admin/onboarding/summary")
	}
	if resp200.Value.Headers["Cache-Control"] == nil {
		t.Fatal("200 response must document Cache-Control header")
	}
	for _, code := range []string{"401", "403", "500"} {
		if op.Responses.Value(code) == nil {
			t.Fatalf("missing %s response on GET /admin/onboarding/summary", code)
		}
	}

	// Verify all onboarding summary schemas and required non-secret fields.
	for _, name := range []string{
		"OnboardingRuntimeFlags",
		"OnboardingAssetOriginCounts",
		"OnboardingAssetSummary",
		"OnboardingIntegrationSummary",
		"OnboardingSummaryResponse",
	} {
		ref := doc.Components.Schemas[name]
		if ref == nil || ref.Value == nil {
			t.Fatalf("missing component schema %s", name)
		}
	}

	flags := doc.Components.Schemas["OnboardingRuntimeFlags"].Value
	for _, field := range []string{
		"pgHttpEntries",
		"metricsEnabled",
		"deploymentInvestigation",
		"builtinScheduler",
		"personalQueryTokens",
		"catalogCollectorConfigured",
		"oidcConfigured",
	} {
		if flags.Properties[field] == nil || !slices.Contains(flags.Required, field) {
			t.Fatalf("OnboardingRuntimeFlags.%s must exist and be required", field)
		}
	}

	origins := doc.Components.Schemas["OnboardingAssetOriginCounts"].Value
	for _, field := range []string{"manual", "k8s", "cloud", "host", "git", "other"} {
		if origins.Properties[field] == nil || !slices.Contains(origins.Required, field) {
			t.Fatalf("OnboardingAssetOriginCounts.%s must exist and be required", field)
		}
	}

	assets := doc.Components.Schemas["OnboardingAssetSummary"].Value
	for _, field := range []string{
		"totalActiveResources",
		"byOrigin",
		"activeDatabaseInstances",
		"readySqlQueryTargets",
		"managedWorkbookEngines",
		"enabledDiagnosticTargets",
	} {
		if assets.Properties[field] == nil || !slices.Contains(assets.Required, field) {
			t.Fatalf("OnboardingAssetSummary.%s must exist and be required", field)
		}
	}

	integrations := doc.Components.Schemas["OnboardingIntegrationSummary"].Value
	for _, field := range []string{
		"activeAlertIntegrations",
		"activeImCallbacks",
		"activeWebhooks",
		"activeDdlRunners",
		"activeMachinePrincipals",
		"activeSchedules",
	} {
		if integrations.Properties[field] == nil || !slices.Contains(integrations.Required, field) {
			t.Fatalf("OnboardingIntegrationSummary.%s must exist and be required", field)
		}
	}

	summary := doc.Components.Schemas["OnboardingSummaryResponse"].Value
	for _, field := range []string{"serverVersion", "environmentMode", "runtimeFlags", "assets", "integrations"} {
		if summary.Properties[field] == nil || !slices.Contains(summary.Required, field) {
			t.Fatalf("OnboardingSummaryResponse.%s must exist and be required", field)
		}
	}
	envEnum := summary.Properties["environmentMode"].Value.Enum
	if !slices.Equal(envEnum, []any{"production", "nonproduction"}) {
		t.Fatalf("environmentMode enum = %#v, want [production nonproduction]", envEnum)
	}
}
