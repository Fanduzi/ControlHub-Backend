// Package openapi_test verifies the embedded OpenAPI contract.
package openapi_test

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/model"
	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIYAMLIsValid(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	if err := doc.Validate(context.Background()); err != nil {
		t.Fatalf("openapi.yaml validation failed: %v", err)
	}
}

func TestOpenAPIResourceLabelFilterContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	schema := findOperationParamSchema(t, doc, "/resources", "get", "label")
	if schema.Items == nil || schema.Items.Value == nil {
		t.Fatal("GET /resources label must be an array")
	}
	item := schema.Items.Value
	if item.Pattern != `^[^:]+(?::.+)?$` {
		t.Fatalf("label pattern = %q, want key or key:value", item.Pattern)
	}
	if item.MaxLength == nil || *item.MaxLength != 128 {
		t.Fatalf("label maxLength = %v, want 128", item.MaxLength)
	}
}

func TestOpenAPIIngestionContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}
	for path, required := range map[string][]string{
		"/admin/ingestions/preview": {"format", "file"},
		"/admin/ingestions/confirm": {"format", "file", "fingerprint"},
	} {
		op := doc.Paths.Value(path).Post
		if op == nil || op.RequestBody == nil {
			t.Fatalf("POST %s must document a request body", path)
		}
		schema := op.RequestBody.Value.Content["multipart/form-data"].Schema.Value
		for _, field := range required {
			if schema.Properties[field] == nil || !slices.Contains(schema.Required, field) {
				t.Fatalf("POST %s must require multipart %s", path, field)
			}
		}
		for _, status := range []string{"400", "401", "403"} {
			if op.Responses.Value(status) == nil {
				t.Fatalf("POST %s must document %s", path, status)
			}
		}
	}
	confirm := doc.Paths.Value("/admin/ingestions/confirm").Post
	if confirm.Responses.Value("409") == nil {
		t.Fatal("POST /admin/ingestions/confirm must document stale/conflict 409")
	}
	previewDescription := strings.ToLower(doc.Paths.Value("/admin/ingestions/preview").Post.Description)
	if !strings.Contains(previewDescription, "empty") || !strings.Contains(previewDescription, "machine credential") || !strings.Contains(previewDescription, "fingerprint") {
		t.Fatal("collector preview must document the empty-scan fingerprint flow")
	}
	confirmSchema := confirm.RequestBody.Value.Content["multipart/form-data"].Schema.Value
	for _, field := range []string{"collectorScanId", "collectorScanResult"} {
		if confirmSchema.Properties[field] == nil {
			t.Fatalf("collector confirm must document multipart %s", field)
		}
	}
	if got := confirmSchema.Properties["collectorScanResult"].Value.Enum; !slices.Equal(got, []any{"complete", "incomplete", "failed"}) {
		t.Fatalf("collectorScanResult enum = %v", got)
	}
}

func TestOpenAPIResourceHealthObservationContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	path := doc.Paths.Value("/resources/{id}/health-observations")
	if path == nil || path.Post == nil {
		t.Fatal("POST /resources/{id}/health-observations must be documented")
	}
	resource := doc.Components.Schemas["Resource"].Value
	for _, field := range []string{"healthStatus", "healthFreshness", "healthObservedAt", "healthObserver", "manualHealthOverride"} {
		if resource.Properties[field] == nil {
			t.Fatalf("Resource.%s must be documented", field)
		}
		if !slices.Contains(resource.Required, field) {
			t.Fatalf("Resource.%s must be required", field)
		}
	}
	patch := doc.Components.Schemas["ResourcePatchRequest"].Value.Properties["healthStatus"]
	if patch == nil || patch.Value == nil || !patch.Value.Nullable {
		t.Fatal("ResourcePatchRequest.healthStatus must allow null to clear the manual override")
	}
}

func TestOpenAPIBulkResourceMutationContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	preview := doc.Paths.Value("/resources/bulk-mutations/preview")
	confirm := doc.Paths.Value("/resources/bulk-mutations/confirm")
	if preview == nil || preview.Post == nil || confirm == nil || confirm.Post == nil {
		t.Fatal("bulk preview and confirm POST operations must be documented")
	}
	if preview.Post.RequestBody == nil || preview.Post.RequestBody.Value == nil || preview.Post.RequestBody.Value.Content.Get("application/json").Schema.Ref != "#/components/schemas/BulkResourceMutationRequest" {
		t.Fatal("bulk preview must use BulkResourceMutationRequest")
	}
	if confirm.Post.RequestBody == nil || confirm.Post.RequestBody.Value == nil || confirm.Post.RequestBody.Value.Content.Get("application/json").Schema.Ref != "#/components/schemas/BulkResourceMutationConfirmRequest" {
		t.Fatal("bulk confirm must use BulkResourceMutationConfirmRequest")
	}
	for name, operation := range map[string]*openapi3.Operation{"preview": preview.Post, "confirm": confirm.Post} {
		for _, status := range []string{"200", "400", "401", "403"} {
			if operation.Responses.Value(status) == nil {
				t.Fatalf("bulk %s must document response %s", name, status)
			}
		}
		if operation.Responses.Value("200").Value.Content.Get("application/json").Schema.Ref != "#/components/schemas/BulkResourcePreview" {
			t.Fatalf("bulk %s must return BulkResourcePreview", name)
		}
	}
	if confirm.Post.Responses.Value("409") == nil {
		t.Fatal("bulk confirm must document reviewed-state conflicts as 409")
	}

	request := doc.Components.Schemas["BulkResourceMutationRequest"].Value
	if request == nil || !slices.Contains(request.Required, "targets") {
		t.Fatal("bulk request must require targets")
	}
	targets := request.Properties["targets"].Value
	if targets == nil || targets.Items == nil || targets.Items.Value == nil || targets.Items.Ref != "#/components/schemas/BulkResourceMutationTarget" {
		t.Fatal("bulk request targets must use BulkResourceMutationTarget items")
	}
	labels := request.Properties["labels"].Value
	if labels == nil || request.Properties["labels"].Ref != "#/components/schemas/LabelOperations" {
		t.Fatal("bulk request labels must use the explicit label operations schema")
	}
	for _, operation := range []string{"add", "update", "remove"} {
		if labels.Properties[operation] == nil {
			t.Fatalf("bulk labels missing %s operation", operation)
		}
	}

	confirmRequest := doc.Components.Schemas["BulkResourceMutationConfirmRequest"].Value
	if confirmRequest == nil || !slices.Contains(confirmRequest.Required, "request") || !slices.Contains(confirmRequest.Required, "reviewedFingerprint") {
		t.Fatal("bulk confirm must require request and reviewedFingerprint")
	}
	if doc.Components.Schemas["BulkResourcePreview"].Value.Properties["items"] == nil || doc.Components.Schemas["BulkResourcePreviewItem"].Value.Properties["fieldDiffs"] == nil || doc.Components.Schemas["BulkResourcePreviewItem"].Value.Properties["labelDiffs"] == nil {
		t.Fatal("bulk preview must expose per-resource items and field/label diffs")
	}

	errorSchema := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value
	if errorSchema == nil || !slices.Contains(errorSchema.Enum, "bulk_resource_mutation_conflict") {
		t.Fatal("ErrorResponse.error must include bulk_resource_mutation_conflict")
	}
}

func TestOpenAPIResourceCompletenessContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	resource := doc.Components.Schemas["Resource"].Value
	completeness := resource.Properties["completeness"]
	if completeness == nil || completeness.Value == nil || len(completeness.Value.AllOf) != 1 || completeness.Value.AllOf[0].Ref != "#/components/schemas/Completeness" {
		t.Fatalf("Resource.completeness ref = %#v, want #/components/schemas/Completeness", completeness)
	}
	if !completeness.Value.ReadOnly {
		t.Fatal("Resource.completeness must be read-only")
	}
	schema := doc.Components.Schemas["Completeness"].Value
	if !schema.ReadOnly {
		t.Fatal("Completeness must be read-only")
	}
	for _, field := range []string{"score", "status", "missingRequirements"} {
		if schema.Properties[field] == nil || !slices.Contains(schema.Required, field) {
			t.Fatalf("Completeness.%s must be documented and required", field)
		}
	}
}

func TestOpenAPICollectorPresenceContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	resource := doc.Components.Schemas["Resource"].Value
	presence := resource.Properties["collectorPresence"]
	if presence == nil || presence.Value == nil || !presence.Value.ReadOnly || presence.Value.Items == nil || presence.Value.Items.Ref != "#/components/schemas/CollectorPresence" {
		t.Fatalf("Resource.collectorPresence = %#v, want read-only CollectorPresence array", presence)
	}
	schema := doc.Components.Schemas["CollectorPresence"].Value
	if schema == nil || !schema.ReadOnly {
		t.Fatal("CollectorPresence must be read-only")
	}
	for _, field := range []string{"status", "source", "machinePrincipalId", "machinePrincipalName", "missingSince"} {
		if schema.Properties[field] == nil || !slices.Contains(schema.Required, field) {
			t.Fatalf("CollectorPresence.%s must be documented and required", field)
		}
	}
	if status := schema.Properties["status"].Value; status == nil || !slices.Equal(status.Enum, []any{"present", "missing"}) {
		t.Fatalf("CollectorPresence.status enum = %v, want present/missing", status.Enum)
	}
	if missingSince := schema.Properties["missingSince"].Value; missingSince == nil || !missingSince.Nullable {
		t.Fatal("CollectorPresence.missingSince must be nullable")
	}
	truncated := resource.Properties["collectorPresenceTruncated"]
	if truncated == nil || truncated.Value == nil || truncated.Value.Type == nil || !truncated.Value.Type.Is("boolean") || !truncated.Value.ReadOnly || !slices.Contains(resource.Required, "collectorPresenceTruncated") {
		t.Fatalf("Resource.collectorPresenceTruncated = %#v, want required read-only boolean", truncated)
	}
	errorCodes := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if !slices.Contains(errorCodes, any("collector_state_limit")) {
		t.Fatal("ErrorResponse.error must include collector_state_limit")
	}
}

