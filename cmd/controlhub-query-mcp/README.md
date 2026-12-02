# Personal query MCP server

`main.go` starts the stdio server and registers `list_targets`, `describe_table`, `run_readonly_query`, `search_redis_keys` and `get_pg_lock_evidence`. `tools.go` handles authenticated ControlHub requests, target discovery and governed query results. Target discovery accepts the approved Redis, MongoDB and ClickHouse engines and validates the flattened approved-name projection. `worksheet_query.go` binds each engine's request fields and validates the page it returns. `describe_table.go` implements the table directory and column details in the selected connection.

Successful results include a console-relative review path. SQL runs also include the submitted statement and suggested local filename.

[Installation, usage and protocol acceptance](../../docs/personal-query-mcp.md)
