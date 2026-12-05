# Operator Access Policy (test support)

Shared, test-only metadata describing every protected API operation and its
authorization class.

## Files
| File | Responsibility |
|------|---------------|
| policy.go | Protected-operation table, including schema metadata, admin ingestion preview/confirmation, health-observation ingestion, authenticated relationship-rule discovery, personal-token-admitted investigation reads/draft saves, and operator-only investigation reruns, with authorization classes and canonical/concrete paths |

`/me/ai-query-executions` is a fresh-user read. The backend checks personal principal ownership on every lookup.

The disclosure setup catalog is a fresh administrator read.

## Exports
- `operatoraccess.All()` — returns a fresh protected-operation slice, including admin-only ingestion preview and confirmation
- `operatoraccess.Operation`, `operatoraccess.Class` — operation and authorization-class types
- `operatoraccess.Class.RequiredOpenAPIResponses()` — derives mandatory OpenAPI response statuses from the class

## Consumers
- `internal/api/operator_access_boundary_test.go` — router-level 401/403/2xx matrix
- `internal/openapi/operator_access_boundary_test.go` — OpenAPI status-code contract
- `internal/integration/operator_access_boundary_test.go` — MySQL-backed boundary matrix

## Update Rule
If a protected route, its authorization class, or its OpenAPI status contract
changes, update `policy.go` and re-run the consumer tests.