// TestOpenAPIQueryEvidenceMetricsExactOneField proves the Issue #34 metrics
// operation documents an exact one-field response: the schema declares
// additionalProperties: false so the published contract cannot gain identity,
// target, statement, value, credential, DSN, request, or raw error fields.
func TestOpenAPIQueryEvidenceMetricsExactOneField(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	operation := doc.Paths.Value("/ops/query-evidence-metrics").Get
	if operation == nil {
		t.Fatal(`path /ops/query-evidence-metrics GET not found in openapi.yaml`)
	}
	resp := operation.Responses.Value("200")
	if resp == nil || resp.Value == nil {
		t.Fatal(`/ops/query-evidence-metrics must document a 200 response`)
	}
	schema := resp.Value.Content["application/json"].Schema.Value
	if schema == nil {
		t.Fatal("200 response must declare an application/json schema")
	}
	props := schema.Properties
	if len(props) != 1 {
		t.Fatalf("response schema properties = %d, want exactly 1; got %v", len(props), keys(props))
	}
	if _, ok := props["queryEvidencePersistenceFailures"]; !ok {
		t.Fatalf("response schema must contain exactly queryEvidencePersistenceFailures, got %v", keys(props))
	}
	if schema.AdditionalProperties.Has == nil || *schema.AdditionalProperties.Has {
		t.Fatal("response schema must declare additionalProperties: false to enforce the exact one-field contract")
	}
}

func TestOpenAPINumericIDsUseInt64(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	assertPathParamInt64(t, doc, "/resources/{id}", "get", "id")
	assertPathParamInt64(t, doc, "/resources/{id}", "patch", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/archive", "post", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/unarchive", "post", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/profile", "get", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/effective-values", "get", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/overrides/{field}", "put", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/overrides/{field}", "delete", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/relations", "get", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/relations", "post", "id")
	assertPathParamInt64(t, doc, "/resource-relations/{id}", "delete", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/audit-events", "get", "id")
	assertPathParamInt64(t, doc, "/resources/{id}/topology", "get", "id")
	assertPathParamInt64(t, doc, "/environments/{id}/topology", "get", "id")
	assertQueryParamInt64(t, doc, "/environments/{id}/topology", "get", "rootResourceId")
	assertQueryParamArrayItemsInt64(t, doc, "/resources", "get", "environmentId")
	assertQueryParamInt64(t, doc, "/audit-events", "get", "targetResourceId")

	assertSchemaPropertyInt64(t, doc, "Resource", "id")
	assertSchemaPropertyInt64(t, doc, "Resource", "environmentId")
	assertSchemaPropertyInt64(t, doc, "Resource", "ownerId")
	assertSchemaPropertyInt64(t, doc, "ResourceRelation", "id")
	assertSchemaPropertyInt64(t, doc, "ResourceRelation", "fromResourceId")
	assertSchemaPropertyInt64(t, doc, "ResourceRelation", "toResourceId")
	assertSchemaPropertyInt64(t, doc, "AuditEvent", "id")
	assertSchemaPropertyInt64(t, doc, "AuditEvent", "actorUserId")
	assertSchemaPropertyInt64(t, doc, "AuditEvent", "targetResourceId")
	assertSchemaPropertyInt64(t, doc, "Environment", "id")
	assertSchemaPropertyInt64(t, doc, "Owner", "id")
	assertSchemaPropertyInt64(t, doc, "Role", "id")
	assertSchemaPropertyInt64(t, doc, "ResourceProfileResponse", "resourceId")
	assertSchemaPropertyInt64(t, doc, "ResourceCreateInput", "environmentId")
	assertSchemaPropertyInt64(t, doc, "ResourceCreateInput", "ownerId")
	assertSchemaPropertyInt64(t, doc, "ResourcePatchRequest", "environmentId")
	assertSchemaPropertyInt64(t, doc, "ResourcePatchRequest", "ownerId")
	assertSchemaPropertyInt64(t, doc, "ManualOverrideRequest", "expectedVersion")
	assertSchemaPropertyInt64(t, doc, "ClearManualOverrideRequest", "expectedVersion")
	assertSchemaPropertyInt64(t, doc, "OverrideVersionResponse", "version")
	assertSchemaPropertyInt64(t, doc, "RelationCreateInput", "toResourceId")
	assertSchemaPropertyInt64(t, doc, "TopologyResponse", "rootResourceId")
	if !slices.Contains(doc.Components.Schemas["TopologyResponse"].Value.Required, "truncated") {
		t.Fatal("TopologyResponse.truncated must be required")
	}
	assertSchemaPropertyInt64(t, doc, "TopologyNode", "id")
	assertSchemaPropertyInt64(t, doc, "TopologyNode", "environmentId")
	assertSchemaPropertyInt64(t, doc, "TopologyNode", "ownerId")
	assertSchemaPropertyInt64(t, doc, "TopologyNode", "replicationParentId")
	assertSchemaPropertyInt64(t, doc, "TopologyEdge", "id")
	assertSchemaPropertyInt64(t, doc, "TopologyEdge", "fromResourceId")
	assertSchemaPropertyInt64(t, doc, "TopologyEdge", "toResourceId")
	assertSchemaArrayItemsInt64(t, doc, "TopologyGroup", "nodeIds")
}

func TestOpenAPITopologyPrimaryOmitsReplicationParentID(t *testing.T) {
	if strings.Contains(string(openapi.YAML), "replicationParentId: 0") {
		t.Fatal("expected topology example to omit replicationParentId for primary nodes")
	}
	if strings.Contains(string(openapi.YAML), "Zero for the primary (root of the chain).") {
		t.Fatal("expected topology schema description to describe omission, not zero sentinel")
	}
}

func TestOpenAPIStringIdentifiersRemainStrings(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	assertSchemaPropertyString(t, doc, "Resource", "externalId")
	assertSchemaPropertyString(t, doc, "TopologyNode", "groupKey")
	assertSchemaPropertyInt64(t, doc, "TopologyGroup", "id")
}

func TestOpenAPIQueryTargetsListDocumentsPaginationContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	assertQueryParamString(t, doc, "/query-targets", "get", "q")
	assertQueryParamInt64(t, doc, "/query-targets", "get", "targetId")
	assertQueryParamIntegerBounds(t, doc, "/query-targets", "get", "page", 1, 1, 1000000000)
	assertQueryParamIntegerBounds(t, doc, "/query-targets", "get", "pageSize", 50, 1, 100)
	assertSchemaPropertyRef(t, doc, "QueryTargetListResponse", "pageInfo", "#/components/schemas/PageInfo")
}

