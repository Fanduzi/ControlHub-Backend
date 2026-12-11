package openapi_test

import (
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIAlertsIncidentsAndTeamWebhooksContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}

	// 1. Public alert intake route must declare empty security (no operator JWT).
	ingestItem := doc.Paths.Find("/api/v1/alert-webhooks/{integrationKey}")
	if ingestItem == nil || ingestItem.Post == nil {
		t.Fatal("missing POST /api/v1/alert-webhooks/{integrationKey}")
	}
	if ingestItem.Post.Security == nil || len(*ingestItem.Post.Security) != 0 {
		t.Fatalf("POST /api/v1/alert-webhooks/{integrationKey} must declare security: [], got %#v", ingestItem.Post.Security)
	}
	for _, code := range []string{"200", "400", "401", "413", "415", "429"} {
		if ingestItem.Post.Responses.Status(mustAtoiStatus(t, code)) == nil {
			t.Fatalf("POST /api/v1/alert-webhooks/{integrationKey} missing status %s", code)
		}
	}

	// 2. Operator & admin routes must exist and require bearerAuth only (never machineCredential).
	protectedPaths := []struct{ method, path string }{
		{"GET", "/admin/alert-integrations"},
		{"POST", "/admin/alert-integrations"},
		{"PATCH", "/admin/alert-integrations/{id}"},
		{"DELETE", "/admin/alert-integrations/{id}"},
		{"POST", "/admin/alert-integrations/{id}/rotate-secret"},
		{"GET", "/alert-silences"},
		{"POST", "/alert-silences"},
		{"DELETE", "/alert-silences/{id}"},
		{"POST", "/incidents"},
		{"POST", "/incidents/{id}/acknowledge"},
		{"POST", "/incidents/{id}/mitigate"},
		{"POST", "/incidents/{id}/resolve"},
		{"POST", "/incidents/{id}/reopen"},
		{"POST", "/incidents/{id}/notes"},
		{"PUT", "/incidents/{id}/postmortem"},
		{"POST", "/incidents/{id}/postmortem-draft/promote"},
		{"POST", "/incidents/{id}/link-investigation"},
	}
	for _, p := range protectedPaths {
		item := doc.Paths.Find(p.path)
		if item == nil {
			t.Fatalf("missing OpenAPI path %s", p.path)
		}
		op := item.GetOperation(p.method)
		if op == nil {
			t.Fatalf("missing OpenAPI operation %s %s", p.method, p.path)
		}
		if op.Security != nil {
			for _, req := range *op.Security {
				if _, hasMachine := req["machineCredential"]; hasMachine {
					t.Fatalf("%s %s must not accept machineCredential", p.method, p.path)
				}
			}
		}
	}
	for _, p := range []struct{ method, path string }{
		{"GET", "/incidents"},
		{"GET", "/incidents/{id}"},
	} {
		op := operationAt(t, doc, p.path, p.method)
		if op.Security == nil || !hasSecurity(*op.Security, "machineCredential") || op.Extensions["x-machine-scope"] != "ops:read" {
			t.Fatalf("%s %s must document personal ops:read machineCredential", p.method, p.path)
		}
	}

	// 3. AlertIntegration schema must NEVER expose secret material; only AlertIntegrationWithSecret has secret.
	intSchema := doc.Components.Schemas["AlertIntegration"]
	if intSchema == nil || intSchema.Value == nil {
		t.Fatal("missing AlertIntegration schema")
	}
	for _, forbidden := range []string{"secret", "secretHash", "secretSha256", "secretCiphertext"} {
		if _, ok := intSchema.Value.Properties[forbidden]; ok {
			t.Fatalf("AlertIntegration schema must not expose %q", forbidden)
		}
	}
	withSecret := doc.Components.Schemas["AlertIntegrationWithSecret"]
	if withSecret == nil || withSecret.Value == nil || withSecret.Value.Properties["secret"] == nil {
		t.Fatal("AlertIntegrationWithSecret must expose one-time secret field")
	}

	// 4. ADR-3 teamId on GovernanceWebhook and outboxEventId on GovernanceWebhookDelivery.
	whSchema := doc.Components.Schemas["GovernanceWebhook"]
	if whSchema == nil || whSchema.Value == nil || whSchema.Value.Properties["teamId"] == nil {
		t.Fatal("GovernanceWebhook must expose nullable teamId (ADR-3)")
	}
	dlvSchema := doc.Components.Schemas["GovernanceWebhookDelivery"]
	if dlvSchema == nil || dlvSchema.Value == nil || dlvSchema.Value.Properties["outboxEventId"] == nil {
		t.Fatal("GovernanceWebhookDelivery must expose optional outboxEventId")
	}

	// 5. Read-time AccessScope redaction stubs on IncidentResourceSummary and IncidentInvestigationSummary.
	for _, name := range []string{"IncidentResourceSummary", "IncidentInvestigationSummary"} {
		sc := doc.Components.Schemas[name]
		if sc == nil || sc.Value == nil || sc.Value.Properties["restricted"] == nil {
			t.Fatalf("%s must expose restricted boolean stub field", name)
		}
	}
}

func mustAtoiStatus(t *testing.T, code string) int {
	t.Helper()
	var n int
	for _, c := range code {
		n = n*10 + int(c-'0')
	}
	return n
}
