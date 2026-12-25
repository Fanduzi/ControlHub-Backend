package mcpserver

import "github.com/modelcontextprotocol/go-sdk/mcp"

func registerSRETools(s *mcp.Server, c *client, allowed map[string]struct{}) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	destructiveFalse := false
	draftHints := &mcp.ToolAnnotations{ReadOnlyHint: false, DestructiveHint: &destructiveFalse, IdempotentHint: true}

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_incidents",
		Description: "List one bounded page of scoped operational incidents with optional status, severity, teamId, environmentId, resourceId, and search filters. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"status":        stringProp("Optional status filter: triggered, acknowledged, mitigated, or resolved"),
			"severity":      stringProp("Optional severity filter: p1, p2, p3, or p4"),
			"teamId":        uint64Prop("Optional owning team ID filter"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"resourceId":    uint64Prop("Optional correlated resource ID filter"),
			"q":             stringProp("Optional search text over incident key, title, or summary"),
			"page":          intProp("One-based page number; defaults to 1"),
			"pageSize":      intProp("Items per page (1-50); defaults to 20"),
		}),
	}, c.listIncidents)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_incident",
		Description: "Read one scoped incident with correlated alerts, timeline, 1-hop topology, 24-hour deployments, linked shared investigations, and suggested runbooks. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"incidentId": uint64Prop("Positive incident ID to inspect"),
		}, "incidentId"),
	}, c.getIncident)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_incident_forensics",
		Description: "Read captured database auto-forensics black-box snapshots and deterministic root-cause analysis conclusions for one scoped incident. Respects live AccessScope and whole-instance redaction. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"incidentId": positiveUint64Prop("Positive incident ID to inspect"),
			"snapshotId": positiveUint64Prop("Optional specific forensics snapshot ID belonging to the incident (minimum 1)"),
		}, "incidentId"),
	}, c.getIncidentForensics)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_db_workload_attribution",
		Description: "Read persisted cross-engine table workload time-series, write-storm surge ratios, AST-attributed write-target digests, and replication lag culprits for one scoped database instance (never triggers live database probes). Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId": positiveUint64Prop("Positive database_instance resource ID to inspect"),
			"window":     enumStringProp("Time window: 15m, 1h (default), 6h, or 24h", "15m", "1h", "6h", "24h"),
			"op":         enumStringProp("DML operation filter: all (default), write, delete, update, insert, or select", "all", "write", "delete", "update", "insert", "select"),
			"metric":     enumStringProp("Primary metric: rows_affected (default), qps, latency_ms, or rows_examined", "rows_affected", "qps", "latency_ms", "rows_examined"),
			"table":      maxLenStringProp("Optional exact database.table or table focus filter (max 256 chars)", 256),
			"limit":      boundedIntProp("Maximum ranked tables to return (1-50); defaults to 10", 1, 50),
		}, "resourceId"),
	}, c.getDBWorkloadAttribution)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_db_health_profile",
		Description: "Read the persisted cross-engine database health profile, 0-100 weighted score, letter grade, actionable findings, storage capacity forecast, and 24h hot/cold diurnal workload profile for one scoped database instance (never triggers live database probes). Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId": positiveUint64Prop("Positive database_instance resource ID to inspect"),
		}, "resourceId"),
	}, c.getDBHealthProfile)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_db_maintenance_status",
		Description: "Read the cluster-wide maintenance mutex lock status, resolved cluster lock key, connected member database instances, and active or unknown_held lock holder metadata (redacted when out of caller's live AccessScope) for one scoped database instance. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId": positiveUint64Prop("Positive database_instance resource ID to inspect"),
		}, "resourceId"),
	}, c.getDBMaintenanceStatus)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_table_lifecycle_timeline",
		Description: "Read the single-table full lifecycle timeline including storage/row curves, noise-filtered canonical DDL version history and adjacent unified diffs, linked SQL changes, rollouts, maintenance executions, disclosure policy audits, and upstream impacted services (never triggers live database probes). Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId": positiveUint64Prop("Positive database_instance resource ID to inspect"),
			"database":   maxLenStringProp("Optional physical database or schema name (max 128 chars)", 128),
			"table":      boundedStringProp("Exact table name to inspect (1-128 chars)", 1, 128),
			"days":       boundedIntProp("Optional lookback window in days (1-90); defaults to 30", 1, 90),
			"eventType":  enumStringProp("Optional lifecycle eventType filter: schema_change, sql_change, sql_rollout, maintenance_execution, or disclosure_policy", "schema_change", "sql_change", "sql_rollout", "maintenance_execution", "disclosure_policy"),
		}, "resourceId", "table"),
	}, c.getTableLifecycleTimeline)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_blast_radius",
		Description: "Compute the directional blast radius if a CMDB resource fails, returning impacted services, teams, nodes, and edges within live AccessScope. Requires relations:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId": uint64Prop("Root resource ID to analyze"),
			"depth":      intProp("Traversal depth (1-32); defaults to server default (4)"),
		}, "resourceId"),
	}, c.getBlastRadius)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_changes",
		Description: "List one bounded page of scoped change requests with optional status, riskLevel, changeType, teamId, environmentId, resourceId, incidentId, and search filters. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"status":        stringProp("Optional status filter: draft, pending_approval, approved, rejected, executing, completed, failed, rolled_back, or cancelled"),
			"riskLevel":     stringProp("Optional risk level filter: low, medium, high, or critical"),
			"changeType":    stringProp("Optional change type filter"),
			"teamId":        uint64Prop("Optional owning team ID filter"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"resourceId":    uint64Prop("Optional target resource ID filter"),
			"incidentId":    uint64Prop("Optional linked incident ID filter"),
			"q":             stringProp("Optional search text"),
			"page":          intProp("One-based page number; defaults to 1"),
			"pageSize":      intProp("Items per page (1-50); defaults to 20"),
		}),
	}, c.listChanges)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_change",
		Description: "Read one scoped change request by ID. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"changeId": uint64Prop("Positive change request ID to inspect"),
		}, "changeId"),
	}, c.getChange)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "run_change_preflight",
		Description: "Run the strictly read-only 3-second 8-check pre-flight safety evaluation for one scoped change request (SQL static audit, read-only impact, governance windows, active incidents, runtime health, cluster conflicts, table write peak, and blast radius) with zero DB writes and redacted out-of-scope signals. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"changeId": positiveUint64Prop("Positive change request ID to evaluate"),
		}, "changeId"),
	}, c.runChangePreflight)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_governance_windows",
		Description: "List scoped maintenance windows and change freeze windows. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"windowKind":    stringProp("Optional window kind: maintenance_window or change_freeze"),
			"activeOnly":    boolProp("When true, return only currently active windows"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"teamId":        uint64Prop("Optional team ID filter"),
			"resourceId":    uint64Prop("Optional resource ID filter"),
		}),
	}, c.listGovernanceWindows)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_runbooks",
		Description: "List one bounded page of scoped operational runbooks/SOPs. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"status":        stringProp("Optional status filter: draft, published, or archived"),
			"actionKind":    stringProp("Optional actionKind filter"),
			"ruleKey":       stringProp("Optional alert ruleKey filter"),
			"resourceType":  stringProp("Optional resourceType filter"),
			"teamId":        uint64Prop("Optional team ID filter"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"q":             stringProp("Optional search text"),
			"page":          intProp("One-based page number; defaults to 1"),
			"pageSize":      intProp("Items per page (1-50); defaults to 20"),
		}),
	}, c.listRunbooks)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_runbook",
		Description: "Read one scoped runbook and its immutable version metadata (never returns target auth secrets). Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"runbookId": uint64Prop("Positive runbook ID to inspect"),
		}, "runbookId"),
	}, c.getRunbook)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "dry_run_runbook",
		Description: "Run a strictly read-only, side-effect-free dry-run evaluation of a runbook against validated parameters, Blast Radius, and active change freezes. Never mutates state or calls targets. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"runbookId":          uint64Prop("Positive runbook ID to dry-run"),
			"version":            intProp("Optional runbook version number"),
			"resourceId":         uint64Prop("Optional target resource ID"),
			"scopeEnvironmentId": uint64Prop("Optional environment scope ID"),
			"scopeOwnerId":       uint64Prop("Optional owner scope ID"),
			"owningTeamId":       uint64Prop("Optional owning team ID"),
			"params":             openObjectProp("Optional key-value parameter map to validate"),
		}, "runbookId"),
	}, c.dryRunRunbook)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_sre_metrics",
		Description: "Read scoped Company SRE Operations Dashboard metrics for a closed 7d, 30d, or 90d rolling window. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"window":        stringProp("Rolling window: 7d, 30d (default), or 90d"),
			"teamId":        uint64Prop("Optional team ID filter"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"tier":          stringProp("Optional environment tier: production, staging, development, or test"),
		}),
	}, c.getSREMetrics)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_service_slos",
		Description: "List scoped Service SLOs with live SLI attainment, error budget remaining, and multi-window burn rates. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"resourceId":    uint64Prop("Optional service resource ID filter"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"sliKind":       stringProp("Optional SLI kind: probe_availability, incident_availability, incident_mttr, or change_failure_rate"),
			"isActive":      boolProp("Optional active state filter"),
			"page":          intProp("One-based page number; defaults to 1"),
			"pageSize":      intProp("Items per page (1-50); defaults to 20"),
		}),
	}, c.listServiceSLOs)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "list_discovery_runs",
		Description: "List one bounded page of scoped infrastructure auto-discovery and ingestion runs. Requires ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"source":        stringProp("Optional source filter: k8s, host, collector, or manual"),
			"status":        stringProp("Optional status filter: completed, partial, or failed"),
			"environmentId": uint64Prop("Optional environment ID filter"),
			"page":          intProp("One-based page number; defaults to 1"),
			"pageSize":      intProp("Items per page (1-50); defaults to 20"),
		}),
	}, c.listDiscoveryRuns)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "get_postmortem_draft",
		Description: "Read your own private personal postmortem draft for an in-scope incident. Requires postmortem:draft or ops:read scope.",
		Annotations: readOnly,
		InputSchema: objectSchema(map[string]any{
			"incidentId": uint64Prop("Positive incident ID"),
		}, "incidentId"),
	}, c.getPostmortemDraft)

	addFilteredRawJSONTool(s, c, allowed, &mcp.Tool{
		Name:        "save_postmortem_draft",
		Description: "Create or update your own private personal postmortem draft for an in-scope incident. Never mutates the shared incident postmortem; a human operator must explicitly promote the draft in ControlHub Console. Requires postmortem:draft scope.",
		Annotations: draftHints,
		InputSchema: objectSchema(map[string]any{
			"incidentId":  uint64Prop("Positive incident ID"),
			"summary":     stringProp("Draft executive summary (up to 16000 chars)"),
			"rootCause":   stringProp("Draft root cause analysis (up to 4000 chars)"),
			"actionItems": stringProp("Draft follow-up action items (up to 4000 chars)"),
			"evidence":    openObjectProp("Optional structured JSON evidence metadata (up to 16 KiB)"),
		}, "incidentId"),
	}, c.savePostmortemDraft)
}