// TestOpenAPIExecutionsPageSizeContract proves the documented pageSize contract
// for GET /query-targets/{id}/executions: minimum 1, maximum 500, default 20.
// WHY: the prior spec omitted `maximum: 500`, so out-of-range pageSize values
// were not contractually rejected and the handler silently clamped them.
func TestOpenAPIExecutionsPageSizeContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	assertQueryParamIntegerBounds(t, doc, "/query-targets/{id}/executions", "get", "pageSize", 20, 1, 500)
}

// TestOpenAPIExecutionsCursorExampleIsVersion2 decodes the documented `cursor`
// response example nextCursor value and asserts it is a structurally valid
// version-2 CursorPayload (v=2, RFC3339 t, mixed-ordering kind+ref, 64-hex q).
// WHY: the prior example `eyJpZCI6MTAwMn0=` decoded to `{"id":1002}` — a legacy
// non-versioned payload that does not match the versioned CursorPayload the
// server actually emits. Consumers decoding by the spec sample would hit a
// version mismatch.
func TestOpenAPIExecutionsCursorExampleIsVersion2(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	pathItem := doc.Paths.Value("/query-targets/{id}/executions")
	if pathItem == nil || pathItem.Get == nil {
		t.Fatal("executions endpoint not found")
	}
	resp := pathItem.Get.Responses.Value("200")
	if resp == nil {
		t.Fatal("200 response not found")
	}
	appJSON := resp.Value.Content.Get("application/json")
	if appJSON == nil {
		t.Fatal("application/json content not found")
	}
	cursorExampleRef := appJSON.Examples["cursor"]
	if cursorExampleRef == nil || cursorExampleRef.Value == nil {
		t.Fatal("cursor example not found")
	}
	// The example value is a map[string]interface{} with a nextCursor field.
	exampleMap, ok := cursorExampleRef.Value.Value.(map[string]interface{})
	if !ok {
		t.Fatalf("cursor example value type = %T, want map", cursorExampleRef.Value.Value)
	}
	nextCursor, ok := exampleMap["nextCursor"].(string)
	if !ok {
		t.Fatalf("cursor example nextCursor type = %T, want string", exampleMap["nextCursor"])
	}

	// Decode the cursor using the model.DecodeCursor contract.
	payload, err := model.DecodeCursor(nextCursor)
	if err != nil {
		t.Fatalf("documented cursor example must decode as version-2 CursorPayload; got error: %v; cursor=%q", err, nextCursor)
	}
	if payload.Version != 2 {
		t.Fatalf("cursor example version = %d, want 2", payload.Version)
	}
	if payload.Kind != "e" {
		t.Fatalf("cursor example kind = %q, want %q", payload.Kind, "e")
	}
	if payload.CreatedAt.IsZero() {
		t.Fatal("cursor example missing createdAt")
	}
	// WHY: RFC3339 parseability is the wire-format contract. The example must
	// round-trip through time.Parse(time.RFC3339, ...).
	if _, perr := time.Parse(time.RFC3339, payload.CreatedAt.Format(time.RFC3339)); perr != nil {
		t.Fatalf("cursor example createdAt is not RFC3339: %v", perr)
	}
	if _, perr := strconv.ParseUint(payload.Ref, 10, 64); perr != nil {
		t.Fatalf("cursor example ref %q is not a canonical positive uint64 string: %v", payload.Ref, perr)
	}
	// WHY: q must be a 64-char lowercase hex SHA256 digest.
	if len(payload.QueryHash) != 64 {
		t.Fatalf("cursor example q length = %d, want 64", len(payload.QueryHash))
	}
	for _, r := range payload.QueryHash {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			t.Fatalf("cursor example q %q must be lowercase hex [0-9a-f]", payload.QueryHash)
		}
	}
}

