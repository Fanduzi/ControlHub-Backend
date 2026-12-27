package openapi_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/fan/controlhub/internal/openapi"
)

func TestOpenAPIV1250WorkbenchXLSXAndExplorersContract(t *testing.T) {
	loader := openapi3.NewLoader()
	doc, err := loader.LoadFromData(openapi.YAML)
	if err != nil {
		t.Fatalf("load openapi.yaml: %v", err)
	}
	if doc.Info == nil || doc.Info.Version != "1.25.2" {
		t.Fatalf("info.version = %v, want 1.25.2", doc.Info)
	}

	// 1. Controlled error code count remains closed at strictly 215 (0 new error codes).
	errEnum := doc.Components.Schemas["ErrorResponse"].Value.Properties["error"].Value.Enum
	if len(errEnum) != 215 {
		t.Fatalf("ErrorResponse.error enum count = %d, want 215", len(errEnum))
	}

	// 2. DataExportFormat widened to [csv, json, xlsx].
	exportFmt := doc.Components.Schemas["DataExportFormat"]
	if exportFmt == nil || exportFmt.Value == nil {
		t.Fatal("missing DataExportFormat schema")
	}
	wantFormats := []any{"csv", "json", "xlsx"}
	if !slices.Equal(exportFmt.Value.Enum, wantFormats) {
		t.Fatalf("DataExportFormat enum = %v, want %v", exportFmt.Value.Enum, wantFormats)
	}

	// 3. Multi-engine explorer routes admit bearerAuth + governed-select machineCredential.
	for _, rt := range []struct {
		path   string
		opID   string
		params []string
	}{
		{"/query-targets/{id}/redis/keys", "searchRedisWorksheetKeys", []string{"id", "mode", "pattern", "prefix", "delimiter", "cursor", "maxKeys"}},
		{"/query-targets/{id}/mongo/collections", "listMongoWorksheetCollections", []string{"id"}},
		{"/query-targets/{id}/clickhouse/schema", "getClickHouseWorksheetSchema", []string{"id"}},
		{"/query-targets/{id}/clickhouse/partitions", "listClickHouseWorksheetPartitions", []string{"id", "table", "limit"}},
	} {
		op := operationAt(t, doc, rt.path, "GET")
		if op.OperationID != rt.opID {
			t.Fatalf("GET %s operationId = %q, want %q", rt.path, op.OperationID, rt.opID)
		}
		if op.Security == nil || !hasSecurity(*op.Security, "bearerAuth") || !hasSecurity(*op.Security, "machineCredential") {
			t.Fatalf("GET %s must document bearerAuth and machineCredential", rt.path)
		}
		if got := fmt.Sprint(op.Extensions["x-machine-scope"]); got != "governed-select" {
			t.Fatalf("GET %s x-machine-scope = %q, want governed-select", rt.path, got)
		}
		for _, status := range []string{"200", "400", "401", "403", "404", "408", "429", "502"} {
			if op.Responses.Value(status) == nil {
				t.Fatalf("GET %s missing response %s", rt.path, status)
			}
		}
		paramNames := make([]string, 0, len(op.Parameters))
		for _, p := range op.Parameters {
			if p.Value != nil {
				paramNames = append(paramNames, p.Value.Name)
			}
		}
		for _, wantParam := range rt.params {
			if !slices.Contains(paramNames, wantParam) {
				t.Fatalf("GET %s missing parameter %q (have %v)", rt.path, wantParam, paramNames)
			}
		}
	}

	// 4. Verify strict additionalProperties: false on all v1.25.0 object schemas.
	for _, name := range []string{
		"RedisKeySearchFlatResponse",
		"RedisKeyTreeFolder",
		"RedisKeyTreeLeaf",
		"RedisKeySearchTreeResponse",
		"MongoCollectionFieldInfo",
		"MongoIndexKeyInfo",
		"MongoIndexInfo",
		"MongoCollectionInfo",
		"MongoCollectionsResponse",
		"ClickHouseSchemaColumn",
		"ClickHouseSchemaTable",
		"ClickHouseSchemaResponse",
		"ClickHousePartitionInfo",
		"ClickHousePartitionsResponse",
	} {
		s := doc.Components.Schemas[name]
		if s == nil || s.Value == nil {
			t.Fatalf("missing schema %s", name)
		}
		if s.Value.AdditionalProperties.Has == nil || *s.Value.AdditionalProperties.Has {
			t.Fatalf("%s must enforce additionalProperties: false", name)
		}
	}

	// 5. Verify Redis composite continuation cursor pattern/maxLength and XLSX download prose.
	const wantCursorPattern = "^(0|[1-9][0-9]{0,19})(:[1-9][0-9]{0,2})?$"
	redisOp := operationAt(t, doc, "/query-targets/{id}/redis/keys", "GET")
	var cursorParam *openapi3.Parameter
	for _, p := range redisOp.Parameters {
		if p.Value != nil && p.Value.Name == "cursor" {
			cursorParam = p.Value
			break
		}
	}
	if cursorParam == nil || cursorParam.Schema == nil || cursorParam.Schema.Value == nil ||
		cursorParam.Schema.Value.Pattern != wantCursorPattern ||
		cursorParam.Schema.Value.MaxLength == nil || *cursorParam.Schema.Value.MaxLength != 26 {
		t.Fatalf("unexpected redis cursor param schema: %+v", cursorParam)
	}
	nextCursorProp := doc.Components.Schemas["RedisKeySearchTreeResponse"].Value.Properties["nextCursor"]
	if nextCursorProp == nil || nextCursorProp.Value == nil ||
		nextCursorProp.Value.Pattern != wantCursorPattern ||
		nextCursorProp.Value.MaxLength == nil || *nextCursorProp.Value.MaxLength != 26 {
		t.Fatalf("unexpected RedisKeySearchTreeResponse.nextCursor schema: %+v", nextCursorProp)
	}
	dlOp := operationAt(t, doc, "/data-exports/{id}/download", "GET")
	if !strings.Contains(dlOp.Description, "export.xlsx") {
		t.Fatalf("GET /data-exports/{id}/download description must mention export.xlsx: %q", dlOp.Description)
	}

	// 6. Verify v1.25.2 optional per-leaf Redis command authority properties on RedisKeyTreeLeaf.
	leafSchema := doc.Components.Schemas["RedisKeyTreeLeaf"].Value
	if slices.Contains(leafSchema.Required, "allowedCommands") || slices.Contains(leafSchema.Required, "defaultHashField") {
		t.Fatalf("RedisKeyTreeLeaf allowedCommands and defaultHashField must remain optional, required=%v", leafSchema.Required)
	}
	allowedCmdsProp := leafSchema.Properties["allowedCommands"]
	if allowedCmdsProp == nil || allowedCmdsProp.Value == nil ||
		!allowedCmdsProp.Value.Type.Is("array") ||
		allowedCmdsProp.Value.Items == nil || allowedCmdsProp.Value.Items.Value == nil ||
		!allowedCmdsProp.Value.Items.Value.Type.Is("string") {
		t.Fatalf("unexpected RedisKeyTreeLeaf.allowedCommands schema: %+v", allowedCmdsProp)
	}
	wantRedisCmds := []any{"GET", "HGET", "HGETALL", "LRANGE", "SMEMBERS", "ZRANGE", "TTL", "TYPE"}
	if !slices.Equal(allowedCmdsProp.Value.Items.Value.Enum, wantRedisCmds) {
		t.Fatalf("RedisKeyTreeLeaf.allowedCommands items enum = %v, want %v", allowedCmdsProp.Value.Items.Value.Enum, wantRedisCmds)
	}
	defaultHashFieldProp := leafSchema.Properties["defaultHashField"]
	if defaultHashFieldProp == nil || defaultHashFieldProp.Value == nil ||
		!defaultHashFieldProp.Value.Type.Is("string") ||
		defaultHashFieldProp.Value.MaxLength == nil || *defaultHashFieldProp.Value.MaxLength != 128 {
		t.Fatalf("unexpected RedisKeyTreeLeaf.defaultHashField schema: %+v", defaultHashFieldProp)
	}
}
