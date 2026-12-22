package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV140Wave2IMCallbacksCIWebhooksAndCloudDiscoveryContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.20.1" {
		t.Fatalf("info.version = %v, want 1.20.1", doc.Info)
	}

	// 1. Public intake endpoints must explicitly declare security: [].
	for _, p := range []string{"/api/v1/im-callbacks/{callbackKey}", "/api/v1/ci-webhooks/{integrationKey}"} {
		pi := doc.Paths.Value(p)
		if pi == nil || pi.Post == nil {
			t.Fatalf("POST %s must be documented", p)
		}
		if pi.Post.Security == nil || len(*pi.Post.Security) != 0 {
			t.Fatalf("POST %s must have explicit public security: []", p)
		}
		for _, status := range []string{"200", "400", "401", "413", "415", "429"} {
			if pi.Post.Responses.Value(status) == nil {
				t.Fatalf("POST %s must document %s", p, status)
			}
		}
	}

	// 2. Non-secret projection schemas must NEVER expose raw secret or ciphertext fields.
	for _, name := range []string{"IMCallbackConfig", "CIIntegration"} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		for _, forbidden := range []string{"secret", "signingSecret", "verificationToken", "secretCiphertext", "signingSecretCiphertext"} {
			if s.Value.Properties[forbidden] != nil {
				t.Fatalf("schema %s must not expose secret field %q", name, forbidden)
			}
		}
	}

	// 3. DiscoveryRun.source & GET /ops/discovery-runs?source= must include "cloud".
	dr := doc.Components.Schemas["DiscoveryRun"].Value
	if !slices.Contains(dr.Properties["source"].Value.Enum, any("cloud")) {
		t.Fatalf("DiscoveryRun.source enum = %v, must include cloud", dr.Properties["source"].Value.Enum)
	}
	drParam := findOperationParamSchema(t, doc, "/ops/discovery-runs", "get", "source")
	if !slices.Contains(drParam.Enum, any("cloud")) {
		t.Fatalf("GET /ops/discovery-runs source param enum = %v, must include cloud", drParam.Enum)
	}
}