// TestOpenAPIExecutions400DocumentsValidationExamples proves the 400 response
// block documents all execution-history validation examples with the exact
// handler error strings. WHY: this keeps the spec and handler in lockstep — a
// future change to any validation message must update the spec and vice versa.
func TestOpenAPIExecutions400DocumentsValidationExamples(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	pathItem := doc.Paths.Value("/query-targets/{id}/executions")
	if pathItem == nil || pathItem.Get == nil {
		t.Fatal("executions endpoint not found")
	}
	resp := pathItem.Get.Responses.Value("400")
	if resp == nil {
		t.Fatal("400 response not found")
	}
	appJSON := resp.Value.Content.Get("application/json")
	if appJSON == nil {
		t.Fatal("application/json content not found")
	}

	type exampleAssertion struct {
		name    string
		message string
	}
	assertions := []exampleAssertion{
		{"invalidStatus", "invalid status: INVALID"},
		{"invalidTimestamp", `invalid timestamp "not-a-date": must be RFC3339 with timezone`},
		{"invalidPage", "page parameter must be a positive integer"},
		{"invalidPageSize", "pageSize parameter must be an integer in 1..500"},
	}
	for _, a := range assertions {
		exRef := appJSON.Examples[a.name]
		if exRef == nil || exRef.Value == nil {
			t.Fatalf("400 response missing example %q", a.name)
		}
		exMap, ok := exRef.Value.Value.(map[string]interface{})
		if !ok {
			t.Fatalf("example %q value type = %T, want map", a.name, exRef.Value.Value)
		}
		msg, ok := exMap["message"].(string)
		if !ok {
			t.Fatalf("example %q message type = %T, want string", a.name, exMap["message"])
		}
		if msg != a.message {
			t.Fatalf("example %q message = %q, want %q", a.name, msg, a.message)
		}
	}
}

// TestOpenAPIAuditEventActorUserIdNullable proves the AuditEvent schema allows
// null for actorUserId. Unauthenticated auth audit events (failed login,
// rejected Bearer) persist with no actor; the schema must not require it.
func TestOpenAPIAuditEventActorUserIdNullable(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	schemaRef := doc.Components.Schemas["AuditEvent"]
	if schemaRef == nil || schemaRef.Value == nil {
		t.Fatal("AuditEvent schema not found")
	}
	schema := schemaRef.Value

	// actorUserId must NOT be in the required list.
	for _, field := range schema.Required {
		if field == "actorUserId" {
			t.Fatalf("actorUserId must not be required in AuditEvent schema; required = %v", schema.Required)
		}
	}

	// The property must be nullable (OpenAPI 3.1).
	prop := schema.Properties["actorUserId"]
	if prop == nil || prop.Value == nil {
		t.Fatal("actorUserId property not found in AuditEvent schema")
	}
	if !prop.Value.Nullable {
		t.Fatal("actorUserId must be nullable in AuditEvent schema")
	}

	if !slices.Contains(schema.Required, "actor") {
		t.Fatalf("actor must be required in AuditEvent schema; required = %v", schema.Required)
	}
	actor := schema.Properties["actor"]
	if actor == nil || actor.Value == nil {
		t.Fatal("actor property not found in AuditEvent schema")
	}
	if !actor.Value.Nullable {
		t.Fatal("actor must be nullable for unauthenticated audit events")
	}
}

// TestOpenAPILoginResponseHasUserId proves the LoginResponse schema includes
// the userId field (always returned by the handler) as required.
func TestOpenAPILoginResponseHasUserId(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	schemaRef := doc.Components.Schemas["LoginResponse"]
	if schemaRef == nil || schemaRef.Value == nil {
		t.Fatal("LoginResponse schema not found")
	}
	schema := schemaRef.Value

	// userId must be present as a property.
	if _, ok := schema.Properties["userId"]; !ok {
		t.Fatalf("LoginResponse schema missing userId property; properties = %v", keys(schema.Properties))
	}

	// userId must be in the required list (always returned).
	found := false
	for _, field := range schema.Required {
		if field == "userId" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("userId must be required in LoginResponse schema; required = %v", schema.Required)
	}
}

