package openapi_test

import (
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIContractV110Wave2GitOpsAndRollouts(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if err := doc.Validate(loader.Context); err != nil {
		t.Fatalf("openapi validation failed: %v", err)
	}

	// Preserve info.version 1.9.0 during Wave 2 (bumped to 1.10.0 in Wave 4).
	if doc.Info.Version != "1.9.0" {
		t.Fatalf("info.version = %q, want 1.9.0 until Wave 4", doc.Info.Version)
	}

	// Public GitOps webhook must declare security: [] (no operator JWT).
	wh := doc.Paths.Value("/api/v1/gitops-sql-webhooks/{integrationKey}")
	if wh == nil || wh.Post == nil {
		t.Fatal("OpenAPI missing POST /api/v1/gitops-sql-webhooks/{integrationKey}")
	}
	if wh.Post.Security == nil || len(*wh.Post.Security) != 0 {
		t.Fatalf("POST /api/v1/gitops-sql-webhooks/{integrationKey} must declare security: []")
	}

	requiredOps := []struct {
		method, path string
	}{
		{"POST", "/api/v1/gitops-sql-webhooks/{integrationKey}"},
		{"GET", "/admin/gitops-sql-integrations"},
		{"POST", "/admin/gitops-sql-integrations"},
		{"POST", "/admin/gitops-sql/rewrap"},
		{"PATCH", "/admin/gitops-sql-integrations/{id}"},
		{"DELETE", "/admin/gitops-sql-integrations/{id}"},
		{"POST", "/admin/gitops-sql-integrations/{id}/rotate-secret"},
		{"GET", "/gitops-sql-revisions"},
		{"GET", "/gitops-sql-revisions/{id}"},
		{"POST", "/gitops-sql-revisions/{id}/adopt"},
		{"POST", "/gitops-sql-revisions/{id}/reject"},
		{"GET", "/sql-rollout-pipelines"},
		{"POST", "/sql-rollout-pipelines"},
		{"GET", "/sql-rollout-pipelines/{id}"},
		{"PUT", "/sql-rollout-pipelines/{id}"},
		{"DELETE", "/sql-rollout-pipelines/{id}"},
		{"GET", "/sql-rollouts"},
		{"POST", "/sql-rollouts"},
		{"GET", "/sql-rollouts/{id}"},
		{"POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/compile"},
		{"POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/submit"},
		{"POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/approve"},
		{"POST", "/sql-rollouts/{id}/stages/{stageOrdinal}/execute"},
		{"POST", "/sql-rollouts/{id}/pause"},
		{"POST", "/sql-rollouts/{id}/resume"},
		{"POST", "/sql-rollouts/{id}/cancel"},
	}
	for _, op := range requiredOps {
		item := doc.Paths.Value(op.path)
		if item == nil || item.GetOperation(op.method) == nil {
			t.Fatalf("OpenAPI missing %s %s", op.method, op.path)
		}
	}

	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 206 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 206", len(errEnum))
	}
	for _, code := range []any{
		"gitops_integration_conflict",
		"gitops_integration_in_use",
		"gitops_integration_not_found",
		"gitops_revision_invalid_transition",
		"gitops_revision_not_found",
		"gitops_webhook_delivery_conflict",
		"gitops_webhook_rate_limited",
		"sql_rollout_invalid_state",
		"sql_rollout_pipeline_conflict",
		"sql_rollout_pipeline_in_use",
		"sql_rollout_pipeline_not_found",
		"sql_rollout_run_not_found",
		"sql_rollout_stage_digest_stale",
		"sql_rollout_stage_gate_blocked",
	} {
		if !slices.Contains(errEnum, code) {
			t.Fatalf("ErrorResponse.error enum missing Wave 2 code %v", code)
		}
	}
}
