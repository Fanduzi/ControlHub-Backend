# Personal query MCP server

`main.go` is a thin backward-compatible stdio entrypoint (`ServerInfo.Name = "controlhub-query"`, `Version = "1.0.0"`) delegating to `internal/mcpserver.NewQueryServer`.

It registers only the original 5 read-only query tools (`list_targets`, `describe_table`, `run_readonly_query`, `search_redis_keys`, and `get_pg_lock_evidence`). For the full 14-tool surface covering inventory, topology, explain, and investigations, use [`cmd/controlhub-mcp`](../controlhub-mcp/README.md).

Successful results include a console-relative review path. SQL runs also include the submitted statement and suggested local filename.

[Installation, usage and protocol acceptance](../../docs/personal-query-mcp.md)