func keys(m map[string]*openapi3.SchemaRef) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestOpenAPIErrorResponseErrorIsClosedControlledErrorCodeEnum proves
// ErrorResponse.error is a closed enum of every inventoried Controlled Error
// Code (writeJSONError literals plus Console BFF snake_case codes). Adding a
// code is an OpenAPI contract change. query_result_disclosure_blocked must be
// present so execute-path disclosure is not published as an unconstrained string.
func TestOpenAPIErrorResponseErrorIsClosedControlledErrorCodeEnum(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("failed to parse openapi.yaml: %v", err)
	}

	property := findSchemaProperty(t, doc, "ErrorResponse", "error")
	if property.Type == nil || !property.Type.Is("string") {
		t.Fatalf("expected ErrorResponse.error type string, got %#v", property.Type)
	}
	if len(property.Enum) == 0 {
		t.Fatal("ErrorResponse.error must be a closed enum of Controlled Error Codes")
	}

	got := make([]string, 0, len(property.Enum))
	seen := make(map[string]struct{}, len(property.Enum))
	for i, raw := range property.Enum {
		code, ok := raw.(string)
		if !ok || code == "" {
			t.Fatalf("ErrorResponse.error enum[%d] = %#v, want non-empty string", i, raw)
		}
		if _, dup := seen[code]; dup {
			t.Fatalf("ErrorResponse.error enum contains duplicate %q", code)
		}
		seen[code] = struct{}{}
		got = append(got, code)
	}
	slices.Sort(got)

	want := []string{
		"actor_mfa_enrollment_required",
		"ai_proxy_auth_failed",
		"ai_proxy_ssrf_blocked",
		"ai_proxy_upstream_error",
		"alert_ingest_rate_limited",
		"alert_integration_key_conflict",
		"alert_integration_not_found",
		"alert_silence_not_found",
		"bulk_resource_mutation_conflict",
		"callback_replayed",
		"change_approval_expired",
		"change_freeze_active",
		"change_invalid_transition",
		"change_managed_sql_use_execution_api",
		"change_not_found",
		"change_scope_mismatch",
		"change_spec_changed",
		"change_sql_critical_ack_required",
		"change_sql_precheck_required",
		"ci_correlation_failed",
		"ci_integration_in_use",
		"ci_integration_not_found",
		"ci_webhook_rate_limited",
		"client_execution_id_conflict",
		"collector_state_limit",
		"compliance_export_too_large",
		"conflict",
		"data_export_conflict",
		"data_export_not_found",
		"data_export_self_approval_forbidden",
		"data_export_step_up_required",
		"data_export_too_large",
		"db_ddl_runner_conflict",
		"db_ddl_runner_in_use",
		"db_ddl_runner_not_found",
		"db_diag_credential_conflict",
		"db_diag_credential_in_use",
		"db_diag_credential_not_found",
		"db_diag_credential_overprivileged",
		"db_diag_target_conflict",
		"db_diag_target_drift",
		"db_diag_target_not_found",
		"db_diag_target_unsupported",
		"db_diag_unreachable",
		"db_exec_credential_conflict",
		"db_exec_credential_in_use",
		"db_exec_credential_not_found",
		"db_exec_credential_unreachable",
		"db_remediation_action_disabled",
		"db_remediation_handle_invalid",
		"db_remediation_not_found",
		"db_remediation_step_up_required",
		"db_session_changed",
		"ddl_runner_digest_mismatch",
		"disclosure_discovery_stale",
		"disclosure_policy_conflict",
		"disclosure_policy_not_found",
		"dsn_binding_mismatch",
		"environment_not_found",
		"escalation_policy_conflict",
		"escalation_policy_in_use",
		"escalation_policy_not_found",
		"execution_already_exists",
		"forbidden",
		"forbidden_header",
		"gitops_integration_conflict",
		"gitops_integration_in_use",
		"gitops_integration_not_found",
		"gitops_revision_invalid_transition",
		"gitops_revision_not_found",
		"gitops_webhook_delivery_conflict",
		"gitops_webhook_rate_limited",
		"governance_window_already_cancelled",
		"governance_window_not_found",
		"im_actor_forbidden",
		"im_callback_not_found",
		"im_callback_production_forbidden",
		"im_callback_rate_limited",
		"im_identity_conflict",
		"im_identity_not_bound",
		"im_identity_not_found",
		"incident_invalid_transition",
		"incident_not_found",
		"ingestion_conflict",
		"ingestion_preview_stale",
		"internal_error",
		"invalid_credentials",
		"invalid_mfa_code",
		"invalid_payload",
		"invalid_request",
		"kms_unavailable",
		"last_admin_protected",
		"login_rate_limited",
		"machine_credential_expired",
		"machine_credential_invalid",
		"machine_credential_revoked",
		"machine_scope_denied",
		"malformed_json",
		"mfa_enrollment_required",
		"mfa_required",
		"mfa_required_by_policy",
		"not_found",
		"oncall_override_conflict",
		"oncall_override_not_found",
		"oncall_schedule_conflict",
		"oncall_schedule_in_use",
		"oncall_schedule_not_found",
		"owner_not_found",
		"page_out_of_range",
		"payload_too_large",
		"pg_version_unsupported",
		"postmortem_draft_already_promoted",
		"postmortem_draft_not_found",
		"probe_config_not_found",
		"profile_not_supported",
		"query_backend_error",
		"query_binding_mismatch",
		"query_connection_disabled",
		"query_connection_not_found",
		"query_credential_secret_not_found",
		"query_dependency_not_approved",
		"query_execution_not_found",
		"query_explain_not_supported",
		"query_index_required",
		"query_not_allowed",
		"query_object_definition_unsupported",
		"query_object_not_found",
		"query_rate_limited",
		"query_reference_not_witnessable",
		"query_result_disclosure_blocked",
		"query_schema_not_usable",
		"query_target_not_found",
		"query_timeout",
		"query_workspace_conflict",
		"relation_conflict",
		"relation_not_found",
		"relationship_map_not_supported",
		"resource_alias_conflict",
		"resource_archived",
		"resource_conflict",
		"resource_external_identifier_conflict",
		"resource_name_conflict",
		"resource_not_found",
		"result_contract_upgrade_required",
		"runbook_approval_expired",
		"runbook_execution_invalid_state",
		"runbook_execution_not_found",
		"runbook_not_found",
		"runbook_not_published",
		"runbook_slug_conflict",
		"runbook_target_conflict",
		"runbook_target_disabled",
		"runbook_target_in_use",
		"runbook_target_not_found",
		"saved_statement_not_found",
		"scheduled_job_already_running",
		"scheduled_job_conflict",
		"scheduled_job_not_found",
		"schema_backend_error",
		"schema_definition_not_supported",
		"schema_diff_engine_mismatch",
		"schema_diff_stale",
		"schema_diff_statement_not_eligible",
		"schema_diff_truncated",
		"schema_not_allowed",
		"schema_not_found",
		"schema_object_not_found",
		"schema_target_not_found",
		"schema_timeout",
		"schema_validation_failed",
		"self_action_forbidden",
		"self_approval_forbidden",
		"service_unavailable",
		"slo_conflict",
		"slo_not_found",
		"sql_exec_commit_ambiguous",
		"sql_exec_ddl_algorithm_unsupported",
		"sql_exec_invalid_state",
		"sql_exec_lag_timeout",
		"sql_exec_not_found",
		"sql_exec_plan_mismatch",
		"sql_exec_plan_not_found",
		"sql_exec_plan_rejected",
		"sql_exec_rollback_unavailable",
		"sql_exec_step_up_required",
		"sql_exec_target_busy",
		"sql_precheck_not_found",
		"sql_precheck_target_unsupported",
		"sql_rollout_invalid_state",
		"sql_rollout_pipeline_conflict",
		"sql_rollout_pipeline_in_use",
		"sql_rollout_pipeline_not_found",
		"sql_rollout_run_not_found",
		"sql_rollout_stage_digest_stale",
		"sql_rollout_stage_gate_blocked",
		"status_component_conflict",
		"status_component_not_found",
		"status_update_not_found",
		"target_version_changed",
		"team_archived",
		"team_member_not_found",
		"team_not_found",
		"team_owner_conflict",
		"team_slug_conflict",
		"team_snippet_conflict",
		"team_snippet_not_found",
		"unauthorized",
		"unsupported_limit_offset_form",
		"unsupported_media_type",
		"user_email_conflict",
		"validation_failed",
		"webhook_delivery_not_found",
		"webhook_format_changed",
		"webhook_not_found",
		"webhook_url_forbidden",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ErrorResponse.error enum = %v\nwant closed Controlled Error Code set %v", got, want)
	}
}

func TestOpenAPIQueryCredentialSecretContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}

	// Secret summary schema must NEVER expose DSN, password, or ciphertext.
	summary := doc.Components.Schemas["QueryCredentialSecretSummary"]
	if summary == nil || summary.Value == nil {
		t.Fatal("QueryCredentialSecretSummary schema missing")
	}
	for _, forbidden := range []string{"dsn", "password", "ciphertext", "dsnCiphertext", "secret"} {
		if summary.Value.Properties[forbidden] != nil {
			t.Fatalf("QueryCredentialSecretSummary must not expose %q", forbidden)
		}
	}
	for _, req := range []string{"credentialRef", "keyId", "updatedByUserId", "rotatedAt", "createdAt", "updatedAt", "hasEnvFallback"} {
		if summary.Value.Properties[req] == nil || !slices.Contains(summary.Value.Required, req) {
			t.Fatalf("QueryCredentialSecretSummary.%s must be required", req)
		}
	}

	// Upsert input dsn must be writeOnly.
	upsert := doc.Components.Schemas["QueryCredentialSecretUpsertInput"]
	if upsert == nil || upsert.Value == nil || upsert.Value.Properties["dsn"] == nil || upsert.Value.Properties["dsn"].Value == nil {
		t.Fatal("QueryCredentialSecretUpsertInput.dsn schema missing")
	}
	if !upsert.Value.Properties["dsn"].Value.WriteOnly {
		t.Fatal("QueryCredentialSecretUpsertInput.dsn must be writeOnly")
	}

	// QueryCredentialStatusResponse must expose optional secretSource enum.
	statusSchema := doc.Components.Schemas["QueryCredentialStatusResponse"]
	if statusSchema == nil || statusSchema.Value == nil {
		t.Fatal("QueryCredentialStatusResponse schema missing")
	}
	srcProp := statusSchema.Value.Properties["secretSource"]
	if srcProp == nil || srcProp.Value == nil {
		t.Fatal("QueryCredentialStatusResponse.secretSource missing")
	}
	if slices.Contains(statusSchema.Value.Required, "secretSource") {
		t.Fatal("QueryCredentialStatusResponse.secretSource must remain optional")
	}
	for _, wantSrc := range []string{"managed", "env", "unconfigured"} {
		if !slices.Contains(srcProp.Value.Enum, any(wantSrc)) {
			t.Fatalf("QueryCredentialStatusResponse.secretSource enum missing %q", wantSrc)
		}
	}

	// Admin secret routes must remain operator-session-only (no machineCredential).
	for _, route := range []struct{ path, method string }{
		{"/admin/query-credential-secrets", "GET"},
		{"/admin/query-credential-secrets/rewrap", "POST"},
		{"/admin/query-credential-secrets/{credentialRef}", "PUT"},
		{"/admin/query-credential-secrets/{credentialRef}", "DELETE"},
	} {
		pathItem := doc.Paths.Value(route.path)
		if pathItem == nil {
			t.Fatalf("path %s missing", route.path)
		}
		var op *openapi3.Operation
		switch route.method {
		case "GET":
			op = pathItem.Get
		case "POST":
			op = pathItem.Post
		case "PUT":
			op = pathItem.Put
		case "DELETE":
			op = pathItem.Delete
		}
		if op == nil {
			t.Fatalf("operation %s %s missing", route.method, route.path)
		}
		if op.Security != nil {
			for _, req := range *op.Security {
				if _, ok := req["machineCredential"]; ok {
					t.Fatalf("%s %s must not accept machineCredential", route.method, route.path)
				}
			}
		}
		if _, hasScope := op.Extensions["x-machine-scope"]; hasScope {
			t.Fatalf("%s %s must not declare x-machine-scope", route.method, route.path)
		}
	}

	// Rewrap result schema must carry counts only and never expose DSN/ciphertext fields.
	rewrap := doc.Components.Schemas["QueryCredentialSecretRewrapResult"]
	if rewrap == nil || rewrap.Value == nil {
		t.Fatal("QueryCredentialSecretRewrapResult schema missing")
	}
	for _, req := range []string{"primaryKeyId", "totalCount", "rewrappedCount", "skippedCount"} {
		if rewrap.Value.Properties[req] == nil || !slices.Contains(rewrap.Value.Required, req) {
			t.Fatalf("QueryCredentialSecretRewrapResult.%s must be required", req)
		}
	}
}

