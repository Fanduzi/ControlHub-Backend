package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

func registerGovernedTools(s *mcp.Server, c *client, allowed map[string]struct{}) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	destructiveFalse := false
	draftWrite := &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &destructiveFalse, IdempotentHint: false}

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_mcp_capabilities",
		Description: "Introspect the personal credential's granted scopes, enabled MCP capabilities, and permanently human-only hard safety boundaries (never implies access to specific targets or production).",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{}),
	}, c.getMCPCapabilities)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "lint_sql_change",
		Description: "Run stateless pure-Go SQL AST safety lint (zero database connections) for mysql or postgresql statements. Requires sql_change:draft scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"engine": stringProp("SQL engine dialect: mysql or postgresql"),
			"sql":    stringProp("SQL text to lint statically (max 64 KiB)"),
		}, "engine", "sql"),
	}, c.lintSQLChange)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "create_sql_change_draft",
		Description: "Create a draft managed_sql change request with an initial lint-only precheck on a non-production database target. Never approves or executes SQL; returns reviewPath for human review in ControlHub Console. Requires sql_change:draft scope.",
		Annotations: draftWrite,
		InputSchema: objectSchema(map[string]any{
			"targetResourceId": uint64Prop("Non-production database_instance resource ID"),
			"databaseName":     stringProp("Target database name (max 128 chars)"),
			"schemaName":       stringProp("PostgreSQL schema name (required for postgresql, omit for mysql/tidb)"),
			"engine":           stringProp("Target SQL engine: mysql, tidb, or postgresql"),
			"title":            stringProp("Change draft title (1-240 chars)"),
			"description":      stringProp("Optional change description (up to 8000 chars)"),
			"changeType":       stringProp("Change type: database_ddl or database_dml"),
			"riskLevel":        stringProp("Optional risk level: low, medium, high, or critical"),
			"rollbackPlan":     stringProp("Optional rollback plan (up to 4000 chars)"),
			"owningTeamId":     uint64Prop("Optional owning team ID"),
			"sql":              stringProp("Proposed SQL statement(s) up to 64 KiB"),
		}, "targetResourceId", "databaseName", "engine", "title", "changeType", "sql"),
	}, c.createSQLChangeDraft)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "run_sql_change_precheck",
		Description: "Attach an immutable zero-write SQL precheck (static AST lint plus optional read-only non-production live table/EXPLAIN impact) to your own agent-origin draft change. Never mutates target databases. Requires sql_change:draft scope.",
		Annotations: draftWrite,
		InputSchema: objectSchema(map[string]any{
			"changeId":         uint64Prop("ID of your own draft change request"),
			"engine":           stringProp("SQL engine dialect: mysql or postgresql"),
			"sql":              stringProp("SQL text to precheck (max 64 KiB)"),
			"targetResourceId": uint64Prop("Optional non-production target resource ID matching the change"),
			"database":         stringProp("Optional target database name (required for PostgreSQL live impact)"),
			"schema":           stringProp("Optional PostgreSQL schema name"),
		}, "changeId", "engine", "sql"),
	}, c.runSQLChangePrecheck)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "diff_database_schema",
		Description: "Compare schema metadata between two non-production same-family database targets filtered strictly to your visible raw_copy_allowed disclosure scope (zero business row reads, never creates changes). Requires sql_change:draft OR (governed-select + ops:read) scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"sourceTargetId":     uint64Prop("Source non-production database_instance resource ID"),
			"sourceDatabase":     stringProp("Source database name"),
			"sourceSchema":       stringProp("Source schema name (required for PostgreSQL, omit for MySQL/TiDB)"),
			"targetTargetId":     uint64Prop("Target non-production database_instance resource ID"),
			"targetDatabase":     stringProp("Target database name"),
			"targetSchema":       stringProp("Target schema name (required for PostgreSQL, omit for MySQL/TiDB)"),
			"includeDestructive": boolProp("When true, include destructive drop statements marked preview-only"),
			"tablePrefix":        stringProp("Optional case-insensitive table name prefix filter to narrow large schema comparisons"),
			"tableNames": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Optional explicit list of table names (up to 200) pushed into catalog reads to compare specific tables without truncation",
			},
		}, "sourceTargetId", "sourceDatabase", "targetTargetId", "targetDatabase"),
	}, c.diffDatabaseSchema)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "explain_column_masking",
		Description: "Explain visible shareable (raw_copy_allowed) columns and fail-closed masking rules for a non-production table without disclosing hidden or blocked column names. Requires governed-select or query_access:request scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"targetResourceId": uint64Prop("Non-production database_instance resource ID"),
			"databaseName":     stringProp("Target database name"),
			"schemaName":       stringProp("PostgreSQL schema name (required for PostgreSQL, omit for MySQL/TiDB)"),
			"tableName":        stringProp("Exact table or view name to explain"),
		}, "targetResourceId", "databaseName", "tableName"),
	}, c.explainColumnMasking)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_my_query_access_requests",
		Description: "List your own temporary query access requests with optional status, kind, and targetResourceId filters. Requires query_access:request scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"status":           stringProp("Optional status filter: pending, active, expired, rejected, revoked, or canceled"),
			"kind":             stringProp("Optional kind filter: target_access or export_exception"),
			"targetResourceId": uint64Prop("Optional target resource ID filter (required if owner lacks MFA under prod MFA policy)"),
		}),
	}, c.listMyQueryAccessRequests)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "request_query_access",
		Description: "Submit a pending time-bounded target_access JIT query access request owned by you for explicit human admin review in ControlHub Console (cannot self-approve and cannot use IM one-click approval). Requires query_access:request scope.",
		Annotations: draftWrite,
		InputSchema: objectSchema(map[string]any{
			"targetResourceId":         uint64Prop("Target database_instance resource ID"),
			"databaseName":             stringProp("Optional database name (max 128 chars)"),
			"reason":                   stringProp("Business justification for temporary query access (1-500 chars)"),
			"requestedDurationMinutes": intProp("Requested duration in minutes: 60, 240, or 1440"),
		}, "targetResourceId", "reason", "requestedDurationMinutes"),
	}, c.requestQueryAccess)
}
