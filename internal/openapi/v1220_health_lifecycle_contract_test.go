package openapi_test

import (
	"fmt"
	"slices"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1220HealthProfileAndTableLifecycleContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.24.0" {
		t.Fatalf("info.version = %v, want 1.24.0", doc.Info)
	}

	// 1. Controlled error code count remains closed at exactly 215.
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// 2. Scoped read routes admit bearerAuth + personal ops:read machineCredential.
	for _, rt := range []struct {
		path     string
		statuses []string
	}{
		{"/databases/health-summary", []string{"200", "400", "401", "403", "429", "502"}},
		{"/databases/{id}/health-profile", []string{"200", "400", "401", "403", "404", "409", "429", "502"}},
		{"/databases/{id}/tables/lifecycle", []string{"200", "400", "401", "403", "404", "409", "429", "502"}},
	} {
		op := operationAt(t, doc, rt.path, "GET")
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("GET %s must document bearerAuth and machineCredential", rt.path)
		}
		if got := fmt.Sprint(op.Extensions["x-machine-scope"]); got != "ops:read" {
			t.Fatalf("GET %s x-machine-scope = %q, want ops:read", rt.path, got)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("GET %s missing response %s", rt.path, status)
			}
		}
	}

	// 3. Admin scoring policy CRUD remains strictly Operator Session only.
	for _, rt := range []struct {
		method   string
		path     string
		statuses []string
	}{
		{"GET", "/admin/db-health-scoring-policies", []string{"200", "401", "403"}},
		{"PUT", "/admin/db-health-scoring-policies/{scopeKey}", []string{"200", "400", "401", "403", "409"}},
		{"DELETE", "/admin/db-health-scoring-policies/{scopeKey}", []string{"204", "400", "401", "403", "404"}},
	} {
		op := operationAt(t, doc, rt.path, rt.method)
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") {
			t.Fatalf("%s %s must require bearerAuth", rt.method, rt.path)
		}
		if hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("%s %s must remain operator-session-only", rt.method, rt.path)
		}
		for _, status := range rt.statuses {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing response %s", rt.method, rt.path, status)
			}
		}
	}

	// 4. Verify closed enums match the shared contract byte-for-byte.
	wantEnums := map[string][]any{
		"DBHealthPolicyScopeKey": {
			"default", "tier:production", "tier:staging", "tier:development", "tier:test",
			"engine:mysql", "engine:tidb", "engine:postgresql",
		},
		"DBHealthGrade":            {"A", "B", "C", "D", "F", "unknown"},
		"DBHealthCapabilityStatus": {"available", "partial", "unavailable", "permission_denied", "unconfigured", "drift", "unsupported"},
		"DBHealthDimensionKey":     {"schema_design", "index_hygiene", "storage_bloat", "capacity_runway", "runtime_stability"},
		"DBHealthCheckStatusValue": {"available", "partial", "unavailable", "permission_denied", "unsupported"},
		"DBHealthFindingCode": {
			"missing_primary_key", "large_table", "table_bloat_fragmentation",
			"unused_index", "redundant_index", "auto_increment_saturation",
			"pg_xid_wraparound", "tidb_stale_stats", "tidb_mvcc_or_region_skew",
			"capacity_runway_risk", "replication_or_lock_instability",
		},
		"DBHealthFindingSeverity": {"critical", "warning", "info"},
		"DBHealthActionHintKind": {
			"draft_index_change", "draft_ddl_change", "open_pg_advisor",
			"inspect_workload", "inspect_lifecycle", "plan_archive_or_cleanup",
		},
		"DBHealthWorkloadTableTier": {"hot", "warm", "cold"},
		"DBTableLifecycleEventType": {"schema_change", "sql_change", "sql_rollout", "maintenance_execution", "disclosure_policy"},
		"DBTableSchemaDiffLineKind": {"context", "added", "removed"},
	}
	for name, want := range wantEnums {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if !slices.Equal(s.Value.Enum, want) {
			t.Fatalf("%s enum = %v, want %v", name, s.Value.Enum, want)
		}
	}

	// 5. Verify strict additionalProperties: false on all v1.22.0 schemas and digest extensions.
	for _, name := range []string{
		"DBHealthScoringWeights", "DBHealthScoringThresholds", "DBHealthScoringPolicy",
		"DBHealthScoringPolicyListResponse", "DBHealthScoringPolicyUpsertRequest",
		"DBFleetHealthSummaryResponse", "DBFleetHealthSummaryItem",
		"DBHealthProfileResponse", "DBHealthDimensionScore", "DBHealthCheckStatus",
		"DBHealthFinding", "DBHealthActionHint", "DBHealthCapacityForecast", "DBHealthWorkloadProfile",
		"DBTableLifecycleResponse", "DBTableStorageSummary", "DBTableSchemaVersion",
		"DBTableLifecycleEvent", "DBTableUpstreamService",
		"DBHealthDigestProfileSummary", "DBHealthDigestScoreDrop", "DBHealthDigestCapacityRisk",
	} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if s.Value.AdditionalProperties.Has == nil || *s.Value.AdditionalProperties.Has {
			t.Fatalf("%s must enforce additionalProperties: false", name)
		}
	}

	// 6. Verify DBHealthDigestSummary includes additive health profile sections.
	digest := doc.Components.Schemas["DBHealthDigestSummary"].Value
	for _, prop := range []string{"healthProfileSummary", "topScoreDrops", "topCapacityRisks"} {
		if digest.Properties[prop] == nil {
			t.Fatalf("DBHealthDigestSummary missing additive property %s", prop)
		}
	}
}