func TestOpenAPIWebhookPayloadFormatDeliveriesAndReplayContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}

	wantFormats := []any{"controlhub", "slack", "feishu", "dingtalk", "wecom"}
	for _, schemaName := range []string{"GovernanceWebhook", "GovernanceWebhookCreateInput", "GovernanceWebhookUpdateInput", "GovernanceWebhookDelivery"} {
		schema := doc.Components.Schemas[schemaName]
		if schema == nil || schema.Value == nil || schema.Value.Properties["payloadFormat"] == nil {
			t.Fatalf("%s.payloadFormat missing", schemaName)
		}
		if got := schema.Value.Properties["payloadFormat"].Value.Enum; !slices.Equal(got, wantFormats) {
			t.Fatalf("%s.payloadFormat enum = %v, want %v", schemaName, got, wantFormats)
		}
	}

	delivery := doc.Components.Schemas["GovernanceWebhookDelivery"].Value
	for _, field := range []string{"httpStatus", "replayedFromId"} {
		prop := delivery.Properties[field]
		if prop == nil || prop.Value == nil || !prop.Value.Nullable {
			t.Fatalf("GovernanceWebhookDelivery.%s must be nullable", field)
		}
	}

	for _, route := range []struct{ path, method string }{
		{"/admin/webhooks/{id}/deliveries", "GET"},
		{"/admin/webhooks/{id}/deliveries/{deliveryId}/replay", "POST"},
	} {
		pathItem := doc.Paths.Value(route.path)
		if pathItem == nil {
			t.Fatalf("path %s missing", route.path)
		}
		var op *openapi3.Operation
		if route.method == "GET" {
			op = pathItem.Get
		} else {
			op = pathItem.Post
		}
		if op == nil {
			t.Fatalf("operation %s %s missing", route.method, route.path)
		}
		if op.Security == nil || len(*op.Security) != 1 {
			t.Fatalf("%s %s must require bearerAuth only", route.method, route.path)
		}
		if _, ok := (*op.Security)[0]["machineCredential"]; ok {
			t.Fatalf("%s %s must not accept machineCredential", route.method, route.path)
		}
		for _, status := range []string{"200", "400", "401", "403", "404"} {
			if op.Responses.Value(status) == nil {
				t.Fatalf("%s %s missing response %s", route.method, route.path, status)
			}
		}
	}
}
