# Full-stack ControlHub MCP server

`main.go` launches the stdio MCP server (`ServerInfo.Name = "controlhub"`, `Version = "1.0.0"`) backed by `internal/mcpserver.NewFullServerWithOptions`.

Optional flags:

- `--allowed-tools <csv>`: restricts registered tools to an explicit least-privilege subset (overrides `CONTROLHUB_MCP_ALLOWED_TOOLS`; fails closed on empty or unknown tool names).
- `--token-env <name>`: environment variable name holding the ControlHub personal token (default `CONTROLHUB_PERSONAL_TOKEN`; validated as `^[A-Za-z_][A-Za-z0-9_]*$`, never accepts token values on `argv`).
- `--url-env <name>`: environment variable name holding the ControlHub origin URL (default `CONTROLHUB_MCP_URL`; validated as `^[A-Za-z_][A-Za-z0-9_]*$`).
- `--allow-insecure-loopback`: allows numeric loopback `http://127.0.0.1` / `http://[::1]` origins (also honored via `CONTROLHUB_MCP_ALLOW_INSECURE_LOOPBACK=1`).

It exposes all 42 governed personal-token tools across nine scopes:

- `any_personal_scope`: `get_mcp_capabilities`
- `governed-select`: `list_targets`, `describe_table`, `run_readonly_query`, `search_redis_keys`, `get_pg_lock_evidence`, `explain_query`, `explain_column_masking`
- `inventory:read`: `list_resources`, `get_resource_profile`
- `relations:read`: `traverse_topology`, `get_blast_radius`
- `investigations:read`: `get_service_investigation`, `get_deployment_investigation`, `list_investigations`, `get_investigation`
- `investigations:draft`: `save_investigation_draft` (always forces `visibility: "personal"`, never retries unconfirmed writes)
- `ops:read`: `list_incidents`, `get_incident`, `get_incident_forensics`, `get_db_workload_attribution`, `get_db_health_profile`, `get_table_lifecycle_timeline`, `get_db_maintenance_status`, `list_changes`, `get_change`, `run_change_preflight`, `list_governance_windows`, `list_runbooks`, `get_runbook`, `dry_run_runbook`, `get_sre_metrics`, `list_service_slos`, `list_discovery_runs` (and `diff_database_schema` when combined with `governed-select`)
- `postmortem:draft`: `get_postmortem_draft`, `save_postmortem_draft`
- `sql_change:draft`: `lint_sql_change`, `create_sql_change_draft`, `run_sql_change_precheck`, `diff_database_schema` (non-production SQL targets only, never approves or executes)
- `query_access:request`: `list_my_query_access_requests`, `request_query_access`, `explain_column_masking` (submits pending `target_access` requests only; human admin approval in ControlHub Console required)

[Installation, scopes, and protocol acceptance](../../docs/personal-query-mcp.md)
